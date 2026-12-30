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
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/controllers/clusterinfo"
	"github.com/NVIDIA/gpu-operator/controllers/predicate"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/daemonset"
)

// Helpers shared by the GPUCluster operand states (DRA driver, DCGM, ...).

// clusterPolicyPodAntiAffinityTerms keeps DRA operands pending until marked
// ClusterPolicy operand Pods on the same node have exited.
func clusterPolicyPodAntiAffinityTerms() []corev1.PodAffinityTerm {
	return []corev1.PodAffinityTerm{{
		TopologyKey: corev1.LabelHostname,
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
			consts.OperandStackLabel: consts.DevicePluginStack,
		}},
	}}
}

// An empty defaultMaxUnavailable leaves the limit to Kubernetes.
func daemonSetUpdateStrategy(settings *gpuv1.DaemonsetsSpec, defaultMaxUnavailable string) (appsv1.DaemonSetUpdateStrategy, error) {
	strategy := appsv1.DaemonSetUpdateStrategy{Type: appsv1.RollingUpdateDaemonSetStrategyType}
	if defaultMaxUnavailable != "" {
		strategy.RollingUpdate = &appsv1.RollingUpdateDaemonSet{
			MaxUnavailable: new(intstr.Parse(defaultMaxUnavailable)),
		}
	}

	err := daemonset.ApplyUpdateStrategy(&strategy, settings)
	return strategy, err
}

// dcgmEnabled reports whether the standalone DCGM hostengine operand is enabled.
// The DRA stack defaults it to disabled, so it does not use the reused v1
// DCGMSpec.IsEnabled() (which treats a nil Enabled as enabled).
func dcgmEnabled(cr *nvidiav1alpha1.GPUCluster) bool {
	return cr.Spec.DCGM != nil && cr.Spec.DCGM.Enabled != nil && *cr.Spec.DCGM.Enabled
}

func gpuConfigManagerEnabled(cr *nvidiav1alpha1.GPUCluster) bool {
	return cr.Spec.GPUConfigManager != nil && cr.Spec.GPUConfigManager.IsEnabled()
}

// gpuClusterDaemonSetSource watches DaemonSets and enqueues the owning
// GPUCluster. Every operand state returns the same source; the manager
// deduplicates them by key. The predicate drops status updates that do not
// change the readiness result, so one pod becoming ready on one node does not
// enqueue a full pass.
func gpuClusterDaemonSetSource(mgr ctrlManager) map[string]SyncingSource {
	return map[string]SyncingSource{
		"DaemonSet": source.Kind(
			mgr.GetCache(),
			&appsv1.DaemonSet{},
			handler.TypedEnqueueRequestForOwner[*appsv1.DaemonSet](mgr.GetScheme(), mgr.GetRESTMapper(),
				&nvidiav1alpha1.GPUCluster{}, handler.OnlyControllerOwner()),
			predicate.DaemonSetWatchPredicate(),
		),
	}
}

// draResourceAPIVersion returns the resource.k8s.io apiVersion served by the cluster,
// erroring when Dynamic Resource Allocation is not available.
func draResourceAPIVersion(infoCatalog InfoCatalog) (string, error) {
	info := infoCatalog.Get(InfoTypeClusterInfo)
	if info == nil {
		return "", fmt.Errorf("failed to get cluster info from info catalog")
	}
	clusterInfo := info.(clusterinfo.Interface)

	gvr, draSupported, err := clusterInfo.GetDRAResourceGVR()
	if err != nil {
		return "", fmt.Errorf("failed to determine DRA support: %w", err)
	}
	if !draSupported {
		return "", fmt.Errorf("the resource.k8s.io DeviceClass API is not served by the cluster; " +
			"ensure Dynamic Resource Allocation is enabled on the API server and kubelet")
	}
	return gvr.Group + "/" + gvr.Version, nil
}

// clusterOpenshiftVersion returns the OpenShift version, empty on vanilla Kubernetes;
// it gates OpenShift-only objects such as SecurityContextConstraints.
func clusterOpenshiftVersion(infoCatalog InfoCatalog) (string, error) {
	info := infoCatalog.Get(InfoTypeClusterInfo)
	if info == nil {
		return "", fmt.Errorf("failed to get cluster info from info catalog")
	}
	return info.(clusterinfo.Interface).GetOpenshiftVersion()
}
