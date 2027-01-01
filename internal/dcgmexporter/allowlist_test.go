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

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestDCGMExporterPodLabelAllowlist(t *testing.T) {
	podLabelsEnv := func(value string) gpuv1.EnvVar {
		return gpuv1.EnvVar{Name: PodLabelsEnvName, Value: value}
	}
	allowlistEnv := gpuv1.EnvVar{Name: PodLabelAllowlistEnvName, Value: "^app$"}
	enabled := true

	testCases := map[string]struct {
		spec gpuv1.DCGMExporterSpec
		want []string
	}{
		"argument enables labels over environment": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{podLabelsEnv("false")}, Args: []string{"--kubernetes-enable-pod-labels"}},
			want: []string{".*"},
		},
		"argument disables labels": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"-kubernetes-enable-pod-labels=false"}},
		},
		"explicit argument filter": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"--kubernetes-pod-label-allowlist-regex=^team$"}},
		},
		"flags after terminator are positional": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"--", "--config-file=/config.yaml", "--kubernetes-enable-pod-labels=false"}},
			want: []string{".*"},
		},
		"direct reference to earlier variable": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{{Name: "LABELS", Value: "true"}, podLabelsEnv("$(LABELS)")}},
			want: []string{".*"},
		},
		"forward reference stays unresolved": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{podLabelsEnv("$(LABELS)"), {Name: "LABELS", Value: "true"}}},
		},
		"empty path selects no file": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Env: []gpuv1.EnvVar{{Name: ConfigFileEnvName}}},
			want: []string{".*"},
		},
		"empty filter never widens access": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Env: []gpuv1.EnvVar{{Name: allowlistEnv.Name}}},
		},
		"pod labels off": {
			spec: gpuv1.DCGMExporterSpec{},
			want: nil,
		},
		"pod labels on with an allowlist": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, PodLabelAllowlistRegex: []string{"^app$", "^team$"}},
			want: []string{"^app$", "^team$"},
		},
		"pod labels on without an allowlist": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled},
			want: []string{".*"},
		},
		"pod labels on in env without an allowlist": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{podLabelsEnv("true")}},
			want: []string{".*"},
		},
		"pod labels on in env as 1": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{podLabelsEnv("1")}},
			want: []string{".*"},
		},
		"pod labels env not a bool keeps the spec on": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Env: []gpuv1.EnvVar{podLabelsEnv("yes")}},
			want: []string{".*"},
		},
		"pod labels env not a bool keeps the spec off": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{podLabelsEnv("yes")}},
			want: nil,
		},
		"pod labels turned off in env": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Env: []gpuv1.EnvVar{podLabelsEnv("false")}},
			want: nil,
		},
		"allowlist set in env": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Env: []gpuv1.EnvVar{allowlistEnv}},
			want: nil,
		},
		"config file selected by environment": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Env: []gpuv1.EnvVar{
				{Name: ConfigFileEnvName, Value: "/config.yaml"},
			}},
		},
		"config file selected by argument": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"--config-file", "/config.yaml"}},
		},
		"config file with labels enabled by environment": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{podLabelsEnv("true")}, Args: []string{"--config-file=/config.yaml"}},
		},
		"single dash config file": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"-config-file=/config.yaml"}},
		},
		"explicit allowlist overrides the file": {
			spec: gpuv1.DCGMExporterSpec{
				EnablePodLabels: &enabled, Args: []string{"--config-file=/config.yaml"},
				PodLabelAllowlistRegex: []string{"^team$"},
			},
			want: []string{"^team$"},
		},
		"web config is unrelated to pod labels": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"--web-config-file=/web.yaml"}},
			want: []string{".*"},
		},
		"pod UID only": {
			spec: gpuv1.DCGMExporterSpec{EnablePodUID: &enabled},
			want: nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			env := MetadataEnv(&tc.spec)
			for _, v := range tc.spec.Env {
				env = append(env, corev1.EnvVar{Name: v.Name, Value: v.Value})
			}
			overrides := ParseOverrides(env, tc.spec.Args)
			assert.Equal(t, tc.want, overrides.PodLabelAllowlist(&tc.spec))
		})
	}
}
