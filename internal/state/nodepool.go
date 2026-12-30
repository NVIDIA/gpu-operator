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
	"fmt"
	"maps"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

const (
	nfdKernelLabelKey        = "feature.node.kubernetes.io/kernel-version.full"
	nfdOSTreeVersionLabelKey = "feature.node.kubernetes.io/system-os_release.OSTREE_VERSION"
)

// DriverNodeLabelKeys returns the Node labels that NVIDIADriver reconciliation
// reads, other than the NVIDIADriver node selector keys. The NVIDIADriver
// controller ignores changes to all other Node labels. A Node label that
// getNodePools or the driver DaemonSet nodeSelector reads must be in this list,
// or changes to that label do not trigger reconciliation.
const (
	driverDeployLabelKey          = "nvidia.com/gpu.deploy.driver"
	vgpuManagerDeployLabelKey     = "nvidia.com/gpu.deploy.vgpu-manager"
	driverDeployPreInstalledValue = "pre-installed"
	driverDeployDisabledValue     = "false"
)

func driverDeployLabelKeyForCR(cr *nvidiav1alpha1.NVIDIADriver) string {
	if cr.Spec.DriverType == nvidiav1alpha1.VGPUHostManager {
		return vgpuManagerDeployLabelKey
	}
	return driverDeployLabelKey
}

// nodeWantsOperatorDriver reports whether node wants an operator-managed driver
// DaemonSet for cr. Nodes labelled "pre-installed" or "false" do not want an
// operator-managed driver; nodes labelled "true", "paused-for-driver-upgrade",
// or other non-disabled values (or without the label) are included so active
// upgrades and unlabelled nodes are not disrupted.
func nodeWantsOperatorDriver(node corev1.Node, cr *nvidiav1alpha1.NVIDIADriver) bool {
	val, ok := node.Labels[driverDeployLabelKeyForCR(cr)]
	if !ok {
		return true
	}
	return val != driverDeployPreInstalledValue && val != driverDeployDisabledValue
}

func DriverNodeLabelKeys() []string {
	return []string{
		consts.GPUPresentLabel,
		consts.NVIDIADriverOwnerLabel,
		// Set in the driver DaemonSet nodeSelector (manifests/state-driver/0500_daemonset.yaml).
		driverDeployLabelKey,
		vgpuManagerDeployLabelKey,
		nfdOSReleaseIDLabelKey,
		nfdOSVersionIDLabelKey,
		nfdOSVersionIDMajorLabelKey,
		nfdKernelLabelKey,
		nfdOSTreeVersionLabelKey,
	}
}

// TODO: move this code to it's own module?
type nodePool struct {
	name         string
	osRelease    string
	osVersion    string
	osTag        string
	rhcosVersion string
	kernel       string
	nodeSelector map[string]string
}

// AssignedNodeSelector returns the label selector for GPU nodes assigned to the given NVIDIADriver.
// The required labels are applied last so cr.Spec.NodeSelector cannot override them.
func AssignedNodeSelector(cr *nvidiav1alpha1.NVIDIADriver) map[string]string {
	nodeSelector := map[string]string{}
	maps.Copy(nodeSelector, cr.Spec.NodeSelector)
	nodeSelector[consts.GPUPresentLabel] = "true"
	nodeSelector[consts.NVIDIADriverOwnerLabel] = cr.Name
	return nodeSelector
}

// getNodePools partitions nodes into one or more node pools. The list of nodes to partition
// is defined by the labelSelector provided as input.
//
// Nodes can be partitioned in the following ways:
//  1. When precompiled drivers are enabled, we create one node pool per osVersion-kernelVersion pair.
//  2. When running on OpenShift and precompiled is disabled, we create one node pool per rhcosVersion.
//  3. Otherwise, we create one node pool per osVersion.
//
// Each nodePool object contains information needed to identify the corresonding node pool.
// Most importantly, it contains a nodeSelector used to identify the node pool.
//
// A Node label read here must be in DriverNodeLabelKeys, or changes to that
// label do not trigger NVIDIADriver reconciliation.
func getNodePools(ctx context.Context, k8sClient client.Client, cr *nvidiav1alpha1.NVIDIADriver, openshift bool) ([]nodePool, error) {
	nodePoolMap := make(map[string]nodePool)

	logger := log.FromContext(ctx)

	nodeSelector := AssignedNodeSelector(cr)

	nodeList := &corev1.NodeList{}
	err := k8sClient.List(ctx, nodeList, client.MatchingLabels(nodeSelector))
	if err != nil {
		logger.Error(err, "failed to list nodes")
		return nil, err
	}

	for _, node := range nodeList.Items {
		if !nodeWantsOperatorDriver(node, cr) {
			continue
		}
		nodeLabels := node.GetLabels()

		nodePool := nodePool{}
		nodePool.nodeSelector = make(map[string]string)
		maps.Copy(nodePool.nodeSelector, nodeSelector)

		osID, ok := nodeLabels[nfdOSReleaseIDLabelKey]
		if !ok {
			logger.Info("WARNING: Could not find NFD label for node. Is NFD installed?", "Node", node.Name, "Label", nfdOSReleaseIDLabelKey)
			continue
		}
		nodePool.nodeSelector[nfdOSReleaseIDLabelKey] = osID
		nodePool.osRelease = osID

		osVersion, ok := nodeLabels[nfdOSVersionIDLabelKey]
		if !ok {
			logger.Info("WARNING: Could not find NFD label for node. Is NFD installed?", "Node", node.Name, "Label", nfdOSVersionIDLabelKey)
			continue
		}
		nodePool.osVersion = osVersion

		osTag, err := getOSTag(osID, osVersion)
		if err != nil {
			return nil, fmt.Errorf("failed to get OS info for node %s: %w", node.Name, err)
		}
		nodePool.osTag = osTag
		nodePool.name = osTag

		// For certain distros, we omit the minor version from the os tag.
		// In such cases, we ensure the nodeSelector for the node pool targets
		// all nodes with the same major version.
		if !strings.HasSuffix(osTag, osVersion) {
			osMajor, ok := nodeLabels[nfdOSVersionIDMajorLabelKey]
			if !ok {
				logger.Info("WARNING: Could not find NFD label for node. Is NFD installed?", "Node", node.Name, "Label", nfdOSVersionIDMajorLabelKey)
				continue
			}
			nodePool.nodeSelector[nfdOSVersionIDMajorLabelKey] = osMajor
		} else {
			nodePool.nodeSelector[nfdOSVersionIDLabelKey] = osVersion
		}

		if cr.Spec.UsePrecompiledDrivers() {
			kernelVersion, ok := nodeLabels[nfdKernelLabelKey]
			if !ok {
				logger.Info("WARNING: Could not find NFD labels for node. Is NFD installed?", "Node", node.Name)
				continue
			}
			nodePool.nodeSelector[nfdKernelLabelKey] = kernelVersion
			nodePool.kernel = kernelVersion
			nodePool.name = fmt.Sprintf("%s-%s", nodePool.name, getSanitizedKernelVersion(kernelVersion))
		}

		if !cr.Spec.UsePrecompiledDrivers() && openshift {
			rhcosVersion, ok := nodeLabels[nfdOSTreeVersionLabelKey]
			if !ok {
				logger.Info("WARNING: Could not find NFD labels for node. Is NFD installed?", "Node", node.Name)
				continue
			}
			nodePool.nodeSelector[nfdOSTreeVersionLabelKey] = rhcosVersion
			nodePool.rhcosVersion = rhcosVersion
			nodePool.name = rhcosVersion
		}

		if _, exists := nodePoolMap[nodePool.name]; !exists {
			logger.Info("Detected new node pool", "NodePool", nodePool)
			nodePoolMap[nodePool.name] = nodePool
		}
	}

	// A digest pins a single precompiled image, which is built for exactly one OS and kernel, so it cannot
	// serve more than one node pool; don't allow digest pinning of precompiled images in a default CR
	if cr.Spec.UsePrecompiledDrivers() && cr.Spec.HasImageDigest() && (len(nodePoolMap) > 1 || cr.IsDefault()) {
		return nil, fmt.Errorf("specifying an image digest with precompiled drivers is unsupported as "+
			"NVIDIADriver %s is a Default CR or selects nodes with more than one OS/kernel combination", cr.Name)
	}

	return sortedNodePools(nodePoolMap), nil
}

func sortedNodePools(nodePoolMap map[string]nodePool) []nodePool {
	var nodePools []nodePool
	for _, nodePool := range nodePoolMap {
		nodePools = append(nodePools, nodePool)
	}
	sort.Slice(nodePools, func(i, j int) bool {
		return nodePools[i].name < nodePools[j].name
	})
	return nodePools
}

func getOSTag(osRelease, osVersion string) (string, error) {
	var osTagSuffix string
	// If the OS is RockyLinux, Oracle Linux or RHEL, we will omit the minor version when constructing the os image tag
	switch osRelease {
	case "ol", "rocky", "rhel":
		osTagSuffix = strings.Split(osVersion, ".")[0]
	default:
		osTagSuffix = osVersion
	}
	return fmt.Sprintf("%s%s", osRelease, osTagSuffix), nil
}
