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
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/regclient/regclient/types/ref"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const legacyMetricsPort int32 = 9400

// exporter410Digest identifies the published 4.10.0 image pinned by the OLM bundle.
const exporter410Digest = "sha256:6cb85cec88759cd5c71565db2dc9b77588ab3a43981bdc87ac5258589bdee1ed"

var (
	// Release tags use an exporter version (4.10.0) or a DCGM version followed by
	// an exporter version (4.8.0-4.10.0). Either form can start with v (v4.10.0,
	// v4.8.0-4.10.0) and can end in a base image suffix, for example
	// 4.8.0-4.10.0-distroless, 4.4.2-4.7.0-ubuntu22.04, or 4.10.0-ubi10.
	// Prerelease tags such as 4.10.0-rc.1 do not match.
	releaseTag = regexp.MustCompile(
		`^v?([0-9]+\.[0-9]+\.[0-9]+)` +
			`(?:-([0-9]+\.[0-9]+\.[0-9]+))?` +
			`(?:-(?:distroless|ubuntu[0-9]+\.[0-9]+|ubi[0-9]+))?$`,
	)
	dedicatedHealthVersion = semver.MustParse("4.10.0")
)

// usesDedicatedHealth selects the health listener by release tag or known release digest.
func usesDedicatedHealth(image string) bool {
	reference, err := ref.New(image)
	if err != nil {
		return false
	}

	if reference.Tag == "" && reference.Digest == exporter410Digest {
		return true
	}

	match := releaseTag.FindStringSubmatch(reference.Tag)
	if match == nil {
		return false
	}

	version := match[1]
	// In a paired tag, the second version determines which exporter features are available.
	if match[2] != "" {
		version = match[2]
	}

	parsed, err := semver.StrictNewVersion(version)
	return err == nil && !parsed.LessThan(dedicatedHealthVersion)
}

// legacyEnv passes the Operator's settings as environment variables for older images.
// Explicit user variables replace the corresponding defaults.
func legacyEnv(options configOptions, overrides []gpuv1.EnvVar) []gpuv1.EnvVar {
	defaults := []gpuv1.EnvVar{
		{Name: metricsListenEnvName, Value: ":" + strconv.Itoa(int(legacyMetricsPort))},
		{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"},
		{Name: metricsCollectorsEnvName, Value: options.MetricsFilePath},
	}

	if options.HostEngine != "" {
		defaults = append(defaults, gpuv1.EnvVar{Name: remoteHostEngineEnvName, Value: options.HostEngine})
	}

	if options.PodUID {
		defaults = append(defaults, gpuv1.EnvVar{Name: podUIDEnvName, Value: "true"})
	}
	if options.PodLabels {
		defaults = append(defaults, gpuv1.EnvVar{Name: podLabelsEnvName, Value: "true"})
	}
	if len(options.PodLabelAllow) > 0 {
		defaults = append(defaults, gpuv1.EnvVar{
			Name:  "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX",
			Value: strings.Join(options.PodLabelAllow, ","),
		})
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

// resolveLegacyConfig keeps the probes on the metrics listener and passes settings as env vars.
func resolveLegacyConfig(options configOptions, overrides []gpuv1.EnvVar) ResolvedConfig {
	resolvedConfig := ResolvedConfig{
		HostNetwork:      options.HostNetwork,
		HPCJobMappingDir: options.HPCJobMappingDir,
		Env:              legacyEnv(options, overrides),
	}
	resolvedConfig.ContainerDefaults = exporterProbes(intstr.FromInt32(legacyMetricsPort), "/health", "/health", "")
	resolvedConfig.ContainerDefaults.Ports = []corev1.ContainerPort{{Name: "metrics", ContainerPort: legacyMetricsPort}}
	return resolvedConfig
}
