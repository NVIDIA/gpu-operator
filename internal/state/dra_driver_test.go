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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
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

// Capture the real watch's informer handler so events can be delivered synchronously.
type deploymentWatchCache struct {
	cache.Cache
	cache.Informer
	watched client.Object
	handler toolscache.ResourceEventHandler
}

func (c *deploymentWatchCache) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	c.watched = obj
	return c, nil
}

func (c *deploymentWatchCache) AddEventHandlerWithOptions(handler toolscache.ResourceEventHandler, _ toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	c.handler = handler
	return c, nil
}

func (*deploymentWatchCache) WaitForCacheSync(context.Context) bool { return true }
func (*deploymentWatchCache) HasSynced() bool                       { return true }

func TestDRADriverGetWatchSources(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	groupVersion := nvidiav1alpha1.SchemeGroupVersion
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{groupVersion})
	mapper.Add(groupVersion.WithKind("GPUCluster"), meta.RESTScopeRoot)

	watchCache := &deploymentWatchCache{}
	sources := newTestDRAState(t).GetWatchSources(&fakeManager{scheme: scheme, mapper: mapper, watchCache: watchCache})

	require.Len(t, sources, 2)
	require.NotNil(t, sources["DaemonSet"])
	deploymentSource := sources["Deployment"]
	require.NotNil(t, deploymentSource)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer queue.ShutDown()
	require.NoError(t, deploymentSource.Start(ctx, queue))
	require.NoError(t, deploymentSource.WaitForSync(ctx))
	require.IsType(t, &appsv1.Deployment{}, watchCache.watched)
	require.NotNil(t, watchCache.handler)

	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      "nvidia-dra-driver-controller",
		Namespace: "gpu-operator",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: groupVersion.String(),
			Kind:       "GPUCluster",
			Name:       "gpu-cluster",
			UID:        "gpu-cluster-uid",
			Controller: new(true),
		}},
	}}
	watchCache.handler.OnAdd(deployment, false)
	require.Zero(t, queue.Len(), "Deployment creation must not enqueue reconciliation")

	updated := deployment.DeepCopy()
	updated.Generation++
	watchCache.handler.OnUpdate(deployment, updated)
	require.Zero(t, queue.Len(), "Deployment updates must not enqueue reconciliation")

	nonControllerOwner := deployment.DeepCopy()
	nonControllerOwner.OwnerReferences[0].Controller = new(false)
	watchCache.handler.OnDelete(nonControllerOwner)
	require.Zero(t, queue.Len(), "a Deployment without a GPUCluster controller owner must not enqueue reconciliation")

	watchCache.handler.OnDelete(deployment)
	require.Equal(t, 1, queue.Len(), "deleting the owned Deployment must enqueue its GPUCluster")
	request, stopped := queue.Get()
	require.False(t, stopped)
	defer queue.Done(request)
	require.Equal(t, reconcile.Request{NamespacedName: types.NamespacedName{Name: "gpu-cluster"}}, request)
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
	assert.Equal(t, 3, kinds["DeviceClass"], "expected gpu.nvidia.com, mig.nvidia.com and vfio.gpu.nvidia.com")
	assert.Equal(t, 1, kinds["DaemonSet"])

	// DeviceClass apiVersion is injected from discovery, not hardcoded.
	for _, o := range objs {
		if o.GetKind() == "DeviceClass" {
			assert.Equal(t, "resource.k8s.io/v1", o.GetAPIVersion())
		}
	}

	ds := findDaemonSet(t, objs)
	podSpec := ds.Spec.Template.Spec

	// Init container is the DRA validator, privileged, with the verified mount plan
	// and no /driver-root symlink machinery.
	require.Len(t, podSpec.InitContainers, 1)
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
			env := envMap(containerByName(t, ds, "gpus").Env)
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
	// gpu + mig + vfio + compute-domain-daemon + compute-domain-default-channel
	assert.Equal(t, 5, kinds["DeviceClass"])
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

func TestDRADriverComputeDomainsContainerAndController(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	cd := containerByName(t, ds, "compute-domains")
	assert.Equal(t, "nvcr.io/nvidia/k8s-dra-driver-gpu:v0.1.0", cd.Image)
	args := strings.Join(cd.Args, "\n")
	assert.Contains(t, args, "source /run/nvidia/validations/driver-ready")
	assert.Contains(t, args, "exec compute-domain-kubelet-plugin")
	assert.Equal(t, "51515", envMap(cd.Env)["HEALTHCHECK_PORT"])

	dep := findDeployment(t, objs)
	depCtr := dep.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "nvcr.io/nvidia/k8s-dra-driver-gpu:v0.1.0", depCtr.Image)
	assert.Equal(t, "nvidia-dra-driver-controller", dep.Spec.Template.Spec.ServiceAccountName)
	depEnv := envMap(depCtr.Env)
	assert.Equal(t, "false", depEnv["LEADER_ELECTION_ENABLED"])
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
	// The kubelet-plugin gates only on the deploy label: the node-labeling controller
	// (and k8s-driver-manager) control it so the plugin drains last, after every
	// claim-holding pod; the mode label must not unschedule it directly.
	assert.Equal(t, "true", ds.Spec.Template.Spec.NodeSelector["nvidia.com/gpu.deploy.dra-driver"])
	assert.NotContains(t, ds.Spec.Template.Spec.NodeSelector, "nvidia.com/gpu-operator.resource-allocation.mode")
}
