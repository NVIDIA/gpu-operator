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
	"context"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

func TestGetOSTag(t *testing.T) {
	tests := []struct {
		description  string
		osRelease    string
		osVersion    string
		expected     string
		expectError  bool
		errorMessage string
	}{
		{
			description: "valid os release & version",
			osRelease:   "rhel",
			osVersion:   "9.4",
			expected:    "rhel9",
			expectError: false,
		},
		{
			description: "valid os release & version - rhel8",
			osRelease:   "rhel",
			osVersion:   "8.10",
			expected:    "rhel8",
			expectError: false,
		},
		{
			description: "valid os release & version - ubuntu",
			osRelease:   "ubuntu",
			osVersion:   "24.04",
			expected:    "ubuntu24.04",
			expectError: false,
		},
		{
			description: "rocky linux",
			osRelease:   "rocky",
			osVersion:   "9.4",
			expected:    "rocky9",
			expectError: false,
		},
		{
			description: "oracle linux",
			osRelease:   "ol",
			osVersion:   "9.4",
			expected:    "ol9",
			expectError: false,
		},
		{
			description: "RHEL 10",
			osRelease:   "rhel",
			osVersion:   "10.1",
			expected:    "rhel10",
			expectError: false,
		},
		{
			description: "talos version with v prefix",
			osRelease:   "talos",
			osVersion:   "v1.12.6",
			expected:    "talosv1.12.6",
			expectError: false,
		},
		{
			description: "archlinux rolling version",
			osRelease:   "archlinux",
			osVersion:   "rolling",
			expected:    "archlinuxrolling",
			expectError: false,
		},
	}

	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			actual, err := getOSTag(test.osRelease, test.osVersion)
			if test.expectError {
				require.Error(t, err)
				require.Equal(t, test.errorMessage, err.Error())
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.expected, actual)
		})
	}
}

func TestGetNodePoolsGroupsNodesByOSTag(t *testing.T) {
	require.NoError(t, corev1.AddToScheme(scheme.Scheme))

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "rhel9.4-node",
				Labels: map[string]string{
					"pool":                        "gold",
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "rhel",
					nfdOSVersionIDLabelKey:        "9.4",
					nfdOSVersionIDMajorLabelKey:   "9",
				},
			}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "rhel9.5-node",
				Labels: map[string]string{
					"pool":                        "gold",
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "rhel",
					nfdOSVersionIDLabelKey:        "9.5",
					nfdOSVersionIDMajorLabelKey:   "9",
				},
			}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "ubuntu-node",
				Labels: map[string]string{
					"pool":                        "gold",
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "ubuntu",
					nfdOSVersionIDLabelKey:        "22.04",
					nfdOSVersionIDMajorLabelKey:   "22",
				},
			}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "other-pool-node",
				Labels: map[string]string{
					"pool":                        "silver",
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "ubuntu",
					nfdOSVersionIDLabelKey:        "20.04",
					nfdOSVersionIDMajorLabelKey:   "20",
				},
			}},
		).
		Build()
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "driver-a"},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			NodeSelector: map[string]string{"pool": "gold"},
		},
	}

	nodePools, err := getNodePools(context.Background(), k8sClient, driver, false)

	require.NoError(t, err)
	require.Len(t, nodePools, 2)

	poolsByName := nodePoolsByName(nodePools)
	require.Contains(t, poolsByName, "rhel9")
	require.Equal(t, "rhel", poolsByName["rhel9"].osRelease)
	require.Equal(t, "gold", poolsByName["rhel9"].nodeSelector["pool"])
	require.Equal(t, "driver-a", poolsByName["rhel9"].nodeSelector[consts.NVIDIADriverOwnerLabel])
	require.Equal(t, "", poolsByName["rhel9"].nodeSelector[nfdOSVersionIDLabelKey])
	require.Equal(t, "9", poolsByName["rhel9"].nodeSelector[nfdOSVersionIDMajorLabelKey])

	require.Contains(t, poolsByName, "ubuntu22.04")
	require.Equal(t, "ubuntu", poolsByName["ubuntu22.04"].osRelease)
	require.Equal(t, "22.04", poolsByName["ubuntu22.04"].osVersion)
	require.Equal(t, "22.04", poolsByName["ubuntu22.04"].nodeSelector[nfdOSVersionIDLabelKey])
	require.Equal(t, "", poolsByName["ubuntu22.04"].nodeSelector[nfdOSVersionIDMajorLabelKey])
}

func TestGetNodePoolsReturnsStableOrder(t *testing.T) {
	require.NoError(t, corev1.AddToScheme(scheme.Scheme))

	labels := func(osID, osVersion string) map[string]string {
		return map[string]string{
			consts.GPUPresentLabel:        "true",
			consts.NVIDIADriverOwnerLabel: "driver-a",
			nfdOSReleaseIDLabelKey:        osID,
			nfdOSVersionIDLabelKey:        osVersion,
			nfdOSVersionIDMajorLabelKey:   osVersion[:2],
		}
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ubuntu", Labels: labels("ubuntu", "22.04")}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "rhel", Labels: labels("rhel", "9.4")}},
		).
		Build()
	driver := &nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "driver-a"}}

	nodePools, err := getNodePools(context.Background(), k8sClient, driver, false)

	require.NoError(t, err)
	require.Equal(t, []string{"rhel9", "ubuntu22.04"}, []string{nodePools[0].name, nodePools[1].name})
}

func TestSortedNodePoolsSortsMapEntriesByName(t *testing.T) {
	nodePools := map[string]nodePool{
		"ubuntu22.04": {name: "ubuntu22.04"},
		"rhel9":       {name: "rhel9"},
	}

	sorted := sortedNodePools(nodePools)

	require.Equal(t, []string{"rhel9", "ubuntu22.04"}, []string{sorted[0].name, sorted[1].name})
}

func TestGetNodePoolsSkipsNodesMissingNFDOSLabels(t *testing.T) {
	require.NoError(t, corev1.AddToScheme(scheme.Scheme))

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "missing-os-release",
				Labels: map[string]string{
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSVersionIDLabelKey:        "9.4",
				},
			}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "missing-os-version",
				Labels: map[string]string{
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "rhel",
				},
			}},
		).
		Build()
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "driver-a"},
	}

	nodePools, err := getNodePools(context.Background(), k8sClient, driver, false)

	require.NoError(t, err)
	require.Empty(t, nodePools)
}

func TestGetNodePoolsPartitionsPrecompiledNodesByKernel(t *testing.T) {
	require.NoError(t, corev1.AddToScheme(scheme.Scheme))

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "kernel-node",
				Labels: map[string]string{
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "ubuntu",
					nfdOSVersionIDLabelKey:        "22.04",
					nfdOSVersionIDMajorLabelKey:   "22",
					nfdKernelLabelKey:             "5.15.0-70-generic_x86_64",
				},
			}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "missing-kernel-node",
				Labels: map[string]string{
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "ubuntu",
					nfdOSVersionIDLabelKey:        "22.04",
					nfdOSVersionIDMajorLabelKey:   "22",
				},
			}},
		).
		Build()
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "driver-a"},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			UsePrecompiled: new(true),
		},
	}

	nodePools, err := getNodePools(context.Background(), k8sClient, driver, false)

	require.NoError(t, err)
	require.Len(t, nodePools, 1)
	require.Equal(t, "ubuntu22.04-5.15.0-70-generic", nodePools[0].name)
	require.Equal(t, "5.15.0-70-generic_x86_64", nodePools[0].kernel)
	require.Equal(t, "5.15.0-70-generic_x86_64", nodePools[0].nodeSelector[nfdKernelLabelKey])
}

func TestGetNodePoolsPartitionsOpenShiftNodesByRHCOSVersion(t *testing.T) {
	require.NoError(t, corev1.AddToScheme(scheme.Scheme))

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "rhcos-node",
				Labels: map[string]string{
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "rhcos",
					nfdOSVersionIDLabelKey:        "4.14",
					nfdOSVersionIDMajorLabelKey:   "4",
					nfdOSTreeVersionLabelKey:      "414.92.202309282257",
				},
			}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "missing-rhcos-node",
				Labels: map[string]string{
					consts.GPUPresentLabel:        "true",
					consts.NVIDIADriverOwnerLabel: "driver-a",
					nfdOSReleaseIDLabelKey:        "rhcos",
					nfdOSVersionIDLabelKey:        "4.14",
					nfdOSVersionIDMajorLabelKey:   "4",
				},
			}},
		).
		Build()
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "driver-a"},
	}

	nodePools, err := getNodePools(context.Background(), k8sClient, driver, true)

	require.NoError(t, err)
	require.Len(t, nodePools, 1)
	require.Equal(t, "414.92.202309282257", nodePools[0].name)
	require.Equal(t, "414.92.202309282257", nodePools[0].rhcosVersion)
	require.Equal(t, "414.92.202309282257", nodePools[0].nodeSelector[nfdOSTreeVersionLabelKey])
}

func nodePoolsByName(nodePools []nodePool) map[string]nodePool {
	poolsByName := make(map[string]nodePool, len(nodePools))
	for _, pool := range nodePools {
		poolsByName[pool.name] = pool
	}
	return poolsByName
}

// TestDriverNodeLabelKeysCoverNodePools fails when getNodePools reads a Node
// label that is not in DriverNodeLabelKeys. The NVIDIADriver controller ignores
// changes to labels that are not in that list. Every node pool selector key must
// be in the list, and changing or removing any other label on the test node must
// not change the node pools. The test finds a new label read only when the test
// node has that label, so otherNodeLabels has labels that GPU nodes usually have.
func TestDriverNodeLabelKeysCoverNodePools(t *testing.T) {
	gpuNodeLabels := map[string]string{
		"pool":                        "gold",
		consts.GPUPresentLabel:        "true",
		consts.NVIDIADriverOwnerLabel: "driver-a",
		nfdKernelLabelKey:             "5.14.0-427.el9.x86_64",
		nfdOSTreeVersionLabelKey:      "418.94.202501221327-0",
	}
	otherNodeLabels := map[string]string{
		"kubernetes.io/arch":                                            "amd64",
		"kubernetes.io/hostname":                                        "gpu-node",
		"kubernetes.io/os":                                              "linux",
		"node.kubernetes.io/instance-type":                              "p5.48xlarge",
		"feature.node.kubernetes.io/pci-10de.present":                   "true",
		"feature.node.kubernetes.io/kernel-version.major":               "5",
		"feature.node.kubernetes.io/kernel-version.minor":               "14",
		"feature.node.kubernetes.io/system-os_release.VERSION_ID.minor": "4",
		"nvidia.com/gpu.product":                                        "NVIDIA-H100-80GB-HBM3",
		"nvidia.com/cuda.driver.major":                                  "570",
	}
	tests := map[string]struct {
		osRelease   string
		osVersion   string
		osMajor     string
		precompiled bool
		openshift   bool
	}{
		"OS version pool": {
			osRelease: "ubuntu", osVersion: "22.04", osMajor: "22",
			precompiled: false, openshift: false,
		},
		"OS major version pool": {
			osRelease: "rhel", osVersion: "9.4", osMajor: "9",
			precompiled: false, openshift: false,
		},
		"precompiled kernel pool": {
			osRelease: "ubuntu", osVersion: "22.04", osMajor: "22",
			precompiled: true, openshift: false,
		},
		"OpenShift RHCOS pool": {
			osRelease: "rhcos", osVersion: "4.18", osMajor: "4",
			precompiled: false, openshift: true,
		},
	}

	knownKeys := map[string]bool{}
	for _, key := range DriverNodeLabelKeys() {
		knownKeys[key] = true
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			labels := map[string]string{
				nfdOSReleaseIDLabelKey:      tc.osRelease,
				nfdOSVersionIDLabelKey:      tc.osVersion,
				nfdOSVersionIDMajorLabelKey: tc.osMajor,
			}
			maps.Copy(labels, gpuNodeLabels)
			maps.Copy(labels, otherNodeLabels)
			driver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "driver-a"},
				Spec: nvidiav1alpha1.NVIDIADriverSpec{
					NodeSelector:   map[string]string{"pool": "gold"},
					UsePrecompiled: &tc.precompiled,
				},
			}

			nodePools := nodePoolsForLabels(t, labels, driver, tc.openshift)
			require.Len(t, nodePools, 1)
			for key := range nodePools[0].nodeSelector {
				if _, fromDriverSpec := driver.Spec.NodeSelector[key]; fromDriverSpec {
					continue
				}
				require.Truef(t, knownKeys[key], "node pool selector key %q is not in DriverNodeLabelKeys", key)
			}

			for key := range labels {
				if _, fromDriverSpec := driver.Spec.NodeSelector[key]; knownKeys[key] || fromDriverSpec {
					continue
				}
				changed := maps.Clone(labels)
				changed[key] = labels[key] + "-changed"
				require.Equalf(t, nodePools, nodePoolsForLabels(t, changed, driver, tc.openshift),
					"changing label %q changed the node pools, so it must be in DriverNodeLabelKeys", key)
				delete(changed, key)
				require.Equalf(t, nodePools, nodePoolsForLabels(t, changed, driver, tc.openshift),
					"removing label %q changed the node pools, so it must be in DriverNodeLabelKeys", key)
			}
		})
	}
}

// nodePoolsForLabels returns the node pools of the NVIDIADriver for one Node with the labels.
func nodePoolsForLabels(t *testing.T, labels map[string]string, driver *nvidiav1alpha1.NVIDIADriver, openshift bool) []nodePool {
	t.Helper()
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: labels}}).
		Build()
	nodePools, err := getNodePools(context.Background(), k8sClient, driver, openshift)
	require.NoError(t, err)
	return nodePools
}

func TestGetNodePoolsPrecompiledImageDigest(t *testing.T) {
	require.NoError(t, corev1.AddToScheme(scheme.Scheme))

	const digest = "sha256:10d1df8034373061366d4fb17b364b3b28d766b54d5a0b700c1a5a75378cf125"
	node := func(name, kernel string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				consts.GPUPresentLabel:        "true",
				consts.NVIDIADriverOwnerLabel: "driver-a",
				nfdOSReleaseIDLabelKey:        "ubuntu",
				nfdOSVersionIDLabelKey:        "22.04",
				nfdOSVersionIDMajorLabelKey:   "22",
				nfdKernelLabelKey:             kernel,
			},
		}}
	}
	singleKernel := []client.Object{
		node("node-a", "5.15.0-70-generic"),
		node("node-b", "5.15.0-70-generic"),
	}
	multiKernel := []client.Object{
		node("node-a", "5.15.0-70-generic"),
		node("node-b", "5.15.0-91-generic"),
	}

	testCases := map[string]struct {
		spec          nvidiav1alpha1.NVIDIADriverSpec
		nodes         []client.Object
		expectedPools int
		errorExpected bool
	}{
		"digest in image with a single kernel": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Image: "nvcr.io/nvidia/driver@" + digest},
			nodes:         singleKernel,
			expectedPools: 1,
		},
		"digest in tagged image with a single kernel": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Image: "nvcr.io/nvidia/driver:580@" + digest},
			nodes:         singleKernel,
			expectedPools: 1,
		},
		"digest in version with a single kernel": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Repository: "nvcr.io/nvidia", Image: "driver", Version: digest},
			nodes:         singleKernel,
			expectedPools: 1,
		},
		"digest in tagged version with a single kernel": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Repository: "nvcr.io/nvidia", Image: "driver", Version: "580@" + digest},
			nodes:         singleKernel,
			expectedPools: 1,
		},
		"digest in image with multiple kernels": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Image: "nvcr.io/nvidia/driver@" + digest},
			nodes:         multiKernel,
			errorExpected: true,
		},
		"digest in tagged image with multiple kernels": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Image: "nvcr.io/nvidia/driver:580@" + digest},
			nodes:         multiKernel,
			errorExpected: true,
		},
		"digest in version with multiple kernels": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Repository: "nvcr.io/nvidia", Image: "driver", Version: digest},
			nodes:         multiKernel,
			errorExpected: true,
		},
		"digest in tagged version with multiple kernels": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Repository: "nvcr.io/nvidia", Image: "driver", Version: "580@" + digest},
			nodes:         multiKernel,
			errorExpected: true,
		},
		"default CR and digest in version": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{Default: true, UsePrecompiled: new(true), Repository: "nvcr.io/nvidia", Image: "driver", Version: digest},
			nodes:         singleKernel,
			errorExpected: true,
		},
		"tag with sha256 in the image name with multiple kernels": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Image: "nvcr.io/acme/driver-sha256:580"},
			nodes:         multiKernel,
			expectedPools: 2,
		},
		"tag with multiple kernels": {
			spec:          nvidiav1alpha1.NVIDIADriverSpec{UsePrecompiled: new(true), Repository: "nvcr.io/nvidia", Image: "driver", Version: "580"},
			nodes:         multiKernel,
			expectedPools: 2,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tc.nodes...).Build()
			nvd := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "driver-a"},
				Spec:       tc.spec,
			}

			nodePools, err := getNodePools(context.Background(), k8sClient, nvd, false)

			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, nodePools, tc.expectedPools)
		})
	}
}

func TestGetNodePoolsDriverDeployLabels(t *testing.T) {
	baseLabels := map[string]string{
		consts.GPUPresentLabel:        "true",
		consts.NVIDIADriverOwnerLabel: "driver-a",
		nfdOSReleaseIDLabelKey:        "ubuntu",
		nfdOSVersionIDLabelKey:        "24.04",
	}

	makeNode := func(name string, extra map[string]string) *corev1.Node {
		lbls := maps.Clone(baseLabels)
		maps.Copy(lbls, extra)
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: lbls,
			},
		}
	}

	testCases := map[string]struct {
		driverType    nvidiav1alpha1.DriverType
		nodes         []client.Object
		expectedPools int
	}{
		"pre-installed node produces no pool": {
			nodes: []client.Object{
				makeNode("node-pre", map[string]string{driverDeployLabelKey: "pre-installed"}),
			},
			expectedPools: 0,
		},
		"false deploy label produces no pool": {
			nodes: []client.Object{
				makeNode("node-false", map[string]string{driverDeployLabelKey: "false"}),
			},
			expectedPools: 0,
		},
		"true deploy label produces pool": {
			nodes: []client.Object{
				makeNode("node-true", map[string]string{driverDeployLabelKey: "true"}),
			},
			expectedPools: 1,
		},
		"paused-for-driver-upgrade preserves pool": {
			nodes: []client.Object{
				makeNode("node-paused", map[string]string{driverDeployLabelKey: "paused-for-driver-upgrade"}),
			},
			expectedPools: 1,
		},
		"mixed pre-installed and true keeps pool": {
			nodes: []client.Object{
				makeNode("node-pre", map[string]string{driverDeployLabelKey: "pre-installed"}),
				makeNode("node-true", map[string]string{driverDeployLabelKey: "true"}),
			},
			expectedPools: 1,
		},
		"vgpu-host-manager checks vgpu-manager deploy label": {
			driverType: nvidiav1alpha1.VGPUHostManager,
			nodes: []client.Object{
				makeNode("node-vgpu-pre", map[string]string{vgpuManagerDeployLabelKey: "pre-installed"}),
			},
			expectedPools: 0,
		},
		"vgpu-host-manager paused preserves pool": {
			driverType: nvidiav1alpha1.VGPUHostManager,
			nodes: []client.Object{
				makeNode("node-vgpu-paused", map[string]string{vgpuManagerDeployLabelKey: "paused-for-driver-upgrade"}),
			},
			expectedPools: 1,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tc.nodes...).Build()
			nvd := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "driver-a"},
				Spec: nvidiav1alpha1.NVIDIADriverSpec{
					DriverType: tc.driverType,
				},
			}

			nodePools, err := getNodePools(context.Background(), k8sClient, nvd, false)
			require.NoError(t, err)
			require.Len(t, nodePools, tc.expectedPools)
		})
	}
}
