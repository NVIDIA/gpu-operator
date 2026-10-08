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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/source"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

type ctrlManager ctrl.Manager
type SyncingSource source.SyncingSource

// driverSpec is a wrapper of NVIDIADriverSpec with an additional ImagePath field
// which is to be populated with the fully-qualified image path.
type driverSpec struct {
	Spec             *nvidiav1alpha1.NVIDIADriverSpec
	AppName          string
	Name             string
	ImagePath        string
	ManagerImagePath string
	OSVersion        string
}

// gdsDriverSpec is a wrapper of GPUDirectStorageSpec with an additional ImagePath field
// which is to be populated with the fully-qualified image path.
type gdsDriverSpec struct {
	Spec      *nvidiav1alpha1.GPUDirectStorageSpec
	ImagePath string
}

// gdrcopyDriverSpec is a wrapper of GDRCopySpec with an additional ImagePath field
// which is to be populated with the fully-qualified image path.
type gdrcopyDriverSpec struct {
	Spec      *nvidiav1alpha1.GDRCopySpec
	ImagePath string
}

// draDriverSpec is a wrapper of DRADriverSpec with derived values used to render
// the DRA driver containers and the driver-validation init container.
type draDriverSpec struct {
	Spec                   *nvidiav1alpha1.DRADriverSpec
	ImagePath              string
	InitImagePath          string
	InitContainerResources *nvidiav1.ResourceRequirements
	IMEXDaemonLifecycle    string
	ManagesIMEXDaemons     bool
}

// dcgmSpec is a wrapper of DCGMSpec with the resolved image path.
type dcgmSpec struct {
	Spec      *nvidiav1.DCGMSpec
	ImagePath string
}

// dcgmRenderData is the templating data for the standalone DCGM hostengine manifests.
type dcgmRenderData struct {
	DCGM       *dcgmSpec
	Daemonsets *nvidiav1.DaemonsetsSpec
	Namespace  string
	// OpenshiftVersion gates OpenShift-only objects (SecurityContextConstraints); empty
	// on vanilla Kubernetes.
	OpenshiftVersion string
	// ResourceClaimAPIVersion is the apiVersion to render on ResourceClaimTemplate
	// objects, determined from the resource.k8s.io version served by the cluster.
	ResourceClaimAPIVersion string
}

// dcgmExporterSpec is a wrapper of DCGMExporterSpec with the resolved image path.
type dcgmExporterSpec struct {
	Spec      *nvidiav1.DCGMExporterSpec
	ImagePath string
}

// dcgmExporterRenderData is the templating data for the dcgm-exporter manifests. Values
// that mirror the ClusterPolicy TransformDCGMExporter logic are precomputed in
// getManifestObjects so the templates stay declarative.
type dcgmExporterRenderData struct {
	DCGMExporter *dcgmExporterSpec
	Daemonsets   *nvidiav1.DaemonsetsSpec
	Namespace    string
	// OpenshiftVersion gates OpenShift-only objects (SecurityContextConstraints); empty
	// on vanilla Kubernetes.
	OpenshiftVersion string
	// ResourceClaimAPIVersion is the apiVersion to render on ResourceClaimTemplate objects.
	ResourceClaimAPIVersion      string
	RemoteHostEngine             string
	Collectors                   string
	HPCJobMappingDir             string
	PodLabelAllowlistRegex       string
	EnablePodLabels              bool
	EnablePodUID                 bool
	HostPID                      bool
	HostNetwork                  bool
	MetricsConfigName            string
	ServiceMonitorEnabled        bool
	ServiceMonitorName           string
	PodResourcesDir              string
	ServiceAnnotations           map[string]string
	ServiceType                  string
	ServiceInternalTrafficPolicy string
	// ServiceAccountName is the ServiceAccount the operands reference; CreateServiceAccount
	// reports whether the operator owns its lifecycle (false = supplied by the user).
	ServiceAccountName   string
	CreateServiceAccount bool
}

// gpuConfigManagerSpec is a wrapper of GPUConfigManagerSpec with the resolved image
// path and the GPU configuration manager's configurable environment.
type gpuConfigManagerSpec struct {
	Spec      *nvidiav1.GPUConfigManagerSpec
	ImagePath string
	Env       []nvidiav1.EnvVar
}

// gpuConfigManagerRenderData is the templating data for the DRA-stack GPU
// configuration manager manifests.
type gpuConfigManagerRenderData struct {
	GPUConfigManager *gpuConfigManagerSpec
	// PullSpec carries the image pull policy and secrets.
	PullSpec   *nvidiav1alpha1.DRADriverSpec
	HostPaths  *nvidiav1alpha1.HostPathsSpec
	Daemonsets *nvidiav1.DaemonsetsSpec
	Namespace  string
	// OpenshiftVersion gates OpenShift-only objects; empty on vanilla Kubernetes.
	OpenshiftVersion string
}

// validatorRenderData is the templating data for the DRA validator manifests. It
// reuses draDriverSpec so .Validator.ImagePath carries the gpu-operator image (which
// runs in the validator) and .Validator.Spec exposes the image pull settings.
type validatorRenderData struct {
	Validator  *draDriverSpec
	Daemonsets *nvidiav1.DaemonsetsSpec
	Namespace  string
	// OpenshiftVersion gates OpenShift-only objects (SecurityContextConstraints); empty
	// on vanilla Kubernetes.
	OpenshiftVersion string
	// ResourceClaimAPIVersion is the apiVersion to render on the ResourceClaimTemplate,
	// determined from the resource.k8s.io version served by the cluster.
	ResourceClaimAPIVersion string
}

// draDriverRenderData is the templating data for the DRA driver manifests.
type draDriverRenderData struct {
	DRADriver  *draDriverSpec
	HostPaths  *nvidiav1alpha1.HostPathsSpec
	Daemonsets *nvidiav1.DaemonsetsSpec
	Namespace  string
	// OpenshiftVersion gates OpenShift-only objects (SecurityContextConstraints); empty
	// on vanilla Kubernetes.
	OpenshiftVersion string
	// DeviceClassAPIVersion is the apiVersion to render on DeviceClass objects,
	// determined from the resource.k8s.io version served by the cluster.
	DeviceClassAPIVersion string
	FeatureGates          map[string]bool
	MPSSupport            bool
	PassthroughSupport    bool
	// GPUsHealthcheckPort and ComputeDomainsHealthcheckPort are the resolved gRPC health
	// service ports of the two kubelet-plugin containers (the spec value, or the
	// per-container default); a negative value omits the startup and liveness probes.
	GPUsHealthcheckPort           int32
	ComputeDomainsHealthcheckPort int32
	// GPUConfigGateEnv is spec.gpuConfigManager.env with one entry per name, passed
	// to the gpu-config init container whether or not the GPU configuration manager
	// is enabled.
	GPUConfigGateEnv []nvidiav1.EnvVar
}
