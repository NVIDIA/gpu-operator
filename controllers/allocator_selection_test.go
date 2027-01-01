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
	"encoding/json"
	"maps"
	"testing"

	"github.com/NVIDIA/k8s-operator-libs/pkg/upgrade"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
)

func selectedNode(record string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{commonGPULabelKey: "true", "feature.node.kubernetes.io/pci-10de.present": "true"}}}
	if record != "" {
		n.Annotations = map[string]string{allocator.SelectionAnnotation: record}
	}
	return n
}

func TestNodeSelectionPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		cp, gc                     bool
		mode                       *string
		record, defaultStack, want string
		hostRoot                   string
		dp, dra, invalid           bool
	}{
		"sole CP":          {cp: true, want: allocator.DP, dp: true},
		"sole GC":          {gc: true, want: allocator.DRA, dra: true},
		"both default DP":  {cp: true, gc: true, want: allocator.DP, dp: true},
		"both default DRA": {cp: true, gc: true, defaultStack: allocator.DRA, want: allocator.DRA, dra: true},
		"custom CP host root blocks DRA placement":         {cp: true, gc: true, hostRoot: "/cp-root", mode: new(allocator.DRA)},
		"custom CP host root preserves DP placement":       {cp: true, gc: true, hostRoot: "/cp-root", record: allocator.DP, want: allocator.DP, dp: true},
		"unavailable DRA default stays unrecorded":         {cp: true, defaultStack: allocator.DRA},
		"unavailable DP default stays unrecorded":          {gc: true, defaultStack: allocator.DP},
		"existing selection ignores new default":           {cp: true, gc: true, record: allocator.DP, defaultStack: allocator.DRA, want: allocator.DP, dp: true},
		"sole GC replaces stale DP":                        {gc: true, record: allocator.DP, want: allocator.DRA, dra: true},
		"removed mode keeps DRA":                           {cp: true, gc: true, record: allocator.DRA, want: allocator.DRA, dra: true},
		"explicit missing source":                          {gc: true, mode: new(allocator.DP)},
		"explicit missing source keeps older valid record": {gc: true, mode: new(allocator.DP), record: allocator.DRA, want: allocator.DRA},
		"explicit repairs record":                          {gc: true, mode: new(allocator.DRA), record: "bad", want: allocator.DRA, dra: true},
		"repair waits for eligible source":                 {cp: true, mode: new(allocator.DRA), record: "bad", want: "bad"},
		"invalid mode":                                     {cp: true, mode: new("bad"), invalid: true},
		"invalid record":                                   {cp: true, record: "bad", want: "bad", invalid: true},
	} {
		t.Run(name, func(t *testing.T) {
			nlc := &nodeLabelingController{client: lifecycleClient(t), logger: logr.Discard(), defaultStack: tc.defaultStack}
			if tc.cp {
				nlc.clusterPolicy = testSourceCP()
				nlc.clusterPolicy.Spec.HostPaths.RootFS = tc.hostRoot
			}
			if tc.gc {
				nlc.gpuCluster = testSourceGC()
			}
			node := selectedNode(tc.record)
			if tc.mode != nil {
				node.Labels[allocator.ModeLabel] = *tc.mode
			}
			_, err := nlc.reconcileNodeAllocator(t.Context(), node)
			require.Equal(t, tc.invalid, err != nil)
			require.Equal(t, tc.want, node.Annotations[allocator.SelectionAnnotation])
			require.Equal(t, tc.dp, node.Labels[devicePluginDeployLabelKey] == "true")
			require.Equal(t, tc.dra, node.Labels[draDriverDeployLabelKey] == "true")
			changed, _ := nlc.reconcileNodeAllocator(t.Context(), node)
			require.False(t, changed, "reconciliation must converge")
		})
	}
}

func TestInitialAdoptionDuringFailedDriverUpgrade(t *testing.T) {
	ctx := t.Context()
	cp := testSourceCP()
	cp.Status.Conditions = nil
	node := selectedNode("")
	maps.Copy(node.Labels, gpuStateLabels[gpuWorkloadConfigContainer])
	node.Labels[upgrade.GetUpgradeStateLabelKey()] = upgrade.UpgradeStateFailed
	node.Labels[devicePluginDeployLabelKey] = "paused-for-driver-upgrade"
	node.Labels[draValidatorDeployLabelKey] = "" // Driver-manager paused an absent operand.

	c := lifecycleClient(t, cp, node)
	nlc := &nodeLabelingController{client: c, clusterPolicy: cp, logger: logr.Discard()}
	_, err := observeStackPlacement(ctx, c, cp, "")
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cp), cp))
	condition := meta.FindStatusCondition(cp.Status.Conditions, nodeSelectionInitialized)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Contains(t, condition.Message, "Node node is waiting for its device-plugin selection to be recorded")

	_, err = nlc.labelGPUNodes(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), node))
	require.Equal(t, allocator.DP, node.Annotations[allocator.SelectionAnnotation])
	require.Equal(t, "paused-for-driver-upgrade", node.Labels[devicePluginDeployLabelKey])
	require.NotContains(t, node.Labels, draValidatorDeployLabelKey)

	_, err = observeStackPlacement(ctx, c, cp, "")
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cp), cp))
	require.True(t, nodeSelectionInitializedTrue(cp))
}

func TestDRAPlacementDuringDriverUpgrade(t *testing.T) {
	for _, state := range []string{upgrade.UpgradeStateDrainRequired, upgrade.UpgradeStatePodRestartRequired, upgrade.UpgradeStateFailed} {
		t.Run(state, func(t *testing.T) {
			nlc := &nodeLabelingController{client: lifecycleClient(t), clusterPolicy: testSourceCP(), gpuCluster: testSourceGC(), logger: logr.Discard()}
			node := selectedNode(allocator.DP)
			node.Labels[allocator.ModeLabel] = allocator.DRA
			node.Labels[upgrade.GetUpgradeStateLabelKey()] = state
			node.Labels[devicePluginDeployLabelKey] = "paused-for-driver-upgrade"

			changed, err := nlc.reconcileNodeAllocator(t.Context(), node)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, allocator.DRA, node.Annotations[allocator.SelectionAnnotation])
			require.Equal(t, "true", node.Labels[draDriverDeployLabelKey])
			require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
			require.Equal(t, state, node.Labels[upgrade.GetUpgradeStateLabelKey()])
		})
	}
}

func TestUseClusterPolicyCleanup(t *testing.T) {
	for name, tc := range map[string]struct {
		cp, gc bool
		record string
		labels map[string]string
		want   bool
	}{
		"ClusterPolicy only without metadata":      {cp: true, want: true},
		"GPUCluster only with stale selection":     {gc: true, record: allocator.DP},
		"coexistence without metadata":             {cp: true, gc: true},
		"coexistence with device plugin selection": {cp: true, gc: true, record: allocator.DP, want: true},
		"coexistence with device plugin labels": {
			cp: true, gc: true, labels: map[string]string{devicePluginDeployLabelKey: "true"}, want: true,
		},
		"coexistence with both stacks": {
			cp: true, gc: true, record: allocator.DP, labels: map[string]string{draDriverDeployLabelKey: "true"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			nlc := &nodeLabelingController{}
			if tc.cp {
				nlc.clusterPolicy = testSourceCP()
			}
			if tc.gc {
				nlc.gpuCluster = testSourceGC()
			}
			node := selectedNode(tc.record)
			maps.Copy(node.Labels, tc.labels)
			require.Equal(t, tc.want, nlc.useClusterPolicyCleanup(node))
		})
	}
}

func gpuClaimAndConsumer() (*resourcev1.ResourceClaim, *corev1.Pod) {
	gpuClaim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-claim", Namespace: "default"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
			Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
				{Request: "gpu", Driver: NVIDIAGPUDRADriverName, Pool: "pool", Device: "gpu-0"},
			}},
		}},
	}
	claimPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			NodeName:       "test-node",
			ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: new("gpu-claim")}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	return gpuClaim, claimPod
}

func TestGPUClusterHonorsOperandsDisabled(t *testing.T) {
	gpuClaim, claimPod := gpuClaimAndConsumer()
	computeDomainClaim := gpuClaim.DeepCopy()
	computeDomainClaim.Name = "channel-claim"
	computeDomainClaim.Status.Allocation.Devices.Results[0].Driver = nvidiaComputeDomainDRADriverName
	computeDomainPod := claimPod.DeepCopy()
	computeDomainPod.Name = "channel-pod"
	computeDomainPod.Spec.ResourceClaims[0].ResourceClaimName = new("channel-claim")
	extendedResourcePod := claimPod.DeepCopy()
	extendedResourcePod.Name = "extended-resource-pod"
	extendedResourcePod.Spec.ResourceClaims = nil
	extendedResourcePod.Status.ExtendedResourceClaimStatus = &corev1.PodExtendedResourceClaimStatus{ResourceClaimName: "gpu-claim"}
	gpuBase := map[string]string{commonGPULabelKey: commonGPULabelValue}
	disabled := map[string]string{commonOperandsLabelKey: "false"}
	pluginDeferred := map[string]string{draDriverDeployLabelKey: "true", driverDeployLabelKey: "true", draConfigManagerDeployLabelKey: "true"}

	for name, tc := range map[string]struct {
		objects        []client.Object
		initialLabels  map[string]string
		expectedLabels map[string]string
		wantDeferred   bool
	}{
		"operands=false removes all deploy labels": {
			initialLabels:  mergeLabels(gpuBase, gpuClusterStateLabels, disabled),
			expectedLabels: mergeLabels(gpuBase, disabled),
		},
		"missing gpu.present clears deploy labels from both stacks": {
			initialLabels:  mergeLabels(gpuClusterStateLabels, gpuStateLabels[gpuWorkloadConfigContainer], disabled),
			expectedLabels: disabled,
		},
		"operands=false leaves unrelated labels and MIG configuration alone": {
			initialLabels: mergeLabels(gpuBase, gpuClusterStateLabels, disabled, map[string]string{
				"nvidia.com/gpu.deploy.nvsm": "true", migConfigLabelKey: migConfigDisabledValue, migManagerLabelKey: "true",
			}),
			expectedLabels: mergeLabels(gpuBase, disabled, map[string]string{
				"nvidia.com/gpu.deploy.nvsm": "true", migConfigLabelKey: migConfigDisabledValue,
			}),
		},
		"operands=false removes device-plugin leftovers but keeps the vgpu-manager gate": {
			initialLabels:  mergeLabels(gpuBase, gpuStateLabels[gpuWorkloadConfigVMVgpu], disabled),
			expectedLabels: mergeLabels(gpuBase, disabled, map[string]string{vgpuManagerDeployLabelKey: "true"}),
		},
		"operands=false defers plugin removal while GPU claim pods remain": {
			objects:        []client.Object{gpuClaim, claimPod},
			initialLabels:  mergeLabels(gpuBase, gpuClusterStateLabels, disabled),
			expectedLabels: mergeLabels(gpuBase, disabled, pluginDeferred),
			wantDeferred:   true,
		},
		"operands=false defers plugin removal while compute-domain claim pods remain": {
			objects:        []client.Object{computeDomainClaim, computeDomainPod},
			initialLabels:  mergeLabels(gpuBase, gpuClusterStateLabels, disabled),
			expectedLabels: mergeLabels(gpuBase, disabled, pluginDeferred),
			wantDeferred:   true,
		},
		"operands=false defers plugin removal while extended resource claim pods remain": {
			objects:        []client.Object{gpuClaim, extendedResourcePod},
			initialLabels:  mergeLabels(gpuBase, gpuClusterStateLabels, disabled),
			expectedLabels: mergeLabels(gpuBase, disabled, pluginDeferred),
			wantDeferred:   true,
		},
		"operands=true restores deploy labels": {
			initialLabels:  mergeLabels(gpuBase, map[string]string{commonOperandsLabelKey: "true"}),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels, map[string]string{commonOperandsLabelKey: "true"}),
		},
		"removed operands label restores deploy labels": {
			initialLabels:  mergeLabels(gpuBase),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels),
		},
	} {
		t.Run(name, func(t *testing.T) {
			nlc := &nodeLabelingController{client: lifecycleClient(t, tc.objects...), gpuCluster: testSourceGC()}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node", Labels: maps.Clone(tc.initialLabels)}}
			for _, wantChanged := range []bool{true, false} {
				nlc.draPluginRemovalDeferred = false
				changed, err := nlc.reconcileNodeAllocator(t.Context(), node)
				require.NoError(t, err)
				require.Equal(t, wantChanged, changed)
				require.Equal(t, tc.expectedLabels, node.Labels)
				require.Equal(t, tc.wantDeferred, nlc.draPluginRemovalDeferred)
			}
		})
	}

	for name, operands := range map[string]map[string]string{
		"discovery lost with operands enabled":  nil,
		"discovery lost with operands disabled": disabled,
	} {
		t.Run(name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "test-node", Labels: mergeLabels(gpuBase, gpuClusterStateLabels, operands, map[string]string{"other": "keep"}),
			}}
			c := lifecycleClient(t, node, gpuClaim, claimPod)
			nlc := &nodeLabelingController{client: c, gpuCluster: testSourceGC()}
			result, err := nlc.labelGPUNodes(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, result.gpuDiscoveryStateChangedNodeCount)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
			require.Equal(t, mergeLabels(operands, map[string]string{commonGPULabelKey: "false", "other": "keep"}), node.Labels)
			require.False(t, nlc.draPluginRemovalDeferred)
		})
	}
}

func TestDisabledOperandsKeepDriverUntilClaimConsumersExit(t *testing.T) {
	ctx := t.Context()
	plugin := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plugin", Namespace: "gpu-operator", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "DaemonSet", Name: draKubeletPluginDaemonSetName, Controller: new(true),
		}}},
		Spec: corev1.PodSpec{NodeName: "test-node"},
	}
	claim, consumer := gpuClaimAndConsumer()
	c := lifecycleClient(t, claim, consumer, plugin)
	nlc := &nodeLabelingController{client: c, namespace: plugin.Namespace, gpuCluster: testSourceGC(), clusterPolicy: testSourceCP()}
	node := selectedNode(allocator.DRA)
	node.Name = "test-node"
	maps.Copy(node.Labels, gpuClusterStateLabels)
	node.Labels[commonOperandsLabelKey] = "false"

	reconcile := func() bool {
		t.Helper()
		nlc.draPluginRemovalDeferred = false
		changed, err := nlc.reconcileNodeAllocator(ctx, node)
		require.NoError(t, err)
		require.NotContains(t, node.Annotations, allocator.SelectionAnnotation)
		require.NotContains(t, node.Labels, gpuClientDeployLabelKey)
		return changed
	}

	require.True(t, reconcile())
	require.Equal(t, "true", node.Labels[draDriverDeployLabelKey])
	require.Equal(t, "true", node.Labels[driverDeployLabelKey])
	require.True(t, nlc.draPluginRemovalDeferred)

	// Once the last consumer exits, remove both labels even if the plugin Pod still exists.
	require.NoError(t, c.Delete(ctx, consumer))
	require.True(t, reconcile())
	require.NotContains(t, node.Labels, draDriverDeployLabelKey)
	require.NotContains(t, node.Labels, driverDeployLabelKey)
	require.False(t, nlc.draPluginRemovalDeferred)
	require.False(t, reconcile())
}

func TestGPUClusterOperandsRoundTripKeepsVGPUManager(t *testing.T) {
	nlc := &nodeLabelingController{client: lifecycleClient(t), gpuCluster: testSourceGC()}
	node := selectedNode(allocator.DRA)
	maps.Copy(node.Labels, gpuClusterStateLabels)
	node.Labels[vgpuManagerDeployLabelKey] = "true"
	enabled := maps.Clone(node.Labels)
	node.Labels[commonOperandsLabelKey] = "false"

	_, err := nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	require.Equal(t, "true", node.Labels[vgpuManagerDeployLabelKey])
	require.NotContains(t, node.Labels, driverDeployLabelKey)

	delete(node.Labels, commonOperandsLabelKey)
	_, err = nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	require.Equal(t, enabled, node.Labels)
}

func TestDisabledNodeReselectsOnEnable(t *testing.T) {
	for _, tc := range []struct {
		name, initialDefault, newDefault, mode, want string
	}{
		{"switch to new default", allocator.DP, allocator.DRA, "", allocator.DRA},
		{"switch from DRA", allocator.DRA, allocator.DP, "", allocator.DP},
		{"keep explicit mode", allocator.DP, allocator.DRA, allocator.DP, allocator.DP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nlc := &nodeLabelingController{client: lifecycleClient(t), clusterPolicy: testSourceCP(), gpuCluster: testSourceGC(), logger: logr.Discard()}
			node := selectedNode("")
			nlc.defaultStack = tc.initialDefault
			if tc.mode != "" {
				node.Labels[allocator.ModeLabel] = tc.mode
			}
			reconcile := func() bool {
				changed, err := nlc.reconcileNodeAllocator(t.Context(), node)
				require.NoError(t, err)
				return changed
			}
			reconcile()
			nlc.defaultStack = tc.newDefault
			reconcile()
			require.Equal(t, tc.initialDefault, node.Annotations[allocator.SelectionAnnotation])

			node.Labels[commonOperandsLabelKey] = "false"
			require.True(t, reconcile())
			require.NotContains(t, node.Annotations, allocator.SelectionAnnotation)
			require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
			require.NotContains(t, node.Labels, draDriverDeployLabelKey)
			require.False(t, reconcile())
			for _, stack := range []string{allocator.DP, allocator.DRA} {
				require.Empty(t, nodePlacementBlocker(node, stack, nlc.clusterPolicy, true))
			}

			delete(node.Labels, commonOperandsLabelKey)
			reconcile()
			// A returning device-plugin Node can require another pass to observe
			// removal of the previous DRA plugin before enabling DP placement.
			reconcile()
			require.Equal(t, tc.want, node.Annotations[allocator.SelectionAnnotation])
			require.Equal(t, tc.mode, node.Labels[allocator.ModeLabel])
			require.Equal(t, tc.want == allocator.DP, node.Labels[devicePluginDeployLabelKey] == "true")
			require.Equal(t, tc.want == allocator.DRA, node.Labels[draDriverDeployLabelKey] == "true")
		})
	}
}

func TestDisabledSelectionWaitsForAvailableStackAfterReenable(t *testing.T) {
	cp := testSourceCP()
	nlc := &nodeLabelingController{client: lifecycleClient(t), clusterPolicy: cp, logger: logr.Discard(), defaultStack: allocator.DRA}
	node := selectedNode(allocator.DP)
	node.Labels[commonOperandsLabelKey] = "false"
	_, err := nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	delete(node.Labels, commonOperandsLabelKey)
	_, err = nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	require.NotContains(t, node.Annotations, allocator.SelectionAnnotation)
	require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
	require.NotContains(t, node.Labels, draDriverDeployLabelKey)
}

func TestWaitingForStackPreservesRequestedOptOut(t *testing.T) {
	for _, tc := range []struct {
		stack, requested, stale string
	}{
		{allocator.DRA, draDCGMExporterDeployLabelKey, dcgmExporterDeployLabelKey},
		{allocator.DP, dcgmExporterDeployLabelKey, draDCGMExporterDeployLabelKey},
	} {
		t.Run(tc.stack, func(t *testing.T) {
			nlc := &nodeLabelingController{client: lifecycleClient(t), logger: logr.Discard()}
			if tc.stack == allocator.DRA {
				nlc.clusterPolicy = testSourceCP()
			} else {
				nlc.gpuCluster = testSourceGC()
			}
			node := selectedNode("")
			node.Labels[allocator.ModeLabel] = tc.stack
			node.Labels[tc.requested] = "false"
			node.Labels[tc.stale] = "false"
			node.Labels[gpuClientDeployLabelKey] = "false"

			_, err := nlc.reconcileNodeAllocator(t.Context(), node)
			require.NoError(t, err)
			require.NotContains(t, node.Annotations, allocator.SelectionAnnotation)
			require.Equal(t, "false", node.Labels[tc.requested])
			require.Equal(t, "false", node.Labels[gpuClientDeployLabelKey])
			require.NotContains(t, node.Labels, tc.stale)

			// Replace the sole source with the requested stack.
			if tc.stack == allocator.DRA {
				nlc.clusterPolicy, nlc.gpuCluster = nil, testSourceGC()
			} else {
				nlc.clusterPolicy, nlc.gpuCluster = testSourceCP(), nil
			}
			_, err = nlc.reconcileNodeAllocator(t.Context(), node)
			require.NoError(t, err)
			require.Equal(t, tc.stack, node.Annotations[allocator.SelectionAnnotation])
			require.Equal(t, "false", node.Labels[tc.requested])
			require.Equal(t, "false", node.Labels[gpuClientDeployLabelKey])
		})
	}
}

func TestMissingDefaultDoesNotStick(t *testing.T) {
	nlc := &nodeLabelingController{client: lifecycleClient(t), clusterPolicy: testSourceCP(), defaultStack: allocator.DRA, logger: logr.Discard()}
	node := selectedNode("")
	_, err := nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	require.Empty(t, node.Annotations)
	require.NotContains(t, node.Labels, gpuClientDeployLabelKey)
	nlc.defaultStack = allocator.DP
	_, err = nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	require.Equal(t, allocator.DP, node.Annotations[allocator.SelectionAnnotation])
}

func TestAdoptionWaitsForCompatiblePlacement(t *testing.T) {
	cp := testSourceCP()
	cp.Status.Conditions = nil
	unrecorded := selectedNode("")
	c := lifecycleClient(t, cp, unrecorded)
	nlc := &nodeLabelingController{client: c, clusterPolicy: cp, logger: logr.Discard()}
	_, err := nlc.labelGPUNodes(t.Context())
	require.NoError(t, err)
	adopted := &corev1.Node{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(unrecorded), adopted))
	waitingForDRA := adopted.DeepCopy()
	waitingForDRA.Labels[allocator.ModeLabel] = allocator.DRA
	waitingForDRA.Labels[devicePluginDeployLabelKey] = "false"
	delete(waitingForDRA.Annotations, allocator.SelectionAnnotation)

	for name, tc := range map[string]struct {
		node           *corev1.Node
		labelOverrides map[string]string
		defaultStack   string
		wantBlocker    string
	}{
		"unrecorded eligible node":    {node: unrecorded, wantBlocker: "Node node is waiting for its device-plugin selection to be recorded"},
		"unavailable default":         {node: unrecorded, defaultStack: allocator.DRA},
		"adopted node":                {node: adopted},
		"paused GPU client":           {node: adopted, labelOverrides: map[string]string{gpuClientDeployLabelKey: "paused-for-driver-upgrade"}},
		"stale DRA deploy label":      {node: adopted, labelOverrides: map[string]string{draDriverDeployLabelKey: "false"}, wantBlocker: "Node node: waiting for removal of " + draDriverDeployLabelKey},
		"missing device plugin label": {node: adopted, labelOverrides: map[string]string{devicePluginDeployLabelKey: ""}, wantBlocker: "Node node: waiting for deploy label " + devicePluginDeployLabelKey},
		"paused device plugin":        {node: adopted, labelOverrides: map[string]string{devicePluginDeployLabelKey: "false"}},
		"explicit mode waits for DRA": {node: waitingForDRA},
	} {
		t.Run(name, func(t *testing.T) {
			node := tc.node.DeepCopy()
			maps.Copy(node.Labels, tc.labelOverrides)
			c := lifecycleClient(t, cp, node)
			blocker, err := stackPlacementBlocker(t.Context(), c, cp, tc.defaultStack)
			require.NoError(t, err)
			require.Equal(t, tc.wantBlocker, blocker)
		})
	}
}

func TestNodeSelectionConditionCountsBlockedNodes(t *testing.T) {
	ctx := t.Context()
	cp := testSourceCP()
	cp.Status.Conditions = nil
	ready := selectedNode(allocator.DP)
	ready.Name = "worker-000"
	maps.Copy(ready.Labels, gpuStateLabels[gpuWorkloadConfigContainer])

	missingLabels := ready.DeepCopy()
	missingLabels.Name = "worker-001"
	delete(missingLabels.Labels, devicePluginDeployLabelKey)
	delete(missingLabels.Labels, gfdDeployLabelKey)
	unrecorded := ready.DeepCopy()
	unrecorded.Name = "worker-002"
	unrecorded.Annotations = nil
	c := lifecycleClient(t, cp, unrecorded, ready, missingLabels)

	checkCondition := func(status metav1.ConditionStatus, message string) {
		t.Helper()
		_, err := observeStackPlacement(ctx, c, cp, "")
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cp), cp))
		condition := meta.FindStatusCondition(cp.Status.Conditions, nodeSelectionInitialized)
		require.NotNil(t, condition)
		require.Equal(t, status, condition.Status)
		require.Equal(t, message, condition.Message)
	}
	checkCondition(metav1.ConditionFalse, "2 nodes are waiting for placement. Node worker-001: waiting for deploy label "+devicePluginDeployLabelKey)

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(missingLabels), missingLabels))
	maps.Copy(missingLabels.Labels, gpuStateLabels[gpuWorkloadConfigContainer])
	require.NoError(t, c.Update(ctx, missingLabels))
	checkCondition(metav1.ConditionFalse, "Node worker-002 is waiting for its device-plugin selection to be recorded")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(unrecorded), unrecorded))
	metav1.SetMetaDataAnnotation(&unrecorded.ObjectMeta, allocator.SelectionAnnotation, allocator.DP)
	require.NoError(t, c.Update(ctx, unrecorded))
	checkCondition(metav1.ConditionTrue, "Observed selection records and compatible placement on eligible discovered nodes")
}

func TestAdoptionUsesClusterPolicySandboxDefault(t *testing.T) {
	for workload, tc := range map[string]struct {
		mode       gpuv1.SandboxWorkloadsMode
		deployKey  string
		staleState bool
	}{
		gpuWorkloadConfigVMPassthrough: {gpuv1.Kata, kataDevicePluginDeployLabelKey, true},
		gpuWorkloadConfigVMVgpu:        {gpuv1.KubeVirt, vgpuManagerDeployLabelKey, false},
	} {
		t.Run(workload, func(t *testing.T) {
			ctx := t.Context()
			cp := testSourceCP()
			cp.Status.Conditions = nil
			cp.Spec.SandboxWorkloads = gpuv1.SandboxWorkloadsSpec{
				Enabled:         new(true),
				DefaultWorkload: workload,
				Mode:            string(tc.mode),
			}
			node := selectedNode("")
			if tc.staleState {
				node.Annotations = map[string]string{allocator.SelectionAnnotation: allocator.DP}
				maps.Copy(node.Labels, gpuStateLabels[gpuWorkloadConfigContainer])
			}
			c := lifecycleClient(t, cp, node)
			blocker, err := stackPlacementBlocker(ctx, c, cp, "")
			require.NoError(t, err)
			require.NotEmpty(t, blocker)

			nlc := &nodeLabelingController{client: c, clusterPolicy: cp, logger: logr.Discard()}
			_, err = nlc.labelGPUNodes(ctx)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), node))
			require.Equal(t, "true", node.Labels[tc.deployKey])
			require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
			require.NotContains(t, node.Labels, gpuWorkloadConfigLabelKey)

			blocker, err = stackPlacementBlocker(ctx, c, cp, "")
			require.NoError(t, err)
			require.Empty(t, blocker)
		})
	}
}

func TestAdoptionContinuesWithInvalidAllocatorSelection(t *testing.T) {
	for name, tc := range map[string]struct {
		stack       string
		deployKey   string
		wantPending bool
	}{
		"invalid annotation with stale device-plugin placement": {allocator.DP, devicePluginDeployLabelKey, true},
		"invalid mode with stale DRA plugin placement":          {allocator.DRA, draDriverDeployLabelKey, true},
		"invalid mode with stale DRA validator placement":       {allocator.DRA, draValidatorDeployLabelKey, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			invalid := selectedNode("")
			invalid.Name = "invalid"
			invalid.Labels[tc.deployKey] = "true"
			recorder := events.NewFakeRecorder(1)
			nlc := &nodeLabelingController{logger: logr.Discard(), recorder: recorder, defaultStack: tc.stack}
			var source client.Object
			if tc.stack == allocator.DP {
				nlc.clusterPolicy = testSourceCP()
				nlc.clusterPolicy.Status.Conditions = nil
				source = nlc.clusterPolicy
				invalid.Annotations = map[string]string{allocator.SelectionAnnotation: ""}
			} else {
				nlc.gpuCluster = testSourceGC()
				source = nlc.gpuCluster
				invalid.Labels[allocator.ModeLabel] = "invalid"
			}
			c := lifecycleClient(t, source, invalid)
			nlc.client = c
			healthy := selectedNode("")
			_, err := nlc.reconcileNodeAllocator(ctx, healthy)
			require.NoError(t, err)
			require.NoError(t, c.Create(ctx, healthy))

			blocker, err := stackPlacementBlocker(ctx, c, source, tc.stack)
			require.NoError(t, err)
			require.Equal(t, tc.wantPending, blocker != "", "only stale placement that can still schedule must block adoption")

			_, err = nlc.labelGPUNodes(ctx)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(invalid), invalid))
			require.NotContains(t, invalid.Labels, tc.deployKey)
			require.Len(t, recorder.Events, 1)
			require.Contains(t, <-recorder.Events, "Warning InvalidAllocatorSelection")

			ready, err := observeStackPlacement(ctx, c, source, tc.stack)
			require.NoError(t, err)
			require.False(t, ready, "the adoption condition must be observed in another pass")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(source), source))
			require.True(t, nodeSelectionInitializedTrue(source))
		})
	}
}

func TestDRAHandoffWaitsForClaimsAndPlugin(t *testing.T) {
	for _, driver := range []string{NVIDIAGPUDRADriverName, nvidiaComputeDomainDRADriverName} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			namespace := "gpu-operator"
			node := selectedNode(allocator.DRA)
			node.Labels[allocator.ModeLabel] = allocator.DP
			node.Labels[dcgmExporterDeployLabelKey] = "false"
			node.Labels[draDriverDeployLabelKey] = "true"
			node.Labels[draValidatorDeployLabelKey] = "true"
			node.Labels[draConfigManagerDeployLabelKey] = "true"
			node.Labels[driverDeployLabelKey] = "true"
			node.Labels[gpuClientDeployLabelKey] = "paused-for-driver-upgrade"
			node.Labels[upgrade.GetUpgradeStateLabelKey()] = upgrade.UpgradeStatePodRestartRequired

			claim := &resourcev1.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: namespace},
				Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
					Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{
						Driver: driver, AdminAccess: new(driver == NVIDIAGPUDRADriverName),
					}}},
				}},
			}
			consumer := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "validator", Namespace: namespace},
				Spec: corev1.PodSpec{NodeName: node.Name, ResourceClaims: []corev1.PodResourceClaim{{
					Name: "gpu", ResourceClaimName: &claim.Name,
				}}},
			}
			plugin := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "dra-plugin", Namespace: namespace, Finalizers: []string{"test.nvidia.com/hold"},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "apps/v1", Kind: "DaemonSet", Name: draKubeletPluginDaemonSetName, Controller: new(true),
					}},
				},
				Spec: corev1.PodSpec{NodeName: node.Name},
			}
			pending := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pending-dra-plugin", Namespace: namespace, OwnerReferences: plugin.OwnerReferences},
				Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{
							Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node.Name},
						}}}},
					},
				}}},
			}
			c := lifecycleClient(t, claim, consumer, plugin, pending)
			nlc := &nodeLabelingController{
				client: c, namespace: namespace, clusterPolicy: testSourceCP(), gpuCluster: testSourceGC(), logger: logr.Discard(),
			}

			checkWaiting := func(claimsRemain bool) {
				t.Helper()
				managerBefore, managerWasSet := node.Labels[draConfigManagerDeployLabelKey]
				nlc.draPluginRemovalDeferred = false
				_, err := nlc.reconcileNodeAllocator(ctx, node)
				require.NoError(t, err)
				require.Equal(t, allocator.DRA, node.Annotations[allocator.SelectionAnnotation])
				require.Equal(t, "true", node.Labels[driverDeployLabelKey])
				require.Equal(t, "paused-for-driver-upgrade", node.Labels[gpuClientDeployLabelKey])
				require.Equal(t, "false", node.Labels[dcgmExporterDeployLabelKey])
				require.NotContains(t, node.Labels, draValidatorDeployLabelKey)
				require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
				require.NotContains(t, node.Labels, gpuConfigManagerDeployLabelKey)
				if claimsRemain {
					managerAfter, managerIsSet := node.Labels[draConfigManagerDeployLabelKey]
					require.Equal(t, managerWasSet, managerIsSet)
					require.Equal(t, managerBefore, managerAfter)
					require.Equal(t, "true", node.Labels[draDriverDeployLabelKey])
				} else {
					require.NotContains(t, node.Labels, draConfigManagerDeployLabelKey)
					require.NotContains(t, node.Labels, draDriverDeployLabelKey)
				}
				require.True(t, nlc.draPluginRemovalDeferred)
			}

			checkWaiting(true)
			for _, value := range []string{"false", "paused-for-driver-upgrade", ""} {
				node.Labels[draConfigManagerDeployLabelKey] = value
				checkWaiting(true)
			}
			delete(node.Labels, draConfigManagerDeployLabelKey)
			checkWaiting(true)

			node.Labels[draConfigManagerDeployLabelKey] = "true"
			require.NoError(t, c.Delete(ctx, consumer))
			checkWaiting(false)

			require.NoError(t, c.Delete(ctx, plugin))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(plugin), plugin))
			require.NotNil(t, plugin.DeletionTimestamp)
			checkWaiting(false)

			plugin.Finalizers = nil
			require.NoError(t, c.Update(ctx, plugin))
			checkWaiting(false)
			require.NoError(t, c.Delete(ctx, pending))
			_, err := nlc.reconcileNodeAllocator(ctx, node)
			require.NoError(t, err)
			require.Equal(t, upgrade.UpgradeStatePodRestartRequired, node.Labels[upgrade.GetUpgradeStateLabelKey()])
			require.NotContains(t, node.Labels, draDriverDeployLabelKey)
			require.Equal(t, "true", node.Labels[devicePluginDeployLabelKey])
			require.Equal(t, "paused-for-driver-upgrade", node.Labels[gpuClientDeployLabelKey])
			require.Equal(t, "false", node.Labels[dcgmExporterDeployLabelKey])
			require.Equal(t, "true", node.Labels[gpuConfigManagerDeployLabelKey])
			require.NotContains(t, node.Labels, draConfigManagerDeployLabelKey)
			require.Equal(t, allocator.DP, node.Annotations[allocator.SelectionAnnotation])
		})
	}
}

func TestSelectionPatchRejectsConcurrentModeChange(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{commonGPULabelKey: "true", "feature.node.kubernetes.io/pci-10de.present": "true"}}}
	cp := testSourceCP()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).
		WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		data, err := patch.Data(obj)
		require.NoError(t, err)
		var body map[string]any
		require.NoError(t, json.Unmarshal(data, &body))
		require.NotEmpty(t, body["metadata"].(map[string]any)["resourceVersion"])
		latest := &corev1.Node{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), latest))
		latest.Labels[allocator.ModeLabel] = allocator.DRA
		require.NoError(t, c.Update(ctx, latest))
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	nlc := &nodeLabelingController{client: c, clusterPolicy: cp, logger: logr.Discard()}
	_, err := nlc.labelGPUNodes(context.Background())
	require.True(t, apierrors.IsConflict(err))
	actual := &corev1.Node{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(node), actual))
	require.Equal(t, allocator.DRA, actual.Labels[allocator.ModeLabel])
	require.NotContains(t, actual.Annotations, allocator.SelectionAnnotation)
	require.NotContains(t, actual.Labels, "nvidia.com/gpu.deploy.device-plugin")
}

func TestSandboxLabelDerivationDoesNotMutateSharedMap(t *testing.T) {
	original := maps.Clone(gpuStateLabels[gpuWorkloadConfigVMPassthrough])
	for mode, pluginLabel := range map[gpuv1.SandboxWorkloadsMode]string{
		gpuv1.Kata:     kataDevicePluginDeployLabelKey,
		gpuv1.KubeVirt: kubevirtDevicePluginDeployLabelKey,
	} {
		t.Run(string(mode), func(t *testing.T) {
			labels := getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(mode))
			require.Contains(t, labels, pluginLabel)
			require.Equal(t, original, gpuStateLabels[gpuWorkloadConfigVMPassthrough])
		})
	}
}

func TestAdoptionBlocksStaleLabelsOutsideSelectedPool(t *testing.T) {
	for name, discovered := range map[string]bool{
		"discovered node selected for device plugin": true,
		"node no longer discovered":                  false,
	} {
		t.Run(name, func(t *testing.T) {
			cp := testSourceCP()
			gc := testSourceGC()
			node := selectedNode(allocator.DP)
			node.Labels[allocator.ModeLabel] = allocator.DP
			node.Labels[draDriverDeployLabelKey] = "true"
			if !discovered {
				delete(node.Labels, "feature.node.kubernetes.io/pci-10de.present")
				node.Labels[commonGPULabelKey] = "false"
			}
			c := lifecycleClient(t, cp, gc, node)
			blocker, err := stackPlacementBlocker(t.Context(), c, gc, "")
			require.NoError(t, err)
			require.NotEmpty(t, blocker, "DRA must not start on stale labels outside its selected pool")
			delete(node.Labels, draDriverDeployLabelKey)
			node.Labels[draConfigManagerDeployLabelKey] = "true"
			require.NoError(t, c.Update(t.Context(), node))
			blocker, err = stackPlacementBlocker(t.Context(), c, gc, "")
			require.NoError(t, err)
			require.NotEmpty(t, blocker, "the DRA config manager also follows its deploy label regardless of mode")

			delete(node.Labels, draConfigManagerDeployLabelKey)
			require.NoError(t, c.Update(t.Context(), node))
			blocker, err = stackPlacementBlocker(t.Context(), c, gc, "")
			require.NoError(t, err)
			require.Empty(t, blocker)
		})
	}
}

func TestNonRootConflictPausesDRAPlacement(t *testing.T) {
	gc := testSourceGC()
	gc.Spec.Daemonsets.PodSecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: new(true)}
	nlc := &nodeLabelingController{client: lifecycleClient(t), clusterPolicy: testSourceCP(), gpuCluster: gc}
	for _, current := range []string{allocator.DP, allocator.DRA} {
		node := selectedNode(current)
		node.Labels[allocator.ModeLabel] = allocator.DRA
		switch current {
		case allocator.DP:
			node.Labels[driverDeployLabelKey] = "false"
			node.Labels[devicePluginDeployLabelKey] = "true"
		case allocator.DRA:
			node.Labels[driverDeployLabelKey] = "paused-for-driver-upgrade"
			node.Labels[draDriverDeployLabelKey] = "true"
		}
		before := node.DeepCopy()
		changed, err := nlc.reconcileNodeAllocator(t.Context(), node)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, before, node)
	}

	// A new node still needs the shared driver, even while DRA placement is paused.
	fresh := selectedNode("")
	fresh.Labels[allocator.ModeLabel] = allocator.DRA
	want := fresh.DeepCopy()
	want.Labels[driverDeployLabelKey] = "true"
	changed, err := nlc.reconcileNodeAllocator(t.Context(), fresh)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, want, fresh)
	changed, err = nlc.reconcileNodeAllocator(t.Context(), fresh)
	require.NoError(t, err)
	require.False(t, changed)

	gc.Spec.Daemonsets.PodSecurityContext = nil
	node := selectedNode(allocator.DP)
	node.Labels[devicePluginDeployLabelKey] = "true"
	node.Labels[allocator.ModeLabel] = allocator.DRA
	_, err = nlc.reconcileNodeAllocator(t.Context(), node)
	require.NoError(t, err)
	require.Equal(t, allocator.DRA, node.Annotations[allocator.SelectionAnnotation])
	require.Equal(t, "true", node.Labels[draDriverDeployLabelKey])
	require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
}
