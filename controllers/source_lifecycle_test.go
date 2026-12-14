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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpu "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
)

func testSourceCP() *gpuv1.ClusterPolicy {
	cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cp", UID: "cp-uid", CreationTimestamp: metav1.NewTime(time.Unix(1, 0))}}
	cp.Spec.Driver.Enabled = new(false)
	cp.Status.Conditions = []metav1.Condition{{Type: nodeSelectionInitialized, Status: metav1.ConditionTrue, Reason: "AdoptionComplete"}}
	return cp
}
func testSourceGC() *gpu.GPUCluster {
	return &gpu.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "gpu-cluster", UID: "gc-uid", CreationTimestamp: metav1.NewTime(time.Unix(2, 0))}}
}
func lifecycleClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, resourcev1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, gpu.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&gpuv1.ClusterPolicy{}, &gpu.GPUCluster{})
	builder.WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer)
	return builder.Build()
}

func TestAdoptionConditionIsObservedAndLatched(t *testing.T) {
	cp := testSourceCP()
	cp.Status.Conditions = nil
	c := lifecycleClient(t, cp)
	ready, err := observeStackPlacement(t.Context(), c, cp, "")
	require.NoError(t, err)
	require.False(t, ready)
	actual := &gpuv1.ClusterPolicy{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cp), actual))
	require.True(t, nodeSelectionInitializedTrue(actual))
	ready, err = observeStackPlacement(t.Context(), c, actual, allocator.DRA)
	require.NoError(t, err)
	require.True(t, ready)
}

func TestGPUClusterAdoptionInitializesRequiredState(t *testing.T) {
	for name, tc := range map[string]struct {
		initial   gpu.State
		wantState gpu.State
	}{
		"initializes missing state": {wantState: gpu.NotReady},
		"preserves ready state":     {initial: gpu.Ready, wantState: gpu.Ready},
	} {
		t.Run(name, func(t *testing.T) {
			gc := testSourceGC()
			gc.Status.State = tc.initial
			c := lifecycleClient(t, gc)
			observed, err := observeStackPlacement(t.Context(), c, gc, "")
			require.NoError(t, err)
			require.False(t, observed)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(gc), gc))
			require.True(t, nodeSelectionInitializedTrue(gc))
			require.Equal(t, tc.wantState, gc.Status.State)
		})
	}
}

func TestModeCannotBypassTerminatingSource(t *testing.T) {
	for stack, tc := range map[string]struct {
		requestedMode string
		deployLabel   string
	}{
		allocator.DP:  {allocator.DRA, devicePluginDeployLabelKey},
		allocator.DRA: {allocator.DP, draDriverDeployLabelKey},
	} {
		t.Run(stack, func(t *testing.T) {
			node := selectedNode(stack)
			node.Labels[allocator.ModeLabel] = tc.requestedMode
			node.Labels[commonGPULabelKey] = "false"
			node.Labels[tc.deployLabel] = "true"
			deletedAt := metav1.Now()
			nlc := &nodeLabelingController{}
			if stack == allocator.DP {
				nlc.clusterPolicy = testSourceCP()
				nlc.clusterPolicy.DeletionTimestamp = &deletedAt
			} else {
				nlc.gpuCluster = testSourceGC()
				nlc.gpuCluster.DeletionTimestamp = &deletedAt
			}
			changed, err := nlc.reconcileNodeAllocator(t.Context(), node)
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, stack, node.Annotations[allocator.SelectionAnnotation])
			require.Equal(t, "true", node.Labels[tc.deployLabel])
		})
	}
}

func TestNodePlacementAfterLastSourceDeletionAndReinstall(t *testing.T) {
	for _, previous := range []string{allocator.DP, allocator.DRA} {
		t.Run(previous, func(t *testing.T) {
			var oldSource, newSource client.Object = testSourceCP(), testSourceGC()
			oldLabel, newLabel := devicePluginDeployLabelKey, draDriverDeployLabelKey
			next := allocator.DRA
			if previous == allocator.DRA {
				oldSource, newSource = newSource, oldSource
				oldLabel, newLabel = newLabel, oldLabel
				next = allocator.DP
			}
			ctx := t.Context()
			node := selectedNode(previous)
			node.Labels[oldLabel] = "true"
			c := lifecycleClient(t, oldSource, node)
			r := &NodeLabelingReconciler{Client: c}
			reconcileNodes := func() {
				t.Helper()
				_, err := r.Reconcile(ctx, ctrl.Request{})
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), node))
			}
			require.NoError(t, c.Delete(ctx, oldSource))
			reconcileNodes()
			require.Equal(t, "true", node.Labels[oldLabel])
			require.Equal(t, previous, node.Annotations[allocator.SelectionAnnotation])

			require.NoError(t, c.Create(ctx, newSource))
			reconcileNodes()
			if previous == allocator.DRA {
				// The plugin's deploy label is withdrawn before device-plugin placement.
				require.NotContains(t, node.Labels, newLabel)
				reconcileNodes()
			}
			require.NotContains(t, node.Labels, oldLabel)
			require.Equal(t, "true", node.Labels[newLabel])
			require.Equal(t, next, node.Annotations[allocator.SelectionAnnotation])
		})
	}
}

func TestNodeMovesToSurvivingStack(t *testing.T) {
	for _, previous := range []string{allocator.DP, allocator.DRA} {
		t.Run(previous, func(t *testing.T) {
			ctx := t.Context()
			cp, gc := testSourceCP(), testSourceGC()
			node := selectedNode(previous)
			c := lifecycleClient(t, cp, gc, node)
			r := &NodeLabelingReconciler{Client: c}
			reconcileNodes := func() {
				t.Helper()
				_, err := r.Reconcile(ctx, ctrl.Request{})
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), node))
			}
			reconcileNodes()
			require.Equal(t, previous, node.Annotations[allocator.SelectionAnnotation])

			if previous == allocator.DP {
				require.NoError(t, c.Delete(ctx, cp))
				reconcileNodes()
				require.Equal(t, allocator.DRA, node.Annotations[allocator.SelectionAnnotation])
				require.Equal(t, "true", node.Labels[draDriverDeployLabelKey])
				require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
			} else {
				require.NoError(t, c.Delete(ctx, gc))
				reconcileNodes()
				require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
				reconcileNodes()
				require.Equal(t, allocator.DP, node.Annotations[allocator.SelectionAnnotation])
				require.Equal(t, "true", node.Labels[devicePluginDeployLabelKey])
				require.NotContains(t, node.Labels, draDriverDeployLabelKey)
			}
		})
	}
}
