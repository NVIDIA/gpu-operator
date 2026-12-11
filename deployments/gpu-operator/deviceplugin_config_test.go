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

package gpuoperator

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestDevicePluginConfigVolumeSizeLimit(t *testing.T) {
	helmPath, lookupErr := exec.LookPath("helm")
	if lookupErr != nil {
		t.Skip("helm binary not found in PATH")
	}
	testCases := []struct {
		name      string
		sizeLimit string
	}{
		{name: "omitted"},
		{name: "binary quantity", sizeLimit: "4Mi"},
		{name: "decimal quantity", sizeLimit: "4000000"},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			values := "devicePlugin:\n  config:\n    name: plugin-config\n"
			if tt.sizeLimit != "" {
				values += "    sizeLimit: \"" + tt.sizeLimit + "\"\n"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, helmPath, "template", "gpu-operator", ".",
				"--namespace", "gpu-operator", "--show-only", "templates/clusterpolicy.yaml", "--values", "-")
			command.Stdin = strings.NewReader(values)
			output, err := command.CombinedOutput()
			require.NoError(t, err, string(output))
			policy := &gpuv1.ClusterPolicy{}
			err = yaml.Unmarshal(output, policy)
			require.NoError(t, err)
			require.NotNil(t, policy.Spec.DevicePlugin.Config)
			assert.Equal(t, "plugin-config", policy.Spec.DevicePlugin.Config.Name)
			if tt.sizeLimit == "" {
				assert.Nil(t, policy.Spec.DevicePlugin.Config.SizeLimit)
				return
			}
			require.NotNil(t, policy.Spec.DevicePlugin.Config.SizeLimit)
			want := resource.MustParse(tt.sizeLimit)
			comparison := policy.Spec.DevicePlugin.Config.SizeLimit.Cmp(want)
			assert.Zero(t, comparison)
		})
	}
}
