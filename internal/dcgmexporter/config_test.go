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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestRenderConfigDefaults checks the settings written for an exporter with no user overrides.
func TestRenderConfigDefaults(t *testing.T) {
	configYAML, err := renderConfig(configOptions{})
	require.NoError(t, err)

	config := parseConfig(t, configYAML)
	assert.Equal(t, float64(2), config["version"])
	assert.NotContains(t, config, "sources", "embedded mode does not need an explicit DCGM source")

	metrics := firstMetric(t, config)
	assert.Equal(t, "/etc/dcgm-exporter/default-counters.csv", metrics["file"])
	assert.Equal(t, "30s", metrics["every"])
	enrichment := metrics["enrichment"].(map[string]any)
	assert.Equal(t, "auto", enrichment["kubernetes"])
	assert.Equal(t, false, enrichment["container"])
	assert.Equal(t, false, enrichment["dra"])
	assert.Equal(t, false, enrichment["hpc_jobs"])

	outputs := config["outputs"].(map[string]any)
	prometheus := outputs["prometheus"].(map[string]any)
	assert.Equal(t, "prometheus", prometheus["type"])
	assert.Equal(t, "dcgm/v1", prometheus["schema"])
	assert.Equal(t, ":9400", prometheus["listen"])
	assert.Equal(t, ":9401", config["server"].(map[string]any)["listen_health"])
}

// TestRenderConfigUsesOperatorInputs checks that the generated file includes the settings
// selected by the Operator.
func TestRenderConfigUsesOperatorInputs(t *testing.T) {
	configYAML, err := renderConfig(configOptions{
		MetricsFilePath:  CustomMetricsFilePath,
		HostEngine:       "nvidia-dcgm:5555",
		HostNetwork:      true,
		PodUID:           true,
		PodLabels:        true,
		DRA:              true,
		HPCJobMappingDir: "/var/lib/jobs",
	})
	require.NoError(t, err)

	config := parseConfig(t, configYAML)
	metrics := firstMetric(t, config)
	assert.Equal(t, CustomMetricsFilePath, metrics["file"])
	enrichment := metrics["enrichment"].(map[string]any)
	assert.Equal(t, "auto", enrichment["dra"])
	assert.Equal(t, "auto", enrichment["hpc_jobs"])

	sources := config["sources"].(map[string]any)
	assert.Equal(t, "nvidia-dcgm:5555", sources["dcgm"].(map[string]any)["hostengine"])
	assert.Equal(t, map[string]any{"mode": "kubernetes"}, sources["dra"])
	assert.Equal(t, map[string]any{"mapping_dir": "/var/lib/jobs"}, sources["hpc_jobs"])
	kubernetes := sources["kubernetes"].(map[string]any)
	assert.Equal(t, true, kubernetes["pod_uid"])
	assert.Equal(t, map[string]any{"enabled": true, "allow": []any{".*"}}, kubernetes["pod_labels"])
	assert.Equal(t, "127.0.0.1:9401", config["server"].(map[string]any)["listen_health"])
}

// TestConfigOptionsFromSpecPreservesOverrides checks how exporter flags and environment variables
// affect the rendered workload.
func TestConfigOptionsFromSpecPreservesOverrides(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		EnablePodLabels:        new(true),
		PodLabelAllowlistRegex: []string{"^app$"},
		Args:                   []string{"-r", "localhost:5555"},
		Env: []gpuv1.EnvVar{
			{Name: remoteHostEngineEnvName, Value: "nvidia-dcgm:5555"},
		},
	}

	options := configOptionsFromSpec(spec, "nvidia-dcgm:5555", false, true)
	assert.True(t, options.PodLabels)
	assert.False(t, options.PodUID)
	assert.Equal(t, []string{"^app$"}, options.PodLabelAllow)
	assert.True(t, options.HostNetwork, "a loopback hostengine must use the host network")
	assert.Equal(t, "nvidia-dcgm:5555", options.HostEngine, "user hostengine settings remain exporter-owned")
}

// TestConfigOptionsRecognizeSingleDashLongHostEngineFlag checks a host engine flag spelling
// accepted by the exporter.
func TestConfigOptionsRecognizeSingleDashLongHostEngineFlag(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		Args: []string{"-remote-hostengine-info", "localhost:5555"},
	}
	options := configOptionsFromSpec(spec, "nvidia-dcgm:5555", false, false)
	assert.True(t, options.HostNetwork, "the released CLI accepts the single-dash long flag")
}

// TestConfigOptionsRecognizeDoubleDashRemoteAlias checks the short host engine flag with two
// dashes.
func TestConfigOptionsRecognizeDoubleDashRemoteAlias(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		Args: []string{"--r", "localhost:5555"},
	}
	options := configOptionsFromSpec(spec, "nvidia-dcgm:5555", false, false)
	assert.True(t, options.HostNetwork, "a loopback hostengine passed with --r needs host networking")
}

// TestPodMetadataOptionsUseExporterPrecedence checks which setting controls pod metadata
// permissions when inputs conflict.
func TestPodMetadataOptionsUseExporterPrecedence(t *testing.T) {
	for _, test := range []struct {
		name      string
		spec      gpuv1.DCGMExporterSpec
		wantUID   bool
		wantLabel bool
	}{
		{
			name:      "typed fields",
			spec:      gpuv1.DCGMExporterSpec{EnablePodUID: new(true), EnablePodLabels: new(true)},
			wantUID:   true,
			wantLabel: true,
		},
		{
			name: "argument false overrides typed true",
			spec: gpuv1.DCGMExporterSpec{
				EnablePodLabels: new(true),
				Args:            []string{"--kubernetes-enable-pod-labels=false"},
			},
		},
		{
			name: "argument true overrides environment false",
			spec: gpuv1.DCGMExporterSpec{
				Env:  []gpuv1.EnvVar{{Name: podUIDEnvName, Value: "false"}},
				Args: []string{"--kubernetes-enable-pod-uid"},
			},
			wantUID: true,
		},
		{
			name: "environment false overrides typed true",
			spec: gpuv1.DCGMExporterSpec{
				EnablePodUID: new(true),
				Env:          []gpuv1.EnvVar{{Name: podUIDEnvName, Value: "false"}},
			},
		},
		{
			name: "environment one enables labels",
			spec: gpuv1.DCGMExporterSpec{
				Env: []gpuv1.EnvVar{{Name: podLabelsEnvName, Value: "1"}},
			},
			wantLabel: true,
		},
		{
			name: "argument one enables labels",
			spec: gpuv1.DCGMExporterSpec{
				Args: []string{"--kubernetes-enable-pod-labels=1"},
			},
			wantLabel: true,
		},
		{
			name: "argument zero overrides environment true",
			spec: gpuv1.DCGMExporterSpec{
				Env:  []gpuv1.EnvVar{{Name: podLabelsEnvName, Value: "true"}},
				Args: []string{"-kubernetes-enable-pod-labels=0"},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.wantUID, PodUIDEnabled(&test.spec))
			assert.Equal(t, test.wantLabel, PodLabelsEnabled(&test.spec))
			assert.Equal(t, test.wantUID || test.wantLabel, PodMetadataEnabled(&test.spec))
		})
	}
}

// parseConfig reads the generated YAML so tests can check its individual settings.
func parseConfig(t *testing.T, content []byte) map[string]any {
	t.Helper()
	var config map[string]any
	require.NoError(t, yaml.Unmarshal(content, &config))
	return config
}

// firstMetric returns the rendered metrics entry so tests can check which collector is used.
func firstMetric(t *testing.T, config map[string]any) map[string]any {
	t.Helper()
	metrics, ok := config["metrics"].([]any)
	require.True(t, ok)
	require.Len(t, metrics, 1)
	return metrics[0].(map[string]any)
}
