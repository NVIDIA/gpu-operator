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

package dcgmexporter

import (
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	// ConfigFileEnvName selects the generated configuration file in DCGM Exporter.
	ConfigFileEnvName = "DCGM_EXPORTER_CONFIG_FILE"
	// ConfigFileDirectory is the mount directory for the generated configuration.
	ConfigFileDirectory = "/etc/dcgm-exporter/operator/config"
	// ConfigFileName is the generated configuration file projected into the container.
	ConfigFileName = "dcgm-exporter.yaml"
	// ConfigFilePath is the full path of the generated configuration file.
	ConfigFilePath = ConfigFileDirectory + "/" + ConfigFileName
	// ConfigVolumeName is the name of the generated configuration volume.
	ConfigVolumeName = "dcgm-exporter-config"
	// ConfigAnnotation carries the generated exporter configuration for DownwardAPI projection.
	ConfigAnnotation = "nvidia.com/dcgm-exporter-config"
)

const (
	// HealthPortName is the named port used by the exporter HTTP probes.
	HealthPortName = "health"
	// HealthPort is the dedicated health listener port.
	HealthPort int32 = 9401

	metricsPort = 9400
)

// ResolvedConfig contains the settings that both controllers use to build the exporter Pod.
type ResolvedConfig struct {
	HostNetwork       bool
	HPCJobMappingDir  string
	ContainerDefaults corev1.Container
	Env               []gpuv1.EnvVar
	ConfigVolume      *corev1.Volume
	ConfigVolumeMount *corev1.VolumeMount
	ConfigYAML        []byte
}

// ResolveExporterConfig selects matching probes and configuration for the resolved image.
func ResolveExporterConfig(image string, spec *gpuv1.DCGMExporterSpec, hostEngine string, dra bool) (ResolvedConfig, error) {
	options := configOptionsFromSpec(spec, hostEngine, spec.IsHostNetworkEnabled(), dra)
	// The older probe uses the metrics listener and the legacy settings do not need a file.
	if !usesDedicatedHealth(image) {
		return resolveLegacyConfig(options, spec.Env), nil
	}

	if err := ValidateUserOverrides(spec.Args, spec.Env); err != nil {
		return ResolvedConfig{}, err
	}

	resolvedConfig := ResolvedConfig{
		HostNetwork:      options.HostNetwork,
		HPCJobMappingDir: options.HPCJobMappingDir,
	}
	host := ""
	if options.HostNetwork {
		host = "127.0.0.1"
	}

	resolvedConfig.ContainerDefaults = exporterProbes(intstr.FromString(HealthPortName), "/healthz", "/readyz", host)
	resolvedConfig.ContainerDefaults.Ports = []corev1.ContainerPort{
		{Name: "metrics", ContainerPort: metricsPort},
		{Name: HealthPortName, ContainerPort: HealthPort},
	}

	data, err := renderConfig(options)
	if err != nil {
		return ResolvedConfig{}, err
	}
	resolvedConfig.ConfigYAML = data
	resolvedConfig.ConfigVolume = generatedConfigVolume()
	resolvedConfig.ConfigVolumeMount = &corev1.VolumeMount{
		Name: ConfigVolumeName, MountPath: ConfigFileDirectory, ReadOnly: true,
	}
	resolvedConfig.Env = append(slices.Clone(spec.Env), gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath})
	return resolvedConfig, nil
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
	// Remove the dedicated health port from the template when it runs an older exporter.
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

// ValidateConfigAnnotation checks the keys and size of the final Pod annotations before
// projecting the generated config.
func ValidateConfigAnnotation(config []byte, annotations map[string]string) error {
	if value, exists := annotations[ConfigAnnotation]; exists && value != string(config) {
		return fmt.Errorf("pod template annotation %q is reserved for the generated dcgm-exporter configuration", ConfigAnnotation)
	}

	// Kubernetes limits the total size of all Pod annotations, including the generated YAML.
	combined := make(map[string]string, len(annotations)+1)
	maps.Copy(combined, annotations)
	combined[ConfigAnnotation] = string(config)
	errs := apivalidation.ValidateAnnotations(combined, field.NewPath("spec", "template", "metadata", "annotations"))
	for _, err := range errs {
		if err.Type == field.ErrorTypeTooLong {
			return fmt.Errorf(
				"generated dcgm-exporter configuration and other Pod annotations exceed Kubernetes' %d-byte "+
					"annotation limit; reduce exporter settings or other Pod annotations: %w",
				apivalidation.TotalAnnotationSizeLimitB, err,
			)
		}
	}
	return errs.ToAggregate()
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
