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

package state

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpuv1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

// manifestRenderer is implemented by the GPUCluster operand states.
type manifestRenderer interface {
	getManifestObjects(context.Context, *gpuv1alpha1.GPUCluster, InfoCatalog) ([]*unstructured.Unstructured, error)
}

// TestGPUClusterDaemonSetPodSecurityContext renders the shared setting through each operand.
func TestGPUClusterDaemonSetPodSecurityContext(t *testing.T) {
	states := map[string]struct {
		newState   func(*testing.T) manifestRenderer
		privileged []string
	}{
		"standalone DCGM": {
			newState:   func(t *testing.T) manifestRenderer { return newTestDCGMState(t) },
			privileged: []string{"nvidia-dcgm-ctr"},
		},
		"DCGM exporter": {
			newState:   func(t *testing.T) manifestRenderer { return newTestDCGMExporterState(t, false) },
			privileged: []string{"nvidia-dcgm-exporter-dra"},
		},
		"DRA plugin": {
			newState:   func(t *testing.T) manifestRenderer { return newTestDRAState(t) },
			privileged: []string{"driver-validation", "gpu-config", "gpus", "compute-domains"},
		},
		"DRA validator": {
			newState: func(t *testing.T) manifestRenderer { return newTestDRAValidationState(t) },
		},
		"GPU config manager": {
			newState:   func(t *testing.T) manifestRenderer { return newTestGPUConfigManagerState(t) },
			privileged: []string{"driver-validation", "nvidia-gpu-config-manager"},
		},
	}

	for name, tc := range states {
		t.Run(name, func(t *testing.T) {
			state := tc.newState(t)
			cr := exporterCR(&gpuv1.DCGMExporterSpec{})
			cr.Spec.DCGM = &gpuv1.DCGMSpec{Enabled: new(true)}
			cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
			cr.Spec.GPUConfigManager = &gpuv1.GPUConfigManagerSpec{Enabled: new(true)}
			catalog := draSupportedCatalog()

			objects, err := state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			original := findDaemonSet(t, objects).Spec.Template.Spec
			assert.Nil(t, original.SecurityContext)

			cr.Spec.Daemonsets.PodSecurityContext = &corev1.PodSecurityContext{
				RunAsUser:          new(int64(1000)),
				RunAsNonRoot:       new(false),
				SELinuxOptions:     &corev1.SELinuxOptions{Type: "spc_t", Level: "s0"},
				FSGroup:            new(int64(2000)),
				SupplementalGroups: []int64{3000},
			}
			objects, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			configured := findDaemonSet(t, objects).Spec.Template.Spec
			assert.Equal(t, cr.Spec.Daemonsets.PodSecurityContext, configured.SecurityContext)
			assert.Equal(t, original.Containers, configured.Containers)
			assert.Equal(t, original.InitContainers, configured.InitContainers)
			checkContainerPrivileges(t, configured, tc.privileged)

			// Persist the DaemonSet the way a sync does, so it carries the hash annotation.
			k8sClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build()
			skel := newTestSkel(t, k8sClient)
			noOwner := func(*unstructured.Unstructured) error { return nil }
			configuredObj := findByKind(objects, "DaemonSet")
			_, err = skel.createOrUpdateObjs(t.Context(), noOwner, []*unstructured.Unstructured{configuredObj})
			require.NoError(t, err)
			persisted := &appsv1.DaemonSet{}
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(configuredObj), persisted))
			require.Equal(t, cr.Spec.Daemonsets.PodSecurityContext, persisted.Spec.Template.Spec.SecurityContext)

			// Clearing the setting restores the defaults on the persisted template.
			cr.Spec.Daemonsets.PodSecurityContext = nil
			objects, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			cleared := findByKind(objects, "DaemonSet")
			_, err = skel.createOrUpdateObjs(t.Context(), noOwner, []*unstructured.Unstructured{cleared})
			require.NoError(t, err)
			persisted = &appsv1.DaemonSet{}
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cleared), persisted))
			assert.Equal(t, original, persisted.Spec.Template.Spec)
		})
	}
}

// Comparing two renders alone would miss a container override lost in both.
func checkContainerPrivileges(t *testing.T, pod corev1.PodSpec, privileged []string) {
	t.Helper()
	contexts := make(map[string]*corev1.SecurityContext)
	for _, containers := range [][]corev1.Container{pod.InitContainers, pod.Containers} {
		for _, c := range containers {
			contexts[c.Name] = c.SecurityContext
		}
	}

	for _, name := range privileged {
		sc := contexts[name]
		require.NotNil(t, sc, name)
		assert.Equal(t, new(true), sc.Privileged, name)
		switch name {
		case "driver-validation", "gpu-config", "gpus", "compute-domains",
			"nvidia-gpu-config-manager", "nvidia-dcgm-exporter-dra":
			assert.Equal(t, new(int64(0)), sc.RunAsUser, name)
		}
	}
}
