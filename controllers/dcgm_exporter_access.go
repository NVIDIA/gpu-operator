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
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// dcgmExporterAccess follows the container's environment order, then applies
// exporter flags. Only metadata needs cluster-wide Pod reads.
func dcgmExporterAccess(spec *gpuv1.DCGMExporterSpec) (pods, configMap bool) {
	container := &corev1.Container{Env: []corev1.EnvVar{{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"}}}
	if spec.IsPodLabelsEnabled() {
		setContainerEnv(container, DCGMExporterPodLabelsEnvName, "true")
	}
	if spec.IsPodUIDEnabled() {
		setContainerEnv(container, DCGMExporterPodUIDEnvName, "true")
	}
	for _, env := range spec.Env {
		setContainerEnv(container, env.Name, env.Value)
	}

	values := make(map[string]string, len(container.Env))
	for _, env := range container.Env {
		values[env.Name] = exporterAccessValue(env.Value, values)
	}
	labels, labelsSet := values[DCGMExporterPodLabelsEnvName]
	uid, uidSet := values[DCGMExporterPodUIDEnvName]
	metrics := values[DCGMExporterConfigMapDataEnvName]

	file := values["DCGM_EXPORTER_CONFIG_FILE"]
	for i := 0; i < len(spec.Args); i++ {
		arg := spec.Args[i]
		if arg == "--" {
			break
		}
		key, value, assigned := strings.Cut(arg, "=")
		if !assigned {
			value = "true"
		}
		switch key {
		case "--kubernetes-enable-pod-labels", "-kubernetes-enable-pod-labels":
			labels, labelsSet = exporterAccessValue(value, values), true
		case "--kubernetes-enable-pod-uid", "-kubernetes-enable-pod-uid":
			uid, uidSet = exporterAccessValue(value, values), true
		case "--config-file", "-config-file", "--configmap-data", "-configmap-data", "-m", "--m":
			if !assigned {
				if i+1 == len(spec.Args) {
					continue
				}
				i++
				value = spec.Args[i]
			}
			if key == "--config-file" || key == "-config-file" {
				file = exporterAccessValue(value, values)
			} else {
				metrics = exporterAccessValue(value, values)
			}
		}
	}

	readLabels, _ := strconv.ParseBool(labels)
	readUID, _ := strconv.ParseBool(uid)
	// An external file can enable the other feature. Preserve an explicit
	// ClusterPolicy grant until both features are overridden. Selecting a
	// file alone never authorizes Pod reads.
	keepGrant := file != "" && (!labelsSet || !uidSet) && spec.IsKubernetesPodMetadataEnabled()
	return readLabels || readUID || keepGrant, metrics != "" && metrics != DCGMExporterUndefinedConfigMapData
}

// Resolve a direct kubelet reference only when its value is known. Unknown
// references must not grant access to Pods.
func exporterAccessValue(value string, values map[string]string) string {
	if strings.HasPrefix(value, "$(") && strings.HasSuffix(value, ")") {
		if expanded, ok := values[value[2:len(value)-1]]; ok {
			return expanded
		}
	}
	return value
}
