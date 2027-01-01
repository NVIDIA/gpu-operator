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
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpu "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
	"github.com/NVIDIA/gpu-operator/internal/conditions"
)

const (
	nodeSelectionInitialized = "NodeSelectionInitialized"
	lifecycleRetry           = 5 * time.Second
)

func stackForSource(obj client.Object) string {
	if _, ok := obj.(*gpuv1.ClusterPolicy); ok {
		return allocator.DP
	}
	return allocator.DRA
}

func sourceConditions(obj client.Object) *[]metav1.Condition {
	switch obj := obj.(type) {
	case *gpuv1.ClusterPolicy:
		return &obj.Status.Conditions
	case *gpu.GPUCluster:
		return &obj.Status.Conditions
	default:
		return nil
	}
}

func nodeSelectionInitializedTrue(obj client.Object) bool {
	cs := sourceConditions(obj)
	return cs != nil && meta.IsStatusConditionTrue(*cs, nodeSelectionInitialized)
}

func setNodeSelectionCondition(ctx context.Context, c client.Client, obj client.Object, initialized bool, reason, message string) error {
	original := obj.DeepCopyObject().(client.Object)
	// Initializing node selection preserves readiness. The schema requires a state on the first write.
	notReady := !initialized
	switch o := obj.(type) {
	case *gpuv1.ClusterPolicy:
		if notReady || o.Status.State == "" {
			o.Status.State = gpuv1.NotReady
		}
	case *gpu.GPUCluster:
		if notReady || o.Status.State == "" {
			o.Status.State = gpu.NotReady
		}
	}
	status := metav1.ConditionFalse
	if initialized {
		status = metav1.ConditionTrue
	}
	cs := sourceConditions(obj)
	meta.SetStatusCondition(cs, metav1.Condition{Type: nodeSelectionInitialized, Status: status, Reason: reason, Message: message, ObservedGeneration: obj.GetGeneration()})
	if notReady {
		meta.SetStatusCondition(cs, metav1.Condition{Type: conditions.Ready, Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: obj.GetGeneration()})
	}
	if reflect.DeepEqual(original, obj) {
		return nil
	}
	return c.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}

func observeStackPlacement(ctx context.Context, c client.Client, obj client.Object, defaultStack string) (bool, error) {
	if nodeSelectionInitializedTrue(obj) {
		return true, nil
	}
	blocker, err := stackPlacementBlocker(ctx, c, obj, defaultStack)
	reason, message := "AdoptionComplete", "Observed selection records and compatible placement on eligible discovered nodes"
	if err != nil {
		blocker = err.Error()
	}
	initialized := blocker == "" && err == nil
	if !initialized {
		reason, message = "NodeAdoptionPending", blocker
	}
	if statusErr := setNodeSelectionCondition(ctx, c, obj, initialized, reason, message); statusErr != nil {
		return false, statusErr
	}
	// Even a successful status patch is observed before activation in another pass.
	return false, err
}

func stackExclusiveKeys(stack string) map[string]bool {
	if stack == allocator.DP {
		return devicePluginOnlyStateLabelKeys()
	}
	keys := map[string]bool{}
	clusterPolicyKeys := clusterPolicyStateLabelKeys()
	for key := range gpuClusterStateLabels {
		if !clusterPolicyKeys[key] {
			keys[key] = true
		}
	}
	return keys
}

func nodeReservedForTeardown(node *corev1.Node, cp *gpuv1.ClusterPolicy, gc *gpu.GPUCluster) bool {
	return (cp != nil && !cp.DeletionTimestamp.IsZero() && hasStackMetadata(node, allocator.DP)) ||
		(gc != nil && !gc.DeletionTimestamp.IsZero() && hasStackMetadata(node, allocator.DRA))
}

func hasStackMetadata(node *corev1.Node, stack string) bool {
	if node.Annotations[allocator.SelectionAnnotation] == stack {
		return true
	}
	for key := range stackExclusiveKeys(stack) {
		if value, ok := node.Labels[key]; ok && value != "false" {
			return true
		}
	}
	return false
}
