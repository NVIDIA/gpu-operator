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

// Package dcgmexporter builds the DCGM Exporter container env for both ClusterPolicy and
// GPUCluster, so the two CRDs give the exporter the same settings from the same spec.
package dcgmexporter

import (
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

// DefaultCollectors is the metrics CSV shipped in the exporter image.
const DefaultCollectors = "/etc/dcgm-exporter/default-counters.csv"

// Names of the exporter env vars that the Operator sets or reads.
const (
	ListenEnvName            = "DCGM_EXPORTER_LISTEN"
	KubernetesEnvName        = "DCGM_EXPORTER_KUBERNETES"
	ConfigFileEnvName        = "DCGM_EXPORTER_CONFIG_FILE"
	CollectorsEnvName        = "DCGM_EXPORTER_COLLECTORS"
	RemoteHostEngineEnvName  = "DCGM_REMOTE_HOSTENGINE_INFO"
	HPCJobMappingDirEnvName  = "DCGM_HPC_JOB_MAPPING_DIR"
	EnableDRAEnvName         = "KUBERNETES_ENABLE_DRA"
	PodLabelsEnvName         = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS"
	PodUIDEnvName            = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID"
	PodLabelAllowlistEnvName = "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX"
)

// Options holds the inputs that differ between the CRDs rather than coming from the
// exporter spec.
type Options struct {
	// RemoteHostEngine is the standalone DCGM hostengine address, or empty to run DCGM embedded.
	RemoteHostEngine string
	// EnableDRA makes the exporter resolve DRA-allocated devices through ResourceSlices.
	EnableDRA bool
}

// Settings holds the values the exporter gets, with defaults applied.
type Settings struct {
	Collectors        string
	RemoteHostEngine  string
	HPCJobMappingDir  string
	EnableDRA         bool
	EnablePodLabels   bool
	EnablePodUID      bool
	PodLabelAllowlist []string
}

// Resolve computes the exporter settings from the spec and the CRD's options.
func Resolve(spec *gpuv1.DCGMExporterSpec, opts Options) Settings {
	s := Settings{
		Collectors:       DefaultCollectors,
		RemoteHostEngine: opts.RemoteHostEngine,
		EnableDRA:        opts.EnableDRA,
		EnablePodLabels:  spec.IsPodLabelsEnabled(),
		EnablePodUID:     spec.IsPodUIDEnabled(),
	}
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		s.Collectors = filepath.Join(consts.DCGMExporterMetricsConfigDir, consts.DCGMExporterMetricsConfigKey)
	}
	if spec.IsHPCJobMappingEnabled() {
		s.HPCJobMappingDir = spec.GetHPCJobMappingDirectory()
		if s.HPCJobMappingDir == "" {
			s.HPCJobMappingDir = gpuv1.DefaultDCGMJobMappingDir
		}
	}

	env := s.ContainerEnv(spec, logr.Discard())
	s.PodLabelAllowlist = ParseOverrides(env, spec.Args).PodLabelAllowlist(spec)
	return s
}

// ContainerEnv applies user settings after the exporter defaults in Kubernetes expansion order.
func (s Settings) ContainerEnv(spec *gpuv1.DCGMExporterSpec, logger logr.Logger) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: ListenEnvName, Value: ":9400"},
		{Name: KubernetesEnvName, Value: "true"},
		{Name: CollectorsEnvName, Value: s.Collectors},
		{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
		}},
	}
	if s.RemoteHostEngine != "" {
		env = append(env, corev1.EnvVar{Name: RemoteHostEngineEnvName, Value: s.RemoteHostEngine})
	}
	if s.HPCJobMappingDir != "" {
		env = append(env, corev1.EnvVar{Name: HPCJobMappingDirEnvName, Value: s.HPCJobMappingDir})
	}
	if s.EnableDRA {
		// The kubelet reports DRA-allocated devices as (pool, device) names rather
		// than GPU UUIDs, so the exporter needs the ResourceSlice informer to resolve
		// them. Without this the metrics carry no pod, namespace or container label.
		env = append(env,
			corev1.EnvVar{Name: EnableDRAEnvName, Value: "true"},
			corev1.EnvVar{Name: "DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH", Value: "true"},
		)
	}
	if s.EnablePodLabels {
		env = append(env, corev1.EnvVar{Name: PodLabelsEnvName, Value: "true"})
	}
	if s.EnablePodUID {
		env = append(env, corev1.EnvVar{Name: PodUIDEnvName, Value: "true"})
	}
	if len(s.PodLabelAllowlist) > 0 {
		env = append(env, corev1.EnvVar{
			Name:  PodLabelAllowlistEnvName,
			Value: strings.Join(s.PodLabelAllowlist, ","),
		})
	}
	return s.mergeUserEnv(env, spec.Env, logger)
}

// mergeUserEnv applies overrides in user order so values can refer to earlier
// variables. Keep an earlier definition only when its position matters.
func (s Settings) mergeUserEnv(env []corev1.EnvVar, userEnv []gpuv1.EnvVar, logger logr.Logger) []corev1.EnvVar {
	if len(userEnv) == 0 {
		return env
	}

	merged := make([]corev1.EnvVar, 0, len(env)+len(userEnv))
	merged = append(merged, env...)
	customCollectors := s.Collectors != DefaultCollectors
	for _, u := range userEnv {
		value := u.Value
		// Point a DCGM_EXPORTER_COLLECTORS that still names the old CSV path at the reloading mount.
		if customCollectors && u.Name == CollectorsEnvName && value == consts.DCGMExporterOldMetricsConfigPath {
			value = s.Collectors
			logger.V(consts.LogLevelDebug).Info("Rewriting DCGM_EXPORTER_COLLECTORS to the reloading custom metrics path", "from", u.Value, "to", value)
		}
		merged = append(merged, corev1.EnvVar{Name: u.Name, Value: value})
	}
	return compactEnv(merged)
}

// compactEnv drops superseded assignments unless a reference reads them
// before the next assignment. Keep the remaining entries in their original order.
func compactEnv(env []corev1.EnvVar) []corev1.EnvVar {
	last := make(map[string]int, len(env))
	used := make([]bool, len(env))
	for i, v := range env {
		for _, ref := range kubeletReference.FindAllString(v.Value, -1) {
			if ref == "$$" {
				continue
			}
			if j, ok := last[ref[2:len(ref)-1]]; ok {
				used[j] = true
			}
		}
		last[v.Name] = i
	}

	out := env[:0]
	for i, v := range env {
		if used[i] || last[v.Name] == i {
			out = append(out, v)
		}
	}
	return out
}
