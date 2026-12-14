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

package controllers

import (
	"context"
	"errors"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

// getSingletonClusterPolicy returns the ClusterPolicy treated as the cluster-wide
// singleton: oldest creationTimestamp first, lowest name as the tie-breaker. This
// selection is a heuristic: ideally the operator would hold a reference to the
// singleton ClusterPolicy globally throughout its lifetime, and until it does,
// picking the oldest is the next-best approach. Unlike a first-reconciled-wins claim
// held in controller memory, the result is stable across operator restarts and
// derivable by every controller. Returns nil for an empty list.
func getSingletonClusterPolicy(items []gpuv1.ClusterPolicy) *gpuv1.ClusterPolicy {
	var active *gpuv1.ClusterPolicy
	for i := range items {
		candidate := &items[i]
		if active == nil {
			active = candidate
			continue
		}
		candidateCreated, activeCreated := candidate.CreationTimestamp, active.CreationTimestamp
		if candidateCreated.Before(&activeCreated) ||
			(candidateCreated.Equal(&activeCreated) && candidate.Name < active.Name) {
			active = candidate
		}
	}
	return active
}

// The GPUCluster CRD enforces a singleton by requiring a fixed name.
func getSingletonGPUCluster(items []nvidiav1alpha1.GPUCluster) *nvidiav1alpha1.GPUCluster {
	if len(items) == 0 {
		return nil
	}
	return &items[0]
}

// clusterPolicyCreatedAfterGPUCluster implements the source ordering backstop.
// Creation timestamps have second precision, so ties follow ClusterPolicy-first
// ordering to allow a single install to create both sources.
func clusterPolicyCreatedAfterGPUCluster(cp *gpuv1.ClusterPolicy, gc *nvidiav1alpha1.GPUCluster) bool {
	return cp != nil && gc != nil && gc.CreationTimestamp.Before(&cp.CreationTimestamp)
}

// clusterPolicyHostRoot keeps the effective root stable after DRA has passed its
// prerequisites, including during temporary readiness failures and teardown.
func clusterPolicyHostRoot(cp *gpuv1.ClusterPolicy, gc *nvidiav1alpha1.GPUCluster) string {
	if cp == nil {
		return defaultHostRoot
	}
	root := cp.Spec.HostPaths.RootFS
	if root != "" && root != defaultHostRoot && gc != nil && nodeSelectionInitializedTrue(gc) {
		return defaultHostRoot
	}
	return root
}

// validateDRAPrerequisites checks the ClusterPolicy requirements shared by GPUCluster reconciliation and node placement.
func validateDRAPrerequisites(cp *gpuv1.ClusterPolicy, gc *nvidiav1alpha1.GPUCluster) error {
	if cp == nil {
		return nil
	}
	// The shared driver still uses the ClusterPolicy host root during its teardown.
	if root := clusterPolicyHostRoot(cp, gc); root != "" && root != defaultHostRoot {
		return errors.New("HostRootPrerequisiteNotMet: to use DRA alongside ClusterPolicy, set spec.hostPaths.rootFS to / or leave it empty")
	}
	// Nodes owned by a deleting ClusterPolicy are reserved separately until it disappears.
	if !cp.DeletionTimestamp.IsZero() {
		return nil
	}
	if cp.Spec.Driver.IsEnabled() && !cp.Spec.Driver.UseNvidiaDriverCRDType() {
		return errors.New("DriverPrerequisiteNotMet: to use DRA alongside ClusterPolicy, set spec.driver.useNvidiaDriverCRD=true or disable the ClusterPolicy driver for host-installed drivers")
	}
	if !nodeSelectionInitializedTrue(cp) {
		return errors.New("NodeAdoptionPending: waiting for ClusterPolicy node adoption")
	}
	return nil
}

// resolveActiveConfig returns the singleton sources that may supply cluster
// configuration. A rejected ClusterPolicy cannot affect DRA placement or drivers.
func resolveActiveConfig(ctx context.Context, c client.Reader) (*gpuv1.ClusterPolicy, *nvidiav1alpha1.GPUCluster, error) {
	clusterPolicies := &gpuv1.ClusterPolicyList{}
	if err := c.List(ctx, clusterPolicies); err != nil {
		return nil, nil, fmt.Errorf("failed to list ClusterPolicy: %w", err)
	}

	gpuClusters := &nvidiav1alpha1.GPUClusterList{}
	if err := c.List(ctx, gpuClusters); err != nil {
		return nil, nil, fmt.Errorf("failed to list GPUCluster: %w", err)
	}
	clusterPolicy := getSingletonClusterPolicy(clusterPolicies.Items)
	gpuCluster := getSingletonGPUCluster(gpuClusters.Items)
	if clusterPolicyCreatedAfterGPUCluster(clusterPolicy, gpuCluster) {
		clusterPolicy = nil
	}
	return clusterPolicy, gpuCluster, nil
}
