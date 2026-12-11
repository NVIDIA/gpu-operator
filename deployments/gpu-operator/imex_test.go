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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/render"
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
		wantControllerEnv      []nvidiav1.EnvVar
		wantPluginEnv          []nvidiav1.EnvVar
		wantStaticGatesEnabled bool
	}{
		"defaults": {},
		"overrides": {
			values: `
draDriver:
  featureGates:
    ComputeDomainDaemonSet: true
    ComputeDomainChannelReservations: true
  computeDomains:
    controller:
      env:
      - name: IMEX_DAEMON_LIFECYCLE
        value: static
      - name: IMEX_MAX_CHANNELS
        value: "64"
    kubeletPlugin:
      env:
      - name: IMEX_DAEMON_LIFECYCLE
        value: static
`,
			wantControllerEnv: []nvidiav1.EnvVar{
				{Name: "IMEX_DAEMON_LIFECYCLE", Value: "static"},
				{Name: "IMEX_MAX_CHANNELS", Value: "64"},
			},
			wantPluginEnv:          []nvidiav1.EnvVar{{Name: "IMEX_DAEMON_LIFECYCLE", Value: "static"}},
			wantStaticGatesEnabled: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := helmIMEXTemplate(t, "templates/gpucluster.yaml", gpuClusterValues+tc.values)
			var cr nvidiav1alpha1.GPUCluster
			require.NoError(t, yaml.UnmarshalStrict(out, &cr))
			require.Equal(t, tc.wantControllerEnv, cr.Spec.DRADriver.ComputeDomains.Controller.Env)
			require.Equal(t, tc.wantPluginEnv, cr.Spec.DRADriver.ComputeDomains.KubeletPlugin.Env)
			require.Equal(t, tc.wantStaticGatesEnabled, cr.Spec.DRADriver.FeatureGates["ComputeDomainDaemonSet"], "ComputeDomainDaemonSet")
			require.Equal(t, tc.wantStaticGatesEnabled, cr.Spec.DRADriver.FeatureGates["ComputeDomainChannelReservations"], "ComputeDomainChannelReservations")
		})
	}
}

// TestDRAOperandPermissions verifies the Helm and OLM grants for the DRA
// operand roles and the OpenShift-specific daemon binding.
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
	clusterGrants := map[string][]rbacv1.PolicyRule{
		"Helm": helmRole.Rules,
		"OLM":  olmRules,
	}
	namespacedGrants := map[string][]rbacv1.PolicyRule{
		"Helm": slices.Concat(helmRole.Rules, helmNamespacedRole.Rules),
		"OLM":  slices.Concat(olmRules, olmNamespacedRules),
	}
	t.Run("operand roles", func(t *testing.T) {
		fixture, err := os.ReadFile("../../internal/state/testdata/golden/gpucluster-dra-driver-full-spec.yaml")
		require.NoError(t, err)
		checked := 0
		for doc := range strings.SplitSeq(string(fixture), "---") {
			var role rbacv1.Role
			require.NoError(t, yaml.Unmarshal([]byte(doc), &role))
			switch role.Kind {
			case "Role":
				requireDRAOperandGrants(t, role.Name, role.Rules, namespacedGrants)
			case "ClusterRole":
				requireDRAOperandGrants(t, role.Name, role.Rules, clusterGrants)
			default:
				continue
			}
			checked++
		}
		require.Positive(t, checked)
	})

	t.Run("OpenShift daemon binding", func(t *testing.T) {
		const namespace = "test-operator"
		const bindingName = "compute-domain-daemon-openshift-anyuid-role-binding"
		const roleName = "system:openshift:scc:anyuid"
		renderer := render.NewRenderer([]string{"../../manifests/state-dra-driver/0120_compute-domain-daemon-rbac.yaml"})
		objects, err := renderer.RenderObjects(&render.TemplatingData{Data: map[string]any{
			"Namespace":        namespace,
			"OpenshiftVersion": "4.20",
			"DRADriver":        map[string]any{"ManagesIMEXDaemons": true},
		}})
		require.NoError(t, err)
		index := slices.IndexFunc(objects, func(obj *unstructured.Unstructured) bool {
			return obj.GetKind() == "ClusterRoleBinding" && obj.GetName() == bindingName
		})
		require.NotEqual(t, -1, index, "expected OpenShift anyuid binding to render")
		require.Equal(t, map[string]any{
			"apiGroup": rbacv1.GroupName,
			"kind":     "ClusterRole",
			"name":     roleName,
		}, objects[index].Object["roleRef"])
		require.Equal(t, []any{map[string]any{
			"kind":      "ServiceAccount",
			"name":      "compute-domain-daemon-service-account",
			"namespace": namespace,
		}}, objects[index].Object["subjects"])

		// Binding an existing ClusterRole requires its permissions at the
		// scope of the binding when the operator has no explicit bind grant.
		requireDRAOperandGrants(t, bindingName, []rbacv1.PolicyRule{
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterrolebindings"}, Verbs: []string{"create", "list", "watch"}},
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterrolebindings"}, ResourceNames: []string{bindingName}, Verbs: []string{"update"}},
			{APIGroups: []string{"security.openshift.io"}, Resources: []string{"securitycontextconstraints"}, ResourceNames: []string{"anyuid"}, Verbs: []string{"use"}},
		}, clusterGrants)
	})
}

// requireDRAOperandGrants checks each permission at the scope used by the operand.
func requireDRAOperandGrants(t *testing.T, name string, rules []rbacv1.PolicyRule, grantsBySource map[string][]rbacv1.PolicyRule) {
	t.Helper()
	contains := func(values []string, value string) bool {
		return slices.Contains(values, value) || slices.Contains(values, "*")
	}
	for source, grants := range grantsBySource {
		for _, rule := range rules {
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					for _, verb := range rule.Verbs {
						covered := slices.ContainsFunc(grants, func(grant rbacv1.PolicyRule) bool {
							if !contains(grant.APIGroups, group) || !contains(grant.Resources, resource) || !contains(grant.Verbs, verb) {
								return false
							}
							if len(grant.ResourceNames) == 0 {
								return true
							}
							return len(rule.ResourceNames) > 0 && !slices.ContainsFunc(rule.ResourceNames, func(name string) bool { return !slices.Contains(grant.ResourceNames, name) })
						})
						require.True(t, covered, "%s lacks %s on %s/%s (names %v) for %s", source, verb, group, resource, rule.ResourceNames, name)
					}
				}
			}
		}
	}
}

func TestDRACRDPackagesMatch(t *testing.T) {
	require.NoFileExists(t, "crds/kustomization.yaml")
	require.NoFileExists(t, "../../bundle/manifests/kustomization.yaml")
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
