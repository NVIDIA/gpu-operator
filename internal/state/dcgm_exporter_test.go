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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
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
	// Exporters before 4.10 take their settings from env vars, as on main.
	t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:4.9.0")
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
	assert.Contains(t, ds.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics",
	}, "the ConfigMap key is projected into its parent directory without subPath")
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
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		HPCJobMapping: &nvidiav1.DCGMExporterHPCJobMappingConfig{Enabled: new(true)},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	env := envMap(ds.Spec.Template.Spec.Containers[0].Env)
	assert.Equal(t, "/var/lib/dcgm-exporter/job-mapping", env["DCGM_HPC_JOB_MAPPING_DIR"])
	vol := findVolume(t, ds, "hpc-job-mapping")
	require.NotNil(t, vol.HostPath)
	assert.Equal(t, "/var/lib/dcgm-exporter/job-mapping", vol.HostPath.Path)
}

func TestDCGMExporterUserEnvOverridesTemplateEnv(t *testing.T) {
	listen := corev1.EnvVar{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"}
	kubernetes := corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"}
	collectors := corev1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/default-counters.csv"}
	nodeName := corev1.EnvVar{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
	}}
	dra := corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"}

	tests := map[string]struct {
		version string
		env     []nvidiav1.EnvVar
		want    []corev1.EnvVar
	}{
		"template variable": {
			env: []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"}},
			want: []corev1.EnvVar{kubernetes, collectors, nodeName, dra,
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"}},
		},
		"variable set from a field reference": {
			env: []nvidiav1.EnvVar{{Name: "NODE_NAME", Value: "node-a"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, dra,
				{Name: "NODE_NAME", Value: "node-a"}},
		},
		"new variable": {
			env: []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, nodeName, dra,
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"}},
		},
		// The kubelet expands $(COUNTER_FILE) only if COUNTER_FILE comes earlier in the list.
		"override refers to an earlier user variable": {
			env: []nvidiav1.EnvVar{
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"},
			},
			want: []corev1.EnvVar{listen, kubernetes, nodeName, dra,
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"}},
		},
		"variable listed twice": {
			env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "20000"},
			},
			want: []corev1.EnvVar{listen, kubernetes, collectors, nodeName, dra,
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "20000"}},
		},
		// Exporters from 4.10 get the listener from the generated config, and the config
		// file setting stays last so nothing after it can replace it.
		"exporter that reads the generated config": {
			version: "4.10.0",
			env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"},
				{Name: "NODE_NAME", Value: "node-a"},
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
			},
			want: []corev1.EnvVar{
				{Name: "NODE_NAME", Value: "node-a"},
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
				{Name: dcgmexporter.ConfigFileEnvName, Value: dcgmexporter.ConfigFilePath},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			if tc.version != "" {
				t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:"+tc.version)
			}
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

// TestDCGMExporterConfigModes checks that exporters before 4.10 keep the manifest's env
// vars and /health probes, and that later exporters read the generated config file and
// use the health listener.
func TestDCGMExporterConfigModes(t *testing.T) {
	operatorEnv := []string{
		"DCGM_EXPORTER_LISTEN", "DCGM_EXPORTER_KUBERNETES", "DCGM_EXPORTER_COLLECTORS",
		"DCGM_REMOTE_HOSTENGINE_INFO", "DCGM_HPC_JOB_MAPPING_DIR", "KUBERNETES_ENABLE_DRA",
		"DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID",
		"DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX",
	}

	tests := map[string]struct {
		version     string
		hostNetwork bool
		wantLegacy  bool
	}{
		"4.9":                      {version: "4.9.0", wantLegacy: true},
		"4.9 on the host network":  {version: "4.9.0", hostNetwork: true, wantLegacy: true},
		"4.10":                     {version: "4.10.0"},
		"4.10 on the host network": {version: "4.10.0", hostNetwork: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				Repository:      "nvcr.io/nvidia/k8s",
				Image:           "dcgm-exporter",
				Version:         test.version,
				HostNetwork:     &test.hostNetwork,
				EnablePodLabels: new(true),
				HPCJobMapping:   &nvidiav1.DCGMExporterHPCJobMappingConfig{Enabled: new(true)},
				Env: []nvidiav1.EnvVar{
					{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"},
					{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
					{Name: dcgmexporter.ConfigFileEnvName, Value: "/custom.yaml"},
				},
			})
			cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)
			ds := findDaemonSet(t, objs)
			container := ds.Spec.Template.Spec.Containers[0]
			require.Equal(t, test.hostNetwork, ds.Spec.Template.Spec.HostNetwork)
			env := map[string]string{}
			for _, e := range container.Env {
				env[e.Name] = e.Value
			}
			require.Equal(t, "10000", env["DCGM_EXPORTER_INTERVAL"], "other user env vars must reach the exporter")
			configMap := findByKind(objs, "ConfigMap")

			if test.wantLegacy {
				require.Nil(t, configMap)
				require.Equal(t, "nvidia-dcgm-dra:5555", env["DCGM_REMOTE_HOSTENGINE_INFO"])
				require.Equal(t, "true", env["KUBERNETES_ENABLE_DRA"])
				require.Equal(t, ":9500", env["DCGM_EXPORTER_LISTEN"])
				require.Equal(t, "/custom.yaml", env[dcgmexporter.ConfigFileEnvName])
				require.NotContains(t, ds.Spec.Template.Annotations, dcgmexporter.ConfigHashAnnotation)
				require.Equal(t, []corev1.ContainerPort{{Name: "metrics", ContainerPort: 9400}}, container.Ports)
				require.Equal(t, "/health", container.StartupProbe.HTTPGet.Path)
				require.Equal(t, intstr.FromInt32(9400), container.ReadinessProbe.HTTPGet.Port)
				return
			}

			for _, name := range operatorEnv {
				require.NotContains(t, env, name, "env var %s overrides the config file", name)
			}
			// The user's config file would replace the generated one.
			last := container.Env[len(container.Env)-1]
			require.Equal(t, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: dcgmexporter.ConfigFilePath}, last)
			for _, e := range container.Env[:len(container.Env)-1] {
				require.NotEqual(t, dcgmexporter.ConfigFileEnvName, e.Name)
			}

			require.NotNil(t, configMap)
			require.Equal(t, dcgmexporter.ConfigMapName, configMap.GetName())
			data, _, err := unstructured.NestedString(configMap.Object, "data", dcgmexporter.ConfigFileName)
			require.NoError(t, err)
			expected, err := dcgmexporter.RenderConfig(cr.Spec.DCGMExporter, dcgmexporter.RenderOptions{
				HostEngine: "nvidia-dcgm-dra:5555", HostNetwork: test.hostNetwork, DRA: true,
			})
			require.NoError(t, err)
			require.Equal(t, string(expected), data)
			require.Equal(t, dcgmexporter.ConfigHash(expected), ds.Spec.Template.Annotations[dcgmexporter.ConfigHashAnnotation])

			require.Equal(t, []corev1.ContainerPort{
				{Name: "metrics", ContainerPort: 9400},
				{Name: "health", ContainerPort: 9401},
			}, container.Ports)
			host := ""
			if test.hostNetwork {
				host = "127.0.0.1"
			}
			healthGet := func(path string) corev1.ProbeHandler {
				return corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString("health"), Host: host}}
			}
			require.Equal(t, &corev1.Probe{ProbeHandler: healthGet("/healthz"), PeriodSeconds: 5, FailureThreshold: 60}, container.StartupProbe)
			require.Equal(t, &corev1.Probe{ProbeHandler: healthGet("/healthz"), PeriodSeconds: 5}, container.LivenessProbe)
			require.Equal(t, &corev1.Probe{ProbeHandler: healthGet("/readyz")}, container.ReadinessProbe)
		})
	}
}

// TestDCGMExporterGeneratedConfigMap checks that Sync writes and deletes the generated
// exporter config only when the GPUCluster controls the ConfigMap.
func TestDCGMExporterGeneratedConfigMap(t *testing.T) {
	const namespace = "test-operator"
	stale := map[string]string{dcgmexporter.ConfigFileName: "stale"}
	key := client.ObjectKey{Namespace: namespace, Name: dcgmexporter.ConfigMapName}

	tests := map[string]struct {
		disabled bool
		version  string
		owned    bool
		existing bool
		args     []string
		wantErr  string
		// want is the ConfigMap left afterwards: generated, unchanged or absent.
		want string
	}{
		"4.10 creates it":               {version: "4.10.0", want: "generated"},
		"4.10 refuses a user ConfigMap": {version: "4.10.0", existing: true, wantErr: "already exists and is not controlled", want: "unchanged"},
		"4.10 refuses a listen arg": {
			version: "4.10.0", args: []string{"-a", ":9600"}, wantErr: `remove the dcgm-exporter arg "-a"`, want: "absent",
		},
		"4.10 updates an owned one only if its UID is unchanged": {
			version: "4.10.0", existing: true, owned: true, want: "generated",
		},
		"4.9 deletes an owned one":      {version: "4.9.0", existing: true, owned: true, want: "absent"},
		"4.9 keeps a user ConfigMap":    {version: "4.9.0", existing: true, want: "unchanged"},
		"disabled deletes an owned one": {disabled: true, existing: true, owned: true, want: "absent"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				Enabled: new(!test.disabled), Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: test.version,
				Args: test.args,
			})
			cr.UID = "gpu-cluster-uid"

			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{
				appsv1.AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme, resourcev1.AddToScheme, nvidiav1alpha1.AddToScheme,
			} {
				require.NoError(t, add(scheme))
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(restMapperWithServiceMonitor(false))
			if test.existing {
				existing := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: "configmap-uid"}, Data: stale,
				}
				if test.owned {
					existing.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: "nvidia.com/v1alpha1", Kind: "GPUCluster", Name: cr.Name, UID: cr.UID, Controller: new(true),
					}}
				}
				builder = builder.WithObjects(existing)
			}
			// The fake client ignores UIDs, so record the one that the API server would check.
			var updatedUID types.UID
			k8sClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if obj.GetName() == key.Name {
						updatedUID = obj.GetUID()
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			s, err := NewStateDCGMExporter(k8sClient, namespace, scheme, dcgmExporterManifestDir)
			require.NoError(t, err)

			_, err = s.Sync(context.Background(), cr, draSupportedCatalog())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				// The exporter is not deployed with a config it cannot write.
				require.True(t, apierrors.IsNotFound(k8sClient.Get(context.Background(),
					client.ObjectKey{Namespace: namespace, Name: "nvidia-dcgm-exporter-dra"}, &appsv1.DaemonSet{})))
			} else {
				require.NoError(t, err)
			}

			actual := &corev1.ConfigMap{}
			err = k8sClient.Get(context.Background(), key, actual)
			switch test.want {
			case "absent":
				require.True(t, apierrors.IsNotFound(err), "ConfigMap must be absent, got %v", err)
			case "unchanged":
				require.NoError(t, err)
				require.Equal(t, stale, actual.Data)
				require.Empty(t, actual.OwnerReferences)
			default:
				require.NoError(t, err)
				require.NotEqual(t, stale, actual.Data)
				require.Contains(t, actual.Data[dcgmexporter.ConfigFileName], "listen_health")
				require.True(t, metav1.IsControlledBy(actual, cr), "the GPUCluster must control the ConfigMap")
				if test.existing {
					require.Equal(t, types.UID("configmap-uid"), updatedUID)
				}
			}
		})
	}
}
