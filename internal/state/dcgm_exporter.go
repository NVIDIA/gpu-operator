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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	dcgmExporterDefaultKubeletRootDir = "/var/lib/kubelet"
	dcgmExporterDefaultJobMappingDir  = "/var/lib/dcgm-exporter/job-mapping"
	dcgmExporterServiceMonitorName    = "nvidia-dcgm-exporter-dra"
)

var serviceMonitorGVK = schema.GroupVersionKind{
	Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor",
}

// dcgmExporterState deletes the exporter ServiceMonitor that this GPUCluster owns once
// spec.dcgmExporter.serviceMonitor turns it off. configurableState only creates and updates
// the objects it renders, so it never removes one that stops being rendered.
type dcgmExporterState struct {
	*configurableState
}

var _ State = (*dcgmExporterState)(nil)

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

// Sync applies the rendered exporter objects, then deletes the ServiceMonitor this
// GPUCluster owns if the spec no longer enables it.
func (s *dcgmExporterState) Sync(ctx context.Context, customResource any, infoCatalog InfoCatalog) (SyncState, error) {
	syncState, err := s.configurableState.Sync(ctx, customResource, infoCatalog)
	if err != nil {
		return syncState, err
	}

	cr := customResource.(*nvidiav1alpha1.GPUCluster)
	if !s.isEnabled(cr) {
		return syncState, nil
	}
	if monitor := cr.Spec.DCGMExporter.ServiceMonitor; monitor != nil && monitor.IsEnabled() {
		return syncState, nil
	}

	if err := s.deleteOwnedServiceMonitor(ctx, cr); err != nil {
		// Recheck ownership on the next reconcile before reporting cleanup complete.
		if apierrors.IsConflict(err) {
			return SyncStateNotReady, nil
		}
		return SyncStateNotReady, fmt.Errorf("failed to remove disabled dcgm-exporter ServiceMonitor: %w", err)
	}
	return syncState, nil
}

// deleteOwnedServiceMonitor deletes the exporter ServiceMonitor when this GPUCluster
// controls it, and leaves one created by anyone else.
func (s *dcgmExporterState) deleteOwnedServiceMonitor(ctx context.Context, owner *nvidiav1alpha1.GPUCluster) error {
	// This runs on every reconcile of a default install, where the ServiceMonitor is off and
	// the Prometheus Operator may be absent. The cache watches this CRD by name, so the Get
	// is cheap; a RESTMapper lookup like serviceMonitorCRDServed would repeat API discovery
	// each time the kind is not served. Rendering keeps that lookup because it runs only
	// when the user turns the ServiceMonitor on.
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := s.client.Get(ctx, client.ObjectKey{Name: consts.ServiceMonitorCRDName}, crd); err != nil {
		return client.IgnoreNotFound(err)
	}

	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(serviceMonitorGVK)
	monitor.SetNamespace(s.namespace)
	monitor.SetName(dcgmExporterServiceMonitorName)
	if err := s.getObj(ctx, monitor); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(monitor, owner) {
		return nil
	}

	log.FromContext(ctx).V(consts.LogLevelInfo).Info("Deleting disabled ServiceMonitor",
		"Namespace", monitor.GetNamespace(), "Name", monitor.GetName())
	// Ownership can change without changing the UID. Delete only the version we checked.
	uid, version := monitor.GetUID(), monitor.GetResourceVersion()
	err := s.client.Delete(ctx, monitor, client.Preconditions{UID: &uid, ResourceVersion: &version})
	return client.IgnoreNotFound(err)
}

func buildDCGMExporterRenderData(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster, imagePath, apiVersion, openshiftVersion string) (any, error) {
	spec := cr.Spec.DCGMExporter

	// When standalone DCGM is enabled the exporter targets it; otherwise it runs embedded.
	remoteHostEngine := ""
	if dcgmEnabled(cr) {
		remoteHostEngine = dcgmRemoteHostEngine
	}

	// Use the image's default CSV unless the user selects a custom ConfigMap.
	collectors := dcgmExporterDefaultCollectors
	metricsConfigName := ""
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		metricsConfigName = spec.MetricsConfig.Name
		collectors = filepath.Join(consts.DCGMExporterMetricsConfigDir, consts.DCGMExporterMetricsConfigKey)

		// Point a DCGM_EXPORTER_COLLECTORS that still names the old CSV path at the reloading
		// mount. Work on a copy so the cached CR is not changed.
		spec = spec.DeepCopy()
		for i, env := range spec.Env {
			if env.Name == "DCGM_EXPORTER_COLLECTORS" && env.Value == consts.DCGMExporterOldMetricsConfigPath {
				spec.Env[i].Value = collectors
				log.FromContext(ctx).V(consts.LogLevelDebug).Info(
					"Rewriting DCGM_EXPORTER_COLLECTORS to the reloading custom metrics path", "from", env.Value, "to", collectors)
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
	serviceMonitorEnabled := spec.ServiceMonitor != nil && spec.ServiceMonitor.IsEnabled()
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

	daemonsets := cr.Spec.Daemonsets
	return &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		Env:                          dcgmExporterEnv(spec, collectors, remoteHostEngine, hpcJobMappingDir),
		HPCJobMappingDir:             hpcJobMappingDir,
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  spec.IsHostNetworkEnabled(),
		MetricsConfigName:            metricsConfigName,
		MetricsConfigDir:             consts.DCGMExporterMetricsConfigDir,
		MetricsConfigKey:             consts.DCGMExporterMetricsConfigKey,
		MetricsConfigOldPath:         consts.DCGMExporterOldMetricsConfigPath,
		ServiceMonitorEnabled:        serviceMonitorEnabled,
		ServiceMonitorName:           dcgmExporterServiceMonitorName,
		PodResourcesDir:              filepath.Join(kubeletRootDir, "pod-resources"),
		ServiceAnnotations:           serviceAnnotations,
		ServiceType:                  serviceType,
		ServiceInternalTrafficPolicy: serviceInternalTrafficPolicy,
	}, nil
}

// dcgmExporterEnv builds the same ordered list for override expansion and the Pod.
func dcgmExporterEnv(spec *nvidiav1.DCGMExporterSpec, collectors, remoteHostEngine, hpcJobMappingDir string) []corev1.EnvVar {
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

	// DRA reports pool and device names. The exporter uses ResourceSlices to
	// resolve them to GPU UUIDs for Pod labels.
	env = append(env,
		corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"},
		corev1.EnvVar{Name: "DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH", Value: "true"},
	)
	if spec.IsPodLabelsEnabled() {
		env = append(env, corev1.EnvVar{Name: dcgmexporter.PodLabelsEnvName, Value: "true"})
	}
	if spec.IsPodUIDEnabled() {
		env = append(env, corev1.EnvVar{Name: dcgmexporter.PodUIDEnvName, Value: "true"})
	}

	userStart := len(env)
	for _, v := range spec.Env {
		env = append(env, corev1.EnvVar{Name: v.Name, Value: v.Value})
	}

	// Keep the allowlist before user variables so they can reference or override it.
	overrides := dcgmexporter.ParseOverrides(env, spec.Args)
	if allowlist := strings.Join(overrides.PodLabelAllowlist(spec), ","); allowlist != "" {
		env = slices.Insert(env, userStart, corev1.EnvVar{
			Name:  dcgmexporter.PodLabelAllowlistEnvName,
			Value: allowlist,
		})
	}
	return env
}

// serviceMonitorCRDServed reports whether the cluster serves the monitoring.coreos.com
// ServiceMonitor kind (i.e. the Prometheus Operator CRDs are installed).
func serviceMonitorCRDServed(k8sClient client.Client) bool {
	_, err := k8sClient.RESTMapper().RESTMapping(
		serviceMonitorGVK.GroupKind(), serviceMonitorGVK.Version)
	return err == nil
}
