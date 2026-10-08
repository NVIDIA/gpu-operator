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
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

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
	dcgmExporterServiceMonitorName    = "nvidia-dcgm-exporter-dra"

	// dcgmExporterDefaultServiceAccountName is the ServiceAccount the DRA operands
	// reference unless the user configures a different one.
	dcgmExporterDefaultServiceAccountName = "nvidia-dcgm-exporter-dra"

	// dcgmExporterStateName is this state's name, and the value syncObjects writes into
	// the state label of every object it applies.
	dcgmExporterStateName = "state-dcgm-exporter"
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
	skel.deletionFilter = canDeleteDCGMExporterObject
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
		preSync:         checkDCGMExporterServiceAccount,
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

	// GPUCluster uses a distinct default from the ClusterPolicy API helper.
	serviceAccountName := dcgmExporterDefaultServiceAccountName
	if spec.HasServiceAccountName() {
		serviceAccountName = spec.ServiceAccount.Name
	}

	daemonsets := cr.Spec.Daemonsets
	return &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		RemoteHostEngine:             remoteHostEngine,
		Collectors:                   collectors,
		HPCJobMappingDir:             hpcJobMappingDir,
		PodLabelAllowlistRegex:       strings.Join(spec.PodLabelAllowlistRegex, ","),
		EnablePodLabels:              spec.IsPodLabelsEnabled(),
		EnablePodUID:                 spec.IsPodUIDEnabled(),
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  spec.IsHostNetworkEnabled(),
		MetricsConfigName:            metricsConfigName,
		ServiceMonitorEnabled:        serviceMonitorEnabled,
		ServiceMonitorName:           dcgmExporterServiceMonitorName,
		PodResourcesDir:              filepath.Join(kubeletRootDir, "pod-resources"),
		ServiceAnnotations:           serviceAnnotations,
		ServiceType:                  serviceType,
		ServiceInternalTrafficPolicy: serviceInternalTrafficPolicy,
		ServiceAccountName:           serviceAccountName,
		CreateServiceAccount:         !spec.HasServiceAccountName(),
	}, nil
}

// checkDCGMExporterServiceAccount only reads external accounts. Their metadata and
// lifecycle remain with the provider, even when the exporter is reconfigured.
func checkDCGMExporterServiceAccount(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster) error {
	spec := cr.Spec.DCGMExporter
	if !spec.HasServiceAccountName() {
		return nil
	}
	name := spec.ServiceAccount.Name
	if name == dcgmExporterDefaultServiceAccountName {
		return fmt.Errorf("ServiceAccount name %q is reserved for operator management; omit dcgmExporter.serviceAccount.name to use it", name)
	}
	sa := &corev1.ServiceAccount{}
	if err := s.client.Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: name}, sa); err != nil {
		return fmt.Errorf("cannot use DCGM Exporter ServiceAccount %q in namespace %q: %w", name, s.namespace, err)
	}
	if !sa.DeletionTimestamp.IsZero() {
		return fmt.Errorf("DCGM Exporter ServiceAccount %q in namespace %q is being deleted", name, s.namespace)
	}
	return nil
}

// Only the operator-owned default belongs to this state's ServiceAccount cleanup.
// External accounts may carry the state label too, including after a name change
// or removal of the exporter spec, so label selection alone is not sufficient.
func canDeleteDCGMExporterObject(owner metav1.Object, obj *unstructured.Unstructured) bool {
	if obj.GetAPIVersion() != "v1" || obj.GetKind() != "ServiceAccount" {
		return true
	}
	return obj.GetName() == dcgmExporterDefaultServiceAccountName &&
		metav1.IsControlledBy(obj, owner)
}

// serviceMonitorCRDServed reports whether the cluster serves the monitoring.coreos.com
// ServiceMonitor kind (i.e. the Prometheus Operator CRDs are installed).
func serviceMonitorCRDServed(k8sClient client.Client) bool {
	_, err := k8sClient.RESTMapper().RESTMapping(
		serviceMonitorGVK.GroupKind(), serviceMonitorGVK.Version)
	return err == nil
}
