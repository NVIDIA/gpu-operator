/**
# Copyright (c) NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
**/

package state

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

const dcgmExporterManifestDir = "../../manifests/state-dcgm-exporter"

// restMapperWithServiceMonitor returns a RESTMapper that serves the ServiceMonitor kind when
// present is true, and an empty one otherwise (simulating a cluster without the Prometheus Operator).
func restMapperWithServiceMonitor(present bool) meta.RESTMapper {
	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "monitoring.coreos.com", Version: "v1"}})
	if present {
		m.Add(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"},
			meta.RESTScopeNamespace)
	}
	return m
}

func newTestDCGMExporterState(t *testing.T, serviceMonitorCRD bool) *configurableState {
	t.Helper()
	t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:test")
	client := fake.NewClientBuilder().
		WithRESTMapper(restMapperWithServiceMonitor(serviceMonitorCRD)).
		Build()
	s, err := NewStateDCGMExporter(client, "test-operator", runtime.NewScheme(), dcgmExporterManifestDir)
	require.NoError(t, err)
	return s.(*dcgmExporterState).configurableState
}

// exporterCR returns a sample CR with dcgm-exporter enabled and the given exporter spec.
func exporterCR(spec *nvidiav1.DCGMExporterSpec) *nvidiav1alpha1.GPUCluster {
	cr := sampleGPUCluster()
	cr.Spec.DCGMExporter = spec
	return cr
}

func TestDCGMExporterEnabledByDefault(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	// Enabled nil -> enabled by default for the exporter.
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.5.3"})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	kinds := kindCounts(objs)
	assert.Equal(t, 1, kinds["ServiceAccount"])
	assert.Equal(t, 1, kinds["Role"])
	assert.Equal(t, 1, kinds["RoleBinding"])
	assert.Equal(t, 1, kinds["ResourceClaimTemplate"])
	assert.Equal(t, 1, kinds["DaemonSet"])
	assert.Equal(t, 1, kinds["Service"])
	// DRA attribution needs the ResourceSlice informer, so the read ClusterRole is
	// always bound. No ServiceMonitor by default.
	assert.Equal(t, 1, kinds["ClusterRole"])
	assert.Equal(t, 1, kinds["ClusterRoleBinding"])
	assert.Equal(t, 0, kinds["ServiceMonitor"])

	claimHasAdminAccess(t, findByKind(objs, "ResourceClaimTemplate"))

	ds := findDaemonSet(t, objs)
	podSpec := ds.Spec.Template.Spec
	assert.Equal(t, "true", podSpec.NodeSelector["nvidia.com/gpu.deploy.dcgm-exporter-dra"])
	require.NotNil(t, podSpec.AutomountServiceAccountToken)
	assert.True(t, *podSpec.AutomountServiceAccountToken)

	ctr := podSpec.Containers[0]
	assert.Equal(t, "nvcr.io/nvidia/k8s/dcgm-exporter:4.5.3", ctr.Image)
	env := envMap(ctr.Env)
	assert.Equal(t, ":9400", env["DCGM_EXPORTER_LISTEN"])
	// Pod attribution on DRA nodes is on by default; pod labels and UID are not.
	assert.Equal(t, "true", env["KUBERNETES_ENABLE_DRA"])
	assert.Equal(t, "true", env["DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH"])
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID")
	assert.Equal(t, "/etc/dcgm-exporter/default-counters.csv", env["DCGM_EXPORTER_COLLECTORS"])
	// Embedded engine: no remote host-engine env.
	_, hasRemote := env["DCGM_REMOTE_HOSTENGINE_INFO"]
	assert.False(t, hasRemote, "exporter must run embedded when standalone DCGM is disabled")

	require.Len(t, ctr.Resources.Claims, 1)
	assert.Equal(t, "admin-gpus", ctr.Resources.Claims[0].Name)
}

func TestDCGMExporterDisabled(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{Enabled: new(false)})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	assert.Empty(t, objs)
}

func TestDCGMExporterRemoteEngineWhenDCGMEnabled(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{})
	cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	env := envMap(ds.Spec.Template.Spec.Containers[0].Env)
	assert.Equal(t, "nvidia-dcgm-dra:5555", env["DCGM_REMOTE_HOSTENGINE_INFO"])
}

func TestDCGMExporterPodMetadataEnrichment(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		EnablePodLabels:        new(true),
		EnablePodUID:           new(true),
		PodLabelAllowlistRegex: []string{"^app$", "^team$"},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	podSpec := ds.Spec.Template.Spec
	env := envMap(podSpec.Containers[0].Env)
	assert.Equal(t, "true", env["DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS"])
	assert.Equal(t, "true", env["DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID"])
	assert.Equal(t, "^app$,^team$", env["DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX"])
}

// Exporter 4.9 refuses to start with pod labels on and no allowlist, and an empty
// allowlist has always meant every label.
func TestDCGMExporterPodLabelAllowlistDefault(t *testing.T) {
	const allowlistEnvName = "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX"
	testCases := map[string]struct {
		spec *nvidiav1.DCGMExporterSpec
		want []string
	}{
		"expanded config selector preserves the file filter": {
			spec: &nvidiav1.DCGMExporterSpec{
				Env:  []nvidiav1.EnvVar{{Name: "CONFIG_ARG", Value: "--config-file=/site.yaml"}},
				Args: []string{"--kubernetes-enable-pod-labels", "$(CONFIG_ARG)"},
			},
		},
		"escaped selector remains literal": {
			spec: &nvidiav1.DCGMExporterSpec{
				Env:  []nvidiav1.EnvVar{{Name: "CONFIG_ARG", Value: "--config-file=/site.yaml"}},
				Args: []string{"--kubernetes-enable-pod-labels", "$$(CONFIG_ARG)"},
			},
			want: []string{".*"},
		},
		"CLI enables labels through an environment reference": {
			spec: &nvidiav1.DCGMExporterSpec{Args: []string{"--kubernetes-enable-pod-labels=$(DCGM_EXPORTER_KUBERNETES)"}},
			want: []string{".*"},
		},
		"CLI enables labels through the DRA switch": {
			spec: &nvidiav1.DCGMExporterSpec{Args: []string{"--kubernetes-enable-pod-labels=$(KUBERNETES_ENABLE_DRA)"}},
			want: []string{".*"},
		},
		"user environment references the operator's bind watch switch": {
			spec: &nvidiav1.DCGMExporterSpec{Env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "$(DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH)"},
			}},
			want: []string{".*"},
		},
		"CLI sees the user's final DRA override": {
			spec: &nvidiav1.DCGMExporterSpec{
				EnablePodLabels: new(true),
				Env:             []nvidiav1.EnvVar{{Name: "KUBERNETES_ENABLE_DRA", Value: "false"}},
				Args:            []string{"--kubernetes-enable-pod-labels=$(KUBERNETES_ENABLE_DRA)"},
			},
		},
		"pod labels on without an allowlist": {
			spec: &nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true)},
			want: []string{".*"},
		},
		"pod labels on in env without an allowlist": {
			spec: &nvidiav1.DCGMExporterSpec{Env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"},
			}},
			want: []string{".*"},
		},
		"leave the file allowlist in effect": {
			spec: &nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true), Env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/config.yaml"},
			}},
		},
		"allowlist set in env": {
			spec: &nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true), Env: []nvidiav1.EnvVar{
				{Name: allowlistEnvName, Value: "^app$"},
			}},
			want: []string{"^app$"},
		},
		"pod labels off": {
			spec: &nvidiav1.DCGMExporterSpec{},
			want: nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			objs, err := s.getManifestObjects(context.Background(), exporterCR(tc.spec), draSupportedCatalog())
			require.NoError(t, err)

			var got []string
			for _, env := range findDaemonSet(t, objs).Spec.Template.Spec.Containers[0].Env {
				if env.Name == allowlistEnvName {
					got = append(got, env.Value)
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDCGMExporterCustomMetricsConfig(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "custom-dcgm-exporter-metrics"},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	env := envMap(ds.Spec.Template.Spec.Containers[0].Env)
	assert.Equal(t, "/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv", env["DCGM_EXPORTER_COLLECTORS"])

	vol := findVolume(t, ds, "metrics-config")
	require.NotNil(t, vol.ConfigMap)
	assert.Equal(t, "custom-dcgm-exporter-metrics", vol.ConfigMap.Name)
	assert.Equal(t, []corev1.KeyToPath{{Key: "dcgm-metrics.csv", Path: "dcgm-metrics.csv"}}, vol.ConfigMap.Items)
	var mounts []corev1.VolumeMount
	for _, mount := range ds.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == "metrics-config" {
			mounts = append(mounts, mount)
		}
	}
	assert.Equal(t, []corev1.VolumeMount{
		// Without subPath, so the kubelet updates the CSV when the ConfigMap changes.
		{Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics"},
		// The old path, so args that still name it keep working.
		{Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/dcgm-metrics.csv", SubPath: "dcgm-metrics.csv"},
	}, mounts)
}

func TestDCGMExporterOldCollectorsPath(t *testing.T) {
	cases := map[string]struct {
		metricsConfig *nvidiav1.DCGMExporterMetricsConfig
		expected      string
	}{
		"custom metrics config rewrites the old path": {
			metricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "custom-dcgm-exporter-metrics"},
			expected:      "/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv",
		},
		"no custom metrics config keeps the value": {
			expected: "/etc/dcgm-exporter/dcgm-metrics.csv",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				MetricsConfig: tc.metricsConfig,
				Env:           []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/dcgm-metrics.csv"}},
			})

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)

			// The user's entry comes after the Operator's, so kubelet uses it.
			env := envMap(findDaemonSet(t, objs).Spec.Template.Spec.Containers[0].Env)
			assert.Equal(t, tc.expected, env["DCGM_EXPORTER_COLLECTORS"])
			assert.Equal(t, "/etc/dcgm-exporter/dcgm-metrics.csv", cr.Spec.DCGMExporter.Env[0].Value, "the CR is not changed")
		})
	}
}

func TestDCGMExporterHPCJobMapping(t *testing.T) {
	cases := map[string]struct {
		directory string
		expected  string
	}{
		"default directory": {
			expected: "/var/lib/dcgm-exporter/job-mapping",
		},
		// Unquoted, " #" starts a YAML comment and cuts the path short.
		"directory with space and hash": {
			directory: "/var/lib/dcgm-exporter/jobs # team",
			expected:  "/var/lib/dcgm-exporter/jobs # team",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				HPCJobMapping: &nvidiav1.DCGMExporterHPCJobMappingConfig{
					Enabled:   new(true),
					Directory: tc.directory,
				},
			})

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)

			ds := findDaemonSet(t, objs)
			container := ds.Spec.Template.Spec.Containers[0]
			assert.Equal(t, tc.expected, envMap(container.Env)["DCGM_HPC_JOB_MAPPING_DIR"])
			vol := findVolume(t, ds, "hpc-job-mapping")
			require.NotNil(t, vol.HostPath)
			assert.Equal(t, tc.expected, vol.HostPath.Path)
			assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{
				Name: "hpc-job-mapping", MountPath: tc.expected, ReadOnly: true,
			})
		})
	}
}

func TestDCGMExporterUserEnvOverridesOperatorEnv(t *testing.T) {
	listen := corev1.EnvVar{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"}
	kubernetes := corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"}
	collectors := corev1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/default-counters.csv"}
	nodeName := corev1.EnvVar{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
	}}
	dra := corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"}
	watch := corev1.EnvVar{Name: "DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH", Value: "true"}

	tests := map[string]struct {
		env  []nvidiav1.EnvVar
		want []corev1.EnvVar
	}{
		"operator variable": {
			env: []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"}},
			want: []corev1.EnvVar{kubernetes, collectors, nodeName, dra, watch,
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"},
			},
		},
		"variable set from a field reference": {
			env: []nvidiav1.EnvVar{{Name: "NODE_NAME", Value: "node-a"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, dra, watch,
				{Name: "NODE_NAME", Value: "node-a"},
			},
		},
		"new variable": {
			env: []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, nodeName, dra, watch,
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
			},
		},
		"collectors use a directory built from its previous value": {
			env: []nvidiav1.EnvVar{
				{Name: "COUNTER_DIR", Value: "/etc"},
				{Name: "COUNTER_DIR", Value: "$(COUNTER_DIR)/dcgm-exporter"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_DIR)/custom.csv"},
			},
			want: []corev1.EnvVar{listen, kubernetes, nodeName, dra, watch,
				{Name: "COUNTER_DIR", Value: "/etc"},
				{Name: "COUNTER_DIR", Value: "$(COUNTER_DIR)/dcgm-exporter"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_DIR)/custom.csv"},
			},
		},
		// The kubelet expands $(COUNTER_FILE) only if COUNTER_FILE comes earlier in the list.
		"override refers to an earlier user variable": {
			env: []nvidiav1.EnvVar{
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"},
			},
			want: []corev1.EnvVar{listen, kubernetes, nodeName, dra, watch,
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{Env: tc.env})

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)

			assert.Equal(t, tc.want, findDaemonSet(t, objs).Spec.Template.Spec.Containers[0].Env)
		})
	}
}

func TestDCGMExporterServiceMonitorSkippedWithoutCRD(t *testing.T) {
	s := newTestDCGMExporterState(t, false) // ServiceMonitor CRD not served
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.ServiceMonitorConfig{Enabled: new(true)},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	assert.Equal(t, 0, kindCounts(objs)["ServiceMonitor"],
		"ServiceMonitor must be skipped when the Prometheus Operator CRD is absent")
}

func TestDCGMExporterServiceMonitorRendered(t *testing.T) {
	s := newTestDCGMExporterState(t, true) // ServiceMonitor CRD served
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.ServiceMonitorConfig{
			Enabled:  new(true),
			Interval: "15s",
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	sm := findByKind(objs, "ServiceMonitor")
	require.NotNil(t, sm, "ServiceMonitor must render when the CRD is served and it is enabled")
	assert.Equal(t, "nvidia-dcgm-exporter-dra", sm.GetName())
}

// newTestDCGMExporterSyncState returns the exporter state with a client that can store
// every object it renders, for tests that call Sync. Optional funcs intercept client calls.
func newTestDCGMExporterSyncState(t *testing.T, serviceMonitorCRD bool, funcs ...interceptor.Funcs) (State, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		appsv1.AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme, resourcev1.AddToScheme,
		nvidiav1alpha1.AddToScheme, promv1.AddToScheme, apiextensionsv1.AddToScheme,
	} {
		require.NoError(t, add(scheme))
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(restMapperWithServiceMonitor(serviceMonitorCRD))
	if serviceMonitorCRD {
		builder = builder.WithObjects(&apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: consts.ServiceMonitorCRDName},
		})
	}
	for _, f := range funcs {
		builder = builder.WithInterceptorFuncs(f)
	}
	k8sClient := builder.Build()
	s, err := NewStateDCGMExporter(k8sClient, "test-operator", scheme, dcgmExporterManifestDir)
	require.NoError(t, err)
	return s, k8sClient
}

// TestDCGMExporterSyncWithoutServiceMonitorCRD covers the default install, where the
// ServiceMonitor is disabled and the Prometheus Operator CRDs may not exist.
func TestDCGMExporterSyncWithoutServiceMonitorCRD(t *testing.T) {
	// Without the CRD, reading a ServiceMonitor would repeat API discovery on every reconcile.
	s, _ := newTestDCGMExporterSyncState(t, false, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			_, typed := obj.(*promv1.ServiceMonitor)
			if typed || obj.GetObjectKind().GroupVersionKind().Kind == "ServiceMonitor" {
				t.Errorf("read ServiceMonitor %s without its CRD", key)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
	})

	_, err := s.Sync(t.Context(), cr, draSupportedCatalog())
	require.NoError(t, err)
}

func TestDCGMExporterDisabledMonitorLookup(t *testing.T) {
	for _, lookupErr := range []error{&meta.NoKindMatchError{GroupKind: serviceMonitorGVK.GroupKind()}, assert.AnError} {
		s, _ := newTestDCGMExporterSyncState(t, true, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == dcgmExporterServiceMonitorName {
					if _, ok := obj.(*promv1.ServiceMonitor); ok || obj.GetObjectKind().GroupVersionKind() == serviceMonitorGVK {
						return lookupErr
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		cr := exporterCR(&nvidiav1.DCGMExporterSpec{
			Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
		})
		_, err := s.Sync(t.Context(), cr, draSupportedCatalog())
		if meta.IsNoMatchError(lookupErr) {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, lookupErr)
		}
	}
}

// TestDCGMExporterRemovesDisabledServiceMonitor checks that disabling scraping, or removing
// the serviceMonitor block, removes the Operator's monitor and keeps one managed by the user.
func TestDCGMExporterRemovesDisabledServiceMonitor(t *testing.T) {
	disable := map[string]func(*nvidiav1.DCGMExporterSpec){
		"disabled":      func(spec *nvidiav1.DCGMExporterSpec) { spec.ServiceMonitor.Enabled = new(false) },
		"block removed": func(spec *nvidiav1.DCGMExporterSpec) { spec.ServiceMonitor = nil },
	}
	for name, turnOff := range disable {
		t.Run(name, func(t *testing.T) { testRemovesDisabledServiceMonitor(t, turnOff) })
	}
}

func testRemovesDisabledServiceMonitor(t *testing.T, turnOff func(*nvidiav1.DCGMExporterSpec)) {
	const namespace = "test-operator"

	s, k8sClient := newTestDCGMExporterSyncState(t, true)

	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository:     "nvcr.io/nvidia/k8s",
		Image:          "dcgm-exporter",
		Version:        "4.9.0",
		ServiceMonitor: &nvidiav1.ServiceMonitorConfig{Enabled: new(true)},
	})
	cr.UID = "exporter-owner"
	ctx := t.Context()
	catalog := draSupportedCatalog()

	_, err := s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	key := client.ObjectKey{Namespace: namespace, Name: dcgmExporterServiceMonitorName}
	owned := &promv1.ServiceMonitor{}
	require.NoError(t, k8sClient.Get(ctx, key, owned))
	require.True(t, metav1.IsControlledBy(owned, cr))

	// Leave the exporter running and disable only the ServiceMonitor.
	turnOff(cr.Spec.DCGMExporter)
	_, err = s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &promv1.ServiceMonitor{})))
	require.NoError(t, k8sClient.Get(ctx, key, &appsv1.DaemonSet{}))

	// A manually managed monitor with the same name is left alone on later reconciles,
	// even when it carries the state label: only the controller reference makes it ours.
	manual := &promv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name: dcgmExporterServiceMonitorName, Namespace: namespace,
			Labels: map[string]string{consts.StateLabel: s.Name()},
		},
		Spec: owned.Spec,
	}
	require.NoError(t, k8sClient.Create(ctx, manual))
	_, err = s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	remaining := &promv1.ServiceMonitor{}
	require.NoError(t, k8sClient.Get(ctx, key, remaining))
	assert.Equal(t, manual, remaining)
}

// TestDCGMExporterDisabledRemovesServiceMonitor checks that turning the whole exporter off
// removes its ServiceMonitor. The test RESTMapper knows only ServiceMonitor, so the other
// state objects are not checked here.
func TestDCGMExporterDisabledRemovesServiceMonitor(t *testing.T) {
	s, k8sClient := newTestDCGMExporterSyncState(t, true)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository:     "nvcr.io/nvidia/k8s",
		Image:          "dcgm-exporter",
		Version:        "4.9.0",
		ServiceMonitor: &nvidiav1.ServiceMonitorConfig{Enabled: new(true)},
	})
	cr.UID = "exporter-owner"
	ctx := t.Context()
	catalog := draSupportedCatalog()
	key := client.ObjectKey{Namespace: "test-operator", Name: dcgmExporterServiceMonitorName}

	_, err := s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, key, &promv1.ServiceMonitor{}))

	cr.Spec.DCGMExporter.Enabled = new(false)
	_, err = s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &promv1.ServiceMonitor{})))
}

// TestDCGMExporterServiceMonitorDeleteError checks that a failed delete keeps the state
// NotReady, and that a conflict, when the monitor changed, is not an error.
func TestDCGMExporterServiceMonitorDeleteError(t *testing.T) {
	gr := schema.GroupResource{Group: "monitoring.coreos.com", Resource: "servicemonitors"}
	testCases := map[string]struct {
		deleteErr error
		wantErr   string
	}{
		"failed delete":    {deleteErr: apierrors.NewInternalError(assert.AnError), wantErr: "failed to remove disabled dcgm-exporter ServiceMonitor"},
		"replaced monitor": {deleteErr: apierrors.NewConflict(gr, dcgmExporterServiceMonitorName, assert.AnError)},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			var attempted bool
			s, k8sClient := newTestDCGMExporterSyncState(t, true, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*unstructured.Unstructured); ok && obj.GetObjectKind().GroupVersionKind().Kind == "ServiceMonitor" {
						attempted = true
						options := (&client.DeleteOptions{}).ApplyOptions(opts)
						require.NotNil(t, options.Preconditions)
						require.NotEmpty(t, obj.GetUID())
						require.Equal(t, new(obj.GetUID()), options.Preconditions.UID)
						require.Equal(t, new(obj.GetResourceVersion()), options.Preconditions.ResourceVersion)
						return tc.deleteErr
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
				ServiceMonitor: &nvidiav1.ServiceMonitorConfig{Enabled: new(true)},
			})
			cr.UID = "exporter-owner"
			_, err := s.Sync(t.Context(), cr, draSupportedCatalog())
			require.NoError(t, err)

			monitor := &promv1.ServiceMonitor{}
			key := client.ObjectKey{Namespace: "test-operator", Name: dcgmExporterServiceMonitorName}
			require.NoError(t, k8sClient.Get(t.Context(), key, monitor))
			monitor.UID = "stored-monitor"
			require.NoError(t, k8sClient.Update(t.Context(), monitor))

			cr.Spec.DCGMExporter.ServiceMonitor.Enabled = new(false)
			syncState, err := s.Sync(t.Context(), cr, draSupportedCatalog())
			require.True(t, attempted)
			assert.Equal(t, SyncState(SyncStateNotReady), syncState)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestDCGMExporterServiceMonitorRelabelings(t *testing.T) {
	s := newTestDCGMExporterState(t, true)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.ServiceMonitorConfig{
			Enabled: new(true),
			Relabelings: []*promv1.RelabelConfig{{
				Action:       "replace",
				Regex:        "(.*)",
				SourceLabels: []promv1.LabelName{"__meta_kubernetes_pod_node_name"},
				TargetLabel:  "instance",
			}},
			MetricRelabelings: []*promv1.RelabelConfig{{
				Action:       "replace",
				Regex:        "(.+)",
				SourceLabels: []promv1.LabelName{"exported_namespace"},
				TargetLabel:  "namespace",
			}},
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	sm := findByKind(objs, "ServiceMonitor")
	require.NotNil(t, sm)

	endpoints, _, err := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
	require.NoError(t, err)
	require.Len(t, endpoints, 1)
	endpoint := endpoints[0].(map[string]any)

	relabelings, ok := endpoint["relabelings"].([]any)
	require.True(t, ok, "relabelings must be rendered")
	require.Len(t, relabelings, 1)
	assert.Equal(t, "instance", relabelings[0].(map[string]any)["targetLabel"])

	metricRelabelings, ok := endpoint["metricRelabelings"].([]any)
	require.True(t, ok, "metricRelabelings must be rendered")
	require.Len(t, metricRelabelings, 1)
	assert.Equal(t, "namespace", metricRelabelings[0].(map[string]any)["targetLabel"])
}

func TestDCGMExporterServiceAnnotations(t *testing.T) {
	cases := map[string]struct {
		annotations map[string]string
		expected    map[string]string
	}{
		"default annotations": {
			expected: map[string]string{"prometheus.io/scrape": "true"},
		},
		"merge custom annotations": {
			annotations: map[string]string{
				"prometheus.io/port": "9500",
				"prometheus.io/path": "/metrics",
			},
			expected: map[string]string{
				"prometheus.io/scrape": "true",
				"prometheus.io/port":   "9500",
				"prometheus.io/path":   "/metrics",
			},
		},
		"override default scrape annotation": {
			annotations: map[string]string{"prometheus.io/scrape": "false"},
			expected:    map[string]string{"prometheus.io/scrape": "false"},
		},
		"override default scrape annotation with empty value": {
			annotations: map[string]string{"prometheus.io/scrape": ""},
			expected:    map[string]string{"prometheus.io/scrape": ""},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			podAnnotations := map[string]string{"prometheus.io/port": "9600"}
			spec := &nvidiav1.DCGMExporterSpec{Annotations: podAnnotations}
			if tc.annotations != nil {
				spec.ServiceSpec = &nvidiav1.DCGMExporterServiceConfig{Annotations: tc.annotations}
			}
			cr := exporterCR(spec)
			for range 2 {
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				svc := findByKind(objs, "Service")
				require.NotNil(t, svc)
				assert.Equal(t, tc.expected, svc.GetAnnotations())
				assert.Equal(t, podAnnotations, findDaemonSet(t, objs).Spec.Template.Annotations)
			}
		})
	}
}

func TestDCGMExporterServiceType(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceSpec: &nvidiav1.DCGMExporterServiceConfig{
			Type:                  corev1.ServiceTypeNodePort,
			InternalTrafficPolicy: ptr.To(corev1.ServiceInternalTrafficPolicyLocal),
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	svc := findByKind(objs, "Service")
	require.NotNil(t, svc)
	svcType, _, _ := unstructured.NestedString(svc.Object, "spec", "type")
	assert.Equal(t, "NodePort", svcType)
	itpValue, _, _ := unstructured.NestedString(svc.Object, "spec", "internalTrafficPolicy")
	assert.Equal(t, "Local", itpValue)
}
