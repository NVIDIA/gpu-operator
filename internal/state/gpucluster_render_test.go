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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

// fullSpecGPUCluster returns a CR exercising the optional DRA driver knobs: the
// computeDomains capability with controller/kubelet-plugin overrides and per-container
// env/resources on both kubelet plugins, and the GPU configuration manager env passed to the gpu-config init container.
func fullSpecGPUCluster() *nvidiav1alpha1.GPUCluster {
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ImagePullSecrets = []string{"registry-secret", "other-secret"}
	cr.Spec.DRADriver.GPUs.KubeletPlugin = nvidiav1alpha1.DRADriverKubeletPluginSpec{
		Env: []nvidiav1.EnvVar{{Name: "GPUS_EXTRA", Value: "1"}},
		Resources: &nvidiav1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
		Healthcheck: &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(52000))},
	}
	cr.Spec.GPUConfigManager = &nvidiav1.GPUConfigManagerSpec{
		Env: []nvidiav1.EnvVar{{Name: "GPU_CONFIG_NO_MODULE_TIMEOUT", Value: "10m"}},
	}
	cr.Spec.DRADriver.ComputeDomains = nvidiav1alpha1.DRADriverComputeDomainsSpec{
		Enabled: new(true),
		Controller: nvidiav1alpha1.DRADriverControllerSpec{
			Env: []nvidiav1.EnvVar{{Name: "CD_CONTROLLER_EXTRA", Value: "1"}},
		},
		KubeletPlugin: nvidiav1alpha1.DRADriverKubeletPluginSpec{
			Env: []nvidiav1.EnvVar{{Name: "CD_PLUGIN_EXTRA", Value: "1"}},
			Resources: &nvidiav1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("300m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
			},
		},
	}
	return cr
}

func TestGPUClusterDaemonsetsPriorityClass(t *testing.T) {
	states := map[string]interface {
		getManifestObjects(context.Context, *nvidiav1alpha1.GPUCluster, InfoCatalog) ([]*unstructured.Unstructured, error)
	}{
		"dcgm":          newTestDCGMState(t),
		"dcgm-exporter": newTestDCGMExporterState(t, false),
		"dra-validator": newTestDRAValidationState(t),
		"dra-driver":    newTestDRAState(t),
		"gpu-config":    newTestGPUConfigManagerState(t),
	}
	tests := map[string]struct {
		priorityClassName string
		want              string
	}{
		"custom":       {priorityClassName: "custom-gpu-priority", want: "custom-gpu-priority"},
		"unset":        {priorityClassName: "", want: "system-node-critical"},
		"yaml-boolean": {priorityClassName: "on", want: "on"},
		"yaml-null":    {priorityClassName: "null", want: "null"},
	}
	for stateName, s := range states {
		t.Run(stateName, func(t *testing.T) {
			for name, tc := range tests {
				t.Run(name, func(t *testing.T) {
					cr := sampleGPUCluster()
					cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}
					cr.Spec.DCGMExporter = &nvidiav1.DCGMExporterSpec{Enabled: new(true)}
					cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
					cr.Spec.GPUConfigManager = &nvidiav1.GPUConfigManagerSpec{Enabled: new(true)}
					cr.Spec.Daemonsets.PriorityClassName = tc.priorityClassName

					objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
					require.NoError(t, err)
					t.Run("daemonset", func(t *testing.T) {
						ds := findDaemonSet(t, objs)
						require.Equal(t, tc.want, ds.Spec.Template.Spec.PriorityClassName)
					})
					if stateName == "dra-driver" {
						t.Run("controller", func(t *testing.T) {
							deployment := findDeployment(t, objs)
							require.Equal(t, tc.want, deployment.Spec.Template.Spec.PriorityClassName)
						})
					}
				})
			}
		})
	}
}

// containerSecurity is the securityContext of one container in a rendered pod.
type containerSecurity struct {
	name string
	sc   *corev1.SecurityContext
}

func containerSecurityContexts(spec corev1.PodSpec) []containerSecurity {
	out := make([]containerSecurity, 0, len(spec.InitContainers)+len(spec.Containers))
	for i := range spec.InitContainers {
		c := spec.InitContainers[i]
		out = append(out, containerSecurity{name: "init/" + c.Name, sc: c.SecurityContext})
	}
	for i := range spec.Containers {
		c := spec.Containers[i]
		out = append(out, containerSecurity{name: c.Name, sc: c.SecurityContext})
	}
	return out
}

// TestGPUClusterDaemonsetsPodSecurityContext renders each GPUCluster DaemonSet with
// spec.daemonsets.podSecurityContext. ClusterPolicy already copies that field onto operand
// pods (see TestClusterPolicyDaemonsetsPodSecurityContext); these renders must do the same
// while leaving the container securityContext, including privileged and runAsUser, unchanged.
func TestGPUClusterDaemonsetsPodSecurityContext(t *testing.T) {
	podSecurityContext := &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{
			Type:  "spc_t",
			Level: "s0",
		},
		// Distinct from the container runAsUser the templates pin, so a pod-level UID
		// cannot replace the root user those containers require.
		RunAsUser: new(int64(1000)),
	}

	type renderer interface {
		getManifestObjects(context.Context, *nvidiav1alpha1.GPUCluster, InfoCatalog) ([]*unstructured.Unstructured, error)
	}
	states := map[string]renderer{
		"dcgm":          newTestDCGMState(t),
		"dcgm-exporter": newTestDCGMExporterState(t, false),
		"dra-validator": newTestDRAValidationState(t),
		"dra-driver":    newTestDRAState(t),
	}

	// Container securityContext values the operand needs regardless of the pod context.
	type wantContainer struct {
		privileged bool
		runAsUser  *int64
	}
	required := map[string]map[string]wantContainer{
		"dcgm": {
			"nvidia-dcgm-ctr": {privileged: true},
		},
		"dcgm-exporter": {
			"nvidia-dcgm-exporter-dra": {privileged: true},
		},
		"dra-driver": {
			"init/driver-validation": {privileged: true, runAsUser: new(int64(0))},
			"gpus":                   {privileged: true},
			"compute-domains":        {privileged: true},
		},
	}

	render := func(t *testing.T, s renderer, psc *corev1.PodSecurityContext) *appsv1.DaemonSet {
		t.Helper()
		cr := sampleGPUCluster()
		cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}
		cr.Spec.DCGMExporter = &nvidiav1.DCGMExporterSpec{Enabled: new(true)}
		cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
		cr.Spec.Daemonsets.PodSecurityContext = psc

		objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
		require.NoError(t, err)
		return findDaemonSet(t, objs)
	}

	for stateName, s := range states {
		t.Run(stateName, func(t *testing.T) {
			base := render(t, s, nil)
			withContext := render(t, s, podSecurityContext)

			require.Nil(t, base.Spec.Template.Spec.SecurityContext)
			require.Equal(t, podSecurityContext, withContext.Spec.Template.Spec.SecurityContext)
			require.Equal(t, containerSecurityContexts(base.Spec.Template.Spec), containerSecurityContexts(withContext.Spec.Template.Spec))

			got := map[string]*corev1.SecurityContext{}
			for _, c := range containerSecurityContexts(withContext.Spec.Template.Spec) {
				got[c.name] = c.sc
			}
			for name, want := range required[stateName] {
				sc, ok := got[name]
				require.Truef(t, ok, "container %s not rendered", name)
				require.NotNil(t, sc)
				require.NotNil(t, sc.Privileged)
				require.Equal(t, want.privileged, *sc.Privileged)
				if want.runAsUser != nil {
					require.NotNil(t, sc.RunAsUser)
					require.Equal(t, *want.runAsUser, *sc.RunAsUser)
				}
			}
		})
	}
}

// TestGPUClusterRenderGolden renders each GPUCluster operand's manifests end to end and
// byte-compares the full YAML stream against fixtures in testdata/golden, so unintended
// template changes surface as diffs (mirroring the NVIDIADriver renderer tests).
func TestGPUClusterRenderGolden(t *testing.T) {
	cases := []struct {
		name   string
		render func(t *testing.T) []*unstructured.Unstructured
	}{
		{
			// gpus capability only: computeDomains defaults to disabled in-code.
			name: "gpucluster-dra-driver-gpus-only",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDRAState(t)
				objs, err := s.getManifestObjects(context.Background(), sampleGPUCluster(), draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			name: "gpucluster-dra-driver-passthrough-support",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDRAState(t)
				gpuCluster := sampleGPUCluster()
				gpuCluster.Spec.DRADriver.FeatureGates["PassthroughSupport"] = true
				objs, err := s.getManifestObjects(context.Background(), gpuCluster, draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			name: "gpucluster-dra-driver-full-spec",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDRAState(t)
				objs, err := s.getManifestObjects(context.Background(), fullSpecGPUCluster(), draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			name: "gpucluster-dra-validation",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDRAValidationState(t)
				objs, err := s.getManifestObjects(context.Background(), sampleGPUCluster(), draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			name: "gpucluster-gpu-config-manager",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestGPUConfigManagerState(t)
				cr := sampleGPUCluster()
				cr.Spec.GPUConfigManager = &nvidiav1.GPUConfigManagerSpec{Enabled: new(true)}
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			name: "gpucluster-dcgm",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDCGMState(t)
				cr := sampleGPUCluster()
				cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			// dcgm disabled: the exporter runs its embedded nv-hostengine.
			name: "gpucluster-dcgm-exporter-embedded",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDCGMExporterState(t, false)
				objs, err := s.getManifestObjects(context.Background(), exporterCR(&nvidiav1.DCGMExporterSpec{}), draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			// enablePodLabels adds the pod-labels env on top of the pod attribution
			// that every DRA exporter gets.
			name: "gpucluster-dcgm-exporter-pod-metadata",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDCGMExporterState(t, false)
				cr := exporterCR(&nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true)})
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
		{
			// dcgm enabled: the exporter wires DCGM_REMOTE_HOSTENGINE_INFO to the
			// standalone hostengine Service.
			name: "gpucluster-dcgm-exporter-remote-engine",
			render: func(t *testing.T) []*unstructured.Unstructured {
				s := newTestDCGMExporterState(t, false)
				cr := exporterCR(&nvidiav1.DCGMExporterSpec{})
				cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				return objs
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := tc.render(t)
			require.NotEmpty(t, objs)

			actual, err := getYAMLString(objs)
			require.NoError(t, err)

			expected, err := os.ReadFile(filepath.Join(manifestResultDir, tc.name+".yaml"))
			require.NoError(t, err)
			require.Equal(t, string(expected), actual)
		})
	}
}
