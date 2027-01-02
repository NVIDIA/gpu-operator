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

package consts

/*
  This package contains constants used throughout the projects and does not fall into a particular package
*/

const (
	// Note: if a different logger is used than zap (operator-sdk default), these values would probably need to change.
	LogLevelError = iota - 2
	LogLevelWarning
	LogLevelInfo
	LogLevelDebug
)

const (
	StateLabel      = "nvidia.com/gpu-operator.state"
	GPUPresentLabel = "nvidia.com/gpu.present"

	// OperandStackLabel identifies ClusterPolicy Pods for DRA anti-affinity.
	OperandStackLabel = "nvidia.com/gpu-operator.operand-stack"
	DevicePluginStack = "device-plugin"

	// Docker runtime
	Docker = "docker"
	// CRIO runtime
	CRIO = "crio"
	// Containerd runtime
	Containerd = "containerd"

	// OpenshiftNamespace indicates the main namespace of an  Openshift cluster
	OpenshiftNamespace = "openshift"
	// DriverToolkitImageStreamName is the name of the OpenShift Driver Toolkit ImageStream.
	DriverToolkitImageStreamName = "driver-toolkit"

	OcpDriverToolkitVersionLabel        = "openshift.driver-toolkit.rhcos"
	OcpDriverToolkitIdentificationLabel = "openshift.driver-toolkit"
	NfdOSTreeVersionLabelKey            = "feature.node.kubernetes.io/system-os_release.OSTREE_VERSION"

	// NvidiaAnnotationHashKey indicates annotation name for last applied hash by gpu-operator
	NvidiaAnnotationHashKey = "nvidia.com/last-applied-hash"

	// VGPULicensingConfigMountPath indicates target mount path for vGPU licensing configuration file
	VGPULicensingConfigMountPath = "/drivers/gridd.conf"
	// VGPULicensingFileName is the vGPU licensing configuration filename
	VGPULicensingFileName = "gridd.conf"
	// NLSClientTokenMountPath indicates the target mount path for NLS client config token file (.tok)
	NLSClientTokenMountPath = "/drivers/ClientConfigToken/client_configuration_token.tok"
	// NLSClientTokenFileName is the NLS client config token filename
	NLSClientTokenFileName = "client_configuration_token.tok"
	// VGPULicensingConfigDirMountPath indicates the target mount path for the directory holding the
	// vGPU licensing configuration files. This mount does not use a subPath, so kubelet keeps its
	// contents in sync with the backing Secret/ConfigMap while the driver pod is running.
	VGPULicensingConfigDirMountPath = "/drivers/licensing-config"
	// VGPUTopologyConfigMountPath indicates target mount path for vGPU topology daemon configuration file
	VGPUTopologyConfigMountPath = "/etc/nvidia/nvidia-topologyd.conf"
	// VGPUTopologyConfigFileName is the vGPU topology daemon configuration filename
	VGPUTopologyConfigFileName = "nvidia-topologyd.conf"

	// NVIDIADriverControllerIndexKey provides quick lookups for DaemonSets owned by an NVIDIADriver instance
	NVIDIADriverControllerIndexKey = "metadata.nvidiadriver.controller"

	// DefaultNVIDIADriverName is the Helm-managed fallback NVIDIADriver.
	DefaultNVIDIADriverName = "default"
	// NVIDIADriverOwnerLabel is an operator-managed node label used to route each GPU node to one NVIDIADriver.
	NVIDIADriverOwnerLabel = "nvidia.com/gpu-operator.driver.owner"

	// ServiceMonitorCRDName is the name of the CRD defining the ServiceMonitor kind. The
	// Operator cache watches only this CRD, so every lookup must use this name.
	ServiceMonitorCRDName = "servicemonitors.monitoring.coreos.com"

	// MinimumGDSVersionForOpenRM indicates the minimum GDS version that is supported only with OpenRM driver
	MinimumGDSVersionForOpenRM = "v2.17.5"

	// DCGMExporterMetricsConfigDir is where the Operator mounts the custom metrics ConfigMap in
	// the exporter container. It is a directory mount without subPath, so the kubelet updates
	// the CSV when the ConfigMap changes and the exporter can reload it.
	DCGMExporterMetricsConfigDir = "/etc/dcgm-exporter/operator/metrics"
	// DCGMExporterMetricsConfigKey is the ConfigMap key, and the file name, of the custom metrics CSV.
	DCGMExporterMetricsConfigKey = "dcgm-metrics.csv"
	// DCGMExporterOldMetricsConfigPath is the custom metrics CSV path used before the ConfigMap
	// moved to DCGMExporterMetricsConfigDir. The Operator still mounts the CSV there with
	// subPath, which the kubelet never updates, so args that name this path keep working. A user
	// DCGM_EXPORTER_COLLECTORS with this value is rewritten to the new path so that it reloads.
	DCGMExporterOldMetricsConfigPath = "/etc/dcgm-exporter/dcgm-metrics.csv"
)
