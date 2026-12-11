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
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const compatibleDRAAllAlpha = "AllAlpha=true,DynamicMIG=false,NVMLDeviceHealthCheck=false"

func TestDRAFeatureGateOperandOverrides(t *testing.T) {
	for name, tc := range map[string]struct {
		enableDomains bool
		gpus          []nvidiav1.EnvVar
		controller    string
		plugin        string
		mps           bool
		passthrough   bool
		wantError     string
	}{
		"GPU plugin gate override must be literal": {
			gpus: []nvidiav1.EnvVar{
				{Name: "GATE", Value: "AllAlpha"},
				{Name: "FEATURE_GATES", Value: "$(GATE)=true"},
			},
			wantError: "GPU kubelet plugin: FEATURE_GATES must be a literal value",
		},
		"ComputeDomain feature gates are passed through to the driver": {
			enableDomains: true,
			controller:    "PassthroughSupport=true",
			plugin:        "NVMLDeviceHealthCheck=true",
		},
		"effective GPU override renders required resources": {
			gpus: []nvidiav1.EnvVar{{Name: "FEATURE_GATES", Value: compatibleDRAAllAlpha}},
			mps:  true, passthrough: true,
		},
		"explicit GPU opt-outs omit associated resources": {
			gpus: []nvidiav1.EnvVar{{Name: "FEATURE_GATES", Value: "AllAlpha=true,PassthroughSupport=false,MPSSupport=false,DeviceMetadata=false"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			driver := &cr.Spec.DRADriver
			driver.FeatureGates = nil
			driver.GPUs.KubeletPlugin.Env = tc.gpus
			driver.ComputeDomains.Enabled = new(tc.enableDomains)
			if tc.controller != "" {
				driver.ComputeDomains.Controller.Env = []nvidiav1.EnvVar{{Name: "FEATURE_GATES", Value: tc.controller}}
			}
			if tc.plugin != "" {
				driver.ComputeDomains.KubeletPlugin.Env = []nvidiav1.EnvVar{{Name: "FEATURE_GATES", Value: tc.plugin}}
			}

			objs, err := s.getManifestObjects(t.Context(), cr, draSupportedCatalog())
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Empty(t, objs)
				return
			}
			require.NoError(t, err)
			if tc.enableDomains {
				deployment := findDeployment(t, objs)
				plugin := containerByName(t, findDaemonSet(t, objs), draComputeDomainPluginContainerName)
				require.Equal(t, tc.controller, envMap(deployment.Spec.Template.Spec.Containers[0].Env)["FEATURE_GATES"])
				require.Equal(t, tc.plugin, envMap(plugin.Env)["FEATURE_GATES"])
			}
			for _, kind := range []string{"Role", "RoleBinding"} {
				require.Equal(t, tc.mps, slices.ContainsFunc(objs, func(obj *unstructured.Unstructured) bool {
					return obj.GetKind() == kind && obj.GetName() == "nvidia-dra-driver-kubeletplugin-mps"
				}), kind)
			}
			ds := findDaemonSet(t, objs)
			gpus := containerByName(t, ds, draGPUContainerName)
			for _, name := range []string{"lib-modules", "sysfs", "procfs"} {
				require.Equal(t, tc.passthrough, slices.ContainsFunc(gpus.VolumeMounts, func(mount corev1.VolumeMount) bool {
					return mount.Name == name
				}), "%s volume mount", name)
				require.Equal(t, tc.passthrough, slices.ContainsFunc(ds.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
					return volume.Name == name
				}), "%s volume", name)
			}
		})
	}
}

func TestComputeDomainFeatureGateAgreement(t *testing.T) {
	const reservations = "ComputeDomainChannelReservations"
	const cliques = "ComputeDomainCliques"
	for name, tc := range map[string]struct {
		shared     map[string]bool
		controller *string
		plugin     *string
		lifecycle  string
		wantError  string
	}{
		"shared settings enable reservations": {
			shared: map[string]bool{reservations: true},
		},
		"each operand explicitly enables reservations": {
			controller: new(reservations + "=true"),
			plugin:     new(reservations + "=true"),
		},
		"only the controller enables reservations": {
			controller: new(reservations + "=true"),
			wantError:  reservations + " must match",
		},
		"only the plugin enables reservations through AllAlpha": {
			plugin:    new(compatibleDRAAllAlpha),
			wantError: reservations + " must match",
		},
		"plugin opts out of reservations while AllAlpha is enabled": {
			plugin: new(compatibleDRAAllAlpha + ",ComputeDomainDaemonSet=false," + reservations + "=false"),
		},
		"empty override replaces shared settings": {
			shared:    map[string]bool{reservations: true},
			plugin:    new(""),
			wantError: reservations + " must match",
		},
		"plugin opts out of cliques through AllBeta": {
			plugin:    new("AllBeta=false"),
			wantError: cliques + " must be enabled on the ComputeDomain kubelet plugin",
		},
		"plugin explicitly opts into cliques while AllBeta is disabled": {
			plugin: new("AllBeta=false,IMEXDaemonsWithDNSNames=true," + cliques + "=true"),
		},
		"plugin with cliques enabled can read legacy status": {
			controller: new(cliques + "=false"),
		},
		"host-managed mode does not publish clique status": {
			lifecycle: "hostManaged",
			plugin:    new("AllBeta=false"),
		},
		"host-managed mode still requires reservations agreement": {
			lifecycle: "hostManaged",
			plugin:    new(reservations + "=true"),
			wantError: reservations + " must match",
		},
		"controller gate override must be literal": {
			controller: new("$(GATES)"),
			wantError:  "ComputeDomain controller: FEATURE_GATES must be a literal value",
		},
		"plugin gate override must be literal": {
			plugin:    new("$(GATES)"),
			wantError: "ComputeDomain kubelet plugin: FEATURE_GATES must be a literal value",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.FeatureGates = tc.shared
			domains := &cr.Spec.DRADriver.ComputeDomains
			domains.Enabled = new(true)
			if tc.controller != nil {
				domains.Controller.Env = append(domains.Controller.Env, nvidiav1.EnvVar{Name: "FEATURE_GATES", Value: *tc.controller})
			}
			if tc.plugin != nil {
				domains.KubeletPlugin.Env = []nvidiav1.EnvVar{{Name: "FEATURE_GATES", Value: *tc.plugin}}
			}
			if tc.lifecycle != "" {
				domains.Controller.Env = append(domains.Controller.Env, nvidiav1.EnvVar{Name: "IMEX_DAEMON_LIFECYCLE", Value: tc.lifecycle})
			}

			objects, err := s.getManifestObjects(t.Context(), cr, draSupportedCatalog())
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Empty(t, objects)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, objects)
		})
	}
}

func TestDRADriverIMEX(t *testing.T) {
	for name, tc := range map[string]struct {
		envLifecycle string
		maxChannels  string
		lifecycle    string
	}{
		"defaults":            {lifecycle: "perComputeDomain"},
		"explicit per-domain": {envLifecycle: "perComputeDomain", lifecycle: "perComputeDomain"},
		"host-managed":        {envLifecycle: "hostManaged", lifecycle: "hostManaged"},
		"static":              {envLifecycle: "static", lifecycle: "static"},
		"channel limit forwarded to driver": {
			maxChannels: "2049",
			lifecycle:   "perComputeDomain",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
			domains := &cr.Spec.DRADriver.ComputeDomains
			if tc.envLifecycle != "" {
				domains.Controller.Env = append(domains.Controller.Env, nvidiav1.EnvVar{Name: "IMEX_DAEMON_LIFECYCLE", Value: tc.envLifecycle})
			}
			if tc.maxChannels != "" {
				domains.Controller.Env = append(domains.Controller.Env, nvidiav1.EnvVar{Name: "IMEX_MAX_CHANNELS", Value: tc.maxChannels})
			}
			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)
			controllerEnv := envMap(findDeployment(t, objs).Spec.Template.Spec.Containers[0].Env)
			pluginEnv := envMap(containerByName(t, findDaemonSet(t, objs), draComputeDomainPluginContainerName).Env)
			require.Equal(t, tc.lifecycle, controllerEnv["IMEX_DAEMON_LIFECYCLE"])
			require.Equal(t, tc.lifecycle, pluginEnv["IMEX_DAEMON_LIFECYCLE"])
			if tc.maxChannels == "" {
				require.NotContains(t, controllerEnv, "IMEX_MAX_CHANNELS")
			} else {
				require.Equal(t, tc.maxChannels, controllerEnv["IMEX_MAX_CHANNELS"])
			}
			names := map[string]bool{}
			for _, obj := range objs {
				names[obj.GetKind()+"/"+obj.GetName()] = true
				require.NotEqual(t, "ComputeDomainDaemonSet", obj.GetKind(), "daemon configuration belongs to the administrator")
			}
			require.True(t, names["DeviceClass/compute-domain-channel.nvidia.com"])
			require.Equal(t, tc.lifecycle != "hostManaged", names["DeviceClass/compute-domain-daemon.nvidia.com"])
			require.Equal(t, tc.lifecycle != "hostManaged", names["ServiceAccount/compute-domain-daemon-service-account"])
			require.Equal(t, tc.lifecycle != "hostManaged", names["ClusterRole/compute-domain-daemon"])
			require.Equal(t, tc.lifecycle != "hostManaged", names["ClusterRoleBinding/compute-domain-daemon"])
		})
	}
}

func TestDRADriverIMEXLifecycleEnvironment(t *testing.T) {
	for name, tc := range map[string]struct {
		controller []nvidiav1.EnvVar
		plugin     []nvidiav1.EnvVar
		want       string
		wantError  string
	}{
		"legacy driver-managed mode and isolation use the default": {
			controller: []nvidiav1.EnvVar{
				{Name: "IMEX_MODE", Value: "driverManaged"},
				{Name: "IMEX_ISOLATION", Value: "domain"},
			},
			plugin: []nvidiav1.EnvVar{
				{Name: "IMEX_MODE", Value: "driverManaged"},
				{Name: "IMEX_ISOLATION", Value: "domain"},
			},
			want: "perComputeDomain",
		},
		"legacy channel isolation on controller is rejected": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_ISOLATION", Value: "channel"}},
			wantError:  `unsupported IMEX_ISOLATION "channel" on the ComputeDomain controller`,
		},
		"legacy isolation must be literal": {
			controller: []nvidiav1.EnvVar{
				{Name: "ISOLATION", Value: "domain"},
				{Name: "IMEX_ISOLATION", Value: "$(ISOLATION)"},
			},
			wantError: "IMEX_ISOLATION on the ComputeDomain controller must be a literal value",
		},
		"legacy channel isolation on plugin is rejected": {
			plugin:    []nvidiav1.EnvVar{{Name: "IMEX_ISOLATION", Value: "channel"}},
			wantError: `unsupported IMEX_ISOLATION "channel" on the ComputeDomain kubelet plugin`,
		},
		"legacy host-managed controller": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManaged"}},
			want:       "hostManaged",
		},
		"legacy host-managed plugin": {
			plugin: []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManaged"}},
			want:   "hostManaged",
		},
		"legacy mode must be literal": {
			controller: []nvidiav1.EnvVar{
				{Name: "HOST_MODE", Value: "hostManaged"},
				{Name: "IMEX_MODE", Value: "$(HOST_MODE)"},
			},
			wantError: "IMEX_MODE on the ComputeDomain controller must be a literal value",
		},
		"legacy host-managed settings conflict": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManaged"}},
			plugin:     []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "driverManaged"}},
			wantError:  "conflicting IMEX_MODE overrides",
		},
		"invalid legacy controller mode": {
			controller: []nvidiav1.EnvVar{
				{Name: "IMEX_MODE", Value: "driverManaged"},
				{Name: "IMEX_MODE", Value: "hostManged"},
			},
			wantError: `invalid IMEX_MODE "hostManged" on the ComputeDomain controller`,
		},
		"invalid legacy plugin mode prevents host-managed rollout": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManaged"}},
			plugin:     []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManged"}},
			wantError:  `invalid IMEX_MODE "hostManged" on the ComputeDomain kubelet plugin`,
		},
		"invalid legacy plugin mode prevents per-domain fallback": {
			plugin:    []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManged"}},
			wantError: `invalid IMEX_MODE "hostManged" on the ComputeDomain kubelet plugin`,
		},
		"current environment lifecycle takes precedence over legacy mode": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManaged"}},
			plugin:     []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "perComputeDomain"}},
			want:       "perComputeDomain",
		},
		"current environment lifecycle takes precedence over invalid legacy mode": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_MODE", Value: "hostManged"}},
			plugin:     []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "hostManaged"}},
			want:       "hostManaged",
		},
		"plugin supplies the fallback": {
			plugin: []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "hostManaged"}},
			want:   "hostManaged",
		},
		"controller supplies the fallback": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "hostManaged"}},
			want:       "hostManaged",
		},
		"unknown lifecycle is delegated to the driver": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "invalid"}},
			plugin:     []nvidiav1.EnvVar{{Name: "FEATURE_GATES", Value: "AllBeta=false"}},
			want:       "invalid",
		},
		"conflicting overrides": {
			controller: []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "hostManaged"}},
			plugin:     []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "perComputeDomain"}},
			wantError:  "conflicting IMEX_DAEMON_LIFECYCLE overrides",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestDRAState(t)
			cr := sampleGPUCluster()
			driver := &cr.Spec.DRADriver
			driver.FeatureGates = map[string]bool{"HostManagedIMEXDaemon": true}
			driver.ComputeDomains.Enabled = new(true)
			driver.ComputeDomains.Controller.Env = slices.Clone(tc.controller)
			driver.ComputeDomains.Controller.Env = append(driver.ComputeDomains.Controller.Env, nvidiav1.EnvVar{Name: "LOG_VERBOSITY", Value: "5"})
			driver.ComputeDomains.KubeletPlugin.Env = tc.plugin
			before := cr.DeepCopy()

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedOpenshiftCatalog())
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Empty(t, objs)
				return
			}
			require.NoError(t, err)
			require.Equal(t, before, cr)
			controller := findDeployment(t, objs).Spec.Template.Spec.Containers[0]
			plugin := containerByName(t, findDaemonSet(t, objs), draComputeDomainPluginContainerName)
			for _, container := range []corev1.Container{controller, plugin} {
				var lifecycleValues []string
				for _, env := range container.Env {
					require.NotEqual(t, "IMEX_MODE", env.Name)
					require.NotEqual(t, "IMEX_ISOLATION", env.Name)
					if env.Name == "IMEX_DAEMON_LIFECYCLE" {
						lifecycleValues = append(lifecycleValues, env.Value)
					}
				}
				require.Equal(t, []string{tc.want}, lifecycleValues, container.Name)
			}
			require.Equal(t, "5", envMap(controller.Env)["LOG_VERBOSITY"])
			daemonResources := map[string]bool{
				"DeviceClass/compute-domain-daemon.nvidia.com":                           false,
				"ServiceAccount/compute-domain-daemon-service-account":                   false,
				"ClusterRole/compute-domain-daemon":                                      false,
				"ClusterRoleBinding/compute-domain-daemon":                               false,
				"ClusterRoleBinding/compute-domain-daemon-openshift-anyuid-role-binding": false,
			}
			for _, obj := range objs {
				key := obj.GetKind() + "/" + obj.GetName()
				if _, tracked := daemonResources[key]; tracked {
					daemonResources[key] = true
				}
			}
			wantDaemonResources := tc.want == "perComputeDomain" || tc.want == "static"
			for key, rendered := range daemonResources {
				require.Equal(t, wantDaemonResources, rendered, key)
			}
			scc := findSCC(t, objs, "nvidia-dra-driver")
			require.NotNil(t, scc)
			require.Equal(t, wantDaemonResources, slices.Contains(sccUsers(t, scc),
				"system:serviceaccount:test-operator:compute-domain-daemon-service-account"))
		})
	}
}

func TestDRADriverIMEXOverrides(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(true)
	cr.Spec.DRADriver.ComputeDomains.Controller.Env = []nvidiav1.EnvVar{
		{Name: "CHANNEL_LIMIT", Value: "64"},
		{Name: "IMEX_MAX_CHANNELS", Value: "$(CHANNEL_LIMIT)"},
		{Name: "IMEX_CONFIG_OVERRIDES", Value: "IMEX_NODE_DISCONNECTED_GRACE_TIME=60,IMEX_SERVER_PORT=50000"},
	}
	cr.Spec.DRADriver.ComputeDomains.KubeletPlugin.Env = []nvidiav1.EnvVar{
		{Name: "IMEX_HOST_SOCKET_PATH", Value: "/custom/imex.sock"},
	}
	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	controllerEnv := envMap(findDeployment(t, objs).Spec.Template.Spec.Containers[0].Env)
	require.Equal(t, "$(CHANNEL_LIMIT)", controllerEnv["IMEX_MAX_CHANNELS"])
	require.Equal(t, "IMEX_NODE_DISCONNECTED_GRACE_TIME=60,IMEX_SERVER_PORT=50000", controllerEnv["IMEX_CONFIG_OVERRIDES"])
	pluginEnv := envMap(containerByName(t, findDaemonSet(t, objs), draComputeDomainPluginContainerName).Env)
	require.Equal(t, "/custom/imex.sock", pluginEnv["IMEX_HOST_SOCKET_PATH"])
	require.NotContains(t, controllerEnv, "IMEX_MODE")
	require.NotContains(t, pluginEnv, "IMEX_ISOLATION")
}

func TestDRADriverDisabledIMEXIgnoresConfiguration(t *testing.T) {
	s := newTestDRAState(t)
	cr := sampleGPUCluster()
	cr.Spec.DRADriver.ComputeDomains.Enabled = new(false)
	cr.Spec.DRADriver.ComputeDomains.Controller.Env = []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "static"}}
	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	require.Len(t, findDaemonSet(t, objs).Spec.Template.Spec.Containers, 1)
}

func TestDRAOperandStartupFailure(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nvidia-dra-driver-controller-test",
			Namespace: "test-operator",
			Labels:    map[string]string{"app.kubernetes.io/name": "nvidia-dra-driver"},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  draComputeDomainControllerContainerName,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Message:  "starting controller\nfeature gate validation failed: ComputeDomainDaemonSet requires ComputeDomainChannelReservations\n",
					},
				},
			}},
		},
	}
	s := newTestDRAState(t)
	s.client = fake.NewClientBuilder().WithObjects(pod).Build()
	require.ErrorContains(t, s.draOperandFailure(t.Context(), true),
		"compute-domain in pod nvidia-dra-driver-controller-test exited with code 1: feature gate validation failed")
	require.NoError(t, s.draOperandFailure(t.Context(), false))

	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	s.client = fake.NewClientBuilder().WithObjects(pod).Build()
	require.NoError(t, s.draOperandFailure(t.Context(), true))
}

func TestDRAOperandFailureSelectsFirstFailingPodByName(t *testing.T) {
	pod := func(name string, exitCode int32) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-operator"},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: draGPUContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: exitCode,
					Reason:   "Error",
				}},
			}}},
		}
	}
	s := newTestDRAState(t)
	s.client = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			list.(*corev1.PodList).Items = []corev1.Pod{pod("driver-c", 1), pod("driver-a", 0), pod("driver-b", 2)}
			return nil
		},
	}).Build()
	require.EqualError(t, s.draOperandFailure(t.Context(), false),
		"DRA driver container gpus in pod driver-b exited with code 2: Error")
}
