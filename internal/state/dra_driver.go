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
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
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
		return SyncStateNotReady, fmt.Errorf("failed to create k8s objects from manifests: %w", err)
	}

	if len(objs) == 0 {
		// The gpus capability renders unconditionally, so an empty render indicates a
		// bug (e.g. missing manifests); surface it rather than reporting ready.
		return SyncStateNotReady, fmt.Errorf("no objects rendered for the DRA driver state")
	}

	return s.syncObjects(ctx, cr, objs)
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

	defaults, err := s.draEnvironmentDefaults(ctx, renderData)
	if err != nil {
		return nil, err
	}
	gpusEnv := expandDRAEnv(cr.Spec.DRADriver.GPUs.KubeletPlugin.Env, defaults["gpus"], false)
	gpusGates, err := resolveDRAFeatureGates(gpusEnv, cr.Spec.DRADriver.FeatureGates)
	if err != nil {
		return nil, fmt.Errorf("GPU kubelet plugin: %w", err)
	}
	if err := validateDRAFeatureGates(gpusGates); err != nil {
		return nil, fmt.Errorf("GPU kubelet plugin: %w", err)
	}
	renderData.MPSSupport = draAlphaGateEnabled(gpusGates, "MPSSupport")
	renderData.PassthroughSupport = draAlphaGateEnabled(gpusGates, "PassthroughSupport")

	if cr.Spec.DRADriver.IsComputeDomainsEnabled() {
		reservations, err := draDriverSpec.validateIMEXChannelConfig(defaults["compute-domain"], defaults["compute-domains"])
		if err != nil {
			return nil, fmt.Errorf("invalid IMEX channel configuration: %w", err)
		}
		if reservations {
			// DeviceClass discovery is separate. Reservations need v1 ResourceClaims.
			gvr := resourcev1.SchemeGroupVersion.WithResource("resourceclaims")
			if _, err := s.client.RESTMapper().KindFor(gvr); err != nil {
				return nil, fmt.Errorf("ComputeDomainChannelReservations requires the cluster to serve resource.k8s.io/v1 ResourceClaims: %w", err)
			}
		}
	}

	return s.renderObjects(ctx, renderData)
}

// getDRADriverSpec builds the render-time DRA driver spec, resolving the DRA driver
// image (from the CR, falling back to DRA_DRIVER_IMAGE) and the init-container image
// (the gpu-operator image carrying nvidia-validator, from VALIDATOR_IMAGE).
func getDRADriverSpec(spec *nvidiav1alpha1.DRADriverSpec) (*draDriverSpec, error) {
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

	resourceRequirements := []*nvidiav1.ResourceRequirements{
		spec.GPUs.KubeletPlugin.Resources,
	}
	if spec.IsComputeDomainsEnabled() {
		resourceRequirements = append(resourceRequirements, spec.ComputeDomains.KubeletPlugin.Resources)
	}
	hostSocketPath := spec.ComputeDomains.IMEX.HostSocketPath
	if hostSocketPath == "" {
		hostSocketPath = "/etc/nvidia-imex/imex_ctrl.sock"
	}
	maxChannels := int32(2048)
	if spec.ComputeDomains.IMEX.MaxChannels != nil {
		maxChannels = *spec.ComputeDomains.IMEX.MaxChannels
	}
	configOverrides := make([]string, 0, len(spec.ComputeDomains.IMEX.Config))
	for key, value := range spec.ComputeDomains.IMEX.Config {
		configOverrides = append(configOverrides, key+"="+value)
	}
	slices.Sort(configOverrides)

	return &draDriverSpec{
		Spec:                   spec,
		ImagePath:              imagePath,
		InitImagePath:          initImagePath,
		InitContainerResources: maxResourceRequirements(resourceRequirements...),
		IMEXDaemonLifecycle:    lifecycle,
		IMEXHostSocketPath:     hostSocketPath,
		IMEXMaxChannels:        maxChannels,
		IMEXConfigOverrides:    strings.Join(configOverrides, ","),
	}, nil
}

// draEnvironmentDefaults uses the templates to get the preceding environment
// without duplicating their defaults in Go. Only references need this extra render.
func (s *stateDRADriver) draEnvironmentDefaults(ctx context.Context, data *draDriverRenderData) (map[string]map[string]string, error) {
	domains := data.DRADriver.Spec.ComputeDomains
	hasReference := func(env []nvidiav1.EnvVar, key string) bool {
		value, _ := lastEnvValue(env, key)
		return strings.Contains(value, "$")
	}
	gpusNeedDefaults := hasReference(data.DRADriver.Spec.GPUs.KubeletPlugin.Env, "FEATURE_GATES")
	domainsNeedDefaults := data.DRADriver.Spec.IsComputeDomainsEnabled() &&
		(hasReference(domains.Controller.Env, "FEATURE_GATES") ||
			hasReference(domains.Controller.Env, "IMEX_MAX_CHANNELS") ||
			hasReference(domains.KubeletPlugin.Env, "FEATURE_GATES"))
	if !gpusNeedDefaults && !domainsNeedDefaults {
		return nil, nil
	}

	defaults := *data.DRADriver
	defaults.Spec = defaults.Spec.DeepCopy()
	defaults.Spec.GPUs.KubeletPlugin.Env = nil
	defaults.Spec.ComputeDomains.Controller.Env = nil
	defaults.Spec.ComputeDomains.KubeletPlugin.Env = nil
	renderData := *data
	renderData.DRADriver = &defaults
	objects, err := s.renderObjects(ctx, &renderData)
	if err != nil {
		return nil, err
	}
	envByContainer := make(map[string]map[string]string)
	for _, object := range objects {
		if object.GetKind() != "Deployment" && object.GetKind() != "DaemonSet" {
			continue
		}
		pod, _, err := unstructured.NestedMap(object.Object, "spec", "template", "spec")
		if err != nil {
			return nil, err
		}
		var podSpec corev1.PodSpec
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(pod, &podSpec); err != nil {
			return nil, err
		}
		for _, container := range podSpec.Containers {
			switch container.Name {
			case "gpus", "compute-domain", "compute-domains":
				envByContainer[container.Name] = literalEnvValues(container.Env, data.Namespace)
			}
		}
	}
	return envByContainer, nil
}

// literalEnvValues resolves the template environment entries available before pod creation.
func literalEnvValues(env []corev1.EnvVar, namespace string) map[string]string {
	values := make(map[string]string, len(env))
	for _, entry := range env {
		switch {
		case entry.ValueFrom == nil:
			values[entry.Name] = expandContainerEnv(entry.Value, values)
		case entry.ValueFrom.FieldRef != nil && entry.ValueFrom.FieldRef.FieldPath == "metadata.namespace":
			values[entry.Name] = namespace
		}
	}
	return values
}

// validateIMEXChannelConfig checks the effective settings and reports whether
// both ComputeDomain operands will use channel reservations.
func (d *draDriverSpec) validateIMEXChannelConfig(controllerDefaults, pluginDefaults map[string]string) (bool, error) {
	domains := d.Spec.ComputeDomains
	for _, operand := range []struct {
		name string
		env  []nvidiav1.EnvVar
	}{
		{"controller", domains.Controller.Env},
		{"kubelet plugin", domains.KubeletPlugin.Env},
	} {
		isolation := resolveIMEXEnvValue(operand.env, "IMEX_ISOLATION")
		// The legacy default is safe to discard. An unsupported setting
		// must fail instead of silently falling back to the shared channel.
		if isolation != "" && isolation != "domain" {
			return false, fmt.Errorf("unsupported IMEX_ISOLATION %q on the ComputeDomain %s. Remove it and use ComputeDomainChannelReservations and ComputeDomain spec.channels for channel isolation", isolation, operand.name)
		}
	}
	controllerEnv := expandDRAEnv(domains.Controller.Env, controllerDefaults, true)
	pluginEnv := expandDRAEnv(domains.KubeletPlugin.Env, pluginDefaults, true)
	controllerGates, err := resolveDRAFeatureGates(controllerEnv, d.Spec.FeatureGates)
	if err != nil {
		return false, fmt.Errorf("ComputeDomain controller: %w", err)
	}
	pluginGates, err := resolveDRAFeatureGates(pluginEnv, d.Spec.FeatureGates)
	if err != nil {
		return false, fmt.Errorf("ComputeDomain kubelet plugin: %w", err)
	}
	if err := validateIMEXFeatureGates(d.IMEXDaemonLifecycle, controllerGates); err != nil {
		return false, fmt.Errorf("ComputeDomain controller: %w", err)
	}
	if err := validateIMEXFeatureGates(d.IMEXDaemonLifecycle, pluginGates); err != nil {
		return false, fmt.Errorf("ComputeDomain kubelet plugin: %w", err)
	}
	// The kubelet plugin can read legacy status with cliques enabled, but
	// cannot read clique status with the gate disabled. Host-managed IMEX
	// does not publish clique status.
	const cliques = "ComputeDomainCliques"
	if d.IMEXDaemonLifecycle != "hostManaged" &&
		draBetaGateEnabled(controllerGates, cliques) && !draBetaGateEnabled(pluginGates, cliques) {
		return false, fmt.Errorf("%s must be enabled on the ComputeDomain kubelet plugin when enabled on the controller", cliques)
	}
	const reservations = "ComputeDomainChannelReservations"
	controllerReservations := draAlphaGateEnabled(controllerGates, reservations)
	if controllerReservations != draAlphaGateEnabled(pluginGates, reservations) {
		return false, fmt.Errorf("%s must match on the ComputeDomain controller and kubelet plugin", reservations)
	}
	maxChannels := d.IMEXMaxChannels
	if value, set := lastEnvValue(controllerEnv, "IMEX_MAX_CHANNELS"); set {
		channels, err := strconv.ParseInt(value, 0, 32)
		if err != nil {
			return false, fmt.Errorf("invalid IMEX_MAX_CHANNELS override %q: %w", value, err)
		}
		maxChannels = int32(channels)
	}
	if maxChannels < 1 || maxChannels > 2048 {
		return false, fmt.Errorf("IMEX maxChannels must be between 1 and 2048")
	}
	if maxChannels == 1 && controllerReservations {
		return false, fmt.Errorf("IMEX maxChannels must be at least 2 when ComputeDomainChannelReservations is enabled because channel 0 is reserved for legacy claims")
	}
	return controllerReservations, nil
}

// expandDRAEnv expands overrides in container order so each entry can refer to
// template defaults and earlier overrides.
func expandDRAEnv(env []nvidiav1.EnvVar, defaults map[string]string, manageLifecycle bool) []nvidiav1.EnvVar {
	if defaults == nil {
		return env
	}
	expanded := slices.Clone(env)
	for i := range expanded {
		entry := &expanded[i]
		if manageLifecycle && (entry.Name == "IMEX_DAEMON_LIFECYCLE" || entry.Name == "IMEX_MODE" || entry.Name == "IMEX_ISOLATION") {
			continue // Match the lifecycle and legacy entries omitted by the templates.
		}
		entry.Value = expandContainerEnv(entry.Value, defaults)
		defaults[entry.Name] = entry.Value
	}
	return expanded
}

// expandContainerEnv follows Kubernetes environment substitution rules.
// It expands $(NAME) once, preserves unresolved references, and treats $$ as a literal dollar.
func expandContainerEnv(value string, env map[string]string) string {
	var out strings.Builder
	for {
		prefix, rest, found := strings.Cut(value, "$")
		out.WriteString(prefix)
		if !found {
			break
		}
		if strings.HasPrefix(rest, "$") {
			out.WriteByte('$')
			value = rest[1:]
			continue
		}
		if strings.HasPrefix(rest, "(") {
			if name, after, ok := strings.Cut(rest[1:], ")"); ok {
				if replacement, known := env[name]; known {
					out.WriteString(replacement)
				} else {
					out.WriteString("$(" + name + ")")
				}
				value = after
				continue
			}
		}
		out.WriteByte('$')
		value = rest
	}
	return out.String()
}

// resolveIMEXDaemonLifecycle resolves the shared lifecycle, falling back to
// environment overrides when the typed lifecycle is absent.
func resolveIMEXDaemonLifecycle(spec *nvidiav1alpha1.DRADriverSpec) (string, error) {
	domains := spec.ComputeDomains
	imex := domains.IMEX
	lifecycle := imex.DaemonLifecycle
	if !spec.IsComputeDomainsEnabled() {
		return "", nil
	}
	if lifecycle == "" {
		var err error
		lifecycle, err = resolveComputeDomainLifecycleEnv(domains.Controller.Env, domains.KubeletPlugin.Env)
		if err != nil {
			return "", err
		}
	}
	switch lifecycle {
	case "":
		lifecycle = "perComputeDomain"
	case "perComputeDomain", "static", "hostManaged":
	default:
		return "", fmt.Errorf("unknown IMEX daemonLifecycle %q", lifecycle)
	}
	for key, value := range imex.Config {
		// Settings use a comma-separated KEY=VALUE environment variable upstream.
		if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "=,\r\n") || strings.ContainsAny(value, ",\r\n") {
			return "", fmt.Errorf("IMEX config setting %q cannot be encoded as KEY=VALUE", key)
		}
		if strings.TrimSpace(key) == "IMEX_CMD_BIND_INTERFACE_IP" || strings.TrimSpace(key) == "IMEX_NODE_CONFIG_FILE" {
			return "", fmt.Errorf("IMEX config setting %q is managed by the driver", key)
		}
	}
	return lifecycle, nil
}

// validateIMEXFeatureGates checks the lifecycle requirements and startup rules
// for a ComputeDomain operand.
func validateIMEXFeatureGates(lifecycle string, gates map[string]bool) error {
	switch lifecycle {
	case "static":
		for _, gate := range []string{"ComputeDomainDaemonSet", "ComputeDomainChannelReservations"} {
			if !draAlphaGateEnabled(gates, gate) {
				return fmt.Errorf("IMEX daemonLifecycle=static requires featureGates.%s=true", gate)
			}
		}
	case "hostManaged":
		if !draAlphaGateEnabled(gates, "HostManagedIMEXDaemon") {
			return fmt.Errorf("IMEX daemonLifecycle=hostManaged requires featureGates.HostManagedIMEXDaemon=true")
		}
	}
	return validateDRAFeatureGates(gates)
}

// validateDRAFeatureGates mirrors the feature-gate dependencies and exclusions
// in pkg/featuregates/featuregates.go for the bundled DRA driver.
func validateDRAFeatureGates(gates map[string]bool) error {
	const cliques = "ComputeDomainCliques"
	cliquesEnabled := draBetaGateEnabled(gates, cliques)
	if cliquesEnabled && !draBetaGateEnabled(gates, "IMEXDaemonsWithDNSNames") {
		return fmt.Errorf("featureGates.%s requires IMEXDaemonsWithDNSNames=true", cliques)
	}
	if draAlphaGateEnabled(gates, "ComputeDomainDaemonSet") {
		if !cliquesEnabled {
			return fmt.Errorf("featureGates.ComputeDomainDaemonSet requires %s=true", cliques)
		}
		if !draAlphaGateEnabled(gates, "ComputeDomainChannelReservations") {
			return fmt.Errorf("featureGates.ComputeDomainDaemonSet requires ComputeDomainChannelReservations=true")
		}
	}
	for _, pair := range [][2]string{
		{"DynamicMIG", "PassthroughSupport"},
		{"DynamicMIG", "MPSSupport"},
		{"PassthroughSupport", "NVMLDeviceHealthCheck"},
	} {
		if draAlphaGateEnabled(gates, pair[0]) && draAlphaGateEnabled(gates, pair[1]) {
			return fmt.Errorf("featureGates.%s and featureGates.%s cannot both be enabled", pair[0], pair[1])
		}
	}
	if draAlphaGateEnabled(gates, "DeviceMetadata") && !draAlphaGateEnabled(gates, "PassthroughSupport") {
		return fmt.Errorf("featureGates.DeviceMetadata requires PassthroughSupport=true")
	}
	return nil
}

// draAlphaGateEnabled uses AllAlpha as the default for an unset alpha gate.
func draAlphaGateEnabled(gates map[string]bool, name string) bool {
	if enabled, set := gates[name]; set {
		return enabled
	}
	return gates["AllAlpha"]
}

// draBetaGateEnabled uses AllBeta as the default for a beta gate that defaults to true.
func draBetaGateEnabled(gates map[string]bool, name string) bool {
	if enabled, set := gates[name]; set {
		return enabled
	}
	allBeta, set := gates["AllBeta"]
	return !set || allBeta
}

// resolveDRAFeatureGates treats an operand's FEATURE_GATES override
// as a complete replacement for the generated gate list.
func resolveDRAFeatureGates(env []nvidiav1.EnvVar, defaults map[string]bool) (map[string]bool, error) {
	value, set := lastEnvValue(env, "FEATURE_GATES")
	if !set {
		return defaults, nil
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

// resolveComputeDomainLifecycleEnv finds a shared override. Both operands must
// agree on the lifecycle because it also controls shared resources.
func resolveComputeDomainLifecycleEnv(controllerEnv, pluginEnv []nvidiav1.EnvVar) (string, error) {
	controller := resolveIMEXEnvValue(controllerEnv, "IMEX_DAEMON_LIFECYCLE")
	plugin := resolveIMEXEnvValue(pluginEnv, "IMEX_DAEMON_LIFECYCLE")
	if controller != "" && plugin != "" && controller != plugin {
		return "", fmt.Errorf("conflicting IMEX_DAEMON_LIFECYCLE overrides on the ComputeDomain controller and kubelet plugin; set imex.daemonLifecycle")
	}
	if controller != "" {
		return controller, nil
	}
	if plugin != "" {
		return plugin, nil
	}

	// Preserve host-managed installations that used operand env with DRA v0.5.1.
	controllerMode := resolveIMEXEnvValue(controllerEnv, "IMEX_MODE")
	pluginMode := resolveIMEXEnvValue(pluginEnv, "IMEX_MODE")
	for _, operand := range []struct {
		name string
		mode string
	}{
		{"controller", controllerMode},
		{"kubelet plugin", pluginMode},
	} {
		switch operand.mode {
		case "", "driverManaged", "hostManaged":
		default:
			return "", fmt.Errorf("invalid IMEX_MODE %q on the ComputeDomain %s; expected driverManaged or hostManaged", operand.mode, operand.name)
		}
	}
	if controllerMode != "hostManaged" && pluginMode != "hostManaged" {
		return "", nil
	}
	if controllerMode != "" && pluginMode != "" && controllerMode != pluginMode {
		return "", fmt.Errorf("conflicting IMEX_MODE overrides on the ComputeDomain controller and kubelet plugin; set imex.daemonLifecycle")
	}
	return "hostManaged", nil
}

// resolveIMEXEnvValue expands references to earlier operand overrides before
// the templates replace or omit the raw IMEX setting.
func resolveIMEXEnvValue(env []nvidiav1.EnvVar, key string) string {
	value, _ := lastEnvValue(env, key)
	if strings.Contains(value, "$") {
		value, _ = lastEnvValue(expandDRAEnv(env, make(map[string]string), false), key)
	}
	return value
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
