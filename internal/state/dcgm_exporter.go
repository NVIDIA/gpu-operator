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
	"maps"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

const (
	// dcgmExporterImageEnvName is the fallback env var for the dcgm-exporter image when the
	// CR does not specify repository/image/version.
	dcgmExporterImageEnvName = "DCGM_EXPORTER_IMAGE"

	// dcgmRemoteHostEngine points dcgm-exporter at the standalone nvidia-dcgm-dra
	// hostengine Service (manifests/state-dcgm/0600_service.yaml).
	dcgmRemoteHostEngine = "nvidia-dcgm-dra:5555"

	dcgmExporterDefaultCollectors     = "/etc/dcgm-exporter/default-counters.csv"
	dcgmExporterCustomCollectors      = "/etc/dcgm-exporter/dcgm-metrics.csv"
	dcgmExporterDefaultKubeletRootDir = "/var/lib/kubelet"
	dcgmExporterDefaultJobMappingDir  = "/var/lib/dcgm-exporter/job-mapping"
)

func NewStateDCGMExporter(
	k8sClient client.Client,
	namespace string,
	scheme *runtime.Scheme,
	manifestDir string) (State, error) {

	skel, err := newStateSkel(k8sClient, namespace, scheme, manifestDir,
		"state-dcgm-exporter", "NVIDIA DCGM Exporter deployed in the cluster")
	if err != nil {
		return nil, err
	}
	return &configurableState{
		stateSkel: skel,
		isEnabled: func(cr *nvidiav1alpha1.GPUCluster) bool {
			return cr.Spec.DCGMExporter != nil && cr.Spec.DCGMExporter.IsEnabled()
		},
		imageOverride: func(cr *nvidiav1alpha1.GPUCluster) (string, string, string) {
			spec := cr.Spec.DCGMExporter
			return spec.Repository, spec.Image, spec.Version
		},
		imageEnvName:    dcgmExporterImageEnvName,
		buildRenderData: buildDCGMExporterRenderData,
	}, nil
}

func buildDCGMExporterRenderData(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster, imagePath, apiVersion, openshiftVersion string) (any, error) {
	spec := cr.Spec.DCGMExporter

	// When standalone DCGM is enabled the exporter targets it; otherwise it runs embedded.
	remoteHostEngine := ""
	if dcgmEnabled(cr) {
		remoteHostEngine = dcgmRemoteHostEngine
	}

	collectors := dcgmExporterDefaultCollectors
	metricsConfigName := ""
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		metricsConfigName = spec.MetricsConfig.Name
		collectors = dcgmExporterCustomCollectors
	}

	hpcJobMappingDir := ""
	if spec.IsHPCJobMappingEnabled() {
		hpcJobMappingDir = spec.GetHPCJobMappingDirectory()
		if hpcJobMappingDir == "" {
			hpcJobMappingDir = dcgmExporterDefaultJobMappingDir
		}
	}

	kubeletRootDir := cr.Spec.HostPaths.KubeletRootDir
	if kubeletRootDir == "" {
		kubeletRootDir = dcgmExporterDefaultKubeletRootDir
	}

	// Skip the ServiceMonitor when its CRD is absent so a default install without the
	// Prometheus Operator does not fail (matches the ClusterPolicy path).
	serviceMonitorEnabled := spec.ServiceMonitor != nil &&
		spec.ServiceMonitor.Enabled != nil && *spec.ServiceMonitor.Enabled
	if serviceMonitorEnabled && !serviceMonitorCRDServed(s.client) {
		log.FromContext(ctx).V(consts.LogLevelInfo).Info(
			"ServiceMonitor CRD not served; skipping dcgm-exporter ServiceMonitor creation")
		serviceMonitorEnabled = false
	}

	serviceType := "ClusterIP"
	serviceInternalTrafficPolicy := ""
	serviceAnnotations := map[string]string{"prometheus.io/scrape": "true"}
	if spec.ServiceSpec != nil {
		maps.Copy(serviceAnnotations, spec.ServiceSpec.Annotations)
		if spec.ServiceSpec.Type != "" {
			serviceType = string(spec.ServiceSpec.Type)
		}
		if spec.ServiceSpec.InternalTrafficPolicy != nil {
			serviceInternalTrafficPolicy = string(*spec.ServiceSpec.InternalTrafficPolicy)
		}
	}

	env := []corev1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
		{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"},
		{Name: "DCGM_EXPORTER_COLLECTORS", Value: collectors},
		{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
		}},
	}
	if remoteHostEngine != "" {
		env = append(env, corev1.EnvVar{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: remoteHostEngine})
	}
	if hpcJobMappingDir != "" {
		env = append(env, corev1.EnvVar{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: hpcJobMappingDir})
	}
	// The kubelet reports DRA-allocated devices as (pool, device) names rather
	// than GPU UUIDs, so the exporter needs the ResourceSlice informer to resolve
	// them. Without this the metrics carry no pod, namespace or container label.
	env = append(env, corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"})
	if spec.IsPodLabelsEnabled() {
		env = append(env, corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"})
	}
	if spec.IsPodUIDEnabled() {
		env = append(env, corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID", Value: "true"})
	}
	if len(spec.PodLabelAllowlistRegex) > 0 {
		env = append(env, corev1.EnvVar{
			Name:  "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX",
			Value: strings.Join(spec.PodLabelAllowlistRegex, ","),
		})
	}

	daemonsets := cr.Spec.Daemonsets
	return &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		Env:                          mergeEnv(env, spec.Env),
		HPCJobMappingDir:             hpcJobMappingDir,
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  spec.IsHostNetworkEnabled(),
		MetricsConfigName:            metricsConfigName,
		ServiceMonitorEnabled:        serviceMonitorEnabled,
		PodResourcesDir:              filepath.Join(kubeletRootDir, "pod-resources"),
		ServiceAnnotations:           serviceAnnotations,
		ServiceType:                  serviceType,
		ServiceInternalTrafficPolicy: serviceInternalTrafficPolicy,
	}, nil
}

// mergeEnv applies user env to the operator's env. Each operator variable the user also
// sets is dropped, and the user's variables follow in the order given, so the container
// never carries two entries with the same name. Keeping the user's order matters because
// the kubelet expands $(VAR) only from variables defined earlier in the list.
func mergeEnv(env []corev1.EnvVar, userEnv []nvidiav1.EnvVar) []corev1.EnvVar {
	userNames := make(map[string]bool, len(userEnv))
	for _, u := range userEnv {
		userNames[u.Name] = true
	}
	merged := make([]corev1.EnvVar, 0, len(env)+len(userEnv))
	for _, e := range env {
		if !userNames[e.Name] {
			merged = append(merged, e)
		}
	}
	// A name the user lists twice keeps its first position and its last value, so it
	// still appears once.
	userIndex := make(map[string]int, len(userEnv))
	for _, u := range userEnv {
		override := corev1.EnvVar{Name: u.Name, Value: u.Value}
		if i, ok := userIndex[u.Name]; ok {
			merged[i] = override
			continue
		}
		userIndex[u.Name] = len(merged)
		merged = append(merged, override)
	}
	return merged
}

// serviceMonitorCRDServed reports whether the cluster serves the monitoring.coreos.com
// ServiceMonitor kind (i.e. the Prometheus Operator CRDs are installed).
func serviceMonitorCRDServed(k8sClient client.Client) bool {
	_, err := k8sClient.RESTMapper().RESTMapping(
		schema.GroupKind{Group: "monitoring.coreos.com", Kind: "ServiceMonitor"}, "v1")
	return err == nil
}
