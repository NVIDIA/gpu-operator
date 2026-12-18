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
	"sort"
	"testing"
	"time"

	"github.com/NVIDIA/k8s-operator-libs/pkg/upgrade"
	promcli "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
	"github.com/NVIDIA/gpu-operator/internal/conditions"
	"github.com/NVIDIA/gpu-operator/internal/state"
)

// newGPUClusterReconciler builds a reconciler over a fake client seeded with objs. The
// status subresource is registered so Status().Update persists.
func newGPUClusterReconciler(t *testing.T, objs ...client.Object) (*GPUClusterReconciler, client.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	// The reconciler labels the operator namespace for adminAccess, so it must exist.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-namespace"}}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(append([]client.Object{ns}, objs...)...).
		WithStatusSubresource(&nvidiav1alpha1.GPUCluster{}, &gpuv1.ClusterPolicy{}).
		Build()

	return &GPUClusterReconciler{
		Client:           c,
		Scheme:           scheme,
		Namespace:        "test-namespace",
		draManifestDir:   "../manifests/state-dra-driver",
		stateManager:     &fakeStateManager{results: state.Results{Status: state.SyncStateReady}},
		conditionUpdater: &FakeConditionUpdater{},
		recorder:         events.NewFakeRecorder(100),
	}, c
}

// fakeStateManager returns canned SyncState results so the controller tests don't load
// real manifests. It records the last info catalog passed to SyncState so tests can
// assert on its entries. GetWatchSources is promoted from the embedded (nil) interface
// and is never called here — only SetupWithManager calls it, which these tests skip.
type fakeStateManager struct {
	state.Manager
	results     state.Results
	lastCatalog state.InfoCatalog
}

func (f *fakeStateManager) SyncState(_ context.Context, _ any, catalog state.InfoCatalog) state.Results {
	f.lastCatalog = catalog
	return f.results
}

func gccReconcile(t *testing.T, r *GPUClusterReconciler, name string) {
	t.Helper()
	// Observe initial adoption on the second pass.
	for range 2 {
		_, err := r.Reconcile(t.Context(), gccRequest(name))
		require.NoError(t, err)
	}
}

func gccRequest(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}
}

func gccState(t *testing.T, c client.Client, name string) nvidiav1alpha1.State {
	t.Helper()
	instance := &nvidiav1alpha1.GPUCluster{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: name}, instance))
	return instance.Status.State
}

// Empty state set, so SyncState reports ready.
func TestGPUClusterReconcileReady(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "config"},
	}
	r, c := newGPUClusterReconciler(t, cfg)

	gccReconcile(t, r, cfg.Name)

	instance := &nvidiav1alpha1.GPUCluster{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: cfg.Name}, instance))
	require.Equal(t, nvidiav1alpha1.Ready, instance.Status.State)
	require.Equal(t, "test-namespace", instance.Status.Namespace)
}

// Before GPUCluster applied Pod security settings, the plugin could be running
// even though the shared non-root policy conflicts with its UID 0 init containers.
func TestGPUClusterReconcilePreservesPluginOnNonRootConflict(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config", UID: "gpucluster-uid"}}
	cfg.Status.State = nvidiav1alpha1.Ready
	cfg.Spec.Daemonsets.PodSecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: new(true)}

	plugin := gccOwnedDaemonSet("nvidia-dra-driver-kubelet-plugin", cfg, false)
	plugin.Spec.Template.Spec.InitContainers = []corev1.Container{{
		Name:            "driver-validation",
		SecurityContext: &corev1.SecurityContext{RunAsUser: new(int64(0))},
	}}

	r, c := newGPUClusterReconciler(t, cfg, plugin)
	r.conditionUpdater = conditions.NewGPUClusterUpdater(c)
	manager := r.stateManager.(*fakeStateManager)

	gccReconcile(t, r, cfg.Name)

	require.Nil(t, manager.lastCatalog, "no operand should sync while the policy conflicts")
	current := &nvidiav1alpha1.GPUCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cfg), current))
	require.Equal(t, nvidiav1alpha1.NotReady, current.Status.State)

	problem := meta.FindStatusCondition(current.Status.Conditions, conditions.Error)
	require.NotNil(t, problem)
	require.Equal(t, metav1.ConditionTrue, problem.Status)
	require.Equal(t, conditions.PrerequisiteNotMet, problem.Reason)
	require.Contains(t, problem.Message, "spec.daemonsets.podSecurityContext.runAsNonRoot")
	require.Contains(t, problem.Message, "root")

	// A repair failure must be retried without resuming the rollout.
	dir := r.draManifestDir
	r.draManifestDir = t.TempDir()
	_, err := r.Reconcile(t.Context(), gccRequest(cfg.Name))
	require.ErrorContains(t, err, "repair DRA ResourceSlice admission")
	r.draManifestDir = dir

	key := client.ObjectKey{Name: "resourceslices-policy-nvidia-dra-driver"}
	for _, control := range []client.Object{&admissionv1.ValidatingAdmissionPolicy{}, &admissionv1.ValidatingAdmissionPolicyBinding{}} {
		require.NoError(t, c.Get(t.Context(), key, control))
		require.NoError(t, c.Delete(t.Context(), control))
		gccReconcile(t, r, cfg.Name)
		require.NoError(t, c.Get(t.Context(), key, control))
		require.True(t, metav1.IsControlledBy(control, cfg))
	}
	require.Nil(t, manager.lastCatalog)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cfg), current))

	stored := &appsv1.DaemonSet{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(plugin), stored))
	require.Equal(t, plugin.Spec.Template, stored.Spec.Template)

	current.Spec.Daemonsets.PodSecurityContext.RunAsNonRoot = new(false)
	require.NoError(t, c.Update(t.Context(), current))
	gccReconcile(t, r, cfg.Name)
	require.NotNil(t, manager.lastCatalog)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cfg), current))
	require.Equal(t, nvidiav1alpha1.Ready, current.Status.State)
	require.True(t, meta.IsStatusConditionFalse(current.Status.Conditions, conditions.Error))
}

// Operand states that are not ready without an error are named in the OperandNotReady condition.
func TestGPUClusterReconcileOperandNotReady(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "config"},
	}
	r, c := newGPUClusterReconciler(t, cfg)
	r.stateManager = &fakeStateManager{results: state.Results{
		Status: state.SyncStateNotReady,
		StatesStatus: []state.Result{
			{StateName: "state-dra-driver", Status: state.SyncStateNotReady},
			{StateName: "state-dra-validator", Status: state.SyncStateReady},
		},
	}}
	updater := &FakeConditionUpdater{}
	r.conditionUpdater = updater

	gccReconcile(t, r, cfg.Name)

	require.Equal(t, nvidiav1alpha1.NotReady, gccState(t, c, cfg.Name))
	require.Equal(t, conditions.OperandNotReady, updater.LastErrorReason)
	require.Equal(t, "Waiting for operand pods to be ready; states not ready: [state-dra-driver]", updater.LastErrorMessage)
}

// The GPUCluster path sets the same GPU node gauge as the ClusterPolicy path.
func TestGPUClusterReconcileRecordsGPUNodeCount(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "config"},
	}
	gpuNode := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"nvidia.com/gpu.present": "true"},
		}}
	}
	cpuNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cpu-0"}}
	r, _ := newGPUClusterReconciler(t, cfg, gpuNode("gpu-0"), gpuNode("gpu-1"), cpuNode)
	r.OperatorMetrics = &OperatorMetrics{gpuNodesTotal: promcli.NewGauge(promcli.GaugeOpts{})}

	gccReconcile(t, r, cfg.Name)

	require.Equal(t, float64(2), gaugeValue(t, r.OperatorMetrics.gpuNodesTotal))
}

// The gauge is updated even when a conflicting ClusterPolicy stops the reconcile
// before any state is synced.
func TestGPUClusterReconcileRecordsGPUNodeCountWithConflict(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "config"},
	}
	cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"}}
	gpuNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "gpu-0",
		Labels: map[string]string{"nvidia.com/gpu.present": "true"},
	}}
	r, _ := newGPUClusterReconciler(t, cfg, cp, gpuNode)
	r.OperatorMetrics = &OperatorMetrics{gpuNodesTotal: promcli.NewGauge(promcli.GaugeOpts{})}
	updater := &FakeConditionUpdater{}
	r.conditionUpdater = updater

	gccReconcile(t, r, cfg.Name)

	require.Equal(t, conditions.PrerequisiteNotMet, updater.LastErrorReason)
	require.Equal(t, float64(1), gaugeValue(t, r.OperatorMetrics.gpuNodesTotal))
}

func gaugeValue(t *testing.T, g promcli.Gauge) float64 {
	t.Helper()
	m := &dto.Metric{}
	require.NoError(t, g.Write(m))
	return m.GetGauge().GetValue()
}

func TestGPUClusterOperandNotReadyMessage(t *testing.T) {
	tests := []struct {
		name     string
		results  []state.Result
		expected string
	}{
		{
			name:     "no results",
			expected: "Waiting for operand pods to be ready",
		},
		{
			name: "ready and ignored states are omitted",
			results: []state.Result{
				{StateName: "state-a", Status: state.SyncStateReady},
				{StateName: "state-b", Status: state.SyncStateIgnore},
			},
			expected: "Waiting for operand pods to be ready",
		},
		{
			name: "not ready and errored states are listed in order",
			results: []state.Result{
				{StateName: "state-a", Status: state.SyncStateNotReady},
				{StateName: "state-b", Status: state.SyncStateReady},
				{StateName: "state-c", Status: state.SyncStateError},
			},
			expected: "Waiting for operand pods to be ready; states not ready: [state-a state-c]",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, gpuClusterOperandNotReadyMessage(tc.results))
		})
	}
}

func TestGPUClusterReconcileLabelsNamespaceForAdminAccess(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config"}}
	r, c := newGPUClusterReconciler(t, cfg)

	gccReconcile(t, r, cfg.Name)

	ns := &corev1.Namespace{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "test-namespace"}, ns))
	require.Equal(t, "true", ns.Labels[draAdminNamespaceLabelKey])
}

func TestGPUClusterReconcileNotFound(t *testing.T) {
	r, _ := newGPUClusterReconciler(t)

	res, err := r.Reconcile(t.Context(), gccRequest("missing"))
	require.NoError(t, err)
	require.Zero(t, res)
}

func TestGPUClusterReconcileAddsFinalizer(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config"}}
	r, c := newGPUClusterReconciler(t, cfg)

	gccReconcile(t, r, cfg.Name)

	instance := &nvidiav1alpha1.GPUCluster{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: cfg.Name}, instance))
	require.Contains(t, instance.Finalizers, gpuClusterFinalizer)
}

// gccOwnedDaemonSet returns a DaemonSet controlled by cr, optionally consuming a
// ResourceClaim. Extra finalizers keep it around after Delete so tests can observe the
// draining phase (the fake client has no garbage collector to hold it like foreground
// deletion would).
func gccOwnedDaemonSet(name string, cr *nvidiav1alpha1.GPUCluster, claims bool, finalizers ...string) *appsv1.DaemonSet {
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "test-namespace",
			Finalizers: finalizers,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: nvidiav1alpha1.SchemeGroupVersion.String(),
				Kind:       "GPUCluster",
				Name:       cr.Name,
				UID:        cr.UID,
				Controller: new(true),
			}},
		},
	}
	if claims {
		ds.Spec.Template.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu"}}
	}
	return ds
}

// Deleting the GPUCluster first drains ResourceClaim-consuming DaemonSets (the pods
// that need the DRA kubelet plugin to unprepare their claims) while holding the CR via
// finalizer; only once they are gone is the finalizer removed, releasing everything
// else (including the kubelet plugin) to garbage collection.
func TestGPUClusterTeardownDrainsClaimConsumersFirst(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{
		Name:       "config",
		UID:        "gpucluster-uid",
		Finalizers: []string{gpuClusterFinalizer},
	}}
	consumer := gccOwnedDaemonSet("nvidia-dra-validator", cfg, true, "test.nvidia.com/hold")
	plugin := gccOwnedDaemonSet("nvidia-dra-driver-kubelet-plugin", cfg, false)
	r, c := newGPUClusterReconciler(t, cfg, consumer, plugin)

	require.NoError(t, c.Delete(t.Context(), cfg))

	// First pass: the claim consumer is deleted and still draining, so the CR is held.
	res, err := r.Reconcile(t.Context(), gccRequest(cfg.Name))
	require.NoError(t, err)
	require.NotZero(t, res.RequeueAfter)

	ds := &appsv1.DaemonSet{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: consumer.Name, Namespace: "test-namespace"}, ds))
	require.False(t, ds.DeletionTimestamp.IsZero())
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: plugin.Name, Namespace: "test-namespace"}, ds))
	require.True(t, ds.DeletionTimestamp.IsZero(), "kubelet plugin must not be deleted while consumers drain")
	instance := &nvidiav1alpha1.GPUCluster{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: cfg.Name}, instance))
	require.Contains(t, instance.Finalizers, gpuClusterFinalizer)

	// Consumer finishes draining (drop the finalizer holding it).
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: consumer.Name, Namespace: "test-namespace"}, ds))
	ds.Finalizers = nil
	require.NoError(t, c.Update(t.Context(), ds))

	// Second pass: finalizer removed, CR released to garbage collection.
	res, err = r.Reconcile(t.Context(), gccRequest(cfg.Name))
	require.NoError(t, err)
	require.Zero(t, res)
	err = c.Get(t.Context(), types.NamespacedName{Name: cfg.Name}, instance)
	require.True(t, apierrors.IsNotFound(err))
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: plugin.Name, Namespace: "test-namespace"}, ds))
}

func TestGPUClusterWaitsForClusterPolicyWithEqualTimestamp(t *testing.T) {
	cfg := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config"}}
	cp := testSourceCP()
	cfg.CreationTimestamp = cp.CreationTimestamp
	adopted := cp.Status.Conditions
	cp.Status.Conditions = nil
	r, c := newGPUClusterReconciler(t, cfg, cp)

	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.NotReady, gccState(t, c, cfg.Name))
	require.Contains(t, r.conditionUpdater.(*FakeConditionUpdater).LastErrorMessage, "NodeAdoptionPending")

	cp.Status.Conditions = adopted
	require.NoError(t, c.Status().Update(t.Context(), cp))
	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.Ready, gccState(t, c, cfg.Name))
}

func TestGPUClusterAdoptionDuringQueuedDriverUpgrade(t *testing.T) {
	ctx := t.Context()
	cp, gc := testSourceCP(), testSourceGC()
	stateKey := upgrade.GetUpgradeStateLabelKey()
	validating := selectedNode(allocator.DP)
	validating.Name = "validating"
	validating.Labels[allocator.ModeLabel] = allocator.DRA
	validating.Labels[devicePluginDeployLabelKey] = "true"
	validating.Labels[stateKey] = upgrade.UpgradeStateValidationRequired
	queued := validating.DeepCopy()
	queued.Name = "queued"
	queued.Labels[stateKey] = upgrade.UpgradeStateUpgradeRequired
	r, c := newGPUClusterReconciler(t, cp, gc, validating, queued)
	labeler := &nodeLabelingController{client: c, clusterPolicy: cp, gpuCluster: gc}

	// A queued node still needs its DRA selection recorded before adoption.
	blocker, err := stackPlacementBlocker(ctx, c, gc, "")
	require.NoError(t, err)
	require.Contains(t, blocker, "Node queued is waiting for its dra selection to be recorded")

	_, err = labeler.labelGPUNodes(ctx)
	require.NoError(t, err)
	gccReconcile(t, r, gc.Name)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(gc), gc))
	require.True(t, nodeSelectionInitializedTrue(gc))
	require.NotNil(t, r.stateManager.(*fakeStateManager).lastCatalog)
	for _, node := range []*corev1.Node{validating, queued} {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), node))
		require.Equal(t, allocator.DRA, node.Annotations[allocator.SelectionAnnotation])
		require.Equal(t, "true", node.Labels[draValidatorDeployLabelKey])
	}
	require.Equal(t, upgrade.UpgradeStateUpgradeRequired, queued.Labels[stateKey])
}

func TestGPUClusterRemainsReadyWithNewerClusterPolicy(t *testing.T) {
	cfg := testSourceGC()
	r, c := newGPUClusterReconciler(t, cfg)
	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.Ready, gccState(t, c, cfg.Name))

	cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: "cluster-policy", CreationTimestamp: metav1.NewTime(cfg.CreationTimestamp.Add(time.Second)),
	}}
	require.NoError(t, c.Create(t.Context(), cp))
	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.Ready, gccState(t, c, cfg.Name))
}

func TestGPUClusterRejectsCustomClusterPolicyHostRoot(t *testing.T) {
	cp := testSourceCP()
	cp.Spec.Driver.Enabled = new(true)
	cp.Spec.Driver.UseNvidiaDriverCRD = new(true)
	cp.Spec.HostPaths.RootFS = "/cp-root"
	r, c := newGPUClusterReconciler(t, cp)
	cfg := testSourceGC()
	require.NoError(t, c.Create(t.Context(), cfg))

	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.NotReady, gccState(t, c, cfg.Name))
	updater := r.conditionUpdater.(*FakeConditionUpdater)
	require.Equal(t, conditions.PrerequisiteNotMet, updater.LastErrorReason)
	require.Contains(t, updater.LastErrorMessage, "spec.hostPaths.rootFS")
	require.Nil(t, r.stateManager.(*fakeStateManager).lastCatalog)

	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp))
	cp.Spec.HostPaths.RootFS = "/"
	require.NoError(t, c.Update(t.Context(), cp))
	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.Ready, gccState(t, c, cfg.Name))
}

func TestGPUClusterKeepsPlacementDuringLiveHostRootEdit(t *testing.T) {
	cp, cfg := testSourceCP(), testSourceGC()
	node := selectedNode(allocator.DRA)
	updateGPUClusterStateLabels(node.Labels)
	r, c := newGPUClusterReconciler(t, cfg, cp, node)
	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.Ready, gccState(t, c, cfg.Name))

	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp))
	cp.Spec.HostPaths.RootFS = "/custom-root"
	require.NoError(t, c.Update(t.Context(), cp))

	labeler := &NodeLabelingReconciler{Client: c, Namespace: r.Namespace}
	_, err := labeler.Reconcile(t.Context(), ctrl.Request{})
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
	require.Equal(t, allocator.DRA, node.Annotations[allocator.SelectionAnnotation])
	require.Equal(t, "true", node.Labels[draDriverDeployLabelKey])
	require.Equal(t, "true", node.Labels[draDCGMDeployLabelKey])
	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.Ready, gccState(t, c, cfg.Name))
}

func TestGPUClusterWaitsWhenHostRootChangesDuringAdoption(t *testing.T) {
	cp, cfg := testSourceCP(), testSourceGC()
	cp.Spec.HostPaths.RootFS = "/"
	node := selectedNode("")
	node.Labels[allocator.ModeLabel] = allocator.DRA
	r, c := newGPUClusterReconciler(t, cp, cfg, node)

	updated := false
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if _, ok := list.(*gpuv1.ClusterPolicyList); ok && !updated {
				// Let prerequisite validation see the old root and adoption see the edit.
				updated = true
				var current gpuv1.ClusterPolicy
				if err := c.Get(ctx, client.ObjectKeyFromObject(cp), &current); err != nil {
					return err
				}
				current.Spec.HostPaths.RootFS = "/custom-root"
				return c.Update(ctx, &current)
			}
			return nil
		},
	})

	result, err := r.Reconcile(t.Context(), gccRequest(cfg.Name))
	require.NoError(t, err)
	require.Equal(t, lifecycleRetry, result.RequeueAfter)
	require.True(t, updated)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cfg), cfg))
	require.False(t, nodeSelectionInitializedTrue(cfg))

	gccReconcile(t, r, cfg.Name)
	require.Equal(t, nvidiav1alpha1.NotReady, gccState(t, c, cfg.Name))
	require.Contains(t, r.conditionUpdater.(*FakeConditionUpdater).LastErrorMessage, "spec.hostPaths.rootFS")
	require.Nil(t, r.stateManager.(*fakeStateManager).lastCatalog)
}

func TestEnqueueAllGPUClusters(t *testing.T) {
	r, _ := newGPUClusterReconciler(t,
		&nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config-a"}},
		&nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config-b"}},
	)

	requests := r.enqueueAllGPUClusters(t.Context(), nil)

	require.Len(t, requests, 2)
	got := []string{requests[0].String(), requests[1].String()}
	sort.Strings(got)
	require.Equal(t, []string{"/config-a", "/config-b"}, got)
}
