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
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
)

const (
	// dcgmExporterImageEnvName is the fallback env var for the dcgm-exporter image when the
	// CR does not specify repository/image/version.
	dcgmExporterImageEnvName = "DCGM_EXPORTER_IMAGE"

	// dcgmRemoteHostEngine points dcgm-exporter at the standalone nvidia-dcgm-dra
	// hostengine Service (manifests/state-dcgm/0600_service.yaml).
	dcgmRemoteHostEngine = "nvidia-dcgm-dra:5555"

	dcgmExporterDefaultCollectors     = "/etc/dcgm-exporter/default-counters.csv"
	dcgmExporterCustomCollectorsKey   = "dcgm-metrics.csv"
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
	return &dcgmExporterState{configurableState: &configurableState{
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
	}}, nil
}

// dcgmExporterState adds the ownership checks for the generated config ConfigMap.
// configurableState updates objects by name and never deletes one that stops being
// rendered, and the ConfigMap name may belong to a user.
type dcgmExporterState struct {
	*configurableState
}

// Sync refuses to overwrite a generated config ConfigMap that this GPUCluster does not
// control, and deletes an owned one that is no longer needed. It runs these checks before
// it changes any object, and syncs the objects itself instead of calling
// configurableState.Sync so that the update can require the checked ConfigMap UID.
func (s *dcgmExporterState) Sync(ctx context.Context, customResource any, infoCatalog InfoCatalog) (SyncState, error) {
	cr, ok := customResource.(*nvidiav1alpha1.GPUCluster)
	if !ok {
		return SyncStateError, fmt.Errorf("GPUCluster CR not provided as input to Sync()")
	}

	usesConfigFile := false
	if s.isEnabled(cr) {
		imagePath, err := s.imagePath(cr)
		if err != nil {
			return SyncStateNotReady, err
		}
		legacy, versionKnown := dcgmexporter.ImageMode(imagePath)
		usesConfigFile = !legacy
		if usesConfigFile && !versionKnown {
			log.FromContext(ctx).V(consts.LogLevelWarning).Info(dcgmexporter.UnknownVersionMessage, "image", imagePath)
		}
	}

	var configMapUID types.UID
	if usesConfigFile {
		if err := dcgmexporter.CheckArgs(cr.Spec.DCGMExporter.Args); err != nil {
			return SyncStateNotReady, err
		}
		uid, err := dcgmexporter.CheckConfigMapOwner(ctx, s.client, s.namespace, cr)
		if err != nil {
			return SyncStateNotReady, err
		}
		configMapUID = uid
	} else if err := dcgmexporter.DeleteOwnedConfigMap(ctx, s.client, s.namespace, cr); err != nil {
		return SyncStateNotReady, fmt.Errorf("failed to delete the generated dcgm-exporter config: %w", err)
	}

	objs, err := s.getManifestObjects(ctx, cr, infoCatalog)
	if err != nil {
		return SyncStateNotReady, fmt.Errorf("failed to create k8s objects from manifests: %w", err)
	}
	if len(objs) == 0 {
		return s.handleStateObjectsDeletion(ctx)
	}
	for _, obj := range objs {
		if obj.GetKind() == "ConfigMap" && obj.GetName() == dcgmexporter.ConfigMapName {
			// The API server rejects the update if the ConfigMap was replaced after the check.
			// The object hash includes the UID, so the sync after creation updates it once.
			obj.SetUID(configMapUID)
		}
	}
	return s.syncObjects(ctx, cr, objs)
}

func buildDCGMExporterRenderData(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster, imagePath, apiVersion, openshiftVersion string) (any, error) {
	spec := cr.Spec.DCGMExporter

	// When standalone DCGM is enabled the exporter targets it; otherwise it runs embedded.
	remoteHostEngine := ""
	if dcgmEnabled(cr) {
		remoteHostEngine = dcgmRemoteHostEngine
	}

	legacy := dcgmexporter.IsLegacyImage(imagePath)
	if !legacy {
		if env, dropped := dcgmexporter.DropManagedEnv(spec.Env); len(dropped) > 0 {
			// Work on a copy so the cached CR is not changed.
			spec = spec.DeepCopy()
			spec.Env = env
			// Debug level: this repeats on every reconcile while the values stay in the CR.
			log.FromContext(ctx).V(consts.LogLevelDebug).Info(
				"Ignoring dcgm-exporter env vars that the generated config sets", "names", dropped)
		}
	}

	// Use the image's default CSV unless the user selects a custom ConfigMap.
	collectors := dcgmExporterDefaultCollectors
	metricsConfigName := ""
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		metricsConfigName = spec.MetricsConfig.Name
		collectors = filepath.Join(consts.DCGMExporterMetricsConfigDir, dcgmExporterCustomCollectorsKey)

		// Keep existing values working after the custom CSV moved to its own directory.
		// Work on a copy so the cached CR is not changed.
		spec = spec.DeepCopy()
		for i, env := range spec.Env {
			if env.Name == "DCGM_EXPORTER_COLLECTORS" && env.Value == consts.DCGMExporterOldMetricsConfigPath {
				spec.Env[i].Value = collectors
				log.FromContext(ctx).V(consts.LogLevelDebug).Info(
					"Rewriting DCGM_EXPORTER_COLLECTORS to the new custom metrics path", "from", env.Value, "to", collectors)
			}
		}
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

	// Exporters from 4.10 read the settings from the generated config instead of env vars.
	generatedConfig, generatedConfigHash := "", ""
	if !legacy {
		data, err := dcgmexporter.RenderConfig(spec, dcgmexporter.RenderOptions{
			HostEngine: remoteHostEngine, HostNetwork: spec.IsHostNetworkEnabled(), DRA: true,
		})
		if err != nil {
			return nil, err
		}
		generatedConfig, generatedConfigHash = string(data), dcgmexporter.ConfigHash(data)
	}

	nodeName := corev1.EnvVar{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
	}}
	// Env vars override the generated config file, so set the settings as env vars only
	// for older exporters.
	env := []corev1.EnvVar{nodeName}
	if legacy {
		env = []corev1.EnvVar{
			{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
			{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"},
			{Name: "DCGM_EXPORTER_COLLECTORS", Value: collectors},
			nodeName,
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
	}
	env = mergeEnv(env, spec.Env)
	if !legacy {
		// DropManagedEnv removed any user config file setting, so this one is the only one.
		env = append(env, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: dcgmexporter.ConfigFilePath})
	}

	daemonsets := cr.Spec.Daemonsets
	return &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		Env:                          env,
		HPCJobMappingDir:             hpcJobMappingDir,
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  spec.IsHostNetworkEnabled(),
		MetricsConfigName:            metricsConfigName,
		MetricsConfigMountDirectory:  consts.DCGMExporterMetricsConfigDir,
		GeneratedConfig:              generatedConfig,
		GeneratedConfigHash:          generatedConfigHash,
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
