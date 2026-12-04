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

// Package dcgmexporter renders the configuration shared by both GPU Operator
// deployment paths.
package dcgmexporter

import (
	"slices"

	"k8s.io/apimachinery/pkg/util/intstr"

	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// ResolvedConfig contains the settings that both controllers use to build the exporter Pod.
type ResolvedConfig struct {
	Options           ConfigOptions
	ContainerDefaults corev1.Container
	Env               []gpuv1.EnvVar
	ConfigVolume      *corev1.Volume
	ConfigVolumeMount *corev1.VolumeMount
	ConfigYAML        []byte
}

// ResolveExporterConfig selects matching probes and configuration for the resolved image.
func ResolveExporterConfig(image string, spec *gpuv1.DCGMExporterSpec, hostEngine string, dra bool) (ResolvedConfig, error) {
	options := ConfigOptionsFromSpec(spec, hostEngine, spec.IsHostNetworkEnabled(), dra)
	if !usesDedicatedHealth(image) {
		return resolveLegacyConfig(options, spec.Env), nil
	}

	if err := ValidateUserOverrides(spec.Args, spec.Env); err != nil {
		return ResolvedConfig{}, err
	}

	resolved := ResolvedConfig{Options: options}
	host := ""
	if options.HostNetwork {
		host = "127.0.0.1"
	}

	resolved.ContainerDefaults = exporterProbes(intstr.FromString(HealthPortName), "/healthz", "/readyz", host)
	resolved.ContainerDefaults.Ports = []corev1.ContainerPort{
		{Name: "metrics", ContainerPort: metricsPort},
		{Name: HealthPortName, ContainerPort: HealthPort},
	}

	data, err := RenderConfig(options)
	if err != nil {
		return ResolvedConfig{}, err
	}
	resolved.ConfigYAML = data
	resolved.ConfigVolume = generatedConfigVolume()
	resolved.ConfigVolumeMount = &corev1.VolumeMount{
		Name: ConfigVolumeName, MountPath: ConfigFileDirectory, ReadOnly: true,
	}
	resolved.Env = append(slices.Clone(spec.Env), gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath})
	return resolved, nil
}

// exporterProbes gives the exporter time to initialize before liveness checks begin.
func exporterProbes(port intstr.IntOrString, livePath, readyPath, host string) corev1.Container {
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: path, Port: port, Host: host},
		}}
	}

	container := corev1.Container{
		StartupProbe:   probe(livePath),
		LivenessProbe:  probe(livePath),
		ReadinessProbe: probe(readyPath),
	}
	container.StartupProbe.PeriodSeconds = 5
	container.StartupProbe.FailureThreshold = 60
	container.LivenessProbe.PeriodSeconds = 5
	return container
}

// ApplyContainerDefaults sets the exporter ports and probes while keeping unrelated ports.
func (r ResolvedConfig) ApplyContainerDefaults(container *corev1.Container) {
	defaults := r.ContainerDefaults
	ports := slices.Clone(container.Ports)
	if r.ConfigVolume == nil {
		ports = slices.DeleteFunc(ports, func(port corev1.ContainerPort) bool {
			return port.Name == HealthPortName
		})
	}
	for _, port := range defaults.Ports {
		index := slices.IndexFunc(ports, func(existing corev1.ContainerPort) bool {
			return existing.Name == port.Name
		})
		if index == -1 {
			ports = append(ports, port)
			continue
		}
		ports[index].ContainerPort = port.ContainerPort
	}

	container.Ports = ports
	container.StartupProbe = defaults.StartupProbe
	container.LivenessProbe = defaults.LivenessProbe
	container.ReadinessProbe = defaults.ReadinessProbe
}

// generatedConfigVolume projects the Pod annotation into the exporter's config file.
func generatedConfigVolume() *corev1.Volume {
	return &corev1.Volume{
		Name: ConfigVolumeName,
		VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
			Items: []corev1.DownwardAPIVolumeFile{{
				Path: ConfigFileName,
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.annotations['" + ConfigAnnotation + "']",
				},
			}},
		}},
	}
}
