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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpuv1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

// TestGPUClusterDaemonSetRollout renders the shared settings through each operand.
func TestGPUClusterDaemonSetRollout(t *testing.T) {
	type manifestRenderer interface {
		getManifestObjects(context.Context, *gpuv1alpha1.GPUCluster, InfoCatalog) ([]*unstructured.Unstructured, error)
	}

	full := intstr.FromString("100%")
	states := map[string]struct {
		newState func(*testing.T) manifestRenderer
		// wantDefaultMaxUnavailable is the workload's own limit, or nil for the Kubernetes default.
		wantDefaultMaxUnavailable *intstr.IntOrString
	}{
		"standalone DCGM":    {newState: func(t *testing.T) manifestRenderer { return newTestDCGMState(t) }},
		"GPU config manager": {newState: func(t *testing.T) manifestRenderer { return newTestGPUConfigManagerState(t) }},
		"DCGM exporter":      {newState: func(t *testing.T) manifestRenderer { return newTestDCGMExporterState(t, false) }},
		"DRA plugin": {
			newState:                  func(t *testing.T) manifestRenderer { return newTestDRAState(t) },
			wantDefaultMaxUnavailable: &full,
		},
		"DRA validator": {
			newState:                  func(t *testing.T) manifestRenderer { return newTestDRAValidationState(t) },
			wantDefaultMaxUnavailable: &full,
		},
	}

	for name, test := range states {
		t.Run(name, func(t *testing.T) {
			state := test.newState(t)
			cr := exporterCR(&gpuv1.DCGMExporterSpec{})
			cr.Spec.DCGM = &gpuv1.DCGMSpec{Enabled: new(true)}
			cr.Spec.GPUConfigManager = &gpuv1.GPUConfigManagerSpec{Enabled: new(true)}
			catalog := draSupportedCatalog()

			// With no override, the DRA workloads keep their 100% limit.
			objects, err := state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			defaultStrategy := findDaemonSet(t, objects).Spec.UpdateStrategy
			assert.Equal(t, appsv1.RollingUpdateDaemonSetStrategyType, defaultStrategy.Type)
			if test.wantDefaultMaxUnavailable != nil {
				require.NotNil(t, defaultStrategy.RollingUpdate)
				assert.Equal(t, test.wantDefaultMaxUnavailable, defaultStrategy.RollingUpdate.MaxUnavailable)
			} else {
				assert.Nil(t, defaultStrategy.RollingUpdate)
			}

			for _, limit := range []intstr.IntOrString{intstr.FromInt(2), intstr.FromString("25%")} {
				cr.Spec.Daemonsets.RollingUpdate = &gpuv1.RollingUpdateSpec{MaxUnavailable: limit.String()}
				objects, err = state.getManifestObjects(t.Context(), cr, catalog)
				require.NoError(t, err)
				strategy := findDaemonSet(t, objects).Spec.UpdateStrategy
				require.NotNil(t, strategy.RollingUpdate)
				assert.Equal(t, &limit, strategy.RollingUpdate.MaxUnavailable)
			}

			cr.Spec.Daemonsets.RollingUpdate.MaxUnavailable = "101%"
			_, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.ErrorContains(t, err, "daemonsets.rollingUpdate.maxUnavailable")

			// OnDelete takes precedence over a rolling-update limit.
			cr.Spec.Daemonsets.UpdateStrategy = "OnDelete"
			objects, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			assert.Equal(t, appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType},
				findDaemonSet(t, objects).Spec.UpdateStrategy)

			// Persist a DaemonSet with an override the way a sync does, then clear the
			// override: the stored DaemonSet must get the workload default back.
			cr.Spec.Daemonsets.UpdateStrategy = "RollingUpdate"
			cr.Spec.Daemonsets.RollingUpdate.MaxUnavailable = "25%"
			objects, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			k8sClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build()
			skel := newTestSkel(t, k8sClient)
			noOwner := func(*unstructured.Unstructured) error { return nil }
			_, err = skel.createOrUpdateObjs(t.Context(), noOwner, []*unstructured.Unstructured{findByKind(objects, "DaemonSet")})
			require.NoError(t, err)

			persisted := &appsv1.DaemonSet{}
			key := client.ObjectKeyFromObject(findByKind(objects, "DaemonSet"))
			require.NoError(t, k8sClient.Get(t.Context(), key, persisted))
			require.Equal(t, "25%", persisted.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable.String())

			cr.Spec.Daemonsets.RollingUpdate = nil
			objects, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			assert.Equal(t, defaultStrategy, findDaemonSet(t, objects).Spec.UpdateStrategy)
			cleared := findByKind(objects, "DaemonSet")
			_, err = skel.createOrUpdateObjs(t.Context(), noOwner, []*unstructured.Unstructured{cleared})
			require.NoError(t, err)
			persisted = &appsv1.DaemonSet{}
			require.NoError(t, k8sClient.Get(t.Context(), key, persisted))
			assert.Equal(t, defaultStrategy, persisted.Spec.UpdateStrategy)
		})
	}
}
