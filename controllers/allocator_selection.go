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
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpu "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
)

const devicePluginDeployLabelKey = "nvidia.com/gpu.deploy.device-plugin"

func annotationChanged(a, b client.Object, key string) bool {
	av, ap := a.GetAnnotations()[key]
	bv, bp := b.GetAnnotations()[key]
	return av != bv || ap != bp
}

func allocationEligibility(cp *gpuv1.ClusterPolicy, gc *gpu.GPUCluster) (bool, bool) {
	devicePluginEligible := cp != nil && cp.DeletionTimestamp.IsZero()
	draSourceEligible := gc != nil && gc.DeletionTimestamp.IsZero()
	if clusterPolicyCreatedAfterGPUCluster(cp, gc) {
		return false, draSourceEligible
	}

	draEligible := draSourceEligible && validateDRAPrerequisites(cp, gc) == nil
	return devicePluginEligible, draEligible
}

// desiredStackForNode uses source presence to resolve the node's requested stack.
// Placement checks eligibility separately so a request can wait for its stack.
func desiredStackForNode(node *corev1.Node, cpPresent, gcPresent bool, defaultStack string) (string, error) {
	mode, explicit := node.Labels[allocator.ModeLabel]
	record, present := node.Annotations[allocator.SelectionAnnotation]
	if present && record == "" && !explicit {
		return "", fmt.Errorf("empty allocator selection annotation")
	}
	return allocator.Select(mode, explicit, record, cpPresent, gcPresent, defaultStack)
}

// reconcileNodeAllocator reconciles the node's allocator annotation and placement labels.
func (nlc *nodeLabelingController) reconcileNodeAllocator(ctx context.Context, node *corev1.Node) (bool, error) {
	// Reserve even when discovery or customer mode changes during teardown.
	if nodeReservedForTeardown(node, nlc.clusterPolicy, nlc.gpuCluster) {
		return false, nil
	}
	if hasOperandsDisabled(node.Labels) {
		// Forget the allocator without selecting a replacement during maintenance.
		_, recorded := node.Annotations[allocator.SelectionAnnotation]
		labelsChanged := nlc.reconcileDisabledNodeLabels(ctx, node)
		delete(node.Annotations, allocator.SelectionAnnotation)
		return recorded || labelsChanged, nil
	}
	if !hasCommonGPULabel(node.Labels) {
		return removeAllGPUStateLabels(node.Labels), nil
	}

	cpPresent := nlc.clusterPolicy != nil && nlc.clusterPolicy.DeletionTimestamp.IsZero()
	gcPresent := nlc.gpuCluster != nil && nlc.gpuCluster.DeletionTimestamp.IsZero()
	stack, selectionErr := desiredStackForNode(node, cpPresent, gcPresent, nlc.defaultStack)
	previousLabels := maps.Clone(node.Labels)
	previousAnnotations := maps.Clone(node.Annotations)

	// A disappeared source cannot keep its automatic selection on this node.
	record := node.Annotations[allocator.SelectionAnnotation]
	if (record == allocator.DP && !cpPresent) || (record == allocator.DRA && !gcPresent) {
		delete(node.Annotations, allocator.SelectionAnnotation)
	}

	if selectionErr != nil {
		nlc.withdrawPlacement(ctx, node, "")
	} else {
		nlc.reconcileAllocatorPlacement(ctx, node, stack)
	}

	changed := !maps.Equal(previousLabels, node.Labels) || !maps.Equal(previousAnnotations, node.Annotations)
	return changed, selectionErr
}

// Clean up the existing placement without selecting an allocator for re-enable.
func (nlc *nodeLabelingController) reconcileDisabledNodeLabels(ctx context.Context, node *corev1.Node) bool {
	if !hasCommonGPULabel(node.Labels) {
		return removeAllGPUStateLabels(node.Labels)
	}
	if nlc.useClusterPolicyCleanup(node) {
		return nlc.updateGPUStateLabels(ctx, node.Labels, node.Name, allocator.DP)
	}
	if nlc.gpuCluster != nil {
		return nlc.removeDisabledGPUClusterOperands(ctx, node)
	}
	return false
}

// useClusterPolicyCleanup reports whether ClusterPolicy should clean up a node
// with operands disabled. When both ClusterPolicy and GPUCluster exist, the node
// must have device-plugin metadata and no DRA metadata to use this path.
func (nlc *nodeLabelingController) useClusterPolicyCleanup(node *corev1.Node) bool {
	if nlc.clusterPolicy == nil {
		return false
	}
	if nlc.gpuCluster == nil {
		return true
	}

	// During coexistence, DRA cleanup takes precedence while the node still
	// has DRA metadata because the kubelet may need to unprepare claims.
	return hasStackMetadata(node, allocator.DP) && !hasStackMetadata(node, allocator.DRA)
}

// removeDisabledGPUClusterOperands keeps the driver while the DRA plugin
// needs it to unprepare claims. GPUCluster cannot restore the vGPU manager
// gate on re-enable, so we leave it in place.
func (nlc *nodeLabelingController) removeDisabledGPUClusterOperands(ctx context.Context, node *corev1.Node) bool {
	labels := node.Labels
	previous := maps.Clone(labels)
	waitingForClaims := nlc.withdrawPlacement(ctx, node, "")
	// Allocator switches preserve external clients. Disabling operands stops them.
	delete(labels, gpuClientDeployLabelKey)
	if !waitingForClaims {
		delete(labels, driverDeployLabelKey)
	}
	return !maps.Equal(previous, labels)
}

func (nlc *nodeLabelingController) reconcileAllocatorPlacement(ctx context.Context, node *corev1.Node, stack string) {
	dpEligible, draEligible := allocationEligibility(nlc.clusterPolicy, nlc.gpuCluster)
	labels := node.Labels

	// Pause DRA handoffs without blocking the independently managed driver.
	if stack == allocator.DRA && nlc.gpuCluster != nil && draNonRootConflict(nlc.gpuCluster) {
		if draEligible && labels[driverDeployLabelKey] == "" {
			labels[driverDeployLabelKey] = gpuClusterStateLabels[driverDeployLabelKey]
		}
		return
	}

	eligible := (stack == allocator.DP && dpEligible) || (stack == allocator.DRA && draEligible)
	if !eligible {
		nlc.withdrawPlacement(ctx, node, stack)
		if stack != "" {
			nlc.logger.Info("Waiting to deploy desired GPU stack on node", "node", node.Name, "stack", stack)
		}
		return
	}

	// On a DRA-to-device-plugin switch, keep the DRA kubelet plugin running
	// while kubelet needs it to unprepare claims. After removing its deploy label,
	// wait for the plugin Pod to disappear before enabling device-plugin placement.
	if stack == allocator.DP && nlc.draPlacementPending(ctx, node) {
		waitingForClaims := nlc.withdrawPlacement(ctx, node, stack)
		nlc.draPluginRemovalDeferred = true
		if waitingForClaims {
			nlc.logger.Info("Waiting for DRA claim cleanup before enabling device-plugin placement", "node", node.Name)
		} else {
			nlc.logger.Info("Waiting to confirm the DRA kubelet plugin has exited before enabling device-plugin placement", "node", node.Name)
		}
		return
	}

	metav1.SetMetaDataAnnotation(&node.ObjectMeta, allocator.SelectionAnnotation, stack)
	nlc.updateGPUStateLabels(ctx, labels, node.Name, stack)
}

// withdrawPlacement removes allocator placement and reports whether this node
// still needs the DRA plugin for claim cleanup.
func (nlc *nodeLabelingController) withdrawPlacement(ctx context.Context, node *corev1.Node, requestedStack string) bool {
	labels := node.Labels
	// Driver and external client lifecycles are independent of allocator placement.
	retained := map[string]string{}
	for _, key := range []string{driverDeployLabelKey, vgpuManagerDeployLabelKey, gpuClientDeployLabelKey} {
		if value, ok := labels[key]; ok {
			retained[key] = value
		}
	}
	// Keep component opt-outs so waiting for the requested stack cannot re-enable them.
	if requestedStack != "" {
		for key := range stackExclusiveKeys(requestedStack) {
			if labels[key] == "false" {
				retained[key] = "false"
			}
		}
	}

	plugin := labels[draDriverDeployLabelKey]
	configManager, configManagerSet := labels[draConfigManagerDeployLabelKey]
	removeAllGPUStateLabels(labels)
	maps.Copy(labels, retained)
	if plugin != "" && nlc.nodeHasDRAClaimPods(ctx, node.Name) {
		retainDRAPluginLabels(labels, plugin, configManager, configManagerSet)
		nlc.draPluginRemovalDeferred = true
		return true
	}
	return false
}

// If the DRA kubelet plugin Pod restarts during claim cleanup, its gpu-config
// init container may wait for the config manager's decision for the current
// driver load. Removing the manager's deploy label could leave the plugin
// stuck in init, unable to unprepare claims. Keep the label as is, including
// an empty value or an explicit opt-out.
func retainDRAPluginLabels(labels map[string]string, plugin, configManager string, configManagerSet bool) {
	labels[draDriverDeployLabelKey] = plugin
	if configManagerSet {
		labels[draConfigManagerDeployLabelKey] = configManager
	}
}

// stackPlacementBlocker counts nodes preventing initialization and describes one of them.
func stackPlacementBlocker(ctx context.Context, c client.Client, source client.Object, defaultStack string) (string, error) {
	cp, gc, err := resolveActiveConfig(ctx, c)
	if err != nil {
		return "", err
	}

	stack := stackForSource(source)
	dpEligible, draEligible := allocationEligibility(cp, gc)
	stackEligible := (stack == allocator.DP && dpEligible) || (stack == allocator.DRA && draEligible)
	if !stackEligible {
		return fmt.Sprintf("Waiting for %s to be eligible for placement", stack), nil
	}

	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return "", err
	}
	cpPresent := cp != nil && cp.DeletionTimestamp.IsZero()
	gcPresent := gc != nil && gc.DeletionTimestamp.IsZero()

	blockedCount := 0
	var exampleNode, exampleMessage string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		expectsPlacement := hasGPULabels(node.Labels) && !nodeReservedForTeardown(node, cp, gc)
		if expectsPlacement {
			desired, err := desiredStackForNode(node, cpPresent, gcPresent, defaultStack)
			expectsPlacement = err == nil && desired == stack
		}

		message := nodePlacementBlocker(node, stack, cp, expectsPlacement)
		if message == "" {
			continue
		}
		blockedCount++
		// Use the same example regardless of informer list order.
		if blockedCount == 1 || node.Name < exampleNode {
			exampleNode, exampleMessage = node.Name, message
		}
	}
	if blockedCount > 1 {
		return fmt.Sprintf("%d nodes are waiting for placement. %s", blockedCount, exampleMessage), nil
	}
	return exampleMessage, nil
}

func nodePlacementBlocker(node *corev1.Node, stack string, cp *gpuv1.ClusterPolicy, expectsPlacement bool) string {
	if hasOperandsDisabled(node.Labels) {
		if _, recorded := node.Annotations[allocator.SelectionAnnotation]; recorded {
			return fmt.Sprintf("Node %s is waiting for its allocator selection to be cleared", node.Name)
		}
		// Disabled nodes need no assignment. Still check for conflicting placement.
		if hasDeployLabelAllowingPlacement(node, allocator.DP) && hasDeployLabelAllowingPlacement(node, allocator.DRA) {
			return fmt.Sprintf("Node %s still has deploy labels for both allocators", node.Name)
		}
		return ""
	}
	if !expectsPlacement {
		// Only stale deploy labels can place this stack's operands here.
		if hasDeployLabelAllowingPlacement(node, stack) {
			return fmt.Sprintf("Node %s still has deploy labels that allow %s placement", node.Name, stack)
		}
		return ""
	}
	if node.Annotations[allocator.SelectionAnnotation] != stack {
		return fmt.Sprintf("Node %s is waiting for its %s selection to be recorded", node.Name, stack)
	}
	if blocker := placementLabelBlocker(node, stack, cp); blocker != "" {
		return fmt.Sprintf("Node %s: %s", node.Name, blocker)
	}
	return ""
}

func placementLabelBlocker(node *corev1.Node, stack string, cp *gpuv1.ClusterPolicy) string {
	if !hasCommonGPULabel(node.Labels) {
		return "waiting for the GPU discovery label " + commonGPULabelKey
	}

	otherStack := allocator.DP
	if stack == allocator.DP {
		otherStack = allocator.DRA
	}
	// Driver-manager can stamp an empty value for an operand that was absent
	// when it paused the node. Such labels cannot place the other stack.
	for _, key := range slices.Sorted(maps.Keys(stackExclusiveKeys(otherStack))) {
		if node.Labels[key] != "" {
			return "waiting for removal of " + key
		}
	}

	deployLabels := gpuClusterStateLabels
	if stack == allocator.DP {
		sandbox := &cp.Spec.SandboxWorkloads
		config, _ := getWorkloadConfig(node.Labels, sandbox.IsEnabled(), getDefaultWorkloadConfig(sandbox))
		deployLabels = getEffectiveStateLabels(config, sandbox.Mode)
	}

	// An opt-out or a temporary pause still counts as an initialized label.
	for _, key := range slices.Sorted(maps.Keys(deployLabels)) {
		if node.Labels[key] == "" {
			return "waiting for deploy label " + key
		}
	}
	return ""
}

// hasDeployLabelAllowingPlacement checks whether a stack-specific deploy label
// can enable placement given the node's mode. The DRA kubelet plugin and its
// config manager follow their deploy labels until claim cleanup finishes.
func hasDeployLabelAllowingPlacement(node *corev1.Node, stack string) bool {
	if mode, explicit := node.Labels[allocator.ModeLabel]; explicit && mode != stack {
		return stack == allocator.DRA && (node.Labels[draDriverDeployLabelKey] == "true" || node.Labels[draConfigManagerDeployLabelKey] == "true")
	}
	for key := range stackExclusiveKeys(stack) {
		if node.Labels[key] == "true" {
			return true
		}
	}
	return false
}
