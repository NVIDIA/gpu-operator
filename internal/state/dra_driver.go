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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/image"
)

const (
	// draDriverImageEnvName is the fallback env var for the DRA driver image when the
	// CR does not specify repository/image/version.
	draDriverImageEnvName = "DRA_DRIVER_IMAGE"
	// draValidatorImageEnvName is the env var for the gpu-operator image that ships the
	// nvidia-validator binary used by the kubelet-plugin driver-validation init container.
	draValidatorImageEnvName = "VALIDATOR_IMAGE"

	draGateAllAlpha           = "AllAlpha"
	draGateAllBeta            = "AllBeta"
	draGateMPSSupport         = "MPSSupport"
	draGatePassthroughSupport = "PassthroughSupport"

	draGPUContainerName                     = "gpus"
	draComputeDomainControllerContainerName = "compute-domain"
	draComputeDomainPluginContainerName     = "compute-domains"

	draIMEXLifecyclePerComputeDomain = "perComputeDomain"
	draIMEXLifecycleStatic           = "static"
	draIMEXLifecycleHostManaged      = "hostManaged"

	// Default gRPC health service ports of the kubelet-plugin containers, matching the
	// upstream k8s-dra-driver-gpu Helm chart.
	defaultGPUsHealthcheckPort           = int32(51516)
	defaultComputeDomainsHealthcheckPort = int32(51515)

	// healthcheckPortEnvName is rendered from healthcheck.port. kubeletPlugin.env is
	// appended after it and the last duplicate wins, so a user entry would move the
	// health service away from both the port validation and its probes, which keep
	// the spec port.
	healthcheckPortEnvName = "HEALTHCHECK_PORT"
)

// resolveHealthcheckPort returns the spec-provided health service port, or the
// container's default when unset; -1 (disabled) omits the probes at render time.
func resolveHealthcheckPort(hc *nvidiav1alpha1.DRADriverHealthcheckSpec, defaultPort int32) int32 {
	if hc != nil && hc.Enabled != nil && !*hc.Enabled {
		return -1
	}
	if hc != nil && hc.Port != nil {
		return *hc.Port
	}
	return defaultPort
}

// validateHealthcheckPorts rejects a GPUCluster whose two kubelet-plugin containers
// would bind the same gRPC health port. Both containers share the pod's network
// namespace, so the second bind fails with EADDRINUSE and that container crash-loops;
// which one loses is a startup race. The check runs on resolved ports so a user who
// sets only one port to the other container's default is caught too. A port <= 0
// means the health service is disabled, so no bind happens.
func validateHealthcheckPorts(computeDomainsEnabled bool, gpusPort, computeDomainsPort int32) error {
	if !computeDomainsEnabled || gpusPort <= 0 || gpusPort != computeDomainsPort {
		return nil
	}
	return fmt.Errorf("spec.draDriver.gpus.kubeletPlugin.healthcheck.port and "+
		"spec.draDriver.computeDomains.kubeletPlugin.healthcheck.port must differ "+
		"when computeDomains is enabled; both resolve to %d", gpusPort)
}

// validateKubeletPluginEnv rejects a GPUCluster whose kubeletPlugin.env sets
// HEALTHCHECK_PORT (see healthcheckPortEnvName). The gpus container is always
// rendered, so its env is always checked: the probe mismatch breaks it even without
// a collision. The compute-domains container is only rendered when enabled.
func validateKubeletPluginEnv(computeDomainsEnabled bool, gpusEnv, computeDomainsEnv []nvidiav1.EnvVar) error {
	type envList struct {
		field string
		env   []nvidiav1.EnvVar
	}
	lists := []envList{{"spec.draDriver.gpus.kubeletPlugin.env", gpusEnv}}
	if computeDomainsEnabled {
		lists = append(lists, envList{"spec.draDriver.computeDomains.kubeletPlugin.env", computeDomainsEnv})
	}

	for _, l := range lists {
		for _, e := range l.env {
			if e.Name == healthcheckPortEnvName {
				return fmt.Errorf("%s must not set %s; it is managed by the operator "+
					"(use the healthcheck.port field for the health service port)", l.field, healthcheckPortEnvName)
			}
		}
	}
	return nil
}

type stateDRADriver struct {
	stateSkel
}

var _ State = (*stateDRADriver)(nil)

func NewStateDRADriver(
	k8sClient client.Client,
	namespace string,
	scheme *runtime.Scheme,
	manifestDir string) (State, error) {

	skel, err := newStateSkel(k8sClient, namespace, scheme, manifestDir,
		"state-dra-driver", "NVIDIA DRA driver deployed in the cluster")
	if err != nil {
		return nil, err
	}
	return &stateDRADriver{stateSkel: skel}, nil
}

func (s *stateDRADriver) Sync(ctx context.Context, customResource any, infoCatalog InfoCatalog) (SyncState, error) {
	cr, ok := customResource.(*nvidiav1alpha1.GPUCluster)
	if !ok {
		return SyncStateError, fmt.Errorf("GPUCluster CR not provided as input to Sync()")
	}

	objs, err := s.getManifestObjects(ctx, cr, infoCatalog)
	if err != nil {
		// A rollout error leaves the previous plugin running. Repair its admission
		// controls without applying any workload changes from the rejected spec.
		var controls []*unstructured.Unstructured
		for _, obj := range objs {
			switch obj.GroupVersionKind() {
			case admissionv1.SchemeGroupVersion.WithKind("ValidatingAdmissionPolicy"),
				admissionv1.SchemeGroupVersion.WithKind("ValidatingAdmissionPolicyBinding"):
				controls = append(controls, obj)
			}
		}
		if len(controls) > 0 {
			_, syncErr := s.syncObjects(ctx, cr, controls)
			err = errors.Join(err, syncErr)
		}
		return SyncStateNotReady, fmt.Errorf("failed to create k8s objects from manifests: %w", err)
	}

	if len(objs) == 0 {
		// The gpus capability renders unconditionally, so an empty render indicates a
		// bug (e.g. missing manifests); surface it rather than reporting ready.
		return SyncStateNotReady, fmt.Errorf("no objects rendered for the DRA driver state")
	}

	status, err := s.syncObjects(ctx, cr, objs)
	if err != nil || status != SyncStateNotReady {
		return status, err
	}
	return status, s.draOperandFailure(ctx, cr.Spec.DRADriver.IsComputeDomainsEnabled())
}

// Read the driver's termination message so GPUCluster status explains a failed
// startup even while Kubernetes is backing off the next restart.
func (s *stateDRADriver) draOperandFailure(ctx context.Context, computeDomainsEnabled bool) error {
	var pods corev1.PodList
	if err := s.client.List(ctx, &pods,
		client.InNamespace(s.namespace),
		client.MatchingLabels{"app.kubernetes.io/name": "nvidia-dra-driver"},
	); err != nil {
		return fmt.Errorf("failed to list DRA driver pods in namespace %q: %w", s.namespace, err)
	}

	// Keep the reported failure stable when multiple pods are failing.
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, pod := range pods.Items {
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			checkComputeDomain := computeDomainsEnabled &&
				(status.Name == draComputeDomainControllerContainerName || status.Name == draComputeDomainPluginContainerName)
			if status.Name != draGPUContainerName && !checkComputeDomain {
				continue
			}
			terminated := status.State.Terminated
			if waiting := status.State.Waiting; waiting != nil && waiting.Reason == "CrashLoopBackOff" {
				terminated = status.LastTerminationState.Terminated
			}
			if terminated == nil || terminated.ExitCode == 0 {
				continue
			}
			message := strings.TrimSpace(terminated.Message)
			if lastLine := strings.LastIndexByte(message, '\n'); lastLine >= 0 {
				message = strings.TrimSpace(message[lastLine+1:])
			}
			if message == "" {
				message = terminated.Reason
			}
			return fmt.Errorf("DRA driver container %s in pod %s exited with code %d: %s",
				status.Name, pod.Name, terminated.ExitCode, message)
		}
	}
	return nil
}

func (s *stateDRADriver) GetWatchSources(mgr ctrlManager) map[string]SyncingSource {
	return gpuClusterDaemonSetSource(mgr)
}

func (s *stateDRADriver) getManifestObjects(ctx context.Context, cr *nvidiav1alpha1.GPUCluster, infoCatalog InfoCatalog) ([]*unstructured.Unstructured, error) {
	apiVersion, err := draResourceAPIVersion(infoCatalog)
	if err != nil {
		return nil, fmt.Errorf("failed to get DRA resource apiVersion: %w", err)
	}

	draDriverSpec, err := getDRADriverSpec(&cr.Spec.DRADriver)
	if err != nil {
		return nil, fmt.Errorf("failed to construct DRA driver spec: %w", err)
	}

	hostPaths := cr.Spec.HostPaths
	daemonsets := cr.Spec.Daemonsets
	openshiftVersion, err := clusterOpenshiftVersion(infoCatalog)
	if err != nil {
		return nil, fmt.Errorf("failed to get OpenShift version: %w", err)
	}

	gpusHealthcheckPort := resolveHealthcheckPort(
		cr.Spec.DRADriver.GPUs.KubeletPlugin.Healthcheck, defaultGPUsHealthcheckPort)
	computeDomainsHealthcheckPort := resolveHealthcheckPort(
		cr.Spec.DRADriver.ComputeDomains.KubeletPlugin.Healthcheck, defaultComputeDomainsHealthcheckPort)
	if err := validateHealthcheckPorts(cr.Spec.DRADriver.IsComputeDomainsEnabled(),
		gpusHealthcheckPort, computeDomainsHealthcheckPort); err != nil {
		return nil, fmt.Errorf("invalid DRA driver healthcheck configuration: %w", err)
	}
	if err := validateKubeletPluginEnv(cr.Spec.DRADriver.IsComputeDomainsEnabled(),
		cr.Spec.DRADriver.GPUs.KubeletPlugin.Env, cr.Spec.DRADriver.ComputeDomains.KubeletPlugin.Env); err != nil {
		return nil, fmt.Errorf("invalid DRA driver kubelet-plugin env configuration: %w", err)
	}

	renderData := &draDriverRenderData{
		DRADriver:                     draDriverSpec,
		HostPaths:                     &hostPaths,
		Daemonsets:                    &daemonsets,
		Namespace:                     s.namespace,
		OpenshiftVersion:              openshiftVersion,
		DeviceClassAPIVersion:         apiVersion,
		FeatureGates:                  cr.Spec.DRADriver.FeatureGates,
		GPUsHealthcheckPort:           gpusHealthcheckPort,
		ComputeDomainsHealthcheckPort: computeDomainsHealthcheckPort,
	}
	if cr.Spec.GPUConfigManager != nil {
		renderData.GPUConfigGateEnv = dedupeEnv(cr.Spec.GPUConfigManager.Env)
	}

	// The operator needs these two gates to render MPS RBAC and VFIO mounts.
	// The driver validates feature gate dependencies and its own startup settings.
	gpuEnv := cr.Spec.DRADriver.GPUs.KubeletPlugin.Env
	gpuGates, err := resolveDRAFeatureGates(gpuEnv, cr.Spec.DRADriver.FeatureGates)
	if err != nil {
		return nil, fmt.Errorf("GPU kubelet plugin: %w", err)
	}
	renderData.MPSSupport = draFeatureGateEnabled(gpuGates, draGateMPSSupport, draGateAllAlpha, false)
	renderData.PassthroughSupport = draFeatureGateEnabled(gpuGates, draGatePassthroughSupport, draGateAllAlpha, false)

	objects, err := s.renderObjects(ctx, renderData)
	if err != nil {
		return nil, err
	}
	return objects, applyDaemonSetRollout(objects, &cr.Spec.Daemonsets)
}

// getDRADriverSpec builds the render-time DRA driver spec, resolving the DRA driver
// image (from the CR, falling back to DRA_DRIVER_IMAGE) and the init-container image
// (the gpu-operator image carrying nvidia-validator, from VALIDATOR_IMAGE).
func getDRADriverSpec(spec *nvidiav1alpha1.DRADriverSpec) (*draDriverSpec, error) {
	if (spec.Repository != "" || spec.Version != "") && strings.ContainsAny(spec.Image, ":@") {
		return nil, fmt.Errorf("invalid DRA driver image specification: repository and version must be empty when image contains a tag or digest")
	}
	lifecycle, err := resolveIMEXDaemonLifecycle(spec)
	if err != nil {
		return nil, err
	}
	imagePath, err := image.ImagePath(spec.Repository, spec.Image, spec.Version, draDriverImageEnvName)
	if err != nil {
		return nil, fmt.Errorf("failed to construct DRA driver image path: %w", err)
	}

	initImagePath, err := image.ImagePath("", "", "", draValidatorImageEnvName)
	if err != nil {
		return nil, fmt.Errorf("failed to construct DRA driver validator image path: %w", err)
	}

	managesIMEXDaemons := lifecycle == draIMEXLifecyclePerComputeDomain || lifecycle == draIMEXLifecycleStatic
	// Unknown lifecycles fail at driver startup, before the operands use these gates.
	if managesIMEXDaemons || lifecycle == draIMEXLifecycleHostManaged {
		if err := validateComputeDomainFeatureGateAgreement(spec, lifecycle); err != nil {
			return nil, err
		}
	}

	resourceRequirements := []*nvidiav1.ResourceRequirements{
		spec.GPUs.KubeletPlugin.Resources,
	}
	if spec.IsComputeDomainsEnabled() {
		resourceRequirements = append(resourceRequirements, spec.ComputeDomains.KubeletPlugin.Resources)
	}

	return &draDriverSpec{
		Spec:                   spec,
		ImagePath:              imagePath,
		InitImagePath:          initImagePath,
		InitContainerResources: maxResourceRequirements(resourceRequirements...),
		IMEXDaemonLifecycle:    lifecycle,
		ManagesIMEXDaemons:     managesIMEXDaemons,
	}, nil
}

// resolveDRAFeatureGates treats an operand's FEATURE_GATES override
// as a complete replacement for the generated gate list.
func resolveDRAFeatureGates(env []nvidiav1.EnvVar, defaults map[string]bool) (map[string]bool, error) {
	value, set := lastEnvValue(env, "FEATURE_GATES")
	if !set {
		return defaults, nil
	}
	if strings.Contains(value, "$(") {
		return nil, fmt.Errorf("FEATURE_GATES must be a literal value so the operator can determine its effective gates")
	}
	gates := map[string]bool{}
	for entry := range strings.SplitSeq(value, ",") {
		if entry == "" {
			continue
		}
		gate, raw, found := strings.Cut(entry, "=")
		enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
		gate = strings.TrimSpace(gate)
		if !found || gate == "" || err != nil {
			return nil, fmt.Errorf("invalid FEATURE_GATES entry %q; expected name=true or name=false", entry)
		}
		gates[gate] = enabled
	}
	return gates, nil
}

// validateComputeDomainFeatureGateAgreement checks the gates that affect the
// protocol between operands. Both processes can start with incompatible values.
func validateComputeDomainFeatureGateAgreement(spec *nvidiav1alpha1.DRADriverSpec, lifecycle string) error {
	domains := spec.ComputeDomains
	controllerGates, err := resolveDRAFeatureGates(domains.Controller.Env, spec.FeatureGates)
	if err != nil {
		return fmt.Errorf("ComputeDomain controller: %w", err)
	}
	pluginGates, err := resolveDRAFeatureGates(domains.KubeletPlugin.Env, spec.FeatureGates)
	if err != nil {
		return fmt.Errorf("ComputeDomain kubelet plugin: %w", err)
	}

	const reservations = "ComputeDomainChannelReservations"
	if draFeatureGateEnabled(controllerGates, reservations, draGateAllAlpha, false) !=
		draFeatureGateEnabled(pluginGates, reservations, draGateAllAlpha, false) {
		return fmt.Errorf("%s must match on the ComputeDomain controller and kubelet plugin", reservations)
	}

	// A plugin with cliques enabled can still read legacy status. In host-managed
	// mode the controller publishes no clique status.
	const cliques = "ComputeDomainCliques"
	if lifecycle != draIMEXLifecycleHostManaged && draFeatureGateEnabled(controllerGates, cliques, draGateAllBeta, true) &&
		!draFeatureGateEnabled(pluginGates, cliques, draGateAllBeta, true) {
		return fmt.Errorf("%s must be enabled on the ComputeDomain kubelet plugin when enabled on the controller", cliques)
	}
	return nil
}

// draFeatureGateEnabled gives an explicit gate setting precedence over its
// AllAlpha or AllBeta group and uses the driver default when neither is set.
func draFeatureGateEnabled(gates map[string]bool, name, group string, defaultEnabled bool) bool {
	if enabled, exists := gates[name]; exists {
		return enabled
	}
	if enabled, exists := gates[group]; exists {
		return enabled
	}
	return defaultEnabled
}

// resolveIMEXDaemonLifecycle chooses one lifecycle for both operands and their shared resources.
func resolveIMEXDaemonLifecycle(spec *nvidiav1alpha1.DRADriverSpec) (string, error) {
	if !spec.IsComputeDomainsEnabled() {
		return "", nil
	}
	controllerEnv := spec.ComputeDomains.Controller.Env
	pluginEnv := spec.ComputeDomains.KubeletPlugin.Env
	for _, operand := range []struct {
		name string
		env  []nvidiav1.EnvVar
	}{
		{"controller", controllerEnv},
		{"kubelet plugin", pluginEnv},
	} {
		for _, key := range []string{"IMEX_DAEMON_LIFECYCLE", "IMEX_MODE", "IMEX_ISOLATION"} {
			value, _ := lastEnvValue(operand.env, key)
			if strings.Contains(value, "$(") {
				return "", fmt.Errorf("%s on the ComputeDomain %s must be a literal value", key, operand.name)
			}
		}
		// Legacy channel isolation would silently fall back to the shared channel.
		if isolation, _ := lastEnvValue(operand.env, "IMEX_ISOLATION"); isolation != "" && isolation != "domain" {
			return "", fmt.Errorf("unsupported IMEX_ISOLATION %q on the ComputeDomain %s. Remove it and use ComputeDomainChannelReservations and ComputeDomain spec.channels for channel isolation", isolation, operand.name)
		}
	}

	controller, _ := lastEnvValue(controllerEnv, "IMEX_DAEMON_LIFECYCLE")
	plugin, _ := lastEnvValue(pluginEnv, "IMEX_DAEMON_LIFECYCLE")
	if controller != "" && plugin != "" && controller != plugin {
		return "", fmt.Errorf("conflicting IMEX_DAEMON_LIFECYCLE overrides on the ComputeDomain controller and kubelet plugin; set IMEX_DAEMON_LIFECYCLE to the same value on both operands")
	}
	if controller != "" {
		return controller, nil
	}
	if plugin != "" {
		return plugin, nil
	}

	// Preserve host-managed installations that used operand env with DRA v0.5.1.
	controllerMode, _ := lastEnvValue(controllerEnv, "IMEX_MODE")
	pluginMode, _ := lastEnvValue(pluginEnv, "IMEX_MODE")
	// Reject invalid modes before either operand can roll out with a different lifecycle.
	for _, operand := range []struct {
		name string
		mode string
	}{
		{"controller", controllerMode},
		{"kubelet plugin", pluginMode},
	} {
		switch operand.mode {
		case "", "driverManaged", draIMEXLifecycleHostManaged:
		default:
			return "", fmt.Errorf("invalid IMEX_MODE %q on the ComputeDomain %s; expected driverManaged or hostManaged", operand.mode, operand.name)
		}
	}
	if controllerMode != draIMEXLifecycleHostManaged && pluginMode != draIMEXLifecycleHostManaged {
		return draIMEXLifecyclePerComputeDomain, nil
	}
	if controllerMode != "" && pluginMode != "" && controllerMode != pluginMode {
		return "", fmt.Errorf("conflicting IMEX_MODE overrides on the ComputeDomain controller and kubelet plugin; set IMEX_DAEMON_LIFECYCLE to the same value on both operands")
	}
	return draIMEXLifecycleHostManaged, nil
}

// lastEnvValue returns the last matching entry, following Kubernetes precedence.
func lastEnvValue(env []nvidiav1.EnvVar, key string) (string, bool) {
	for _, entry := range slices.Backward(env) {
		if entry.Name == key {
			return entry.Value, true
		}
	}
	return "", false
}

func maxResourceRequirements(requirements ...*nvidiav1.ResourceRequirements) *nvidiav1.ResourceRequirements {
	result := &nvidiav1.ResourceRequirements{}

	for _, requirement := range requirements {
		if requirement == nil {
			continue
		}
		result.Requests = maxResourceList(result.Requests, requirement.Requests)
		result.Limits = maxResourceList(result.Limits, requirement.Limits)
	}

	// A request-only container can have a larger request than another container's
	// explicit limit. Keep the merged requirement valid without adding limits for
	// resources that were unbounded in every source container.
	for name, request := range result.Requests {
		limit, ok := result.Limits[name]
		if ok && request.Cmp(limit) > 0 {
			result.Limits[name] = request.DeepCopy()
		}
	}

	if len(result.Requests) == 0 && len(result.Limits) == 0 {
		return nil
	}
	return result
}

func maxResourceList(resourceLists ...corev1.ResourceList) corev1.ResourceList {
	var result corev1.ResourceList

	for _, resourceList := range resourceLists {
		for name, quantity := range resourceList {
			current, ok := result[name]
			if ok && quantity.Cmp(current) <= 0 {
				continue
			}
			if result == nil {
				result = corev1.ResourceList{}
			}
			result[name] = quantity.DeepCopy()
		}
	}

	return result
}
