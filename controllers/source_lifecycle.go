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
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	nodeCleanupFinalizer = "nvidia.com/gpu-operator-node-cleanup"
	lifecycleRetry       = 5 * time.Second
)

func stackExclusiveKeys(source client.Object) map[string]bool {
	if _, ok := source.(*gpuv1.ClusterPolicy); ok {
		return devicePluginOnlyStateLabelKeys()
	}
	keys := map[string]bool{}
	for key := range gpuClusterStateLabels {
		if key != driverDeployLabelKey {
			keys[key] = true
		}
	}
	return keys
}

// cleanSourceNode removes placement metadata for the given resource and reports
// whether the node changed. Preserve per-node opt-outs for later reinstallation.
// Discovery and independent driver metadata belong to their respective controllers.
func cleanSourceNode(node *corev1.Node, source client.Object, keepDriver bool) bool {
	changed := false
	for key := range stackExclusiveKeys(source) {
		if value, ok := node.Labels[key]; ok && value != "false" {
			delete(node.Labels, key)
			changed = true
		}
	}
	if !keepDriver {
		for _, key := range []string{driverDeployLabelKey, vgpuManagerDeployLabelKey} {
			if value, ok := node.Labels[key]; ok && value != "false" {
				delete(node.Labels, key)
				changed = true
			}
		}
	}
	return changed
}
