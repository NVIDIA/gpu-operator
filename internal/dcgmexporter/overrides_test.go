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

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestEffectiveStringOptionAliasesAndPrecedence checks that the final exporter flag takes
// precedence over its environment variable.
func TestEffectiveStringOptionAliasesAndPrecedence(t *testing.T) {
	for _, test := range []struct {
		name    string
		args    []string
		env     []gpuv1.EnvVar
		flags   []string
		envName string
		want    string
		set     bool
	}{
		{
			name:    "remote shorthand equals",
			args:    []string{"-r=localhost:5555"},
			envName: remoteHostEngineEnvName,
			flags:   []string{"--remote-hostengine-info", "-remote-hostengine-info", "--r", "-r"},
			want:    "localhost:5555",
			set:     true,
		},
		{
			name:    "remote long single dash",
			args:    []string{"-remote-hostengine-info", "localhost:5555"},
			envName: remoteHostEngineEnvName,
			flags:   []string{"--remote-hostengine-info", "-remote-hostengine-info", "--r", "-r"},
			want:    "localhost:5555",
			set:     true,
		},
		{
			name:    "argument overrides environment",
			args:    []string{"-a", ":9400"},
			env:     []gpuv1.EnvVar{{Name: metricsListenEnvName, Value: "127.0.0.1:9400"}},
			envName: metricsListenEnvName,
			flags:   []string{"--address", "-a"},
			want:    ":9400",
			set:     true,
		},
		{
			name:    "collectors shorthand equals",
			args:    []string{"-f=" + CustomMetricsFilePath},
			envName: metricsCollectorsEnvName,
			flags:   []string{"--collectors", "-f"},
			want:    CustomMetricsFilePath,
			set:     true,
		},
		{
			name:    "stop at delimiter",
			args:    []string{"--", "-r", "localhost:5555"},
			envName: remoteHostEngineEnvName,
			flags:   []string{"--remote-hostengine-info", "-remote-hostengine-info", "--r", "-r"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, _, set := effectiveStringOption(test.args, test.env, test.envName, test.flags...)
			assert.Equal(t, test.set, set)
			if test.set {
				assert.Equal(t, test.want, got)
			}
		})
	}
}

// TestServiceAddressRequiresLiteralWildcardAndPort checks that a literal metrics address is
// reachable through the Service.
func TestServiceAddressRequiresLiteralWildcardAndPort(t *testing.T) {
	for _, address := range []string{"$(EXPORTER_LISTEN_ADDRESS)", "$(EXPORTER_HOST):9400"} {
		assert.False(t, serviceAddress(address), "serviceAddress must only validate literal listeners")
	}
	assert.True(t, serviceAddress(":9400"))
}

// TestValidateUserOverrides checks which settings would break the metrics Service, probes, or
// collector mount.
func TestValidateUserOverrides(t *testing.T) {
	tests := map[string]struct {
		args []string
		env  []gpuv1.EnvVar
		want string
	}{
		"generated selector": {
			args: []string{"--config-file", "/etc/alternate.yaml"},
			want: "--config-file",
		},
		"generated selector equals form": {
			args: []string{"--config-file=/etc/alternate.yaml"},
			want: "--config-file",
		},
		"generated selector single dash form": {
			args: []string{"-config-file=/etc/alternate.yaml"},
			want: "-config-file",
		},
		"generated selector environment even when empty": {
			env:  []gpuv1.EnvVar{{Name: ConfigFileEnvName}},
			want: ConfigFileEnvName,
		},
		"listener conflicts with Service": {
			args: []string{"--address", ":9500"},
			want: "--address",
		},
		"address short alias with incompatible port": {
			args: []string{"--a", ":9500"},
			want: "--a",
		},
		"listener host conflicts with Service": {
			env:  []gpuv1.EnvVar{{Name: metricsListenEnvName, Value: "127.0.0.1:9400"}},
			want: metricsListenEnvName,
		},
		"expanded listener with wrong numeric port": {
			args: []string{"--address", "$(EXPORTER_HOST):9500"},
			want: "--address",
		},
		"expanded listener with non-numeric port": {
			args: []string{"--address", "$(EXPORTER_HOST):invalid"},
			want: "--address",
		},
		"listener env expands to the wrong port": {
			env: []gpuv1.EnvVar{
				{Name: "EXPORTER_PORT", Value: "9500"},
				{Name: metricsListenEnvName, Value: ":$(EXPORTER_PORT)"},
			},
			want: metricsListenEnvName,
		},
		"listener flag expands to the wrong port": {
			args: []string{"--address", ":$(EXPORTER_PORT)"},
			env:  []gpuv1.EnvVar{{Name: "EXPORTER_PORT", Value: "9500"}},
			want: "--address",
		},
		"escaped variable is literal": {
			env: []gpuv1.EnvVar{
				{Name: "EXPORTER_PORT", Value: "9400"},
				{Name: metricsListenEnvName, Value: ":$$(EXPORTER_PORT)"},
			},
			want: metricsListenEnvName,
		},
		"former CSV path needs migration": {
			args: []string{"-f", oldMetricsFilePath},
			want: CustomMetricsFilePath,
		},
		"double dash collectors alias needs migration": {
			args: []string{"--f", oldMetricsFilePath},
			want: CustomMetricsFilePath,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := ValidateUserOverrides(test.args, test.env)
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.want)
		})
	}
}

// TestValidateUserOverridesAllowsCompatibleOptions checks that supported settings pass through to
// the exporter.
func TestValidateUserOverridesAllowsCompatibleOptions(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		env  []gpuv1.EnvVar
	}{
		{name: "no overrides"},
		{name: "metrics wildcard listener", args: []string{"--address", ":9400"}},
		{
			name: "listener env expands an earlier port",
			env: []gpuv1.EnvVar{
				{Name: "EXPORTER_PORT", Value: "9400"},
				{Name: metricsListenEnvName, Value: ":$(EXPORTER_PORT)"},
			},
		},
		{name: "metrics IPv4 wildcard listener", env: []gpuv1.EnvVar{{Name: metricsListenEnvName, Value: "0.0.0.0:9400"}}},
		{name: "metrics IPv6 wildcard listener", args: []string{"-a", "[::]:9400"}},
		{name: "expanded IPv6 wildcard listener", args: []string{"-a", "[0:0:0:0:0:0:0:0]:9400"}},
		{
			name: "listener env supplied by kubelet",
			env:  []gpuv1.EnvVar{{Name: metricsListenEnvName, Value: "$(EXPORTER_LISTEN_ADDRESS)"}},
		},
		{name: "Kubernetes-expanded listener", args: []string{"--address", "$(EXPORTER_LISTEN_ADDRESS)"}},
		{name: "Kubernetes-expanded listener equals form", args: []string{"--address=$(EXPORTER_LISTEN_ADDRESS)"}},
		{name: "Kubernetes-expanded host with Service port", args: []string{"--address", "$(EXPORTER_HOST):9400"}},
		{name: "Kubernetes-expanded port with wildcard host", args: []string{"--address", "0.0.0.0:$(EXPORTER_PORT)"}},
		{name: "operator metrics path", args: []string{"--collectors=" + CustomMetricsFilePath}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, ValidateUserOverrides(test.args, test.env))
		})
	}
}
