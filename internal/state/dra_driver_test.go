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
	"strings"
	"testing"

	"github.com/regclient/regclient/types/ref"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/gpuconfig/decision"
)

const draManifestDir = "../../manifests/state-dra-driver"

func newTestDRAState(t *testing.T) *stateDRADriver {
	t.Helper()
	t.Setenv("VALIDATOR_IMAGE", "nvcr.io/nvidia/gpu-operator-validator:test")
	s, err := NewStateDRADriver(fake.NewClientBuilder().Build(), "test-operator", runtime.NewScheme(), draManifestDir)
	require.NoError(t, err)
	return s.(*stateDRADriver)
}

func sampleGPUCluster() *nvidiav1alpha1.GPUCluster {
	return &nvidiav1alpha1.GPUCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "gpucluster-sample"},
		Spec: nvidiav1alpha1.GPUClusterSpec{
			DRADriver: nvidiav1alpha1.DRADriverSpec{
				Repository:      "nvcr.io/nvidia",
				Image:           "k8s-dra-driver-gpu",
				Version:         "v0.1.0",
				ImagePullPolicy: "IfNotPresent",
				FeatureGates:    map[string]bool{"MPSSupport": true, "AdminAccess": false},
			},
			Daemonsets: nvidiav1.DaemonsetsSpec{
				Tolerations: []corev1.Toleration{{
					Key:      "nvidia.com/gpu",
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoSchedule,
				}},
				PriorityClassName: "system-node-critical",
			},
			HostPaths: nvidiav1alpha1.HostPathsSpec{
				DriverInstallDir: "/run/nvidia/driver",
				KubeletRootDir:   "/var/lib/kubelet",
			},
		},
	}
}

func draSupportedCatalog() InfoCatalog {
	catalog := NewInfoCatalog()
	catalog.Add(InfoTypeClusterInfo, testClusterInfo{
		draSupported:   true,
		draResourceGVR: schema.GroupVersionResource{Group: "resource.k8s.io", Version: "v1", Resource: "deviceclasses"},
	})
	return catalog
}

func TestDRADriverRenderFullImageReference(t *testing.T) {
	testCases := map[string]string{
		"tag":         "registry.example.com:5000/nvidia/dra-driver:v0.5.1",
		"digest":      "registry.example.com/nvidia/dra-driver@sha256:" + strings.Repeat("a", 64),
		"IPv6 tag":    "[2001:db8::1]:5000/nvidia/dra-driver:v0.5.1",
		"IPv6 digest": "[2001:db8::1]:5000/nvidia/dra-driver@sha256:" + strings.Repeat("a", 64),
	}
	for name, image := range testCases {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			const validatorImage = "[2001:db8::1]:5000/nvidia/gpu-operator-validator:test"
			_, err := ref.New(image)
			require.NoError(t, err, "driver fixture must be a valid image reference")
			_, err = ref.New(validatorImage)
			require.NoError(t, err, "validator fixture must be a valid image reference")
			t.Setenv("VALIDATOR_IMAGE", validatorImage)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.Repository = ""
			cr.Spec.DRADriver.Image = image
			cr.Spec.DRADriver.Version = ""
			cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)

			objs, err := s.getManifestObjects(t.Context(), cr, draSupportedCatalog())
			require.NoError(t, err)
			ds := findDaemonSet(t, objs)
			require.NotEmpty(t, ds.Spec.Template.Spec.Containers)
			for _, container := range ds.Spec.Template.Spec.Containers {
				assert.Equal(t, image, container.Image)
			}
			require.NotEmpty(t, ds.Spec.Template.Spec.InitContainers)
			assert.Equal(t, validatorImage, ds.Spec.Template.Spec.InitContainers[0].Image)
			dep := findDeployment(t, objs)
			require.NotEmpty(t, dep.Spec.Template.Spec.Containers)
			for _, container := range dep.Spec.Template.Spec.Containers {
				assert.Equal(t, image, container.Image)
			}
		})
	}
}

func TestDRADriverRenderRejectsMixedImageFields(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	testCases := map[string]struct {
		image   string
		version string
	}{
		"tagged image with tag":          {image: "dra-driver:v0.5.1", version: "v0.5.2"},
		"tagged image with digest":       {image: "dra-driver:v0.5.1", version: digest},
		"full tagged reference with tag": {image: "registry.example.com/nvidia/dra-driver:v0.5.1", version: "v0.5.2"},
		"digest reference with digest":   {image: "dra-driver@" + digest, version: digest},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.Image = tc.image
			cr.Spec.DRADriver.Version = tc.version

			objs, err := s.getManifestObjects(t.Context(), cr, draSupportedCatalog())
			require.ErrorContains(t, err, "repository and version must be empty when image contains a tag or digest")
			require.Empty(t, objs)
		})
	}
}

func TestDRADriverRenderGPUsCut(t *testing.T) {
	s := newTestDRAState(t)

	objs, err := s.getManifestObjects(context.Background(), sampleGPUCluster(), draSupportedCatalog())
	require.NoError(t, err)
	require.NotEmpty(t, objs)

	kinds := map[string]int{}
	for _, o := range objs {
		kinds[o.GetKind()]++
	}
	assert.Equal(t, 1, kinds["ServiceAccount"])
	assert.Equal(t, 1, kinds["ClusterRole"])
	assert.Equal(t, 1, kinds["ClusterRoleBinding"])
	assert.Equal(t, 4, kinds["DeviceClass"], "expected gpu.nvidia.com, mig.nvidia.com, vfio.gpu.nvidia.com and admin.gpu.nvidia.com")
	assert.Equal(t, 1, kinds["DaemonSet"])

	// DeviceClass apiVersion is injected from discovery, not hardcoded.
	for _, o := range objs {
		if o.GetKind() == "DeviceClass" {
			assert.Equal(t, "resource.k8s.io/v1", o.GetAPIVersion())
		}
	}

	ds := findDaemonSet(t, objs)
	podSpec := ds.Spec.Template.Spec

	// First init container is the DRA validator, privileged, with the verified mount
	// plan and no /driver-root symlink machinery; the gpu-config init container follows.
	require.Len(t, podSpec.InitContainers, 2)
	initCtr := podSpec.InitContainers[0]
	assert.Equal(t, "driver-validation", initCtr.Name)
	assert.Equal(t, "nvcr.io/nvidia/gpu-operator-validator:test", initCtr.Image)
	require.NotNil(t, initCtr.SecurityContext)
	require.NotNil(t, initCtr.SecurityContext.Privileged)
	assert.True(t, *initCtr.SecurityContext.Privileged)
	assert.ElementsMatch(t,
		[]string{"host-root", "driver-install-dir", "validations"},
		mountNames(initCtr.VolumeMounts))

	// Single gpus container in this cut.
	require.Len(t, podSpec.Containers, 1)
	gpus := podSpec.Containers[0]
	assert.Equal(t, "gpus", gpus.Name)
	assert.Equal(t, "nvcr.io/nvidia/k8s-dra-driver-gpu:v0.1.0", gpus.Image)

	// Sources the driver-ready contract and execs the plugin (no prestart.sh).
	args := strings.Join(gpus.Args, "\n")
	assert.Contains(t, args, "source /run/nvidia/validations/driver-ready")
	assert.Contains(t, args, "exec gpu-kubelet-plugin")

	env := envMap(gpus.Env)
	assert.Equal(t, "nvcr.io/nvidia/k8s-dra-driver-gpu:v0.1.0", env["IMAGE_NAME"])
	assert.Contains(t, gpus.Env, corev1.EnvVar{
		Name: "SERVICE_ACCOUNT_NAME",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.serviceAccountName"},
		},
	})
	// FEATURE_GATES is sorted so reconciles do not churn the pod spec.
	assert.Equal(t, "AdminAccess=false,MPSSupport=true", env["FEATURE_GATES"])
	// NVIDIA_DRIVER_ROOT / DRIVER_ROOT_CTR_PATH must be sourced, never hardcoded.
	_, hasRoot := env["NVIDIA_DRIVER_ROOT"]
	assert.False(t, hasRoot, "NVIDIA_DRIVER_ROOT must come from driver-ready, not the pod spec")
	_, hasCtrPath := env["DRIVER_ROOT_CTR_PATH"]
	assert.False(t, hasCtrPath, "DRIVER_ROOT_CTR_PATH must come from driver-ready, not the pod spec")

	// No /driver-root or /driver-root-parent volumes; validations is the host's
	// /run/nvidia/validations so the validator can see .driver-ctr-ready.
	for _, v := range podSpec.Volumes {
		assert.NotEqual(t, "driver-root", v.Name)
		assert.NotEqual(t, "driver-root-parent", v.Name)
	}
	assert.NotNil(t, findVolume(t, ds, "validations").HostPath)
	// The host-vs-containerized driver branch is a per-node runtime probe, so the
	// plugin container must carry both mounts.
	assert.NotNil(t, findVolume(t, ds, "host-root").HostPath)
	assert.NotNil(t, findVolume(t, ds, "driver-install-dir").HostPath)

	// Shared daemonsets toleration is applied.
	require.NotEmpty(t, podSpec.Tolerations)
	assert.Equal(t, "nvidia.com/gpu", podSpec.Tolerations[0].Key)
}

func TestDRADriverHealthcheckPortOverride(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.GPUs.KubeletPlugin.Healthcheck = &nvidiav1alpha1.DRADriverHealthcheckSpec{
		Port: new(int32(52000)),
	}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	gpus := findDaemonSet(t, objs).Spec.Template.Spec.Containers[0]
	assert.Equal(t, "52000", envMap(gpus.Env)["HEALTHCHECK_PORT"])
	require.NotNil(t, gpus.StartupProbe)
	assert.Equal(t, int32(52000), gpus.StartupProbe.GRPC.Port)
	require.NotNil(t, gpus.LivenessProbe)
	assert.Equal(t, int32(52000), gpus.LivenessProbe.GRPC.Port)
}

func TestDRADriverMPSImagePullSecrets(t *testing.T) {
	for name, tc := range map[string]struct {
		secrets []string
		value   string
	}{
		"unset":    {},
		"empty":    {secrets: []string{}},
		"single":   {secrets: []string{"registry-secret"}, value: "registry-secret"},
		"multiple": {secrets: []string{"registry-secret", "other-secret"}, value: "registry-secret,other-secret"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.ImagePullSecrets = tc.secrets
			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)
			ds := findDaemonSet(t, objs)
			podSpec := ds.Spec.Template.Spec
			env := envMap(containerByName(t, ds, draGPUContainerName).Env)
			value, found := env["IMAGE_PULL_SECRETS"]
			require.Equal(t, len(tc.secrets) > 0, found)
			require.Equal(t, tc.value, value)
			require.Len(t, podSpec.ImagePullSecrets, len(tc.secrets))
			for i, secret := range tc.secrets {
				require.Equal(t, secret, podSpec.ImagePullSecrets[i].Name)
			}
		})
	}
}

func TestDRADriverValidationResources(t *testing.T) {
	s := newTestDRAState(t)
	cr := fullSpecGPUCluster()

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	initCtr := findDaemonSet(t, objs).Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, "driver-validation", initCtr.Name)
	assert.Equal(t, corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}, initCtr.Resources)
}

func TestDRADriverValidationResourcesIgnoreDisabledComputeDomains(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.GPUs.KubeletPlugin.Resources = &nvidiav1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("500m"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"),
		},
	}
	cr.Spec.DRADriver.ComputeDomains.KubeletPlugin.Resources = &nvidiav1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("2"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"),
		},
	}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	initCtr := findDaemonSet(t, objs).Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("500m"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"),
		},
	}, initCtr.Resources)
}

func TestMaxResourceRequirements(t *testing.T) {
	t.Run("raises an explicit limit to the maximum request", func(t *testing.T) {
		actual := maxResourceRequirements(
			&nvidiav1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1"),
				},
			},
			&nvidiav1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("500m"),
				},
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("100m"),
				},
			},
		)

		assert.Equal(t, &nvidiav1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"),
			},
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"),
			},
		}, actual)
	})

	t.Run("keeps a request-only resource unbounded", func(t *testing.T) {
		actual := maxResourceRequirements(&nvidiav1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
		})

		assert.Equal(t, &nvidiav1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
		}, actual)
	})
}

func TestDRADriverHealthcheckDisabled(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.GPUs.KubeletPlugin.Healthcheck = &nvidiav1alpha1.DRADriverHealthcheckSpec{
		Enabled: new(false),
	}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	// The negative port still reaches the plugin (which disables its health service);
	// the probes are omitted so the container is not restarted for lacking one.
	gpus := findDaemonSet(t, objs).Spec.Template.Spec.Containers[0]
	assert.Equal(t, "-1", envMap(gpus.Env)["HEALTHCHECK_PORT"])
	assert.Nil(t, gpus.StartupProbe)
	assert.Nil(t, gpus.LivenessProbe)
}

func TestDRADriverHealthcheckPortCollision(t *testing.T) {
	for name, tc := range map[string]struct {
		computeDomainsEnabled bool
		gpus                  *nvidiav1alpha1.DRADriverHealthcheckSpec
		computeDomains        *nvidiav1alpha1.DRADriverHealthcheckSpec
		wantErr               string
	}{
		"same explicit port": {
			computeDomainsEnabled: true,
			gpus:                  &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(52000))},
			computeDomains:        &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(52000))},
			wantErr:               "both resolve to 52000",
		},
		// Only one field is set, yet it collides with the other container's default;
		// this is why the check runs on resolved ports rather than the raw spec.
		"gpus set to the computeDomains default": {
			computeDomainsEnabled: true,
			gpus:                  &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(51515))},
			wantErr:               "both resolve to 51515",
		},
		"computeDomains set to the gpus default": {
			computeDomainsEnabled: true,
			computeDomains:        &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(51516))},
			wantErr:               "both resolve to 51516",
		},
		"different ports": {
			computeDomainsEnabled: true,
			gpus:                  &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(52000))},
			computeDomains:        &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(52001))},
		},
		"defaults do not collide": {
			computeDomainsEnabled: true,
		},
		"computeDomains disabled ignores collision": {
			gpus:           &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(52000))},
			computeDomains: &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(52000))},
		},
		"both health services disabled": {
			computeDomainsEnabled: true,
			gpus:                  &nvidiav1alpha1.DRADriverHealthcheckSpec{Enabled: new(false)},
			computeDomains:        &nvidiav1alpha1.DRADriverHealthcheckSpec{Enabled: new(false)},
		},
		// The enabled side deliberately uses the disabled side's default port: it must
		// pass because a disabled service never binds.
		"one health service disabled": {
			computeDomainsEnabled: true,
			gpus:                  &nvidiav1alpha1.DRADriverHealthcheckSpec{Enabled: new(false)},
			computeDomains:        &nvidiav1alpha1.DRADriverHealthcheckSpec{Port: new(int32(51516))},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.ComputeDomains.Enabled = new(tc.computeDomainsEnabled)
			cr.Spec.DRADriver.GPUs.KubeletPlugin.Healthcheck = tc.gpus
			cr.Spec.DRADriver.ComputeDomains.KubeletPlugin.Healthcheck = tc.computeDomains

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.ErrorContains(t, err, "spec.draDriver.gpus.kubeletPlugin.healthcheck.port")
				assert.ErrorContains(t, err, "spec.draDriver.computeDomains.kubeletPlugin.healthcheck.port")
				assert.Nil(t, objs)
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, objs)
		})
	}
}

func TestDRADriverKubeletPluginReservedEnv(t *testing.T) {
	for name, tc := range map[string]struct {
		computeDomainsEnabled bool
		gpusEnv               []nvidiav1.EnvVar
		computeDomainsEnv     []nvidiav1.EnvVar
		wantErr               []string
	}{
		"gpus overrides HEALTHCHECK_PORT": {
			gpusEnv: []nvidiav1.EnvVar{{Name: "HEALTHCHECK_PORT", Value: "51515"}},
			wantErr: []string{"spec.draDriver.gpus.kubeletPlugin.env", "HEALTHCHECK_PORT"},
		},
		// The typed ports stay at their distinct defaults, so validateHealthcheckPorts
		// passes, yet the env entry moves gpus onto the computeDomains port.
		"gpus overrides HEALTHCHECK_PORT onto the computeDomains port": {
			computeDomainsEnabled: true,
			gpusEnv:               []nvidiav1.EnvVar{{Name: "HEALTHCHECK_PORT", Value: "51515"}},
			wantErr:               []string{"spec.draDriver.gpus.kubeletPlugin.env", "HEALTHCHECK_PORT"},
		},
		"computeDomains overrides HEALTHCHECK_PORT": {
			computeDomainsEnabled: true,
			computeDomainsEnv:     []nvidiav1.EnvVar{{Name: "HEALTHCHECK_PORT", Value: "51516"}},
			wantErr:               []string{"spec.draDriver.computeDomains.kubeletPlugin.env", "HEALTHCHECK_PORT"},
		},
		// The second container is not rendered, so its env is never applied.
		"computeDomains env ignored when disabled": {
			computeDomainsEnv: []nvidiav1.EnvVar{{Name: "HEALTHCHECK_PORT", Value: "51516"}},
		},
		"unrelated env is allowed": {
			computeDomainsEnabled: true,
			gpusEnv:               []nvidiav1.EnvVar{{Name: "LOG_VERBOSITY", Value: "6"}},
			computeDomainsEnv:     []nvidiav1.EnvVar{{Name: "ALT_PROC_DEVICES_PATH", Value: "/host/proc-devices"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.ComputeDomains.Enabled = new(tc.computeDomainsEnabled)
			cr.Spec.DRADriver.GPUs.KubeletPlugin.Env = tc.gpusEnv
			cr.Spec.DRADriver.ComputeDomains.KubeletPlugin.Env = tc.computeDomainsEnv

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			if len(tc.wantErr) > 0 {
				require.Error(t, err)
				for _, want := range tc.wantErr {
					assert.ErrorContains(t, err, want)
				}
				assert.Nil(t, objs)
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, objs)
		})
	}
}

func TestDRADriverRenderDRAUnsupported(t *testing.T) {
	s := newTestDRAState(t)

	catalog := NewInfoCatalog()
	catalog.Add(InfoTypeClusterInfo, testClusterInfo{draSupported: false})

	_, err := s.getManifestObjects(context.Background(), sampleGPUCluster(), catalog)
	require.Error(t, err, "rendering must fail when the resource.k8s.io DeviceClass API is absent")
}

func TestDRADriverDeviceClassExtendedResourceName(t *testing.T) {
	for name, tc := range map[string]struct {
		version  string
		expected map[string]string
	}{
		"v1 maps nvidia.com/gpu to the full-GPU class only": {
			version:  "v1",
			expected: map[string]string{"gpu.nvidia.com": "nvidia.com/gpu"},
		},
		"v1beta2 omits the mapping": {
			version:  "v1beta2",
			expected: map[string]string{},
		},
		"v1beta1 omits the mapping": {
			version:  "v1beta1",
			expected: map[string]string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			catalog := NewInfoCatalog()
			catalog.Add(InfoTypeClusterInfo, testClusterInfo{
				draSupported:   true,
				draResourceGVR: schema.GroupVersionResource{Group: "resource.k8s.io", Version: tc.version, Resource: "deviceclasses"},
			})

			objs, err := s.getManifestObjects(context.Background(), sampleGPUCluster(), catalog)
			require.NoError(t, err)

			var deviceClasses []string
			extendedResourceNames := map[string]string{}
			for _, o := range objs {
				if o.GetKind() != "DeviceClass" {
					continue
				}
				deviceClasses = append(deviceClasses, o.GetName())
				require.Equal(t, "resource.k8s.io/"+tc.version, o.GetAPIVersion())
				extendedResourceName, found, err := unstructured.NestedString(o.Object, "spec", "extendedResourceName")
				require.NoError(t, err)
				if found {
					extendedResourceNames[o.GetName()] = extendedResourceName
				}
			}
			require.Contains(t, deviceClasses, "gpu.nvidia.com")
			require.Equal(t, tc.expected, extendedResourceNames)
		})
	}
}

func findDaemonSet(t *testing.T, objs []*unstructured.Unstructured) *appsv1.DaemonSet {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == "DaemonSet" {
			ds := &appsv1.DaemonSet{}
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, ds))
			return ds
		}
	}
	t.Fatal("DaemonSet not found in rendered objects")
	return nil
}

func findVolume(t *testing.T, ds *appsv1.DaemonSet, name string) corev1.Volume {
	t.Helper()
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("volume %q not found", name)
	return corev1.Volume{}
}

func mountNames(mounts []corev1.VolumeMount) []string {
	names := make([]string, 0, len(mounts))
	for _, m := range mounts {
		names = append(names, m.Name)
	}
	return names
}

func tolKeys(tols []corev1.Toleration) []string {
	keys := make([]string, 0, len(tols))
	for _, tol := range tols {
		keys = append(keys, tol.Key)
	}
	return keys
}

func envMap(env []corev1.EnvVar) map[string]string {
	m := make(map[string]string, len(env))
	for _, e := range env {
		m[e.Name] = e.Value
	}
	return m
}

func findDeployment(t *testing.T, objs []*unstructured.Unstructured) *appsv1.Deployment {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == "Deployment" {
			dep := &appsv1.Deployment{}
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, dep))
			return dep
		}
	}
	t.Fatal("Deployment not found in rendered objects")
	return nil
}

func containerByName(t *testing.T, ds *appsv1.DaemonSet, name string) corev1.Container {
	t.Helper()
	for _, c := range ds.Spec.Template.Spec.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("container %q not found", name)
	return corev1.Container{}
}

func TestDRADriverRenderComputeDomains(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	kinds := map[string]int{}
	names := map[string]bool{}
	for _, o := range objs {
		kinds[o.GetKind()]++
		names[o.GetKind()+"/"+o.GetName()] = true
	}
	// gpu + mig + vfio + admin + compute-domain-daemon + both channel classes
	assert.Equal(t, 7, kinds["DeviceClass"])
	assert.True(t, names["DeviceClass/compute-domain-daemon.nvidia.com"])
	assert.True(t, names["DeviceClass/compute-domain-default-channel.nvidia.com"])
	// compute-domain controller Deployment + its SA/RBAC and the daemon SA/RBAC
	assert.Equal(t, 1, kinds["Deployment"])
	assert.True(t, names["Deployment/nvidia-dra-driver-controller"])
	assert.True(t, names["ServiceAccount/nvidia-dra-driver-controller"])
	assert.True(t, names["ServiceAccount/compute-domain-daemon-service-account"])
	assert.True(t, names["ServiceAccount/nvidia-dra-driver-kubeletplugin"])
	// kubelet-plugin computedomaincliques Role appears only when computeDomains is on
	assert.True(t, names["Role/nvidia-dra-driver-kubeletplugin"])

	// DaemonSet now hosts both containers.
	ds := findDaemonSet(t, objs)
	require.Len(t, ds.Spec.Template.Spec.Containers, 2)
	cnames := make([]string, 0, 2)
	for _, c := range ds.Spec.Template.Spec.Containers {
		cnames = append(cnames, c.Name)
	}
	assert.ElementsMatch(t, []string{"gpus", "compute-domains"}, cnames)
}

func TestDRADriverComputeDomainDaemonImagePullSecrets(t *testing.T) {
	for name, tc := range map[string]struct {
		secrets []string
		value   string
	}{
		"unset":    {},
		"empty":    {secrets: []string{}},
		"single":   {secrets: []string{"registry-secret"}, value: "registry-secret"},
		"multiple": {secrets: []string{"registry-secret", "other-secret"}, value: "registry-secret,other-secret"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
			cr.Spec.DRADriver.ImagePullSecrets = tc.secrets
			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)
			dep := findDeployment(t, objs)
			env := envMap(dep.Spec.Template.Spec.Containers[0].Env)
			// The controller renders the ComputeDomain daemon DaemonSets itself, so it
			// needs the secret names to set on those pods.
			value, found := env["CD_DAEMON_IMAGE_PULL_SECRET_NAMES"]
			require.Equal(t, len(tc.secrets) > 0, found)
			require.Equal(t, tc.value, value)
		})
	}
}

func TestDRADriverSecondSyncSkipsUnchangedObjects(t *testing.T) {
	scheme := driverTestScheme(t)
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, resourcev1.AddToScheme(scheme))
	cluster := sampleGPUCluster()
	cluster.UID = "cluster-uid"
	cluster.Spec.DRADriver.ComputeDomains.Enabled = new(true)

	// Only these kinds skip an unchanged object; the other kinds are still updated on
	// every sync, so their writes are not counted.
	countedKinds := map[string]bool{
		"Role": true, "RoleBinding": true, "ClusterRole": true, "ClusterRoleBinding": true,
		"ConfigMap": true, "RuntimeClass": true, "ServiceAccount": true, "DeviceClass": true,
		"DaemonSet": true,
	}
	var writes []string
	recordWrite := func(verb string, object client.Object) {
		if kind := object.GetObjectKind().GroupVersionKind().Kind; countedKinds[kind] {
			writes = append(writes, verb+" "+kind+"/"+object.GetName())
		}
	}
	fakeClient := newDriverClientWithInterceptors(scheme, interceptor.Funcs{
		Create: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			recordWrite("create", object)
			return wrappedClient.Create(ctx, object, opts...)
		},
		Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			recordWrite("update", object)
			return wrappedClient.Update(ctx, object, opts...)
		},
		Patch: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
			recordWrite("patch", object)
			return wrappedClient.Patch(ctx, object, patch, opts...)
		},
		Delete: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
			recordWrite("delete", object)
			return wrappedClient.Delete(ctx, object, opts...)
		},
	}, cluster, newGPUNode("node", ""))
	state := newTestDRAState(t)
	state.client = fakeClient
	state.scheme = scheme

	_, err := state.Sync(t.Context(), cluster, draSupportedCatalog())
	require.NoError(t, err)
	require.NotEmpty(t, writes, "the first sync creates the counted objects")

	writes = nil
	_, err = state.Sync(t.Context(), cluster, draSupportedCatalog())
	require.NoError(t, err)
	assert.Empty(t, writes, "the second sync must not write objects that did not change")
}

func TestGPUClusterSecondSyncUpdatesUnconditionalKinds(t *testing.T) {
	scheme := driverTestScheme(t)
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, resourcev1.AddToScheme(scheme))
	cluster := sampleGPUCluster()
	cluster.UID = "cluster-uid"
	cluster.Spec.DRADriver.ComputeDomains.Enabled = new(true)
	cluster.Spec.DCGMExporter = &nvidiav1.DCGMExporterSpec{}

	createAttempts := map[string]int{}
	updates := map[string]int{}
	fakeClient := newDriverClientWithInterceptors(scheme, interceptor.Funcs{
		Create: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			kind := object.GetObjectKind().GroupVersionKind().Kind
			createAttempts[kind+"/"+object.GetName()]++
			return wrappedClient.Create(ctx, object, opts...)
		},
		Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			kind := object.GetObjectKind().GroupVersionKind().Kind
			updates[kind+"/"+object.GetName()]++
			return wrappedClient.Update(ctx, object, opts...)
		},
	}, cluster, newGPUNode("node", ""))
	driver := newTestDRAState(t)
	driver.client, driver.scheme = fakeClient, scheme
	exporter := newTestDCGMExporterState(t, false)
	exporter.client, exporter.scheme = fakeClient, scheme

	catalog := draSupportedCatalog()
	for range 2 {
		clear(createAttempts)
		clear(updates)
		_, err := driver.Sync(t.Context(), cluster, catalog)
		require.NoError(t, err)
		_, err = exporter.Sync(t.Context(), cluster, catalog)
		require.NoError(t, err)
	}

	for _, object := range []string{
		"Deployment/nvidia-dra-driver-controller",
		"ValidatingAdmissionPolicy/resourceslices-policy-nvidia-dra-driver",
		"ValidatingAdmissionPolicyBinding/resourceslices-policy-nvidia-dra-driver",
		"Service/nvidia-dcgm-exporter-dra",
	} {
		assert.Zero(t, createAttempts[object], "create attempts for %s on the second sync", object)
		assert.Equal(t, 1, updates[object], "updates to %s on the second sync", object)
	}
}

// The API server rejects a change to the spec of a ResourceClaimTemplate, so an
// upgrade must create a new template for a changed spec and delete the earlier one.
func TestGPUClusterSyncReplacesChangedClaimTemplates(t *testing.T) {
	scheme := driverTestScheme(t)
	require.NoError(t, resourcev1.AddToScheme(scheme))
	cluster := sampleGPUCluster()
	cluster.UID = "cluster-uid"
	cluster.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}
	cluster.Spec.DCGMExporter = &nvidiav1.DCGMExporterSpec{}

	earlierTemplate := func(name, request string, mode resourcev1.DeviceAllocationMode, count int64) *resourcev1.ResourceClaimTemplate {
		return &resourcev1.ResourceClaimTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-operator"},
			Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{
				Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
					Name: request,
					Exactly: &resourcev1.ExactDeviceRequest{
						DeviceClassName: "gpu.nvidia.com",
						AllocationMode:  mode,
						Count:           count,
						AdminAccess:     new(true),
					},
				}}},
			}},
		}
	}

	rejectSpecChange := interceptor.Funcs{
		Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			if object.GetObjectKind().GroupVersionKind().Kind != "ResourceClaimTemplate" {
				return wrappedClient.Update(ctx, object, opts...)
			}
			current := &resourcev1.ResourceClaimTemplate{}
			if err := wrappedClient.Get(ctx, client.ObjectKeyFromObject(object), current); err != nil {
				return err
			}
			desiredObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
			if err != nil {
				return err
			}
			desired := &resourcev1.ResourceClaimTemplate{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(desiredObj, desired); err != nil {
				return err
			}
			if !equality.Semantic.DeepEqual(current.Spec, desired.Spec) {
				return apierrors.NewInvalid(schema.GroupKind{Group: resourcev1.GroupName, Kind: "ResourceClaimTemplate"},
					object.GetName(), field.ErrorList{field.Invalid(field.NewPath("spec"), desired.Spec, "field is immutable")})
			}
			return wrappedClient.Update(ctx, object, opts...)
		},
	}

	tests := map[string]struct {
		newState func(t *testing.T) *configurableState
		earlier  *resourcev1.ResourceClaimTemplate
	}{
		"dcgm": {
			newState: newTestDCGMState,
			earlier:  earlierTemplate("nvidia-dcgm-admin", "admin-gpus", resourcev1.DeviceAllocationModeAll, 0),
		},
		"dcgm-exporter": {
			newState: func(t *testing.T) *configurableState { return newTestDCGMExporterState(t, false) },
			earlier:  earlierTemplate("nvidia-dcgm-exporter-admin", "admin-gpus", resourcev1.DeviceAllocationModeAll, 0),
		},
		"dra-validation": {
			newState: newTestDRAValidationState,
			earlier:  earlierTemplate("nvidia-dra-validator-gpu", "validation-gpu", resourcev1.DeviceAllocationModeExactCount, 1),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			deletes := 0
			funcs := rejectSpecChange
			funcs.Delete = func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
				// A typed object from a list has an empty TypeMeta, so also check the Go type.
				if _, ok := object.(*resourcev1.ResourceClaimTemplate); ok || object.GetObjectKind().GroupVersionKind().Kind == "ResourceClaimTemplate" {
					deletes++
				}
				return wrappedClient.Delete(ctx, object, opts...)
			}
			unstructuredTemplateLists := 0
			funcs.List = func(ctx context.Context, wrappedClient client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if u, ok := list.(*unstructured.UnstructuredList); ok && u.GroupVersionKind().Kind == "ResourceClaimTemplate" {
					unstructuredTemplateLists++
				}
				return wrappedClient.List(ctx, list, opts...)
			}
			s := tc.newState(t)
			tc.earlier.Labels = map[string]string{consts.StateLabel: s.Name()}
			fakeClient := newDriverClientWithInterceptors(scheme, funcs, cluster.DeepCopy(), newGPUNode("node", ""), tc.earlier)
			s.client, s.scheme = fakeClient, scheme

			for range 2 {
				_, err := s.Sync(t.Context(), cluster, draSupportedCatalog())
				require.NoError(t, err)
			}
			assert.Equal(t, 1, deletes, "only the first sync deletes the earlier template")
			assert.Zero(t, unstructuredTemplateLists, "the cleanup lists typed templates, which the client reads from the cache")
			err := fakeClient.Get(t.Context(), client.ObjectKeyFromObject(tc.earlier), &resourcev1.ResourceClaimTemplate{})
			assert.True(t, apierrors.IsNotFound(err), "the earlier template is deleted, got %v", err)

			templates := &resourcev1.ResourceClaimTemplateList{}
			require.NoError(t, fakeClient.List(t.Context(), templates, client.InNamespace("test-operator")))
			require.Len(t, templates.Items, 1)
			template := templates.Items[0]
			assert.True(t, strings.HasPrefix(template.Name, tc.earlier.Name+"-"), "template name %q", template.Name)
			require.Len(t, template.Spec.Spec.Devices.Requests, 1)
			assert.Equal(t, "admin.gpu.nvidia.com", template.Spec.Spec.Devices.Requests[0].Exactly.DeviceClassName)

			daemonSets := &appsv1.DaemonSetList{}
			require.NoError(t, fakeClient.List(t.Context(), daemonSets, client.InNamespace("test-operator")))
			require.Len(t, daemonSets.Items, 1)
			podClaims := daemonSets.Items[0].Spec.Template.Spec.ResourceClaims
			require.Len(t, podClaims, 1)
			require.NotNil(t, podClaims[0].ResourceClaimTemplateName)
			assert.Equal(t, template.Name, *podClaims[0].ResourceClaimTemplateName)
		})
	}
}

// The claim template hook only logs a failed delete of a stale template, so the sync does
// not fail, and the other stale templates are still deleted.
func TestGPUClusterSyncContinuesAfterStaleClaimTemplateDeleteError(t *testing.T) {
	scheme := driverTestScheme(t)
	require.NoError(t, resourcev1.AddToScheme(scheme))
	cluster := sampleGPUCluster()
	cluster.UID = "cluster-uid"
	s := newTestDRAValidationState(t)

	staleTemplate := func(name string) *resourcev1.ResourceClaimTemplate {
		return &resourcev1.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "test-operator",
			Labels:    map[string]string{consts.StateLabel: s.Name()},
		}}
	}
	failing, other := staleTemplate("stale-failing"), staleTemplate("stale-other")
	failDelete := interceptor.Funcs{
		Delete: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
			if object.GetName() == failing.Name {
				return apierrors.NewServiceUnavailable("delete failed")
			}
			return wrappedClient.Delete(ctx, object, opts...)
		},
	}
	fakeClient := newDriverClientWithInterceptors(scheme, failDelete, cluster.DeepCopy(), newGPUNode("node", ""), failing, other)
	s.client, s.scheme = fakeClient, scheme

	syncState, err := s.Sync(t.Context(), cluster, draSupportedCatalog())
	require.NoError(t, err)
	assert.Equal(t, SyncState(SyncStateReady), syncState)
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(failing), &resourcev1.ResourceClaimTemplate{}),
		"the template whose delete failed stays")
	err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(other), &resourcev1.ResourceClaimTemplate{})
	assert.True(t, apierrors.IsNotFound(err), "the other stale template is deleted, got %v", err)
}

func TestDRADriverComputeDomainsContainerAndController(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	cd := containerByName(t, ds, draComputeDomainPluginContainerName)
	assert.Equal(t, "nvcr.io/nvidia/k8s-dra-driver-gpu:v0.1.0", cd.Image)
	args := strings.Join(cd.Args, "\n")
	assert.Contains(t, args, "source /run/nvidia/validations/driver-ready")
	assert.Contains(t, args, "exec compute-domain-kubelet-plugin")
	assert.Equal(t, "51515", envMap(cd.Env)["HEALTHCHECK_PORT"])

	dep := findDeployment(t, objs)
	assert.Equal(t, appsv1.RecreateDeploymentStrategyType, dep.Spec.Strategy.Type)
	depCtr := dep.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "nvcr.io/nvidia/k8s-dra-driver-gpu:v0.1.0", depCtr.Image)
	assert.Equal(t, "nvidia-dra-driver-controller", dep.Spec.Template.Spec.ServiceAccountName)
	depEnv := envMap(depCtr.Env)
	assert.Equal(t, "true", depEnv["LEADER_ELECTION_ENABLED"])
	assert.Equal(t, "test-operator", depEnv["LEADER_ELECTION_LEASE_LOCK_NAMESPACE"])
}

func TestComputeDomainDaemonCliquePermissions(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	for _, obj := range objs {
		if obj.GetKind() != "ClusterRole" || obj.GetName() != "compute-domain-daemon" {
			continue
		}
		role := &rbacv1.ClusterRole{}
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, role))
		require.Contains(t, role.Rules, rbacv1.PolicyRule{
			APIGroups: []string{"resource.nvidia.com"},
			Resources: []string{"computedomaincliques"},
			Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
		}, "owner-reference admission requires delete permission on the dependent clique")
		return
	}
	t.Fatal("compute-domain-daemon ClusterRole not found")
}

func TestDRADriverDaemonsetsLabels(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.Daemonsets.Labels = map[string]string{"team": "platform", "env": "test"}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Equal(t, "platform", ds.Labels["team"])
	assert.Equal(t, "test", ds.Labels["env"])
	assert.Equal(t, "platform", ds.Spec.Template.Labels["team"])
	assert.Equal(t, "test", ds.Spec.Template.Labels["env"])
}

func TestDRADriverDaemonsetsAnnotations(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.Daemonsets.Annotations = map[string]string{"prometheus.io/scrape": "true"}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Equal(t, "true", ds.Annotations["prometheus.io/scrape"])
	assert.Equal(t, "true", ds.Spec.Template.Annotations["prometheus.io/scrape"])
}

func TestDRADriverControllerInheritsGlobalConfig(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
	cr.Spec.Daemonsets.Labels = map[string]string{"team": "platform"}
	cr.Spec.Daemonsets.Annotations = map[string]string{"monitoring": "enabled"}
	cr.Spec.Daemonsets.Tolerations = []corev1.Toleration{{
		Key:      "nvidia.com/gpu",
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	}}
	cr.Spec.Daemonsets.PriorityClassName = "global-priority"

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	dep := findDeployment(t, objs)
	// Global labels/annotations appear on both Deployment metadata and pod template.
	assert.Equal(t, "platform", dep.Labels["team"])
	assert.Equal(t, "platform", dep.Spec.Template.Labels["team"])
	assert.Equal(t, "enabled", dep.Annotations["monitoring"])
	assert.Equal(t, "enabled", dep.Spec.Template.Annotations["monitoring"])

	// Global tolerations appear alongside the hardcoded control-plane tolerations.
	assert.Contains(t, tolKeys(dep.Spec.Template.Spec.Tolerations), "nvidia.com/gpu")
	assert.Contains(t, tolKeys(dep.Spec.Template.Spec.Tolerations), "node-role.kubernetes.io/control-plane")

	// priorityClassName comes from the shared daemonsets spec.
	assert.Equal(t, "global-priority", dep.Spec.Template.Spec.PriorityClassName)
}

func TestDRADriverKubeletPluginScheduling(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
	cr.Spec.Daemonsets.Tolerations = []corev1.Toleration{{Key: "ds-tol", Operator: corev1.TolerationOpExists}}
	cr.Spec.Daemonsets.PriorityClassName = "ds-priority"

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	ds := findDaemonSet(t, objs)

	// priorityClassName and tolerations come from the shared daemonsets spec.
	assert.Equal(t, "ds-priority", ds.Spec.Template.Spec.PriorityClassName)
	assert.Subset(t, tolKeys(ds.Spec.Template.Spec.Tolerations), []string{"ds-tol"})
	// The deploy label lets k8s-driver-manager drain the plugin during a driver reload.
	assert.Equal(t, "true", ds.Spec.Template.Spec.NodeSelector["nvidia.com/gpu.deploy.dra-driver"])
	assert.NotContains(t, ds.Spec.Template.Spec.NodeSelector, "nvidia.com/gpu-operator.resource-allocation.mode")
}

func TestDRADriverGPUConfigGate(t *testing.T) {
	timeout := []nvidiav1.EnvVar{{Name: "GPU_CONFIG_NO_MODULE_TIMEOUT", Value: "10m"}}
	defaultEnv := map[string]string{"COMPONENT": "gpu-config", "GPU_CONFIG_STACK": string(decision.DRAStack)}
	withTimeout := map[string]string{
		"COMPONENT":                    "gpu-config",
		"GPU_CONFIG_STACK":             string(decision.DRAStack),
		"GPU_CONFIG_NO_MODULE_TIMEOUT": "10m",
	}
	cases := map[string]struct {
		spec    *nvidiav1.GPUConfigManagerSpec
		wantEnv map[string]string
		wantLen int
	}{
		"manager unset":   {wantEnv: defaultEnv, wantLen: 4},
		"manager enabled": {spec: &nvidiav1.GPUConfigManagerSpec{Enabled: new(true)}, wantEnv: defaultEnv, wantLen: 4},
		"manager enabled with env": {
			spec:    &nvidiav1.GPUConfigManagerSpec{Enabled: new(true), Env: timeout},
			wantEnv: withTimeout,
			wantLen: 5,
		},
		"manager disabled with env": {
			spec:    &nvidiav1.GPUConfigManagerSpec{Enabled: new(false), Env: timeout},
			wantEnv: withTimeout,
			wantLen: 5,
		},
		"env replaces manifest entries and repeated names": {
			spec: &nvidiav1.GPUConfigManagerSpec{Env: []nvidiav1.EnvVar{
				{Name: "GPU_CONFIG_STACK", Value: "custom"},
				{Name: "NODE_NAME", Value: "node-1"},
				{Name: "GPU_CONFIG_NO_MODULE_TIMEOUT", Value: "5m"},
				{Name: "GPU_CONFIG_NO_MODULE_TIMEOUT", Value: "10m"},
			}},
			wantEnv: map[string]string{
				"COMPONENT":                    "gpu-config",
				"GPU_CONFIG_STACK":             "custom",
				"NODE_NAME":                    "node-1",
				"GPU_CONFIG_NO_MODULE_TIMEOUT": "10m",
			},
			wantLen: 5,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.GPUConfigManager = tc.spec
			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)
			ds := findDaemonSet(t, objs)
			// The GPU configuration manager finds the gpu-config init container's pods by this name.
			require.Equal(t, decision.DRAKubeletPluginDaemonSet, ds.Name)

			inits := ds.Spec.Template.Spec.InitContainers
			require.Len(t, inits, 2)
			require.Equal(t, "driver-validation", inits[0].Name)
			gate := inits[1]
			require.Equal(t, decision.GateContainer, gate.Name)
			require.Equal(t, "nvcr.io/nvidia/gpu-operator-validator:test", gate.Image)
			require.Len(t, gate.Env, tc.wantLen)
			env := envMap(gate.Env)
			require.Len(t, env, tc.wantLen, "env names must be unique")
			for _, e := range gate.Env {
				want, ok := tc.wantEnv[e.Name]
				if !ok {
					continue
				}
				require.Equal(t, want, e.Value, e.Name)
				require.Nil(t, e.ValueFrom, e.Name)
			}
			for k := range tc.wantEnv {
				require.Contains(t, env, k)
			}
			require.NotContains(t, envMap(inits[0].Env), "GPU_CONFIG_NO_MODULE_TIMEOUT")
			require.NotNil(t, gate.SecurityContext.RunAsUser)
			require.Equal(t, int64(0), *gate.SecurityContext.RunAsUser)
			require.Len(t, gate.VolumeMounts, 1)
			require.Equal(t, "validations", gate.VolumeMounts[0].Name)
			require.False(t, gate.VolumeMounts[0].ReadOnly)
		})
	}
}
