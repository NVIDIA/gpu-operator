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

// Package dcgmexporter holds the DCGM Exporter settings shared by the ClusterPolicy and
// GPUCluster controllers.
package dcgmexporter

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

const (
	// ConfigMapName is the ConfigMap that holds the generated exporter config.
	ConfigMapName = "nvidia-dcgm-exporter-generated-config"
	// ConfigFileName is the ConfigMap key and the file name in the container.
	ConfigFileName = "dcgm-exporter.yaml"
	// ConfigDirectory is where the generated config ConfigMap is mounted.
	ConfigDirectory = "/etc/dcgm-exporter/operator/config"
	// ConfigFilePath is the generated config file in the container.
	ConfigFilePath = ConfigDirectory + "/" + ConfigFileName
	// ConfigFileEnvName tells the exporter which config file to read.
	ConfigFileEnvName = "DCGM_EXPORTER_CONFIG_FILE"
	// ConfigHashAnnotation rolls the exporter Pods when the generated config changes,
	// because exporter 4.10 reads the config file only at startup.
	ConfigHashAnnotation = "nvidia.com/dcgm-exporter-config-hash"

	// HealthPortName is the container port name the probes use.
	HealthPortName = "health"
	// HealthPort is the port of the exporter's health listener.
	HealthPort = 9401

	defaultMetricsFile = "/etc/dcgm-exporter/default-counters.csv"
	customMetricsFile  = "dcgm-metrics.csv"
	metricsPort        = 9400
)

// RenderOptions are the exporter settings that come from outside the DCGMExporterSpec.
type RenderOptions struct {
	// HostEngine is the standalone DCGM address, or empty for the embedded host engine.
	HostEngine string
	// HostNetwork means the exporter runs on the node network.
	HostNetwork bool
	// DRA turns on device attribution through Kubernetes ResourceSlices.
	DRA bool
}

// RenderConfig builds the version 2 exporter config from the typed CR settings.
func RenderConfig(spec *gpuv1.DCGMExporterSpec, options RenderOptions) ([]byte, error) {
	metricsFile := defaultMetricsFile
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		metricsFile = filepath.Join(consts.DCGMExporterMetricsConfigDir, customMetricsFile)
	}

	// The exporter treats an omitted enrichment switch as auto, so set all of them.
	enrichment := map[string]any{
		"kubernetes": "auto",
		"container":  false,
		"dra":        false,
		"hpc_jobs":   false,
	}
	sources := map[string]any{}

	if options.HostEngine != "" {
		sources["dcgm"] = map[string]any{"hostengine": options.HostEngine}
	}

	podUID, podLabels := spec.IsPodUIDEnabled(), spec.IsPodLabelsEnabled()
	if podUID || podLabels {
		allow := spec.PodLabelAllowlistRegex
		// Labels without an allowlist have always meant every label.
		if len(allow) == 0 {
			allow = []string{".*"}
		}
		sources["kubernetes"] = map[string]any{
			"pod_uid":    podUID,
			"pod_labels": map[string]any{"enabled": podLabels, "allow": allow},
		}
	}

	if options.DRA {
		sources["dra"] = map[string]any{"mode": "kubernetes"}
		enrichment["dra"] = "auto"
	}

	if spec.IsHPCJobMappingEnabled() {
		dir := spec.GetHPCJobMappingDirectory()
		if dir == "" {
			dir = gpuv1.DefaultDCGMJobMappingDir
		}
		sources["hpc_jobs"] = map[string]any{"mapping_dir": dir}
		enrichment["hpc_jobs"] = "auto"
	}

	healthListen := fmt.Sprintf(":%d", HealthPort)
	// On the node network, keep the health listener off the node's public addresses.
	if options.HostNetwork {
		healthListen = fmt.Sprintf("127.0.0.1:%d", HealthPort)
	}

	config := map[string]any{
		"version": 2,
		"metrics": []any{map[string]any{
			"name":       "default",
			"file":       metricsFile,
			"every":      "30s",
			"enrichment": enrichment,
		}},
		"outputs": map[string]any{
			"prometheus": map[string]any{
				"type":   "prometheus",
				"schema": "dcgm/v1",
				"listen": fmt.Sprintf(":%d", metricsPort),
			},
		},
		"server": map[string]any{"listen_health": healthListen},
	}
	if len(sources) > 0 {
		config["sources"] = sources
	}

	data, err := yaml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal the dcgm-exporter config: %w", err)
	}
	return data, nil
}

// ConfigHash returns the value for ConfigHashAnnotation.
func ConfigHash(config []byte) string {
	sum := sha256.Sum256(config)
	return hex.EncodeToString(sum[:])
}

// The exporter prefers env vars and args over its config file. These would move the metrics
// listener away from the port that the Service targets, or replace the generated config.
var (
	managedEnvNames = []string{"DCGM_EXPORTER_LISTEN", ConfigFileEnvName}
	// managedArgNames are the exporter flags behind managedEnvNames, with their short forms.
	managedArgNames = []string{"address", "a", "config-file"}
)

// DropManagedEnv returns env without the variables that would override the generated
// config, and the names it dropped. Dropping them instead of failing lets values written
// for older exporters keep working. env is not changed.
func DropManagedEnv(env []gpuv1.EnvVar) (kept []gpuv1.EnvVar, dropped []string) {
	for _, e := range env {
		if slices.Contains(managedEnvNames, e.Name) {
			dropped = append(dropped, e.Name)
			continue
		}
		kept = append(kept, e)
	}
	return kept, dropped
}

// CheckArgs returns an error if args set the metrics listen address or the config file,
// which the generated config manages. The exporter parses flags with one or two leading
// dashes, and with the value either in the same arg after = or in the next arg.
func CheckArgs(args []string) error {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		if slices.Contains(managedArgNames, name) {
			return fmt.Errorf("remove the dcgm-exporter arg %q: the Operator sets the metrics listen address "+
				"and the config file in the generated config for DCGM Exporter 4.10 and later", arg)
		}
	}
	return nil
}
