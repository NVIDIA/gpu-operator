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
	corev1 "k8s.io/api/core/v1"
)

func TestParseOverrides(t *testing.T) {
	env := []corev1.EnvVar{
		{Name: "MODE", Value: "true"},
		{Name: PodLabelsEnvName, Value: "$(MODE)"},
		{Name: "CONFIG_ARG", Value: "--config-file=/etc/exporter.yaml"},
		{Name: "FILTER", Value: "^team-$(UNKNOWN)$"},
	}
	args := []string{
		"--kubernetes-enable-pod-labels=false",
		"--kubernetes-enable-pod-uid=$(DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS)",
		"$(CONFIG_ARG)",
		"--kubernetes-pod-label-allowlist-regex", "$(FILTER)",
		"-m", "monitoring:metrics",
		"--", "--config-file=ignored",
	}

	got := ParseOverrides(env, args)
	assert.Equal(t, "false", got[PodLabelsEnvName])
	// Kubelet expands arguments before the exporter applies CLI overrides.
	assert.Equal(t, "true", got[PodUIDEnvName])
	assert.Equal(t, "/etc/exporter.yaml", got[ConfigFileEnvName])
	assert.Equal(t, "^team-$(UNKNOWN)$", got[PodLabelAllowlistEnvName])
	assert.Equal(t, "monitoring:metrics", got[ConfigMapDataEnvName])
}

func TestParseOverridesEscapedReferences(t *testing.T) {
	env := []corev1.EnvVar{
		{Name: "FLAG", Value: "--config-file=/etc/exporter.yaml"},
		{Name: "LITERAL", Value: "$$(FLAG)"},
	}
	got := ParseOverrides(env, []string{"--kubernetes-enable-pod-labels", "$(LITERAL)"})
	assert.NotContains(t, got, ConfigFileEnvName)
	assert.Equal(t, "true", got[PodLabelsEnvName])
	assert.NotContains(t, ParseOverrides(env, []string{"$$(FLAG)"}), ConfigFileEnvName)
	assert.NotContains(t, ParseOverrides(env, []string{"--config-file"}), ConfigFileEnvName)
}
