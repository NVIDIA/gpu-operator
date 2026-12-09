/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controllers

import (
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	driverconfig "github.com/NVIDIA/gpu-operator/internal/config"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
	"github.com/NVIDIA/gpu-operator/internal/utils"
)

var mockClientMap map[string]client.Client

func initMockK8sClients() {
	envSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env-secret",
			Namespace: "test-ns",
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdOSReleaseIDLabelKey: "ubuntu",
				nfdOSVersionIDLabelKey: "20.04",
				nfdKernelLabelKey:      "6.8.0-60-generic",
				commonGPULabelKey:      "true",
			},
		},
	}

	secretEnvMockClient := fake.NewFakeClient(envSecret, node)

	mockClientMap = map[string]client.Client{
		"secret-env-client": secretEnvMockClient,
	}
}

// Daemonset is a DaemonSet wrapper used for testing
type Daemonset struct {
	*appsv1.DaemonSet
}

func NewDaemonset() Daemonset {
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ds",
			Namespace: "test-ns",
		},
		Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{},
			},
		},
	}
	return Daemonset{ds}
}

func (d Daemonset) WithHostPathVolume(name string, path string, hostPathType *corev1.HostPathType) Daemonset {
	volume := corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{
				Path: path,
				Type: hostPathType,
			},
		},
	}
	d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, volume)
	return d
}

func (d Daemonset) WithConfigMapVolume(name string, configMapName string, defaultMode int32) Daemonset {
	volume := corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: configMapName,
				},
				DefaultMode: &defaultMode,
			},
		},
	}
	d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, volume)
	return d
}

func (d Daemonset) WithInitContainer(container corev1.Container) Daemonset {
	d.Spec.Template.Spec.InitContainers = append(d.Spec.Template.Spec.InitContainers, container)
	return d
}

func (d Daemonset) WithContainer(container corev1.Container) Daemonset {
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, container)
	return d
}

func (d Daemonset) WithName(name string) Daemonset {
	d.Name = name
	return d
}

func (d Daemonset) WithUpdateStrategy(strategy appsv1.DaemonSetUpdateStrategy) Daemonset {
	d.Spec.UpdateStrategy = strategy
	return d
}

func (d Daemonset) WithPriorityClass(name string) Daemonset {
	d.Spec.Template.Spec.PriorityClassName = name
	return d
}

func (d Daemonset) WithTolerations(tolerations []corev1.Toleration) Daemonset {
	d.Spec.Template.Spec.Tolerations = tolerations
	return d
}

func (d Daemonset) WithPodSecurityContext(psc *corev1.PodSecurityContext) Daemonset {
	d.Spec.Template.Spec.SecurityContext = psc
	return d
}

func (d Daemonset) WithPodLabels(labels map[string]string) Daemonset {
	d.Spec.Template.Labels = labels
	return d
}

func (d Daemonset) WithPodAnnotations(annotations map[string]string) Daemonset {
	d.Spec.Template.Annotations = annotations
	return d
}

func (d Daemonset) WithPullSecret(secret string) Daemonset {
	d.Spec.Template.Spec.ImagePullSecrets = append(
		d.Spec.Template.Spec.ImagePullSecrets,
		corev1.LocalObjectReference{Name: secret},
	)
	return d
}

func (d Daemonset) WithRuntimeClassName(name string) Daemonset {
	d.Spec.Template.Spec.RuntimeClassName = &name
	return d
}

func (d Daemonset) WithHostNetwork(enabled bool) Daemonset {
	d.Spec.Template.Spec.HostNetwork = enabled
	return d
}

func (d Daemonset) WithDNSPolicy(policy corev1.DNSPolicy) Daemonset {
	d.Spec.Template.Spec.DNSPolicy = policy
	return d
}

func (d Daemonset) WithHostPID(enabled bool) Daemonset {
	d.Spec.Template.Spec.HostPID = enabled
	return d
}

func (d Daemonset) WithAutomountServiceAccountToken(enabled bool) Daemonset {
	d.Spec.Template.Spec.AutomountServiceAccountToken = new(enabled)
	return d
}

func (d Daemonset) WithVolume(volume corev1.Volume) Daemonset {
	d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, volume)
	return d
}

// Pod is a Pod wrapper used for testing
type Pod struct {
	*corev1.Pod
}

func NewPod() Pod {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{},
	}
	return Pod{pod}
}

func (p Pod) WithInitContainer(container corev1.Container) Pod {
	p.Spec.InitContainers = append(p.Spec.InitContainers, container)
	return p
}

func (p Pod) WithRuntimeClassName(name string) Pod {
	p.Spec.RuntimeClassName = &name
	return p
}

func TestFindContainerByName(t *testing.T) {
	containers := []corev1.Container{
		{Name: "config"},
		{Name: "target", Image: "initial"},
	}

	t.Run("found", func(t *testing.T) {
		result := findContainerByName(containers, "target")
		require.NotNil(t, result)
		require.Equal(t, "target", result.Name)
		result.Image = "updated"
		require.Equal(t, "updated", containers[1].Image)
	})

	t.Run("not found", func(t *testing.T) {
		result := findContainerByName(containers, "missing")
		require.Nil(t, result)
	})
}

func TestTransformForHostRoot(t *testing.T) {
	hostRootVolumeName := "host-root"
	hostDevCharVolumeName := "host-dev-char"
	testCases := []struct {
		description    string
		hostRoot       string
		input          Daemonset
		expectedOutput Daemonset
	}{
		{
			description:    "no host root or host-dev-char volume in daemonset",
			hostRoot:       "/custom-root",
			input:          NewDaemonset(),
			expectedOutput: NewDaemonset(),
		},
		{
			description: "empty host root is a no-op",
			hostRoot:    "",
			input: NewDaemonset().
				WithHostPathVolume(hostRootVolumeName, "/", nil).
				WithHostPathVolume(hostDevCharVolumeName, "/", nil),
			expectedOutput: NewDaemonset().
				WithHostPathVolume(hostRootVolumeName, "/", nil).
				WithHostPathVolume(hostDevCharVolumeName, "/", nil),
		},
		{
			description: "custom host root with host-root and host-dev-char volumes",
			hostRoot:    "/custom-root",
			input: NewDaemonset().
				WithHostPathVolume(hostRootVolumeName, "/", nil).
				WithHostPathVolume(hostDevCharVolumeName, "/", nil).
				WithContainer(corev1.Container{Name: "test-ctr"}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume(hostRootVolumeName, "/custom-root", nil).
				WithHostPathVolume(hostDevCharVolumeName, "/custom-root/dev/char", nil).
				WithContainer(corev1.Container{Name: "test-ctr", Env: []corev1.EnvVar{{Name: HostRootEnvName, Value: "/custom-root"}}}),
		},
		{
			description: "custom host root with host-root volume",
			hostRoot:    "/custom-root",
			input: NewDaemonset().
				WithHostPathVolume(hostRootVolumeName, "/", nil).
				WithContainer(corev1.Container{Name: "test-ctr"}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume(hostRootVolumeName, "/custom-root", nil).
				WithContainer(corev1.Container{Name: "test-ctr", Env: []corev1.EnvVar{{Name: HostRootEnvName, Value: "/custom-root"}}}),
		},
		{
			description: "custom host root with host-dev-char volume",
			hostRoot:    "/custom-root",
			input: NewDaemonset().
				WithHostPathVolume(hostDevCharVolumeName, "/", nil),
			expectedOutput: NewDaemonset().
				WithHostPathVolume(hostDevCharVolumeName, "/custom-root/dev/char", nil),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			transformForHostRoot(tc.input.DaemonSet, tc.hostRoot)
			require.EqualValues(t, tc.expectedOutput, tc.input)
		})
	}
}

func TestTransformForDriverInstallDir(t *testing.T) {
	driverInstallDirVolumeName := "driver-install-dir"
	testCases := []struct {
		description      string
		driverInstallDir string
		input            Daemonset
		expectedOutput   Daemonset
	}{
		{
			description:      "no driver-install-dir volume in daemonset",
			driverInstallDir: "/custom-root",
			input:            NewDaemonset(),
			expectedOutput:   NewDaemonset(),
		},
		{
			description:      "empty driverInstallDir is a no-op",
			driverInstallDir: "",
			input: NewDaemonset().
				WithHostPathVolume(driverInstallDirVolumeName, "/run/nvidia/driver", nil).
				WithInitContainer(
					corev1.Container{
						Name: "driver-validation",
						VolumeMounts: []corev1.VolumeMount{
							{Name: driverInstallDirVolumeName, MountPath: "/run/nvidia/driver"},
						},
					}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume(driverInstallDirVolumeName, "/run/nvidia/driver", nil).
				WithInitContainer(
					corev1.Container{
						Name: "driver-validation",
						VolumeMounts: []corev1.VolumeMount{
							{Name: driverInstallDirVolumeName, MountPath: "/run/nvidia/driver"},
						},
					}),
		},
		{
			description:      "custom driverInstallDir with driver-install-dir volume",
			driverInstallDir: "/custom-root",
			input: NewDaemonset().
				WithHostPathVolume(driverInstallDirVolumeName, "/run/nvidia/driver", nil),
			expectedOutput: NewDaemonset().
				WithHostPathVolume(driverInstallDirVolumeName, "/custom-root", nil),
		},
		{
			description:      "custom driverInstallDir with driver-install-dir volume and driver-validation initContainer",
			driverInstallDir: "/custom-root",
			input: NewDaemonset().
				WithHostPathVolume(driverInstallDirVolumeName, "/run/nvidia/driver", nil).
				WithInitContainer(
					corev1.Container{
						Name: "driver-validation",
						VolumeMounts: []corev1.VolumeMount{
							{Name: driverInstallDirVolumeName, MountPath: "/run/nvidia/driver"},
						},
					}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume(driverInstallDirVolumeName, "/custom-root", nil).
				WithInitContainer(
					corev1.Container{
						Name: "driver-validation",
						VolumeMounts: []corev1.VolumeMount{
							{Name: driverInstallDirVolumeName, MountPath: "/custom-root"},
						},
						Env: []corev1.EnvVar{
							{Name: DriverInstallDirEnvName, Value: "/custom-root"},
							{Name: DriverInstallDirCtrPathEnvName, Value: "/custom-root"},
						},
					}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			transformForDriverInstallDir(tc.input.DaemonSet, tc.driverInstallDir)
			require.EqualValues(t, tc.expectedOutput, tc.input)
		})
	}
}

func TestTransformForRuntime(t *testing.T) {
	testCases := []struct {
		description    string
		runtime        gpuv1.Runtime
		input          Daemonset
		expectedOutput Daemonset
	}{
		{
			description: "containerd",
			runtime:     gpuv1.Containerd,
			input: NewDaemonset().
				WithContainer(corev1.Container{Name: "test-ctr"}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume("containerd-config", filepath.Dir(DefaultContainerdConfigFile), ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-drop-in-config", "/etc/containerd/conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-socket", filepath.Dir(DefaultContainerdSocketFile), nil).
				WithContainer(corev1.Container{
					Name: "test-ctr",
					Env: []corev1.EnvVar{
						{Name: "RUNTIME", Value: gpuv1.Containerd.String()},
						{Name: "CONTAINERD_RUNTIME_CLASS", Value: DefaultRuntimeClass},
						{Name: "RUNTIME_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultContainerdConfigFile))},
						{Name: "CONTAINERD_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultContainerdConfigFile))},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/containerd/conf.d/99-nvidia.toml"},
						{Name: "RUNTIME_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultContainerdSocketFile))},
						{Name: "CONTAINERD_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultContainerdSocketFile))},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "containerd-config", MountPath: DefaultRuntimeConfigTargetDir},
						{Name: "containerd-drop-in-config", MountPath: "/runtime/config-dir.d/"},
						{Name: "containerd-socket", MountPath: DefaultRuntimeSocketTargetDir},
					},
				}),
		},
		{
			description: "containerd, file config source preferred over command source",
			runtime:     gpuv1.Containerd,
			input: NewDaemonset().
				WithContainer(corev1.Container{
					Name: "test-ctr",
					Env: []corev1.EnvVar{
						{Name: "RUNTIME_CONFIG_SOURCE", Value: "file,command"},
					},
				}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume("containerd-config", filepath.Dir(DefaultContainerdConfigFile), ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-drop-in-config", "/etc/containerd/conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-socket", filepath.Dir(DefaultContainerdSocketFile), nil).
				WithContainer(corev1.Container{
					Name: "test-ctr",
					Env: []corev1.EnvVar{
						{Name: "RUNTIME_CONFIG_SOURCE", Value: "file,command"},
						{Name: "RUNTIME", Value: gpuv1.Containerd.String()},
						{Name: "CONTAINERD_RUNTIME_CLASS", Value: DefaultRuntimeClass},
						{Name: "RUNTIME_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultContainerdConfigFile))},
						{Name: "CONTAINERD_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultContainerdConfigFile))},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/containerd/conf.d/99-nvidia.toml"},
						{Name: "RUNTIME_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultContainerdSocketFile))},
						{Name: "CONTAINERD_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultContainerdSocketFile))},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "containerd-config", MountPath: DefaultRuntimeConfigTargetDir},
						{Name: "containerd-drop-in-config", MountPath: "/runtime/config-dir.d/"},
						{Name: "containerd-socket", MountPath: DefaultRuntimeSocketTargetDir},
					},
				}),
		},
		{
			description: "containerd, custom config source configured",
			runtime:     gpuv1.Containerd,
			input: NewDaemonset().
				WithContainer(corev1.Container{
					Name: "test-ctr",
					Env: []corev1.EnvVar{
						{Name: "RUNTIME_CONFIG_SOURCE", Value: "file=/path/to/custom/source/config.toml,command"},
					},
				}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume("containerd-config", filepath.Dir(DefaultContainerdConfigFile), ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-drop-in-config", "/etc/containerd/conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-socket", filepath.Dir(DefaultContainerdSocketFile), nil).
				WithContainer(corev1.Container{
					Name: "test-ctr",
					Env: []corev1.EnvVar{
						{Name: "RUNTIME_CONFIG_SOURCE", Value: "file=/host/path/to/custom/source/config.toml,command"},
						{Name: "RUNTIME", Value: gpuv1.Containerd.String()},
						{Name: "CONTAINERD_RUNTIME_CLASS", Value: DefaultRuntimeClass},
						{Name: "RUNTIME_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultContainerdConfigFile))},
						{Name: "CONTAINERD_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultContainerdConfigFile))},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/containerd/conf.d/99-nvidia.toml"},
						{Name: "RUNTIME_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultContainerdSocketFile))},
						{Name: "CONTAINERD_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultContainerdSocketFile))},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "containerd-config", MountPath: DefaultRuntimeConfigTargetDir},
						{Name: "containerd-drop-in-config", MountPath: "/runtime/config-dir.d/"},
						{Name: "containerd-socket", MountPath: DefaultRuntimeSocketTargetDir},
					},
				}),
		},
		{
			description: "crio",
			runtime:     gpuv1.CRIO,
			input:       NewDaemonset().WithContainer(corev1.Container{Name: "test-ctr"}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume("crio-config", "/etc/crio", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("crio-drop-in-config", "/etc/crio/crio.conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithContainer(corev1.Container{
					Name: "test-ctr",
					Env: []corev1.EnvVar{
						{Name: "RUNTIME", Value: gpuv1.CRIO.String()},
						{Name: "RUNTIME_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "CRIO_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.conf"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/crio/crio.conf.d/99-nvidia.conf"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "crio-config", MountPath: DefaultRuntimeConfigTargetDir},
						{Name: "crio-drop-in-config", MountPath: "/runtime/config-dir.d/"},
					},
				}),
		},
		{
			description: "docker",
			runtime:     gpuv1.Docker,
			input:       NewDaemonset().WithContainer(corev1.Container{Name: "test-ctr"}),
			expectedOutput: NewDaemonset().
				WithHostPathVolume("docker-config", filepath.Dir(DefaultDockerConfigFile), ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("docker-socket", filepath.Dir(DefaultDockerSocketFile), nil).
				WithContainer(corev1.Container{
					Name: "test-ctr",
					Env: []corev1.EnvVar{
						{Name: "RUNTIME", Value: gpuv1.Docker.String()},
						{Name: "RUNTIME_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultDockerConfigFile))},
						{Name: "DOCKER_CONFIG", Value: filepath.Join(DefaultRuntimeConfigTargetDir, filepath.Base(DefaultDockerConfigFile))},
						{Name: "RUNTIME_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultDockerSocketFile))},
						{Name: "DOCKER_SOCKET", Value: filepath.Join(DefaultRuntimeSocketTargetDir, filepath.Base(DefaultDockerSocketFile))},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "docker-config", MountPath: DefaultRuntimeConfigTargetDir},
						{Name: "docker-socket", MountPath: DefaultRuntimeSocketTargetDir},
					},
				}),
		},
	}

	cp := &gpuv1.ClusterPolicySpec{Operator: gpuv1.OperatorSpec{RuntimeClass: DefaultRuntimeClass}}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			// pass pointer to the target container
			err := transformForRuntime(tc.input.DaemonSet, cp, tc.runtime.String(), &tc.input.Spec.Template.Spec.Containers[0])
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedOutput, tc.input)
		})
	}
}

func TestApplyUpdateStrategyConfig(t *testing.T) {
	testCases := []struct {
		description   string
		ds            Daemonset
		dsSpec        gpuv1.DaemonsetsSpec
		errorExpected bool
		expectedDs    Daemonset
	}{
		{
			description:   "empty daemonset spec configuration",
			ds:            NewDaemonset(),
			dsSpec:        gpuv1.DaemonsetsSpec{},
			errorExpected: false,
			expectedDs:    NewDaemonset(),
		},
		{
			description:   "invalid update strategy string, no rolling update fields configured",
			ds:            NewDaemonset(),
			dsSpec:        gpuv1.DaemonsetsSpec{UpdateStrategy: "invalid"},
			errorExpected: false,
			expectedDs:    NewDaemonset(),
		},
		{
			description:   "RollingUpdate update strategy string, no rolling update fields configured",
			ds:            NewDaemonset(),
			dsSpec:        gpuv1.DaemonsetsSpec{UpdateStrategy: "RollingUpdate"},
			errorExpected: false,
			expectedDs:    NewDaemonset(),
		},
		{
			description: "RollingUpdate update strategy string, daemonset is driver pod",
			ds:          NewDaemonset().WithName(commonDriverDaemonsetName),
			dsSpec: gpuv1.DaemonsetsSpec{
				UpdateStrategy: "RollingUpdate",
				RollingUpdate: &gpuv1.RollingUpdateSpec{
					MaxUnavailable: "1",
				}},
			errorExpected: false,
			expectedDs:    NewDaemonset().WithName(commonDriverDaemonsetName),
		},
		{
			description: "RollingUpdate update strategy string, integer maxUnavailable",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{
				UpdateStrategy: "RollingUpdate",
				RollingUpdate: &gpuv1.RollingUpdateSpec{
					MaxUnavailable: "1",
				}},
			errorExpected: false,
			expectedDs: NewDaemonset().WithUpdateStrategy(appsv1.DaemonSetUpdateStrategy{
				Type:          appsv1.RollingUpdateDaemonSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &intstr.IntOrString{Type: intstr.Int, IntVal: 1}},
			}),
		},
		{
			description: "RollingUpdate update strategy string, percentage maxUnavailable",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{
				UpdateStrategy: "RollingUpdate",
				RollingUpdate: &gpuv1.RollingUpdateSpec{
					MaxUnavailable: "10%",
				}},
			errorExpected: false,
			expectedDs: NewDaemonset().WithUpdateStrategy(appsv1.DaemonSetUpdateStrategy{
				Type:          appsv1.RollingUpdateDaemonSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &intstr.IntOrString{Type: intstr.String, StrVal: "10%"}},
			}),
		},
		{
			description: "RollingUpdate update strategy string, invalid maxUnavailable",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{
				UpdateStrategy: "RollingUpdate",
				RollingUpdate: &gpuv1.RollingUpdateSpec{
					MaxUnavailable: "10%abc",
				}},
			errorExpected: true,
		},
		{
			description:   "OnDelete update strategy",
			ds:            NewDaemonset(),
			dsSpec:        gpuv1.DaemonsetsSpec{UpdateStrategy: "OnDelete"},
			errorExpected: false,
			expectedDs:    NewDaemonset().WithUpdateStrategy(appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			cpSpec := &gpuv1.ClusterPolicySpec{
				Daemonsets: tc.dsSpec,
			}
			err := applyUpdateStrategyConfig(tc.ds.DaemonSet, cpSpec)
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestApplyCommonDaemonSetConfig(t *testing.T) {
	testCases := []struct {
		description   string
		ds            Daemonset
		dsSpec        gpuv1.DaemonsetsSpec
		errorExpected bool
		expectedDs    Daemonset
	}{
		{
			description: "empty daemonset spec configuration",
			ds:          NewDaemonset(),
			dsSpec:      gpuv1.DaemonsetsSpec{},
			expectedDs:  NewDaemonset(),
		},
		{
			description: "priorityclass configured",
			ds:          NewDaemonset(),
			dsSpec:      gpuv1.DaemonsetsSpec{PriorityClassName: "test-priority-class"},
			expectedDs:  NewDaemonset().WithPriorityClass("test-priority-class"),
		},
		{
			description: "toleration configured",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{
				Tolerations: []corev1.Toleration{
					{
						Key:      "test-key",
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					},
				},
			},
			expectedDs: NewDaemonset().WithTolerations([]corev1.Toleration{
				{
					Key:      "test-key",
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoSchedule,
				},
			}),
		},
		{
			description: "existing tolerations preserved when daemonsets spec is empty",
			ds: NewDaemonset().WithTolerations([]corev1.Toleration{
				{
					Key:      "nvidia.com/gpu",
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoSchedule,
				},
			}),
			dsSpec: gpuv1.DaemonsetsSpec{},
			expectedDs: NewDaemonset().WithTolerations([]corev1.Toleration{
				{
					Key:      "nvidia.com/gpu",
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoSchedule,
				},
			}),
		},
		{
			description: "invalid updatestrategy configured",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{
				UpdateStrategy: "RollingUpdate",
				RollingUpdate: &gpuv1.RollingUpdateSpec{
					MaxUnavailable: "10%abc",
				}},
			errorExpected: true,
		},
		{
			description: "podSecurityContext configured",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{
				PodSecurityContext: &corev1.PodSecurityContext{
					RunAsUser:    new(int64(1000)),
					RunAsGroup:   new(int64(3000)),
					FSGroup:      new(int64(2000)),
					RunAsNonRoot: new(true),
				},
			},
			expectedDs: NewDaemonset().WithPodSecurityContext(&corev1.PodSecurityContext{
				RunAsUser:    new(int64(1000)),
				RunAsGroup:   new(int64(3000)),
				FSGroup:      new(int64(2000)),
				RunAsNonRoot: new(true),
			}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			cpSpec := &gpuv1.ClusterPolicySpec{
				Daemonsets: tc.dsSpec,
			}
			err := applyCommonDaemonsetConfig(tc.ds.DaemonSet, cpSpec)
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestApplyHostNetworkConfig(t *testing.T) {
	tests := []struct {
		name            string
		hostNetwork     *bool
		expectEnabled   bool
		expectDNSPolicy corev1.DNSPolicy
	}{
		{
			name:            "hostNetwork nil, should not set hostNetwork",
			hostNetwork:     nil,
			expectEnabled:   false,
			expectDNSPolicy: "",
		},
		{
			name:            "hostNetwork true, should set hostNetwork and DNSPolicy",
			hostNetwork:     new(true),
			expectEnabled:   true,
			expectDNSPolicy: corev1.DNSClusterFirstWithHostNet,
		},
		{
			name:            "hostNetwork false, should not set hostNetwork",
			hostNetwork:     new(false),
			expectEnabled:   false,
			expectDNSPolicy: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			podSpec := &corev1.PodSpec{}
			applyHostNetworkConfig(podSpec, tt.hostNetwork)
			require.Equal(t, tt.expectEnabled, podSpec.HostNetwork)
			require.Equal(t, tt.expectDNSPolicy, podSpec.DNSPolicy)
		})
	}
}

func TestApplyCommonDaemonsetMetadata(t *testing.T) {
	testCases := []struct {
		description    string
		ds             Daemonset
		dsSpec         gpuv1.DaemonsetsSpec
		expectedDs     Daemonset
		expectedLabels map[string]string
	}{
		{
			description: "empty daemonset spec configuration",
			ds:          NewDaemonset(),
			dsSpec:      gpuv1.DaemonsetsSpec{},
			expectedDs:  NewDaemonset(),
		},
		{
			description: "empty labels map on an unlabeled operand",
			ds:          NewDaemonset(),
			dsSpec:      gpuv1.DaemonsetsSpec{Labels: map[string]string{}},
			expectedDs:  NewDaemonset(),
		},
		{
			description: "common daemonset labels configured",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{Labels: map[string]string{
				"key":                         "value",
				"app.kubernetes.io/component": "custom-component",
				"app":                         "value",
				"app.kubernetes.io/part-of":   "value",
			}},
			expectedLabels: map[string]string{
				"key":                         "value",
				"app.kubernetes.io/component": "custom-component",
				"app":                         "value",
				"app.kubernetes.io/part-of":   "value",
			},
			expectedDs: NewDaemonset().WithPodLabels(map[string]string{
				"key":                         "value",
				"app.kubernetes.io/component": "custom-component",
			}),
		},
		{
			description: "common daemonset annotations configured",
			ds:          NewDaemonset(),
			dsSpec: gpuv1.DaemonsetsSpec{Annotations: map[string]string{
				"key":                       "value",
				"app":                       "value",
				"app.kubernetes.io/part-of": "value",
			}},
			expectedDs: NewDaemonset().WithPodAnnotations(map[string]string{
				"key":                       "value",
				"app":                       "value",
				"app.kubernetes.io/part-of": "value",
			}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			applyCommonDaemonsetMetadata(tc.ds.DaemonSet, &tc.dsSpec, ctrl.Log.WithName("test"))
			require.NotNil(t, tc.ds.Labels, "the DaemonSet label map must always be writable")
			tc.expectedDs.Labels = tc.expectedLabels
			if tc.expectedDs.Labels == nil {
				tc.expectedDs.Labels = map[string]string{}
			}
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformToolkit(t *testing.T) {
	testCases := []struct {
		description string
		ds          Daemonset                // Input DaemonSet
		cpSpec      *gpuv1.ClusterPolicySpec // Input configuration
		runtime     gpuv1.Runtime
		expectedDs  Daemonset // Expected output DaemonSet
	}{
		{
			description: "transform nvidia-container-toolkit-ctr container",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-container-toolkit-ctr"}),
			runtime: gpuv1.Containerd,
			cpSpec: &gpuv1.ClusterPolicySpec{
				Toolkit: gpuv1.ToolkitSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "nvidia-container-toolkit",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Resources: &gpuv1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("50Mi"),
						},
					},
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
				},
			},
			expectedDs: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "nvidia-container-toolkit-ctr",
					Image:           "nvcr.io/nvidia/cloud-native/nvidia-container-toolkit:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("50Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: NvidiaRuntimeSetAsDefaultEnvName, Value: "false"},
						{Name: NvidiaCtrRuntimeModeEnvName, Value: "cdi"},
						{Name: CRIOConfigModeEnvName, Value: "config"},
						{Name: NvidiaCtrRuntimeCDIPrefixesEnvName, Value: "cdi.k8s.io/"},
						{Name: "foo", Value: "bar"},
						{Name: "RUNTIME", Value: "containerd"},
						{Name: "CONTAINERD_RUNTIME_CLASS", Value: "nvidia"},
						{Name: "RUNTIME_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "CONTAINERD_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/containerd/conf.d/99-nvidia.toml"},
						{Name: "RUNTIME_SOCKET", Value: "/runtime/sock-dir/containerd.sock"},
						{Name: "CONTAINERD_SOCKET", Value: "/runtime/sock-dir/containerd.sock"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "containerd-config", MountPath: "/runtime/config-dir/"},
						{Name: "containerd-drop-in-config", MountPath: "/runtime/config-dir.d/"},
						{Name: "containerd-socket", MountPath: "/runtime/sock-dir/"},
					},
				}).
				WithHostPathVolume("containerd-config", "/etc/containerd", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-drop-in-config", "/etc/containerd/conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-socket", "/run/containerd", nil).
				WithPullSecret("pull-secret"),
		},
		{
			description: "transform nvidia-container-toolkit-ctr container with custom ctr runtime socket",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-container-toolkit-ctr"}),
			runtime: gpuv1.Containerd,
			cpSpec: &gpuv1.ClusterPolicySpec{
				Toolkit: gpuv1.ToolkitSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "nvidia-container-toolkit",
					Version:          "v1.17.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Resources: &gpuv1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("50Mi"),
						},
					},
					Env: []gpuv1.EnvVar{
						{
							Name: "CONTAINERD_CONFIG", Value: "/var/lib/rancher/k3s/agent/etc/containerd/config.toml",
						},
						{
							Name: "CONTAINERD_SOCKET", Value: "/run/k3s/containerd/containerd.sock",
						},
						{
							Name: "CONTAINERD_RUNTIME_CLASS", Value: "nvidia",
						},
						{
							Name: "CONTAINERD_SET_AS_DEFAULT", Value: "true",
						},
					},
				},
			},
			expectedDs: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "nvidia-container-toolkit-ctr",
					Image:           "nvcr.io/nvidia/cloud-native/nvidia-container-toolkit:v1.17.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("50Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: NvidiaRuntimeSetAsDefaultEnvName, Value: "false"},
						{Name: NvidiaCtrRuntimeModeEnvName, Value: "cdi"},
						{Name: CRIOConfigModeEnvName, Value: "config"},
						{Name: NvidiaCtrRuntimeCDIPrefixesEnvName, Value: "cdi.k8s.io/"},
						{Name: "CONTAINERD_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "CONTAINERD_SOCKET", Value: "/runtime/sock-dir/containerd.sock"},
						{Name: "CONTAINERD_RUNTIME_CLASS", Value: "nvidia"},
						{Name: "CONTAINERD_SET_AS_DEFAULT", Value: "true"},
						{Name: "RUNTIME", Value: "containerd"},
						{Name: "RUNTIME_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/containerd/conf.d/99-nvidia.toml"},
						{Name: "RUNTIME_SOCKET", Value: "/runtime/sock-dir/containerd.sock"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "containerd-config", MountPath: "/runtime/config-dir/"},
						{Name: "containerd-drop-in-config", MountPath: "/runtime/config-dir.d/"},
						{Name: "containerd-socket", MountPath: "/runtime/sock-dir/"},
					},
				}).
				WithHostPathVolume("containerd-config", "/var/lib/rancher/k3s/agent/etc/containerd", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-drop-in-config", "/etc/containerd/conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("containerd-socket", "/run/k3s/containerd", nil).
				WithPullSecret("pull-secret"),
		},
		{
			description: "transform nvidia-container-toolkit-ctr container, cri-o runtime, cdi enabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-container-toolkit-ctr"}),
			runtime: gpuv1.CRIO,
			cpSpec: &gpuv1.ClusterPolicySpec{
				Toolkit: gpuv1.ToolkitSpec{
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "nvidia-container-toolkit",
					Version:    "v1.0.0",
				},
			},
			expectedDs: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "nvidia-container-toolkit-ctr",
					Image:           "nvcr.io/nvidia/cloud-native/nvidia-container-toolkit:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: NvidiaRuntimeSetAsDefaultEnvName, Value: "false"},
						{Name: NvidiaCtrRuntimeModeEnvName, Value: "cdi"},
						{Name: CRIOConfigModeEnvName, Value: "config"},
						{Name: NvidiaCtrRuntimeCDIPrefixesEnvName, Value: "cdi.k8s.io/"},
						{Name: "RUNTIME", Value: gpuv1.CRIO.String()},
						{Name: "RUNTIME_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "CRIO_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.conf"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/crio/crio.conf.d/99-nvidia.conf"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "crio-config", MountPath: DefaultRuntimeConfigTargetDir},
						{Name: "crio-drop-in-config", MountPath: "/runtime/config-dir.d/"},
					},
				}).
				WithHostPathVolume("crio-config", "/etc/crio", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("crio-drop-in-config", "/etc/crio/crio.conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)),
		},
		{
			description: "transform nvidia-container-toolkit-ctr container, cri-o runtime, cdi disabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-container-toolkit-ctr"}),
			runtime: gpuv1.CRIO,
			cpSpec: &gpuv1.ClusterPolicySpec{
				Toolkit: gpuv1.ToolkitSpec{
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "nvidia-container-toolkit",
					Version:    "v1.0.0",
				},
				CDI: gpuv1.CDIConfigSpec{
					Enabled: newBoolPtr(false),
				},
			},
			expectedDs: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "nvidia-container-toolkit-ctr",
					Image:           "nvcr.io/nvidia/cloud-native/nvidia-container-toolkit:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: CRIOConfigModeEnvName, Value: "hook"},
						{Name: "RUNTIME", Value: gpuv1.CRIO.String()},
						{Name: "RUNTIME_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "CRIO_CONFIG", Value: "/runtime/config-dir/config.toml"},
						{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/runtime/config-dir.d/99-nvidia.conf"},
						{Name: "RUNTIME_DROP_IN_CONFIG_HOST_PATH", Value: "/etc/crio/crio.conf.d/99-nvidia.conf"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "crio-config", MountPath: DefaultRuntimeConfigTargetDir},
						{Name: "crio-drop-in-config", MountPath: "/runtime/config-dir.d/"},
					},
				}).
				WithHostPathVolume("crio-config", "/etc/crio", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("crio-drop-in-config", "/etc/crio/crio.conf.d", ptr.To(corev1.HostPathDirectoryOrCreate)),
		},
		{
			description: "transform with NRI enabled has just the NRI socket mount",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-container-toolkit-ctr"}),
			runtime: gpuv1.Containerd,
			cpSpec: &gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          new(true),
					NRIPluginEnabled: new(true),
				},
				Toolkit: gpuv1.ToolkitSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "nvidia-container-toolkit",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Resources: &gpuv1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("50Mi"),
						},
					},
				},
			},
			expectedDs: NewDaemonset().
				WithHostPathVolume("nri-socket", filepath.Dir(DefaultRuntimeNRISocketFile), new(corev1.HostPathDirectoryOrCreate)).
				WithContainer(corev1.Container{
					Name:            "nvidia-container-toolkit-ctr",
					Image:           "nvcr.io/nvidia/cloud-native/nvidia-container-toolkit:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("50Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: NvidiaRuntimeSetAsDefaultEnvName, Value: "false"},
						{Name: NvidiaCtrRuntimeModeEnvName, Value: "cdi"},
						{Name: CRIOConfigModeEnvName, Value: "config"},
						{Name: NvidiaCtrRuntimeCDIPrefixesEnvName, Value: "cdi.k8s.io/"},
						{Name: "ENABLE_NRI_PLUGIN", Value: "true"},
						{Name: "RUNTIME", Value: "containerd"},
						{Name: "NRI_SOCKET", Value: path.Join(DefaultRuntimeNRISocketTargetDir, path.Base(DefaultRuntimeNRISocketFile))},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "nri-socket", MountPath: DefaultRuntimeNRISocketTargetDir},
					},
				}).
				WithPullSecret("pull-secret"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			controller := ClusterPolicyController{
				runtime: tc.runtime,
				logger:  ctrl.Log.WithName("test"),
			}

			err := TransformToolkit(tc.ds.DaemonSet, tc.cpSpec, controller)
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformDevicePlugin(t *testing.T) {
	testCases := []struct {
		description string
		ds          Daemonset                // Input DaemonSet
		cpSpec      *gpuv1.ClusterPolicySpec // Input configuration
		expectedDs  Daemonset                // Expected output DaemonSet
		expectedErr string
	}{
		{
			description: "transform device plugin",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-device-plugin"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DevicePlugin: gpuv1.DevicePluginSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "nvidia-device-plugin",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
				},
				Toolkit: gpuv1.ToolkitSpec{
					Enabled:    newBoolPtr(true),
					InstallDir: "/path/to/install",
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-device-plugin",
				Image:           "nvcr.io/nvidia/cloud-native/nvidia-device-plugin:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "NVIDIA_MIG_MONITOR_DEVICES", Value: "all"},
					{Name: CDIEnabledEnvName, Value: "true"},
					{Name: DeviceListStrategyEnvName, Value: "cdi-annotations,cdi-cri"},
					{Name: CDIAnnotationPrefixEnvName, Value: "cdi.k8s.io/"},
					{Name: NvidiaCDIHookPathEnvName, Value: "/path/to/install/toolkit/nvidia-cdi-hook"},
					{Name: "foo", Value: "bar"},
				},
			}).WithContainer(corev1.Container{Name: "dummy"}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia"),
		},
		{
			description: "transform device plugin, gds and gdrcopy enabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-device-plugin"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DevicePlugin: gpuv1.DevicePluginSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "nvidia-device-plugin",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
				},
				Toolkit: gpuv1.ToolkitSpec{
					Enabled:    newBoolPtr(true),
					InstallDir: "/path/to/install",
				},
				GDRCopy: &gpuv1.GDRCopySpec{
					Enabled: newBoolPtr(true),
				},
				GPUDirectStorage: &gpuv1.GPUDirectStorageSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-device-plugin",
				Image:           "nvcr.io/nvidia/cloud-native/nvidia-device-plugin:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: GDSEnabledEnvName, Value: "true"},
					{Name: MOFEDEnabledEnvName, Value: "true"},
					{Name: GDRCopyEnabledEnvName, Value: "true"},
					{Name: "NVIDIA_MIG_MONITOR_DEVICES", Value: "all"},
					{Name: CDIEnabledEnvName, Value: "true"},
					{Name: DeviceListStrategyEnvName, Value: "cdi-annotations,cdi-cri"},
					{Name: CDIAnnotationPrefixEnvName, Value: "cdi.k8s.io/"},
					{Name: NvidiaCDIHookPathEnvName, Value: "/path/to/install/toolkit/nvidia-cdi-hook"},
				},
			}).WithRuntimeClassName("nvidia"),
		},
		{
			description: "cdi enabled, env overrides device list strategy without a cdi strategy",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-device-plugin"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DevicePlugin: gpuv1.DevicePluginSpec{
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "nvidia-device-plugin",
					Version:    "v1.0.0",
					Env: []gpuv1.EnvVar{
						{Name: DeviceListStrategyEnvName, Value: "envvar"},
					},
				},
			},
			expectedErr: `DEVICE_LIST_STRATEGY "envvar" must include "cdi-annotations" or "cdi-cri" when CDI is enabled`,
		},
		{
			description: "cdi disabled, env overrides device list strategy without a cdi strategy",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-device-plugin"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DevicePlugin: gpuv1.DevicePluginSpec{
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "nvidia-device-plugin",
					Version:    "v1.0.0",
					Env: []gpuv1.EnvVar{
						{Name: DeviceListStrategyEnvName, Value: "envvar"},
					},
				},
				CDI: gpuv1.CDIConfigSpec{
					Enabled: newBoolPtr(false),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-device-plugin",
				Image:           "nvcr.io/nvidia/cloud-native/nvidia-device-plugin:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "NVIDIA_MIG_MONITOR_DEVICES", Value: "all"},
					{Name: DeviceListStrategyEnvName, Value: "envvar"},
				},
			}).WithRuntimeClassName("nvidia"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformDevicePlugin(tc.ds.DaemonSet, tc.cpSpec, ClusterPolicyController{
				runtime: gpuv1.Containerd,
				logger:  ctrl.Log.WithName("test"),
			})
			if tc.expectedErr != "" {
				require.EqualError(t, err, tc.expectedErr)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestValidateCDIDeviceListStrategy(t *testing.T) {
	testCases := map[string]struct {
		env         []corev1.EnvVar
		expectedErr string
	}{
		"default cdi strategies": {
			env: []corev1.EnvVar{{Name: DeviceListStrategyEnvName, Value: "cdi-annotations,cdi-cri"}},
		},
		"single cdi strategy": {
			env: []corev1.EnvVar{{Name: DeviceListStrategyEnvName, Value: "cdi-cri"}},
		},
		"mixed strategies with whitespace": {
			env: []corev1.EnvVar{{Name: DeviceListStrategyEnvName, Value: "envvar, cdi-annotations"}},
		},
		"non-cdi strategy": {
			env:         []corev1.EnvVar{{Name: DeviceListStrategyEnvName, Value: "envvar"}},
			expectedErr: `DEVICE_LIST_STRATEGY "envvar" must include "cdi-annotations" or "cdi-cri" when CDI is enabled`,
		},
		"empty strategy": {
			env:         []corev1.EnvVar{{Name: DeviceListStrategyEnvName, Value: ""}},
			expectedErr: `DEVICE_LIST_STRATEGY "" must include "cdi-annotations" or "cdi-cri" when CDI is enabled`,
		},
		"unset strategy": {
			expectedErr: `DEVICE_LIST_STRATEGY "" must include "cdi-annotations" or "cdi-cri" when CDI is enabled`,
		},
		"unknown cdi-prefixed strategy": {
			env:         []corev1.EnvVar{{Name: DeviceListStrategyEnvName, Value: "cdi-annotation"}},
			expectedErr: `DEVICE_LIST_STRATEGY "cdi-annotation" must include "cdi-annotations" or "cdi-cri" when CDI is enabled`,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			container := &corev1.Container{Env: tc.env}
			err := validateCDIDeviceListStrategy(container)
			if tc.expectedErr != "" {
				require.EqualError(t, err, tc.expectedErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestTransformMPSControlDaemon(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
	}

	testCases := []struct {
		description       string
		daemonset         Daemonset
		clusterPolicySpec *gpuv1.ClusterPolicySpec
		expectedDaemonset Daemonset
	}{
		{
			description: "transform mps control daemon",
			daemonset: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "mps-control-daemon-mounts"}).
				WithContainer(corev1.Container{Name: "mps-control-daemon-ctr"}).
				WithHostPathVolume("mps-root", "/run/nvidia/mps", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("mps-shm", "/run/nvidia/mps/shm", ptr.To(corev1.HostPathDirectoryOrCreate)),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				DevicePlugin: gpuv1.DevicePluginSpec{
					Repository:       "nvcr.io",
					Image:            "mps",
					Version:          "latest",
					ImagePullPolicy:  string(corev1.PullAlways),
					ImagePullSecrets: []string{"secret"},
					MPS:              &gpuv1.MPSConfig{Root: "/var/mps"},
					Resources: &gpuv1.ResourceRequirements{
						Limits:   resources.Limits,
						Requests: resources.Requests,
					},
				},
			},
			expectedDaemonset: NewDaemonset().
				WithInitContainer(corev1.Container{
					Name:            "mps-control-daemon-mounts",
					Image:           "nvcr.io/mps:latest",
					ImagePullPolicy: corev1.PullAlways,
					Resources:       resources,
				}).
				WithContainer(corev1.Container{
					Name:            "mps-control-daemon-ctr",
					Image:           "nvcr.io/mps:latest",
					ImagePullPolicy: corev1.PullAlways,
					Resources:       resources,
					Env: []corev1.EnvVar{
						{Name: "NVIDIA_MIG_MONITOR_DEVICES", Value: "all"},
					},
				}).
				WithHostPathVolume("mps-root", "/var/mps", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithHostPathVolume("mps-shm", "/var/mps/shm", ptr.To(corev1.HostPathDirectoryOrCreate)).
				WithPullSecret("secret").
				WithRuntimeClassName("nvidia"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformMPSControlDaemon(tc.daemonset.DaemonSet, tc.clusterPolicySpec, ClusterPolicyController{
				runtime: gpuv1.Containerd,
				logger:  ctrl.Log.WithName("test"),
			})
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDaemonset.DaemonSet, tc.daemonset.DaemonSet)
		})
	}
}

// TestDCGMExporterCollectorOverrides checks that ClusterPolicy keeps user collector settings and still mounts the custom CSV.
func TestDCGMExporterCollectorOverrides(t *testing.T) {
	spec := &gpuv1.ClusterPolicySpec{
		DCGMExporter: gpuv1.DCGMExporterSpec{
			Repository:    "nvcr.io/nvidia/k8s",
			Image:         "dcgm-exporter",
			Version:       "4.9.0",
			MetricsConfig: &gpuv1.DCGMExporterMetricsConfig{Name: "counters"},
			Args:          []string{"--collectors=/user/flags.csv"},
			Env:           []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/user/env.csv"}},
		},
	}
	ds := NewDaemonset().WithContainer(corev1.Container{Name: "dcgm-exporter"})

	err := TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
	require.NoError(t, err)

	container := ds.Spec.Template.Spec.Containers[0]
	require.Equal(t, spec.DCGMExporter.Args, container.Args)
	require.Contains(t, container.Env, corev1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/user/env.csv"})
	require.Contains(t, container.VolumeMounts, corev1.VolumeMount{
		Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics",
	})
}

// TestTransformDCGMExporterRejectsEmptyTemplate checks that a malformed asset returns an error.
func TestTransformDCGMExporterRejectsEmptyTemplate(t *testing.T) {
	daemonSet := NewDaemonset().WithName("nvidia-dcgm-exporter").DaemonSet
	spec := &gpuv1.ClusterPolicySpec{
		DCGMExporter: gpuv1.DCGMExporterSpec{
			Repository: "nvcr.io/nvidia/k8s",
			Image:      "dcgm-exporter",
			Version:    "4.10.0",
		},
	}

	err := TransformDCGMExporter(daemonSet, spec, ClusterPolicyController{})
	require.ErrorContains(t, err, `DaemonSet "nvidia-dcgm-exporter" has no containers`)
}

// TestTransformDCGMExporterReturnsToPodNetworking covers templates that already use the node network.
func TestTransformDCGMExporterReturnsToPodNetworking(t *testing.T) {
	tests := map[string]struct {
		dnsPolicy     corev1.DNSPolicy
		wantDNSPolicy corev1.DNSPolicy
	}{
		"reset host network DNS": {
			dnsPolicy:     corev1.DNSClusterFirstWithHostNet,
			wantDNSPolicy: corev1.DNSClusterFirst,
		},
		"preserve explicit DNS policy": {
			dnsPolicy:     corev1.DNSDefault,
			wantDNSPolicy: corev1.DNSDefault,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			daemonSet := NewDaemonset().
				WithName("nvidia-dcgm-exporter").
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithHostNetwork(true).
				WithDNSPolicy(test.dnsPolicy)
			spec := &gpuv1.ClusterPolicySpec{DCGMExporter: gpuv1.DCGMExporterSpec{
				Repository:  "nvcr.io/nvidia/k8s",
				Image:       "dcgm-exporter",
				Version:     "4.10.0",
				HostNetwork: new(false),
			}}
			controller := ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")}

			require.NoError(t, TransformDCGMExporter(daemonSet.DaemonSet, spec, controller))

			pod := daemonSet.Spec.Template.Spec
			assert.False(t, pod.HostNetwork)
			assert.Equal(t, test.wantDNSPolicy, pod.DNSPolicy)
			require.NotNil(t, pod.Containers[0].ReadinessProbe)
			require.NotNil(t, pod.Containers[0].ReadinessProbe.HTTPGet)
			assert.Empty(t, pod.Containers[0].ReadinessProbe.HTTPGet.Host)
		})
	}
}

// TestTransformDCGMExporterLegacyPin checks that a 4.9 image keeps the old health checks and can
// select its own config file.
func TestTransformDCGMExporterLegacyPin(t *testing.T) {
	spec := &gpuv1.ClusterPolicySpec{
		DCGMExporter: gpuv1.DCGMExporterSpec{
			Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
			Env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom/exporter.yaml"}},
		},
	}
	ds := NewDaemonset().WithContainer(corev1.Container{
		Name: "dcgm-exporter",
		Ports: []corev1.ContainerPort{
			{Name: "health", ContainerPort: 9401},
			{Name: "admin", ContainerPort: 9100},
		},
		StartupProbe:   &corev1.Probe{FailureThreshold: 60},
		LivenessProbe:  &corev1.Probe{},
		ReadinessProbe: &corev1.Probe{},
	})

	require.NoError(t, TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")}))

	pod := ds.Spec.Template
	ctr := pod.Spec.Containers[0]

	// The legacy metrics listener replaces the dedicated health port and keeps unrelated ports.
	assert.ElementsMatch(t, []corev1.ContainerPort{
		{Name: "metrics", ContainerPort: 9400},
		{Name: "admin", ContainerPort: 9100},
	}, ctr.Ports)
	for _, probe := range []*corev1.Probe{ctr.StartupProbe, ctr.LivenessProbe, ctr.ReadinessProbe} {
		require.Equal(t, "/health", probe.HTTPGet.Path)
		require.Equal(t, 9400, probe.HTTPGet.Port.IntValue())
	}
	require.NotContains(t, pod.Annotations, dcgmexporter.ConfigAnnotation)
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: "/custom/exporter.yaml"})
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"})
	require.Empty(t, pod.Spec.Volumes)
}

func TestTransformDCGMExporterServiceAnnotations(t *testing.T) {
	cases := map[string]struct {
		existing    map[string]string
		annotations map[string]string
		expected    map[string]string
	}{
		"no annotations": {},
		"preserve defaults without custom annotations": {
			existing: map[string]string{"prometheus.io/scrape": "true"},
			expected: map[string]string{"prometheus.io/scrape": "true"},
		},
		"initialize annotations": {
			annotations: map[string]string{"prometheus.io/port": "9400"},
			expected:    map[string]string{"prometheus.io/port": "9400"},
		},
		"merge custom annotations with defaults": {
			existing: map[string]string{"prometheus.io/scrape": "true"},
			annotations: map[string]string{
				"prometheus.io/port": "9400",
				"prometheus.io/path": "/metrics",
			},
			expected: map[string]string{
				"prometheus.io/scrape": "true",
				"prometheus.io/port":   "9400",
				"prometheus.io/path":   "/metrics",
			},
		},
		"custom annotations override defaults": {
			existing:    map[string]string{"prometheus.io/scrape": "true"},
			annotations: map[string]string{"prometheus.io/scrape": "false"},
			expected:    map[string]string{"prometheus.io/scrape": "false"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, serviceSpec := range []*gpuv1.DCGMExporterServiceConfig{nil, {
				Type:                  corev1.ServiceTypeClusterIP,
				InternalTrafficPolicy: ptr.To(corev1.ServiceInternalTrafficPolicyLocal),
			}} {
				service := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Annotations: tc.existing},
				}
				service = service.DeepCopy()
				config := &gpuv1.ClusterPolicySpec{
					DCGMExporter: gpuv1.DCGMExporterSpec{
						Annotations: tc.annotations,
						ServiceSpec: serviceSpec,
					},
				}
				for range 2 {
					require.NoError(t, TransformDCGMExporterService(service, config))
					assert.Equal(t, tc.expected, service.Annotations)
					if serviceSpec != nil {
						assert.Equal(t, serviceSpec.Type, service.Spec.Type)
						assert.Equal(t, serviceSpec.InternalTrafficPolicy, service.Spec.InternalTrafficPolicy)
					}
				}
			}
		})
	}
}

// TestTransformDCGMExporter checks the Pod template produced from ClusterPolicy settings.
func TestTransformDCGMExporter(t *testing.T) {
	testCases := []struct {
		description      string
		ds               Daemonset                // Input DaemonSet
		cpSpec           *gpuv1.ClusterPolicySpec // Input configuration
		expectedDs       Daemonset                // Expected output DaemonSet
		openshiftVersion string
	}{
		{
			description: "transform dcgm exporter",
			ds: NewDaemonset().
				WithContainer(corev1.Container{
					Name: "dcgm-exporter",
					Env: []corev1.EnvVar{{
						Name:  "DCGM_EXPORTER_COLLECTORS",
						Value: "/etc/dcgm-exporter/default-counters.csv",
					}},
				}).
				WithContainer(corev1.Container{Name: "dummy"}).
				WithHostPathVolume("pod-resources", "/var/lib/kubelet/pod-resources", nil),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/default-counters.csv"},
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "foo", Value: "bar"},
				},
			}).WithContainer(corev1.Container{Name: "dummy"}).WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia").
				WithHostPathVolume("pod-resources", "/var/lib/kubelet/pod-resources", nil),
		},
		{
			description: "transform dcgm exporter with hostPID enabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					HostPID:          newBoolPtr(true),
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "foo", Value: "bar"},
				},
			}).WithContainer(corev1.Container{Name: "dummy"}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia").WithHostPID(true),
		},
		{
			description: "transform dcgm exporter with hostPID disabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					HostPID:          newBoolPtr(false),
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "foo", Value: "bar"},
				},
			}).WithContainer(corev1.Container{Name: "dummy"}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia").WithHostPID(false),
		},
		{
			description: "transform dcgm exporter with hostNetwork enabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					HostNetwork:      newBoolPtr(true),
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
						{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					},
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "foo", Value: "bar"},
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
				},
			}).
				WithContainer(corev1.Container{Name: "dummy"}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia").
				WithHostNetwork(true).
				WithDNSPolicy(corev1.DNSClusterFirstWithHostNet),
		},
		{
			description: "transform dcgm exporter with hostNetwork disabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					HostNetwork:      newBoolPtr(false),
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "foo", Value: "bar"},
				},
			}).WithContainer(corev1.Container{Name: "dummy"}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia").WithHostNetwork(false),
		},
		{
			description: "transform dcgm exporter with hostNetwork unspecified",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					Env: []gpuv1.EnvVar{
						{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"},
						{Name: "foo", Value: "bar"},
					},
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"},
					{Name: "foo", Value: "bar"},
				},
			}).
				WithContainer(corev1.Container{Name: "dummy"}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia").
				WithHostNetwork(true).
				WithDNSPolicy(corev1.DNSClusterFirstWithHostNet),
		},
		{
			description: "transform dcgm exporter with dcgm running on the host itself(DGX BaseOS)",
			ds: NewDaemonset().
				WithContainer(corev1.Container{
					Name: "dcgm-exporter",
					Env:  []corev1.EnvVar{{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"}},
				}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(false),
				},
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					Env: []gpuv1.EnvVar{
						{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"},
						{Name: "foo", Value: "bar"},
					},
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"},
					{Name: "foo", Value: "bar"},
				},
			}).
				WithContainer(corev1.Container{Name: "dummy"}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia").
				WithHostNetwork(true).
				WithDNSPolicy(corev1.DNSClusterFirstWithHostNet),
		},
		{
			description: "transform dcgm exporter with HPC job mapping enabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm-exporter",
					Version:          "4.10.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--fail-on-init-error=false"},
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
					HPCJobMapping: &gpuv1.DCGMExporterHPCJobMappingConfig{
						Enabled:   newBoolPtr(true),
						Directory: "/run/nvidia/dcgm-job-mapping",
					},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: "/run/nvidia/dcgm-job-mapping"},
					{Name: "foo", Value: "bar"},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "hpc-job-mapping", ReadOnly: true, MountPath: "/run/nvidia/dcgm-job-mapping"},
				},
			}).WithContainer(corev1.Container{Name: "dummy"}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia").
				WithHostPathVolume("hpc-job-mapping", "/run/nvidia/dcgm-job-mapping", ptr.To(corev1.HostPathDirectoryOrCreate)),
		},
		{
			description: "transform dcgm exporter with extra annotations adds it at pod template level",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository: "nvcr.io/nvidia/k8s",
					Image:      "dcgm-exporter",
					Version:    "4.10.0",
					Annotations: map[string]string{
						"prometheus.io/scrape": "true",
						"prometheus.io/port":   "8080",
						"prometheus.io/path":   "/metrics",
					},
				},
			},
			expectedDs: NewDaemonset().
				WithPodAnnotations(map[string]string{
					"prometheus.io/scrape": "true",
					"prometheus.io/port":   "8080",
					"prometheus.io/path":   "/metrics",
				}).
				WithContainer(corev1.Container{
					Name:            "dcgm-exporter",
					Image:           "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					},
				}).
				WithRuntimeClassName("nvidia"),
		},
		{
			description: "transform dcgm exporter appends extra annotations to existing ones at pod template level",
			ds: NewDaemonset().
				WithPodAnnotations(map[string]string{
					"foo": "bar",
				}).
				WithContainer(corev1.Container{Name: "dcgm-exporter"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository: "nvcr.io/nvidia/k8s",
					Image:      "dcgm-exporter",
					Version:    "4.10.0",
					Annotations: map[string]string{
						"prometheus.io/scrape": "true",
					},
				},
			},
			expectedDs: NewDaemonset().
				WithPodAnnotations(map[string]string{
					"foo":                  "bar",
					"prometheus.io/scrape": "true",
				}).
				WithContainer(corev1.Container{
					Name:            "dcgm-exporter",
					Image:           "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					},
				}).
				WithRuntimeClassName("nvidia"),
		},
		{
			description: "transform dcgm exporter overrides annotation with same key at pod template level",
			ds: NewDaemonset().
				WithPodAnnotations(map[string]string{
					"foo": "bar",
				}).
				WithContainer(corev1.Container{Name: "dcgm-exporter"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository: "nvcr.io/nvidia/k8s",
					Image:      "dcgm-exporter",
					Version:    "4.10.0",
					Annotations: map[string]string{
						"foo": "baz",
					},
				},
			},
			expectedDs: NewDaemonset().
				WithPodAnnotations(map[string]string{
					"foo": "baz",
				}).
				WithContainer(corev1.Container{
					Name:            "dcgm-exporter",
					Image:           "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					},
				}).
				WithRuntimeClassName("nvidia"),
		},
		{
			description: "transform dcgm exporter with custom kubelet root",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithHostPathVolume("pod-gpu-resources", "/var/lib/kubelet/pod-resources", nil),
			cpSpec: &gpuv1.ClusterPolicySpec{
				HostPaths: gpuv1.HostPathsSpec{
					KubeletRootDir: "/custom-kubelet",
				},
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "dcgm-exporter",
					Version:         "4.10.0",
					ImagePullPolicy: "IfNotPresent",
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
				},
			}).WithRuntimeClassName("nvidia").
				WithHostPathVolume("pod-gpu-resources", "/custom-kubelet/pod-resources", nil),
		},
		{
			description: "transform dcgm exporter with pod metadata enrichment fully configured",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:             "nvcr.io/nvidia/cloud-native",
					Image:                  "dcgm-exporter",
					Version:                "4.10.0",
					ImagePullPolicy:        "IfNotPresent",
					ImagePullSecrets:       []string{"pull-secret"},
					Args:                   []string{"--fail-on-init-error=false"},
					EnablePodLabels:        newBoolPtr(true),
					EnablePodUID:           newBoolPtr(true),
					PodLabelAllowlistRegex: []string{"^app$", `^kueue\.x-k8s\.io/.*$`},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--fail-on-init-error=false"},
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"},
					{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID", Value: "true"},
					{Name: "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX", Value: `^app$,^kueue\.x-k8s\.io/.*$`},
				},
			}).WithContainer(corev1.Container{Name: "dummy"}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia").
				WithAutomountServiceAccountToken(true),
		},
		{
			description: "transform dcgm exporter with custom metrics configmap env",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "dcgm-exporter",
					Version:         "4.10.0",
					ImagePullPolicy: "IfNotPresent",
					Env: []gpuv1.EnvVar{
						{Name: "DCGM_EXPORTER_CONFIGMAP_DATA", Value: "gpu-operator:exporter-metrics-config-map"},
					},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "DCGM_EXPORTER_CONFIGMAP_DATA", Value: "gpu-operator:exporter-metrics-config-map"},
				},
			}).WithRuntimeClassName("nvidia").
				WithAutomountServiceAccountToken(true),
		},
		{
			description: "transform dcgm exporter with custom metrics config",
			ds:          NewDaemonset().WithContainer(corev1.Container{Name: "dcgm-exporter"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "dcgm-exporter",
					Version:         "4.10.0",
					ImagePullPolicy: "IfNotPresent",
					MetricsConfig:   &gpuv1.DCGMExporterMetricsConfig{Name: "custom-dcgm-exporter-metrics"},
				},
				DCGM: gpuv1.DCGMSpec{Enabled: newBoolPtr(true)},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "metrics-config",
					ReadOnly:  true,
					MountPath: "/etc/dcgm-exporter/operator/metrics",
				}},
			}).WithRuntimeClassName("nvidia").WithVolume(corev1.Volume{
				Name: "metrics-config",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "custom-dcgm-exporter-metrics"},
						Items:                []corev1.KeyToPath{{Key: "dcgm-metrics.csv", Path: "dcgm-metrics.csv"}},
					},
				},
			}),
		},
		{
			description: "transform dcgm exporter with configmap data env set to none",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "dcgm-exporter",
					Version:         "4.10.0",
					ImagePullPolicy: "IfNotPresent",
					Env: []gpuv1.EnvVar{
						{Name: "DCGM_EXPORTER_CONFIGMAP_DATA", Value: "none"},
					},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "DCGM_EXPORTER_CONFIGMAP_DATA", Value: "none"},
				},
			}).WithRuntimeClassName("nvidia"),
		},
		{
			description: "transform dcgm exporter with pod labels enabled via raw env",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm-exporter"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "dcgm-exporter",
					Version:         "4.10.0",
					ImagePullPolicy: "IfNotPresent",
					Env: []gpuv1.EnvVar{
						{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"},
					},
				},
				DCGM: gpuv1.DCGMSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm-exporter",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm-exporter:4.10.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "nvidia-dcgm:5555"},
					{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"},
				},
			}).WithRuntimeClassName("nvidia").
				WithAutomountServiceAccountToken(true),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			input := tc.ds.DeepCopy()
			controller := ClusterPolicyController{
				runtime:   gpuv1.Containerd,
				logger:    ctrl.Log.WithName("test"),
				openshift: tc.openshiftVersion,
			}
			require.NoError(t, TransformDCGMExporter(tc.ds.DaemonSet, tc.cpSpec, controller))

			// Check the YAML separately so the Pod fixture can focus on mounts and other settings.
			actual := tc.ds.DeepCopy()
			annotations := actual.Spec.Template.Annotations
			var config struct {
				Version int
				Metrics []struct {
					Every string
				}
			}
			require.NoError(t, yaml.Unmarshal([]byte(annotations[dcgmexporter.ConfigAnnotation]), &config))
			assert.Equal(t, 2, config.Version)
			require.Len(t, config.Metrics, 1)
			assert.Equal(t, "30s", config.Metrics[0].Every)

			delete(annotations, dcgmexporter.ConfigAnnotation)
			if len(annotations) == 0 {
				actual.Spec.Template.Annotations = nil
			}
			expected := expectedExporterPodWiring(tc.expectedDs.DaemonSet, input, tc.cpSpec)
			require.Equal(t, expected, actual)
		})
	}
}

// expectedExporterPodWiring adds the v2 mounts and probes the older fixtures did not define.
func expectedExporterPodWiring(expected, input *appsv1.DaemonSet, spec *gpuv1.ClusterPolicySpec) *appsv1.DaemonSet {
	expected = expected.DeepCopy()
	container := &expected.Spec.Template.Spec.Containers[0]
	inputContainer := input.Spec.Template.Spec.Containers[0]

	// Remove legacy generated env expectations that are no longer emitted. Keep
	// settings explicitly supplied in the source DaemonSet or ClusterPolicy.
	userEnv := make(map[string]struct{}, len(inputContainer.Env)+len(spec.DCGMExporter.Env))
	for _, env := range inputContainer.Env {
		userEnv[env.Name] = struct{}{}
	}
	for _, env := range spec.DCGMExporter.Env {
		userEnv[env.Name] = struct{}{}
	}
	generatedEnv := map[string]struct{}{
		"DCGM_REMOTE_HOSTENGINE_INFO":                        {},
		"DCGM_HPC_JOB_MAPPING_DIR":                           {},
		DCGMExporterPodLabelsEnvName:                         {},
		DCGMExporterPodUIDEnvName:                            {},
		"DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX": {},
	}
	filteredEnv := container.Env[:0]
	for _, env := range container.Env {
		if _, generated := generatedEnv[env.Name]; generated {
			if _, explicitlySet := userEnv[env.Name]; !explicitlySet {
				continue
			}
		}
		filteredEnv = append(filteredEnv, env)
	}
	container.Env = filteredEnv
	container.Env = append(container.Env, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: dcgmexporter.ConfigFilePath})
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name:      dcgmexporter.ConfigVolumeName,
		ReadOnly:  true,
		MountPath: dcgmexporter.ConfigFileDirectory,
	})

	expected.Spec.Template.Spec.Volumes = append(expected.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: dcgmexporter.ConfigVolumeName,
		VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
			Items: []corev1.DownwardAPIVolumeFile{{
				Path: dcgmexporter.ConfigFileName,
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.annotations['" + dcgmexporter.ConfigAnnotation + "']",
				},
			}},
		}},
	})
	// The health probes use the named port on the Pod, or node loopback with host networking.
	host := ""
	if expected.Spec.Template.Spec.HostNetwork {
		host = "127.0.0.1"
	}
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString("health"), Host: host},
		}}
	}
	container.Ports = []corev1.ContainerPort{
		{Name: "metrics", ContainerPort: 9400},
		{Name: "health", ContainerPort: 9401},
	}
	container.StartupProbe = probe("/healthz")
	container.StartupProbe.PeriodSeconds = 5
	container.StartupProbe.FailureThreshold = 60
	container.LivenessProbe = probe("/healthz")
	container.LivenessProbe.PeriodSeconds = 5
	container.ReadinessProbe = probe("/readyz")

	return expected
}

// TestTransformDCGMExporter410Config checks the config file, mounts, and health checks for a 4.10
// exporter.
func TestTransformDCGMExporter410Config(t *testing.T) {
	container := corev1.Container{
		Name: "dcgm-exporter",
		Env:  []corev1.EnvVar{{Name: "CUSTOM_SETTING", Value: "kept"}},
		Args: []string{"--fail-on-init-error=false"},
		Ports: []corev1.ContainerPort{
			{Name: "metrics", ContainerPort: 9400},
			{Name: dcgmexporter.HealthPortName, ContainerPort: 1},
		},
		StartupProbe:   &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(9400)}}},
		LivenessProbe:  &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(9400)}}},
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromInt32(9400)}}},
	}
	ds := NewDaemonset().WithContainer(container).WithHostPathVolume("pod-gpu-resources", "/var/lib/kubelet/pod-resources", nil)
	spec := &gpuv1.ClusterPolicySpec{
		DCGM: gpuv1.DCGMSpec{Enabled: newBoolPtr(true)},
		DCGMExporter: gpuv1.DCGMExporterSpec{
			Repository:             "nvcr.io/nvidia/k8s",
			Image:                  "dcgm-exporter",
			Version:                "4.10.0",
			MetricsConfig:          &gpuv1.DCGMExporterMetricsConfig{Name: "nvidia-dcgm-exporter-config"},
			HostNetwork:            newBoolPtr(false),
			EnablePodLabels:        newBoolPtr(true),
			EnablePodUID:           newBoolPtr(true),
			PodLabelAllowlistRegex: []string{"^app$"},
			HPCJobMapping: &gpuv1.DCGMExporterHPCJobMappingConfig{
				Enabled:   newBoolPtr(true),
				Directory: "/run/nvidia/dcgm-job-mapping",
			},
			Env: []gpuv1.EnvVar{{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"}},
		},
	}

	err := TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
	require.NoError(t, err)

	main := &ds.Spec.Template.Spec.Containers[0]
	require.Equal(t, []string{"--fail-on-init-error=false"}, main.Args)
	assert.Equal(t, "kept", getContainerEnv(main, "CUSTOM_SETTING"))
	assert.Equal(t, dcgmexporter.ConfigFilePath, getContainerEnv(main, dcgmexporter.ConfigFileEnvName))
	assert.True(t, ds.Spec.Template.Spec.AutomountServiceAccountToken != nil && *ds.Spec.Template.Spec.AutomountServiceAccountToken)
	assert.True(t, ds.Spec.Template.Spec.HostNetwork)
	assert.Equal(t, corev1.DNSClusterFirstWithHostNet, ds.Spec.Template.Spec.DNSPolicy)
	assert.Equal(t, int32(9400), main.Ports[0].ContainerPort)
	assert.Equal(t, dcgmexporter.HealthPort, main.Ports[1].ContainerPort)
	for _, probe := range []*corev1.Probe{main.StartupProbe, main.LivenessProbe, main.ReadinessProbe} {
		require.NotNil(t, probe.HTTPGet)
		assert.Equal(t, "127.0.0.1", probe.HTTPGet.Host)
		assert.Equal(t, dcgmexporter.HealthPortName, probe.HTTPGet.Port.String())
	}
	assert.Equal(t, "/healthz", main.StartupProbe.HTTPGet.Path)
	assert.Equal(t, "/readyz", main.ReadinessProbe.HTTPGet.Path)

	configVolume := findVolume(t, ds.Spec.Template.Spec.Volumes, dcgmexporter.ConfigVolumeName)
	require.NotNil(t, configVolume.DownwardAPI)
	require.Len(t, configVolume.DownwardAPI.Items, 1)
	assert.Equal(t, dcgmexporter.ConfigFileName, configVolume.DownwardAPI.Items[0].Path)
	require.NotNil(t, configVolume.DownwardAPI.Items[0].FieldRef)
	assert.Equal(t, "metadata.annotations['"+dcgmexporter.ConfigAnnotation+"']", configVolume.DownwardAPI.Items[0].FieldRef.FieldPath)
	assert.Contains(t, main.VolumeMounts, corev1.VolumeMount{Name: dcgmexporter.ConfigVolumeName, ReadOnly: true, MountPath: dcgmexporter.ConfigFileDirectory})
	csvMount := findVolumeMount(t, main.VolumeMounts, "metrics-config")
	assert.Equal(t, filepath.Dir(dcgmexporter.CustomMetricsFilePath), csvMount.MountPath)
	assert.Empty(t, csvMount.SubPath)
	metricsConfigVolume := findVolume(t, ds.Spec.Template.Spec.Volumes, "metrics-config")
	require.NotNil(t, metricsConfigVolume.ConfigMap)
	assert.Equal(t, "nvidia-dcgm-exporter-config", metricsConfigVolume.ConfigMap.Name)
	assert.Equal(t, "/run/nvidia/dcgm-job-mapping", findVolumeMount(t, main.VolumeMounts, "hpc-job-mapping").MountPath)

	configBytes := []byte(ds.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation])
	assert.NotContains(t, ds.Spec.Template.Annotations, "nvidia.com/dcgm-exporter-config-hash")

	var rendered map[string]any
	require.NoError(t, yaml.Unmarshal(configBytes, &rendered))
	assert.Equal(t, "127.0.0.1:9401", rendered["server"].(map[string]any)["listen_health"])
	sources := rendered["sources"].(map[string]any)
	assert.Equal(t, "nvidia-dcgm:5555", sources["dcgm"].(map[string]any)["hostengine"])
	assert.Equal(t, map[string]any{"mapping_dir": "/run/nvidia/dcgm-job-mapping"}, sources["hpc_jobs"])
	kubernetes := sources["kubernetes"].(map[string]any)
	assert.Equal(t, true, kubernetes["pod_uid"])
	assert.Equal(t, map[string]any{"enabled": true, "allow": []any{"^app$"}}, kubernetes["pod_labels"])

	for _, env := range main.Env {
		assert.NotContains(t, env.Name, "KUBERNETES_ENABLE_POD")
		assert.NotEqual(t, "DCGM_HPC_JOB_MAPPING_DIR", env.Name)
	}
}

// TestTransformDCGMExporter410RejectsUnsafeOverrides checks that user settings cannot replace the
// managed config file or break the metrics Service.
func TestTransformDCGMExporter410RejectsUnsafeOverrides(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		env  []gpuv1.EnvVar
		want string
	}{
		{name: "config file flag", args: []string{"--config-file", "/tmp/custom.yaml"}, want: "selects a separate config file"},
		{name: "empty config file env", env: []gpuv1.EnvVar{{Name: dcgmexporter.ConfigFileEnvName}}, want: "DCGM_EXPORTER_CONFIG_FILE"},
		{name: "listener breaks service", args: []string{"--address", "127.0.0.1:9400"}, want: "conflicts with the Operator Service"},
		{name: "old custom CSV path", env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/dcgm-metrics.csv"}}, want: "former custom metrics path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ds := NewDaemonset().WithContainer(corev1.Container{Name: "dcgm-exporter"})
			spec := &gpuv1.ClusterPolicySpec{DCGMExporter: gpuv1.DCGMExporterSpec{
				Repository: "nvcr.io/nvidia/k8s",
				Image:      "dcgm-exporter",
				Version:    "4.10.0",
				Env:        test.env,
				Args:       test.args,
			}}
			err := TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
			require.ErrorContains(t, err, test.want)
		})
	}

	t.Run("no overrides accepted", func(t *testing.T) {
		ds := NewDaemonset().WithContainer(corev1.Container{Name: "dcgm-exporter"})
		spec := &gpuv1.ClusterPolicySpec{DCGMExporter: gpuv1.DCGMExporterSpec{
			Repository: "nvcr.io/nvidia/k8s",
			Image:      "dcgm-exporter",
			Version:    "4.10.0",
		}}
		require.NoError(t, TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")}))
	})
}

// TestTransformDCGMExporter410PassesKubernetesExpandedAddressToExporter checks that the Operator
// leaves address expansion to Kubernetes.
func TestTransformDCGMExporter410PassesKubernetesExpandedAddressToExporter(t *testing.T) {
	ds := NewDaemonset().WithContainer(corev1.Container{Name: "dcgm-exporter"})
	spec := &gpuv1.ClusterPolicySpec{DCGMExporter: gpuv1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s",
		Image:      "dcgm-exporter",
		Version:    "4.10.0",
		Args:       []string{"--address=$(EXPORTER_LISTEN_ADDRESS)"},
	}}

	require.NoError(t, TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")}))
	assert.Equal(t, []string{"--address=$(EXPORTER_LISTEN_ADDRESS)"}, ds.Spec.Template.Spec.Containers[0].Args)
}

// TestTransformDCGMExporter410RejectsReservedOrOversizedAnnotations checks that invalid
// annotations are rejected before the config file is mounted.
func TestTransformDCGMExporter410RejectsReservedOrOversizedAnnotations(t *testing.T) {
	for _, test := range []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{name: "reserved config key", annotations: map[string]string{dcgmexporter.ConfigAnnotation: "user-value"}, want: "reserved"},
		{
			name: "annotation size limit",
			annotations: map[string]string{
				"user.example/config": strings.Repeat("x", 300*1024),
			},
			want: "reduce exporter settings or other Pod annotations",
		},
		{name: "invalid annotation key", annotations: map[string]string{"invalid key": "value"}, want: "invalid key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ds := NewDaemonset().WithContainer(corev1.Container{Name: "dcgm-exporter"})
			spec := &gpuv1.ClusterPolicySpec{DCGMExporter: gpuv1.DCGMExporterSpec{
				Repository:  "nvcr.io/nvidia/k8s",
				Image:       "dcgm-exporter",
				Version:     "4.10.0",
				Annotations: test.annotations,
			}}
			err := TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
			require.ErrorContains(t, err, test.want)
			assert.NotContains(t, err.Error(), "version: 2")
		})
	}
}

// TestPreProcessDCGMExporterDaemonSetGlobalAnnotations checks the annotation limits and
// precedence after all Pod settings are applied.
func TestPreProcessDCGMExporterDaemonSetGlobalAnnotations(t *testing.T) {
	for _, tc := range []struct {
		name             string
		global, exporter map[string]string
		wantError        string
	}{
		{
			name:      "global reserved key",
			global:    map[string]string{dcgmexporter.ConfigAnnotation: "other"},
			wantError: "reserved",
		},
		{
			name:      "combined size exceeds limit",
			global:    map[string]string{"example.com/global": strings.Repeat("x", 140*1024)},
			exporter:  map[string]string{"example.com/local": strings.Repeat("x", 120*1024)},
			wantError: "annotation limit",
		},
		{
			name:     "global overrides local",
			global:   map[string]string{"example.com/owner": "global"},
			exporter: map[string]string{"example.com/owner": "local"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := NewDaemonset().WithName("nvidia-dcgm-exporter").WithContainer(corev1.Container{Name: "dcgm-exporter"})
			policy := &gpuv1.ClusterPolicy{}
			policy.Spec.Daemonsets.Annotations = tc.global
			policy.Spec.DCGMExporter = gpuv1.DCGMExporterSpec{
				Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.10.0",
				Annotations: tc.exporter,
			}
			err := preProcessDaemonSet(ds.DaemonSet, ClusterPolicyController{singleton: policy, runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "global", ds.Spec.Template.Annotations["example.com/owner"])
			assert.NotEmpty(t, ds.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation])
		})
	}
}

// findVolume locates a named volume so tests can check its source.
func findVolume(t *testing.T, volumes []corev1.Volume, name string) *corev1.Volume {
	t.Helper()
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	t.Fatalf("volume %q not found", name)
	return nil
}

// findVolumeMount locates a named mount so tests can check its path and permissions.
func findVolumeMount(t *testing.T, mounts []corev1.VolumeMount, name string) corev1.VolumeMount {
	t.Helper()
	for _, mount := range mounts {
		if mount.Name == name {
			return mount
		}
	}
	t.Fatalf("volume mount %q not found", name)
	return corev1.VolumeMount{}
}

func TestTransformDCGM(t *testing.T) {
	limits := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	}
	requests := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("50m"),
		corev1.ResourceMemory: resource.MustParse("64Mi"),
	}

	testCases := []struct {
		description       string
		daemonset         Daemonset
		clusterPolicySpec *gpuv1.ClusterPolicySpec
		expectedDaemonset Daemonset
	}{
		{
			description: "transform dcgm fully configured",
			daemonset: NewDaemonset().
				WithContainer(corev1.Container{Name: "dcgm"}).
				WithContainer(corev1.Container{Name: "sidecar"}),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				DCGM: gpuv1.DCGMSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "dcgm",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Resources:        &gpuv1.ResourceRequirements{Limits: limits, Requests: requests},
					Args:             []string{"--foo"},
					Env:              []gpuv1.EnvVar{{Name: "FOO", Value: "bar"}},
				},
			},
			expectedDaemonset: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "dcgm",
					Image:           "nvcr.io/nvidia/cloud-native/dcgm:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Args:            []string{"--foo"},
					Env:             []corev1.EnvVar{{Name: "FOO", Value: "bar"}},
					Resources:       corev1.ResourceRequirements{Limits: limits, Requests: requests},
				}).
				WithContainer(corev1.Container{
					Name:      "sidecar",
					Resources: corev1.ResourceRequirements{Limits: limits, Requests: requests},
				}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia"),
		},
		{
			description: "transform dcgm sets runtime class only when spec empty",
			daemonset:   NewDaemonset().WithContainer(corev1.Container{Name: "dcgm"}),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				Operator: gpuv1.OperatorSpec{RuntimeClass: "nvidia"},
				DCGM:     gpuv1.DCGMSpec{Repository: "nvcr.io/nvidia/cloud-native", Image: "dcgm", Version: "v1.0.0"},
			},
			expectedDaemonset: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "dcgm",
					Image:           "nvcr.io/nvidia/cloud-native/dcgm:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
				}).
				WithRuntimeClassName("nvidia"),
		},
		{
			description: "dcgm enabled does not set remote engine env",
			daemonset:   NewDaemonset().WithContainer(corev1.Container{Name: "dcgm"}),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				DCGM: gpuv1.DCGMSpec{Enabled: new(true), Repository: "nvcr.io/nvidia/cloud-native", Image: "dcgm", Version: "v1.0.0"},
			},
			expectedDaemonset: NewDaemonset().WithContainer(corev1.Container{
				Name:            "dcgm",
				Image:           "nvcr.io/nvidia/cloud-native/dcgm:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
			}).WithRuntimeClassName("nvidia"),
		},
		{
			description: "dcgm disabled with localhost env does not change hostNetwork",
			daemonset: NewDaemonset().WithContainer(corev1.Container{
				Name: "dcgm",
				Env:  []corev1.EnvVar{{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"}},
			}),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				DCGM: gpuv1.DCGMSpec{Enabled: new(false), Repository: "nvcr.io/nvidia/cloud-native", Image: "dcgm", Version: "v1.0.0"},
			},
			expectedDaemonset: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "dcgm",
					Image:           "nvcr.io/nvidia/cloud-native/dcgm:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env:             []corev1.EnvVar{{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"}},
				}).
				WithRuntimeClassName("nvidia"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformDCGM(tc.daemonset.DaemonSet, tc.clusterPolicySpec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDaemonset.DaemonSet, tc.daemonset.DaemonSet)
		})
	}
}

func TestTransformMigManager(t *testing.T) {
	testCases := []struct {
		description string
		ds          Daemonset
		cpSpec      *gpuv1.ClusterPolicySpec
		expectedDs  Daemonset
	}{
		{
			description: "transform mig manager",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "mig-manager"}).WithVolume(corev1.Volume{
				Name:         "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}},
			}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				MIGManager: gpuv1.MIGManagerSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "mig-manager",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Args:             []string{"--test-flag"},
					Env: []gpuv1.EnvVar{
						{Name: "foo", Value: "bar"},
					},
				},
				Toolkit: gpuv1.ToolkitSpec{
					Enabled:    newBoolPtr(true),
					InstallDir: "/path/to/install",
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "mig-manager",
				Image:           "nvcr.io/nvidia/cloud-native/mig-manager:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"--test-flag"},
				Env: []corev1.EnvVar{
					{Name: "DEFAULT_CONFIG_FILE", Value: "/mig-parted-config/config-default.yaml"},
					{Name: CDIEnabledEnvName, Value: "true"},
					{Name: NvidiaCDIHookPathEnvName, Value: "/path/to/install/toolkit/nvidia-cdi-hook"},
					{Name: "foo", Value: "bar"},
				},
			}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia").WithVolume(corev1.Volume{
				Name: "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: MigPartedDefaultConfigMapName},
					Items:                []corev1.KeyToPath{{Key: "config.yaml", Path: "config-default.yaml"}},
				}},
			}),
		},
		{
			description: "mig manager with custom config",
			ds: NewDaemonset().WithContainer(corev1.Container{
				Name: "mig-manager",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "mig-parted-config", MountPath: "/mig-parted-config", ReadOnly: true},
				},
			}).WithVolume(corev1.Volume{
				Name:         "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}},
			}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				MIGManager: gpuv1.MIGManagerSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "mig-manager",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Config:           &gpuv1.MIGPartedConfigSpec{Name: "custom-mig-config"},
				},
				Toolkit: gpuv1.ToolkitSpec{
					Enabled:    newBoolPtr(true),
					InstallDir: "/path/to/install",
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "mig-manager",
				Image:           "nvcr.io/nvidia/cloud-native/mig-manager:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "CONFIG_FILE", Value: "/mig-parted-config/config.yaml"},
					{Name: CDIEnabledEnvName, Value: "true"},
					{Name: NvidiaCDIHookPathEnvName, Value: "/path/to/install/toolkit/nvidia-cdi-hook"},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "mig-parted-config", MountPath: "/mig-parted-config", ReadOnly: true},
				},
			}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia").WithVolume(corev1.Volume{
				Name: "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "custom-mig-config"},
				}},
			}),
		},
		{
			description: "mig manager without config (nil)",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "mig-manager"}).WithVolume(corev1.Volume{
				Name:         "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}},
			}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				MIGManager: gpuv1.MIGManagerSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "mig-manager",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Config:           nil,
				},
				Toolkit: gpuv1.ToolkitSpec{
					Enabled:    newBoolPtr(true),
					InstallDir: "/path/to/install",
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "mig-manager",
				Image:           "nvcr.io/nvidia/cloud-native/mig-manager:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DEFAULT_CONFIG_FILE", Value: "/mig-parted-config/config-default.yaml"},
					{Name: CDIEnabledEnvName, Value: "true"},
					{Name: NvidiaCDIHookPathEnvName, Value: "/path/to/install/toolkit/nvidia-cdi-hook"},
				},
			}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia").WithVolume(corev1.Volume{
				Name: "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: MigPartedDefaultConfigMapName},
					Items:                []corev1.KeyToPath{{Key: "config.yaml", Path: "config-default.yaml"}},
				}},
			}),
		},
		{
			description: "mig manager with empty config name",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "mig-manager"}).WithVolume(corev1.Volume{
				Name:         "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}},
			}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				MIGManager: gpuv1.MIGManagerSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "mig-manager",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Config:           &gpuv1.MIGPartedConfigSpec{Name: ""},
				},
				Toolkit: gpuv1.ToolkitSpec{
					Enabled:    newBoolPtr(true),
					InstallDir: "/path/to/install",
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "mig-manager",
				Image:           "nvcr.io/nvidia/cloud-native/mig-manager:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DEFAULT_CONFIG_FILE", Value: "/mig-parted-config/config-default.yaml"},
					{Name: CDIEnabledEnvName, Value: "true"},
					{Name: NvidiaCDIHookPathEnvName, Value: "/path/to/install/toolkit/nvidia-cdi-hook"},
				},
			}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia").WithVolume(corev1.Volume{
				Name: "mig-parted-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: MigPartedDefaultConfigMapName},
					Items:                []corev1.KeyToPath{{Key: "config.yaml", Path: "config-default.yaml"}},
				}},
			}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformMIGManager(tc.ds.DaemonSet, tc.cpSpec, ClusterPolicyController{
				runtime: gpuv1.Containerd,
				logger:  ctrl.Log.WithName("test"),
			})
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformVFIOManager(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
	secret := "pull-secret"
	mockEnv := []gpuv1.EnvVar{{Name: "foo", Value: "bar"}}
	mockEnvCore := []corev1.EnvVar{{Name: "foo", Value: "bar"}}

	testCases := []struct {
		description       string
		daemonset         Daemonset
		clusterPolicySpec *gpuv1.ClusterPolicySpec
		expectedDaemonset Daemonset
	}{
		{
			description: "transform vfio manager",
			daemonset: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-vfio-manager"}).
				WithContainer(corev1.Container{Name: "sidecar"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				VFIOManager: gpuv1.VFIOManagerSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "vfio-pci-manager",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{secret},
					Resources:        &gpuv1.ResourceRequirements{Limits: resources.Limits, Requests: resources.Requests},
					Args:             []string{"--test-flag"},
					Env:              mockEnv,
					DriverManager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						Version:         "v1.0.0",
						ImagePullPolicy: "IfNotPresent",
						Env:             mockEnv,
					},
				},
			},
			expectedDaemonset: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "nvidia-vfio-manager",
					Image:           "nvcr.io/nvidia/cloud-native/vfio-pci-manager:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Args:            []string{"--test-flag"},
					Env:             mockEnvCore,
					Resources:       resources,
				}).
				WithContainer(corev1.Container{
					Name:      "sidecar",
					Resources: resources,
				}).
				WithInitContainer(corev1.Container{
					Name:            "k8s-driver-manager",
					Image:           "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env:             mockEnvCore,
					Resources:       resources,
				}).
				WithPullSecret(secret),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformVFIOManager(tc.daemonset.DaemonSet, tc.clusterPolicySpec, ClusterPolicyController{logger: ctrl.Log.WithName("test")})
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDaemonset, tc.daemonset)
		})
	}
}

func TestTransformCCManager(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
	secret := "pull-secret"
	mockEnv := []gpuv1.EnvVar{{Name: "foo", Value: "bar"}}
	defaultMode := "devtools"

	testCases := []struct {
		description       string
		daemonset         Daemonset
		clusterPolicySpec *gpuv1.ClusterPolicySpec
		expectedDaemonset Daemonset
	}{
		{
			description: "transform cc manager",
			daemonset: NewDaemonset().
				WithContainer(corev1.Container{Name: "nvidia-cc-manager"}).
				WithContainer(corev1.Container{Name: "sidecar"}),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				CCManager: gpuv1.CCManagerSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "k8s-cc-manager",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{secret},
					Resources:        &gpuv1.ResourceRequirements{Limits: resources.Limits, Requests: resources.Requests},
					Args:             []string{"--test-flag"},
					DefaultMode:      defaultMode,
					Env:              mockEnv,
				},
			},
			expectedDaemonset: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "nvidia-cc-manager",
					Image:           "nvcr.io/nvidia/cloud-native/k8s-cc-manager:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Args:            []string{"--test-flag"},
					Env: []corev1.EnvVar{
						{Name: "DEFAULT_CC_MODE", Value: defaultMode},
						{Name: "foo", Value: "bar"},
					},
					Resources: resources,
				}).
				WithContainer(corev1.Container{
					Name:      "sidecar",
					Resources: resources,
				}).
				WithPullSecret(secret),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformCCManager(tc.daemonset.DaemonSet, tc.clusterPolicySpec, ClusterPolicyController{logger: ctrl.Log.WithName("test")})
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDaemonset, tc.daemonset)
		})
	}
}

func TestTransformVGPUDeviceManager(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
	validatorSecret := "validator-pull-secret"
	deviceManagerSecret := "device-manager-pull-secret"
	mockEnv := []gpuv1.EnvVar{{Name: "foo", Value: "bar"}}

	testCases := []struct {
		description       string
		daemonset         Daemonset
		clusterPolicySpec *gpuv1.ClusterPolicySpec
		expectedDaemonset Daemonset
	}{
		{
			description: "transform vgpu device manager",
			daemonset: NewDaemonset().
				WithInitContainer(corev1.Container{
					Name: "vgpu-manager-validation",
					Env: []corev1.EnvVar{
						{Name: "WITH_WAIT", Value: "true"},
						{Name: "COMPONENT", Value: "vgpu-manager"},
						{
							Name: "NODE_NAME",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
							},
						},
					},
				}).
				WithContainer(corev1.Container{Name: "nvidia-vgpu-device-manager"}).
				WithContainer(corev1.Container{Name: "sidecar"}),
			clusterPolicySpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{validatorSecret},
					Resources:        &gpuv1.ResourceRequirements{Limits: resources.Limits, Requests: resources.Requests},
					VGPUManager: gpuv1.VGPUManagerValidatorSpec{
						Env: []gpuv1.EnvVar{
							{Name: "foo", Value: "bar"},
						},
					},
				},
				VGPUDeviceManager: gpuv1.VGPUDeviceManagerSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "vgpu-device-manager",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{deviceManagerSecret},
					Resources:        &gpuv1.ResourceRequirements{Limits: resources.Limits, Requests: resources.Requests},
					Args:             []string{"--test-flag"},
					Env:              mockEnv,
					Config: &gpuv1.VGPUDevicesConfigSpec{
						Name:    "custom-vgpu-config",
						Default: "perf",
					},
				},
			},
			expectedDaemonset: NewDaemonset().
				WithInitContainer(corev1.Container{
					Name:            "vgpu-manager-validation",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: "WITH_WAIT", Value: "true"},
						{Name: "COMPONENT", Value: "vgpu-manager"},
						{
							Name: "NODE_NAME",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
							},
						},
						{Name: "DEFAULT_GPU_WORKLOAD_CONFIG", Value: "container"},
						{Name: "foo", Value: "bar"},
					},
					Resources: resources,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithContainer(corev1.Container{
					Name:            "nvidia-vgpu-device-manager",
					Image:           "nvcr.io/nvidia/cloud-native/vgpu-device-manager:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Args:            []string{"--test-flag"},
					Env: []corev1.EnvVar{
						{Name: "foo", Value: "bar"},
						{Name: "DEFAULT_VGPU_CONFIG", Value: "perf"},
					},
					Resources: resources,
				}).
				WithContainer(corev1.Container{
					Name:      "sidecar",
					Resources: resources,
				}).
				WithPullSecret(validatorSecret).
				WithPullSecret(deviceManagerSecret),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformVGPUDeviceManager(tc.daemonset.DaemonSet, tc.clusterPolicySpec, ClusterPolicyController{logger: ctrl.Log.WithName("test")})
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDaemonset, tc.daemonset)
		})
	}
}

func TestTransformValidationInitContainer(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
	}

	testCases := []struct {
		description string
		ds          Daemonset
		cpSpec      *gpuv1.ClusterPolicySpec
		expectedDs  Daemonset
	}{
		{
			description: "transform both driver and toolkit validation initContainers",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "driver-validation"}).
				WithInitContainer(corev1.Container{Name: "toolkit-validation"}).
				WithInitContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Resources: &gpuv1.ResourceRequirements{
						Limits:   resources.Limits,
						Requests: resources.Requests,
					},
					Driver: gpuv1.DriverValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
					Toolkit: gpuv1.ToolkitValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			expectedDs: NewDaemonset().WithInitContainer(corev1.Container{
				Name:            "driver-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env:             []corev1.EnvVar{{Name: "foo", Value: "bar"}},
				Resources:       resources,
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}).WithInitContainer(corev1.Container{
				Name:            "toolkit-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env:             []corev1.EnvVar{{Name: "foo", Value: "bar"}},
				Resources:       resources,
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}).WithInitContainer(corev1.Container{Name: "dummy"}).WithPullSecret("pull-secret"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := transformValidationInitContainer(tc.ds.DaemonSet, tc.cpSpec)
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func newBoolPtr(b bool) *bool {
	boolPtr := new(bool)
	*boolPtr = b
	return boolPtr
}

func TestTransformConfigManagerInitContainerWithResources(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
	}
	ds := NewDaemonset().
		WithInitContainer(corev1.Container{Name: "config-manager-init"}).
		WithInitContainer(corev1.Container{Name: "dummy"})
	cpSpec := &gpuv1.ClusterPolicySpec{
		DevicePlugin: gpuv1.DevicePluginSpec{
			Repository:      "nvcr.io/nvidia",
			Image:           "k8s-device-plugin",
			Version:         "v1.0.0",
			ImagePullPolicy: "IfNotPresent",
			Resources: &gpuv1.ResourceRequirements{
				Limits:   resources.Limits,
				Requests: resources.Requests,
			},
			Config: &gpuv1.DevicePluginConfig{
				Name:    "plugin-config",
				Default: "default",
			},
		},
	}
	expectedDs := NewDaemonset().
		WithInitContainer(corev1.Container{
			Name:            "config-manager-init",
			Image:           "nvcr.io/nvidia/k8s-device-plugin:v1.0.0",
			ImagePullPolicy: corev1.PullIfNotPresent,
			Resources:       resources,
			Env: []corev1.EnvVar{
				{Name: "DEFAULT_CONFIG", Value: "default"},
				{Name: "FALLBACK_STRATEGIES", Value: "empty"},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "config", MountPath: "/config"},
				{Name: "plugin-config", MountPath: "/available-configs"},
			},
		}).
		WithInitContainer(corev1.Container{Name: "dummy"})

	err := transformConfigManagerInitContainer(ds.DaemonSet, cpSpec)
	require.NoError(t, err)
	require.EqualValues(t, expectedDs, ds)
}

func TestHandleDevicePluginConfigWithGPUFeatureDiscoveryResources(t *testing.T) {
	gfdResources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
	}
	devicePluginResources := &gpuv1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	testCases := []struct {
		name                  string
		devicePluginResources *gpuv1.ResourceRequirements
	}{
		{
			name: "only GPU Feature Discovery resources configured",
		},
		{
			name:                  "both component resources configured",
			devicePluginResources: devicePluginResources,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ds := NewDaemonset().
				WithContainer(corev1.Container{Name: "gpu-feature-discovery"}).
				WithInitContainer(corev1.Container{Name: "config-manager-init"})
			cpSpec := &gpuv1.ClusterPolicySpec{
				GPUFeatureDiscovery: gpuv1.GPUFeatureDiscoverySpec{
					Resources: &gpuv1.ResourceRequirements{
						Limits:   gfdResources.Limits,
						Requests: gfdResources.Requests,
					},
				},
				DevicePlugin: gpuv1.DevicePluginSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "k8s-device-plugin",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
					Resources:       tc.devicePluginResources,
					Config: &gpuv1.DevicePluginConfig{
						Name:    "plugin-config",
						Default: "default",
					},
				},
			}

			err := handleDevicePluginConfig(ds.DaemonSet, cpSpec)
			require.NoError(t, err)

			initContainer := findContainerByName(ds.Spec.Template.Spec.InitContainers, "config-manager-init")
			require.NotNil(t, initContainer)
			require.EqualValues(t, gfdResources, initContainer.Resources)
		})
	}
}

func TestTransformDriverManagerInitContainer(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
	}

	testCases := []struct {
		description string
		ds          Daemonset
		cpSpec      *gpuv1.ClusterPolicySpec
		expectedDs  Daemonset
	}{
		{
			description: "transform k8s-driver-manager initContainer",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}).
				WithInitContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Manager: gpuv1.DriverManagerSpec{
						Repository:       "nvcr.io/nvidia/cloud-native",
						Image:            "k8s-driver-manager",
						Version:          "v1.0.0",
						ImagePullPolicy:  "IfNotPresent",
						ImagePullSecrets: []string{"pull-secret"},
						Env:              []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
					GPUDirectRDMA: &gpuv1.GPUDirectRDMASpec{
						Enabled:      newBoolPtr(true),
						UseHostMOFED: newBoolPtr(true),
					},
					Resources: &gpuv1.ResourceRequirements{
						Limits:   resources.Limits,
						Requests: resources.Requests,
					},
				},
			},
			expectedDs: NewDaemonset().WithInitContainer(corev1.Container{
				Name:            "k8s-driver-manager",
				Image:           "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: GPUDirectRDMAEnabledEnvName, Value: "true"},
					{Name: UseHostMOFEDEnvName, Value: "true"},
					{Name: "foo", Value: "bar"},
				},
				Resources: resources,
			}).WithInitContainer(corev1.Container{Name: "dummy"}).WithPullSecret("pull-secret"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := transformDriverManagerInitContainer(tc.ds.DaemonSet, &tc.cpSpec.Driver.Manager, tc.cpSpec.Driver.GPUDirectRDMA, tc.cpSpec.Driver.Resources)
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformValidatorShared(t *testing.T) {
	testCases := []struct {
		description string
		ds          Daemonset
		cpSpec      *gpuv1.ClusterPolicySpec
		expectedDs  Daemonset
	}{
		{
			description: "transform validator daemonset's main container",
			ds:          NewDaemonset().WithContainer(corev1.Container{Name: "test-ctr"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
					Resources: &gpuv1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("500m"),
							"memory":           resource.MustParse("200Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("500m"),
							"memory":           resource.MustParse("200Mi"),
						},
					},
					Args: []string{"--test-flag"},
					Env:  []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
				},
			},
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "test-ctr",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("500m"),
						"memory":           resource.MustParse("200Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("500m"),
						"memory":           resource.MustParse("200Mi"),
					},
				},
				Args: []string{"--test-flag"},
				Env:  []corev1.EnvVar{{Name: "foo", Value: "bar"}},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}).WithPullSecret("pull-secret"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformValidatorShared(tc.ds.DaemonSet, tc.cpSpec)
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformValidatorComponent(t *testing.T) {
	testCases := []struct {
		description   string
		pod           Pod
		cpSpec        *gpuv1.ClusterPolicySpec
		component     string
		expectedPod   Pod
		errorExpected bool
	}{
		{
			description: "no validation init container is a no-op",
			pod:         NewPod(),
			cpSpec:      nil,
			component:   "driver",
			expectedPod: NewPod(),
		},
		{
			description: "invalid component",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "invalid-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{},
			},
			component:     "invalid",
			expectedPod:   NewPod(),
			errorExpected: true,
		},
		{
			description: "cuda validation",
			pod: NewPod().
				WithInitContainer(corev1.Container{Name: "cuda-validation"}).
				WithRuntimeClassName("nvidia"),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret1", "pull-secret2"},
					CUDA: gpuv1.CUDAValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			component: "cuda",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "cuda-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: ValidatorImageEnvName, Value: "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0"},
					{Name: ValidatorImagePullPolicyEnvName, Value: "IfNotPresent"},
					{Name: ValidatorImagePullSecretsEnvName, Value: "pull-secret1,pull-secret2"},
					{Name: ValidatorRuntimeClassEnvName, Value: "nvidia"},
					{Name: "foo", Value: "bar"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}).WithRuntimeClassName("nvidia"),
		},
		{
			description: "plugin validation",
			pod: NewPod().
				WithInitContainer(corev1.Container{Name: "plugin-validation"}).
				WithRuntimeClassName("nvidia"),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret1", "pull-secret2"},
					Plugin: gpuv1.PluginValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
				MIG: gpuv1.MIGSpec{
					Strategy: gpuv1.MIGStrategySingle,
				},
			},
			component: "plugin",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "plugin-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: ValidatorImageEnvName, Value: "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0"},
					{Name: ValidatorImagePullPolicyEnvName, Value: "IfNotPresent"},
					{Name: ValidatorImagePullSecretsEnvName, Value: "pull-secret1,pull-secret2"},
					{Name: ValidatorRuntimeClassEnvName, Value: "nvidia"},
					{Name: MigStrategyEnvName, Value: string(gpuv1.MIGStrategySingle)},
					{Name: "foo", Value: "bar"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}).WithRuntimeClassName("nvidia"),
		},
		{
			description: "plugin validation removed when plugin is disabled",
			pod: NewPod().
				WithInitContainer(corev1.Container{Name: "plugin-validation"}).
				WithInitContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
				},
				DevicePlugin: gpuv1.DevicePluginSpec{Enabled: newBoolPtr(false)},
			},
			component:   "plugin",
			expectedPod: NewPod().WithInitContainer(corev1.Container{Name: "dummy"}),
		},
		{
			description: "driver validation",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "driver-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
					Driver: gpuv1.DriverValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			component: "driver",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "driver-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "foo", Value: "bar"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}),
		},
		{
			description: "cc-manager validation",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "cc-manager-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
				},
				CCManager: gpuv1.CCManagerSpec{Enabled: newBoolPtr(true)},
			},
			component: "cc-manager",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "cc-manager-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}),
		},
		{
			description: "cc-manager validation is removed when cc-manager is disabled",
			pod: NewPod().
				WithInitContainer(corev1.Container{Name: "cc-manager-validation"}).
				WithInitContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
				},
				CCManager: gpuv1.CCManagerSpec{Enabled: newBoolPtr(false)},
			},
			component:   "cc-manager",
			expectedPod: NewPod().WithInitContainer(corev1.Container{Name: "dummy"}),
		},
		{
			description: "toolkit validation",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "toolkit-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
					Toolkit: gpuv1.ToolkitValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			component: "toolkit",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "toolkit-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "foo", Value: "bar"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}),
		},
		{
			description: "vfio-pci validation",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "vfio-pci-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
					VFIOPCI: gpuv1.VFIOPCIValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			component: "vfio-pci",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "vfio-pci-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DEFAULT_GPU_WORKLOAD_CONFIG", Value: "container"},
					{Name: "foo", Value: "bar"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}),
		},
		{
			description: "vgpu-manager validation",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "vgpu-manager-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
					VGPUManager: gpuv1.VGPUManagerValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			component: "vgpu-manager",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "vgpu-manager-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DEFAULT_GPU_WORKLOAD_CONFIG", Value: "container"},
					{Name: "foo", Value: "bar"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}),
		},
		{
			description: "vgpu-devices validation",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "vgpu-devices-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
					VGPUDevices: gpuv1.VGPUDevicesValidatorSpec{
						Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			component: "vgpu-devices",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "vgpu-devices-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DEFAULT_GPU_WORKLOAD_CONFIG", Value: "container"},
					{Name: "foo", Value: "bar"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}),
		},
		{
			description: "vfio-pci validation with sandbox defaultWorkload override",
			pod:         NewPod().WithInitContainer(corev1.Container{Name: "vfio-pci-validation"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				SandboxWorkloads: gpuv1.SandboxWorkloadsSpec{
					Enabled:         new(true),
					DefaultWorkload: gpuWorkloadConfigVMPassthrough,
				},
				Validator: gpuv1.ValidatorSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "gpu-operator-validator",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
				},
			},
			component: "vfio-pci",
			expectedPod: NewPod().WithInitContainer(corev1.Container{
				Name:            "vfio-pci-validation",
				Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{Name: "DEFAULT_GPU_WORKLOAD_CONFIG", Value: gpuWorkloadConfigVMPassthrough},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: rootUID,
				},
			}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformValidatorComponent(tc.cpSpec, &tc.pod.Spec, tc.component)
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedPod, tc.pod)
		})
	}
}

func TestTransformValidatorComponentWithResources(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
	}

	cpSpec := &gpuv1.ClusterPolicySpec{
		Validator: gpuv1.ValidatorSpec{
			Repository:      "nvcr.io/nvidia/cloud-native",
			Image:           "gpu-operator-validator",
			Version:         "v1.0.0",
			ImagePullPolicy: "IfNotPresent",
			Resources: &gpuv1.ResourceRequirements{
				Limits:   resources.Limits,
				Requests: resources.Requests,
			},
		},
	}

	testCases := []struct {
		component     string
		containerName string
	}{
		{component: "driver", containerName: "driver-validation"},
		{component: "toolkit", containerName: "toolkit-validation"},
		{component: "cuda", containerName: "cuda-validation"},
		{component: "plugin", containerName: "plugin-validation"},
	}

	for _, tc := range testCases {
		t.Run(tc.containerName, func(t *testing.T) {
			pod := NewPod().WithInitContainer(corev1.Container{Name: tc.containerName})
			err := TransformValidatorComponent(cpSpec, &pod.Spec, tc.component)
			require.NoError(t, err)
			require.Len(t, pod.Spec.InitContainers, 1)
			require.EqualValues(t, resources, pod.Spec.InitContainers[0].Resources)
		})
	}
}

func TestTransformValidator(t *testing.T) {
	testCases := []struct {
		description   string
		ds            Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		expectedDs    Daemonset
		errorExpected bool
	}{
		{
			description: "empty validator spec",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "dummy"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{},
			},
			expectedDs:    NewDaemonset(),
			errorExpected: true,
		},
		{
			description: "valid validator spec",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "dummy"}).
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia"),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
				},
			},
			expectedDs: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "dummy"}).
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia"),
		},
		{
			description: "nri plugin enabled",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "toolkit-validation"}).
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithPullSecret("pull-secret"),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
				},
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          newBoolPtr(true),
					NRIPluginEnabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().
				WithPodAnnotations(map[string]string{
					"nvidia.cdi.k8s.io/container.toolkit-validation": "management.nvidia.com/gpu=all",
				}).
				WithInitContainer(corev1.Container{
					Name:            "toolkit-validation",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				},
				).
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithPullSecret("pull-secret"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformValidator(tc.ds.DaemonSet, tc.cpSpec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformSandboxValidator(t *testing.T) {
	testCases := []struct {
		description   string
		ds            Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		expectedDs    Daemonset
		errorExpected bool
	}{
		{
			description: "empty validator spec",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "dummy"}).
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{},
			},
			expectedDs:    NewDaemonset(),
			errorExpected: true,
		},
		{
			description: "valid validator spec",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "dummy"}).
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia"),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
				},
			},
			expectedDs: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "dummy"}).
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithPullSecret("pull-secret").
				WithRuntimeClassName("nvidia"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformSandboxValidator(tc.ds.DaemonSet, tc.cpSpec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformKataDevicePlugin(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
	testCases := []struct {
		description string
		ds          Daemonset
		cpSpec      *gpuv1.ClusterPolicySpec
		expectedDs  Daemonset
	}{
		{
			description: "transform kata device plugin",
			ds: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "vfio-pci-validation"}).
				WithContainer(corev1.Container{Name: "nvidia-kata-sandbox-device-plugin-ctr"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Validator: gpuv1.ValidatorSpec{
					Repository:       "nvcr.io/nvidia/cloud-native",
					Image:            "gpu-operator-validator",
					Version:          "v1.0.0",
					ImagePullPolicy:  "IfNotPresent",
					ImagePullSecrets: []string{"pull-secret"},
				},
				KataSandboxDevicePlugin: gpuv1.KataDevicePluginSpec{
					ImageSpec: gpuv1.ImageSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "kata-sandbox-device-plugin",
						Version:         "v1.0.0",
						ImagePullPolicy: "IfNotPresent",
					},
					ComponentCommonSpec: gpuv1.ComponentCommonSpec{
						ImagePullSecrets: []string{"pull-secret"},
						Resources:        &gpuv1.ResourceRequirements{Limits: resources.Limits, Requests: resources.Requests},
						Args:             []string{"--test-flag"},
						Env:              []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
					},
				},
			},
			expectedDs: NewDaemonset().
				WithInitContainer(corev1.Container{
					Name:            "vfio-pci-validation",
					Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}).
				WithContainer(corev1.Container{
					Name:            "nvidia-kata-sandbox-device-plugin-ctr",
					Image:           "nvcr.io/nvidia/cloud-native/kata-sandbox-device-plugin:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Args:            []string{"--test-flag"},
					Env:             []corev1.EnvVar{{Name: "foo", Value: "bar"}},
					Resources:       resources,
				}).
				WithPullSecret("pull-secret"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformKataDevicePlugin(tc.ds.DaemonSet, tc.cpSpec, ClusterPolicyController{
				runtime: gpuv1.Containerd,
				logger:  ctrl.Log.WithName("test"),
			})
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformNodeStatusExporter(t *testing.T) {
	testCases := []struct {
		description   string
		ds            Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		expectedDs    Daemonset
		errorExpected bool
	}{
		{
			description: "empty node status exporter spec",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				NodeStatusExporter: gpuv1.NodeStatusExporterSpec{},
			},
			expectedDs:    NewDaemonset(),
			errorExpected: true,
		},
		{
			description: "valid node status exporter spec",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				NodeStatusExporter: gpuv1.NodeStatusExporterSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "node-status-exporter",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
				},
			},
			expectedDs: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/node-status-exporter:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: DevicePluginEnabledEnvName, Value: "true"},
					},
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}),
		},
		{
			description: "node status exporter with device plugin disabled",
			ds: NewDaemonset().
				WithContainer(corev1.Container{Name: "dummy"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				NodeStatusExporter: gpuv1.NodeStatusExporterSpec{
					Repository:      "nvcr.io/nvidia/cloud-native",
					Image:           "node-status-exporter",
					Version:         "v1.0.0",
					ImagePullPolicy: "IfNotPresent",
				},
				DevicePlugin: gpuv1.DevicePluginSpec{Enabled: newBoolPtr(false)},
			},
			expectedDs: NewDaemonset().
				WithContainer(corev1.Container{
					Name:            "dummy",
					Image:           "nvcr.io/nvidia/cloud-native/node-status-exporter:v1.0.0",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: DevicePluginEnabledEnvName, Value: "false"},
					},
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: rootUID,
					},
				}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformNodeStatusExporter(tc.ds.DaemonSet, tc.cpSpec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")})
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformDriver(t *testing.T) {
	initMockK8sClients()
	testCases := []struct {
		description   string
		ds            Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		client        client.Client
		expectedDs    Daemonset
		errorExpected bool
	}{
		{
			description: "driver spec with secret env",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithContainer(corev1.Container{Name: "nvidia-fs"}).
				WithContainer(corev1.Container{Name: "nvidia-gdrcopy"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository: "nvcr.io/nvidia",
					Image:      "driver",
					Version:    "570.172.08",
					Manager: gpuv1.DriverManagerSpec{
						Repository: "nvcr.io/nvidia/cloud-native",
						Image:      "k8s-driver-manager",
						Version:    "v0.8.0",
					},
					SecretEnv: "test-env-secret",
				},
				GPUDirectStorage: &gpuv1.GPUDirectStorageSpec{
					Enabled:    newBoolPtr(true),
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "nvidia-fs",
					Version:    "2.20.5",
				},
				GDRCopy: &gpuv1.GDRCopySpec{
					Enabled:    newBoolPtr(true),
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "gdrdrv",
					Version:    "v2.5",
				},
			},
			client: mockClientMap["secret-env-client"],
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-driver-ctr",
				Image:           "nvcr.io/nvidia/driver:570.172.08-ubuntu20.04",
				ImagePullPolicy: corev1.PullIfNotPresent,
				EnvFrom: []corev1.EnvFromSource{{
					SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-env-secret",
						},
					},
				}},
				Env: []corev1.EnvVar{
					{
						Name:  "GDRCOPY_ENABLED",
						Value: "true",
					},
					{
						Name:  "GDS_ENABLED",
						Value: "true",
					},
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "4204546510",
					},
				},
			}).WithContainer(corev1.Container{
				Name:  "nvidia-fs",
				Image: "nvcr.io/nvidia/cloud-native/nvidia-fs:2.20.5-ubuntu20.04",
				EnvFrom: []corev1.EnvFromSource{{
					SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-env-secret",
						},
					},
				}},
			}).WithContainer(corev1.Container{
				Name:  "nvidia-gdrcopy",
				Image: "nvcr.io/nvidia/cloud-native/gdrdrv:v2.5-ubuntu20.04",
				EnvFrom: []corev1.EnvFromSource{{
					SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-env-secret",
						},
					},
				}},
			}).WithInitContainer(corev1.Container{
				Name:  "k8s-driver-manager",
				Image: "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "4204546510",
					},
				},
			}),
			errorExpected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformDriver(tc.ds.DaemonSet, tc.cpSpec,
				ClusterPolicyController{client: tc.client, runtime: gpuv1.Containerd,
					operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test"), gpuNodeOSRelease: "ubuntu", gpuNodeOSTag: "ubuntu20.04"})
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformToolkitCtrForCDI(t *testing.T) {
	testCases := []struct {
		description string
		ds          Daemonset
		cpSpec      *gpuv1.ClusterPolicySpec
		expectedDs  Daemonset
	}{
		{
			description: "cdi enabled",
			ds:          NewDaemonset().WithContainer(corev1.Container{Name: "main-ctr"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(
				corev1.Container{
					Name: "main-ctr",
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: NvidiaRuntimeSetAsDefaultEnvName, Value: "false"},
						{Name: NvidiaCtrRuntimeModeEnvName, Value: "cdi"},
						{Name: CRIOConfigModeEnvName, Value: "config"},
						{Name: NvidiaCtrRuntimeCDIPrefixesEnvName, Value: "cdi.k8s.io/"},
					},
				}),
		},
		{
			description: "cdi and nri plugin enabled",
			ds:          NewDaemonset().WithContainer(corev1.Container{Name: "main-ctr"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          newBoolPtr(true),
					NRIPluginEnabled: newBoolPtr(true),
				},
			},
			expectedDs: NewDaemonset().WithContainer(
				corev1.Container{
					Name: "main-ctr",
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: NvidiaRuntimeSetAsDefaultEnvName, Value: "false"},
						{Name: NvidiaCtrRuntimeModeEnvName, Value: "cdi"},
						{Name: CRIOConfigModeEnvName, Value: "config"},
						{Name: NvidiaCtrRuntimeCDIPrefixesEnvName, Value: "cdi.k8s.io/"},
						{Name: CDIEnableNRIPlugin, Value: "true"},
					},
				}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			mainContainer := &tc.ds.Spec.Template.Spec.Containers[0]
			transformToolkitCtrForCDI(mainContainer, tc.cpSpec.CDI.IsNRIPluginEnabled())
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformDevicePluginCtrForCDI(t *testing.T) {
	testCases := []struct {
		description string
		ds          Daemonset
		cpSpec      *gpuv1.ClusterPolicySpec
		expectedDs  Daemonset
	}{
		{
			description: "toolkit disabled",
			ds:          NewDaemonset().WithContainer(corev1.Container{Name: "main-ctr"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Toolkit: gpuv1.ToolkitSpec{
					Enabled: newBoolPtr(false),
				},
			},
			expectedDs: NewDaemonset().WithContainer(
				corev1.Container{
					Name: "main-ctr",
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: DeviceListStrategyEnvName, Value: "cdi-annotations,cdi-cri"},
						{Name: CDIAnnotationPrefixEnvName, Value: "cdi.k8s.io/"},
					},
				}),
		},
		{
			description: "toolkit enabled",
			ds:          NewDaemonset().WithContainer(corev1.Container{Name: "main-ctr"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Toolkit: gpuv1.ToolkitSpec{
					Enabled:    newBoolPtr(true),
					InstallDir: "/path/to/install",
				},
			},
			expectedDs: NewDaemonset().WithContainer(
				corev1.Container{
					Name: "main-ctr",
					Env: []corev1.EnvVar{
						{Name: CDIEnabledEnvName, Value: "true"},
						{Name: DeviceListStrategyEnvName, Value: "cdi-annotations,cdi-cri"},
						{Name: CDIAnnotationPrefixEnvName, Value: "cdi.k8s.io/"},
						{Name: NvidiaCDIHookPathEnvName, Value: "/path/to/install/toolkit/nvidia-cdi-hook"},
					},
				}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			mainContainer := &tc.ds.Spec.Template.Spec.Containers[0]
			transformDevicePluginCtrForCDI(mainContainer, tc.cpSpec)
			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestGetRuntimeConfigFiles(t *testing.T) {
	testCases := []struct {
		description                string
		container                  corev1.Container
		runtime                    string
		expectedTopLevelConfigFile string
		expectedDropInConfigFile   string
		errorExpected              bool
	}{
		{
			description:   "invalid runtime",
			container:     corev1.Container{},
			runtime:       "foo",
			errorExpected: true,
		},
		{
			description:                "docker",
			container:                  corev1.Container{},
			runtime:                    gpuv1.Docker.String(),
			expectedTopLevelConfigFile: DefaultDockerConfigFile,
			expectedDropInConfigFile:   "",
		},
		{
			description: "docker, config path overridden",
			container: corev1.Container{
				Env: []corev1.EnvVar{
					{Name: "RUNTIME_CONFIG", Value: "/path/to/docker/daemon.json"},
				},
			},
			runtime:                    gpuv1.Docker.String(),
			expectedTopLevelConfigFile: "/path/to/docker/daemon.json",
			expectedDropInConfigFile:   "",
		},
		{
			description: "docker, config path overridden, DOCKER_CONFIG envvar has highest precedence",
			container: corev1.Container{
				Env: []corev1.EnvVar{
					{Name: "RUNTIME_CONFIG", Value: "/path/to/docker/daemon.json"},
					{Name: "DOCKER_CONFIG", Value: "/another/path/to/docker/daemon.json"},
				},
			},
			runtime:                    gpuv1.Docker.String(),
			expectedTopLevelConfigFile: "/another/path/to/docker/daemon.json",
			expectedDropInConfigFile:   "",
		},
		{
			description:                "containerd",
			container:                  corev1.Container{},
			runtime:                    gpuv1.Containerd.String(),
			expectedTopLevelConfigFile: DefaultContainerdConfigFile,
			expectedDropInConfigFile:   DefaultContainerdDropInConfigFile,
		},
		{
			description: "containerd, config path overridden",
			container: corev1.Container{
				Env: []corev1.EnvVar{
					{Name: "RUNTIME_CONFIG", Value: "/path/to/containerd/config.toml"},
					{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/path/to/containerd/drop-in/config.toml"},
				},
			},
			runtime:                    gpuv1.Containerd.String(),
			expectedTopLevelConfigFile: "/path/to/containerd/config.toml",
			expectedDropInConfigFile:   "/path/to/containerd/drop-in/config.toml",
		},
		{
			description: "containerd, config path overridden, CONTAINERD_CONFIG envvar has highest precedence",
			container: corev1.Container{
				Env: []corev1.EnvVar{
					{Name: "RUNTIME_CONFIG", Value: "/path/to/containerd/config.toml"},
					{Name: "CONTAINERD_CONFIG", Value: "/another/path/to/containerd/config.toml"},
					{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/path/to/containerd/drop-in/config.toml"},
				},
			},
			runtime:                    gpuv1.Containerd.String(),
			expectedTopLevelConfigFile: "/another/path/to/containerd/config.toml",
			expectedDropInConfigFile:   "/path/to/containerd/drop-in/config.toml",
		},
		{
			description:                "crio",
			container:                  corev1.Container{},
			runtime:                    gpuv1.CRIO.String(),
			expectedTopLevelConfigFile: DefaultCRIOConfigFile,
			expectedDropInConfigFile:   DefaultCRIODropInConfigFile,
		},
		{
			description: "crio, config path overridden",
			container: corev1.Container{
				Env: []corev1.EnvVar{
					{Name: "RUNTIME_CONFIG", Value: "/path/to/crio/config.toml"},
					{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/path/to/crio/drop-in/config.toml"},
				},
			},
			runtime:                    gpuv1.CRIO.String(),
			expectedTopLevelConfigFile: "/path/to/crio/config.toml",
			expectedDropInConfigFile:   "/path/to/crio/drop-in/config.toml",
		},
		{
			description: "crio, config path overridden, CRIO_CONFIG envvar has highest precedence",
			container: corev1.Container{
				Env: []corev1.EnvVar{
					{Name: "RUNTIME_CONFIG", Value: "/path/to/crio/config.toml"},
					{Name: "CRIO_CONFIG", Value: "/another/path/to/crio/config.toml"},
					{Name: "RUNTIME_DROP_IN_CONFIG", Value: "/path/to/crio/drop-in/config.toml"},
				},
			},
			runtime:                    gpuv1.CRIO.String(),
			expectedTopLevelConfigFile: "/another/path/to/crio/config.toml",
			expectedDropInConfigFile:   "/path/to/crio/drop-in/config.toml",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			topLevelConfigFile, dropInConfigFile, err := getRuntimeConfigFiles(&tc.container, tc.runtime)
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expectedTopLevelConfigFile, topLevelConfigFile)
			require.EqualValues(t, tc.expectedDropInConfigFile, dropInConfigFile)
		})
	}

}

func TestTransformDriverWithLicensingConfig(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdOSReleaseIDLabelKey: "ubuntu",
				nfdOSVersionIDLabelKey: "20.04",
				nfdKernelLabelKey:      "6.8.0-60-generic",
				commonGPULabelKey:      "true",
			},
		},
	}
	mockClient := fake.NewFakeClient(node)

	testCases := []struct {
		description   string
		ds            Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		client        client.Client
		expectedDs    Daemonset
		errorExpected bool
	}{
		{
			description: "transform driver dependent containers with secretName",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "driver",
					ImagePullPolicy: "IfNotPresent",
					Version:         "570.172.08",
					Manager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
					LicensingConfig: &gpuv1.DriverLicensingConfigSpec{
						SecretName: "test-secret",
					},
				},
			},
			client: mockClient,
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-driver-ctr",
				Image:           "nvcr.io/nvidia/driver:570.172.08-ubuntu20.04",
				ImagePullPolicy: corev1.PullIfNotPresent,
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      "licensing-config",
						ReadOnly:  true,
						MountPath: consts.VGPULicensingConfigMountPath,
						SubPath:   consts.VGPULicensingFileName,
					},
				},
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "1164839178",
					},
				},
			}).WithInitContainer(corev1.Container{
				Name:            "k8s-driver-manager",
				Image:           "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "1164839178",
					},
				},
			}).WithVolume(corev1.Volume{
				Name: "licensing-config",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: "test-secret",
						Items: []corev1.KeyToPath{
							{
								Key:  consts.VGPULicensingFileName,
								Path: consts.VGPULicensingFileName,
							},
						},
					},
				},
			}),
			errorExpected: false,
		},
		{
			description: "transform driver dependent containers with configMapName",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "driver",
					ImagePullPolicy: "IfNotPresent",
					Version:         "570.172.08",
					Manager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
					LicensingConfig: &gpuv1.DriverLicensingConfigSpec{
						ConfigMapName: "test-configmap",
					},
				},
			},
			client: mockClient,
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-driver-ctr",
				Image:           "nvcr.io/nvidia/driver:570.172.08-ubuntu20.04",
				ImagePullPolicy: corev1.PullIfNotPresent,
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      "licensing-config",
						ReadOnly:  true,
						MountPath: consts.VGPULicensingConfigMountPath,
						SubPath:   consts.VGPULicensingFileName,
					},
				},
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "3123249180",
					},
				},
			}).WithInitContainer(corev1.Container{
				Name:            "k8s-driver-manager",
				Image:           "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "3123249180",
					},
				},
			}).WithVolume(corev1.Volume{
				Name: "licensing-config",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-configmap",
						},
						Items: []corev1.KeyToPath{
							{
								Key:  consts.VGPULicensingFileName,
								Path: consts.VGPULicensingFileName,
							},
						},
					},
				},
			}),
			errorExpected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformDriver(tc.ds.DaemonSet, tc.cpSpec,
				ClusterPolicyController{client: tc.client, runtime: gpuv1.Containerd,
					operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test"), gpuNodeOSRelease: "ubuntu", gpuNodeOSTag: "ubuntu20.04"})
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformDriverWithResources(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdOSReleaseIDLabelKey: "ubuntu",
				nfdOSVersionIDLabelKey: "20.04",
				nfdKernelLabelKey:      "6.8.0-60-generic",
				commonGPULabelKey:      "true",
			},
		},
	}
	mockClient := fake.NewFakeClient(node)

	resources := gpuv1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("400Mi"),
		},
	}

	testCases := []struct {
		description   string
		ds            Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		client        client.Client
		expectedDs    Daemonset
		errorExpected bool
	}{
		{
			description: "transform driver dependent containers with resources",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithContainer(corev1.Container{Name: "nvidia-fs"}).
				WithContainer(corev1.Container{Name: "nvidia-gdrcopy"}).
				WithContainer(corev1.Container{Name: "nvidia-peermem"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository: "nvcr.io/nvidia",
					Image:      "driver",
					Version:    "570.172.08",
					Manager: gpuv1.DriverManagerSpec{
						Repository: "nvcr.io/nvidia/cloud-native",
						Image:      "k8s-driver-manager",
						Version:    "v0.8.0",
					},
					Resources: &resources,
				},
				GPUDirectStorage: &gpuv1.GPUDirectStorageSpec{
					Enabled:    newBoolPtr(true),
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "nvidia-fs",
					Version:    "2.20.5",
				},
				GDRCopy: &gpuv1.GDRCopySpec{
					Enabled:    newBoolPtr(true),
					Repository: "nvcr.io/nvidia/cloud-native",
					Image:      "gdrdrv",
					Version:    "v2.5",
				},
			},
			client: mockClient,
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-driver-ctr",
				Image:           "nvcr.io/nvidia/driver:570.172.08-ubuntu20.04",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Resources: corev1.ResourceRequirements{
					Requests: resources.Requests,
					Limits:   resources.Limits,
				},
				Env: []corev1.EnvVar{
					{
						Name:  "GDRCOPY_ENABLED",
						Value: "true",
					},
					{
						Name:  "GDS_ENABLED",
						Value: "true",
					},
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "1378192953",
					},
				},
			}).WithContainer(corev1.Container{
				Name:  "nvidia-fs",
				Image: "nvcr.io/nvidia/cloud-native/nvidia-fs:2.20.5-ubuntu20.04",
				Resources: corev1.ResourceRequirements{
					Requests: resources.Requests,
					Limits:   resources.Limits,
				},
			}).WithContainer(corev1.Container{
				Name:  "nvidia-gdrcopy",
				Image: "nvcr.io/nvidia/cloud-native/gdrdrv:v2.5-ubuntu20.04",
				Resources: corev1.ResourceRequirements{
					Requests: resources.Requests,
					Limits:   resources.Limits,
				},
			}).WithInitContainer(corev1.Container{
				Name:  "k8s-driver-manager",
				Image: "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
				Resources: corev1.ResourceRequirements{
					Requests: resources.Requests,
					Limits:   resources.Limits,
				},
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "1378192953",
					},
				},
			}),
			errorExpected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformDriver(tc.ds.DaemonSet, tc.cpSpec,
				ClusterPolicyController{client: tc.client, runtime: gpuv1.Containerd,
					operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test"), gpuNodeOSRelease: "ubuntu", gpuNodeOSTag: "ubuntu20.04"})
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformDriverRDMA(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdOSReleaseIDLabelKey: "ubuntu",
				nfdOSVersionIDLabelKey: "20.04",
				nfdKernelLabelKey:      "6.8.0-60-generic",
				commonGPULabelKey:      "true",
			},
		},
	}
	mockClient := fake.NewFakeClient(node)
	ds := NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
		WithContainer(corev1.Container{Name: "nvidia-fs"}).
		WithContainer(corev1.Container{Name: "nvidia-gdrcopy"}).
		WithContainer(corev1.Container{Name: "nvidia-peermem"}).
		WithInitContainer(corev1.Container{Name: "k8s-driver-manager"})
	cpSpec := &gpuv1.ClusterPolicySpec{
		Driver: gpuv1.DriverSpec{
			Repository: "nvcr.io/nvidia",
			Image:      "driver",
			Version:    "570.172.08",
			Manager: gpuv1.DriverManagerSpec{
				Repository: "nvcr.io/nvidia/cloud-native",
				Image:      "k8s-driver-manager",
				Version:    "v0.8.0",
			},
			GPUDirectRDMA: &gpuv1.GPUDirectRDMASpec{
				Enabled:      newBoolPtr(true),
				UseHostMOFED: newBoolPtr(true),
			},
		},
	}

	expectedDs := NewDaemonset().WithContainer(corev1.Container{
		Name:            "nvidia-driver-ctr",
		Image:           "nvcr.io/nvidia/driver:570.172.08-ubuntu20.04",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env: []corev1.EnvVar{
			{
				Name:  "GPU_DIRECT_RDMA_ENABLED",
				Value: "true",
			},
			{
				Name:  "USE_HOST_MOFED",
				Value: "true",
			},
			{
				Name:  "DRIVER_CONFIG_DIGEST",
				Value: "785503300",
			},
		},
	}).WithInitContainer(corev1.Container{
		Name:  "k8s-driver-manager",
		Image: "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
		Env: []corev1.EnvVar{
			{
				Name:  "GPU_DIRECT_RDMA_ENABLED",
				Value: "true",
			},
			{
				Name:  "USE_HOST_MOFED",
				Value: "true",
			},
			{
				Name:  "DRIVER_CONFIG_DIGEST",
				Value: "785503300",
			},
		},
	}).WithContainer(corev1.Container{
		Name:  "nvidia-peermem",
		Image: "nvcr.io/nvidia/driver:570.172.08-ubuntu20.04",
		Env: []corev1.EnvVar{
			{
				Name:  "USE_HOST_MOFED",
				Value: "true",
			},
		},
	})

	err := TransformDriver(ds.DaemonSet, cpSpec,
		ClusterPolicyController{client: mockClient, runtime: gpuv1.Containerd,
			operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test"), gpuNodeOSRelease: "ubuntu", gpuNodeOSTag: "ubuntu20.04"})
	require.NoError(t, err)

	require.EqualValues(t, expectedDs, ds)
}

func TestTransformDriverVGPUTopologyConfig(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdOSReleaseIDLabelKey: "ubuntu",
				nfdOSVersionIDLabelKey: "20.04",
				nfdKernelLabelKey:      "6.8.0-60-generic",
				commonGPULabelKey:      "true",
			},
		},
	}
	mockClient := fake.NewFakeClient(node)
	ds := NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
		WithInitContainer(corev1.Container{Name: "k8s-driver-manager"})
	cpSpec := &gpuv1.ClusterPolicySpec{
		Driver: gpuv1.DriverSpec{
			Repository: "nvcr.io/nvidia",
			Image:      "driver",
			Version:    "570.172.08",
			Manager: gpuv1.DriverManagerSpec{
				Repository: "nvcr.io/nvidia/cloud-native",
				Image:      "k8s-driver-manager",
				Version:    "v0.8.0",
			},
			VirtualTopology: &gpuv1.VirtualTopologyConfigSpec{
				Config: "sample-topology-config",
			},
		},
	}

	expectedDs := NewDaemonset().WithContainer(corev1.Container{
		Name:            "nvidia-driver-ctr",
		Image:           "nvcr.io/nvidia/driver:570.172.08-ubuntu20.04",
		ImagePullPolicy: corev1.PullIfNotPresent,
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      "topology-config",
				ReadOnly:  true,
				MountPath: consts.VGPUTopologyConfigMountPath,
				SubPath:   consts.VGPUTopologyConfigFileName,
			},
		},
		Env: []corev1.EnvVar{
			{
				Name:  "DRIVER_CONFIG_DIGEST",
				Value: "1340033241",
			},
		},
	}).WithInitContainer(corev1.Container{
		Name:  "k8s-driver-manager",
		Image: "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
		Env: []corev1.EnvVar{
			{
				Name:  "DRIVER_CONFIG_DIGEST",
				Value: "1340033241",
			},
		},
	}).WithVolume(corev1.Volume{
		Name: "topology-config",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: "sample-topology-config",
				},
				Items: []corev1.KeyToPath{
					{
						Key:  consts.VGPUTopologyConfigFileName,
						Path: consts.VGPUTopologyConfigFileName,
					},
				},
			},
		},
	})

	err := TransformDriver(ds.DaemonSet, cpSpec,
		ClusterPolicyController{client: mockClient, runtime: gpuv1.Containerd,
			operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test"), gpuNodeOSRelease: "ubuntu", gpuNodeOSTag: "ubuntu20.04"})
	require.NoError(t, err)
	require.EqualValues(t, expectedDs, ds)
}

func TestTransformGPUDiscoveryPlugin(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdKernelLabelKey: "6.8.0-60-generic",
				commonGPULabelKey: "true",
			},
		},
	}
	mockClient := fake.NewFakeClient(node)
	ds := NewDaemonset().WithContainer(corev1.Container{Name: "gpu-feature-discovery"}).
		WithInitContainer(corev1.Container{Name: "toolkit-validation"}).
		WithInitContainer(corev1.Container{Name: "config-manager-init"})
	cpSpec := &gpuv1.ClusterPolicySpec{
		GPUFeatureDiscovery: gpuv1.GPUFeatureDiscoverySpec{
			Repository: "nvcr.io/nvidia",
			Image:      "k8s-device-plugin",
			Version:    "v0.18.1",
		},
		Validator: gpuv1.ValidatorSpec{
			Repository:       "nvcr.io/nvidia/cloud-native",
			Image:            "gpu-operator-validator",
			Version:          "v1.0.0",
			ImagePullPolicy:  "IfNotPresent",
			ImagePullSecrets: []string{"pull-secret"},
			Toolkit: gpuv1.ToolkitValidatorSpec{
				Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
			},
		},
	}
	expectedDs := NewDaemonset().WithContainer(corev1.Container{
		Name:            "gpu-feature-discovery",
		Image:           "nvcr.io/nvidia/k8s-device-plugin:v0.18.1",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env: []corev1.EnvVar{
			{
				Name:  "NVIDIA_MIG_MONITOR_DEVICES",
				Value: "all",
			},
		},
	}).WithInitContainer(corev1.Container{
		Name:            "toolkit-validation",
		Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             []corev1.EnvVar{{Name: "foo", Value: "bar"}},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser: rootUID,
		},
	}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia")

	err := TransformGPUDiscoveryPlugin(ds.DaemonSet, cpSpec,
		ClusterPolicyController{client: mockClient, runtime: gpuv1.Containerd,
			operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test")})
	require.NoError(t, err)
	require.EqualValues(t, expectedDs, ds)
}

func TestTransformGPUDiscoveryPluginOCP(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-ocp-node",
			Labels: map[string]string{
				nfdKernelLabelKey: "5.14.0-284.43.1.el9_2.x86_64",
				commonGPULabelKey: "true",
			},
		},
	}
	mockClient := fake.NewFakeClient(node)
	ds := NewDaemonset().WithContainer(corev1.Container{Name: "gpu-feature-discovery"}).
		WithInitContainer(corev1.Container{Name: "toolkit-validation"}).
		WithInitContainer(corev1.Container{Name: "config-manager-init"})
	cpSpec := &gpuv1.ClusterPolicySpec{
		GPUFeatureDiscovery: gpuv1.GPUFeatureDiscoverySpec{
			Repository: "nvcr.io/nvidia",
			Image:      "k8s-device-plugin",
			Version:    "v0.18.1",
		},
		Validator: gpuv1.ValidatorSpec{
			Repository:       "nvcr.io/nvidia/cloud-native",
			Image:            "gpu-operator-validator",
			Version:          "v1.0.0",
			ImagePullPolicy:  "IfNotPresent",
			ImagePullSecrets: []string{"pull-secret"},
			Toolkit: gpuv1.ToolkitValidatorSpec{
				Env: []gpuv1.EnvVar{{Name: "foo", Value: "bar"}},
			},
		},
	}
	expectedDs := NewDaemonset().WithContainer(corev1.Container{
		Name:            "gpu-feature-discovery",
		Image:           "nvcr.io/nvidia/k8s-device-plugin:v0.18.1",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env: []corev1.EnvVar{
			{
				Name:  "USE_NODE_FEATURE_API",
				Value: "false",
			},
			{
				Name:  "NVIDIA_MIG_MONITOR_DEVICES",
				Value: "all",
			},
		},
	}).WithInitContainer(corev1.Container{
		Name:            "toolkit-validation",
		Image:           "nvcr.io/nvidia/cloud-native/gpu-operator-validator:v1.0.0",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             []corev1.EnvVar{{Name: "foo", Value: "bar"}},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser: rootUID,
		},
	}).WithPullSecret("pull-secret").WithRuntimeClassName("nvidia")

	err := TransformGPUDiscoveryPlugin(ds.DaemonSet, cpSpec,
		ClusterPolicyController{client: mockClient, runtime: gpuv1.Containerd,
			operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test"), openshift: "4.14"})
	require.NoError(t, err)
	require.EqualValues(t, expectedDs, ds)
}

func TestTransformVGPUManager(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdOSReleaseIDLabelKey: "ubuntu",
				nfdOSVersionIDLabelKey: "24.04",
				nfdKernelLabelKey:      "6.8.0-60-generic",
				commonGPULabelKey:      "true",
			},
		},
	}

	kernelModuleConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vgpu-kernel-module-config",
			Namespace: "test-ns",
		},
		Data: map[string]string{
			"nvidia.conf": "options nvidia NVreg_EnableGpuFirmwareLogs=1\n",
		},
	}

	mockClient := fake.NewFakeClient(node, kernelModuleConfigMap)
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
	}

	testCases := []struct {
		description   string
		daemonset     Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		client        client.Client
		errorExpected bool
	}{
		{
			description: "transform vgpu manager with kernel module config",
			daemonset: NewDaemonset().
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}).
				WithContainer(corev1.Container{Name: "nvidia-vgpu-manager-ctr"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				VGPUManager: gpuv1.VGPUManagerSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "vgpu-manager",
					Version:         "550.90.07",
					ImagePullPolicy: "IfNotPresent",
					Resources: &gpuv1.ResourceRequirements{
						Limits:   resources.Limits,
						Requests: resources.Requests,
					},
					DriverManager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
					KernelModuleConfig: &gpuv1.KernelModuleConfigSpec{
						Name: "vgpu-kernel-module-config",
					},
				},
			},
			client:        mockClient,
			errorExpected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ctrl := ClusterPolicyController{
				logger:            ctrl.Log.WithName("test"),
				client:            tc.client,
				operatorNamespace: "test-ns",
			}
			err := TransformVGPUManager(tc.daemonset.DaemonSet, tc.cpSpec, ctrl)
			if tc.errorExpected {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			// Verify only the vgpu-manager container has the kernel module config
			container := findContainerByName(tc.daemonset.Spec.Template.Spec.Containers, "nvidia-vgpu-manager-ctr")
			require.NotNil(t, container)
			require.Len(t, container.VolumeMounts, 1)
			require.EqualValues(t, resources, container.Resources)
			require.Equal(t, corev1.VolumeMount{
				Name:      "vgpu-kernel-module-config",
				ReadOnly:  true,
				MountPath: "/drivers/nvidia.conf",
				SubPath:   "nvidia.conf",
			}, container.VolumeMounts[0])
			// Verify the ConfigMap volume is added
			require.Len(t, tc.daemonset.Spec.Template.Spec.Volumes, 1)
			require.Equal(t, corev1.Volume{
				Name: "vgpu-kernel-module-config",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "vgpu-kernel-module-config",
						},
						Items: []corev1.KeyToPath{
							{
								Key:  "nvidia.conf",
								Path: "nvidia.conf",
							},
						},
					},
				},
			}, tc.daemonset.Spec.Template.Spec.Volumes[0])

			driverManager := findContainerByName(tc.daemonset.Spec.Template.Spec.InitContainers, "k8s-driver-manager")
			require.NotNil(t, driverManager)
			require.EqualValues(t, resources, driverManager.Resources)
		})
	}
}

func TestTransformDriverWithAdditionalConfig(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				nfdOSReleaseIDLabelKey: "ubuntu",
				nfdOSVersionIDLabelKey: "24.04",
				nfdKernelLabelKey:      "6.8.0-60-generic",
				commonGPULabelKey:      "true",
			},
		},
	}

	testCertConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cert",
			Namespace: "test-ns",
		},
	}

	testRepoConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo-config",
			Namespace: "test-ns",
		},
	}

	mockClient := fake.NewFakeClient(node, testCertConfigMap, testRepoConfigMap)

	testCases := []struct {
		description   string
		ds            Daemonset
		cpSpec        *gpuv1.ClusterPolicySpec
		client        client.Client
		expectedDs    Daemonset
		errorExpected bool
		errorMessage  string
	}{
		{
			description: "transform driver with cert config",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "driver",
					ImagePullPolicy: "IfNotPresent",
					Version:         "580.126.16",
					Manager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
					CertConfig: &gpuv1.DriverCertConfigSpec{
						Name: "test-cert",
					},
				},
			},
			client: mockClient,
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-driver-ctr",
				Image:           "nvcr.io/nvidia/driver:580.126.16-ubuntu24.04",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "963428473",
					},
				},
			}).WithInitContainer(corev1.Container{
				Name:            "k8s-driver-manager",
				Image:           "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "963428473",
					},
				},
			}).WithVolume(corev1.Volume{
				Name: "test-cert",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-cert",
						},
					},
				},
			}),
			errorExpected: false,
		},
		{
			description: "transform driver with cert config enabled and non-existent configmap",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "driver",
					ImagePullPolicy: "IfNotPresent",
					Version:         "580.126.16",
					Manager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
					CertConfig: &gpuv1.DriverCertConfigSpec{
						Name: "test-cert2",
					},
				},
			},
			client:        mockClient,
			errorExpected: true,
			errorMessage: "ERROR: failed to create ConfigMap VolumeMounts for custom certs: ERROR: could not get " +
				"ConfigMap test-cert2 from client: configmaps \"test-cert2\" not found",
		},
		{
			description: "transform driver with custom repo config",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "driver",
					ImagePullPolicy: "IfNotPresent",
					Version:         "580.126.16",
					Manager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
					RepoConfig: &gpuv1.DriverRepoConfigSpec{
						ConfigMapName: "test-repo-config",
					},
				},
			},
			client: mockClient,
			expectedDs: NewDaemonset().WithContainer(corev1.Container{
				Name:            "nvidia-driver-ctr",
				Image:           "nvcr.io/nvidia/driver:580.126.16-ubuntu24.04",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "2050622367",
					},
				},
			}).WithInitContainer(corev1.Container{
				Name:            "k8s-driver-manager",
				Image:           "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.8.0",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{
						Name:  "DRIVER_CONFIG_DIGEST",
						Value: "2050622367",
					},
				},
			}).WithVolume(corev1.Volume{
				Name: "test-repo-config",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-repo-config",
						},
					},
				},
			}),
			errorExpected: false,
		},
		{
			description: "transform driver with custom repo config and non-existent configmap",
			ds: NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"}),
			cpSpec: &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "driver",
					ImagePullPolicy: "IfNotPresent",
					Version:         "580.126.16",
					Manager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
					RepoConfig: &gpuv1.DriverRepoConfigSpec{
						ConfigMapName: "test-repo-config2",
					},
				},
			},
			client:        mockClient,
			errorExpected: true,
			errorMessage: "ERROR: failed to create ConfigMap VolumeMounts for custom repo config: ERROR: could not get " +
				"ConfigMap test-repo-config2 from client: configmaps \"test-repo-config2\" not found",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := TransformDriver(tc.ds.DaemonSet, tc.cpSpec,
				ClusterPolicyController{client: tc.client, runtime: gpuv1.Containerd,
					operatorNamespace: "test-ns", logger: ctrl.Log.WithName("test"), gpuNodeOSRelease: "ubuntu", gpuNodeOSTag: "ubuntu24.04"})
			if tc.errorExpected {
				require.Error(t, err)
				require.Equal(t, tc.errorMessage, err.Error())
				return
			}
			require.NoError(t, err)

			require.EqualValues(t, tc.expectedDs, tc.ds)
		})
	}
}

func TestTransformDriverSubscriptionMounts(t *testing.T) {
	repoConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo-config",
			Namespace: "test-ns",
		},
		Data: map[string]string{
			"custom.repo": "[test-repo]",
		},
	}
	mockClient := fake.NewFakeClient(repoConfigMap)

	rhelHostPaths := map[string]corev1.HostPathType{
		"/etc/pki/entitlement":         corev1.HostPathDirectoryOrCreate,
		"/etc/yum.repos.d/redhat.repo": corev1.HostPathFileOrCreate,
		"/etc/rhsm":                    corev1.HostPathDirectoryOrCreate,
		"/etc/yum.repos.d":             corev1.HostPathDirectoryOrCreate,
	}
	rhelDriverMounts := []corev1.VolumeMount{
		{Name: "subscription-config-0", MountPath: "/run/secrets/etc-pki-entitlement", ReadOnly: true},
		{Name: "subscription-config-1", MountPath: "/run/secrets/redhat.repo", ReadOnly: true},
		{Name: "subscription-config-2", MountPath: "/run/secrets/rhsm", ReadOnly: true},
	}
	suseDriverMounts := []corev1.VolumeMount{
		{Name: "subscription-config-0", MountPath: "/etc/SUSEConnect", ReadOnly: true},
		{Name: "subscription-config-1", MountPath: "/etc/zypp/credentials.d", ReadOnly: true},
	}
	testCases := map[string]struct {
		osRelease                   string
		osTag                       string
		runtime                     string
		repoConfigEnabled           bool
		expectedSubscriptionHostMap map[string]corev1.HostPathType
		expectedSubscriptionMounts  []corev1.VolumeMount
	}{
		"rhel with custom repositories retains subscription mounts": {
			osRelease: "rhel", osTag: "rhel8.10", runtime: "containerd",
			repoConfigEnabled: true, expectedSubscriptionHostMap: rhelHostPaths, expectedSubscriptionMounts: rhelDriverMounts,
		},
		"rhel without custom repositories mounts subscription paths": {
			osRelease: "rhel", osTag: "rhel8.10", runtime: "containerd",
			expectedSubscriptionHostMap: rhelHostPaths, expectedSubscriptionMounts: rhelDriverMounts,
		},
		"rhel with docker mounts subscription paths": {
			osRelease: "rhel", osTag: "rhel8.10", runtime: "docker",
			repoConfigEnabled: true, expectedSubscriptionHostMap: rhelHostPaths, expectedSubscriptionMounts: rhelDriverMounts,
		},
		"rhel with crio skips subscription mounts": {
			osRelease: "rhel", osTag: "rhel8.10", runtime: "crio", repoConfigEnabled: true,
		},
		"ubuntu skips subscription mounts": {
			osRelease: "ubuntu", osTag: "ubuntu22.04", runtime: "containerd", repoConfigEnabled: true,
		},
		"sles creates missing subscription paths": {
			osRelease: "sles", osTag: "sles15.6", runtime: "containerd", repoConfigEnabled: true,
			expectedSubscriptionMounts: suseDriverMounts,
			expectedSubscriptionHostMap: map[string]corev1.HostPathType{
				"/etc/zypp/credentials.d": corev1.HostPathDirectoryOrCreate,
				"/etc/SUSEConnect":        corev1.HostPathFileOrCreate,
			},
		},
		"sl-micro creates missing subscription paths": {
			osRelease: "sl-micro", osTag: "sl-micro6.1", runtime: "containerd", repoConfigEnabled: true,
			expectedSubscriptionMounts: suseDriverMounts,
			expectedSubscriptionHostMap: map[string]corev1.HostPathType{
				"/etc/zypp/credentials.d": corev1.HostPathDirectoryOrCreate,
				"/etc/SUSEConnect":        corev1.HostPathFileOrCreate,
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ds := NewDaemonset().WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
				WithInitContainer(corev1.Container{Name: "k8s-driver-manager"})
			cpSpec := &gpuv1.ClusterPolicySpec{
				Driver: gpuv1.DriverSpec{
					Repository:      "nvcr.io/nvidia",
					Image:           "driver",
					ImagePullPolicy: "IfNotPresent",
					Version:         "580.126.16",
					Manager: gpuv1.DriverManagerSpec{
						Repository:      "nvcr.io/nvidia/cloud-native",
						Image:           "k8s-driver-manager",
						ImagePullPolicy: "IfNotPresent",
						Version:         "v0.8.0",
					},
				},
			}
			if tc.repoConfigEnabled {
				cpSpec.Driver.RepoConfig = &gpuv1.DriverRepoConfigSpec{ConfigMapName: "test-repo-config"}
			}

			err := TransformDriver(ds.DaemonSet, cpSpec, ClusterPolicyController{
				client:            mockClient,
				runtime:           gpuv1.Runtime(tc.runtime),
				operatorNamespace: "test-ns",
				logger:            ctrl.Log.WithName("test"),
				gpuNodeOSRelease:  tc.osRelease,
				gpuNodeOSTag:      tc.osTag,
			})
			require.NoError(t, err)

			driverContainer := findContainerByName(ds.Spec.Template.Spec.Containers, "nvidia-driver-ctr")
			require.NotNil(t, driverContainer)
			assertSubscriptionHostPathVolumesForTransform(t, ds.Spec.Template.Spec.Volumes, tc.expectedSubscriptionHostMap)
			expectedAdditionalMounts := append([]corev1.VolumeMount{}, tc.expectedSubscriptionMounts...)
			if tc.repoConfigEnabled {
				repoPaths := map[string]string{
					"rhel":     "/etc/yum.repos.d/custom.repo",
					"ubuntu":   "/etc/apt/sources.list.d/custom.repo",
					"sles":     "/etc/zypp/repos.d/custom.repo",
					"sl-micro": "/etc/zypp/repos.d/custom.repo",
				}
				expectedAdditionalMounts = append(expectedAdditionalMounts, corev1.VolumeMount{
					Name: "test-repo-config", MountPath: repoPaths[tc.osRelease],
					SubPath: "custom.repo", ReadOnly: true,
				})
			}
			assert.ElementsMatch(t, expectedAdditionalMounts, driverContainer.VolumeMounts)
			expectedManagerMounts := []corev1.VolumeMount{}
			if tc.osRelease == "rhel" && len(tc.expectedSubscriptionMounts) > 0 {
				expectedManagerMounts = append(expectedManagerMounts, corev1.VolumeMount{
					Name: "subscription-config-3", MountPath: "/run/secrets/yum.repos.d", ReadOnly: true,
				})
			}

			manager := findContainerByName(ds.Spec.Template.Spec.InitContainers, "k8s-driver-manager")
			require.NotNil(t, manager)
			assert.ElementsMatch(t, expectedManagerMounts, manager.VolumeMounts)

			assert.Equal(t, len(tc.expectedSubscriptionHostMap) > 0, hasSubscriptionVolumeMountForTransform(driverContainer.VolumeMounts))
		})
	}
}

func hasSubscriptionVolumeMountForTransform(volumeMounts []corev1.VolumeMount) bool {
	for _, volumeMount := range volumeMounts {
		if strings.HasPrefix(volumeMount.Name, "subscription-config-") {
			return true
		}
	}
	return false
}

func assertSubscriptionHostPathVolumesForTransform(t *testing.T, volumes []corev1.Volume, expected map[string]corev1.HostPathType) {
	t.Helper()

	if expected == nil {
		expected = map[string]corev1.HostPathType{}
	}

	actual := map[string]corev1.HostPathType{}
	for _, volume := range volumes {
		if !strings.HasPrefix(volume.Name, "subscription-config-") {
			continue
		}
		require.NotNil(t, volume.HostPath)
		require.NotNil(t, volume.HostPath.Type)
		actual[volume.HostPath.Path] = *volume.HostPath.Type
	}

	assert.Equal(t, expected, actual)
}

// baseDriverDaemonSetSpec returns a minimal DaemonSetSpec representative of
// the post-transformation driver DaemonSet in the ClusterPolicy path.
// Only fields relevant to extractDriverInstallConfig extraction are
// populated; non-digest fields are omitted for brevity.
func baseDriverDaemonSetSpec() *appsv1.DaemonSetSpec {
	return &appsv1.DaemonSetSpec{
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{"app": "nvidia-gpu-driver"},
			},
			Spec: corev1.PodSpec{
				NodeSelector:       map[string]string{"nvidia.com/gpu.deploy.driver": "true"},
				PriorityClassName:  "system-node-critical",
				ServiceAccountName: "nvidia-gpu-driver",
				HostPID:            true,
				InitContainers: []corev1.Container{{
					Name:  "k8s-driver-manager",
					Image: "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.6.2",
					Env: []corev1.EnvVar{
						{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
							FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
						}},
						{Name: "NVIDIA_VISIBLE_DEVICES", Value: "void"},
					},
				}},
				Containers: []corev1.Container{{
					Name:    "nvidia-driver-ctr",
					Image:   "nvcr.io/nvidia/driver:525.85.03-ubuntu22.04",
					Command: []string{"nvidia-driver"},
					Args:    []string{"init"},
					Env: []corev1.EnvVar{
						{Name: "NVIDIA_VISIBLE_DEVICES", Value: "void"},
						{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
							FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
						}},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "run-nvidia", MountPath: "/run/nvidia"},
					},
				}},
				Volumes: []corev1.Volume{
					{Name: "run-nvidia", VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{Path: "/run/nvidia"},
					}},
					{Name: "host-root", VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{Path: "/"},
					}},
				},
			},
		},
	}
}

// TestDriverConfigDigest verifies that non-driver-relevant field changes
// (wantChange=false) do NOT alter the digest, while driver-relevant changes
// (wantChange=true) DO alter it.
func TestDriverConfigDigest(t *testing.T) {
	baseDigest := utils.GetObjectHashIgnoreEmptyKeys(extractDriverInstallConfig(&baseDriverDaemonSetSpec().Template.Spec))

	tests := []struct {
		name       string
		wantChange bool
		modify     func(*appsv1.DaemonSetSpec)
	}{
		// Non-driver-relevant fields: digest must NOT change.
		{"resource limits", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"),
			}
		}},
		{"startup probe", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].StartupProbe = &corev1.Probe{InitialDelaySeconds: 5}
		}},
		{"tolerations", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Tolerations = []corev1.Toleration{{Key: "custom", Effect: "NoExecute"}}
		}},
		{"node selector", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.NodeSelector["custom-label"] = "v"
		}},
		{"container security context", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{}
		}},
		{"pod security context", false, func(s *appsv1.DaemonSetSpec) {
			runAsUser := int64(1000)
			s.Template.Spec.SecurityContext = &corev1.PodSecurityContext{
				RunAsUser: &runAsUser,
			}
		}},
		{"image pull policy", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].ImagePullPolicy = corev1.PullAlways
		}},
		{"priority class", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.PriorityClassName = "custom-priority"
		}},
		{"service account", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.ServiceAccountName = "different-sa"
		}},
		{"hostPID", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.HostPID = false
		}},
		{"pod labels", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Labels["extra"] = "v"
		}},
		{"init container resources", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.InitContainers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2"),
			}
		}},
		{"FieldRef env var added", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].Env = append(s.Template.Spec.Containers[0].Env,
				corev1.EnvVar{Name: "NODE_IP", ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.hostIP"},
				}})
		}},
		{"unrecognized container", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers = append(s.Template.Spec.Containers,
				corev1.Container{Name: "sidecar", Image: "example.com/sidecar:v1"})
		}},
		{"unrecognized init container", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.InitContainers = append(s.Template.Spec.InitContainers,
				corev1.Container{Name: "extra-init", Image: "example.com/init:v1"})
		}},
		{"pod annotation", false, func(s *appsv1.DaemonSetSpec) {
			s.Template.Annotations = map[string]string{"k": "v"}
		}},

		// Driver-relevant fields: digest MUST change.
		{"driver image", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].Image = "nvcr.io/nvidia/driver:535.104.05-ubuntu22.04"
		}},
		{"driver manager image", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.InitContainers[0].Image = "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.7.0"
		}},
		{"env var added", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].Env = append(s.Template.Spec.Containers[0].Env,
				corev1.EnvVar{Name: "KERNEL_MODULE_TYPE", Value: "open"})
		}},
		{"env var modified", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].Env[0].Value = "modified"
		}},
		{"args change", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].Args = []string{"init", "--extra-arg"}
		}},
		{"peermem container (RDMA)", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers = append(s.Template.Spec.Containers,
				corev1.Container{Name: "nvidia-peermem-ctr", Image: "nvcr.io/nvidia/driver:525.85.03-ubuntu22.04"})
		}},
		{"GDS container", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers = append(s.Template.Spec.Containers,
				corev1.Container{Name: "nvidia-fs-ctr", Image: "nvcr.io/nvidia/cloud-native/nvidia-fs:2.16.1"})
		}},
		{"GDRCopy container", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers = append(s.Template.Spec.Containers,
				corev1.Container{Name: "nvidia-gdrcopy-ctr", Image: "nvcr.io/nvidia/cloud-native/gdrdrv:v2.4.1"})
		}},
		{"config volume (licensing)", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Volumes = append(s.Template.Spec.Volumes, corev1.Volume{
				Name: "licensing-config", VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "licensing-configmap"},
					},
				},
			})
		}},
		{"volume source changed", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Volumes = append(s.Template.Spec.Volumes, corev1.Volume{
				Name: "licensing-config", VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: "licensing-secret"},
				},
			})
		}},
		{"volume mount added", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].VolumeMounts = append(s.Template.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{Name: "kernel-module-config", MountPath: "/drivers"})
		}},
		{"host root changed", true, func(s *appsv1.DaemonSetSpec) {
			for i := range s.Template.Spec.Volumes {
				if s.Template.Spec.Volumes[i].Name == "host-root" {
					s.Template.Spec.Volumes[i].HostPath.Path = "/custom-root"
				}
			}
		}},
		{"driver command", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].Command = []string{"ocp_dtk_entrypoint"}
		}},
		{"secret env source", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{
				{SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "driver-secret"},
				}},
			}
		}},
		{"manager env var added", true, func(s *appsv1.DaemonSetSpec) {
			s.Template.Spec.InitContainers[0].Env = append(s.Template.Spec.InitContainers[0].Env,
				corev1.EnvVar{Name: "GPU_DIRECT_RDMA_ENABLED", Value: "true"})
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseDriverDaemonSetSpec()
			tc.modify(spec)
			digest := utils.GetObjectHashIgnoreEmptyKeys(extractDriverInstallConfig(&spec.Template.Spec))
			if tc.wantChange {
				assert.NotEqual(t, baseDigest, digest, "digest SHOULD change")
			} else {
				assert.Equal(t, baseDigest, digest, "digest should NOT change")
			}
		})
	}
}

// TestExtractDriverInstallConfigExtraction verifies that the extractor
// correctly populates fields from the DaemonSet spec.
func TestExtractDriverInstallConfigExtraction(t *testing.T) {
	spec := baseDriverDaemonSetSpec()
	spec.Template.Spec.Containers = append(spec.Template.Spec.Containers,
		corev1.Container{
			Name:  "openshift-driver-toolkit-ctr",
			Image: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
		})
	spec.Template.Spec.Containers[0].Env = append(spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "KERNEL_MODULE_TYPE", Value: "open"},
		corev1.EnvVar{Name: "OPENSHIFT_VERSION", Value: "4.13"},
	)
	spec.Template.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{
		{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "test-secret"},
		}},
	}

	cfg := extractDriverInstallConfig(&spec.Template.Spec)

	assert.Equal(t, "nvcr.io/nvidia/driver:525.85.03-ubuntu22.04", cfg.DriverImage)
	assert.Equal(t, "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.6.2", cfg.DriverManagerImage)
	assert.Equal(t, []string{"nvidia-driver"}, cfg.DriverCommand)
	assert.Equal(t, []string{"init"}, cfg.DriverArgs)
	// KernelModuleType and OpenshiftVersion are captured in DriverEnv (not
	// as top-level fields) via the DaemonSet extraction path.
	assert.Contains(t, cfg.DriverEnv, driverconfig.EnvVar{Name: "KERNEL_MODULE_TYPE", Value: "open"})
	assert.Contains(t, cfg.DriverEnv, driverconfig.EnvVar{Name: "OPENSHIFT_VERSION", Value: "4.13"})
	assert.Equal(t, "test-secret", cfg.SecretEnvSource)
	assert.True(t, cfg.DTKEnabled)
	assert.Equal(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123", cfg.DTKImage)
	assert.Equal(t, "/", cfg.HostRoot)

	// FieldRef env vars should be excluded.
	for _, ev := range cfg.DriverEnv {
		assert.NotEqual(t, "NODE_NAME", ev.Name, "FieldRef env vars should be excluded")
	}
}

// TestHashDriverInstallConfigZeroFieldInvariant verifies that adding a new
// zero-valued field to DriverInstallState does not change the digest.
//
// We simulate "adding a field" by defining a local struct that embeds all
// of DriverInstallState's fields plus an extra one, then running the same
// reflection-based hashing logic on both. Since the extra field is zero-valued,
// the hash must be identical.
func TestHashDriverInstallConfigZeroFieldInvariant(t *testing.T) {
	// Extended struct: same fields as DriverInstallState + a hypothetical new field.
	type ExtendedConfig struct {
		driverconfig.DriverInstallState
		FutureNewField string
	}

	cfg := &driverconfig.DriverInstallState{
		DriverImage:        "nvcr.io/nvidia/driver:525.85.03-ubuntu22.04",
		DriverManagerImage: "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.6.2",
		GDSEnabled:         true,
	}
	originalDigest := utils.GetObjectHashIgnoreEmptyKeys(cfg)

	extended := &ExtendedConfig{
		DriverInstallState: *cfg,
		FutureNewField:     "", // zero-valued — should not affect the hash
	}
	extendedDigest := utils.GetObjectHashIgnoreEmptyKeys(extended)

	assert.Equal(t, originalDigest, extendedDigest,
		"adding a zero-valued field to the struct must not change the digest")

	// Sanity check: setting the new field to a non-zero value SHOULD change the hash.
	extended.FutureNewField = "something"
	changedDigest := utils.GetObjectHashIgnoreEmptyKeys(extended)
	assert.NotEqual(t, originalDigest, changedDigest,
		"a non-zero new field should change the digest")
}

func TestOperandComponentLabels(t *testing.T) {
	cases := map[string]struct {
		daemonset string
		service   string
	}{
		"nvidia-driver": {
			daemonset: "../assets/state-driver/0500_daemonset.yaml",
		},
		"nvidia-dcgm": {
			daemonset: "../assets/state-dcgm/0400_dcgm.yml",
			service:   "../assets/state-dcgm/0500_service.yaml",
		},
		"nvidia-dcgm-exporter": {
			daemonset: "../assets/state-dcgm-exporter/0800_daemonset.yaml",
			service:   "../assets/state-dcgm-exporter/0400_service.yaml",
		},
	}
	for component, tc := range cases {
		t.Run(component, func(t *testing.T) {
			data, err := os.ReadFile(tc.daemonset)
			require.NoError(t, err)
			ds := &appsv1.DaemonSet{}
			require.NoError(t, yaml.Unmarshal(data, ds))
			for _, labels := range []map[string]string{nil, {
				"app.kubernetes.io/component": "custom-component",
				"team":                        "platform",
			}} {
				actual := ds.DeepCopy()
				applyCommonDaemonsetMetadata(actual, &gpuv1.DaemonsetsSpec{Labels: labels}, ctrl.Log.WithName("test"))
				assert.Equal(t, component, actual.Labels["app.kubernetes.io/component"])
				assert.Equal(t, component, actual.Spec.Template.Labels["app.kubernetes.io/component"])
				assert.Equal(t, ds.Name, actual.Labels["app"])
				assert.Equal(t, ds.Name, actual.Spec.Template.Labels["app"])
				assert.Equal(t, map[string]string{"app": ds.Name}, actual.Spec.Selector.MatchLabels)
				if labels != nil {
					assert.Equal(t, "platform", actual.Labels["team"])
					assert.Equal(t, "platform", actual.Spec.Template.Labels["team"])
				}
			}
			if tc.service == "" {
				return
			}
			data, err = os.ReadFile(tc.service)
			require.NoError(t, err)
			svc := &corev1.Service{}
			require.NoError(t, yaml.Unmarshal(data, svc))
			assert.Equal(t, component, svc.Labels["app.kubernetes.io/component"])
			assert.Equal(t, component, svc.Labels["app"])
			assert.Equal(t, component, svc.Name)
			assert.Equal(t, map[string]string{"app": component}, svc.Spec.Selector)
		})
	}
}

func TestApplyCommonDaemonsetMetadataPreservesComponent(t *testing.T) {
	const componentLabel = "app.kubernetes.io/component"
	cases := map[string]struct {
		labels    map[string]string
		podLabels map[string]string
	}{
		"DaemonSet only":    {labels: map[string]string{componentLabel: "nvidia-driver"}},
		"pod template only": {podLabels: map[string]string{componentLabel: "nvidia-driver"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			expectedComponent := tc.labels[componentLabel]
			expectedPodComponent := tc.podLabels[componentLabel]
			ds := NewDaemonset().WithPodLabels(tc.podLabels)
			ds.Labels = tc.labels
			applyCommonDaemonsetMetadata(ds.DaemonSet, &gpuv1.DaemonsetsSpec{
				Labels: map[string]string{componentLabel: "custom-component"},
			}, ctrl.Log.WithName("test"))
			assert.Equal(t, expectedComponent, ds.Labels[componentLabel])
			assert.Equal(t, expectedPodComponent, ds.Spec.Template.Labels[componentLabel])
		})
	}
}

func TestApplyCommonDaemonsetMetadataLogging(t *testing.T) {
	const componentLabel = "app.kubernetes.io/component"
	cases := map[string]struct {
		key, value, objectValue, podValue string
		podLabelPresent                   bool
		wantLogs                          int
	}{
		"matching component":                       {key: componentLabel, value: "nvidia-driver", objectValue: "nvidia-driver", podValue: "nvidia-driver"},
		"matching metadata-only component":         {key: componentLabel, value: "nvidia-driver", objectValue: "nvidia-driver"},
		"matching pod-only component":              {key: componentLabel, value: "nvidia-driver", podValue: "nvidia-driver"},
		"conflicting component":                    {key: componentLabel, value: "custom", objectValue: "nvidia-driver", podValue: "nvidia-driver", wantLogs: 1},
		"conflicting pod component":                {key: componentLabel, value: "nvidia-driver", objectValue: "nvidia-driver", podValue: "other", wantLogs: 1},
		"custom component on unlabeled operand":    {key: componentLabel, value: "custom"},
		"custom app on unlabeled pod template":     {key: "app", value: "custom"},
		"custom part-of on unlabeled pod template": {key: "app.kubernetes.io/part-of", value: "custom"},
		"conflicting empty app":                    {key: "app", value: "custom", podLabelPresent: true, wantLogs: 1},
		"conflicting empty part-of":                {key: "app.kubernetes.io/part-of", value: "custom", podLabelPresent: true, wantLogs: 1},
		"matching app":                             {key: "app", value: "nvidia-dcgm", podValue: "nvidia-dcgm"},
		"conflicting app":                          {key: "app", value: "custom", podValue: "nvidia-dcgm", wantLogs: 1},
		"matching part-of":                         {key: "app.kubernetes.io/part-of", value: "gpu-operator", podValue: "gpu-operator"},
		"conflicting part-of":                      {key: "app.kubernetes.io/part-of", value: "custom", podValue: "gpu-operator", wantLogs: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ds := NewDaemonset()
			if tc.objectValue != "" {
				ds.Labels = map[string]string{tc.key: tc.objectValue}
			}
			if tc.podValue != "" || tc.podLabelPresent {
				ds.Spec.Template.Labels = map[string]string{tc.key: tc.podValue}
			}
			var logs []string
			logger := funcr.New(func(_, message string) { logs = append(logs, message) }, funcr.Options{})
			applyCommonDaemonsetMetadata(ds.DaemonSet, &gpuv1.DaemonsetsSpec{
				Labels: map[string]string{tc.key: tc.value},
			}, logger)
			require.Len(t, logs, tc.wantLogs)
			if tc.wantLogs > 0 {
				assert.Contains(t, logs[0], "Skipping custom")
				assert.Contains(t, logs[0], tc.key)
				assert.Contains(t, logs[0], tc.value)
			}
		})
	}
}

// The upgrade controller selects ClusterPolicy driver pods by the component label, so DTK must
// keep it even though it renames the app label per RHCOS version.
func TestTransformOpenShiftDriverToolkitKeepsComponentLabel(t *testing.T) {
	driverLabels := map[string]string{
		DriverLabelKey:       DriverLabelValue,
		AppComponentLabelKey: DriverAppComponentLabelValue,
	}
	ds := NewDaemonset().
		WithName(commonDriverDaemonsetName).
		WithContainer(corev1.Container{Name: "nvidia-driver-ctr"}).
		WithContainer(corev1.Container{Name: "openshift-driver-toolkit-ctr"})
	ds.Labels = maps.Clone(driverLabels)
	ds.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{DriverLabelKey: DriverLabelValue}}
	ds.Spec.Template.Labels = maps.Clone(driverLabels)
	ds.Spec.Template.Spec.NodeSelector = map[string]string{}

	n := ClusterPolicyController{}
	n.ocpDriverToolkit.enabled = true
	n.ocpDriverToolkit.currentRhcosVersion = "413.92.202304252344-0"

	require.NoError(t, transformOpenShiftDriverToolkitContainer(ds.DaemonSet, &gpuv1.ClusterPolicySpec{}, n, "nvidia-driver-ctr"))

	require.NotEqual(t, DriverLabelValue, ds.Spec.Template.Labels[DriverLabelKey])
	require.Equal(t, DriverAppComponentLabelValue, ds.Labels[AppComponentLabelKey])
	require.Equal(t, DriverAppComponentLabelValue, ds.Spec.Template.Labels[AppComponentLabelKey])
}
