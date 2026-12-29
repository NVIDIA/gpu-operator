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

	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
)

func dcgmExporterOverrides(spec *gpuv1.DCGMExporterSpec) dcgmexporter.Overrides {
	// Match the DaemonSet transform. setContainerEnv replaces duplicates
	// in place, and kubelet expands references only to earlier variables.
	container := &corev1.Container{Env: dcgmexporter.MetadataEnv(spec)}
	for _, env := range spec.Env {
		setContainerEnv(container, env.Name, env.Value)
	}

	return dcgmexporter.ParseOverrides(container.Env, spec.Args)
}

func dcgmExporterReadsPods(spec *gpuv1.DCGMExporterSpec, values dcgmexporter.Overrides) bool {
	// The exporter only starts its Pod informer when Kubernetes enrichment is on.
	if enabled, _ := strconv.ParseBool(values["DCGM_EXPORTER_KUBERNETES"]); !enabled {
		return false
	}

	labels, labelsSet := values[DCGMExporterPodLabelsEnvName]
	uid, uidSet := values[DCGMExporterPodUIDEnvName]
	file := values[dcgmexporter.ConfigFileEnvName]
	readLabels, _ := strconv.ParseBool(labels)
	readUID, _ := strconv.ParseBool(uid)
	// An external file can enable the other feature. Preserve an explicit
	// ClusterPolicy grant until both features are overridden. Selecting a
	// file alone never authorizes Pod reads.
	keepGrant := file != "" && (!labelsSet || !uidSet) && spec.IsKubernetesPodMetadataEnabled()
	return readLabels || readUID || keepGrant
}

func dcgmExporterReadsConfigMap(values dcgmexporter.Overrides) bool {
	metrics := values[DCGMExporterConfigMapDataEnvName]
	return metrics != "" && metrics != DCGMExporterUndefinedConfigMapData
}
