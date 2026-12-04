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
	"errors"
	"fmt"
	"maps"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/controllers/clusterinfo"
	"github.com/NVIDIA/gpu-operator/internal/conditions"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/state"
	"github.com/NVIDIA/gpu-operator/internal/validator"
)

// defaultHostRoot is the host root mounted into the driver daemonset. It is
// hard-coded to "/" to avoid a cross-CR dependency; only the legacy
// ClusterPolicy-only path reads spec.hostPaths.rootFS instead.
// TODO: support a custom host root via a new NVIDIADriver API field or an
// operator environment variable.
const defaultHostRoot = "/"

// NVIDIADriverReconciler reconciles a NVIDIADriver object
type NVIDIADriverReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	ClusterInfo clusterinfo.Interface
	Namespace   string

	stateManager          state.Manager
	nodeSelectorValidator validator.Validator
	conditionUpdater      conditions.Updater
}

//+kubebuilder:rbac:groups=nvidia.com,resources=nvidiadrivers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=nvidia.com,resources=nvidiadrivers/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=nvidia.com,resources=nvidiadrivers/finalizers,verbs=update
//+kubebuilder:rbac:groups=nvidia.com,resources=gpuclusters,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the NVIDIADriver object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.8.3/pkg/reconcile
func (r *NVIDIADriverReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.V(consts.LogLevelInfo).Info("Reconciling NVIDIADriver")

	// Get the NvidiaDriver instance from this request
	instance := &nvidiav1alpha1.NVIDIADriver{}
	if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			return reconcile.Result{}, nil
		}
		wrappedErr := fmt.Errorf("error getting NVIDIADriver object: %w", err)
		logger.Error(err, "error getting NVIDIADriver object")
		instance.Status.State = nvidiav1alpha1.NotReady
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, wrappedErr.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		// Error reading the object - requeue the request.
		return reconcile.Result{}, wrappedErr
	}
	if instance.HasDeletionTimestamp() {
		return reconcile.Result{}, nil
	}

	// Resolve the active cluster configuration (ClusterPolicy, GPUCluster, or both).
	clusterPolicy, gpuCluster, err := resolveActiveConfig(ctx, r.Client)
	if err != nil {
		logger.Error(err, "error resolving active cluster configuration")
		instance.Status.State = nvidiav1alpha1.NotReady
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		return reconcile.Result{}, err
	}

	// A ClusterPolicy that does not delegate its driver via useNvidiaDriverCRD
	// disables reconciliation even when a GPUCluster exists, since DRA requires
	// driver management through NVIDIADriver CRs.
	if clusterPolicy != nil && !clusterPolicy.Spec.Driver.UseNvidiaDriverCRDType() {
		msg := "useNvidiaDriverCRD is not enabled in ClusterPolicy"
		logger.V(consts.LogLevelWarning).Info("NVIDIADriver reconciliation skipped", "reason", msg)
		instance.Status.State = nvidiav1alpha1.Disabled
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.Reconciled, msg); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		return reconcile.Result{}, nil
	}

	hostRoot := defaultHostRoot
	if clusterPolicy != nil && gpuCluster == nil {
		hostRoot = clusterPolicy.Spec.HostPaths.RootFS
	}

	// Create a new InfoCatalog which is a generic interface for passing information to state managers
	infoCatalog := state.NewInfoCatalog()

	// Add an entry for ClusterInfo, which was collected before the NVIDIADriver controller was started
	infoCatalog.Add(state.InfoTypeClusterInfo, r.ClusterInfo)

	// Add the host root, which is needed to deploy the driver daemonset
	infoCatalog.Add(state.InfoTypeHostRoot, hostRoot)

	// Verify the nodeSelector configured for this NVIDIADriver instance does
	// not conflict with any other instances. This ensures only one driver
	// is deployed per GPU node.
	if err := r.nodeSelectorValidator.Validate(ctx, instance); err != nil {
		logger.Error(err, "nodeSelector validation failed")
		instance.Status.State = nvidiav1alpha1.NotReady
		conditionReason := conditions.ConflictingNodeSelector
		if errors.Is(err, validator.ErrMultipleDefaultNVIDIADrivers) {
			conditionReason = conditions.ReconcileFailed
		}
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditionReason, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		return reconcile.Result{}, nil
	}

	if instance.Spec.UsePrecompiledDrivers() && (instance.Spec.IsGDSEnabled() || instance.Spec.IsGDRCopyEnabled()) {
		err := errors.New("GPUDirect Storage driver (nvidia-fs) and/or GDRCopy driver is not supported along with pre-compiled NVIDIA drivers")
		logger.Error(err, "unsupported driver combination detected")
		instance.Status.State = nvidiav1alpha1.NotReady
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		return reconcile.Result{}, nil
	}

	if instance.Spec.IsOpenKernelModulesRequired() && instance.Spec.KernelModuleType == "proprietary" {
		err := fmt.Errorf("GPUDirect Storage driver '%s' requires NVIDIA open kernel modules and cannot be used with 'kernelModuleType=proprietary'. Set 'kernelModuleType=open', or use 'kernelModuleType=auto' to let the driver container select the module type based on the GPU and driver branch", instance.Spec.GPUDirectStorage.Version)
		logger.Error(err, "unsupported driver combination detected")
		instance.Status.State = nvidiav1alpha1.NotReady
		if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, err.Error()); condErr != nil {
			logger.Error(condErr, "failed to set condition")
		}
		return reconcile.Result{}, nil
	}

	// ensure that the specified K8s secret actually exists in the operator namespace
	secretName := instance.Spec.SecretEnv
	if len(secretName) > 0 {
		key := client.ObjectKey{Namespace: r.Namespace, Name: secretName}
		// Only the metadata is needed here, so this check does not cache full Secret objects.
		secret := &metav1.PartialObjectMetadata{}
		secret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		if err := r.Get(ctx, key, secret); err != nil {
			logger.Error(err, "failed to get secret")
			instance.Status.State = nvidiav1alpha1.NotReady
			if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, err.Error()); condErr != nil {
				logger.Error(condErr, "failed to set condition")
			}
			// A missing Secret is picked up by the Secret watch; retry anything else.
			if !apierrors.IsNotFound(err) {
				return reconcile.Result{}, err
			}
			return reconcile.Result{}, nil
		}
	}

	// Sync state and update status
	managerStatus := r.stateManager.SyncState(ctx, instance, infoCatalog)

	// update CR status
	if err := r.updateCrStatus(ctx, instance, managerStatus); err != nil {
		return ctrl.Result{}, err
	}

	if managerStatus.Status != state.SyncStateReady {
		logger.Info("NVIDIADriver instance is not ready")
		var errorInfo error
		for _, result := range managerStatus.StatesStatus {
			if result.Status != state.SyncStateReady && result.ErrInfo != nil {
				errorInfo = result.ErrInfo
				if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.ReconcileFailed, fmt.Sprintf("Error syncing state %s: %v", result.StateName, errorInfo.Error())); condErr != nil {
					logger.Error(condErr, "failed to set condition")
				}
				break
			}
		}
		// if no errors are reported from any state, then we would be waiting on driver daemonset pods
		if errorInfo == nil {
			if condErr := r.conditionUpdater.SetConditionsError(ctx, instance, conditions.DriverNotReady, "Waiting for driver pod to be ready"); condErr != nil {
				logger.Error(condErr, "failed to set condition")
			}
		}
		return reconcile.Result{RequeueAfter: time.Second * 5}, nil
	}

	if condErr := r.conditionUpdater.SetConditionsReady(ctx, instance, conditions.Reconciled, "All resources have been successfully reconciled"); condErr != nil {
		logger.Error(condErr, "failed to set condition")
		return ctrl.Result{}, condErr
	}
	return reconcile.Result{}, nil
}

func (r *NVIDIADriverReconciler) updateCrStatus(
	ctx context.Context, cr *nvidiav1alpha1.NVIDIADriver, status state.Results) error {
	reqLogger := log.FromContext(ctx)
	desiredState := nvidiav1alpha1.State(status.Status)

	// Keep the reconcile object in sync with the status about to be persisted.
	// The condition updater is invoked immediately after this function and uses
	// cr.Status.State when writing an error condition. Without this assignment,
	// it can overwrite the new state with the value that was present when this
	// reconcile started.
	cr.Status.State = desiredState

	// Fetch latest instance and update state to avoid version mismatch
	instance := &nvidiav1alpha1.NVIDIADriver{}
	err := r.Get(ctx, types.NamespacedName{Name: cr.Name}, instance)
	if err != nil {
		reqLogger.Error(err, "Failed to get NVIDIADriver instance for status update")
		return err
	}

	// Update global State
	if instance.Status.State == desiredState {
		return nil
	}
	instance.Status.State = desiredState

	// send status update request to k8s API
	reqLogger.V(consts.LogLevelInfo).Info("Updating CR Status", "Status", instance.Status)
	err = r.Status().Update(ctx, instance)
	if err != nil {
		reqLogger.Error(err, "Failed to update CR status")
		return err
	}
	return nil
}

// enqueueAllNVIDIADrivers lists all NVIDIADriver instances in the cluster and enqueues a reconcile
// request for each instance. This is used to trigger reconciliation for all NVIDIADriver instances
// when a relevant event occurs (e.g. ClusterPolicy/NVIDIADriver update, node label change, etc).
func (r *NVIDIADriverReconciler) enqueueAllNVIDIADrivers(ctx context.Context) []reconcile.Request {
	logger := log.FromContext(ctx)
	list := &nvidiav1alpha1.NVIDIADriverList{}

	err := r.List(ctx, list)
	if err != nil {
		logger.Error(err, "Unable to list NVIDIADriver resources")
		return []reconcile.Request{}
	}

	reconcileRequests := make([]reconcile.Request, 0, len(list.Items))
	for _, nvidiaDriver := range list.Items {
		reconcileRequests = append(reconcileRequests,
			reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nvidiaDriver.GetName(),
					Namespace: nvidiaDriver.GetNamespace(),
				},
			})
	}

	return reconcileRequests
}

// enqueueNVIDIADriversForSecret enqueues the NVIDIADriver instances whose
// spec.secretEnv refers to the given Secret in the operator namespace, so that
// creating, changing or deleting the Secret updates their status.
func (r *NVIDIADriverReconciler) enqueueNVIDIADriversForSecret(ctx context.Context, secret *metav1.PartialObjectMetadata) []reconcile.Request {
	if secret == nil || secret.GetNamespace() != r.Namespace {
		return nil
	}

	logger := log.FromContext(ctx)
	list := &nvidiav1alpha1.NVIDIADriverList{}
	if err := r.List(ctx, list); err != nil {
		logger.Error(err, "Unable to list NVIDIADriver resources")
		return nil
	}

	var reconcileRequests []reconcile.Request
	for _, nvidiaDriver := range list.Items {
		if nvidiaDriver.Spec.SecretEnv != secret.GetName() {
			continue
		}
		reconcileRequests = append(reconcileRequests,
			reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nvidiaDriver.GetName(),
					Namespace: nvidiaDriver.GetNamespace(),
				},
			})
	}

	return reconcileRequests
}

// enqueueNVIDIADriverReconcilers enqueues the NVIDIADriver that triggered the
// event and all current NVIDIADriver instances. The triggering object is
// included even for delete events so the NotFound reconcile path can clear
// stale node owner labels.
func (r *NVIDIADriverReconciler) enqueueNVIDIADriverReconcilers(ctx context.Context, driver *nvidiav1alpha1.NVIDIADriver) []reconcile.Request {
	requests := r.enqueueAllNVIDIADrivers(ctx)
	if driver != nil {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      driver.GetName(),
				Namespace: driver.GetNamespace(),
			},
		})
	}
	return dedupeReconcileRequests(requests)
}

// labelChanged reports whether the label was added, removed, or changed. An
// empty value and a missing label are different.
func labelChanged(oldLabels, newLabels map[string]string, key string) bool {
	oldValue, oldPresent := oldLabels[key]
	newValue, newPresent := newLabels[key]
	return oldValue != newValue || oldPresent != newPresent
}

// nvidiaDriverSelectorLabelsChanged reports whether a label used in the node
// selector of an NVIDIADriver changed. A node can enter another driver's pool
// even when its current owner is the default driver or it has no owner, so every
// selector is checked. includeDeleting selects whether NVIDIADrivers that are
// being deleted count: owner assignment ignores them, but the node selector
// conflict check does not.
func nvidiaDriverSelectorLabelsChanged(ctx context.Context, reader client.Reader, oldLabels, newLabels map[string]string, includeDeleting bool) (bool, error) {
	drivers := &nvidiav1alpha1.NVIDIADriverList{}
	if err := reader.List(ctx, drivers); err != nil {
		return false, err
	}
	for _, driver := range drivers.Items {
		if driver.HasDeletionTimestamp() && !includeDeleting {
			continue
		}
		for key := range driver.Spec.NodeSelector {
			if labelChanged(oldLabels, newLabels, key) {
				return true, nil
			}
		}
	}
	return false, nil
}

// nodeUpdateRequiresReconcile reports whether a Node label change can affect
// NVIDIADriver ownership, node pools, or node selector conflicts. Changes to
// other labels are ignored. If the NVIDIADriver lookup fails, the update passes
// the filter instead of being dropped here, and the event handler lists the
// NVIDIADrivers again to enqueue them.
func (r *NVIDIADriverReconciler) nodeUpdateRequiresReconcile(ctx context.Context, oldNode, newNode *corev1.Node) bool {
	oldLabels := oldNode.GetLabels()
	newLabels := newNode.GetLabels()
	oldHasGPU := hasGPULabels(oldLabels)
	newHasGPU := hasGPULabels(newLabels)
	if (!oldHasGPU && !newHasGPU) || maps.Equal(oldLabels, newLabels) {
		return false
	}

	logger := log.FromContext(ctx).WithValues("name", newNode.GetName())
	debugLogger := logger.V(consts.LogLevelDebug)
	if oldHasGPU != newHasGPU {
		debugLogger.Info("Node GPU labels changed")
		return true
	}
	for _, key := range state.DriverNodeLabelKeys() {
		if labelChanged(oldLabels, newLabels, key) {
			debugLogger.Info("Node label used by NVIDIADriver changed", "label", key)
			return true
		}
	}

	changed, err := nvidiaDriverSelectorLabelsChanged(ctx, r.Client, oldLabels, newLabels, true)
	if err != nil {
		logger.Error(err, "failed to list NVIDIADrivers for node label update")
		return true
	}
	if changed {
		debugLogger.Info("Node label used in an NVIDIADriver node selector changed")
	}
	return changed
}

func dedupeReconcileRequests(requests []reconcile.Request) []reconcile.Request {
	seen := map[types.NamespacedName]struct{}{}
	deduped := make([]reconcile.Request, 0, len(requests))
	for _, request := range requests {
		if _, ok := seen[request.NamespacedName]; ok {
			continue
		}
		seen[request.NamespacedName] = struct{}{}
		deduped = append(deduped, request)
	}
	return deduped
}

// SetupWithManager sets up the controller with the Manager.
func (r *NVIDIADriverReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Create state manager
	stateManager, err := state.NewManager(
		nvidiav1alpha1.NVIDIADriverCRDName,
		r.Namespace,
		mgr.GetClient(),
		mgr.GetScheme())
	if err != nil {
		return fmt.Errorf("error creating state manager: %v", err)
	}
	r.stateManager = stateManager

	// initialize validators
	r.nodeSelectorValidator = validator.NewNodeSelectorValidator(r.Client)

	// initialize condition updater
	r.conditionUpdater = conditions.NewNvDriverUpdater(mgr.GetClient())

	// Create a new NVIDIADriver controller
	c, err := controller.New("nvidia-driver-controller", mgr, controller.Options{
		Reconciler:              newLoggingReconciler(r),
		MaxConcurrentReconciles: 1,
		RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](minDelayCR, maxDelayCR),
	})
	if err != nil {
		return err
	}

	// Watch for changes to NVIDIADriver CRs. Whenever an event is generated for a NVIDIADriver CR,
	// enqueue a reconcile request for all NVIDIADriver instances.
	nvidiaDriverMapFn := func(ctx context.Context, driver *nvidiav1alpha1.NVIDIADriver) []reconcile.Request {
		return r.enqueueNVIDIADriverReconcilers(ctx, driver)
	}

	// Watch for changes to the primary resource NVIDIADriver
	err = c.Watch(source.Kind(
		mgr.GetCache(),
		&nvidiav1alpha1.NVIDIADriver{},
		handler.TypedEnqueueRequestsFromMapFunc(nvidiaDriverMapFn),
		predicate.TypedGenerationChangedPredicate[*nvidiav1alpha1.NVIDIADriver]{},
	),
	)
	if err != nil {
		return err
	}

	// Watch for changes to ClusterPolicy. Whenever an event is generated for ClusterPolicy, enqueue
	// a reconcile request for all NVIDIADriver instances.
	mapFn := func(ctx context.Context, _ *gpuv1.ClusterPolicy) []reconcile.Request {
		return r.enqueueAllNVIDIADrivers(ctx)
	}

	// Watch for changes to the Nodes. When a GPU node is added or deleted, or a label that
	// NVIDIADriver reconciliation reads changes, enqueue a reconcile request for all
	// NVIDIADriver instances. A label change can affect drivers that do not own the node,
	// for example when it creates or resolves a node selector conflict.
	nodeMapFn := func(ctx context.Context, _ *corev1.Node) []reconcile.Request {
		return r.enqueueAllNVIDIADrivers(ctx)
	}

	err = c.Watch(
		source.Kind(
			mgr.GetCache(),
			&gpuv1.ClusterPolicy{},
			handler.TypedEnqueueRequestsFromMapFunc(mapFn),
			predicate.TypedGenerationChangedPredicate[*gpuv1.ClusterPolicy]{},
		),
	)
	if err != nil {
		return err
	}

	// Watch GPUCluster: its existence gates the resource-allocation mode nodeSelector on the driver.
	gpuClusterMapFn := func(ctx context.Context, _ *nvidiav1alpha1.GPUCluster) []reconcile.Request {
		return r.enqueueAllNVIDIADrivers(ctx)
	}

	err = c.Watch(
		source.Kind(
			mgr.GetCache(),
			&nvidiav1alpha1.GPUCluster{},
			handler.TypedEnqueueRequestsFromMapFunc(gpuClusterMapFn),
			predicate.TypedGenerationChangedPredicate[*nvidiav1alpha1.GPUCluster]{},
		),
	)
	if err != nil {
		return err
	}

	nodePredicate := predicate.TypedFuncs[*corev1.Node]{
		CreateFunc: func(e event.TypedCreateEvent[*corev1.Node]) bool {
			labels := e.Object.GetLabels()
			return hasGPULabels(labels)
		},
		UpdateFunc: func(e event.TypedUpdateEvent[*corev1.Node]) bool {
			return r.nodeUpdateRequiresReconcile(ctx, e.ObjectOld, e.ObjectNew)
		},
		DeleteFunc: func(e event.TypedDeleteEvent[*corev1.Node]) bool {
			labels := e.Object.GetLabels()
			return hasGPULabels(labels)
		},
	}

	// Watch for changes to node labels
	err = c.Watch(
		source.Kind(mgr.GetCache(),
			&corev1.Node{},
			handler.TypedEnqueueRequestsFromMapFunc(nodeMapFn),
			nodePredicate,
		),
	)
	if err != nil {
		return err
	}

	// Watch Secrets in the operator namespace. Reconcile checks that the Secret named
	// in spec.secretEnv exists, so creating or deleting it must reconcile the drivers using it.
	// Only the metadata is watched, and the manager cache limits Secrets to the operator namespace.
	secretMapFn := func(ctx context.Context, secret *metav1.PartialObjectMetadata) []reconcile.Request {
		return r.enqueueNVIDIADriversForSecret(ctx, secret)
	}

	secretMetadata := &metav1.PartialObjectMetadata{}
	secretMetadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	err = c.Watch(
		source.Kind(mgr.GetCache(),
			secretMetadata,
			handler.TypedEnqueueRequestsFromMapFunc(secretMapFn),
		),
	)
	if err != nil {
		return err
	}

	// Watch for changes to secondary resources which each state manager manages
	watchSources := stateManager.GetWatchSources(mgr)
	for _, watchSource := range watchSources {
		err = c.Watch(
			watchSource,
		)
		if err != nil {
			return fmt.Errorf("error setting up Watch for source type %v: %w", watchSource, err)
		}
	}

	// Add an index key which allows our reconciler to quickly look up DaemonSets owned by an NVIDIADriver instance
	if err := mgr.GetFieldIndexer().IndexField(ctx, &appsv1.DaemonSet{}, consts.NVIDIADriverControllerIndexKey, func(rawObj client.Object) []string {
		ds := rawObj.(*appsv1.DaemonSet)
		owner := metav1.GetControllerOf(ds)
		if owner == nil {
			return nil
		}
		if owner.APIVersion != nvidiav1alpha1.SchemeGroupVersion.String() || owner.Kind != nvidiav1alpha1.NVIDIADriverCRDName {
			return nil
		}
		return []string{owner.Name}
	}); err != nil {
		return fmt.Errorf("failed to add index key: %w", err)
	}

	return nil
}
