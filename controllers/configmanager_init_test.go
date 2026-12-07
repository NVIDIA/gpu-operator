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
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestConfigManagerInitDisablesPrivilegeEscalation(t *testing.T) {
	testCases := []struct {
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

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			manifestPath := filepath.Join(cfg.root, tt.manifest)
			manifest, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			daemonSet := &appsv1.DaemonSet{}
			err = yaml.Unmarshal(manifest, daemonSet)
			require.NoError(t, err)
			containerContexts := make(map[string]*corev1.SecurityContext)
			for _, container := range daemonSet.Spec.Template.Spec.Containers {
				containerContexts[container.Name] = container.SecurityContext.DeepCopy()
			}
			policy := getDevicePluginTestInput("custom-config")
			policy.Spec.GPUFeatureDiscovery.Repository = policy.Spec.DevicePlugin.Repository
			policy.Spec.GPUFeatureDiscovery.Image = policy.Spec.DevicePlugin.Image
			policy.Spec.GPUFeatureDiscovery.Version = policy.Spec.DevicePlugin.Version

			err = tt.transform(daemonSet, &policy.Spec, clusterPolicyController)
			require.NoError(t, err)
			initContainer := findContainerByName(daemonSet.Spec.Template.Spec.InitContainers, "config-manager-init")
			require.NotNil(t, initContainer)
			require.NotNil(t, initContainer.SecurityContext)
			require.NotNil(t, initContainer.SecurityContext.AllowPrivilegeEscalation)
			assert.False(t, *initContainer.SecurityContext.AllowPrivilegeEscalation)
			oneShot := findEnvVarByName(initContainer.Env, "ONESHOT")
			require.NotNil(t, oneShot)
			assert.Equal(t, "true", oneShot.Value)
			sendSignal := findEnvVarByName(initContainer.Env, "SEND_SIGNAL")
			require.NotNil(t, sendSignal)
			assert.Equal(t, "false", sendSignal.Value)
			for _, container := range daemonSet.Spec.Template.Spec.Containers {
				assert.Equal(t, containerContexts[container.Name], container.SecurityContext,
					"security context for %s must be preserved", container.Name)
			}
		})
	}
}
