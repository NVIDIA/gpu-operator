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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpu "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/coexistence"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

func testSourceCP() *gpuv1.ClusterPolicy {
	cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cp", UID: "cp-uid", CreationTimestamp: metav1.NewTime(time.Unix(1, 0)), Finalizers: []string{nodeCleanupFinalizer}}}
	cp.Spec.Driver.Enabled = new(false)
	cp.Status.Conditions = []metav1.Condition{{Type: nodeSelectionInitialized, Status: metav1.ConditionTrue, Reason: "AdoptionComplete"}}
	return cp
}
func testSourceGC() *gpu.GPUCluster {
	return &gpu.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "gpu-cluster", UID: "gc-uid", CreationTimestamp: metav1.NewTime(time.Unix(2, 0)), Finalizers: []string{nodeCleanupFinalizer}}}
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

func ownedMeta(name, kind string, owner client.Object) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(name + "-uid"), OwnerReferences: []metav1.OwnerReference{{APIVersion: "nvidia.com/v1alpha1", Kind: kind, Name: owner.GetName(), UID: owner.GetUID(), Controller: new(true), BlockOwnerDeletion: new(true)}}}
}
func deleteSource(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	require.NoError(t, c.Delete(t.Context(), obj))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
}

func TestClusterPolicyDeletionWaitsForNodeCleanupObservation(t *testing.T) {
	cp := testSourceCP()
	node := selectedNode(coexistence.DP)
	node.Labels[devicePluginDeployLabelKey] = "paused-for-driver-upgrade"
	node.Labels[coexistence.ModeLabel] = coexistence.DRA
	node.Labels["nvidia.com/gpu.deploy.operator-validator"] = "true"
	node.Labels["nvidia.com/gpu.deploy.dcgm-exporter"] = "false"
	node.Labels[consts.NVIDIADriverOwnerLabel] = "driver"
	node.Labels[driverDeployLabelKey] = "false"
	node.Annotations[driverAutoUpgradeAnnotationKey] = "true"
	ds := &appsv1.DaemonSet{ObjectMeta: ownedMeta("nvidia-operator-validator", "ClusterPolicy", cp)}
	pod := &corev1.Pod{ObjectMeta: ownedMeta("validator-workload", "ClusterPolicy", cp)}
	pod.Labels = map[string]string{consts.OperandStackLabel: consts.DevicePluginStack}
	pod.Status.Phase = corev1.PodRunning
	other := &appsv1.DaemonSet{ObjectMeta: ownedMeta("device-plugin", "ClusterPolicy", cp)}
	c := lifecycleClient(t, cp, node, ds, pod, other)
	deleteSource(t, c, cp)
	// The terminating source reserves the node until its placement is cleared.
	nlc := &nodeLabelingController{client: c, clusterPolicy: cp, gpuCluster: testSourceGC()}
	changed, err := nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	require.False(t, changed)

	// The informer has yet to observe the stack placement on this Node.
	stale := node.DeepCopy()
	stale.Labels = nil
	delete(stale.Annotations, coexistence.SelectionAnnotation)
	cached := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if nodes, ok := list.(*corev1.NodeList); ok {
				nodes.Items = []corev1.Node{*stale.DeepCopy()}
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	r := &NodeLabelingReconciler{Client: cached, APIReader: c}
	_, err = r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp))
	require.Contains(t, cp.Finalizers, nodeCleanupFinalizer, "a successful patch is not observation")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.NotContains(t, node.Annotations, coexistence.SelectionAnnotation)
	require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
	require.NotContains(t, node.Labels, "nvidia.com/gpu.deploy.operator-validator")
	require.Equal(t, coexistence.DRA, node.Labels[coexistence.ModeLabel])
	require.Equal(t, "false", node.Labels["nvidia.com/gpu.deploy.dcgm-exporter"])
	require.Equal(t, "false", node.Labels[driverDeployLabelKey])
	require.Equal(t, "true", node.Annotations[driverAutoUpgradeAnnotationKey])
	_, err = r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp)))
	// The fake client has no garbage collector, so the operands remain untouched.
	for _, operand := range []client.Object{ds, pod, other} {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(operand), operand))
		require.True(t, operand.GetDeletionTimestamp().IsZero())
	}
}

func TestCleanupRetriesPreserveSurvivingSelections(t *testing.T) {
	for name, tc := range map[string]struct {
		defaultStack  string
		wantSelection string
	}{
		"unset default selects surviving DRA":    {wantSelection: coexistence.DRA},
		"device plugin default waits for source": {defaultStack: coexistence.DP},
		"DRA default selects surviving DRA":      {defaultStack: coexistence.DRA, wantSelection: coexistence.DRA},
	} {
		t.Run(name, func(t *testing.T) {
			cp := testSourceCP()
			gc := testSourceGC()
			node := selectedNode(coexistence.DP)
			node.Labels[devicePluginDeployLabelKey] = ""
			c := lifecycleClient(t, cp, gc, node)
			deleteSource(t, c, cp)

			r := &NodeLabelingReconciler{Client: c, APIReader: c}
			_, err := r.reconcileDeletedStackCleanup(t.Context())
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
			// Surviving DRA may activate before the terminating CP disappears.
			nlc := &nodeLabelingController{client: c, clusterPolicy: cp, gpuCluster: gc, defaultStack: tc.defaultStack}
			_, err = nlc.reconcileNodeAllocator(t.Context(), node)
			require.NoError(t, err)
			require.Equal(t, tc.wantSelection, node.Annotations[coexistence.SelectionAnnotation])
			require.NoError(t, c.Update(t.Context(), node))
			_, err = r.reconcileDeletedStackCleanup(t.Context())
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
			require.Equal(t, tc.wantSelection, node.Annotations[coexistence.SelectionAnnotation])
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp)))
		})
	}
}

func TestCleanupFailureAndRestart(t *testing.T) {
	cp := testSourceCP()
	node := selectedNode(coexistence.DP)
	// Cleanup includes nodes that no longer have discovery labels.
	node.Labels = map[string]string{devicePluginDeployLabelKey: "true"}
	base := lifecycleClient(t, cp, node)
	deleteSource(t, base, cp)

	failing := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*corev1.Node); ok {
			return fmt.Errorf("node write unavailable")
		}
		return c.Patch(ctx, obj, p, opts...)
	}})
	r := &NodeLabelingReconciler{Client: failing, APIReader: base}
	_, err := r.reconcileDeletedStackCleanup(t.Context())
	require.ErrorContains(t, err, fmt.Sprintf("clean stack labels on node %q", node.Name))
	require.ErrorContains(t, err, "node write unavailable")
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cp), cp))
	require.Contains(t, cp.Finalizers, nodeCleanupFinalizer)
	// A replacement controller resumes only the unfinished metadata phase.
	r = &NodeLabelingReconciler{Client: base, APIReader: base}
	_, err = r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.Empty(t, node.Annotations)
	require.Empty(t, node.Labels)
	_, err = r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(base.Get(t.Context(), client.ObjectKeyFromObject(cp), cp)))
}

func TestSourceReconcileDeletionPrecedesPrerequisites(t *testing.T) {
	cp := testSourceCP()
	gc := testSourceGC()
	cp.CreationTimestamp = gc.CreationTimestamp
	c := lifecycleClient(t, cp, gc)
	deleteSource(t, c, cp)
	r := &ClusterPolicyReconciler{Client: c, Namespace: "test"}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)})
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp))
	require.Contains(t, cp.Finalizers, nodeCleanupFinalizer)
}

func TestGPUClusterCleansNodeLabelsAfterClaimDrain(t *testing.T) {
	gc := testSourceGC()
	gc.Finalizers = append(gc.Finalizers, gpuClusterFinalizer)
	consumer := &appsv1.DaemonSet{ObjectMeta: ownedMeta("nvidia-dra-validator", "GPUCluster", gc)}
	consumer.Spec.Template.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu"}}
	consumer.Finalizers = []string{"test/hold"}
	plugin := &appsv1.DaemonSet{ObjectMeta: ownedMeta("nvidia-dra-driver-kubelet-plugin", "GPUCluster", gc)}
	controller := &appsv1.Deployment{ObjectMeta: ownedMeta("nvidia-dra-driver-controller", "GPUCluster", gc)}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: map[string]string{draDriverDeployLabelKey: "true"}}}
	c := lifecycleClient(t, gc, consumer, plugin, controller, node)
	deleteSource(t, c, gc)
	r := &GPUClusterReconciler{Client: c, Namespace: "test"}
	labels := &NodeLabelingReconciler{Client: c, APIReader: c}

	result, err := r.Reconcile(t.Context(), gccRequest(gc.Name))
	require.NoError(t, err)
	require.NotZero(t, result.RequeueAfter)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(gc), gc))
	require.Contains(t, gc.Finalizers, gpuClusterFinalizer)
	_, err = labels.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.Contains(t, node.Labels, draDriverDeployLabelKey)

	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(consumer), consumer))
	require.False(t, consumer.DeletionTimestamp.IsZero())
	consumer.Finalizers = nil
	require.NoError(t, c.Update(t.Context(), consumer))

	result, err = r.Reconcile(t.Context(), gccRequest(gc.Name))
	require.NoError(t, err)
	require.Empty(t, result)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(gc), gc))
	require.NotContains(t, gc.Finalizers, gpuClusterFinalizer)
	require.Contains(t, gc.Finalizers, nodeCleanupFinalizer)

	// Node cleanup can start as soon as the claim-drain finalizer is gone.
	for range 2 {
		_, err = labels.reconcileDeletedStackCleanup(t.Context())
		require.NoError(t, err)
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.NotContains(t, node.Labels, draDriverDeployLabelKey)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(gc), gc)))

	// The fake client has no garbage collector, so these remain untouched.
	for _, provider := range []client.Object{plugin, controller} {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(provider), provider))
		require.True(t, provider.GetDeletionTimestamp().IsZero())
	}
}

func TestAdoptionConditionIsObservedAndLatched(t *testing.T) {
	cp := testSourceCP()
	cp.Status.Conditions = nil
	c := lifecycleClient(t, cp)
	ready, err := observeSourceAdoption(t.Context(), c, cp, "")
	require.NoError(t, err)
	require.False(t, ready)
	actual := &gpuv1.ClusterPolicy{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cp), actual))
	require.True(t, nodeSelectionInitializedTrue(actual))
	ready, err = observeSourceAdoption(t.Context(), c, actual, coexistence.DRA)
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
			observed, err := observeSourceAdoption(t.Context(), c, gc, "")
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
		coexistence.DP:  {coexistence.DRA, devicePluginDeployLabelKey},
		coexistence.DRA: {coexistence.DP, draDriverDeployLabelKey},
	} {
		t.Run(stack, func(t *testing.T) {
			node := selectedNode(stack)
			node.Labels[coexistence.ModeLabel] = tc.requestedMode
			node.Labels[commonGPULabelKey] = "false"
			node.Labels[tc.deployLabel] = "true"
			deletedAt := metav1.Now()
			nlc := &nodeLabelingController{}
			if stack == coexistence.DP {
				nlc.clusterPolicy = testSourceCP()
				nlc.clusterPolicy.DeletionTimestamp = &deletedAt
			} else {
				nlc.gpuCluster = testSourceGC()
				nlc.gpuCluster.DeletionTimestamp = &deletedAt
			}
			changed, err := nlc.reconcileNodeAllocator(t.Context(), node)
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, stack, node.Annotations[coexistence.SelectionAnnotation])
			require.Equal(t, "true", node.Labels[tc.deployLabel])
		})
	}
}

func TestCleanupPatchConflictPreservesConcurrentMode(t *testing.T) {
	cp := testSourceCP()
	node := selectedNode(coexistence.DP)
	base := lifecycleClient(t, cp, node)
	deleteSource(t, base, cp)

	racing := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*corev1.Node); ok {
			latest := &corev1.Node{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), latest))
			latest.Labels[coexistence.ModeLabel] = coexistence.DRA
			require.NoError(t, c.Update(ctx, latest))
		}
		return c.Patch(ctx, obj, p, opts...)
	}})
	r := &NodeLabelingReconciler{Client: racing, APIReader: base}
	pending, err := r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cp), cp))
	require.Contains(t, cp.Finalizers, nodeCleanupFinalizer)
	r.Client = base
	_, err = r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.Equal(t, coexistence.DRA, node.Labels[coexistence.ModeLabel])
	require.NotContains(t, node.Annotations, coexistence.SelectionAnnotation)
}

func TestSimultaneousSourceDeletionConverges(t *testing.T) {
	cp := testSourceCP()
	gc := testSourceGC()
	node := selectedNode(coexistence.DRA)
	node.Labels[devicePluginDeployLabelKey] = "true"
	node.Labels[draDriverDeployLabelKey] = "false"
	c := lifecycleClient(t, cp, gc, node)
	deleteSource(t, c, cp)
	deleteSource(t, c, gc)

	r := &NodeLabelingReconciler{Client: c, APIReader: c}
	for range 4 {
		_, err := r.reconcileDeletedStackCleanup(t.Context())
		require.NoError(t, err)
	}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp)))
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(gc), gc)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
	require.Equal(t, "false", node.Labels[draDriverDeployLabelKey])
	require.NotContains(t, node.Annotations, coexistence.SelectionAnnotation)
}

func TestSourceDeletionDoesNotStopIndependentDriverAssignment(t *testing.T) {
	cp := testSourceCP()
	cp.Spec.Driver.UseNvidiaDriverCRD = new(true)
	driver := &gpu.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "independent-driver"}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{
		"feature.node.kubernetes.io/pci-10de.present": "true",
		"nvidia.com/gpu.deploy.device-plugin":         "true",
	}}}
	c := lifecycleClient(t, cp, driver, node)
	deleteSource(t, c, cp)
	r := &NodeLabelingReconciler{Client: c, APIReader: c}
	result, err := r.Reconcile(t.Context(), ctrl.Request{})
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	discovered := &corev1.Node{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), discovered))
	require.Equal(t, commonGPULabelValue, discovered.Labels[commonGPULabelKey])
	require.True(t, r.nodeUpdateRequiresReconcile(t.Context(), node, discovered))
	require.NotContains(t, discovered.Labels, consts.NVIDIADriverOwnerLabel)

	result, err = r.Reconcile(t.Context(), ctrl.Request{})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.Equal(t, driver.Name, node.Labels[consts.NVIDIADriverOwnerLabel])
	require.NotContains(t, node.Labels, "nvidia.com/gpu.deploy.device-plugin")
	require.NotContains(t, node.Labels, "nvidia.com/gpu.deploy.dcgm-exporter")
}

func TestClusterPolicyDeletionReconcilesDriverUpgradeAnnotation(t *testing.T) {
	cp := testSourceCP()
	cp.Spec.Driver.Enabled = new(true)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "gpu-node",
		Labels: map[string]string{
			commonGPULabelKey:    commonGPULabelValue,
			gpuPCILabelKey:       "true",
			driverDeployLabelKey: "true",
		},
		Annotations: map[string]string{driverAutoUpgradeAnnotationKey: "true"},
	}}
	c := lifecycleClient(t, cp, node)
	deleteSource(t, c, cp)

	r := &NodeLabelingReconciler{Client: c, APIReader: c}
	_, err := r.Reconcile(t.Context(), ctrl.Request{})
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.NotContains(t, node.Annotations, driverAutoUpgradeAnnotationKey)
}

func TestNodeCleanupContinuesAfterConflict(t *testing.T) {
	cp := testSourceCP()
	const label = "nvidia.com/gpu.deploy.device-plugin"
	nodeA := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", Labels: map[string]string{label: "true"}}}
	nodeB := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "b", Labels: map[string]string{label: "true"}}}
	base := lifecycleClient(t, cp, nodeA, nodeB)
	deleteSource(t, base, cp)

	var attempted []string
	r := &NodeLabelingReconciler{APIReader: base, Client: interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if node, ok := obj.(*corev1.Node); ok {
				attempted = append(attempted, node.Name)
				if len(attempted) == 1 {
					latest := &corev1.Node{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), latest))
					latest.Labels[label] = "false"
					require.NoError(t, c.Update(ctx, latest))
					err := c.Patch(ctx, node, patch, opts...)
					require.True(t, apierrors.IsConflict(err))
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})}

	pending, err := r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.True(t, pending)
	require.ElementsMatch(t, []string{nodeA.Name, nodeB.Name}, attempted)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cp), cp))
	require.Contains(t, cp.Finalizers, nodeCleanupFinalizer)

	node := &corev1.Node{}
	require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: attempted[0]}, node))
	require.Equal(t, "false", node.Labels[label])
	require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: attempted[1]}, node))
	require.NotContains(t, node.Labels, label)

	_, err = r.reconcileDeletedStackCleanup(t.Context())
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(base.Get(t.Context(), client.ObjectKeyFromObject(cp), cp)))
}

func TestDriverLabelCleanupWaitsForGPUClusterClaimDrain(t *testing.T) {
	cp := testSourceCP()
	gc := testSourceGC()
	gc.Finalizers = append(gc.Finalizers, gpuClusterFinalizer)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{
		driverDeployLabelKey:                  "true",
		vgpuManagerDeployLabelKey:             "false",
		draDriverDeployLabelKey:               "true",
		"nvidia.com/gpu.deploy.device-plugin": "true",
		consts.NVIDIADriverOwnerLabel:         "stale-owner",
	}}}
	c := lifecycleClient(t, cp, gc, node)
	deleteSource(t, c, cp)
	deleteSource(t, c, gc)

	r := &NodeLabelingReconciler{Client: c, APIReader: c}
	for range 2 {
		_, err := r.reconcileDeletedStackCleanup(t.Context())
		require.NoError(t, err)
	}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(gc), gc))
	require.Contains(t, gc.Finalizers, nodeCleanupFinalizer)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.NotContains(t, node.Labels, "nvidia.com/gpu.deploy.device-plugin")
	require.Equal(t, "true", node.Labels[driverDeployLabelKey])
	require.Equal(t, "true", node.Labels[draDriverDeployLabelKey])

	gcReconciler := &GPUClusterReconciler{Client: c, Namespace: "test"}
	_, err := gcReconciler.Reconcile(t.Context(), gccRequest(gc.Name))
	require.NoError(t, err)
	for range 2 {
		_, err := r.reconcileDeletedStackCleanup(t.Context())
		require.NoError(t, err)
	}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(gc), gc)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.NotContains(t, node.Labels, driverDeployLabelKey)
	require.NotContains(t, node.Labels, draDriverDeployLabelKey)
	require.Equal(t, "false", node.Labels[vgpuManagerDeployLabelKey])
	require.Equal(t, "stale-owner", node.Labels[consts.NVIDIADriverOwnerLabel])
}

func TestDriverLabelCleanupChecksDriverCRs(t *testing.T) {
	for _, keepDriver := range []bool{false, true} {
		t.Run(fmt.Sprintf("driver CR exists=%t", keepDriver), func(t *testing.T) {
			cp := testSourceCP()
			cp.Spec.Driver.UseNvidiaDriverCRD = new(true)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{
				driverDeployLabelKey:          "true",
				vgpuManagerDeployLabelKey:     "true",
				consts.NVIDIADriverOwnerLabel: "driver",
			}}}
			objects := []client.Object{cp, node}
			if keepDriver {
				objects = append(objects, &gpu.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "driver"}})
			}
			c := lifecycleClient(t, objects...)
			deleteSource(t, c, cp)

			r := &NodeLabelingReconciler{Client: c, APIReader: c}
			for range 2 {
				_, err := r.reconcileDeletedStackCleanup(t.Context())
				require.NoError(t, err)
			}
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp)))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
			_, hasDriverLabel := node.Labels[driverDeployLabelKey]
			_, hasVGPUManagerLabel := node.Labels[vgpuManagerDeployLabelKey]
			require.Equal(t, keepDriver, hasDriverLabel)
			require.Equal(t, keepDriver, hasVGPUManagerLabel)
		})
	}
}

func TestCleanupErrorDoesNotFreezeUnrelatedNodeAssignment(t *testing.T) {
	cp := testSourceCP()
	gc := testSourceGC()
	old := selectedNode(coexistence.DP)
	old.Labels[devicePluginDeployLabelKey] = "true"
	fresh := selectedNode("")
	fresh.Name = "new-node"
	fresh.Labels[coexistence.ModeLabel] = coexistence.DRA
	base := lifecycleClient(t, cp, gc, old, fresh)
	deleteSource(t, base, cp)

	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*corev1.Node); ok && obj.GetName() == old.Name {
			return fmt.Errorf("old node cleanup denied")
		}
		return c.Patch(ctx, obj, p, opts...)
	}})
	r := &NodeLabelingReconciler{Client: c, APIReader: base, Namespace: "test"}
	_, err := r.Reconcile(t.Context(), ctrl.Request{})
	require.ErrorContains(t, err, "old node cleanup denied")
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(fresh), fresh))
	require.Equal(t, "true", fresh.Labels[draDriverDeployLabelKey])
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(old), old))
	require.Equal(t, coexistence.DP, old.Annotations[coexistence.SelectionAnnotation])
}
