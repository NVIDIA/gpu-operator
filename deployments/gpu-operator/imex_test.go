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

package gpuoperator

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

const gpuClusterValues = `
clusterPolicy:
  deployCR: false
gpuCluster:
  deployCR: true
driver:
  nvidiaDriverCRD:
    enabled: true
`

func TestDRAUpgradeCRDHook(t *testing.T) {
	for name, tc := range map[string]struct {
		values     string
		upgradeDRA bool
	}{
		"ClusterPolicy with pinned image": {values: "operator: {version: v26.7.3}\n"},
		"chart-managed GPUCluster":        {values: gpuClusterValues, upgradeDRA: true},
		"operator only":                   {values: "clusterPolicy: {deployCR: false}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			out := helmIMEXTemplate(t, "templates/upgrade_crd.yaml", "nfd: {enabled: false}\n"+tc.values)
			var job *batchv1.Job
			for doc := range strings.SplitSeq(string(out), "\n---\n") {
				var candidate batchv1.Job
				require.NoError(t, yaml.Unmarshal([]byte(doc), &candidate))
				if candidate.Kind == "Job" {
					job = &candidate
					break
				}
			}
			require.NotNil(t, job)
			require.Equal(t, "pre-upgrade", job.Annotations["helm.sh/hook"])
			require.Len(t, job.Spec.Template.Spec.Containers, 1)
			container := job.Spec.Template.Spec.Containers[0]
			require.Equal(t, []string{"/usr/bin/manage-crds"}, container.Command)
			want := []string{
				"apply",
				"--filepath=/opt/gpu-operator/nvidia.com_clusterpolicies.yaml",
				"--filepath=/opt/gpu-operator/nvidia.com_nvidiadrivers.yaml",
				"--filepath=/opt/gpu-operator/nvidia.com_gpuclusters.yaml",
			}
			if tc.upgradeDRA {
				want = append(want, "--filepath=/opt/gpu-operator/dra-crds")
			}
			require.Equal(t, want, container.Args)
		})
	}
}

func helmIMEXTemplate(t *testing.T, template, values string) []byte {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}
	cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "test-operator", "--api-versions", "resource.k8s.io/v1/DeviceClass", "--show-only", template, "--values", "-")
	cmd.Stdin = strings.NewReader(values)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return out
}

func TestGPUClusterIMEXValues(t *testing.T) {
	for name, tc := range map[string]struct {
		values                 string
		want                   nvidiav1alpha1.DRADriverIMEXSpec
		wantStaticGatesEnabled bool
	}{
		"defaults": {want: nvidiav1alpha1.DRADriverIMEXSpec{HostSocketPath: "/etc/nvidia-imex/imex_ctrl.sock", MaxChannels: new(int32(2048)), Config: map[string]string{}}},
		"overrides": {
			values: `
draDriver:
  featureGates:
    ComputeDomainDaemonSet: true
    ComputeDomainChannelReservations: true
  computeDomains:
    imex:
      daemonLifecycle: static
      # Helm upgrades can reuse values supplied with an earlier release.
      mode: driverManaged
      isolation: deprecated
      hostSocketPath: /custom/imex.sock
      maxChannels: 64
      config:
        IMEX_SERVER_PORT: "50000"
`,
			want:                   nvidiav1alpha1.DRADriverIMEXSpec{DaemonLifecycle: "static", HostSocketPath: "/custom/imex.sock", MaxChannels: new(int32(64)), Config: map[string]string{"IMEX_SERVER_PORT": "50000"}},
			wantStaticGatesEnabled: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := helmIMEXTemplate(t, "templates/gpucluster.yaml", gpuClusterValues+tc.values)
			var cr nvidiav1alpha1.GPUCluster
			require.NoError(t, yaml.UnmarshalStrict(out, &cr))
			require.Equal(t, tc.want, cr.Spec.DRADriver.ComputeDomains.IMEX)
			require.Equal(t, tc.wantStaticGatesEnabled, cr.Spec.DRADriver.FeatureGates["ComputeDomainDaemonSet"], "ComputeDomainDaemonSet")
			require.Equal(t, tc.wantStaticGatesEnabled, cr.Spec.DRADriver.FeatureGates["ComputeDomainChannelReservations"], "ComputeDomainChannelReservations")
		})
	}
}

// TestDRAOperandPermissions prevents RBAC escalation failures when the operator
// grants the roles in the fully rendered DRA manifest fixture.
func TestDRAOperandPermissions(t *testing.T) {
	var helmRole rbacv1.ClusterRole
	var helmNamespacedRole rbacv1.Role
	require.NoError(t, yaml.Unmarshal(helmIMEXTemplate(t, "templates/role.yaml", ""), &helmNamespacedRole))
	require.NoError(t, yaml.Unmarshal(helmIMEXTemplate(t, "templates/clusterrole.yaml", ""), &helmRole))
	csvBytes, err := os.ReadFile("../../bundle/manifests/gpu-operator-certified.clusterserviceversion.yaml")
	require.NoError(t, err)
	var csv operatorsv1alpha1.ClusterServiceVersion
	require.NoError(t, yaml.Unmarshal(csvBytes, &csv))
	strategy := csv.Spec.InstallStrategy.StrategySpec
	var olmRules []rbacv1.PolicyRule
	for _, permissions := range strategy.ClusterPermissions {
		if permissions.ServiceAccountName == "gpu-operator" {
			olmRules = append(olmRules, permissions.Rules...)
		}
	}
	require.NotEmpty(t, olmRules)
	var olmNamespacedRules []rbacv1.PolicyRule
	for _, permissions := range strategy.Permissions {
		if permissions.ServiceAccountName == "gpu-operator" {
			olmNamespacedRules = append(olmNamespacedRules, permissions.Rules...)
		}
	}
	require.NotEmpty(t, olmNamespacedRules)
	fixture, err := os.ReadFile("../../internal/state/testdata/golden/gpucluster-dra-driver-full-spec.yaml")
	require.NoError(t, err)
	checked := 0
	for doc := range strings.SplitSeq(string(fixture), "---") {
		var role struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Rules []rbacv1.PolicyRule `json:"rules"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(doc), &role))
		if role.Kind != "Role" && role.Kind != "ClusterRole" {
			continue
		}
		checked++
		grantsBySource := map[string][]rbacv1.PolicyRule{"helm": helmRole.Rules, "olm": olmRules}
		if role.Kind == "Role" {
			grantsBySource["helm"] = slices.Concat(helmRole.Rules, helmNamespacedRole.Rules)
			grantsBySource["olm"] = slices.Concat(olmRules, olmNamespacedRules)
		}
		for source, grants := range grantsBySource {
			for _, rule := range role.Rules {
				for _, group := range rule.APIGroups {
					for _, resource := range rule.Resources {
						for _, verb := range rule.Verbs {
							covered := slices.ContainsFunc(grants, func(grant rbacv1.PolicyRule) bool {
								contains := func(values []string, value string) bool {
									return slices.Contains(values, value) || slices.Contains(values, "*")
								}
								if !contains(grant.APIGroups, group) || !contains(grant.Resources, resource) || !contains(grant.Verbs, verb) {
									return false
								}
								if len(grant.ResourceNames) == 0 {
									return true
								}
								return len(rule.ResourceNames) > 0 && !slices.ContainsFunc(rule.ResourceNames, func(name string) bool { return !slices.Contains(grant.ResourceNames, name) })
							})
							require.True(t, covered, "%s lacks %s on %s/%s granted by %s", source, verb, group, resource, role.Metadata.Name)
						}
					}
				}
			}
		}
	}
	require.Greater(t, checked, 0)
}

func TestDRACRDPackagesMatch(t *testing.T) {
	names := []string{"computedomains", "computedomaincliques", "computedomaindaemonsets"}
	for _, name := range names {
		filename := "resource.nvidia.com_" + name + ".yaml"
		source, err := os.ReadFile(filepath.Join("../../config/crd/external", filename))
		require.NoError(t, err)
		for _, dir := range []string{"crds", "../../bundle/manifests"} {
			packaged, err := os.ReadFile(filepath.Join(dir, filename))
			require.NoError(t, err)
			require.Equal(t, string(source), string(packaged), "%s", filepath.Join(dir, filename))
		}
	}
}
