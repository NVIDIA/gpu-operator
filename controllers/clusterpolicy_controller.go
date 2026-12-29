/*
Copyright 2021.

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

package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/NVIDIA/k8s-operator-libs/pkg/upgrade"
	"github.com/go-logr/logr"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	operatorpredicate "github.com/NVIDIA/gpu-operator/controllers/predicate"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
	"github.com/NVIDIA/gpu-operator/internal/conditions"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/state"
)

const (
	minDelayCR                      = 100 * time.Millisecond
	maxDelayCR                      = 3 * time.Second
	clusterPolicyControllerIndexKey = "metadata.nvidia.clusterpolicy.controller"
)

// blank assignment to verify that ReconcileClusterPolicy implements reconcile.Reconciler
var _ reconcile.Reconciler = &ClusterPolicyReconciler{}

// ClusterPolicyReconciler reconciles a ClusterPolicy object
type ClusterPolicyReconciler struct {
	client.Client
	clusterPolicyCtrl ClusterPolicyController

	Log              logr.Logger
	Scheme           *runtime.Scheme
	Namespace        string
	OperatorMetrics  *OperatorMetrics
	DefaultStack     string
	conditionUpdater conditions.Updater
	recorder         events.EventRecorder
}

// +kubebuilder:rbac:groups=nvidia.com,resources=*,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=config.openshift.io,resources=clusterversions;proxies,verbs=get;list;watch
// +kubebuilder:rbac:groups=security.openshift.io,resources=securitycontextconstraints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=security.openshift.io,resources=securitycontextconstraints,verbs=use,resourceNames=privileged
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings;roles;rolebindings,verbs=*
// +kubebuilder:rbac:groups="",resources=namespaces;serviceaccounts;pods;pods/eviction;services;services/finalizers;endpoints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims;events;configmaps;secrets;nodes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;daemonsets;replicasets;statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors;prometheusrules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=image.openshift.io,resources=imagestreams,verbs=get;list;watch
// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;create;update;watch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the ClusterPolicy object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.7.0/pkg/reconcile
func (r *ClusterPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ClusterPolicy")

	// Fetch the ClusterPolicy instance
	instance := &gpuv1.ClusterPolicy{}
	if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
		err = fmt.Errorf("failed to get ClusterPolicy object: %w", err)
		logger.Error(err, "unable to fetch ClusterPolicy")
		r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusClusterPolicyUnavailable)
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		return reconcile.Result{}, err
	}

	if !instance.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// The ClusterPolicy with the oldest creationTimestamp (name as tie-breaker) is
	// treated as the singleton, so the choice is stable across operator restarts and
	// derivable by other controllers (see getSingletonClusterPolicy).
	clusterPolicies := &gpuv1.ClusterPolicyList{}
	if err := r.List(ctx, clusterPolicies); err != nil {
		return ctrl.Result{}, fmt.Errorf("error listing ClusterPolicy objects: %w", err)
	}
	if active := getSingletonClusterPolicy(clusterPolicies.Items); active != nil && active.Name != instance.Name {
		instance.SetStatus(gpuv1.Ignored, r.clusterPolicyCtrl.operatorNamespace)
		// do not change `r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus` here,
		// spurious reconciliation
		return ctrl.Result{}, nil
	}

	// Admission registration and parameter discovery can lag behind source creation.
	gpuClusters := &nvidiav1alpha1.GPUClusterList{}
	if err := r.List(ctx, gpuClusters); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list GPUCluster objects: %w", err)
	}
	gpuCluster := getSingletonGPUCluster(gpuClusters.Items)
	if clusterPolicyCreatedAfterGPUCluster(instance, gpuCluster) {
		err := fmt.Errorf("GPUCluster resource %q exists; ClusterPolicy must be created before GPUCluster", gpuCluster.Name)
		logger.Error(err, "ClusterPolicy must be created before GPUCluster")
		updateCRState(ctx, r, req.NamespacedName, gpuv1.NotReady)
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusClusterPolicyUnavailable)
		return ctrl.Result{}, err
	}

	if err := allocator.EnsureNodeModeAdmission(ctx, r.Client, instance); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensure node mode admission: %w", err)
	}
	if initialized, err := observeStackPlacement(ctx, r.Client, instance, r.DefaultStack); err != nil {
		return ctrl.Result{}, err
	} else if !initialized {
		return ctrl.Result{RequeueAfter: lifecycleRetry}, nil
	}

	operandConfig := instance
	if hostRoot := clusterPolicyHostRoot(instance, gpuCluster); hostRoot != instance.Spec.HostPaths.RootFS {
		if r.recorder != nil {
			r.recorder.Eventf(instance, nil, corev1.EventTypeWarning, "HostRootIgnored", "Reconcile",
				"spec.hostPaths.rootFS %q is ignored while GPUCluster %q is active. Using %q. The saved path can take effect after GPUCluster removal and trigger a driver rollout.",
				instance.Spec.HostPaths.RootFS, gpuCluster.Name, hostRoot)
		}
		operandConfig = instance.DeepCopy()
		operandConfig.Spec.HostPaths.RootFS = hostRoot
	}
	if err := r.clusterPolicyCtrl.init(ctx, r, operandConfig); err != nil {
		logger.Error(err, "unable to initialize ClusterPolicy controller")
		updateCRState(ctx, r, req.NamespacedName, gpuv1.NotReady)
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusClusterPolicyUnavailable)
		return ctrl.Result{}, err
	}

	if !r.clusterPolicyCtrl.hasNFDLabels {
		logger.Info("WARNING: NFD labels missing in the cluster, GPU nodes cannot be discovered.")
		r.clusterPolicyCtrl.operatorMetrics.reconciliationHasNFDLabels.Set(0)
	} else {
		r.clusterPolicyCtrl.operatorMetrics.reconciliationHasNFDLabels.Set(1)
	}
	if !r.clusterPolicyCtrl.hasGPUNodes {
		logger.Info("No GPU node can be found in the cluster.")
	}

	r.clusterPolicyCtrl.operatorMetrics.reconciliationTotal.Inc()
	overallStatus := gpuv1.Ready
	statesNotReady := []string{}
	notReadyReasons := []string{}
	for {
		stateName := r.clusterPolicyCtrl.stateNames[r.clusterPolicyCtrl.idx]
		stateStart := time.Now()
		status, statusError := r.clusterPolicyCtrl.step()
		state.StateDurationSeconds.
			WithLabelValues(gpuv1.ClusterPolicyCRDName, stateName).
			Observe(time.Since(stateStart).Seconds())
		if statusError != nil {
			r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusNotReady)
			r.clusterPolicyCtrl.operatorMetrics.reconciliationFailed.Inc()
			updateCRState(ctx, r, req.NamespacedName, gpuv1.NotReady)
			if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, fmt.Sprintf("Failed to reconcile %s: %s", r.clusterPolicyCtrl.stateNames[r.clusterPolicyCtrl.idx], statusError.Error())); condErr != nil {
				logger.Error(condErr, "failed to set condition")
			}
			return ctrl.Result{}, statusError
		}

		if status == gpuv1.NotReady {
			overallStatus = gpuv1.NotReady
			statesNotReady = append(statesNotReady, r.clusterPolicyCtrl.stateNames[r.clusterPolicyCtrl.idx-1])
		}
		logger.Info("ClusterPolicy step completed",
			"state:", r.clusterPolicyCtrl.stateNames[r.clusterPolicyCtrl.idx-1],
			"status", status)

		if r.clusterPolicyCtrl.last() {
			break
		}
	}

	if r.clusterPolicyCtrl.singleton.Spec.Driver.UseNvidiaDriverCRDType() {
		upgradeIncomplete, err := r.nvidiaDriverUpgradeIncomplete(ctx, gpuCluster != nil)
		if err != nil {
			r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusNotReady)
			r.clusterPolicyCtrl.operatorMetrics.reconciliationFailed.Inc()
			if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, fmt.Sprintf("Failed to determine NVIDIADriver upgrade state: %s", err)); condErr != nil {
				logger.Error(condErr, "failed to set condition")
			}
			return ctrl.Result{}, err
		}
		if upgradeIncomplete {
			overallStatus = gpuv1.NotReady
			notReadyReasons = append(notReadyReasons,
				"NVIDIADriver upgrade has not completed",
				"one or more NVIDIADriver-owned Nodes are marked pending, in-progress, or failed",
			)
		}
	}

	// Keep the ClusterPolicy NotReady while an NVIDIADriver upgrade is active or
	// failed. Unlike operand states, upgrade-only conditions are reconciled by
	// Node label watch events rather than periodic polling.
	if overallStatus != gpuv1.Ready {
		r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusNotReady)
		r.clusterPolicyCtrl.operatorMetrics.reconciliationFailed.Inc()

		err := fmt.Errorf("%s", clusterPolicyNotReadyMessage(statesNotReady, notReadyReasons))
		logger.Error(err, "ClusterPolicy not yet ready")
		updateCRState(ctx, r, req.NamespacedName, gpuv1.NotReady)
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.OperandNotReady, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		if len(statesNotReady) > 0 {
			return ctrl.Result{RequeueAfter: time.Second * 5}, nil
		}
		return ctrl.Result{}, nil
	}

	if !r.clusterPolicyCtrl.hasNFDLabels {
		// no NFD-labelled node in the cluster (required dependency),
		// watch periodically for the labels to appear
		var requeueAfter = time.Second * 45
		logger.Info("No NFD label found, polling for new nodes.",
			"requeueAfter", requeueAfter)

		// Update CR state as ready as all states are complete
		updateCRState(ctx, r, req.NamespacedName, gpuv1.Ready)
		if condErr := r.conditionUpdater.SetConditionsReady(ctx, instance, conditions.NFDLabelsMissing, "No NFD labels found"); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}

		r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusSuccess)

		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	// Update CR state as ready as all states are complete
	updateCRState(ctx, r, req.NamespacedName, gpuv1.Ready)
	r.clusterPolicyCtrl.operatorMetrics.reconciliationStatus.Set(reconciliationStatusSuccess)
	r.clusterPolicyCtrl.operatorMetrics.reconciliationLastSuccess.Set(float64(time.Now().Unix()))

	var infoStr string
	if !r.clusterPolicyCtrl.hasGPUNodes {
		infoStr = "No GPU node found, watching for new nodes to join the cluster."
		logger.Info(infoStr, "hasNFDLabels", r.clusterPolicyCtrl.hasNFDLabels)
		if condErr := r.conditionUpdater.SetConditionsReady(ctx, instance, conditions.NoGPUNodes, infoStr); condErr != nil {
			logger.Error(condErr, "failed to set condition")
			return ctrl.Result{}, condErr
		}
	} else {
		infoStr = "ClusterPolicy is ready as all resources have been successfully reconciled"
		logger.Info(infoStr)
		if condErr := r.conditionUpdater.SetConditionsReady(ctx, instance, conditions.Reconciled, infoStr); condErr != nil {
			logger.Error(condErr, "failed to set condition")
			return ctrl.Result{}, condErr
		}
	}
	// External ServiceAccounts are not watched. Recheck policies using them so
	// deletion or replacement cannot leave their status stale indefinitely.
	if instance.Spec.DCGMExporter.IsEnabled() && instance.Spec.DCGMExporter.HasServiceAccountName() {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	return ctrl.Result{}, nil
}

// clusterPolicyNotReadyMessage formats a condition message with operand states and additional not-ready reasons.
func clusterPolicyNotReadyMessage(statesNotReady, notReadyReasons []string) string {
	messageParts := []string{"ClusterPolicy is not ready"}
	if len(statesNotReady) > 0 {
		messageParts = append(messageParts, fmt.Sprintf("states not ready: %v", statesNotReady))
	}
	messageParts = append(messageParts, notReadyReasons...)
	return strings.Join(messageParts, "; ")
}

// nvidiaDriverUpgradeIncomplete reports whether any NVIDIADriver-owned Node has a pending, active, or failed upgrade.
func (r *ClusterPolicyReconciler) nvidiaDriverUpgradeIncomplete(ctx context.Context, devicePluginOnly bool) (bool, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes, client.HasLabels{consts.NVIDIADriverOwnerLabel}); err != nil {
		return false, fmt.Errorf("failed to list nodes for NVIDIADriver upgrade state: %w", err)
	}

	for _, node := range nodes.Items {
		if devicePluginOnly && node.Annotations[allocator.SelectionAnnotation] != allocator.DP {
			continue
		}
		if node.Labels[upgrade.GetUpgradeSkipNodeLabelKey()] == "true" {
			continue
		}
		if isIncompleteDriverUpgradeState(node.Labels[upgrade.GetUpgradeStateLabelKey()]) {
			return true, nil
		}
	}

	return false, nil
}

// isIncompleteDriverUpgradeState reports whether a Node upgrade state keeps the aggregate driver rollout incomplete.
func isIncompleteDriverUpgradeState(state string) bool {
	return state != upgrade.UpgradeStateDone && state != upgrade.UpgradeStateUnknown
}

func updateCRState(ctx context.Context, r *ClusterPolicyReconciler, namespacedName types.NamespacedName, state gpuv1.State) {
	// Fetch latest instance and update state to avoid version mismatch
	instance := &gpuv1.ClusterPolicy{}
	if err := r.Get(ctx, namespacedName, instance); err != nil {
		log.FromContext(ctx).Error(err, "Failed to get ClusterPolicy instance for status update")
	}
	if instance.Status.State == state {
		// state is unchanged
		return
	}
	// Update the CR state
	instance.SetStatus(state, r.clusterPolicyCtrl.operatorNamespace)
	if err := r.Client.Status().Update(ctx, instance); err != nil {
		log.FromContext(ctx).Error(err, "Failed to update ClusterPolicy status")
	}
}

// enqueueAllClusterPolicies returns a reconcile request for every ClusterPolicy in the
// cluster, for watches on secondary resources (Nodes, GPUClusters) that affect rendering.
func (r *ClusterPolicyReconciler) enqueueAllClusterPolicies(ctx context.Context) []reconcile.Request {
	opts := []client.ListOption{} // Namespace = "" to list across all namespaces.
	list := &gpuv1.ClusterPolicyList{}

	err := r.List(ctx, list, opts...)
	if err != nil {
		r.Log.Error(err, "Unable to list ClusterPolicies")
		return []reconcile.Request{}
	}

	cpToRec := []reconcile.Request{}

	for _, cp := range list.Items {
		cpToRec = append(cpToRec, reconcile.Request{NamespacedName: types.NamespacedName{
			Name:      cp.GetName(),
			Namespace: cp.GetNamespace(),
		}})
	}

	return cpToRec
}

func addWatchNewGPUNode(r *ClusterPolicyReconciler, c controller.Controller, mgr ctrl.Manager) error {
	// Define a mapping from the Node object in the event to one or more
	// ClusterPolicy objects to Reconcile
	mapFn := func(ctx context.Context, n *corev1.Node) []reconcile.Request {
		cpToRec := r.enqueueAllClusterPolicies(ctx)
		r.Log.Info("Reconciliate ClusterPolicies after node label update", "nb", len(cpToRec))
		return cpToRec
	}

	p := predicate.TypedFuncs[*corev1.Node]{
		CreateFunc: func(e event.TypedCreateEvent[*corev1.Node]) bool {
			labels := e.Object.GetLabels()

			return hasGPULabels(labels)
		},
		UpdateFunc: func(e event.TypedUpdateEvent[*corev1.Node]) bool {
			newLabels := e.ObjectNew.GetLabels()
			oldLabels := e.ObjectOld.GetLabels()
			nodeName := e.ObjectNew.GetName()

			// Trigger when NodeLabelingReconciler sets gpu.present=true on a new GPU node.
			gpuCommonLabelAdded := !hasCommonGPULabel(oldLabels) && hasCommonGPULabel(newLabels)
			commonOperandsLabelChanged := hasOperandsDisabled(oldLabels) != hasOperandsDisabled(newLabels)

			gpuWorkloadConfigLabelChanged := oldLabels[gpuWorkloadConfigLabelKey] != newLabels[gpuWorkloadConfigLabelKey]

			oldOSTreeLabel := oldLabels[nfdOSTreeVersionLabelKey]
			newOSTreeLabel := newLabels[nfdOSTreeVersionLabelKey]
			osTreeLabelChanged := oldOSTreeLabel != newOSTreeLabel

			driverOwnerLabelChanged, driverUpgradeStateLabelChanged, driverUpgradeSkipLabelChanged := driverUpgradeLabelsChanged(oldLabels, newLabels)
			allocatorSelectionChanged := annotationChanged(e.ObjectOld, e.ObjectNew, allocator.SelectionAnnotation)

			needsUpdate := gpuCommonLabelAdded ||
				commonOperandsLabelChanged ||
				gpuWorkloadConfigLabelChanged ||
				osTreeLabelChanged ||
				driverOwnerLabelChanged ||
				driverUpgradeStateLabelChanged ||
				driverUpgradeSkipLabelChanged ||
				allocatorSelectionChanged

			if needsUpdate {
				r.Log.Info("Node needs an update",
					"name", nodeName,
					"gpuCommonLabelAdded", gpuCommonLabelAdded,
					"commonOperandsLabelChanged", commonOperandsLabelChanged,
					"gpuWorkloadConfigLabelChanged", gpuWorkloadConfigLabelChanged,
					"osTreeLabelChanged", osTreeLabelChanged,
					"driverOwnerLabelChanged", driverOwnerLabelChanged,
					"driverUpgradeStateLabelChanged", driverUpgradeStateLabelChanged,
					"driverUpgradeSkipLabelChanged", driverUpgradeSkipLabelChanged,
					"allocatorSelectionChanged", allocatorSelectionChanged,
				)
			}
			return needsUpdate
		},
		DeleteFunc: func(e event.TypedDeleteEvent[*corev1.Node]) bool {
			// if an RHCOS GPU node is deleted, trigger a
			// reconciliation to ensure that there is no dangling
			// OpenShift Driver-Toolkit (RHCOS version-specific)
			// DaemonSet.
			// NB: we cannot know here if the DriverToolkit is
			// enabled.
			return shouldReconcileClusterPolicyOnNodeDeletion(e.Object.GetLabels())
		},
	}

	err := c.Watch(
		source.Kind(mgr.GetCache(),
			&corev1.Node{},
			handler.TypedEnqueueRequestsFromMapFunc[*corev1.Node](mapFn),
			p,
		),
	)

	return err
}

// driverUpgradeLabelsChanged reports Node label changes that affect aggregate
// NVIDIADriver rollout status.
func driverUpgradeLabelsChanged(oldLabels, newLabels map[string]string) (bool, bool, bool) {
	return oldLabels[consts.NVIDIADriverOwnerLabel] != newLabels[consts.NVIDIADriverOwnerLabel],
		oldLabels[upgrade.GetUpgradeStateLabelKey()] != newLabels[upgrade.GetUpgradeStateLabelKey()],
		oldLabels[upgrade.GetUpgradeSkipNodeLabelKey()] != newLabels[upgrade.GetUpgradeSkipNodeLabelKey()]
}

// shouldReconcileClusterPolicyOnNodeDeletion reports whether deleting a Node
// can affect ClusterPolicy rendering or aggregate NVIDIADriver upgrade status.
func shouldReconcileClusterPolicyOnNodeDeletion(labels map[string]string) bool {
	_, hasOSTreeLabel := labels[nfdOSTreeVersionLabelKey]
	return (hasGPULabels(labels) && hasOSTreeLabel) || labels[consts.NVIDIADriverOwnerLabel] != ""
}

// watchNodeModeAdmission requeues ClusterPolicies when the node-mode policy or its
// binding changes so reconciliation can restore the desired configuration.
// Each watch is registered only if the API server serves that resource kind.
func (r *ClusterPolicyReconciler) watchNodeModeAdmission(c controller.Controller, mgr ctrl.Manager) error {
	mapFn := func(ctx context.Context, _ client.Object) []reconcile.Request {
		return r.enqueueAllClusterPolicies(ctx)
	}
	filter := predicate.NewTypedPredicateFuncs(func(object client.Object) bool {
		return object.GetName() == allocator.NodeModePolicyName
	})

	for _, object := range []client.Object{&admissionv1.ValidatingAdmissionPolicy{}, &admissionv1.ValidatingAdmissionPolicyBinding{}} {
		gvk, err := apiutil.GVKForObject(object, mgr.GetScheme())
		if err != nil {
			return err
		}
		if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); meta.IsNoMatchError(err) {
			continue
		} else if err != nil {
			return err
		}
		if err := c.Watch(source.Kind(mgr.GetCache(), object, handler.TypedEnqueueRequestsFromMapFunc(mapFn), filter)); err != nil {
			return err
		}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClusterPolicyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Create a new controller
	c, err := controller.New("clusterpolicy-controller", mgr, controller.Options{Reconciler: newLoggingReconciler(r), MaxConcurrentReconciles: 1,
		RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](minDelayCR, maxDelayCR)})
	if err != nil {
		return err
	}

	r.clusterPolicyCtrl.operatorMetrics = r.OperatorMetrics

	// initialize condition updater
	r.conditionUpdater = conditions.NewClusterPolicyUpdater(mgr.GetClient())
	r.recorder = mgr.GetEventRecorder("nvidia-gpu-operator")

	// Watch for changes to primary resource ClusterPolicy
	err = c.Watch(source.Kind(
		mgr.GetCache(),
		&gpuv1.ClusterPolicy{},
		&handler.TypedEnqueueRequestForObject[*gpuv1.ClusterPolicy]{},
		predicate.TypedGenerationChangedPredicate[*gpuv1.ClusterPolicy]{},
	),
	)
	if err != nil {
		return err
	}

	// Watch for changes to Node labels and requeue the owner ClusterPolicy
	err = addWatchNewGPUNode(r, c, mgr)
	if err != nil {
		return err
	}
	if err := r.watchNodeModeAdmission(c, mgr); err != nil {
		return fmt.Errorf("watch node-mode admission resources: %w", err)
	}

	// Watch owned DaemonSets and requeue the owner ClusterPolicy. The predicate drops
	// status updates that do not change the readiness result the reconciler computes,
	// so one pod becoming ready on one node does not enqueue a full pass.
	err = c.Watch(
		source.Kind(mgr.GetCache(),
			&appsv1.DaemonSet{},
			handler.TypedEnqueueRequestForOwner[*appsv1.DaemonSet](mgr.GetScheme(), mgr.GetRESTMapper(), &gpuv1.ClusterPolicy{},
				handler.OnlyControllerOwner()),
			operatorpredicate.DaemonSetWatchPredicate(),
		),
	)
	if err != nil {
		return err
	}

	// GPUCluster initialization and removal can change the effective host root.
	gpuClusterMapFn := func(ctx context.Context, _ *nvidiav1alpha1.GPUCluster) []reconcile.Request {
		return r.enqueueAllClusterPolicies(ctx)
	}
	err = c.Watch(source.Kind(
		mgr.GetCache(),
		&nvidiav1alpha1.GPUCluster{},
		handler.TypedEnqueueRequestsFromMapFunc(gpuClusterMapFn),
		predicate.Or(predicate.TypedGenerationChangedPredicate[*nvidiav1alpha1.GPUCluster]{}, sourceAdoptionPredicate[*nvidiav1alpha1.GPUCluster]()),
	))
	if err != nil {
		return err
	}

	// Add an index key which allows our reconciler to quickly look up DaemonSets owned by it.
	//
	// (cdesiniotis) Ideally we could duplicate this index for all the k8s objects
	// that ClusterPolicy manages, that way, we could easily restrict the ClusterPolicy
	// controller to only update / delete objects it owns. Unfortunately, the
	// underlying implementation of the index does not support generic container types
	// (i.e. unstructured.Unstructured{}). For additional details, see the comment in
	// the last link of the below call stack:
	// IndexField(): https://github.com/kubernetes-sigs/controller-runtime/blob/main/pkg/cache/informer_cache.go#L204
	//   GetInformer(): https://github.com/kubernetes-sigs/controller-runtime/blob/main/pkg/cache/informer_cache.go#L168
	//     GVKForObject(): https://github.com/kubernetes-sigs/controller-runtime/blob/main/pkg/client/apiutil/apimachinery.go#L113
	if err := mgr.GetFieldIndexer().IndexField(ctx, &appsv1.DaemonSet{}, clusterPolicyControllerIndexKey, func(rawObj client.Object) []string {
		ds := rawObj.(*appsv1.DaemonSet)
		owner := metav1.GetControllerOf(ds)
		if owner == nil {
			return nil
		}
		if owner.APIVersion != gpuv1.SchemeGroupVersion.String() || owner.Kind != "ClusterPolicy" {
			return nil
		}
		return []string{owner.Name}
	}); err != nil {
		return fmt.Errorf("failed to add index key: %w", err)
	}

	return nil
}
