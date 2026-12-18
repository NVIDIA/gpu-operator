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

package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImagePath(t *testing.T) {
	t.Run("valid spec builds repo/image:tag", func(t *testing.T) {
		path, err := ImagePath(&DriverSpec{Repository: "nvcr.io/nvidia", Image: "driver", Version: "535"})
		require.NoError(t, err)
		assert.Equal(t, "nvcr.io/nvidia/driver:535", path)
	})

	t.Run("sha256 version builds a digest reference", func(t *testing.T) {
		path, err := ImagePath(&DriverSpec{Repository: "nvcr.io/nvidia", Image: "driver", Version: "sha256:abc"})
		require.NoError(t, err)
		assert.Equal(t, "nvcr.io/nvidia/driver@sha256:abc", path)
	})

	t.Run("kbld passthrough when repository and version are empty", func(t *testing.T) {
		path, err := ImagePath(&DriverSpec{Image: "nvcr.io/nvidia/driver@sha256:abc"})
		require.NoError(t, err)
		assert.Equal(t, "nvcr.io/nvidia/driver@sha256:abc", path)
	})

	t.Run("incomplete spec (empty repository) is rejected", func(t *testing.T) {
		// A partial CR spec must fail fast; an env value must not rescue it.
		t.Setenv("DRIVER_IMAGE", "from-env/driver:v9")
		path, err := ImagePath(&DriverSpec{Image: "driver", Version: "535"})
		require.Error(t, err)
		assert.Empty(t, path)
		assert.ErrorContains(t, err, "invalid image specification")
	})

	t.Run("incomplete spec (empty image) is rejected", func(t *testing.T) {
		path, err := ImagePath(&DriverSpec{Repository: "nvcr.io/nvidia", Version: "535"})
		require.Error(t, err)
		assert.Empty(t, path)
		assert.ErrorContains(t, err, "invalid image specification")
	})

	t.Run("incomplete spec (empty version) is rejected", func(t *testing.T) {
		path, err := ImagePath(&DriverSpec{Repository: "nvcr.io/nvidia", Image: "driver"})
		require.Error(t, err)
		assert.Empty(t, path)
		assert.ErrorContains(t, err, "invalid image specification")
	})

	t.Run("unsupported spec type errors", func(t *testing.T) {
		path, err := ImagePath("not-a-spec")
		require.Error(t, err)
		assert.Empty(t, path)
		assert.ErrorContains(t, err, "invalid type to construct image path")
	})

	t.Run("nil spec errors", func(t *testing.T) {
		path, err := ImagePath(nil)
		require.Error(t, err)
		assert.Empty(t, path)
		assert.ErrorContains(t, err, "invalid nil spec")
	})

	t.Run("typed nil spec errors", func(t *testing.T) {
		path, err := ImagePath((*GPUDirectStorageSpec)(nil))
		require.Error(t, err)
		assert.Empty(t, path)
		assert.ErrorContains(t, err, "invalid nil spec")
	})
}

func TestDCGMExporterPodLabelAllowlist(t *testing.T) {
	podLabelsEnv := func(value string) EnvVar {
		return EnvVar{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: value}
	}
	allowlistEnv := EnvVar{Name: "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX", Value: "^app$"}
	enabled := true

	testCases := map[string]struct {
		spec DCGMExporterSpec
		want []string
	}{
		"pod labels off": {
			spec: DCGMExporterSpec{},
			want: nil,
		},
		"pod labels on with an allowlist": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, PodLabelAllowlistRegex: []string{"^app$", "^team$"}},
			want: []string{"^app$", "^team$"},
		},
		"pod labels on without an allowlist": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled},
			want: []string{".*"},
		},
		"pod labels on in env without an allowlist": {
			spec: DCGMExporterSpec{Env: []EnvVar{podLabelsEnv("true")}},
			want: []string{".*"},
		},
		"pod labels on in env as 1": {
			spec: DCGMExporterSpec{Env: []EnvVar{podLabelsEnv("1")}},
			want: []string{".*"},
		},
		"pod labels env not a bool keeps the spec on": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, Env: []EnvVar{podLabelsEnv("yes")}},
			want: []string{".*"},
		},
		"pod labels env not a bool keeps the spec off": {
			spec: DCGMExporterSpec{Env: []EnvVar{podLabelsEnv("yes")}},
			want: nil,
		},
		"pod labels turned off in env": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, Env: []EnvVar{podLabelsEnv("false")}},
			want: nil,
		},
		"allowlist set in env": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, Env: []EnvVar{allowlistEnv}},
			want: nil,
		},
		"config file selected by environment": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, Env: []EnvVar{
				{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/config.yaml"},
			}},
		},
		"config file selected by argument": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"--config-file", "/config.yaml"}},
		},
		"config file with labels enabled by environment": {
			spec: DCGMExporterSpec{Env: []EnvVar{podLabelsEnv("true")}, Args: []string{"--config-file=/config.yaml"}},
		},
		"single dash config file": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"-config-file=/config.yaml"}},
		},
		"explicit allowlist overrides the file": {
			spec: DCGMExporterSpec{
				EnablePodLabels: &enabled, Args: []string{"--config-file=/config.yaml"},
				PodLabelAllowlistRegex: []string{"^team$"},
			},
			want: []string{"^team$"},
		},
		"web config is unrelated to pod labels": {
			spec: DCGMExporterSpec{EnablePodLabels: &enabled, Args: []string{"--web-config-file=/web.yaml"}},
			want: []string{".*"},
		},
		"pod UID only": {
			spec: DCGMExporterSpec{EnablePodUID: &enabled},
			want: nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.spec.EffectivePodLabelAllowlist())
		})
	}
}
