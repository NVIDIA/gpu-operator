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

package dcgmexporter

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/regclient/regclient/types/ref"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const legacyMetricsPort int32 = 9400

var (
	// Paired NVIDIA tags start with the DCGM version, followed by the exporter version.
	releaseTag             = regexp.MustCompile(`^v?([0-9]+\.[0-9]+\.[0-9]+)(?:-([0-9]+\.[0-9]+\.[0-9]+))?(?:-(?:distroless|ubuntu[0-9]+\.[0-9]+|ubi[0-9]+))?$`)
	dedicatedHealthVersion = semver.MustParse("4.10.0")
)

// usesDedicatedHealth reports whether the image tag selects the exporter health listener.
// Untagged digests and opaque tags retain the existing metrics listener probes.
func usesDedicatedHealth(image string) bool {
	reference, err := ref.New(image)
	if err != nil {
		return false
	}

	match := releaseTag.FindStringSubmatch(reference.Tag)
	if match == nil {
		return false
	}

	version := match[1]
	if match[2] != "" {
		version = match[2]
	}

	parsed, err := semver.StrictNewVersion(version)
	return err == nil && !parsed.LessThan(dedicatedHealthVersion)
}

// LegacyEnv passes the Operator's settings as environment variables for older images.
// Explicit user variables replace the corresponding defaults.
func LegacyEnv(options ConfigOptions, overrides []gpuv1.EnvVar) []gpuv1.EnvVar {
	defaults := []gpuv1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":" + strconv.Itoa(int(legacyMetricsPort))},
		{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"},
		{Name: "DCGM_EXPORTER_COLLECTORS", Value: options.MetricsFilePath},
	}

	if options.HostEngine != "" {
		defaults = append(defaults, gpuv1.EnvVar{Name: remoteHostEngineEnv, Value: options.HostEngine})
	}

	if options.PodUID {
		defaults = append(defaults, gpuv1.EnvVar{Name: podUIDEnvName, Value: "true"})
	}
	if options.PodLabels {
		defaults = append(defaults, gpuv1.EnvVar{Name: podLabelsEnvName, Value: "true"})
	}
	if len(options.PodLabelAllow) > 0 {
		defaults = append(defaults, gpuv1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX", Value: strings.Join(options.PodLabelAllow, ",")})
	}

	if options.DRA {
		defaults = append(defaults, gpuv1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"})
	}
	if options.HPCJobMappingDir != "" {
		defaults = append(defaults, gpuv1.EnvVar{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: options.HPCJobMappingDir})
	}

	seen := make(map[string]bool, len(overrides))
	env := append([]gpuv1.EnvVar(nil), overrides...)
	for _, item := range overrides {
		seen[item.Name] = true
	}

	for _, item := range defaults {
		if !seen[item.Name] {
			env = append(env, item)
		}
	}
	return env
}

// applyInitialDeploymentDefaults installs the ports and probes for the selected exporter.
func applyInitialDeploymentDefaults(container *corev1.Container, dedicatedHealth, hostNetwork bool) {
	port := intstr.FromInt32(legacyMetricsPort)
	healthPath, readyPath, host := "/health", "/health", ""

	setPort := func(name string, number int32) {
		for i := range container.Ports {
			if container.Ports[i].Name == name {
				container.Ports[i].ContainerPort = number
				return
			}
		}
		container.Ports = append(container.Ports, corev1.ContainerPort{Name: name, ContainerPort: number})
	}

	setPort("metrics", legacyMetricsPort)
	if dedicatedHealth {
		setPort(HealthPortName, HealthPort)
		port = intstr.FromString(HealthPortName)
		healthPath, readyPath = "/healthz", "/readyz"
		if hostNetwork {
			host = "127.0.0.1"
		}
	} else {
		container.Ports = slices.DeleteFunc(container.Ports, func(port corev1.ContainerPort) bool { return port.Name == HealthPortName })
	}

	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: path, Port: port, Host: host},
		}}
	}

	container.StartupProbe = probe(healthPath)
	container.StartupProbe.PeriodSeconds = 5
	container.StartupProbe.FailureThreshold = 60
	container.LivenessProbe = probe(healthPath)
	container.LivenessProbe.PeriodSeconds = 5
	container.ReadinessProbe = probe(readyPath)
}

// resolveLegacyConfig keeps the probes on the metrics listener and passes settings as env vars.
func resolveLegacyConfig(options ConfigOptions, overrides []gpuv1.EnvVar) ResolvedConfig {
	resolved := ResolvedConfig{Options: options, Env: LegacyEnv(options, overrides)}
	applyInitialDeploymentDefaults(&resolved.ContainerDefaults, false, resolved.Options.HostNetwork)
	return resolved
}
