/*
 * Copyright (c) NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controllers

import (
	"context"
	"fmt"
	"testing"

	promcli "github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	upgrade_v1alpha1 "github.com/NVIDIA/k8s-operator-libs/api/upgrade/v1alpha1"
	"github.com/NVIDIA/k8s-operator-libs/pkg/upgrade"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	gpuconsts "github.com/NVIDIA/gpu-operator/internal/consts"
)

func TestUpgradePodReadyPredicate(t *testing.T) {
	newPod := func(labels map[string]string, status corev1.ConditionStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gpu-operator", Labels: labels},
			Spec:       corev1.PodSpec{NodeName: "gpu-node"},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: status},
			}},
		}
	}
	for name, labels := range map[string]map[string]string{
		"ClusterPolicy driver": {DriverLabelKey: DriverLabelValue},
		"NVIDIADriver":         {AppComponentLabelKey: DriverAppComponentLabelValue},
		"OpenShift driver":     {ocpDriverToolkitIdentificationLabel: ocpDriverToolkitIdentificationValue},
		// Both ClusterPolicy and DRA validators use this app label.
		"validator": {"app": "nvidia-operator-validator"},
	} {
		t.Run(name, func(t *testing.T) {
			p := upgradePodReadyPredicate("gpu-operator")
			ready := newPod(labels, corev1.ConditionTrue)
			pending := newPod(labels, corev1.ConditionFalse)
			unknown := newPod(labels, corev1.ConditionUnknown)
			missing := ready.DeepCopy()
			missing.Status.Conditions = nil
			for state, old := range map[string]*corev1.Pod{"not ready": pending, "unknown": unknown, "missing": missing} {
				t.Run(state+" to ready", func(t *testing.T) {
					require.True(t, p.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: old, ObjectNew: ready}))
				})
			}
			require.True(t, p.Create(event.TypedCreateEvent[*corev1.Pod]{Object: ready}), "observe already-ready Pods on informer startup")
			require.False(t, p.Create(event.TypedCreateEvent[*corev1.Pod]{Object: pending}))
			require.False(t, p.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: ready, ObjectNew: pending}))
			require.False(t, p.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: pending, ObjectNew: unknown}))
			updated := ready.DeepCopy()
			updated.ResourceVersion = "2"
			updated.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "driver", RestartCount: 1}}
			require.False(t, p.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: ready, ObjectNew: updated}), "ignore status churn while Ready")
			require.False(t, p.Delete(event.TypedDeleteEvent[*corev1.Pod]{Object: ready}))
			require.False(t, p.Generic(event.TypedGenericEvent[*corev1.Pod]{Object: ready}))
		})
	}

	t.Run("ignore unrelated and unusable Pods", func(t *testing.T) {
		p := upgradePodReadyPredicate("gpu-operator")
		for name, mutate := range map[string]func(*corev1.Pod){
			"different namespace": func(p *corev1.Pod) { p.Namespace = "user-workload" },
			"unrelated operand":   func(p *corev1.Pod) { p.Labels = map[string]string{"app": "nvidia-dcgm-exporter-dra"} },
			"no labels":           func(p *corev1.Pod) { p.Labels = nil },
			"unscheduled":         func(p *corev1.Pod) { p.Spec.NodeName = "" },
			"terminating":         func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now },
		} {
			t.Run(name, func(t *testing.T) {
				ready := newPod(map[string]string{DriverLabelKey: DriverLabelValue}, corev1.ConditionTrue)
				mutate(ready)
				pending := ready.DeepCopy()
				pending.Status.Conditions[0].Status = corev1.ConditionFalse
				require.False(t, p.Create(event.TypedCreateEvent[*corev1.Pod]{Object: ready}))
				require.False(t, p.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: pending, ObjectNew: ready}))
			})
		}
		require.False(t, p.Create(event.TypedCreateEvent[*corev1.Pod]{}))
		require.False(t, p.Update(event.TypedUpdateEvent[*corev1.Pod]{}))
	})
}

func TestSetDrainSpecPodSelector(t *testing.T) {
	tests := []struct {
		name             string
		drainSpec        *upgrade_v1alpha1.DrainSpec
		expectedSelector string
	}{
		{
			name:             "nil DrainSpec should be initialized with default PodSelector",
			drainSpec:        nil,
			expectedSelector: UpgradeSkipDrainLabelSelector,
		},
		{
			name:             "empty PodSelector should be set to default",
			drainSpec:        &upgrade_v1alpha1.DrainSpec{},
			expectedSelector: UpgradeSkipDrainLabelSelector,
		},
		{
			name:             "existing PodSelector should be appended",
			drainSpec:        &upgrade_v1alpha1.DrainSpec{PodSelector: "app=myapp"},
			expectedSelector: fmt.Sprintf("app=myapp,%s", UpgradeSkipDrainLabelSelector),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upgradePolicy := &upgrade_v1alpha1.DriverUpgradePolicySpec{
				AutoUpgrade: true,
				DrainSpec:   tt.drainSpec,
			}

			if upgradePolicy.DrainSpec == nil {
				upgradePolicy.DrainSpec = &upgrade_v1alpha1.DrainSpec{}
			}
			if upgradePolicy.DrainSpec.PodSelector == "" {
				upgradePolicy.DrainSpec.PodSelector = UpgradeSkipDrainLabelSelector
			} else {
				upgradePolicy.DrainSpec.PodSelector =
					fmt.Sprintf("%s,%s", upgradePolicy.DrainSpec.PodSelector, UpgradeSkipDrainLabelSelector)
			}

			assert.NotNil(t, upgradePolicy.DrainSpec)
			assert.Equal(t, tt.expectedSelector, upgradePolicy.DrainSpec.PodSelector)
		})
	}
}

func TestUpgradeNodeLabelsChanged(t *testing.T) {
	tests := []struct {
		name      string
		oldLabels map[string]string
		newLabels map[string]string
		expected  bool
	}{
		{
			name:      "upgrade state changes",
			oldLabels: map[string]string{upgrade.GetUpgradeStateLabelKey(): upgrade.UpgradeStateUpgradeRequired},
			newLabels: map[string]string{upgrade.GetUpgradeStateLabelKey(): upgrade.UpgradeStateDone},
			expected:  true,
		},
		{
			name:      "skip label changes",
			oldLabels: map[string]string{upgrade.GetUpgradeSkipNodeLabelKey(): "false"},
			newLabels: map[string]string{upgrade.GetUpgradeSkipNodeLabelKey(): "true"},
			expected:  true,
		},
		{
			name:      "unrelated label changes",
			oldLabels: map[string]string{"example.com/label": "old"},
			newLabels: map[string]string{"example.com/label": "new"},
			expected:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, upgradeNodeLabelsChanged(tc.oldLabels, tc.newLabels))
		})
	}
}

// fakeUpgradeStateManager records BuildState/ApplyState calls and serves a canned state.
type fakeUpgradeStateManager struct {
	state           upgrade.ClusterUpgradeState
	buildCalls      int
	buildNamespace  string
	buildLabels     map[string]string
	buildFilters    []upgrade.DaemonSetFilter
	applyCalls      int
	appliedState    *upgrade.ClusterUpgradeState
	appliedPolicies []*upgrade_v1alpha1.DriverUpgradePolicySpec
}

func (f *fakeUpgradeStateManager) GetTotalManagedNodes(*upgrade.ClusterUpgradeState) int { return 0 }
func (f *fakeUpgradeStateManager) GetUpgradesInProgress(*upgrade.ClusterUpgradeState) int {
	return 0
}
func (f *fakeUpgradeStateManager) GetUpgradesDone(*upgrade.ClusterUpgradeState) int { return 0 }
func (f *fakeUpgradeStateManager) GetUpgradesAvailable(*upgrade.ClusterUpgradeState, int, int) int {
	return 0
}
func (f *fakeUpgradeStateManager) GetUpgradesFailed(*upgrade.ClusterUpgradeState) int  { return 0 }
func (f *fakeUpgradeStateManager) GetUpgradesPending(*upgrade.ClusterUpgradeState) int { return 0 }
func (f *fakeUpgradeStateManager) IsPodDeletionEnabled() bool                          { return false }
func (f *fakeUpgradeStateManager) IsValidationEnabled() bool                           { return false }

func (f *fakeUpgradeStateManager) WithPodDeletionEnabled(upgrade.PodDeletionFilter) upgrade.ClusterUpgradeStateManager {
	return f
}

func (f *fakeUpgradeStateManager) WithValidationEnabled(string) upgrade.ClusterUpgradeStateManager {
	return f
}

func (f *fakeUpgradeStateManager) WithRestartOnlyPredicate(upgrade.RestartOnlyPredicate) upgrade.ClusterUpgradeStateManager {
	return f
}

func (f *fakeUpgradeStateManager) BuildState(_ context.Context, namespace string, driverLabels map[string]string, filters ...upgrade.DaemonSetFilter) (*upgrade.ClusterUpgradeState, error) {
	f.buildCalls++
	f.buildNamespace = namespace
	f.buildLabels = driverLabels
	f.buildFilters = filters
	return &f.state, nil
}

func (f *fakeUpgradeStateManager) ApplyState(_ context.Context, state *upgrade.ClusterUpgradeState, upgradePolicy *upgrade_v1alpha1.DriverUpgradePolicySpec) error {
	f.applyCalls++
	f.appliedState = state
	f.appliedPolicies = append(f.appliedPolicies, upgradePolicy)
	return nil
}

// newTestOperatorMetrics builds only the gauges the upgrade reconciler touches.
func newTestOperatorMetrics() *OperatorMetrics {
	newGauge := func(name string) promcli.Gauge {
		return promcli.NewGauge(promcli.GaugeOpts{Name: name})
	}
	return &OperatorMetrics{
		reconciliationStatus:     newGauge("test_reconciliation_status"),
		driverAutoUpgradeEnabled: newGauge("test_driver_auto_upgrade_enabled"),
		upgradesInProgress:       newGauge("test_upgrades_in_progress"),
		upgradesDone:             newGauge("test_upgrades_done"),
		upgradesAvailable:        newGauge("test_upgrades_available"),
		upgradesFailed:           newGauge("test_upgrades_failed"),
		upgradesPending:          newGauge("test_upgrades_pending"),
	}
}

const testOperatorNamespace = "test-operator-namespace"

func newTestUpgradeReconciler(t *testing.T, objs ...client.Object) (*UpgradeReconciler, *fakeUpgradeStateManager) {
	t.Helper()
	upgrade.SetDriverName("gpu")

	scheme := runtime.NewScheme()
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	stateManager := &fakeUpgradeStateManager{state: upgrade.NewClusterUpgradeState()}
	r := &UpgradeReconciler{
		Client:            fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
		Scheme:            scheme,
		StateManager:      stateManager,
		OperatorMetrics:   newTestOperatorMetrics(),
		OperatorNamespace: testOperatorNamespace,
	}
	return r, stateManager
}

func upgradeSingletonRequest() ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: upgradeControllerSingletonName}}
}

func nodeWithUpgradeState(name, owner string) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   name,
		Labels: map[string]string{upgrade.GetUpgradeStateLabelKey(): "upgrade-required"},
	}}
	if owner != "" {
		node.Labels[gpuconsts.NVIDIADriverOwnerLabel] = owner
	}
	return node
}

// TestUpgradeReconcileWithoutConfigSources covers the preinstalled-driver scenario: no
// ClusterPolicy and no NVIDIADriver CRs must leave the cluster untouched apart from
// clearing stale upgrade-state labels.
func TestUpgradeReconcileWithoutConfigSources(t *testing.T) {
	tests := []struct {
		name       string
		gpuCluster *nvidiav1alpha1.GPUCluster
	}{
		{name: "with a GPUCluster", gpuCluster: &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "gpu-cluster"}}},
		{name: "without a GPUCluster"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := nodeWithUpgradeState("node-1", "")
			objs := []client.Object{node}
			if tt.gpuCluster != nil {
				objs = append(objs, tt.gpuCluster)
			}
			r, stateManager := newTestUpgradeReconciler(t, objs...)

			result, err := r.Reconcile(context.Background(), upgradeSingletonRequest())
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)
			assert.Zero(t, stateManager.buildCalls)
			assert.Zero(t, stateManager.applyCalls)

			// The stale upgrade-state label is stripped; no CR by design is not an error.
			updated := &corev1.Node{}
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: node.Name}, updated))
			assert.NotContains(t, updated.Labels, upgrade.GetUpgradeStateLabelKey())
		})
	}
}

func TestUpgradeReconcileNVIDIADriverWithoutClusterPolicy(t *testing.T) {
	nvd := &nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "gpu-driver"}}
	node := nodeWithUpgradeState("node-1", nvd.Name)
	r, stateManager := newTestUpgradeReconciler(t, nvd, node)
	stateManager.state.NodeStates["upgrade-required"] = []*upgrade.NodeUpgradeState{{Node: node}}

	result, err := r.Reconcile(context.Background(), upgradeSingletonRequest())
	require.NoError(t, err)
	assert.Equal(t, plannedRequeueInterval, result.RequeueAfter)

	assert.Equal(t, 1, stateManager.buildCalls)
	assert.Equal(t, testOperatorNamespace, stateManager.buildNamespace)
	assert.Equal(t, map[string]string{AppComponentLabelKey: DriverAppComponentLabelValue}, stateManager.buildLabels)
	assert.Empty(t, stateManager.buildFilters)

	require.Len(t, stateManager.appliedPolicies, 1)
	assert.True(t, stateManager.appliedPolicies[0].AutoUpgrade, "nil upgradePolicy must default to autoUpgrade enabled")
}

func TestUpgradeReconcileNVIDIADriverAutoUpgradeDisabledScope(t *testing.T) {
	enabled := &nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "enabled-driver"}}
	disabled := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "disabled-driver"},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			UpgradePolicy: &nvidiav1alpha1.DriverUpgradePolicySpec{AutoUpgrade: false},
		},
	}
	enabledNode := nodeWithUpgradeState("node-enabled", enabled.Name)
	disabledNode := nodeWithUpgradeState("node-disabled", disabled.Name)
	r, stateManager := newTestUpgradeReconciler(t, enabled, disabled, enabledNode, disabledNode)
	stateManager.state.NodeStates["upgrade-required"] = []*upgrade.NodeUpgradeState{{Node: enabledNode}, {Node: disabledNode}}

	_, err := r.Reconcile(context.Background(), upgradeSingletonRequest())
	require.NoError(t, err)

	// Cleanup is scoped to the disabled CR's nodes; the enabled CR still gets ApplyState.
	assert.Equal(t, 1, stateManager.applyCalls)
	updated := &corev1.Node{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: disabledNode.Name}, updated))
	assert.NotContains(t, updated.Labels, upgrade.GetUpgradeStateLabelKey())
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: enabledNode.Name}, updated))
	assert.Contains(t, updated.Labels, upgrade.GetUpgradeStateLabelKey())
}

func TestUpgradeReconcileClusterPolicyPaths(t *testing.T) {
	componentLabel := map[string]string{AppComponentLabelKey: DriverAppComponentLabelValue}
	requeue := ctrl.Result{RequeueAfter: plannedRequeueInterval}

	testCases := map[string]struct {
		openshift          string
		dtkEnabled         bool
		sandbox            bool
		useNvidiaDriverCRD bool
		wantResult         ctrl.Result
		wantBuildLabels    map[string]string
		wantApplyCalls     int
		wantLabelRemoved   bool
	}{
		"before first ClusterPolicy reconcile": {
			wantResult:      requeue,
			wantBuildLabels: componentLabel,
			wantApplyCalls:  1,
		},
		"OpenShift with DTK enabled": {
			openshift:       "4.17",
			dtkEnabled:      true,
			wantResult:      requeue,
			wantBuildLabels: componentLabel,
			wantApplyCalls:  1,
		},
		"OpenShift without DTK": {
			openshift:       "4.17",
			wantResult:      requeue,
			wantBuildLabels: componentLabel,
			wantApplyCalls:  1,
		},
		"sandbox workloads clean up and skip": {
			sandbox:          true,
			wantResult:       ctrl.Result{},
			wantLabelRemoved: true,
		},
		"useNvidiaDriverCRD takes the NVIDIADriver path": {
			useNvidiaDriverCRD: true,
			wantResult:         requeue,
			wantBuildLabels:    componentLabel,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			prevOpenshift, prevDTK := clusterPolicyCtrl.openshift, clusterPolicyCtrl.ocpDriverToolkit.enabled
			t.Cleanup(func() {
				clusterPolicyCtrl.openshift, clusterPolicyCtrl.ocpDriverToolkit.enabled = prevOpenshift, prevDTK
			})
			clusterPolicyCtrl.openshift, clusterPolicyCtrl.ocpDriverToolkit.enabled = tc.openshift, tc.dtkEnabled

			cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"}}
			cp.Spec.Driver.UpgradePolicy = &upgrade_v1alpha1.DriverUpgradePolicySpec{AutoUpgrade: true}
			cp.Spec.SandboxWorkloads.Enabled = &tc.sandbox
			cp.Spec.Driver.UseNvidiaDriverCRD = &tc.useNvidiaDriverCRD
			node := nodeWithUpgradeState("node-1", "")
			nvd := &nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "gpu-driver"}}
			r, stateManager := newTestUpgradeReconciler(t, cp, node, nvd)

			result, err := r.Reconcile(context.Background(), upgradeSingletonRequest())
			require.NoError(t, err)
			assert.Equal(t, tc.wantResult, result)
			assert.Equal(t, tc.wantBuildLabels, stateManager.buildLabels)
			assert.Equal(t, tc.wantApplyCalls, stateManager.applyCalls)

			updated := &corev1.Node{}
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: node.Name}, updated))
			if tc.wantLabelRemoved {
				assert.NotContains(t, updated.Labels, upgrade.GetUpgradeStateLabelKey())
			} else {
				assert.Contains(t, updated.Labels, upgrade.GetUpgradeStateLabelKey())
			}
		})
	}
}

func TestUpgradeReconcileClusterPolicyFiltersNVIDIADriverDaemonSets(t *testing.T) {
	ownedDaemonSet := func(apiVersion, kind string) *appsv1.DaemonSet {
		isController := true
		return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
			OwnerReferences: []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: "owner", Controller: &isController}},
		}}
	}
	cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"}}
	cp.Spec.Driver.UpgradePolicy = &upgrade_v1alpha1.DriverUpgradePolicySpec{AutoUpgrade: true}
	r, stateManager := newTestUpgradeReconciler(t, cp)

	_, err := r.Reconcile(context.Background(), upgradeSingletonRequest())
	require.NoError(t, err)
	require.Equal(t, 1, stateManager.applyCalls)
	require.Len(t, stateManager.buildFilters, 1)
	filter := stateManager.buildFilters[0]
	assert.True(t, filter(ownedDaemonSet(gpuv1.SchemeGroupVersion.String(), "ClusterPolicy")))
	assert.False(t, filter(ownedDaemonSet(nvidiav1alpha1.SchemeGroupVersion.String(), "NVIDIADriver")))
	assert.True(t, filter(&appsv1.DaemonSet{}))
	assert.True(t, filter(ownedDaemonSet("other.example.com/v1alpha1", "NVIDIADriver")))

	nonController := ownedDaemonSet(nvidiav1alpha1.SchemeGroupVersion.String(), "NVIDIADriver")
	nonController.OwnerReferences[0].Controller = nil
	assert.True(t, filter(nonController))
}
