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
	"maps"
	"testing"
	"time"

	"github.com/NVIDIA/k8s-operator-libs/pkg/upgrade"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

// mergeLabels merges multiple label maps into one (last write wins).
func mergeLabels(labels ...map[string]string) map[string]string {
	out := make(map[string]string)
	for _, labelSet := range labels {
		maps.Copy(out, labelSet)
	}
	return out
}

func TestNodeLabelingReconcileDefersDependentOperationsAfterGPULabelChanges(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	clusterPolicy := &gpuv1.ClusterPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"},
		Spec: gpuv1.ClusterPolicySpec{
			Driver: gpuv1.DriverSpec{
				UseNvidiaDriverCRD: new(true),
			},
		},
	}
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: consts.DefaultNVIDIADriverName},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			Default: true,
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node",
			Labels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(clusterPolicy, driver, node).
		WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).
		Build()

	reconciler := &NodeLabelingReconciler{
		Client:    fakeClient,
		Namespace: "test-ns",
		Log:       logr.Discard(),
	}

	result, err := reconciler.Reconcile(ctx, reconcile.Request{})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updatedNode := &corev1.Node{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "gpu-node"}, updatedNode))
	assert.Equal(t, commonGPULabelValue, updatedNode.Labels[commonGPULabelKey])
	assert.NotContains(t, updatedNode.Labels, consts.NVIDIADriverOwnerLabel)

	result, err = reconciler.Reconcile(ctx, reconcile.Request{})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "gpu-node"}, updatedNode))
	assert.Equal(t, consts.DefaultNVIDIADriverName, updatedNode.Labels[consts.NVIDIADriverOwnerLabel])
}

func TestNodeLabelingReconcileRemovesDriverOwnerWhenGPUsAreRemoved(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	clusterPolicy := &gpuv1.ClusterPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"},
		Spec: gpuv1.ClusterPolicySpec{
			Driver: gpuv1.DriverSpec{
				UseNvidiaDriverCRD: new(true),
			},
		},
	}
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: consts.DefaultNVIDIADriverName},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			Default: true,
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node",
			Labels: map[string]string{
				commonGPULabelKey:             commonGPULabelValue,
				consts.NVIDIADriverOwnerLabel: consts.DefaultNVIDIADriverName,
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(clusterPolicy, driver, node).
		WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).
		Build()

	reconciler := &NodeLabelingReconciler{
		Client:    fakeClient,
		Namespace: "test-ns",
		Log:       logr.Discard(),
	}

	// First reconcile flips nvidia.com/gpu.present to "false" and defers AssignOwners.
	result, err := reconciler.Reconcile(ctx, reconcile.Request{})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updatedNode := &corev1.Node{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "gpu-node"}, updatedNode))
	assert.Equal(t, "false", updatedNode.Labels[commonGPULabelKey])
	assert.Equal(t, consts.DefaultNVIDIADriverName, updatedNode.Labels[consts.NVIDIADriverOwnerLabel])

	// Second reconcile runs AssignOwners and clears the orphaned driver owner label.
	result, err = reconciler.Reconcile(ctx, reconcile.Request{})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "gpu-node"}, updatedNode))
	assert.Equal(t, "false", updatedNode.Labels[commonGPULabelKey])
	assert.NotContains(t, updatedNode.Labels, consts.NVIDIADriverOwnerLabel)
}

func TestNodeCreateRequiresReconcile(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{
			name:   "GPU node",
			labels: map[string]string{"feature.node.kubernetes.io/pci-10de.present": "true"},
			want:   true,
		},
		{
			name:   "non-GPU node with driver owner label",
			labels: map[string]string{consts.NVIDIADriverOwnerLabel: consts.DefaultNVIDIADriverName},
			want:   true,
		},
		{
			name:   "non-GPU node with empty driver owner label",
			labels: map[string]string{consts.NVIDIADriverOwnerLabel: ""},
			want:   true,
		},
		{
			name:   "non-GPU node without driver owner label",
			labels: map[string]string{"kubernetes.io/hostname": "cpu-node"},
			want:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, nodeCreateRequiresReconcile(tc.labels))
		})
	}
}

func TestNodeLabelingReconcileDoesNotDeferDependentOperationsForStateLabelChanges(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	clusterPolicy := &gpuv1.ClusterPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"},
		Spec: gpuv1.ClusterPolicySpec{
			Driver: gpuv1.DriverSpec{
				UseNvidiaDriverCRD: new(true),
			},
		},
	}
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: consts.DefaultNVIDIADriverName},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			Default: true,
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node",
			Labels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: commonGPULabelValue,
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(clusterPolicy, driver, node).
		WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).
		Build()

	reconciler := &NodeLabelingReconciler{
		Client:    fakeClient,
		Namespace: "test-ns",
		Log:       logr.Discard(),
	}

	result, err := reconciler.Reconcile(ctx, reconcile.Request{})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updatedNode := &corev1.Node{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "gpu-node"}, updatedNode))
	assert.Equal(t, "true", updatedNode.Labels["nvidia.com/gpu.deploy.driver"])
	assert.Equal(t, consts.DefaultNVIDIADriverName, updatedNode.Labels[consts.NVIDIADriverOwnerLabel])
}

func TestNodeLabelUpdateReasonsDetectsLabelChanges(t *testing.T) {
	tests := []struct {
		name   string
		old    map[string]string
		new    map[string]string
		assert func(*testing.T, nodeLabelUpdateReasons)
	}{
		{
			name: "GPU common label changed",
			old: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
			},
			new: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: commonGPULabelValue,
			},
			assert: func(t *testing.T, reasons nodeLabelUpdateReasons) {
				assert.True(t, reasons.gpuCommonLabelChanged)
			},
		},
		{
			name: "MIG capable label changed",
			old:  map[string]string{},
			new: map[string]string{
				migCapableLabelKey: migCapableLabelValue,
			},
			assert: func(t *testing.T, reasons nodeLabelUpdateReasons) {
				assert.True(t, reasons.migCapableLabelChanged)
			},
		},
		{
			name: "GPU workload config label added",
			old:  map[string]string{},
			new: map[string]string{
				gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough,
			},
			assert: func(t *testing.T, reasons nodeLabelUpdateReasons) {
				assert.True(t, reasons.gpuWorkloadConfigChanged)
			},
		},
		{
			name: "empty driver owner label added to non-GPU node",
			old:  map[string]string{},
			new: map[string]string{
				consts.NVIDIADriverOwnerLabel: "",
			},
			assert: func(t *testing.T, reasons nodeLabelUpdateReasons) {
				assert.True(t, reasons.nvidiaDriverOwnerLabelChange)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &NodeLabelingReconciler{}
			reasons, err := r.getNodeLabelUpdateReasons(context.Background(), "gpu-node", tc.old, tc.new)
			require.NoError(t, err)

			tc.assert(t, reasons)
			assert.True(t, reasons.needsUpdate())
		})
	}
}

func TestNodeUpdateRequiresReconcileForDriverSelectors(t *testing.T) {
	const waitLabel = "network.nvidia.com/operator.mofed.wait"
	tests := map[string]struct {
		owner      string
		oldLabels  map[string]string
		newLabels  map[string]string
		deleting   bool
		listError  bool
		skipList   bool
		wantUpdate bool
	}{
		"default owner becomes eligible": {
			owner:      consts.DefaultNVIDIADriverName,
			oldLabels:  map[string]string{waitLabel: "true"},
			newLabels:  map[string]string{waitLabel: "false"},
			wantUpdate: true,
		},
		"unowned node becomes eligible": {
			oldLabels:  map[string]string{waitLabel: "true"},
			newLabels:  map[string]string{waitLabel: "false"},
			wantUpdate: true,
		},
		"selected owner becomes ineligible": {
			owner:      "selected-driver",
			oldLabels:  map[string]string{waitLabel: "false"},
			newLabels:  map[string]string{waitLabel: "true"},
			wantUpdate: true,
		},
		"another owner becomes eligible": {
			owner:      "other-driver",
			oldLabels:  map[string]string{waitLabel: "true"},
			newLabels:  map[string]string{waitLabel: "false"},
			wantUpdate: true,
		},
		"selector label added": {
			newLabels:  map[string]string{waitLabel: "false"},
			wantUpdate: true,
		},
		"selector label removed": {
			oldLabels:  map[string]string{waitLabel: "false"},
			wantUpdate: true,
		},
		"empty selector label added": {
			newLabels:  map[string]string{waitLabel: ""},
			wantUpdate: true,
		},
		"upgrade state change alone is ignored": {
			oldLabels: map[string]string{upgrade.GetUpgradeStateLabelKey(): upgrade.UpgradeStatePodRestartRequired},
			newLabels: map[string]string{upgrade.GetUpgradeStateLabelKey(): upgrade.UpgradeStateValidationRequired},
		},
		"unrelated label changed": {
			oldLabels: map[string]string{"unrelated": "old"},
			newLabels: map[string]string{"unrelated": "new"},
		},
		"labels unchanged": {
			oldLabels: map[string]string{waitLabel: "false"},
			newLabels: map[string]string{waitLabel: "false"},
			listError: true,
			skipList:  true,
		},
		"known label change skips driver lookup": {
			newLabels:  map[string]string{commonGPULabelKey: "changed", waitLabel: "false"},
			listError:  true,
			skipList:   true,
			wantUpdate: true,
		},
		"allocator mode change skips driver lookup": {
			oldLabels:  map[string]string{allocator.ModeLabel: allocator.DP},
			newLabels:  map[string]string{allocator.ModeLabel: allocator.DRA},
			skipList:   true,
			wantUpdate: true,
		},
		"empty deploy label removal skips driver lookup": {
			oldLabels:  map[string]string{draDriverDeployLabelKey: ""},
			skipList:   true,
			wantUpdate: true,
		},
		"deleting driver's selector ignored": {
			oldLabels: map[string]string{waitLabel: "true"},
			newLabels: map[string]string{waitLabel: "false"},
			deleting:  true,
		},
		"list failure does not drop event": {
			oldLabels:  map[string]string{waitLabel: "true"},
			newLabels:  map[string]string{waitLabel: "false"},
			listError:  true,
			wantUpdate: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
			driver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "selected-driver"},
				Spec: nvidiav1alpha1.NVIDIADriverSpec{
					NodeSelector: map[string]string{waitLabel: "false"},
				},
			}
			if tc.deleting {
				now := metav1.Now()
				driver.DeletionTimestamp = &now
				driver.Finalizers = []string{"test-finalizer"}
			}
			defaultDriver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: consts.DefaultNVIDIADriverName},
				Spec:       nvidiav1alpha1.NVIDIADriverSpec{Default: true},
			}
			listCalls := 0
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(driver, defaultDriver).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						listCalls++
						if tc.listError {
							return errors.New("list failed")
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
			r := &NodeLabelingReconciler{Client: fakeClient, Log: logr.Discard()}
			baseLabels := map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: commonGPULabelValue,
			}
			if tc.owner != "" {
				baseLabels[consts.NVIDIADriverOwnerLabel] = tc.owner
			}
			oldNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "gpu-node", Labels: mergeLabels(baseLabels, tc.oldLabels),
			}}
			newNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "gpu-node", Labels: mergeLabels(baseLabels, tc.newLabels),
			}}
			assert.Equal(t, tc.wantUpdate, r.nodeUpdateRequiresReconcile(context.Background(), oldNode, newNode))
			if tc.skipList {
				assert.Zero(t, listCalls)
			} else {
				assert.Equal(t, 1, listCalls)
			}
		})
	}
}

func TestLabelGPUNodesContinuesAfterPatchErrors(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	firstErr := errors.New("first patch failed")
	secondErr := errors.New("second patch failed")
	patchCalls := 0
	var nodes []client.Object
	for _, name := range []string{"gpu-node-a", "gpu-node-b", "gpu-node-c"} {
		nodes = append(nodes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: name, Labels: map[string]string{"feature.node.kubernetes.io/pci-10de.present": "true"},
		}})
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(nodes...).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patchCalls++
				switch patchCalls {
				case 1:
					return firstErr
				case 2:
					return secondErr
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	nlc := &nodeLabelingController{
		client:        fakeClient,
		clusterPolicy: &gpuv1.ClusterPolicy{},
		logger:        logr.Discard(),
	}

	result, err := nlc.labelGPUNodes(ctx)
	require.ErrorIs(t, err, firstErr)
	require.ErrorIs(t, err, secondErr)
	require.Equal(t, 3, patchCalls)
	assert.Equal(t, 1, result.totalPatchedNodeCount)
	assert.Equal(t, 1, result.gpuDiscoveryStateChangedNodeCount)
}

func TestReconcileCommonGPULabel(t *testing.T) {
	tests := []struct {
		description    string
		initialLabels  map[string]string
		expectedLabels map[string]string
	}{
		{
			description:    "empty",
			initialLabels:  map[string]string{},
			expectedLabels: map[string]string{},
		},
		{
			description: "GPU PCI label present, common GPU label missing",
			initialLabels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
			},
			expectedLabels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: "true",
			},
		},
		{
			description: "GPU PCI label present, common GPU label is false",
			initialLabels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: "false",
			},
			expectedLabels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: "true",
			},
		},
		{
			description:    "GPU PCI label present, common GPU label is true",
			initialLabels:  map[string]string{commonGPULabelKey: "true"},
			expectedLabels: map[string]string{commonGPULabelKey: "false"},
		},
		{
			description: "GPU PCI label present, common GPU label is true",
			initialLabels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: "true",
			},
			expectedLabels: map[string]string{
				"feature.node.kubernetes.io/pci-10de.present": "true",
				commonGPULabelKey: "true",
			},
		},
		{
			description:    "GPU PCI label missing, common GPU label is false",
			initialLabels:  map[string]string{commonGPULabelKey: "false"},
			expectedLabels: map[string]string{commonGPULabelKey: "false"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			nlc := &nodeLabelingController{
				clusterPolicy: &gpuv1.ClusterPolicy{},
				logger:        logr.Discard(),
			}
			labels := tc.initialLabels
			nlc.reconcileCommonGPULabel(labels, "test-node")
			assert.Equal(t, tc.expectedLabels, labels)
		})
	}
}

func TestUpdateGPUStateLabels(t *testing.T) {
	tests := []struct {
		name           string
		clusterPolicy  *gpuv1.ClusterPolicy
		initialLabels  map[string]string
		expectedLabels map[string]string
	}{
		{
			name:           "empty",
			clusterPolicy:  &gpuv1.ClusterPolicy{},
			initialLabels:  map[string]string{},
			expectedLabels: map[string]string{},
		},
		{
			name:          "no common GPU label, all state labels removed, non-state labels preserved",
			clusterPolicy: &gpuv1.ClusterPolicy{},
			initialLabels: map[string]string{
				"nvidia.com/gpu.deploy.driver":        "true",
				"nvidia.com/gpu.deploy.device-plugin": "true",
				"foo":                                 "bar",
			},
			expectedLabels: map[string]string{
				"foo": "bar",
			},
		},
		{
			name:          "container workload, container state labels applied",
			clusterPolicy: &gpuv1.ClusterPolicy{},
			initialLabels: map[string]string{commonGPULabelKey: commonGPULabelValue},
			expectedLabels: mergeLabels(
				map[string]string{commonGPULabelKey: commonGPULabelValue},
				gpuStateLabels[gpuWorkloadConfigContainer],
			),
		},
		{
			name:          "empty deploy labels are treated as absent and set, paused labels honored",
			clusterPolicy: &gpuv1.ClusterPolicy{},
			initialLabels: map[string]string{
				commonGPULabelKey:                             commonGPULabelValue,
				"nvidia.com/gpu.deploy.operator-validator":    "",
				"nvidia.com/gpu.deploy.container-toolkit":     "",
				"nvidia.com/gpu.deploy.device-plugin":         "",
				"nvidia.com/gpu.deploy.gpu-feature-discovery": "",
				"nvidia.com/gpu.deploy.driver":                "paused-for-driver-upgrade",
			},
			expectedLabels: mergeLabels(
				map[string]string{commonGPULabelKey: commonGPULabelValue},
				gpuStateLabels[gpuWorkloadConfigContainer],
				map[string]string{"nvidia.com/gpu.deploy.driver": "paused-for-driver-upgrade"},
			),
		},
		{
			name: "operands disabled, all state labels removed and MIG config initialized",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					MIGManager: gpuv1.MIGManagerSpec{
						Enabled: new(true),
						Config:  &gpuv1.MIGPartedConfigSpec{Default: migConfigDisabledValue},
					},
				},
			},
			initialLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:      commonGPULabelValue,
					commonOperandsLabelKey: "false",
					migCapableLabelKey:     migCapableLabelValue,
					migManagerLabelKey:     migManagerLabelValue,
				},
				gpuStateLabels[gpuWorkloadConfigContainer],
				gpuStateLabels[gpuWorkloadConfigVMVgpu],
			),
			expectedLabels: map[string]string{
				commonGPULabelKey:      commonGPULabelValue,
				commonOperandsLabelKey: "false",
				migCapableLabelKey:     migCapableLabelValue,
				migConfigLabelKey:      migConfigDisabledValue,
			},
		},
		{
			name: "sandboxWorkloads enabled, mode=kubevirt, workloadConfig=passthrough",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled: new(true),
						Mode:    string(gpuv1.KubeVirt),
					},
				},
			},
			initialLabels: map[string]string{
				commonGPULabelKey:         commonGPULabelValue,
				gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough,
			},
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:         commonGPULabelValue,
					gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough,
				},
				getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.KubeVirt)),
			),
		},
		{
			name: "sandboxWorkloads enabled, mode=kubevirt, workloadConfig=vm-vgpu",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled: new(true),
						Mode:    string(gpuv1.KubeVirt),
					},
				},
			},
			initialLabels: map[string]string{
				commonGPULabelKey:         commonGPULabelValue,
				gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMVgpu,
			},
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:         commonGPULabelValue,
					gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMVgpu,
				},
				getEffectiveStateLabels(gpuWorkloadConfigVMVgpu, string(gpuv1.KubeVirt)),
			),
		},
		{
			name: "sandboxWorkloads enabled, mode=kata, workloadConfig=passthrough",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled: new(true),
						Mode:    string(gpuv1.Kata),
					},
				},
			},
			initialLabels: map[string]string{
				commonGPULabelKey:         commonGPULabelValue,
				gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough,
			},
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:         commonGPULabelValue,
					gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough,
				},
				getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.Kata)),
			),
		},
		{
			name: "sandboxWorkloads enabled, mode=kata, workloadConfig=vm-vgpu",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled: new(true),
						Mode:    string(gpuv1.Kata),
					},
				},
			},
			initialLabels: map[string]string{
				commonGPULabelKey:         commonGPULabelValue,
				gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMVgpu,
			},
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:         commonGPULabelValue,
					gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMVgpu,
				},
				getEffectiveStateLabels(gpuWorkloadConfigVMVgpu, string(gpuv1.Kata)),
			),
		},
		{
			name: "sandboxWorkloads enabled, mode=kubevirt, workloadConfig switched from container to passthrough",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled: new(true),
						Mode:    string(gpuv1.KubeVirt),
					},
				},
			},
			initialLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:         commonGPULabelValue,
					gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough,
				},
				getEffectiveStateLabels(gpuWorkloadConfigContainer, string(gpuv1.KubeVirt)),
			),
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:         commonGPULabelValue,
					gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough,
				},
				getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.KubeVirt)),
			),
		},
		{
			name: "sandboxWorkloads enabled, defaultWorkload=vm-passthrough, no workloadConfig label",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled:         new(true),
						Mode:            string(gpuv1.KubeVirt),
						DefaultWorkload: gpuWorkloadConfigVMPassthrough,
					},
				},
			},
			initialLabels: map[string]string{commonGPULabelKey: commonGPULabelValue},
			expectedLabels: mergeLabels(
				map[string]string{commonGPULabelKey: commonGPULabelValue},
				getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.KubeVirt)),
			),
		},
		{
			name: "sandboxWorkloads enabled, defaultWorkload=vm-passthrough, existing passthrough labels kept",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled:         new(true),
						Mode:            string(gpuv1.KubeVirt),
						DefaultWorkload: gpuWorkloadConfigVMPassthrough,
					},
				},
			},
			initialLabels: mergeLabels(
				map[string]string{commonGPULabelKey: commonGPULabelValue},
				getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.KubeVirt)),
			),
			expectedLabels: mergeLabels(
				map[string]string{commonGPULabelKey: commonGPULabelValue},
				getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.KubeVirt)),
			),
		},
		{
			name: "sandboxWorkloads enabled, defaultWorkload=vm-passthrough, workloadConfig label overrides default",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled:         new(true),
						Mode:            string(gpuv1.KubeVirt),
						DefaultWorkload: gpuWorkloadConfigVMPassthrough,
					},
				},
			},
			initialLabels: map[string]string{
				commonGPULabelKey:         commonGPULabelValue,
				gpuWorkloadConfigLabelKey: gpuWorkloadConfigContainer,
			},
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:         commonGPULabelValue,
					gpuWorkloadConfigLabelKey: gpuWorkloadConfigContainer,
				},
				gpuStateLabels[gpuWorkloadConfigContainer],
			),
		},
		{
			name: "sandboxWorkloads enabled, invalid defaultWorkload falls back to container",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
						Enabled:         new(true),
						Mode:            string(gpuv1.KubeVirt),
						DefaultWorkload: "invalid",
					},
				},
			},
			initialLabels: map[string]string{commonGPULabelKey: commonGPULabelValue},
			expectedLabels: mergeLabels(
				map[string]string{commonGPULabelKey: commonGPULabelValue},
				gpuStateLabels[gpuWorkloadConfigContainer],
			),
		},
		{
			name: "MIG-capable node, MIG manager deploy label added and mig.config set to all-disabled",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					MIGManager: gpuv1.MIGManagerSpec{
						Enabled: new(true),
						Config:  &gpuv1.MIGPartedConfigSpec{Default: migConfigDisabledValue},
					},
				},
			},
			initialLabels: map[string]string{
				commonGPULabelKey:  commonGPULabelValue,
				migCapableLabelKey: migCapableLabelValue,
			},
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:  commonGPULabelValue,
					migCapableLabelKey: migCapableLabelValue,
					migManagerLabelKey: migManagerLabelValue,
					migConfigLabelKey:  migConfigDisabledValue,
				},
				gpuStateLabels[gpuWorkloadConfigContainer],
			),
		},
		{
			name: "MIG-capable node with existing mig.config label",
			clusterPolicy: &gpuv1.ClusterPolicy{
				Spec: gpuv1.ClusterPolicySpec{
					MIGManager: gpuv1.MIGManagerSpec{
						Enabled: new(true),
						Config:  &gpuv1.MIGPartedConfigSpec{Default: migConfigDisabledValue},
					},
				},
			},
			initialLabels: map[string]string{
				commonGPULabelKey:  commonGPULabelValue,
				migCapableLabelKey: migCapableLabelValue,
				migConfigLabelKey:  "all-1g.10gb",
			},
			expectedLabels: mergeLabels(
				map[string]string{
					commonGPULabelKey:  commonGPULabelValue,
					migCapableLabelKey: migCapableLabelValue,
					migManagerLabelKey: migManagerLabelValue,
					migConfigLabelKey:  "all-1g.10gb",
				},
				gpuStateLabels[gpuWorkloadConfigContainer],
			),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nlc := &nodeLabelingController{
				clusterPolicy: tc.clusterPolicy,
				logger:        logr.Discard(),
			}
			labels := mergeLabels(tc.initialLabels)
			expectedLabels := mergeLabels(tc.expectedLabels)
			modified := nlc.updateGPUStateLabels(context.Background(), labels, "test-node", allocator.DP)
			assert.Equal(t, !maps.Equal(tc.initialLabels, expectedLabels), modified)
			assert.Equal(t, expectedLabels, labels)
		})
	}
}

func TestUpdateGPUStateLabelsDispatch(t *testing.T) {
	clusterPolicy := &gpuv1.ClusterPolicy{}

	tests := []struct {
		name           string
		clusterPolicy  *gpuv1.ClusterPolicy
		stack          string
		initialLabels  map[string]string
		expectedLabels map[string]string
	}{
		{
			name:           "GPUCluster gets the DRA deploy labels",
			stack:          allocator.DRA,
			initialLabels:  map[string]string{commonGPULabelKey: commonGPULabelValue},
			expectedLabels: mergeLabels(gpuClusterStateLabels),
		},
		{
			name:           "ClusterPolicy gets the device-plugin deploy labels",
			clusterPolicy:  clusterPolicy,
			stack:          allocator.DP,
			initialLabels:  map[string]string{commonGPULabelKey: commonGPULabelValue},
			expectedLabels: mergeLabels(gpuStateLabels[gpuWorkloadConfigContainer]),
		},
		{
			name:           "no labels added without common GPU label present",
			stack:          allocator.DP,
			initialLabels:  map[string]string{},
			expectedLabels: map[string]string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nlc := &nodeLabelingController{
				client:        fake.NewClientBuilder().WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).Build(),
				clusterPolicy: tc.clusterPolicy,
				logger:        logr.Discard(),
			}
			labels := tc.initialLabels
			expected := mergeLabels(labels, tc.expectedLabels)
			nlc.updateGPUStateLabels(context.Background(), labels, "test-node", tc.stack)
			assert.Equal(t, expected, labels)
		})
	}
}

func TestUpdateGPUStateLabelsModeSweep(t *testing.T) {
	clusterPolicy := &gpuv1.ClusterPolicy{}
	gpuBase := map[string]string{commonGPULabelKey: commonGPULabelValue}

	tests := []struct {
		name           string
		clusterPolicy  *gpuv1.ClusterPolicy
		stack          string
		initialLabels  map[string]string
		expectedLabels map[string]string
	}{
		{
			name:  "empty stack removes only device-plugin-specific labels",
			stack: "",
			initialLabels: mergeLabels(gpuBase, map[string]string{
				devicePluginDeployLabelKey: "true",
				draDriverDeployLabelKey:    "true",
				driverDeployLabelKey:       "true",
				gpuClientDeployLabelKey:    "paused-for-driver-upgrade",
			}),
			expectedLabels: mergeLabels(gpuBase, map[string]string{
				draDriverDeployLabelKey: "true",
				driverDeployLabelKey:    "true",
				gpuClientDeployLabelKey: "paused-for-driver-upgrade",
			}),
		},
		{
			name:           "GPUCluster sweeps container-config leftovers, keeps shared keys",
			stack:          allocator.DRA,
			initialLabels:  mergeLabels(gpuBase, gpuStateLabels[gpuWorkloadConfigContainer]),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels),
		},
		{
			name:  "GPUCluster preserves a paused GPU client when switching from ClusterPolicy",
			stack: allocator.DRA,
			initialLabels: mergeLabels(gpuBase, gpuStateLabels[gpuWorkloadConfigContainer],
				map[string]string{gpuClientDeployLabelKey: "paused-for-driver-upgrade"}),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels,
				map[string]string{gpuClientDeployLabelKey: "paused-for-driver-upgrade"}),
		},
		{
			name:           "GPUCluster sweeps vm-passthrough leftovers",
			stack:          allocator.DRA,
			initialLabels:  mergeLabels(gpuBase, gpuStateLabels[gpuWorkloadConfigVMPassthrough]),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels),
		},
		{
			name:          "GPUCluster sweeps vm-vgpu leftovers but keeps the vgpu-manager driver gate",
			stack:         allocator.DRA,
			initialLabels: mergeLabels(gpuBase, gpuStateLabels[gpuWorkloadConfigVMVgpu]),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels,
				map[string]string{vgpuManagerDeployLabelKey: "true"}),
		},
		{
			name:           "ClusterPolicy sweeps DRA leftovers",
			clusterPolicy:  clusterPolicy,
			stack:          allocator.DP,
			initialLabels:  mergeLabels(gpuBase, gpuClusterStateLabels),
			expectedLabels: mergeLabels(gpuBase, gpuStateLabels[gpuWorkloadConfigContainer]),
		},
		{
			name:  "sweep never touches values of the node's own stack keys",
			stack: allocator.DRA,
			initialLabels: mergeLabels(gpuBase,
				map[string]string{draDriverDeployLabelKey: "paused-for-driver-upgrade"}),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels,
				map[string]string{draDriverDeployLabelKey: "paused-for-driver-upgrade"}),
		},
		{
			name:  "sweep preserves unrecognized keys and the enabled operands label",
			stack: allocator.DRA,
			initialLabels: mergeLabels(gpuBase, map[string]string{
				"nvidia.com/gpu.deploy.nvsm": "true",
				migManagerLabelKey:           "true",
				commonOperandsLabelKey:       "true",
				migConfigLabelKey:            migConfigDisabledValue,
			}),
			expectedLabels: mergeLabels(gpuBase, gpuClusterStateLabels, map[string]string{
				"nvidia.com/gpu.deploy.nvsm": "true",
				commonOperandsLabelKey:       "true",
				migConfigLabelKey:            migConfigDisabledValue,
			}),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nlc := &nodeLabelingController{
				client:        fake.NewClientBuilder().WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).Build(),
				clusterPolicy: tc.clusterPolicy,
				logger:        logr.Discard(),
			}
			labels := mergeLabels(tc.initialLabels)
			nlc.updateGPUStateLabels(context.Background(), labels, "test-node", tc.stack)
			assert.Equal(t, tc.expectedLabels, labels)
		})
	}
}

// TestDeferDRAPluginRemoval covers the drain-last guard: on a node flipped from dra to
// device-plugin, gpu.deploy.dra-driver is removed only once no pod on the node holds a
// gpu.nvidia.com ResourceClaim, so the kubelet-plugin outlives its claim holders.
func TestDeferDRAPluginRemoval(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, resourcev1.AddToScheme(scheme))

	gpuClaim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-claim", Namespace: "default"},
		Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{
					Results: []resourcev1.DeviceRequestAllocationResult{
						{Request: "gpu", Driver: "gpu.nvidia.com", Pool: "pool", Device: "gpu-0"},
					},
				},
			},
		},
	}
	claimPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			NodeName: "test-node",
			ResourceClaims: []corev1.PodResourceClaim{
				{Name: "gpu", ResourceClaimName: new("gpu-claim")},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	// flippedNodeLabels simulates a node that was on the DRA stack and is being switched
	// to the device-plugin stack (GPUCluster deleted, ClusterPolicy now active). The node
	// still carries DRA state labels from the previous stack.
	flippedNodeLabels := func() map[string]string {
		return mergeLabels(map[string]string{commonGPULabelKey: commonGPULabelValue}, gpuClusterStateLabels)
	}

	t.Run("claim pod on node defers plugin label removal", func(t *testing.T) {
		nlc := &nodeLabelingController{
			client:        fake.NewClientBuilder().WithScheme(scheme).WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).WithObjects(gpuClaim.DeepCopy(), claimPod.DeepCopy()).Build(),
			clusterPolicy: &gpuv1.ClusterPolicy{},
			logger:        logr.Discard(),
		}
		labels := flippedNodeLabels()
		nlc.updateGPUStateLabels(context.Background(), labels, "test-node", allocator.DP)
		assert.Equal(t, "true", labels[draDriverDeployLabelKey], "plugin label must survive while claim pods remain")
		assert.NotContains(t, labels, draValidatorDeployLabelKey, "claim-holder operand labels sweep immediately")
		assert.True(t, nlc.draPluginRemovalDeferred)
	})

	t.Run("DRA extended resource keeps the plugin until the pod is gone", func(t *testing.T) {
		pod := claimPod.DeepCopy()
		pod.Spec.ResourceClaims = nil
		pod.Status.ExtendedResourceClaimStatus = &corev1.PodExtendedResourceClaimStatus{ResourceClaimName: gpuClaim.Name}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).
			WithObjects(gpuClaim, pod).Build()
		nlc := &nodeLabelingController{client: c, clusterPolicy: &gpuv1.ClusterPolicy{}, logger: logr.Discard()}
		labels := flippedNodeLabels()

		nlc.updateGPUStateLabels(t.Context(), labels, "test-node", allocator.DP)
		require.Equal(t, "true", labels[draDriverDeployLabelKey])

		require.NoError(t, c.Delete(t.Context(), pod))
		nlc.updateGPUStateLabels(t.Context(), labels, "test-node", allocator.DP)
		require.NotContains(t, labels, draDriverDeployLabelKey)
	})

	t.Run("admin-access claim pod defers plugin label removal", func(t *testing.T) {
		// The operands hold admin-access claims: excluded from upgrade eviction, but
		// unpreparing them still needs the kubelet-plugin, so they must defer its removal.
		adminClaim := gpuClaim.DeepCopy()
		adminClaim.Name = "admin-claim"
		adminClaim.Status.Allocation.Devices.Results[0].AdminAccess = new(true)
		adminPod := claimPod.DeepCopy()
		adminPod.Name = "admin-pod"
		adminPod.Spec.ResourceClaims[0].ResourceClaimName = new("admin-claim")
		nlc := &nodeLabelingController{
			client:        fake.NewClientBuilder().WithScheme(scheme).WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).WithObjects(adminClaim, adminPod).Build(),
			clusterPolicy: &gpuv1.ClusterPolicy{},
			logger:        logr.Discard(),
		}
		labels := flippedNodeLabels()
		nlc.updateGPUStateLabels(context.Background(), labels, "test-node", allocator.DP)
		assert.Equal(t, "true", labels[draDriverDeployLabelKey], "plugin label must survive while admin-claim pods remain")
		assert.True(t, nlc.draPluginRemovalDeferred)
	})

	t.Run("no claim pods removes plugin label", func(t *testing.T) {
		nlc := &nodeLabelingController{
			client:        fake.NewClientBuilder().WithScheme(scheme).WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).Build(),
			clusterPolicy: &gpuv1.ClusterPolicy{},
			logger:        logr.Discard(),
		}
		labels := flippedNodeLabels()
		nlc.updateGPUStateLabels(context.Background(), labels, "test-node", allocator.DP)
		assert.NotContains(t, labels, draDriverDeployLabelKey)
		assert.False(t, nlc.draPluginRemovalDeferred)
	})

	t.Run("terminating claim pod still defers", func(t *testing.T) {
		terminating := claimPod.DeepCopy()
		now := metav1.Now()
		terminating.DeletionTimestamp = &now
		terminating.Finalizers = []string{"test/keep"}
		nlc := &nodeLabelingController{
			client:        fake.NewClientBuilder().WithScheme(scheme).WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).WithObjects(gpuClaim.DeepCopy(), terminating).Build(),
			clusterPolicy: &gpuv1.ClusterPolicy{},
			logger:        logr.Discard(),
		}
		labels := flippedNodeLabels()
		nlc.updateGPUStateLabels(context.Background(), labels, "test-node", allocator.DP)
		assert.Equal(t, "true", labels[draDriverDeployLabelKey])
		assert.True(t, nlc.draPluginRemovalDeferred)
	})
}

func TestModeSweepDeleteSets(t *testing.T) {
	keysOf := func(m map[string]bool) []string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		return keys
	}

	assert.ElementsMatch(t, []string{
		migManagerLabelKey,
		gfdDeployLabelKey,
		dcgmDeployLabelKey,
		dcgmExporterDeployLabelKey,
		gpuConfigManagerDeployLabelKey,
		kataDevicePluginDeployLabelKey,
		kubevirtDevicePluginDeployLabelKey,
		"nvidia.com/gpu.deploy.container-toolkit",
		"nvidia.com/gpu.deploy.device-plugin",
		"nvidia.com/gpu.deploy.node-status-exporter",
		"nvidia.com/gpu.deploy.operator-validator",
		"nvidia.com/gpu.deploy.sandbox-validator",
		"nvidia.com/gpu.deploy.vfio-manager",
		"nvidia.com/gpu.deploy.kata-manager",
		"nvidia.com/gpu.deploy.cc-manager",
		"nvidia.com/gpu.deploy.vgpu-device-manager",
	}, keysOf(devicePluginOnlyStateLabelKeys()))
}

func TestSetDriverAutoUpgradeAnnotation(t *testing.T) {
	tests := []struct {
		name                string
		initialAnnotations  map[string]string
		autoUpgradeEnabled  bool
		expectedAnnotations map[string]string
	}{
		{
			name:                "autoUpgrade enabled, annotation absent → annotation set",
			initialAnnotations:  nil,
			autoUpgradeEnabled:  true,
			expectedAnnotations: map[string]string{driverAutoUpgradeAnnotationKey: "true"},
		},
		{
			name:                "autoUpgrade enabled, annotation already true → no patch",
			initialAnnotations:  map[string]string{driverAutoUpgradeAnnotationKey: "true"},
			autoUpgradeEnabled:  true,
			expectedAnnotations: map[string]string{driverAutoUpgradeAnnotationKey: "true"},
		},
		{
			name:                "autoUpgrade enabled, annotation is false → annotation set to true",
			initialAnnotations:  map[string]string{driverAutoUpgradeAnnotationKey: "false"},
			autoUpgradeEnabled:  true,
			expectedAnnotations: map[string]string{driverAutoUpgradeAnnotationKey: "true"},
		},
		{
			name:                "autoUpgrade disabled, annotation present → annotation removed",
			initialAnnotations:  map[string]string{driverAutoUpgradeAnnotationKey: "true"},
			autoUpgradeEnabled:  false,
			expectedAnnotations: nil,
		},
		{
			name:                "autoUpgrade disabled, annotation absent → no patch",
			initialAnnotations:  nil,
			autoUpgradeEnabled:  false,
			expectedAnnotations: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-node",
					Annotations: tc.initialAnnotations,
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()

			nlc := &nodeLabelingController{
				client: fakeClient,
				logger: logr.Discard(),
			}

			err := nlc.setDriverAutoUpgradeAnnotation(context.Background(), node, tc.autoUpgradeEnabled)
			require.NoError(t, err)

			updated := &corev1.Node{}
			require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-node"}, updated))
			assert.Equal(t, tc.expectedAnnotations, updated.Annotations)
		})
	}
}

// With no ClusterPolicy, the annotation is applied from NVIDIADriver upgrade policies.
func TestApplyDriverAutoUpgradeAnnotationNoClusterPolicy(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	nvd := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-driver"},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			UpgradePolicy: &nvidiav1alpha1.DriverUpgradePolicySpec{AutoUpgrade: true},
		},
	}
	owned := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "owned-node",
		Labels: map[string]string{consts.NVIDIADriverOwnerLabel: "gpu-driver"},
	}}
	unowned := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unowned-node"}}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nvd, owned, unowned).Build()
	nlc := &nodeLabelingController{client: fakeClient, logger: logr.Discard()}

	require.NoError(t, nlc.applyDriverAutoUpgradeAnnotation(context.Background()))

	updated := &corev1.Node{}
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "owned-node"}, updated))
	assert.Equal(t, "true", updated.Annotations[driverAutoUpgradeAnnotationKey])
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "unowned-node"}, updated))
	assert.Empty(t, updated.Annotations[driverAutoUpgradeAnnotationKey])
}

func TestLabelNodesWithOrphanedDriverPods(t *testing.T) {
	const namespace = "test-ns"
	const driverName = "gpu-driver"

	upgradeStateLabel := upgrade.GetUpgradeStateLabelKey()

	// liveDriver returns a NVIDIADriver with no deletion timestamp.
	liveDriver := func() *nvidiav1alpha1.NVIDIADriver {
		return &nvidiav1alpha1.NVIDIADriver{
			ObjectMeta: metav1.ObjectMeta{Name: driverName},
		}
	}

	// ownedNode returns a node that carries the NVIDIADriverOwnerLabel for driverName
	// and optionally an upgrade state label.
	ownedNode := func(name, upgradeState string) *corev1.Node {
		labels := map[string]string{consts.NVIDIADriverOwnerLabel: driverName}
		if upgradeState != "" {
			labels[upgradeStateLabel] = upgradeState
		}
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}

	// orphanedPod returns a Running driver pod with no owner references on the given node.
	orphanedPod := func(name, nodeName string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    map[string]string{AppComponentLabelKey: DriverAppComponentLabelValue},
			},
			Spec:   corev1.PodSpec{NodeName: nodeName},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	tests := []struct {
		name string
		// objects registered in the fake client
		nvidiaDrivers []*nvidiav1alpha1.NVIDIADriver
		nodes         []*corev1.Node
		pods          []*corev1.Pod
		// expected value of upgradeStateLabel on the named node after the call;
		// empty string means the label should be absent.
		expectedUpgradeState map[string]string
	}{
		{
			name:                 "no NVIDIADriver CRs → early return, node not labeled",
			nvidiaDrivers:        nil,
			nodes:                []*corev1.Node{ownedNode("node-1", "")},
			pods:                 []*corev1.Pod{orphanedPod("pod-1", "node-1")},
			expectedUpgradeState: map[string]string{"node-1": ""},
		},
		{
			name:                 "orphaned pod on owned node, no upgrade state → labeled upgrade-required",
			nvidiaDrivers:        []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes:                []*corev1.Node{ownedNode("node-1", "")},
			pods:                 []*corev1.Pod{orphanedPod("pod-1", "node-1")},
			expectedUpgradeState: map[string]string{"node-1": upgrade.UpgradeStateUpgradeRequired},
		},
		{
			name:                 "orphaned pod on owned node, upgrade-done state → labeled upgrade-required",
			nvidiaDrivers:        []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes:                []*corev1.Node{ownedNode("node-1", upgrade.UpgradeStateDone)},
			pods:                 []*corev1.Pod{orphanedPod("pod-1", "node-1")},
			expectedUpgradeState: map[string]string{"node-1": upgrade.UpgradeStateUpgradeRequired},
		},
		{
			name:                 "orphaned pod on owned node, active upgrade state → not relabeled",
			nvidiaDrivers:        []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes:                []*corev1.Node{ownedNode("node-1", upgrade.UpgradeStatePodRestartRequired)},
			pods:                 []*corev1.Pod{orphanedPod("pod-1", "node-1")},
			expectedUpgradeState: map[string]string{"node-1": upgrade.UpgradeStatePodRestartRequired},
		},
		{
			name:                 "orphaned pod on owned node, failed upgrade state → not relabeled",
			nvidiaDrivers:        []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes:                []*corev1.Node{ownedNode("node-1", upgrade.UpgradeStateFailed)},
			pods:                 []*corev1.Pod{orphanedPod("pod-1", "node-1")},
			expectedUpgradeState: map[string]string{"node-1": upgrade.UpgradeStateFailed},
		},
		{
			name:          "pod has owner references → skipped",
			nvidiaDrivers: []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes:         []*corev1.Node{ownedNode("node-1", "")},
			pods: []*corev1.Pod{func() *corev1.Pod {
				p := orphanedPod("pod-1", "node-1")
				p.OwnerReferences = []metav1.OwnerReference{{Name: "daemonset-1"}}
				return p
			}()},
			expectedUpgradeState: map[string]string{"node-1": ""},
		},
		{
			name:          "pod not in Running phase → skipped",
			nvidiaDrivers: []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes:         []*corev1.Node{ownedNode("node-1", "")},
			pods: []*corev1.Pod{func() *corev1.Pod {
				p := orphanedPod("pod-1", "node-1")
				p.Status.Phase = corev1.PodPending
				return p
			}()},
			expectedUpgradeState: map[string]string{"node-1": ""},
		},
		{
			name:          "pod has no NodeName → skipped",
			nvidiaDrivers: []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes:         []*corev1.Node{ownedNode("node-1", "")},
			pods: []*corev1.Pod{func() *corev1.Pod {
				p := orphanedPod("pod-1", "node-1")
				p.Spec.NodeName = ""
				return p
			}()},
			expectedUpgradeState: map[string]string{"node-1": ""},
		},
		{
			name:          "node not owned by any NVIDIADriver → not labeled",
			nvidiaDrivers: []*nvidiav1alpha1.NVIDIADriver{liveDriver()},
			nodes: []*corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, // no NVIDIADriverOwnerLabel
			}},
			pods:                 []*corev1.Pod{orphanedPod("pod-1", "node-1")},
			expectedUpgradeState: map[string]string{"node-1": ""},
		},
		{
			name: "NVIDIADriver with deletion timestamp → node treated as unowned, not labeled",
			nvidiaDrivers: []*nvidiav1alpha1.NVIDIADriver{{
				ObjectMeta: metav1.ObjectMeta{
					Name:              driverName,
					DeletionTimestamp: new(metav1.Now()),
					Finalizers:        []string{"test-finalizer"},
				},
			}},
			nodes:                []*corev1.Node{ownedNode("node-1", "")},
			pods:                 []*corev1.Pod{orphanedPod("pod-1", "node-1")},
			expectedUpgradeState: map[string]string{"node-1": ""},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

			var objects []client.Object
			for _, d := range tc.nvidiaDrivers {
				objects = append(objects, d)
			}
			for _, n := range tc.nodes {
				objects = append(objects, n)
			}
			for _, p := range tc.pods {
				objects = append(objects, p)
			}

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			nlc := &nodeLabelingController{
				client:    fakeClient,
				namespace: namespace,
				logger:    logr.Discard(),
			}

			require.NoError(t, nlc.labelNodesWithOrphanedDriverPods(context.Background()))

			for nodeName, expectedUpgradeState := range tc.expectedUpgradeState {
				node := &corev1.Node{}
				require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: nodeName}, node))
				assert.Equal(t, expectedUpgradeState, node.Labels[upgradeStateLabel], "node %q upgrade state", nodeName)
			}
		})
	}
}

const gpuPCILabelKey = "feature.node.kubernetes.io/pci-10de.present"

func TestUpdateGPUClusterStateLabels(t *testing.T) {
	tests := []struct {
		name           string
		initialLabels  map[string]string
		expectedLabels map[string]string
		expectModified bool
	}{
		{
			name:          "GPU node gets the DRA operand deploy labels",
			initialLabels: map[string]string{commonGPULabelKey: commonGPULabelValue},
			expectedLabels: map[string]string{
				commonGPULabelKey:              commonGPULabelValue,
				gpuClientDeployLabelKey:        "true",
				driverDeployLabelKey:           "true",
				draDriverDeployLabelKey:        "true",
				draValidatorDeployLabelKey:     "true",
				draDCGMDeployLabelKey:          "true",
				draDCGMExporterDeployLabelKey:  "true",
				draConfigManagerDeployLabelKey: "true",
			},
			expectModified: true,
		},
		{
			name: "GPU node missing some deploy labels is converged",
			initialLabels: map[string]string{
				commonGPULabelKey:    commonGPULabelValue,
				driverDeployLabelKey: "true",
			},
			expectedLabels: map[string]string{
				commonGPULabelKey:              commonGPULabelValue,
				gpuClientDeployLabelKey:        "true",
				driverDeployLabelKey:           "true",
				draDriverDeployLabelKey:        "true",
				draValidatorDeployLabelKey:     "true",
				draDCGMDeployLabelKey:          "true",
				draDCGMExporterDeployLabelKey:  "true",
				draConfigManagerDeployLabelKey: "true",
			},
			expectModified: true,
		},
		{
			name: "paused deploy labels are honored, not overwritten",
			initialLabels: map[string]string{
				commonGPULabelKey:              commonGPULabelValue,
				gpuClientDeployLabelKey:        "false",
				driverDeployLabelKey:           "false",
				draDriverDeployLabelKey:        "false",
				draValidatorDeployLabelKey:     "false",
				draDCGMDeployLabelKey:          "false",
				draDCGMExporterDeployLabelKey:  "false",
				draConfigManagerDeployLabelKey: "false",
			},
			expectedLabels: map[string]string{
				commonGPULabelKey:              commonGPULabelValue,
				gpuClientDeployLabelKey:        "false",
				driverDeployLabelKey:           "false",
				draDriverDeployLabelKey:        "false",
				draValidatorDeployLabelKey:     "false",
				draDCGMDeployLabelKey:          "false",
				draDCGMExporterDeployLabelKey:  "false",
				draConfigManagerDeployLabelKey: "false",
			},
			expectModified: false,
		},
		{
			name: "empty deploy labels are treated as absent and set",
			initialLabels: map[string]string{
				gpuClientDeployLabelKey:       "",
				commonGPULabelKey:             commonGPULabelValue,
				driverDeployLabelKey:          "",
				draDCGMDeployLabelKey:         "",
				draDCGMExporterDeployLabelKey: "paused-for-driver-upgrade",
			},
			expectedLabels: map[string]string{
				commonGPULabelKey:              commonGPULabelValue,
				gpuClientDeployLabelKey:        "true",
				driverDeployLabelKey:           "true",
				draDriverDeployLabelKey:        "true",
				draValidatorDeployLabelKey:     "true",
				draDCGMDeployLabelKey:          "true",
				draDCGMExporterDeployLabelKey:  "paused-for-driver-upgrade",
				draConfigManagerDeployLabelKey: "true",
			},
			expectModified: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			labels := mergeLabels(tc.initialLabels)
			modified := updateGPUClusterStateLabels(labels)
			assert.Equal(t, tc.expectModified, modified)
			assert.Equal(t, tc.expectedLabels, labels)
		})
	}
}

func TestReconcileGPUClusterNodeLabels(t *testing.T) {
	newReconciler := func(objs ...client.Object) (*NodeLabelingReconciler, client.Client) {
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, gpuv1.AddToScheme(scheme))
		require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
			WithIndex(&corev1.Pod{}, podNodeNameIndexKey, podNodeNameIndexer).Build()
		return &NodeLabelingReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}, c
	}
	gpuNode := func() *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "gpu-node",
			Labels: map[string]string{gpuPCILabelKey: "true"},
		}}
	}

	t.Run("GPUCluster present and no ClusterPolicy labels the GPU node with DRA stack", func(t *testing.T) {
		gc := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config"}}
		r, c := newReconciler(gc, gpuNode())

		_, err := r.Reconcile(context.Background(), reconcile.Request{})
		require.NoError(t, err)

		node := &corev1.Node{}
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "gpu-node"}, node))
		assert.Equal(t, commonGPULabelValue, node.Labels[commonGPULabelKey])
		assert.Equal(t, "true", node.Labels[driverDeployLabelKey])
		assert.Equal(t, "true", node.Labels[draDriverDeployLabelKey])
		assert.Equal(t, "true", node.Labels[draDCGMDeployLabelKey])
		assert.Equal(t, "true", node.Labels[draDCGMExporterDeployLabelKey])
	})

	t.Run("ClusterPolicy present and no GPUCluster labels the GPU node with device-plugin stack", func(t *testing.T) {
		cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"}}
		r, c := newReconciler(cp, gpuNode())

		_, err := r.Reconcile(context.Background(), reconcile.Request{})
		require.NoError(t, err)

		node := &corev1.Node{}
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "gpu-node"}, node))
		assert.Equal(t, commonGPULabelValue, node.Labels[commonGPULabelKey])
		assert.Equal(t, "true", node.Labels["nvidia.com/gpu.deploy.container-toolkit"])
		assert.NotContains(t, node.Labels, draDriverDeployLabelKey)
	})

	t.Run("no ClusterPolicy and no GPUCluster leaves the node untouched", func(t *testing.T) {
		r, c := newReconciler(gpuNode())

		_, err := r.Reconcile(context.Background(), reconcile.Request{})
		require.NoError(t, err)

		node := &corev1.Node{}
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "gpu-node"}, node))
		assert.NotContains(t, node.Labels, commonGPULabelKey)
		assert.NotContains(t, node.Labels, draDriverDeployLabelKey)
	})

	t.Run("ClusterPolicy wins equal timestamps and GPUCluster waits for adoption", func(t *testing.T) {
		cp, gc := testSourceCP(), testSourceGC()
		gc.CreationTimestamp = cp.CreationTimestamp
		cp.Status.Conditions = nil
		node := gpuNode()
		r, c := newReconciler(cp, gc, node)

		_, err := r.Reconcile(context.Background(), reconcile.Request{})
		require.NoError(t, err)
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
		require.Equal(t, allocator.DP, node.Annotations[allocator.SelectionAnnotation])
		require.Equal(t, "true", node.Labels[devicePluginDeployLabelKey])
		require.NotContains(t, node.Labels, draDriverDeployLabelKey)
	})

	t.Run("newer rejected ClusterPolicy leaves DRA placement intact", func(t *testing.T) {
		gc := testSourceGC()
		cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{
			Name: "cluster-policy", CreationTimestamp: metav1.NewTime(gc.CreationTimestamp.Add(time.Second)),
		}}
		existing := selectedNode(allocator.DRA)
		updateGPUClusterStateLabels(existing.Labels)
		fresh := gpuNode()
		r, c := newReconciler(cp, gc, existing, fresh)

		_, err := r.Reconcile(t.Context(), reconcile.Request{})
		require.NoError(t, err)
		for _, node := range []*corev1.Node{existing, fresh} {
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(node), node))
			require.Equal(t, allocator.DRA, node.Annotations[allocator.SelectionAnnotation])
			for key, want := range gpuClusterStateLabels {
				require.Equal(t, want, node.Labels[key], key)
			}
			require.NotContains(t, node.Labels, devicePluginDeployLabelKey)
		}
	})
}

func TestSourcePredicates(t *testing.T) {
	for name, tc := range map[string]struct {
		update      func(*gpuv1.ClusterPolicy)
		sourceWatch bool
		labelWatch  bool
	}{
		"spec update": {
			update:      func(cp *gpuv1.ClusterPolicy) { cp.Generation++ },
			sourceWatch: true,
			labelWatch:  true,
		},
		"deletion starts": {
			update: func(cp *gpuv1.ClusterPolicy) {
				cp.DeletionTimestamp = new(metav1.Now())
				cp.Generation++
			},
			sourceWatch: true,
			labelWatch:  true,
		},
		"deletion starts without a generation change": {
			update:     func(cp *gpuv1.ClusterPolicy) { cp.DeletionTimestamp = new(metav1.Now()) },
			labelWatch: true,
		},
		"ready status update": {
			update: func(cp *gpuv1.ClusterPolicy) {
				cp.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			},
		},
		"unrelated finalizer": {
			update: func(cp *gpuv1.ClusterPolicy) { cp.Finalizers = []string{"example.com/cleanup"} },
		},
	} {
		t.Run(name, func(t *testing.T) {
			old := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
			updated := old.DeepCopy()
			tc.update(updated)
			update := event.TypedUpdateEvent[*gpuv1.ClusterPolicy]{ObjectOld: old, ObjectNew: updated}
			require.Equal(t, tc.sourceWatch, predicate.TypedGenerationChangedPredicate[*gpuv1.ClusterPolicy]{}.Update(update))
			require.Equal(t, tc.labelWatch, nodeLabelingSourcePredicate[*gpuv1.ClusterPolicy]().Update(update))
		})
	}
}

func TestNodeLabelingWatchObservesGPUClusterClaimDrain(t *testing.T) {
	draining := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{
		DeletionTimestamp: new(metav1.Now()),
		Finalizers:        []string{gpuClusterFinalizer},
	}}
	drained := draining.DeepCopy()
	drained.Finalizers = nil
	update := event.TypedUpdateEvent[*nvidiav1alpha1.GPUCluster]{ObjectOld: draining, ObjectNew: drained}
	require.True(t, nodeLabelingSourcePredicate[*nvidiav1alpha1.GPUCluster]().Update(update))
}
