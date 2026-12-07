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

package controllers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestDevicePluginConfigVolumeSizeLimit(t *testing.T) {
	operands := []struct {
		name      string
		manifest  string
		transform func(*appsv1.DaemonSet, *gpuv1.ClusterPolicySpec, ClusterPolicyController) error
	}{
		{
			name:      "device-plugin",
			manifest:  "assets/state-device-plugin/0500_daemonset.yaml",
			transform: TransformDevicePlugin,
		},
		{
			name:      "gpu-feature-discovery",
			manifest:  "assets/gpu-feature-discovery/0500_daemonset.yaml",
			transform: TransformGPUDiscoveryPlugin,
		},
		{
			name:      "mps-control-daemon",
			manifest:  "assets/state-mps-control-daemon/0400_daemonset.yaml",
			transform: TransformMPSControlDaemon,
		},
	}
	settings := []struct {
		name        string
		sizeLimit   string
		withoutName bool
		wantError   bool
	}{
		{name: "omitted"},
		{name: "binary quantity", sizeLimit: "4Mi"},
		{name: "decimal quantity", sizeLimit: "4000000"},
		{name: "zero", sizeLimit: "0", wantError: true},
		{name: "negative", sizeLimit: "-1Mi", wantError: true},
		{name: "valid without config name", sizeLimit: "4Mi", withoutName: true},
		{name: "zero without config name", sizeLimit: "0", withoutName: true, wantError: true},
	}

	for _, operand := range operands {
		t.Run(operand.name, func(t *testing.T) {
			for _, setting := range settings {
				t.Run(setting.name, func(t *testing.T) {
					manifestPath := filepath.Join(cfg.root, operand.manifest)
					manifest, err := os.ReadFile(manifestPath)
					require.NoError(t, err)
					daemonSet := &appsv1.DaemonSet{}
					err = yaml.Unmarshal(manifest, daemonSet)
					require.NoError(t, err)
					policy := getDevicePluginTestInput("custom-config")
					policy.Spec.GPUFeatureDiscovery.Repository = policy.Spec.DevicePlugin.Repository
					policy.Spec.GPUFeatureDiscovery.Image = policy.Spec.DevicePlugin.Image
					policy.Spec.GPUFeatureDiscovery.Version = policy.Spec.DevicePlugin.Version
					if setting.sizeLimit != "" {
						limit := resource.MustParse(setting.sizeLimit)
						// Decimal storage is held by pointer, so modifying the generated
						// quantity below shows whether the transform copied it.
						limit.ToDec()
						policy.Spec.DevicePlugin.Config.SizeLimit = &limit
					}
					if setting.withoutName {
						policy.Spec.DevicePlugin.Config.Name = ""
					}

					err = operand.transform(daemonSet, &policy.Spec, clusterPolicyController)
					if setting.wantError {
						assert.ErrorContains(t, err, "devicePlugin.config.sizeLimit must be greater than zero")
						return
					}
					require.NoError(t, err)
					var configVolume *corev1.Volume
					for i := range daemonSet.Spec.Template.Spec.Volumes {
						volume := &daemonSet.Spec.Template.Spec.Volumes[i]
						if volume.Name == "config" {
							assert.Nil(t, configVolume, "config volume must occur once")
							configVolume = volume
						}
					}
					if setting.withoutName {
						assert.Nil(t, configVolume)
						return
					}
					require.NotNil(t, configVolume)
					require.NotNil(t, configVolume.EmptyDir)
					assert.Empty(t, configVolume.EmptyDir.Medium)
					if setting.sizeLimit == "" {
						assert.Nil(t, configVolume.EmptyDir.SizeLimit)
						return
					}
					require.NotNil(t, configVolume.EmptyDir.SizeLimit)
					want := resource.MustParse(setting.sizeLimit)
					comparison := configVolume.EmptyDir.SizeLimit.Cmp(want)
					assert.Zero(t, comparison)
					one := resource.MustParse("1")
					configVolume.EmptyDir.SizeLimit.Add(one)
					comparison = policy.Spec.DevicePlugin.Config.SizeLimit.Cmp(want)
					assert.Zero(t, comparison, "generated volume must not alias the policy quantity")
				})
			}
		})
	}
}
