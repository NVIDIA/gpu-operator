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
	"strings"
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
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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

// newTestDCGMExporterState prepares an exporter state for manifest rendering tests.
func newTestDCGMExporterState(t *testing.T, serviceMonitorCRD bool) *configurableState {
	t.Helper()
	t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0")
	client := fake.NewClientBuilder().
		WithRESTMapper(restMapperWithServiceMonitor(serviceMonitorCRD)).
		Build()
	s, err := NewStateDCGMExporter(client, "test-operator", runtime.NewScheme(), dcgmExporterManifestDir)
	require.NoError(t, err)
	return s.(*configurableState)
}

// exporterCR returns a sample CR with dcgm-exporter enabled and the given exporter spec.
func exporterCR(spec *nvidiav1.DCGMExporterSpec) *nvidiav1alpha1.GPUCluster {
	cr := sampleGPUCluster()
	cr.Spec.DCGMExporter = spec
	return cr
}

// TestDCGMExporterEnabledByDefault checks that an unset enable flag still creates the GPUCluster exporter.
func TestDCGMExporterEnabledByDefault(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	// Enabled nil -> enabled by default for the exporter.
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.10.0"})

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
	assert.Equal(t, "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0", ctr.Image)
	env := envMap(ctr.Env)
	assert.Equal(t, dcgmexporter.ConfigFilePath, env[dcgmexporter.ConfigFileEnvName])
	assert.NotContains(t, env, "DCGM_EXPORTER_LISTEN")
	assert.NotContains(t, env, "DCGM_EXPORTER_COLLECTORS")
	assert.NotContains(t, env, "KUBERNETES_ENABLE_DRA")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID")
	config := exporterConfig(t, objs)
	assert.Contains(t, config, "file: /etc/dcgm-exporter/default-counters.csv")
	assert.Contains(t, config, "mode: kubernetes")
	assert.Equal(t, config, ds.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation])
	configVolume := findVolume(t, ds, dcgmexporter.ConfigVolumeName)
	require.NotNil(t, configVolume.DownwardAPI)
	require.Len(t, configVolume.DownwardAPI.Items, 1)
	assert.Equal(t, dcgmexporter.ConfigFileName, configVolume.DownwardAPI.Items[0].Path)
	require.NotNil(t, configVolume.DownwardAPI.Items[0].FieldRef)
	assert.Equal(t, "metadata.annotations['"+dcgmexporter.ConfigAnnotation+"']", configVolume.DownwardAPI.Items[0].FieldRef.FieldPath)
	assert.Nil(t, configVolume.ConfigMap)
	// Embedded engine: no remote host-engine env.
	_, hasRemote := env["DCGM_REMOTE_HOSTENGINE_INFO"]
	assert.False(t, hasRemote, "exporter must run embedded when standalone DCGM is disabled")
	assert.NotContains(t, ds.Spec.Template.Annotations, "nvidia.com/dcgm-exporter-config-hash")
	assert.Equal(t, int32(9401), ctr.Ports[1].ContainerPort)
	assert.Equal(t, dcgmexporter.HealthPortName, ctr.ReadinessProbe.HTTPGet.Port.String())
	assert.Equal(t, "/readyz", ctr.ReadinessProbe.HTTPGet.Path)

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

// TestDCGMExporterRemoteEngineWhenDCGMEnabled checks that standalone DCGM is selected through its Service.
func TestDCGMExporterRemoteEngineWhenDCGMEnabled(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{})
	cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	env := envMap(ds.Spec.Template.Spec.Containers[0].Env)
	assert.NotContains(t, env, "DCGM_REMOTE_HOSTENGINE_INFO")
	assert.Contains(t, exporterConfig(t, objs), "hostengine: nvidia-dcgm-dra:5555")
}

// TestDCGMExporterPodMetadataEnrichment checks which Pod metadata settings reach the exporter YAML.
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
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID")
	config := exporterConfig(t, objs)
	assert.Contains(t, config, "pod_uid: true")
	assert.Contains(t, config, "allow:\n      - ^app$\n      - ^team$")
}

// TestDCGMExporterCustomMetricsConfig checks that the mounted CSV is selected by the generated YAML.
func TestDCGMExporterCustomMetricsConfig(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "custom-dcgm-exporter-metrics"},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Contains(t, exporterConfig(t, objs), "file: /etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv")
	mount := findVolumeMountByName(ds.Spec.Template.Spec.Containers[0].VolumeMounts, "metrics-config")
	require.NotNil(t, mount)
	assert.Equal(t, "/etc/dcgm-exporter/operator/metrics", mount.MountPath)
	assert.Empty(t, mount.SubPath)

	vol := findVolume(t, ds, "metrics-config")
	require.NotNil(t, vol.ConfigMap)
	assert.Equal(t, "custom-dcgm-exporter-metrics", vol.ConfigMap.Name)
	assert.Equal(t, []corev1.KeyToPath{{Key: "dcgm-metrics.csv", Path: "dcgm-metrics.csv"}}, vol.ConfigMap.Items)
	assert.Contains(t, ds.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics",
	}, "the ConfigMap key is projected into its parent directory without subPath")
}

// TestDCGMExporterCollectorOverrides checks that GPUCluster keeps user collector settings and still mounts the custom CSV.
func TestDCGMExporterCollectorOverrides(t *testing.T) {
	state := newTestDCGMExporterState(t, false)
	spec := &nvidiav1.DCGMExporterSpec{
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "counters"},
		Args:          []string{"--collectors=/user/flags.csv"},
		Env: []nvidiav1.EnvVar{
			{Name: "METRICS_DIR", Value: "/etc/dcgm-exporter/operator/metrics"},
			{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(METRICS_DIR)/dcgm-metrics.csv"},
		},
	}

	objects, err := state.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
	require.NoError(t, err)

	container := findDaemonSet(t, objects).Spec.Template.Spec.Containers[0]
	assert.Equal(t, spec.Args, container.Args)
	// Kubelet expands references to earlier variables in the environment list.
	var collectorEnv []corev1.EnvVar
	for _, env := range container.Env {
		if env.Name == "METRICS_DIR" || env.Name == "DCGM_EXPORTER_COLLECTORS" {
			collectorEnv = append(collectorEnv, env)
		}
	}
	assert.Equal(t, []corev1.EnvVar{
		{Name: "METRICS_DIR", Value: "/etc/dcgm-exporter/operator/metrics"},
		{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(METRICS_DIR)/dcgm-metrics.csv"},
	}, collectorEnv)

	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{
		Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics",
	})
}

// TestDCGMExporterHPCJobMapping checks that the job mapping directory reaches the config and the Pod.
func TestDCGMExporterHPCJobMapping(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		HPCJobMapping: &nvidiav1.DCGMExporterHPCJobMappingConfig{
			Enabled:   new(true),
			Directory: "/run/nvidia/dcgm-job-mapping",
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Contains(t, exporterConfig(t, objs), "mapping_dir: /run/nvidia/dcgm-job-mapping")
	assert.NotContains(t, envMap(ds.Spec.Template.Spec.Containers[0].Env), "DCGM_HPC_JOB_MAPPING_DIR")
	vol := findVolume(t, ds, "hpc-job-mapping")
	require.NotNil(t, vol.HostPath)
	assert.Equal(t, "/run/nvidia/dcgm-job-mapping", vol.HostPath.Path)
}

// TestDCGMExporterConfigAnnotationExcludesMetricsConfigMapSelection checks that selecting a
// different ConfigMap does not change the generated file when the mounted path is the same.
func TestDCGMExporterConfigAnnotationExcludesMetricsConfigMapSelection(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	firstCR := exporterCR(&nvidiav1.DCGMExporterSpec{
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "csv-one"},
	})
	secondCR := exporterCR(&nvidiav1.DCGMExporterSpec{
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "csv-two"},
	})

	firstObjects, err := s.getManifestObjects(context.Background(), firstCR, draSupportedCatalog())
	require.NoError(t, err)
	secondObjects, err := s.getManifestObjects(context.Background(), secondCR, draSupportedCatalog())
	require.NoError(t, err)
	firstDS := findDaemonSet(t, firstObjects)
	secondDS := findDaemonSet(t, secondObjects)
	assert.Equal(t,
		firstDS.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation],
		secondDS.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation],
		"changing the selected CSV ConfigMap does not change generated config YAML")
	assert.NotEqual(t,
		findVolume(t, firstDS, "metrics-config").ConfigMap.Name,
		findVolume(t, secondDS, "metrics-config").ConfigMap.Name)
}

// TestDCGMExporterConfigAnnotationTracksSettings checks whether the rendered Pod template carries
// the same config when settings stay the same and a new config when settings change.
func TestDCGMExporterConfigAnnotationTracksSettings(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	render := func(spec *nvidiav1.DCGMExporterSpec) string {
		objs, err := s.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
		require.NoError(t, err)
		ds := findDaemonSet(t, objs)
		return ds.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation]
	}

	first := render(&nvidiav1.DCGMExporterSpec{})
	same := render(&nvidiav1.DCGMExporterSpec{})
	changed := render(&nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true)})
	assert.Equal(t, first, same, "identical generated YAML keeps the Pod template stable")
	assert.NotEqual(t, first, changed)
	assert.Contains(t, changed, "enabled: true")
}

// TestDCGMExporterSyncPreservesCollectorConfigMap checks that both startup and cleanup preserve
// the user's ConfigMap at the old exporter name.
func TestDCGMExporterSyncPreservesCollectorConfigMap(t *testing.T) {
	const namespace = "test-operator"
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		appsv1.AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme,
		resourcev1.AddToScheme, nvidiav1alpha1.AddToScheme,
	} {
		require.NoError(t, add(scheme))
	}

	collector := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nvidia-dcgm-exporter-config",
			Namespace: namespace,
			Labels:    map[string]string{"owner": "user"},
		},
		Data: map[string]string{
			"dcgm-metrics.csv": "DCGM_FI_DEV_GPU_UTIL, gauge, GPU utilization.",
		},
	}
	// Serve both kinds so disabling the exporter exercises the real cleanup path.
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion, appsv1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	mapper.Add(appsv1.SchemeGroupVersion.WithKind("DaemonSet"), meta.RESTScopeNamespace)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mapper).
		WithObjects(collector.DeepCopy()).
		Build()
	state, err := NewStateDCGMExporter(k8sClient, namespace, scheme, dcgmExporterManifestDir)
	require.NoError(t, err)

	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository:    "nvcr.io/nvidia/k8s",
		Image:         "dcgm-exporter",
		Version:       "4.10.0",
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: collector.Name},
	})
	cr.UID = "exporter-policy"
	catalog := draSupportedCatalog()
	daemonSetKey := types.NamespacedName{Namespace: namespace, Name: "nvidia-dcgm-exporter-dra"}
	collectorKey := types.NamespacedName{Namespace: namespace, Name: collector.Name}
	initial := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, collectorKey, initial))

	assertCollectorUnchanged := func() {
		t.Helper()
		retained := &corev1.ConfigMap{}
		require.NoError(t, k8sClient.Get(ctx, collectorKey, retained))
		assert.Equal(t, collector.Data, retained.Data)
		assert.Equal(t, collector.Labels, retained.Labels)
		assert.Equal(t, initial.ResourceVersion, retained.ResourceVersion)
		assert.Empty(t, retained.OwnerReferences)
	}

	_, err = state.Sync(ctx, cr, catalog)
	require.NoError(t, err)

	daemonSet := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(ctx, daemonSetKey, daemonSet))
	volume := findVolume(t, daemonSet, "metrics-config")
	require.NotNil(t, volume.ConfigMap)
	assert.Equal(t, collector.Name, volume.ConfigMap.Name)
	assertCollectorUnchanged()

	cr.Spec.DCGMExporter.Enabled = new(false)
	_, err = state.Sync(ctx, cr, catalog)
	require.NoError(t, err)

	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, daemonSetKey, &appsv1.DaemonSet{})),
		"disabling the exporter must remove its DaemonSet")
	assertCollectorUnchanged()
}

// TestDCGMExporterRejectsReservedOrOversizedPodAnnotations checks that invalid Pod annotations
// fail during rendering.
func TestDCGMExporterRejectsReservedOrOversizedPodAnnotations(t *testing.T) {
	for _, test := range []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{name: "reserved generated config key", annotations: map[string]string{dcgmexporter.ConfigAnnotation: "user-value"}, want: "reserved"},
		{
			name: "annotation size limit",
			annotations: map[string]string{
				"user.example/config": strings.Repeat("x", 300*1024),
			},
			want: "reduce exporter settings or other Pod annotations",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{Annotations: test.annotations})
			_, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.ErrorContains(t, err, test.want)
			assert.NotContains(t, err.Error(), "version: 2")
		})
	}
}

// TestDCGMExporterKubernetesExpandedAddressPassesThrough checks that the exporter receives the
// address argument unchanged.
func TestDCGMExporterKubernetesExpandedAddressPassesThrough(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{Args: []string{"--address=$(EXPORTER_LISTEN_ADDRESS)"}})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Equal(t, []string{"--address=$(EXPORTER_LISTEN_ADDRESS)"}, ds.Spec.Template.Spec.Containers[0].Args)
}

// TestDCGMExporterLoopbackOverridesUseLoopbackHealthProbes checks that the probes use loopback
// when the exporter uses host networking.
func TestDCGMExporterLoopbackOverridesUseLoopbackHealthProbes(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Env: []nvidiav1.EnvVar{{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"}},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.True(t, ds.Spec.Template.Spec.HostNetwork)
	assert.Equal(t, corev1.DNSClusterFirstWithHostNet, ds.Spec.Template.Spec.DNSPolicy)
	assert.Equal(t, "127.0.0.1", ds.Spec.Template.Spec.Containers[0].ReadinessProbe.HTTPGet.Host)
	assert.Contains(t, exporterConfig(t, objs), "listen_health: 127.0.0.1:9401")
}

// TestDCGMExporterRejectsManagedConfigOverrides checks that 4.10 settings cannot bypass the
// generated config and Service.
func TestDCGMExporterRejectsManagedConfigOverrides(t *testing.T) {
	for _, test := range []struct {
		name string
		spec *nvidiav1.DCGMExporterSpec
		want string
	}{
		{
			name: "config selector env",
			spec: &nvidiav1.DCGMExporterSpec{
				Env: []nvidiav1.EnvVar{{Name: dcgmexporter.ConfigFileEnvName}},
			},
			want: dcgmexporter.ConfigFileEnvName,
		},
		{name: "listener conflict", spec: &nvidiav1.DCGMExporterSpec{Args: []string{"--address", "127.0.0.1:9400"}}, want: "conflicts with the Operator Service"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			_, err := s.getManifestObjects(context.Background(), exporterCR(test.spec), draSupportedCatalog())
			require.ErrorContains(t, err, test.want)
		})
	}
}

// exporterConfig returns the generated config from the DaemonSet template for assertions.
func exporterConfig(t *testing.T, objs []*unstructured.Unstructured) string {
	t.Helper()
	daemonSet := findByKind(objs, "DaemonSet")
	require.NotNil(t, daemonSet)
	config, found, err := unstructured.NestedString(daemonSet.Object, "spec", "template", "metadata", "annotations", dcgmexporter.ConfigAnnotation)
	require.NoError(t, err)
	require.True(t, found)
	return config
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

// TestDCGMExporterServiceAnnotations checks that service defaults and Pod annotations stay separate.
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
				"prometheus.io/port": "9400",
				"prometheus.io/path": "/metrics",
			},
			expected: map[string]string{
				"prometheus.io/scrape": "true",
				"prometheus.io/port":   "9400",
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
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{Annotations: tc.annotations})
			for range 2 {
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				svc := findByKind(objs, "Service")
				require.NotNil(t, svc)
				assert.Equal(t, tc.expected, svc.GetAnnotations())
				podAnnotations := findDaemonSet(t, objs).Spec.Template.Annotations
				require.NotEmpty(t, podAnnotations[dcgmexporter.ConfigAnnotation])
				delete(podAnnotations, dcgmexporter.ConfigAnnotation)
				assert.Len(t, podAnnotations, len(tc.annotations))
				for key, value := range tc.annotations {
					assert.Contains(t, podAnnotations, key)
					assert.Equal(t, value, podAnnotations[key])
				}
			}
		})
	}
}

// TestDCGMExporterServiceType checks that the configured Service type and traffic policy reach the manifest.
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

// TestDCGMExporterLegacyPin checks the old health checks, collector path, and DRA settings for a
// 4.9 image.
func TestDCGMExporterLegacyPin(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	spec := &nvidiav1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "custom-metrics"},
		Env:           []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom/exporter.yaml"}},
	}

	objs, err := s.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
	require.NoError(t, err)

	pod := findDaemonSet(t, objs).Spec.Template
	ctr := pod.Spec.Containers[0]

	for _, probe := range []*corev1.Probe{ctr.StartupProbe, ctr.LivenessProbe, ctr.ReadinessProbe} {
		require.Equal(t, "/health", probe.HTTPGet.Path)
		require.Equal(t, 9400, probe.HTTPGet.Port.IntValue())
	}
	require.NotContains(t, pod.Annotations, dcgmexporter.ConfigAnnotation)
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: "/custom/exporter.yaml"})
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: dcgmexporter.CustomMetricsFilePath})
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"})

	for _, volume := range pod.Spec.Volumes {
		require.NotEqual(t, dcgmexporter.ConfigVolumeName, volume.Name)
	}
}
