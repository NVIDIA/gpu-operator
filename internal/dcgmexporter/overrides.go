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

	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	PodLabelsEnvName         = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS"
	PodUIDEnvName            = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID"
	PodLabelAllowlistEnvName = "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX"
	ConfigMapDataEnvName     = "DCGM_EXPORTER_CONFIGMAP_DATA"
	ConfigFileEnvName        = "DCGM_EXPORTER_CONFIG_FILE"
)

// MetadataEnv follows the order of the ClusterPolicy metadata switches
// before the user environment is applied.
func MetadataEnv(spec *gpuv1.DCGMExporterSpec) []corev1.EnvVar {
	env := []corev1.EnvVar{{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"}}
	if spec.IsPodLabelsEnabled() {
		env = append(env, corev1.EnvVar{Name: PodLabelsEnvName, Value: "true"})
	}
	if spec.IsPodUIDEnabled() {
		env = append(env, corev1.EnvVar{Name: PodUIDEnvName, Value: "true"})
	}
	return env
}

// Overrides holds effective exporter options keyed by environment variable.
type Overrides map[string]string

// ParseOverrides expands environment variables in container order. Expand
// whole arguments before parsing flags, as a reference may supply a flag name.
func ParseOverrides(env []corev1.EnvVar, args []string) Overrides {
	values := make(Overrides, len(env))
	for _, v := range env {
		values[v.Name] = expand(v.Value, values)
	}

	expanded := make([]string, len(args))
	for i, arg := range args {
		expanded[i] = expand(arg, values)
	}

	for len(expanded) > 0 {
		name, value, consumed := nextFlag(expanded)
		if consumed == 0 {
			break
		}
		expanded = expanded[consumed:]
		switch name {
		case "kubernetes-enable-pod-labels":
			values[PodLabelsEnvName] = value
		case "kubernetes-enable-pod-uid":
			values[PodUIDEnvName] = value
		case "kubernetes", "k":
			values["DCGM_EXPORTER_KUBERNETES"] = value
		case "config-file":
			values[ConfigFileEnvName] = value
		case "configmap-data", "m":
			values[ConfigMapDataEnvName] = value
		case "kubernetes-pod-label-allowlist-regex":
			values[PodLabelAllowlistEnvName] = value
		}
	}

	return values
}

// nextFlag stops at the first positional argument, just like the exporter.
// Only boolean flags can omit their value without consuming the next argument.
func nextFlag(args []string) (name, value string, consumed int) {
	arg := args[0]
	if arg == "-" || arg == "--" || !strings.HasPrefix(arg, "-") {
		return "", "", 0
	}
	name, value, assigned := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
	if assigned {
		return name, value, 1
	}
	switch name {
	case "kubernetes", "k", "kubernetes-enable-pod-labels", "kubernetes-enable-pod-uid",
		"kubernetes-virtual-gpus", "kubernetes-enable-dra", "container-labels",
		"debug", "enable-exporter-metrics", "use-old-namespace", "o", "no-hostname", "n",
		"fake-gpus", "replace-blanks-in-model-name", "rbmn", "enable-dcgm-log",
		"dump-enabled", "dump-compression", "disable-startup-validate", "enable-pprof",
		"enable-gpu-bind-unbind-watch", "enable-mig-change-watch", "web-systemd-socket":
		return name, "true", 1
	}
	if len(args) < 2 {
		return "", "", 0
	}
	return name, args[1], 2
}

var kubeletReference = regexp.MustCompile(`\$\$|\$\([^)]*\)`)

// Kubelet treats $$ as a literal dollar and leaves unknown references
// intact. Replacements are never expanded a second time.
func expand(value string, values Overrides) string {
	return kubeletReference.ReplaceAllStringFunc(value, func(ref string) string {
		if ref == "$$" {
			return "$"
		}
		if expanded, ok := values[ref[2:len(ref)-1]]; ok {
			return expanded
		}
		return ref
	})
}

// PodLabelAllowlist supplies the legacy default only when it cannot
// override a user filter. Even an empty explicit filter must not become .*.
func (o Overrides) PodLabelAllowlist(spec *gpuv1.DCGMExporterSpec) []string {
	if len(spec.PodLabelAllowlistRegex) > 0 {
		return spec.PodLabelAllowlistRegex
	}
	if _, explicit := o[PodLabelAllowlistEnvName]; explicit || o[ConfigFileEnvName] != "" {
		return nil
	}

	enabled, err := strconv.ParseBool(o[PodLabelsEnvName])
	if err != nil {
		enabled = spec.IsPodLabelsEnabled()
	}
	if enabled {
		return []string{".*"}
	}
	return nil
}
