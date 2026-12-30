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

package baseline

import (
	"context"

	"github.com/NVIDIA/gpu-operator/internal/certification"
	"github.com/NVIDIA/gpu-operator/internal/certification/k8s"
	"github.com/NVIDIA/gpu-operator/internal/certification/testsuite/clusterpolicy"
)

type Operands struct{}

func (o *Operands) Name() string {
	return "operand-verification"
}

func (o *Operands) Run(ctx context.Context, clients *k8s.Clients, cfg certification.Config) *certification.TestResult {
	result := certification.NewTestResult(o.Name())
	defer result.Finalize()

	timeout := cfg.ParseTimeout()

	clusterPolicy, err := clients.GetClusterPolicy(ctx)
	if err != nil {
		result.Fail("failed to get ClusterPolicy: %v", err)
		return result
	}

	// Check driver pods (skip if driver is disabled or pre-installed on host)
	if clients.HasDriverPods(ctx, cfg.Namespace) {
		if err := clients.WaitForPodsReady(ctx, cfg.Namespace, k8s.DriverLabelSelector, timeout); err != nil {
			result.Fail("driver pods: %v", err)
			return result
		}
		result.AddDetail("driver pods: ready")
	} else {
		result.AddDetail("driver pods: skipped (no operator-managed driver pods found)")
	}

	operands := []struct {
		label   string
		enabled bool
	}{
		{clusterpolicy.ToolkitAppLabel, clusterPolicy.Spec.Toolkit.IsEnabled()},
		{clusterpolicy.DevicePluginAppLabel, clusterPolicy.Spec.DevicePlugin.IsEnabled()},
		{clusterpolicy.DCGMExporterAppLabel, clusterPolicy.Spec.DCGMExporter.IsEnabled()},
		{clusterpolicy.GFDAppLabel, clusterPolicy.Spec.GPUFeatureDiscovery.IsEnabled()},
		// The validator has no enabled field; the operator always deploys it.
		{clusterpolicy.ValidatorAppLabel, true},
	}

	for _, operand := range operands {
		if !operand.enabled {
			result.AddDetail("%s: skipped (disabled in ClusterPolicy)", operand.label)
			continue
		}
		if err := clients.WaitForPodReady(ctx, cfg.Namespace, operand.label, timeout); err != nil {
			result.Fail("operand %s: %v", operand.label, err)
			return result
		}
		result.AddDetail("%s: ready", operand.label)
	}

	return result
}
