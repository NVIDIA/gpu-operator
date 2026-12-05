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

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpu "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/coexistence"
)

const devicePluginDeployLabelKey = "nvidia.com/gpu.deploy.device-plugin"

func annotationChanged(a, b client.Object, key string) bool {
	av, ap := a.GetAnnotations()[key]
	bv, bp := b.GetAnnotations()[key]
	return av != bv || ap != bp
}

func allocationEligibility(cp *gpuv1.ClusterPolicy, gc *gpu.GPUCluster) (bool, bool) {
	// Each source registers for ordered teardown before placing operands.
	dp := cp != nil && cp.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(cp, nodeCleanupFinalizer)
	dra := gc != nil && gc.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(gc, nodeCleanupFinalizer)

	// A single source only needs to pass its lifecycle checks.
	if cp == nil || gc == nil {
		return dp, dra
	}
	// Coexistence assumes ClusterPolicy was created first.
	if !cp.CreationTimestamp.Before(&gc.CreationTimestamp) {
		return false, false
	}
	// Teardown reserves the deleting ClusterPolicy's nodes separately.
	if !cp.DeletionTimestamp.IsZero() {
		return dp, dra
	}

	// DRA needs a driver lifecycle independent of ClusterPolicy.
	independentDriver := !cp.Spec.Driver.IsEnabled() || cp.Spec.Driver.UseNvidiaDriverCRDType()
	if !independentDriver {
		return dp, false
	}
	// Let ClusterPolicy establish its node placement before DRA starts.
	if !nodeSelectionInitializedTrue(cp) {
		return dp, false
	}
	return dp, dra
}

// desiredStackForNode uses source presence to resolve the node's requested stack.
// Placement checks eligibility separately so a request can wait for its stack.
func desiredStackForNode(node *corev1.Node, cpPresent, gcPresent bool, defaultStack string) (string, error) {
	mode, explicit := node.Labels[coexistence.ModeLabel]
	record, present := node.Annotations[coexistence.SelectionAnnotation]
	if present && record == "" && !explicit {
		return "", fmt.Errorf("empty allocator selection annotation")
	}
	return coexistence.Select(mode, explicit, record, cpPresent, gcPresent, defaultStack)
}

// reconcileNodeAllocator reconciles the node's allocator annotation and placement labels.
func (nlc *nodeLabelingController) reconcileNodeAllocator(ctx context.Context, node *corev1.Node) (bool, error) {
	// Reserve even when discovery or customer mode changes during teardown.
	if nodeReservedForTeardown(node, nlc.clusterPolicy, nlc.gpuCluster) {
		return false, nil
	}
	if !hasCommonGPULabel(node.Labels) {
		return removeAllGPUStateLabels(node.Labels), nil
	}

	cpPresent := nlc.clusterPolicy != nil && nlc.clusterPolicy.DeletionTimestamp.IsZero()
	gcPresent := nlc.gpuCluster != nil && nlc.gpuCluster.DeletionTimestamp.IsZero()
	stack, selectionErr := desiredStackForNode(node, cpPresent, gcPresent, nlc.defaultStack)
	if selectionErr == nil && nlc.waitingForSourceFinalizer(stack, cpPresent, gcPresent) {
		return false, nil
	}

	previousLabels := maps.Clone(node.Labels)
	previousAnnotations := maps.Clone(node.Annotations)

	// A disappeared source cannot keep its automatic selection on this node.
	record := node.Annotations[coexistence.SelectionAnnotation]
	if (record == coexistence.DP && !cpPresent) || (record == coexistence.DRA && !gcPresent) {
		delete(node.Annotations, coexistence.SelectionAnnotation)
	}

	if selectionErr != nil {
		nlc.withdrawPlacement(ctx, node.Labels, node.Name)
	} else {
		nlc.reconcileAllocatorPlacement(ctx, node, stack)
	}

	changed := !maps.Equal(previousLabels, node.Labels) || !maps.Equal(previousAnnotations, node.Annotations)
	return changed, selectionErr
}

// waitingForSourceFinalizer protects operands that predate the finalizer on upgrade.
func (nlc *nodeLabelingController) waitingForSourceFinalizer(stack string, cpPresent, gcPresent bool) bool {
	switch stack {
	case coexistence.DP:
		return cpPresent && !controllerutil.ContainsFinalizer(nlc.clusterPolicy, nodeCleanupFinalizer)
	case coexistence.DRA:
		return gcPresent && !controllerutil.ContainsFinalizer(nlc.gpuCluster, nodeCleanupFinalizer)
	default:
		return false
	}
}

func (nlc *nodeLabelingController) reconcileAllocatorPlacement(ctx context.Context, node *corev1.Node, stack string) {
	labels := node.Labels
	dpEligible, draEligible := allocationEligibility(nlc.clusterPolicy, nlc.gpuCluster)
	eligible := (stack == coexistence.DP && dpEligible) || (stack == coexistence.DRA && draEligible)
	if !eligible {
		nlc.withdrawPlacement(ctx, labels, node.Name)
		if stack != "" {
			nlc.logger.Info("Waiting to deploy desired GPU stack on node", "node", node.Name, "stack", stack)
		}
		return
	}

	// On a DRA-to-device-plugin switch, keep the DRA kubelet plugin running
	// while kubelet needs it to unprepare claims. After removing its deploy label,
	// wait for the plugin Pod to disappear before enabling device-plugin placement.
	if stack == coexistence.DP && nlc.draPlacementPending(ctx, node) {
		nlc.withdrawPlacement(ctx, labels, node.Name)
		nlc.draPluginRemovalDeferred = true
		return
	}

	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[coexistence.SelectionAnnotation] = stack
	nlc.updateGPUStateLabels(ctx, labels, node.Name, stack)
}

func (nlc *nodeLabelingController) withdrawPlacement(ctx context.Context, labels map[string]string, nodeName string) {
	driver, driverOK := labels[driverDeployLabelKey]
	vgpu, vgpuOK := labels[vgpuManagerDeployLabelKey]
	plugin, pluginOK := labels[draDriverDeployLabelKey]
	removeAllGPUStateLabels(labels)
	if driverOK {
		labels[driverDeployLabelKey] = driver
	}
	if vgpuOK {
		labels[vgpuManagerDeployLabelKey] = vgpu
	}
	if pluginOK && plugin != "" && nlc.nodeHasDRAClaimPods(ctx, nodeName) {
		labels[draDriverDeployLabelKey] = plugin
		nlc.draPluginRemovalDeferred = true
	}
}

// sourceAdoptionPending reports whether node labeling has prepared the nodes for
// this source. Eligible nodes selected for the source need a recorded selection
// and compatible deploy labels. On other nodes, adoption waits only for deploy
// labels that could still place this source's operands.
func sourceAdoptionPending(ctx context.Context, c client.Client, source client.Object, defaultStack string) (bool, error) {
	cp, gc, err := resolveActiveConfig(ctx, c)
	if err != nil {
		return false, err
	}

	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return false, err
	}

	stack := sourceStack(source)
	dpEligible, draEligible := allocationEligibility(cp, gc)
	stackEligible := (stack == coexistence.DP && dpEligible) || (stack == coexistence.DRA && draEligible)
	cpPresent := cp != nil && cp.DeletionTimestamp.IsZero()
	gcPresent := gc != nil && gc.DeletionTimestamp.IsZero()

	for i := range nodes.Items {
		node := &nodes.Items[i]
		shouldAdopt := stackEligible && hasGPULabels(node.Labels) && !nodeReservedForTeardown(node, cp, gc)
		if shouldAdopt {
			desired, err := desiredStackForNode(node, cpPresent, gcPresent, defaultStack)
			shouldAdopt = err == nil && desired == stack
		}

		if !shouldAdopt {
			// Only stale deploy labels can place this stack's operands here.
			if hasDeployLabelAllowingPlacement(node, stack) {
				return true, nil
			}
			continue
		}
		if !hasExpectedStackPlacement(node, stack, cp) {
			return true, nil
		}
	}
	return false, nil
}

func hasExpectedStackPlacement(node *corev1.Node, stack string, cp *gpuv1.ClusterPolicy) bool {
	if node.Annotations[coexistence.SelectionAnnotation] != stack || !hasCommonGPULabel(node.Labels) {
		return false
	}

	otherStack := coexistence.DP
	if stack == coexistence.DP {
		otherStack = coexistence.DRA
	}
	for key := range stackExclusiveKeys(otherStack) {
		if _, exists := node.Labels[key]; exists {
			return false
		}
	}

	deployLabels := gpuClusterStateLabels
	if stack == coexistence.DP {
		if hasOperandsDisabled(node.Labels) {
			return true
		}
		sandbox := &cp.Spec.SandboxWorkloads
		config, _ := getWorkloadConfig(node.Labels, sandbox.IsEnabled(), getDefaultWorkloadConfig(sandbox))
		deployLabels = getEffectiveStateLabels(config, sandbox.Mode)
	}

	// An opt-out or a temporary pause still counts as an initialized label.
	for key := range deployLabels {
		if node.Labels[key] == "" {
			return false
		}
	}
	return true
}

// hasDeployLabelAllowingPlacement checks whether a stack-specific deploy label
// can enable placement given the node's mode. The DRA kubelet plugin follows its
// deploy label regardless of mode so it can finish releasing claims.
func hasDeployLabelAllowingPlacement(node *corev1.Node, stack string) bool {
	if mode, explicit := node.Labels[coexistence.ModeLabel]; explicit && mode != stack {
		return stack == coexistence.DRA && node.Labels[draDriverDeployLabelKey] == "true"
	}
	for key := range stackExclusiveKeys(stack) {
		if node.Labels[key] == "true" {
			return true
		}
	}
	return false
}
