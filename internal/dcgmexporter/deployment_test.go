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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestResolveExporterConfig checks that version selection keeps probe and config settings together.
func TestResolveExporterConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		image       string
		probePath   string
		hasFile     bool
		envOverride gpuv1.EnvVar
	}{
		"legacy": {
			image:       "dcgm-exporter:4.9.0",
			probePath:   "/health",
			envOverride: gpuv1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/custom/metrics.csv"},
		},
		"current": {
			image:       "dcgm-exporter:4.10.0",
			probePath:   "/healthz",
			hasFile:     true,
			envOverride: gpuv1.EnvVar{Name: "CUSTOM_SETTING", Value: "keep"},
		},
		"unrecognized": {
			image:       "dcgm-exporter:preview",
			probePath:   "/health",
			envOverride: gpuv1.EnvVar{Name: "CUSTOM_SETTING", Value: "keep"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{
				Env:         []gpuv1.EnvVar{tc.envOverride},
				HostNetwork: new(true),
				HPCJobMapping: &gpuv1.DCGMExporterHPCJobMappingConfig{
					Enabled:   new(true),
					Directory: "/var/run/gpu-jobs",
				},
			}

			resolvedConfig, err := ResolveExporterConfig(tc.image, spec, "", false)
			require.NoError(t, err)

			// Both renderers need these settings independent of how the exporter is configured.
			require.True(t, resolvedConfig.HostNetwork)
			require.Equal(t, "/var/run/gpu-jobs", resolvedConfig.HPCJobMappingDir)
			require.Equal(t, tc.probePath, resolvedConfig.ContainerDefaults.StartupProbe.HTTPGet.Path)
			var matchingEnv []gpuv1.EnvVar
			for _, variable := range resolvedConfig.Env {
				if variable.Name == tc.envOverride.Name {
					matchingEnv = append(matchingEnv, variable)
				}
			}
			require.Equal(t, []gpuv1.EnvVar{tc.envOverride}, matchingEnv)
			require.Equal(t, []gpuv1.EnvVar{tc.envOverride}, spec.Env)
			if tc.hasFile {
				require.NotNil(t, resolvedConfig.ConfigVolume)
				require.NotNil(t, resolvedConfig.ConfigVolume.DownwardAPI)
				require.NotNil(t, resolvedConfig.ConfigVolumeMount)
				require.NotEmpty(t, resolvedConfig.ConfigYAML)
				require.Contains(t, resolvedConfig.Env, gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath})
				return
			}

			require.Nil(t, resolvedConfig.ConfigVolume)
			require.Nil(t, resolvedConfig.ConfigVolumeMount)
			require.Empty(t, resolvedConfig.ConfigYAML)
		})
	}
}

// TestValidateConfigAnnotationSize checks that large generated files are rejected before
// Kubernetes rejects the Pod.
func TestValidateConfigAnnotationSize(t *testing.T) {
	maxConfigBytes := apivalidation.TotalAnnotationSizeLimitB - len(ConfigAnnotation)
	config := []byte(strings.Repeat("x", maxConfigBytes))
	require.NoError(t, ValidateConfigAnnotation(config, nil))

	tooLarge := append([]byte("config-marker"), []byte(strings.Repeat("x", maxConfigBytes-len("config-marker")+1))...)
	err := ValidateConfigAnnotation(tooLarge, map[string]string{"team": "gpu"})
	require.ErrorContains(t, err, "reduce exporter settings or other Pod annotations")
	assert.NotContains(t, err.Error(), "config-marker", "errors must not include generated config contents")
}

// TestValidateConfigAnnotationReservesItsKey checks that users cannot replace the annotation used
// for the exporter file.
func TestValidateConfigAnnotationReservesItsKey(t *testing.T) {
	err := ValidateConfigAnnotation([]byte("version: 2\n"), map[string]string{ConfigAnnotation: "user-value"})
	require.ErrorContains(t, err, "reserved")
	assert.NotContains(t, err.Error(), "user-value")
}
