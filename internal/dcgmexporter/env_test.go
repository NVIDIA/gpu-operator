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

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestEnv(t *testing.T) {
	enabled := true
	listen := corev1.EnvVar{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"}
	kubernetes := corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"}
	nodeName := corev1.EnvVar{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
	}}
	collectors := func(path string) corev1.EnvVar {
		return corev1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: path}
	}

	testCases := map[string]struct {
		spec gpuv1.DCGMExporterSpec
		opts Options
		want []corev1.EnvVar
	}{
		"defaults": {
			want: []corev1.EnvVar{listen, kubernetes, collectors(DefaultCollectors), nodeName},
		},
		"custom metrics CSV": {
			spec: gpuv1.DCGMExporterSpec{MetricsConfig: &gpuv1.DCGMExporterMetricsConfig{Name: "custom"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors("/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv"), nodeName},
		},
		"every optional setting, in order": {
			spec: gpuv1.DCGMExporterSpec{
				HPCJobMapping:   &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: &enabled},
				EnablePodLabels: &enabled,
				EnablePodUID:    &enabled,
			},
			opts: Options{RemoteHostEngine: "nvidia-dcgm:5555", EnableDRA: true},
			want: []corev1.EnvVar{listen, kubernetes, collectors(DefaultCollectors), nodeName,
				{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
				{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: gpuv1.DefaultDCGMJobMappingDir},
				{Name: "KUBERNETES_ENABLE_DRA", Value: "true"},
				{Name: "DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH", Value: "true"},
				{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"},
				{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID", Value: "true"},
				{Name: "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX", Value: ".*"},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, Resolve(&tc.spec, tc.opts).ContainerEnv(&tc.spec, logr.Discard()))
		})
	}
}

func TestMergeUserEnv(t *testing.T) {
	custom := &gpuv1.DCGMExporterMetricsConfig{Name: "custom"}
	operatorEnv := []corev1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
		{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/operator.csv"},
	}

	testCases := map[string]struct {
		spec    gpuv1.DCGMExporterSpec
		userEnv []gpuv1.EnvVar
		want    []corev1.EnvVar
	}{
		"no user env": {
			want: operatorEnv,
		},
		"an override is dropped from the operator's list and follows in the user's order": {
			userEnv: []gpuv1.EnvVar{
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"},
			},
			want: []corev1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"},
			},
		},
		"the former custom CSV path is rewritten": {
			spec:    gpuv1.DCGMExporterSpec{MetricsConfig: custom},
			userEnv: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/dcgm-metrics.csv"}},
			want: []corev1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv"},
			},
		},
		"a name the user sets twice keeps the last entry": {
			userEnv: []gpuv1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"},
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"},
			},
			want: []corev1.EnvVar{
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/operator.csv"},
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"},
			},
		},
		"an override stays after its latest dependency": {
			userEnv: []gpuv1.EnvVar{
				{Name: "DIR", Value: "/metrics"},
				{Name: "SNAPSHOT", Value: "$(DCGM_EXPORTER_COLLECTORS)"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(DIR)/$(DCGM_EXPORTER_LISTEN)"},
			},
			want: []corev1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/operator.csv"},
				{Name: "DIR", Value: "/metrics"},
				{Name: "SNAPSHOT", Value: "$(DCGM_EXPORTER_COLLECTORS)"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(DIR)/$(DCGM_EXPORTER_LISTEN)"},
			},
		},
		"escaped references do not keep an overridden default": {
			userEnv: []gpuv1.EnvVar{
				{Name: "LITERAL", Value: "$$(DCGM_EXPORTER_LISTEN)"},
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"},
			},
			want: []corev1.EnvVar{
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/operator.csv"},
				{Name: "LITERAL", Value: "$$(DCGM_EXPORTER_LISTEN)"},
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"},
			},
		},
		"the former path is kept without a custom CSV": {
			userEnv: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/dcgm-metrics.csv"}},
			want: []corev1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/dcgm-metrics.csv"},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			s := Resolve(&tc.spec, Options{})
			env := append([]corev1.EnvVar{}, operatorEnv...)
			assert.Equal(t, tc.want, s.mergeUserEnv(env, tc.userEnv, logr.Discard()))
		})
	}
}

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
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: &enabled, Env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_CONFIG_FILE"}}},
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
				{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/config.yaml"},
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
			assert.Equal(t, tc.want, Resolve(&tc.spec, Options{}).PodLabelAllowlist)
		})
	}
}

func TestLastOverrideUsesEarlierVariables(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		Env: []gpuv1.EnvVar{
			{Name: PodLabelsEnvName, Value: "false"},
			{Name: "EXPORT_LABELS", Value: "true"},
			{Name: PodLabelsEnvName, Value: "$(EXPORT_LABELS)"},
		},
	}
	settings := Resolve(spec, Options{})
	assert.Equal(t, []string{".*"}, settings.PodLabelAllowlist)
	assert.True(t, settings.APIAccess(spec).ReadsPods)
}

func TestCollectorsOverride(t *testing.T) {
	userEnv := []gpuv1.EnvVar{
		{Name: "METRICS_FILE", Value: "/etc/old.csv"},
		{Name: "CONFIG_DIR", Value: "/etc/custom"},
		{Name: CollectorsEnvName, Value: "$(METRICS_FILE)"},
		{Name: "METRICS_FILE", Value: "$(CONFIG_DIR)/intermediate.csv"},
		{Name: "METRICS_FILE", Value: "/etc/custom/counters.csv"},
	}

	for _, dra := range []bool{false, true} {
		s := Settings{EnableDRA: dra}
		env := s.ContainerEnv(&gpuv1.DCGMExporterSpec{Env: userEnv}, logr.Discard())
		values := ParseOverrides(env, nil)
		assert.Equal(t, "/etc/old.csv", values[CollectorsEnvName])
		assert.Equal(t, "/etc/custom/counters.csv", values["METRICS_FILE"])
	}

	t.Run("a self-reference reads the intermediate file", func(t *testing.T) {
		userEnv[4].Value = "$(METRICS_FILE).bak"
		s := Settings{}
		env := s.ContainerEnv(&gpuv1.DCGMExporterSpec{Env: userEnv}, logr.Discard())
		values := ParseOverrides(env, nil)
		assert.Equal(t, "/etc/old.csv", values[CollectorsEnvName])
		assert.Equal(t, "/etc/custom/intermediate.csv.bak", values["METRICS_FILE"])
	})
}
