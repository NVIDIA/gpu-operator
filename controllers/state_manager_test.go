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
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestGetGPUNodeOSInfo(t *testing.T) {
	testCases := []struct {
		name              string
		osName            string
		osVersion         string
		expected          string
		expectError       bool
		errorContainsText string
	}{
		{
			name:      "talos version with v prefix",
			osName:    "talos",
			osVersion: "v1.12.6",
			expected:  "talosv1.12.6",
		},
		{
			name:      "rhel 9 omits minor version",
			osName:    "rhel",
			osVersion: "9.4",
			expected:  "rhel9",
		},
		{
			name:      "rhel 8 omits minor version",
			osName:    "rhel",
			osVersion: "8.10",
			expected:  "rhel8",
		},
		{
			name:      "rhel 10 omits minor version",
			osName:    "rhel",
			osVersion: "10.2",
			expected:  "rhel10",
		},
		{
			name:      "rocky omits minor version",
			osName:    "rocky",
			osVersion: "9.5",
			expected:  "rocky9",
		},
		{
			name:      "ol omits minor version",
			osName:    "ol",
			osVersion: "9.5",
			expected:  "ol9",
		},
		{
			name:      "ubuntu preserves full version",
			osName:    "ubuntu",
			osVersion: "24.04",
			expected:  "ubuntu24.04",
		},
		{
			name:      "sles preserves dotted version",
			osName:    "sles",
			osVersion: "15.6",
			expected:  "sles15.6",
		},
		{
			name:      "sles preserves service-pack version",
			osName:    "sles",
			osVersion: "15-SP6",
			expected:  "sles15-SP6",
		},
		{
			name:      "sl-micro preserves dotted version",
			osName:    "sl-micro",
			osVersion: "6.0",
			expected:  "sl-micro6.0",
		},
		{
			name:      "archlinux preserves rolling version",
			osName:    "archlinux",
			osVersion: "rolling",
			expected:  "archlinuxrolling",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gpu-node-1",
					Labels: map[string]string{
						commonGPULabelKey:      commonGPULabelValue,
						nfdOSReleaseIDLabelKey: tc.osName,
						nfdOSVersionIDLabelKey: tc.osVersion,
					},
				},
			}

			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
			controller := ClusterPolicyController{ctx: context.Background(), client: client}

			osName, osTag, err := controller.getGPUNodeOSInfo()
			if tc.expectError {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.errorContainsText)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.osName, osName)
			require.Equal(t, tc.expected, osTag)
		})
	}
}

type errorListClient struct {
	ctrlclient.Client
	err error
}

func (c errorListClient) List(ctx context.Context, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
	return c.err
}

func TestGetGPUNodeOSInfoListError(t *testing.T) {
	expectedErr := errors.New("list failed")
	controller := ClusterPolicyController{
		ctx:    context.Background(),
		client: errorListClient{err: expectedErr},
	}

	osName, osTag, err := controller.getGPUNodeOSInfo()
	require.ErrorIs(t, err, expectedErr)
	require.Empty(t, osName)
	require.Empty(t, osTag)
	require.Contains(t, err.Error(), "unable to list nodes with GPU present")
}

func TestGetRuntime(t *testing.T) {
	makeNode := func(name, runtimeVer string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{commonGPULabelKey: commonGPULabelValue},
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					ContainerRuntimeVersion: runtimeVer,
				},
			},
		}
	}

	makeCPUNode := func(name, runtimeVer string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					ContainerRuntimeVersion: runtimeVer,
				},
			},
		}
	}

	testCases := []struct {
		name            string
		openshift       string
		nodes           []*corev1.Node
		expectedRuntime gpuv1.Runtime
	}{
		{
			name:            "openshift defaults to crio",
			openshift:       "4.16.0",
			expectedRuntime: gpuv1.CRIO,
		},
		{
			name:            "containerd node",
			nodes:           []*corev1.Node{makeNode("gpu-node-1", "containerd://1.7.0")},
			expectedRuntime: gpuv1.Containerd,
		},
		{
			name:            "docker node",
			nodes:           []*corev1.Node{makeNode("gpu-node-1", "docker://24.0.0")},
			expectedRuntime: gpuv1.Docker,
		},
		{
			name:            "cri-o node",
			nodes:           []*corev1.Node{makeNode("gpu-node-1", "cri-o://1.28.0")},
			expectedRuntime: gpuv1.CRIO,
		},
		{
			name: "containerd wins over docker",
			nodes: []*corev1.Node{
				makeNode("gpu-node-1", "docker://24.0.0"),
				makeNode("gpu-node-2", "containerd://1.7.0"),
			},
			expectedRuntime: gpuv1.Containerd,
		},
		{
			name: "containerd wins over later docker",
			nodes: []*corev1.Node{
				makeNode("gpu-node-1", "containerd://1.7.0"),
				makeNode("gpu-node-2", "docker://24.0.0"),
			},
			expectedRuntime: gpuv1.Containerd,
		},
		{
			name:            "non-gpu nodes are ignored",
			nodes:           []*corev1.Node{makeCPUNode("cpu-node-1", "docker://24.0.0")},
			expectedRuntime: gpuv1.Containerd,
		},
		{
			name:            "unrecognized runtime defaults to containerd",
			nodes:           []*corev1.Node{makeNode("gpu-node-1", "unknown://1.0.0")},
			expectedRuntime: gpuv1.Containerd,
		},
		{
			name:            "no gpu nodes defaults to containerd",
			expectedRuntime: gpuv1.Containerd,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))

			objects := make([]ctrlclient.Object, 0, len(tc.nodes))
			for _, node := range tc.nodes {
				objects = append(objects, node)
			}
			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			controller := ClusterPolicyController{
				ctx:       context.Background(),
				client:    client,
				logger:    logr.Discard(),
				openshift: tc.openshift,
			}

			require.NoError(t, controller.getRuntime())
			require.Equal(t, tc.expectedRuntime, controller.runtime)
		})
	}
}

func TestGetRuntimeListError(t *testing.T) {
	expectedErr := errors.New("list failed")
	controller := ClusterPolicyController{
		ctx:    context.Background(),
		client: errorListClient{err: expectedErr},
		logger: logr.Discard(),
	}

	err := controller.getRuntime()
	require.Error(t, err)
	require.Contains(t, err.Error(), "unable to list nodes prior to checking container runtime")
	require.Contains(t, err.Error(), expectedErr.Error())
}

func TestStep(t *testing.T) {
	expectedErr := errors.New("step failed")
	driverCRDPolicy := &gpuv1.ClusterPolicy{
		Spec: gpuv1.ClusterPolicySpec{
			Driver: gpuv1.DriverSpec{UseNvidiaDriverCRD: new(true)},
		},
	}

	testCases := []struct {
		name           string
		controller     ClusterPolicyController
		expectedStatus gpuv1.State
		expectedIndex  int
		expectedError  error
	}{
		{
			name: "normal state advances on success",
			controller: ClusterPolicyController{
				controls:   []controlFunc{{func(ClusterPolicyController) (gpuv1.State, error) { return gpuv1.Ready, nil }}},
				stateNames: []string{"test-state"},
			},
			expectedStatus: gpuv1.Ready,
			expectedIndex:  1,
		},
		{
			name: "normal state does not advance on error",
			controller: ClusterPolicyController{
				controls:   []controlFunc{{func(ClusterPolicyController) (gpuv1.State, error) { return gpuv1.NotReady, expectedErr }}},
				stateNames: []string{"test-state"},
			},
			expectedStatus: gpuv1.NotReady,
			expectedIndex:  0,
			expectedError:  expectedErr,
		},
		{
			name: "driver cleanup advances on success",
			controller: ClusterPolicyController{
				ctx:        context.Background(),
				client:     errorListClient{},
				singleton:  driverCRDPolicy,
				stateNames: []string{"state-driver"},
			},
			expectedStatus: gpuv1.Disabled,
			expectedIndex:  1,
		},
		{
			name: "driver cleanup does not advance on error",
			controller: ClusterPolicyController{
				ctx:        context.Background(),
				client:     errorListClient{err: expectedErr},
				singleton:  driverCRDPolicy,
				stateNames: []string{"state-driver"},
			},
			expectedStatus: gpuv1.NotReady,
			expectedIndex:  0,
			expectedError:  expectedErr,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			status, err := tc.controller.step()

			if tc.expectedError != nil {
				require.ErrorIs(t, err, tc.expectedError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.expectedStatus, status)
			require.Equal(t, tc.expectedIndex, tc.controller.idx)
		})
	}
}

func TestGetGPUNodeOSInfoNoGPUNodes(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	controller := ClusterPolicyController{ctx: context.Background(), client: client}

	osName, osTag, err := controller.getGPUNodeOSInfo()
	require.Error(t, err)
	require.Empty(t, osName)
	require.Empty(t, osTag)
	require.Contains(t, err.Error(), "no nodes found with GPU present")
}

func TestGetGPUNodeOSInfoMissingLabels(t *testing.T) {
	testCases := []struct {
		name              string
		labels            map[string]string
		errorContainsText string
	}{
		{
			name: "missing OS release label",
			labels: map[string]string{
				commonGPULabelKey:      commonGPULabelValue,
				nfdOSVersionIDLabelKey: "9.4",
			},
			errorContainsText: "unable to retrieve OS name",
		},
		{
			name: "missing OS version label",
			labels: map[string]string{
				commonGPULabelKey:      commonGPULabelValue,
				nfdOSReleaseIDLabelKey: "rhel",
			},
			errorContainsText: "unable to retrieve OS version",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "gpu-node-1",
					Labels: tc.labels,
				},
			}

			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
			controller := ClusterPolicyController{ctx: context.Background(), client: client}

			osName, osTag, err := controller.getGPUNodeOSInfo()
			require.Error(t, err)
			require.Empty(t, osName)
			require.Empty(t, osTag)
			require.Contains(t, err.Error(), tc.errorContainsText)
		})
	}
}

func TestIsValidWorkloadConfig(t *testing.T) {
	tests := []struct {
		config string
		want   bool
	}{
		{gpuWorkloadConfigContainer, true}, {gpuWorkloadConfigVMPassthrough, true}, {gpuWorkloadConfigVMVgpu, true},
		{"invalid", false}, {"", false},
	}
	for _, tc := range tests {
		if got := isValidWorkloadConfig(tc.config); got != tc.want {
			t.Errorf("isValidWorkloadConfig(%q) = %v, want %v", tc.config, got, tc.want)
		}
	}
}

func TestGetDefaultWorkloadConfig(t *testing.T) {
	tests := map[string]struct {
		sandboxWorkloads gpuv1.SandboxWorkloadsSpec
		want             string
	}{
		"sandbox workloads unset": {
			want: gpuWorkloadConfigContainer,
		},
		"sandbox workloads disabled ignores defaultWorkload": {
			sandboxWorkloads: gpuv1.SandboxWorkloadsSpec{Enabled: new(false), DefaultWorkload: gpuWorkloadConfigVMPassthrough},
			want:             gpuWorkloadConfigContainer,
		},
		"sandbox workloads enabled without defaultWorkload": {
			sandboxWorkloads: gpuv1.SandboxWorkloadsSpec{Enabled: new(true)},
			want:             gpuWorkloadConfigContainer,
		},
		"sandbox workloads enabled with vm-passthrough": {
			sandboxWorkloads: gpuv1.SandboxWorkloadsSpec{Enabled: new(true), DefaultWorkload: gpuWorkloadConfigVMPassthrough},
			want:             gpuWorkloadConfigVMPassthrough,
		},
		"sandbox workloads enabled with vm-vgpu": {
			sandboxWorkloads: gpuv1.SandboxWorkloadsSpec{Enabled: new(true), DefaultWorkload: gpuWorkloadConfigVMVgpu},
			want:             gpuWorkloadConfigVMVgpu,
		},
		"sandbox workloads enabled with invalid defaultWorkload": {
			sandboxWorkloads: gpuv1.SandboxWorkloadsSpec{Enabled: new(true), DefaultWorkload: "invalid"},
			want:             gpuWorkloadConfigContainer,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, getDefaultWorkloadConfig(&tc.sandboxWorkloads))
		})
	}
}

func TestGetWorkloadConfig(t *testing.T) {
	tests := map[string]struct {
		labels         map[string]string
		sandboxEnabled bool
		want           string
		wantErr        bool
	}{
		"sandbox disabled ignores label and default": {
			labels: map[string]string{gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMPassthrough},
			want:   gpuWorkloadConfigContainer,
		},
		"valid label": {
			labels:         map[string]string{gpuWorkloadConfigLabelKey: gpuWorkloadConfigVMVgpu},
			sandboxEnabled: true,
			want:           gpuWorkloadConfigVMVgpu,
		},
		"missing label uses default": {
			labels:         map[string]string{},
			sandboxEnabled: true,
			want:           gpuWorkloadConfigVMPassthrough,
			wantErr:        true,
		},
		"invalid label uses default": {
			labels:         map[string]string{gpuWorkloadConfigLabelKey: "invalid"},
			sandboxEnabled: true,
			want:           gpuWorkloadConfigVMPassthrough,
			wantErr:        true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := getWorkloadConfig(tc.labels, tc.sandboxEnabled, gpuWorkloadConfigVMPassthrough)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestHasOperandsDisabled(t *testing.T) {
	tests := []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{commonOperandsLabelKey: "false"}, true},
		{map[string]string{commonOperandsLabelKey: commonOperandsLabelValue}, false},
		{map[string]string{}, false},
	}
	for _, tc := range tests {
		if got := hasOperandsDisabled(tc.labels); got != tc.want {
			t.Errorf("hasOperandsDisabled(%v) = %v, want %v", tc.labels, got, tc.want)
		}
	}
}

func TestHasNFDLabels(t *testing.T) {
	tests := []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{nfdLabelPrefix + "cpu": "true"}, true},
		{map[string]string{"other-label": "value"}, false},
		{map[string]string{}, false},
	}
	for _, tc := range tests {
		if got := hasNFDLabels(tc.labels); got != tc.want {
			t.Errorf("hasNFDLabels(%v) = %v, want %v", tc.labels, got, tc.want)
		}
	}
}

func TestHasMIGManagerLabel(t *testing.T) {
	tests := []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{migManagerLabelKey: migManagerLabelValue}, true},
		{map[string]string{"other": "value"}, false},
	}
	for _, tc := range tests {
		if got := hasMIGManagerLabel(tc.labels); got != tc.want {
			t.Errorf("hasMIGManagerLabel(%v) = %v, want %v", tc.labels, got, tc.want)
		}
	}
}

func TestHasCommonGPULabel(t *testing.T) {
	tests := []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{commonGPULabelKey: commonGPULabelValue}, true},
		{map[string]string{commonGPULabelKey: "false"}, false},
		{map[string]string{}, false},
	}
	for _, tc := range tests {
		if got := hasCommonGPULabel(tc.labels); got != tc.want {
			t.Errorf("hasCommonGPULabel(%v) = %v, want %v", tc.labels, got, tc.want)
		}
	}
}

func TestHasGPULabels(t *testing.T) {
	tests := []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{nfdLabelPrefix + "pci-10de.present": "true"}, true},
		{map[string]string{nfdLabelPrefix + "pci-0302_10de.present": "true"}, true},
		{map[string]string{nfdLabelPrefix + "pci-0300_10de.present": "true"}, true},
		{map[string]string{nfdLabelPrefix + "pci-10de.present": "false"}, false},
		{map[string]string{"other": "true"}, false},
	}
	for _, tc := range tests {
		if got := hasGPULabels(tc.labels); got != tc.want {
			t.Errorf("hasGPULabels(%v) = %v, want %v", tc.labels, got, tc.want)
		}
	}
}

func TestHasMIGCapableGPU(t *testing.T) {
	tests := []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{migCapableLabelKey: migCapableLabelValue}, true},
		{map[string]string{migCapableLabelKey: "false"}, false},
		{map[string]string{gpuProductLabelKey: "NVIDIA-A100"}, true},
		{map[string]string{gpuProductLabelKey: "NVIDIA-H100"}, true},
		{map[string]string{gpuProductLabelKey: "NVIDIA-A30"}, true},
		{map[string]string{gpuProductLabelKey: "NVIDIA-T4"}, false},
		{map[string]string{vgpuHostDriverLabelKey: "535.54"}, false},
		{map[string]string{}, false},
	}
	for _, tc := range tests {
		if got := hasMIGCapableGPU(tc.labels); got != tc.want {
			t.Errorf("hasMIGCapableGPU(%v) = %v, want %v", tc.labels, got, tc.want)
		}
	}
}

func TestValidateClusterPolicySpec(t *testing.T) {
	tests := []struct {
		description string
		spec        *gpuv1.ClusterPolicySpec
		err         error
	}{
		{
			description: "valid CDI object in spec",
			spec: &gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          new(true),
					NRIPluginEnabled: new(true),
				},
			},
		},
		{
			description: "invalid CDI object in spec",
			spec: &gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          new(false),
					NRIPluginEnabled: new(true),
				},
			},
			err: errors.New("the NRI Plugin cannot be enabled when CDI is disabled"),
		},
		{
			description: "invalid CDI and Toolkit config combination",
			spec: &gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          new(true),
					NRIPluginEnabled: new(true),
				},
				Toolkit: gpuv1.ToolkitSpec{
					Enabled: new(false),
				},
			},
			err: errors.New("the NRI Plugin cannot be enabled when the Container Toolkit is disabled"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			err := validateClusterPolicySpec(tc.spec)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Equal(t, tc.err.Error(), err.Error())
			}
		})
	}
}

func TestGetEffectiveStateLabels(t *testing.T) {
	// getEffectiveStateLabels returns labels for workload config and sandbox mode.
	// For container and vm-vgpu, mode has no effect. For vm-passthrough, mode selects
	// sandbox-device-plugin (kubevirt) vs kata-device-plugin (kata).
	t.Run("container", func(t *testing.T) {
		got := getEffectiveStateLabels(gpuWorkloadConfigContainer, "kubevirt")
		require.NotNil(t, got)
		require.Contains(t, got, "nvidia.com/gpu.deploy.device-plugin")
		require.Equal(t, "true", got["nvidia.com/gpu.deploy.device-plugin"])
	})
	t.Run("vm-vgpu", func(t *testing.T) {
		got := getEffectiveStateLabels(gpuWorkloadConfigVMVgpu, "kata")
		require.NotNil(t, got)
		require.Contains(t, got, "nvidia.com/gpu.deploy.sandbox-device-plugin")
		require.Equal(t, "true", got["nvidia.com/gpu.deploy.sandbox-device-plugin"])
	})
	// vm-passthrough: test kubevirt first (map has sandbox-device-plugin), then kata.
	t.Run("vm-passthrough-kubevirt", func(t *testing.T) {
		got := getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.KubeVirt))
		require.NotNil(t, got)
		require.Contains(t, got, kubevirtDevicePluginDeployLabelKey)
		require.Equal(t, "true", got[kubevirtDevicePluginDeployLabelKey])
		require.NotContains(t, got, kataDevicePluginDeployLabelKey)
	})
	t.Run("vm-passthrough-kata", func(t *testing.T) {
		got := getEffectiveStateLabels(gpuWorkloadConfigVMPassthrough, string(gpuv1.Kata))
		require.NotNil(t, got)
		require.Contains(t, got, kataDevicePluginDeployLabelKey)
		require.Equal(t, "true", got[kataDevicePluginDeployLabelKey])
		require.NotContains(t, got, kubevirtDevicePluginDeployLabelKey)
	})
	t.Run("invalid config", func(t *testing.T) {
		got := getEffectiveStateLabels("invalid", "kubevirt")
		require.Nil(t, got)
	})
}

func TestRemoveAllGPUStateLabels(t *testing.T) {
	// removeAllGPUStateLabels removes all gpuStateLabels keys plus kata-device-plugin and mig-manager.
	t.Run("removes kata device plugin label", func(t *testing.T) {
		labels := map[string]string{
			kataDevicePluginDeployLabelKey: "true",
			"other":                        "keep",
		}
		modified := removeAllGPUStateLabels(labels)
		require.True(t, modified)
		require.NotContains(t, labels, kataDevicePluginDeployLabelKey)
		require.Equal(t, "keep", labels["other"])
	})
	t.Run("removes sandbox deploy label", func(t *testing.T) {
		labels := map[string]string{
			kubevirtDevicePluginDeployLabelKey: "true",
		}
		modified := removeAllGPUStateLabels(labels)
		require.True(t, modified)
		require.Empty(t, labels[kubevirtDevicePluginDeployLabelKey])
	})
	t.Run("removes GPUCluster deploy labels", func(t *testing.T) {
		labels := map[string]string{
			driverDeployLabelKey:       "true",
			draDriverDeployLabelKey:    "true",
			draValidatorDeployLabelKey: "true",
			gfdDeployLabelKey:          "true",
			dcgmDeployLabelKey:         "true",
			dcgmExporterDeployLabelKey: "true",
			"other":                    "keep",
		}
		modified := removeAllGPUStateLabels(labels)
		require.True(t, modified)
		require.Equal(t, map[string]string{"other": "keep"}, labels)
	})
	t.Run("nothing to remove", func(t *testing.T) {
		labels := map[string]string{"kubernetes.io/hostname": "plain"}
		modified := removeAllGPUStateLabels(labels)
		require.False(t, modified)
		require.Equal(t, map[string]string{"kubernetes.io/hostname": "plain"}, labels)
	})
}

func TestIsStateEnabled_SandboxAndKataDevicePlugin(t *testing.T) {
	boolTrue := new(true)
	boolFalse := new(false)
	tests := []struct {
		name           string
		sandboxEnabled bool
		spec           gpuv1.ClusterPolicySpec
		stateName      string
		wantEnabled    bool
	}{
		{
			name:           "state-sandbox-device-plugin enabled when sandbox+plugin+mode kubevirt",
			sandboxEnabled: true,
			spec: gpuv1.ClusterPolicySpec{
				SandboxWorkloads:    gpuv1.SandboxWorkloadsSpec{Enabled: boolTrue, Mode: "kubevirt"},
				SandboxDevicePlugin: gpuv1.SandboxDevicePluginSpec{Enabled: boolTrue},
			},
			stateName:   "state-sandbox-device-plugin",
			wantEnabled: true,
		},
		{
			name:           "state-sandbox-device-plugin disabled when mode kata",
			sandboxEnabled: true,
			spec: gpuv1.ClusterPolicySpec{
				SandboxWorkloads:    gpuv1.SandboxWorkloadsSpec{Enabled: boolTrue, Mode: "kata"},
				SandboxDevicePlugin: gpuv1.SandboxDevicePluginSpec{Enabled: boolTrue},
			},
			stateName:   "state-sandbox-device-plugin",
			wantEnabled: false,
		},
		{
			name:           "state-kata-device-plugin enabled when sandbox+kata plugin+mode kata",
			sandboxEnabled: true,
			spec: gpuv1.ClusterPolicySpec{
				SandboxWorkloads:        gpuv1.SandboxWorkloadsSpec{Enabled: boolTrue, Mode: "kata"},
				KataSandboxDevicePlugin: gpuv1.KataDevicePluginSpec{ComponentCommonSpec: gpuv1.ComponentCommonSpec{Enabled: boolTrue}},
			},
			stateName:   "state-kata-device-plugin",
			wantEnabled: true,
		},
		{
			name:           "state-kata-device-plugin disabled when mode kubevirt",
			sandboxEnabled: true,
			spec: gpuv1.ClusterPolicySpec{
				SandboxWorkloads:        gpuv1.SandboxWorkloadsSpec{Enabled: boolTrue, Mode: "kubevirt"},
				KataSandboxDevicePlugin: gpuv1.KataDevicePluginSpec{ComponentCommonSpec: gpuv1.ComponentCommonSpec{Enabled: boolTrue}},
			},
			stateName:   "state-kata-device-plugin",
			wantEnabled: false,
		},
		{
			name:           "state-kata-device-plugin disabled when KataSandboxDevicePlugin.Enabled false",
			sandboxEnabled: true,
			spec: gpuv1.ClusterPolicySpec{
				SandboxWorkloads:        gpuv1.SandboxWorkloadsSpec{Enabled: boolTrue, Mode: "kata"},
				KataSandboxDevicePlugin: gpuv1.KataDevicePluginSpec{ComponentCommonSpec: gpuv1.ComponentCommonSpec{Enabled: boolFalse}},
			},
			stateName:   "state-kata-device-plugin",
			wantEnabled: false,
		},
		{
			name:           "state-kata-device-plugin disabled when sandbox workloads disabled",
			sandboxEnabled: false,
			spec: gpuv1.ClusterPolicySpec{
				SandboxWorkloads:        gpuv1.SandboxWorkloadsSpec{Enabled: boolTrue, Mode: "kata"},
				KataSandboxDevicePlugin: gpuv1.KataDevicePluginSpec{ComponentCommonSpec: gpuv1.ComponentCommonSpec{Enabled: boolTrue}},
			},
			stateName:   "state-kata-device-plugin",
			wantEnabled: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := ClusterPolicyController{
				singleton:      &gpuv1.ClusterPolicy{Spec: tc.spec},
				sandboxEnabled: tc.sandboxEnabled,
			}
			got := n.isStateEnabled(tc.stateName)
			require.Equal(t, tc.wantEnabled, got, "isStateEnabled(%q)", tc.stateName)
		})
	}
}
