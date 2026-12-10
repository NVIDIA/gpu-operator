/*
Copyright 2022 NVIDIA CORPORATION & AFFILIATES

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package upgrade

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/NVIDIA/k8s-operator-libs/api/upgrade/v1alpha1"
	"github.com/NVIDIA/k8s-operator-libs/pkg/consts"
)

// ClusterUpgradeStateManager is an interface for performing cluster upgrades of driver containers
type ClusterUpgradeStateManager interface {
	CommonUpgradeStateManager
	// WithPodDeletionEnabled provides an option to enable the optional 'pod-deletion'
	// state and pass a custom PodDeletionFilter to use
	WithPodDeletionEnabled(filter PodDeletionFilter) ClusterUpgradeStateManager
	// WithValidationEnabled provides an option to enable the optional 'validation' state
	// and pass a podSelector to specify which pods are performing the validation
	WithValidationEnabled(podSelector string) ClusterUpgradeStateManager
	// WithRestartOnlyPredicate registers an optional predicate (see RestartOnlyPredicate);
	// a nil predicate, the default, keeps the full upgrade flow for every out-of-sync node.
	WithRestartOnlyPredicate(predicate RestartOnlyPredicate) ClusterUpgradeStateManager
	// BuildState builds a point-in-time snapshot of the driver upgrade state in the cluster.
	// Each non-nil filter must accept a DaemonSet, or BuildState skips that DaemonSet and its pods.
	// Filters apply only to DaemonSets. BuildState always includes pods that have no controller.
	BuildState(ctx context.Context, namespace string,
		driverLabels map[string]string, filters ...DaemonSetFilter) (*ClusterUpgradeState, error)
	// ApplyState receives a complete cluster upgrade state and, based on upgrade policy, processes each node's state.
	// Based on the current state of the node, it is calculated if the node can be moved to the next state right now
	// or whether any actions need to be scheduled for the node to move to the next state.
	// Node processing is stateless and idempotent. If an error is returned before all nodes' states are processed,
	// ApplyState would be called again and complete the processing - all the decisions are based on the input data.
	ApplyState(ctx context.Context,
		currentState *ClusterUpgradeState, upgradePolicy *v1alpha1.DriverUpgradePolicySpec) (err error)
}

// ClusterUpgradeStateManagerImpl serves as a state machine for the ClusterUpgradeState
// It processes each node and based on its state schedules the required jobs to change their state to the next one
type ClusterUpgradeStateManagerImpl struct {
	*CommonUpgradeManagerImpl
	inplace   ProcessNodeStateManager
	requestor ProcessNodeStateManager
	opts      StateOptions

	nodeStateLogMu            sync.Mutex
	lastLoggedNodeStateCounts []nodeStateLogCount
}

// NewClusterUpgradeStateManager creates a new instance of ClusterUpgradeStateManagerImpl.
// k8sClient is used for all controller-runtime reads and writes, and can be a cached client.
// Its scheme must include the types in Scheme, because requestor mode creates and patches
// NodeMaintenance objects. Cache transforms need to preserve Node Spec.Unschedulable,
// Spec.Taints and the Ready condition.
// After each node update, the manager waits up to 10 s until k8sClient shows the change.
// If the cache is more than 10 s behind, the next pass can start one more upgrade than
// maxUnavailable allows for each wait that times out.
func NewClusterUpgradeStateManager(
	log logr.Logger,
	k8sConfig *rest.Config,
	k8sClient client.Client,
	eventRecorder record.EventRecorder,
	opts StateOptions) (ClusterUpgradeStateManager, error) {
	commonmanager, err := NewCommonUpgradeStateManager(log, k8sConfig, k8sClient, eventRecorder)
	if err != nil {
		return nil, fmt.Errorf("failed to create commonmanager upgrade state manager. %v", err)
	}
	requestor, err := NewRequestorNodeStateManagerImpl(commonmanager, opts.Requestor)
	if err != nil && err != ErrNodeMaintenanceUpgradeDisabled {
		return nil, fmt.Errorf("failed to create requestor upgrade state manager. %v", err)
	}

	inplace, err := NewInplaceNodeStateManagerImpl(commonmanager)
	if err != nil {
		return nil, fmt.Errorf("failed to create inplace upgrade state manager. %v", err)
	}

	manager := &ClusterUpgradeStateManagerImpl{
		CommonUpgradeManagerImpl: commonmanager,
		requestor:                requestor,
		inplace:                  inplace,
		opts:                     opts,
	}

	return manager, nil
}

type StateOptions struct {
	Requestor RequestorOptions
}

// DaemonSetFilter returns whether a matching DaemonSet should be included in the upgrade state.
type DaemonSetFilter func(*appsv1.DaemonSet) bool

// BuildState builds a point-in-time snapshot of the driver upgrade state in the cluster.
func (m *ClusterUpgradeStateManagerImpl) BuildState(ctx context.Context, namespace string,
	driverLabels map[string]string, filters ...DaemonSetFilter) (*ClusterUpgradeState, error) {
	m.Log.V(consts.LogLevelInfo).Info("Building state")

	upgradeState := NewClusterUpgradeState()

	daemonSets, err := m.GetDriverDaemonSets(ctx, namespace, driverLabels)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to get driver DaemonSet list")
		return nil, err
	}

	// Unrelated DaemonSets may be scaling down or terminating. Exclude them before
	// counting missing driver pods, so that they do not use the caller's upgrade slots.
	for uid, ds := range daemonSets {
		for _, filter := range filters {
			if filter != nil && !filter(ds) {
				delete(daemonSets, uid)
				break
			}
		}
	}

	m.Log.V(consts.LogLevelDebug).Info("Got driver DaemonSets", "length", len(daemonSets))

	// Get list of driver pods
	podList := &corev1.PodList{}

	err = m.K8sClient.List(ctx, podList,
		client.InNamespace(namespace),
		client.MatchingLabels(driverLabels),
	)

	if err != nil {
		return nil, err
	}

	podsByOwner := m.GetPodsByDSOwner(daemonSets, podList.Items)
	orphanedPodNodes := boundNodes(podsByOwner[NoOwner])
	filteredPodList := []corev1.Pod{}
	for _, ds := range daemonSets {
		dsPods := podsByOwner[ds.UID]
		upgradeState.DriverDaemonSets[ds.UID] = ds
		if missing := m.countMissingDriverPods(ds, dsPods, orphanedPodNodes); missing > 0 {
			upgradeState.NodesWithMissingDriverPods[ds.UID] = missing
		}
		filteredPodList = append(filteredPodList, dsPods...)
	}

	// Collect also orphaned driver pods
	filteredPodList = append(filteredPodList, podsByOwner[NoOwner]...)

	upgradeStateLabel := GetUpgradeStateLabelKey()

	for _, pod := range m.driverPodPerNode(filteredPodList) {
		var ownerDaemonSet *appsv1.DaemonSet
		owner := metav1.GetControllerOfNoCopy(pod)
		if owner != nil {
			ownerDaemonSet = daemonSets[owner.UID]
		}
		nodeState, err := m.buildNodeUpgradeState(ctx, pod, ownerDaemonSet)
		if k8serrors.IsNotFound(err) {
			m.Log.V(consts.LogLevelInfo).Info("Node of driver pod does not exist, skipping pod",
				"pod", pod.Name, "node", pod.Spec.NodeName)
			continue
		}
		if err != nil {
			m.Log.V(consts.LogLevelError).Error(err, "Failed to build node upgrade state for pod", "pod", pod.Name)
			return nil, err
		}
		nodeStateLabel := nodeState.Node.Labels[upgradeStateLabel]
		if ownerDaemonSet != nil &&
			(nodeStateLabel == UpgradeStateUpgradeRequired || nodeStateLabel == UpgradeStatePodRestartRequired) {
			tolerations := slices.Concat(ownerDaemonSet.Spec.Template.Spec.Tolerations,
				daemonSetDefaultTolerations(ownerDaemonSet.Spec.Template.Spec.HostNetwork))
			nodeState.UntoleratedTaint = untoleratedTaint(m.Log, nodeState.Node.Spec.Taints, tolerations)
		}
		upgradeState.NodeStates[nodeStateLabel] = append(
			upgradeState.NodeStates[nodeStateLabel], nodeState)
	}

	return &upgradeState, nil
}

// countMissingDriverPods returns the number of desired nodes of ds that have no driver pod bound to them.
// It counts distinct nodes, not pods, and a misscheduled pod does not count for a desired node.
func (m *ClusterUpgradeStateManagerImpl) countMissingDriverPods(ds *appsv1.DaemonSet, dsPods []corev1.Pod,
	orphanedPodNodes map[string]bool) int {
	nodesWithPod := boundNodes(dsPods)
	desiredNodesWithPod := max(len(nodesWithPod)-int(ds.Status.NumberMisscheduled), 0)
	missing := int(ds.Status.DesiredNumberScheduled) - desiredNodesWithPod

	// A node can still run an orphaned driver pod. This occurs when an operator deletes the old driver DaemonSet
	// with orphan propagation, for example when gpu-operator switches from ClusterPolicy to NVIDIADriver.
	// The orphaned pod runs until the upgrade deletes it. Until then, the pod anti-affinity of ds keeps its
	// new pod for the node Pending. NodeStates has already tracked the node through the orphaned pod.
	// Do not count the node again as "missing" when a Pending pod of ds waits for it.
	waitingOrphanedPodNodes := make(map[string]bool)
	for i := range dsPods {
		node := pendingPodNode(&dsPods[i])
		if orphanedPodNodes[node] && !nodesWithPod[node] {
			waitingOrphanedPodNodes[node] = true
		}
	}
	missing -= len(waitingOrphanedPodNodes)

	if int(ds.Status.DesiredNumberScheduled) != len(dsPods) || len(nodesWithPod) != len(dsPods) {
		m.Log.V(consts.LogLevelInfo).Info("Driver DaemonSet pod count differs from desired",
			"name", ds.Name, "desired", ds.Status.DesiredNumberScheduled,
			"pods", len(dsPods), "nodesWithPod", len(nodesWithPod),
			"misscheduled", ds.Status.NumberMisscheduled,
			"waitingOrphanedPodNodes", len(waitingOrphanedPodNodes))
	}
	return missing
}

// boundNodes returns the names of the nodes that the pods are bound to.
func boundNodes(pods []corev1.Pod) map[string]bool {
	nodes := make(map[string]bool, len(pods))
	for i := range pods {
		if pods[i].Spec.NodeName != "" {
			nodes[pods[i].Spec.NodeName] = true
		}
	}
	return nodes
}

// pendingPodNode returns the node of an unbound Pending DaemonSet pod, or an empty string.
// The DaemonSet controller assigns each pod that it creates to one node with the required node affinity
// "metadata.name In [<node>]". The DaemonSet controller reads the node in the same way
// (GetTargetNodeName in k8s.io/kubernetes/pkg/controller/daemon/util).
func pendingPodNode(pod *corev1.Pod) string {
	// A bound, running or terminating pod does not wait for a node.
	if pod.Spec.NodeName != "" || pod.Status.Phase != corev1.PodPending || pod.DeletionTimestamp != nil {
		return ""
	}
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil ||
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		for _, field := range term.MatchFields {
			if field.Key == metav1.ObjectNameField && field.Operator == corev1.NodeSelectorOpIn &&
				len(field.Values) == 1 {
				return field.Values[0]
			}
		}
	}
	return ""
}

// driverPodPerNode returns one bound driver pod for each node; NodesWithMissingDriverPods counts unbound pods.
// If a node has two, it prefers the pod that is not terminating, then the orphaned pod, because the upgrade
// deletes only the pod in NodeStates.
func (m *ClusterUpgradeStateManagerImpl) driverPodPerNode(pods []corev1.Pod) []*corev1.Pod {
	result := make([]*corev1.Pod, 0, len(pods))
	indexByNode := make(map[string]int, len(pods))
	for i := range pods {
		pod := &pods[i]
		if pod.Spec.NodeName == "" {
			m.Log.V(consts.LogLevelDebug).Info("Driver Pod has no NodeName, skipping", "pod", pod.Name)
			continue
		}
		index, found := indexByNode[pod.Spec.NodeName]
		if !found {
			indexByNode[pod.Spec.NodeName] = len(result)
			result = append(result, pod)
			continue
		}
		kept, skipped := result[index], pod
		keptTerminating, podTerminating := !kept.DeletionTimestamp.IsZero(), !pod.DeletionTimestamp.IsZero()
		if (keptTerminating && !podTerminating) ||
			(keptTerminating == podTerminating && IsOrphanedPod(pod) && !IsOrphanedPod(kept)) {
			kept, skipped = pod, kept
			result[index] = pod
		}
		m.Log.V(consts.LogLevelInfo).Info("Node has more than one driver pod, skipping one",
			"node", pod.Spec.NodeName, "kept", kept.Name, "skipped", skipped.Name)
	}
	return result
}

// daemonSetDefaultTolerations returns the tolerations that the DaemonSet controller adds to its pods. It copies
// AddOrUpdateDaemonPodTolerations from k8s.io/kubernetes/pkg/controller/daemon/util, which is not importable.
func daemonSetDefaultTolerations(hostNetwork bool) []corev1.Toleration {
	tolerations := []corev1.Toleration{
		{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		{Key: corev1.TaintNodeDiskPressure, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodeMemoryPressure, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodePIDPressure, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodeUnschedulable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
	}
	if hostNetwork {
		tolerations = append(tolerations, corev1.Toleration{
			Key: corev1.TaintNodeNetworkUnavailable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
		})
	}
	return tolerations
}

// untoleratedTaint returns the first NoSchedule or NoExecute taint that no toleration tolerates, or nil.
func untoleratedTaint(log logr.Logger, taints []corev1.Taint, tolerations []corev1.Toleration) *corev1.Taint {
	for i := range taints {
		taint := &taints[i]
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		tolerated := slices.ContainsFunc(tolerations, func(toleration corev1.Toleration) bool {
			return toleration.ToleratesTaint(log, taint, true)
		})
		if !tolerated {
			return taint
		}
	}
	return nil
}

// ApplyState receives a complete cluster upgrade state and, based on upgrade policy, processes each node's state.
// Based on the current state of the node, it is calculated if the node can be moved to the next state right now
// or whether any actions need to be scheduled for the node to move to the next state.
// Node processing is stateless and idempotent. If an error is returned before all nodes' states are processed,
// ApplyState would be called again and complete the processing - all the decisions are based on the input data.
func (m *ClusterUpgradeStateManagerImpl) ApplyState(ctx context.Context,
	currentState *ClusterUpgradeState, upgradePolicy *v1alpha1.DriverUpgradePolicySpec) (err error) {
	m.Log.V(consts.LogLevelInfo).Info("State Manager, got state update")

	if currentState == nil {
		return fmt.Errorf("currentState should not be empty")
	}

	if upgradePolicy == nil || !upgradePolicy.AutoUpgrade {
		m.Log.V(consts.LogLevelInfo).Info("Driver auto upgrade is disabled, skipping")
		return nil
	}

	m.logNodeStates(currentState)

	// Determine the object to log this event
	// m.EventRecorder.Eventf(m.Namespace, v1.EventTypeNormal, GetEventReason(),
	// "InProgress: %d, MaxParallelUpgrades: %d, UpgradeSlotsAvailable: %s", upgradesInProgress,
	// upgradePolicy.MaxParallelUpgrades, upgradesAvailable)

	// First, check if unknown or ready nodes need to be upgraded
	err = m.ProcessDoneOrUnknownNodes(ctx, currentState, UpgradeStateUnknown)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to process nodes", "state", UpgradeStateUnknown)
		return err
	}
	err = m.ProcessDoneOrUnknownNodes(ctx, currentState, UpgradeStateDone)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to process nodes", "state", UpgradeStateDone)
		return err
	}
	// Start upgrade process for upgradesAvailable number of nodes
	err = m.ProcessUpgradeRequiredNodesWrapper(ctx, currentState, upgradePolicy)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(
			err, "Failed to process nodes", "state", UpgradeStateUpgradeRequired)
		return err
	}

	err = m.ProcessCordonRequiredNodes(ctx, currentState)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to cordon nodes")
		return err
	}

	err = m.ProcessWaitForJobsRequiredNodes(ctx, currentState, upgradePolicy.WaitForCompletion)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to waiting for required jobs to complete")
		return err
	}

	drainEnabled := upgradePolicy.DrainSpec != nil && upgradePolicy.DrainSpec.Enable
	err = m.ProcessPodDeletionRequiredNodes(ctx, currentState, upgradePolicy.PodDeletion, drainEnabled)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to delete pods")
		return err
	}

	// Schedule nodes for drain
	err = m.ProcessDrainNodes(ctx, currentState, upgradePolicy.DrainSpec)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to schedule nodes drain")
		return err
	}

	// TODO: in future versions we'll remove 'pod-restart-required' and use 'post-maintenance-required' instead
	// to indicate a general post maintennace node operations (e.g. restart driver pods, node reboot etc.)
	err = m.ProcessNodeMaintenanceRequiredNodesWrapper(ctx, currentState)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed for post maintenance")
		return err
	}

	err = m.ProcessPodRestartNodes(ctx, currentState)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed for 'pod-restart-required' state")
		return err
	}

	err = m.ProcessUpgradeFailedNodes(ctx, currentState)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to process nodes in 'upgrade-failed' state")
		return err
	}
	err = m.ProcessValidationRequiredNodes(ctx, currentState)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to validate driver upgrade")
		return err
	}

	err = m.ProcessUncordonRequiredNodesWrapper(ctx, currentState)
	if err != nil {
		m.Log.V(consts.LogLevelError).Error(err, "Failed to uncordon nodes")
		return err
	}
	m.Log.V(consts.LogLevelInfo).Info("State Manager, finished processing")
	return nil
}

type nodeStateLogCount struct {
	key   string
	count int
}

// logNodeStates logs the first snapshot and any changes to the summary counts.
func (m *ClusterUpgradeStateManagerImpl) logNodeStates(currentState *ClusterUpgradeState) {
	driverDaemonSets, ownedDriverPods, orphanedDriverPods := currentState.driverPodCounts()
	counts := []nodeStateLogCount{
		{"driver-daemonsets", driverDaemonSets},
		{"owned-driver-pods", ownedDriverPods},
		{"orphaned-driver-pods", orphanedDriverPods},
		{"unknown", len(currentState.NodeStates[UpgradeStateUnknown])},
		{UpgradeStateDone, len(currentState.NodeStates[UpgradeStateDone])},
		{UpgradeStateUpgradeRequired, len(currentState.NodeStates[UpgradeStateUpgradeRequired])},
		{UpgradeStateCordonRequired, len(currentState.NodeStates[UpgradeStateCordonRequired])},
		{UpgradeStateWaitForJobsRequired, len(currentState.NodeStates[UpgradeStateWaitForJobsRequired])},
		{UpgradeStatePodDeletionRequired, len(currentState.NodeStates[UpgradeStatePodDeletionRequired])},
		{UpgradeStateFailed, len(currentState.NodeStates[UpgradeStateFailed])},
		{UpgradeStateDrainRequired, len(currentState.NodeStates[UpgradeStateDrainRequired])},
		{UpgradeStateNodeMaintenanceRequired, len(currentState.NodeStates[UpgradeStateNodeMaintenanceRequired])},
		{UpgradeStatePostMaintenanceRequired, len(currentState.NodeStates[UpgradeStatePostMaintenanceRequired])},
		{UpgradeStatePodRestartRequired, len(currentState.NodeStates[UpgradeStatePodRestartRequired])},
		{UpgradeStateValidationRequired, len(currentState.NodeStates[UpgradeStateValidationRequired])},
		{UpgradeStateUncordonRequired, len(currentState.NodeStates[UpgradeStateUncordonRequired])},
	}

	m.nodeStateLogMu.Lock()
	defer m.nodeStateLogMu.Unlock()
	if slices.Equal(m.lastLoggedNodeStateCounts, counts) {
		return
	}

	fields := make([]any, 0, 2*len(counts))
	for _, field := range counts {
		fields = append(fields, field.key, field.count)
	}
	m.Log.V(consts.LogLevelInfo).Info("Node states:", fields...)
	m.lastLoggedNodeStateCounts = counts
}

func (m *ClusterUpgradeStateManagerImpl) GetRequestor() ProcessNodeStateManager {
	return m.requestor
}

func (m *ClusterUpgradeStateManagerImpl) ProcessUpgradeRequiredNodesWrapper(ctx context.Context,
	currentState *ClusterUpgradeState, upgradePolicy *v1alpha1.DriverUpgradePolicySpec) error {
	var err error
	// Start upgrade process for upgradesAvailable number of nodes
	if m.opts.Requestor.UseMaintenanceOperator {
		err = m.requestor.ProcessUpgradeRequiredNodes(ctx, currentState, upgradePolicy)
	} else {
		err = m.inplace.ProcessUpgradeRequiredNodes(ctx, currentState, upgradePolicy)
	}
	return err
}

func (m *ClusterUpgradeStateManagerImpl) ProcessNodeMaintenanceRequiredNodesWrapper(ctx context.Context,
	currentState *ClusterUpgradeState) error {
	var err error
	if m.opts.Requestor.UseMaintenanceOperator {
		if err = m.requestor.ProcessNodeMaintenanceRequiredNodes(ctx, currentState); err != nil {
			return err
		}
	}

	return err
}

func (m *ClusterUpgradeStateManagerImpl) ProcessUncordonRequiredNodesWrapper(ctx context.Context,
	currentState *ClusterUpgradeState) error {
	// The idea of calling both inplace and requestor ProcessUncordonRequiredNodes is to handle a case
	// where some nodes had already undergone inplace upgrage process, and yet to complete it,
	// before enabling requestor upgrade mode. In this case, although requestor upgrade mode is enabled,
	// inplace flow will keep processing pending nodes which already started inplace upgrade process.
	err := m.inplace.ProcessUncordonRequiredNodes(ctx, currentState)
	if err != nil {
		return err
	}
	if m.opts.Requestor.UseMaintenanceOperator {
		err = m.requestor.ProcessUncordonRequiredNodes(ctx, currentState)
	}
	return err
}

// WithPodDeletionEnabled provides an option to enable the optional 'pod-deletion' state and pass a custom
// PodDeletionFilter to use
func (m *ClusterUpgradeStateManagerImpl) WithPodDeletionEnabled(filter PodDeletionFilter) ClusterUpgradeStateManager {
	if filter == nil {
		m.Log.V(consts.LogLevelWarning).Info("Cannot enable PodDeletion state as PodDeletionFilter is nil")
		return m
	}
	m.PodManager = NewPodManager(m.K8sInterface, m.NodeUpgradeStateProvider, m.Log, filter, m.EventRecorder)
	m.podDeletionStateEnabled = true
	return m
}

// WithValidationEnabled provides an option to enable the optional 'validation' state and pass a podSelector to specify
// which pods are performing the validation
func (m *ClusterUpgradeStateManagerImpl) WithValidationEnabled(podSelector string) ClusterUpgradeStateManager {
	if podSelector == "" {
		m.Log.V(consts.LogLevelWarning).Info("Cannot enable Validation state as podSelector is empty")
		return m
	}
	m.ValidationManager = NewValidationManager(m.K8sInterface, m.Log, m.EventRecorder, m.NodeUpgradeStateProvider,
		podSelector)
	m.validationStateEnabled = true
	return m
}

// WithRestartOnlyPredicate registers an optional restart-only predicate; a nil predicate
// preserves the default full upgrade flow for every out-of-sync node.
func (m *ClusterUpgradeStateManagerImpl) WithRestartOnlyPredicate(
	predicate RestartOnlyPredicate) ClusterUpgradeStateManager {
	m.restartOnlyPredicate = predicate
	return m
}

// buildNodeUpgradeState creates a mapping between a node,
// the driver POD running on them and the daemon set, controlling this pod
func (m *ClusterUpgradeStateManagerImpl) buildNodeUpgradeState(
	ctx context.Context, pod *corev1.Pod, ds *appsv1.DaemonSet) (*NodeUpgradeState, error) {
	var nm client.Object
	node, err := m.NodeUpgradeStateProvider.GetNode(ctx, pod.Spec.NodeName)
	if err != nil {
		return nil, fmt.Errorf("unable to get node %s: %w", pod.Spec.NodeName, err)
	}

	if m.opts.Requestor.UseMaintenanceOperator {
		rum, ok := m.requestor.(*RequestorNodeStateManagerImpl)
		if !ok {
			return nil, fmt.Errorf("failed to cast rquestor upgrade manager: %v", err)
		}
		nm, err = rum.GetNodeMaintenanceObj(ctx, node.Name)
		if err != nil {
			return nil, fmt.Errorf("failed while trying to fetch nodeMaintennace obj: %v", err)
		}
	}

	upgradeStateLabel := GetUpgradeStateLabelKey()
	m.Log.V(consts.LogLevelDebug).Info("Node hosting a driver pod",
		"node", node.Name, "state", node.Labels[upgradeStateLabel])

	return &NodeUpgradeState{Node: node, DriverPod: pod, DriverDaemonSet: ds, NodeMaintenance: nm}, nil
}
