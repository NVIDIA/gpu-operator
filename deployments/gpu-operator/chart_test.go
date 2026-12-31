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
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

func TestOperatorRejectsInvalidReplicaCount(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	for _, replicas := range []int{0, -1} {
		t.Run(fmt.Sprint(replicas), func(t *testing.T) {
			cmd := exec.Command("helm", "template", "gpu-operator", ".", "--values", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf("operator:\n  replicaCount: %d\n", replicas))
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), "operator.replicaCount must be at least 1")
		})
	}
}

func TestNVIDIADriverCleanupPolicy(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	for _, cleanupCRD := range []bool{false, true} {
		for _, deployDefaultCR := range []bool{false, true} {
			t.Run(fmt.Sprintf("cleanupCRD=%t/deployDefaultCR=%t", cleanupCRD, deployDefaultCR), func(t *testing.T) {
				cmd := exec.Command("helm", "template", "gpu-operator", ".", "--is-upgrade",
					"--namespace", "gpu-operator", "--values", "-")
				cmd.Stdin = strings.NewReader(fmt.Sprintf("driver:\n  nvidiaDriverCRD:\n    enabled: true\n    deployDefaultCR: %t\noperator:\n  cleanupCRD: %t\n", deployDefaultCR, cleanupCRD))
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				var foundDriver bool
				var cleanupResources int
				for doc := range strings.SplitSeq(string(out), "\n---\n") {
					var meta metav1.PartialObjectMetadata
					require.NoError(t, yaml.Unmarshal([]byte(doc), &meta))
					if meta.Kind == "NVIDIADriver" {
						foundDriver = true
						require.Equal(t, "default", meta.Name)
						// Helm must be free to delete the CR when an upgrade stops rendering it.
						require.NotContains(t, meta.Annotations, "helm.sh/resource-policy")
					}
					if meta.Name == "gpu-operator-cleanup-crd" && meta.Kind == "Job" {
						require.Equal(t, "pre-delete", meta.Annotations["helm.sh/hook"])
						require.NotContains(t, doc, "--filepath=/opt/gpu-operator/nvidia.com_nvidiadrivers.yaml")
					}
					if meta.Name != "gpu-operator-cleanup-nvidiadriver-crd" {
						continue
					}
					cleanupResources++
					require.Equal(t, "post-delete", meta.Annotations["helm.sh/hook"])
					require.Equal(t, "hook-succeeded,before-hook-creation", meta.Annotations["helm.sh/hook-delete-policy"])
					switch meta.Kind {
					case "Job":
						var job batchv1.Job
						require.NoError(t, yaml.Unmarshal([]byte(doc), &job))
						require.Equal(t, "1", meta.Annotations["helm.sh/hook-weight"])
						require.Equal(t, meta.Name, job.Spec.Template.Spec.ServiceAccountName)
						require.Equal(t, []string{"delete", "--filepath=/opt/gpu-operator/nvidia.com_nvidiadrivers.yaml"}, job.Spec.Template.Spec.Containers[0].Args)
					case "ClusterRole":
						var role rbacv1.ClusterRole
						require.NoError(t, yaml.Unmarshal([]byte(doc), &role))
						require.Equal(t, "0", meta.Annotations["helm.sh/hook-weight"])
						require.Equal(t, []rbacv1.PolicyRule{{APIGroups: []string{"apiextensions.k8s.io"}, Resources: []string{"customresourcedefinitions"}, ResourceNames: []string{"nvidiadrivers.nvidia.com"}, Verbs: []string{"delete"}}}, role.Rules)
					case "ClusterRoleBinding":
						var binding rbacv1.ClusterRoleBinding
						require.NoError(t, yaml.Unmarshal([]byte(doc), &binding))
						require.Equal(t, "0", meta.Annotations["helm.sh/hook-weight"])
						require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: meta.Name}, binding.RoleRef)
						require.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Name: meta.Name, Namespace: "gpu-operator"}}, binding.Subjects)
					case "ServiceAccount":
						require.Equal(t, "0", meta.Annotations["helm.sh/hook-weight"])
						require.Equal(t, "gpu-operator", meta.Namespace)
					default:
						t.Fatalf("unexpected cleanup resource kind %s", meta.Kind)
					}
				}
				require.Equal(t, deployDefaultCR, foundDriver)
				if cleanupCRD {
					require.Equal(t, 4, cleanupResources)
				} else {
					require.Zero(t, cleanupResources)
				}
			})
		}
	}
}

// renderChart returns the operator Deployment and, if rendered, its PodDisruptionBudget.
func renderChart(t *testing.T, values string) (*appsv1.Deployment, *policyv1.PodDisruptionBudget) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "gpu-operator", "--values", "-")
	cmd.Stdin = strings.NewReader(values)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, stderr.String())

	var deployment *appsv1.Deployment
	var pdb *policyv1.PodDisruptionBudget
	for doc := range strings.SplitSeq(string(out), "\n---\n") {
		var meta metav1.PartialObjectMetadata
		require.NoError(t, yaml.Unmarshal([]byte(doc), &meta))
		if meta.Name != "gpu-operator" {
			continue
		}
		switch meta.Kind {
		case "Deployment":
			deployment = &appsv1.Deployment{}
			require.NoError(t, yaml.Unmarshal([]byte(doc), deployment))
		case "PodDisruptionBudget":
			pdb = &policyv1.PodDisruptionBudget{}
			require.NoError(t, yaml.Unmarshal([]byte(doc), pdb))
		}
	}
	require.NotNil(t, deployment)
	return deployment, pdb
}

func requireSoftPodAntiAffinity(t *testing.T, deployment *appsv1.Deployment) {
	t.Helper()
	podAntiAffinity := deployment.Spec.Template.Spec.Affinity.PodAntiAffinity
	require.NotNil(t, podAntiAffinity)
	require.Empty(t, podAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution)
	require.Len(t, podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 1)
	term := podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm
	require.Equal(t, "kubernetes.io/hostname", term.TopologyKey)
	require.Equal(t, deployment.Spec.Selector, term.LabelSelector)
}

func TestOperatorHighAvailability(t *testing.T) {
	testCases := map[string]struct {
		values string
		check  func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget)
	}{
		"defaults render one replica, no anti-affinity and no PDB": {
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.Equal(t, int32(1), *deployment.Spec.Replicas)
				require.Nil(t, deployment.Spec.Template.Spec.Affinity.PodAntiAffinity)
				require.Nil(t, pdb)
			},
		},
		"two replicas render soft anti-affinity and a PDB": {
			values: "operator: {replicaCount: 2}",
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				requireSoftPodAntiAffinity(t, deployment)
				require.NotNil(t, pdb)
				require.Equal(t, intstr.FromInt32(1), *pdb.Spec.MinAvailable)
				require.NotNil(t, pdb.Spec.UnhealthyPodEvictionPolicy)
				require.Equal(t, policyv1.AlwaysAllow, *pdb.Spec.UnhealthyPodEvictionPolicy)
				require.Equal(t, deployment.Spec.Selector, pdb.Spec.Selector)
			},
		},
		"two replicas with user-provided affinity render both the user's node affinity and HA anti-affinity": {
			// This is the user's intended node affinity
			values: `
operator:
  replicaCount: 2
  affinity:
    nodeAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
      - weight: 1
        preference:
          matchExpressions:
          - {key: example.com/pool, operator: Exists}
`,
			check: func(t *testing.T, deployment *appsv1.Deployment, _ *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				// Check if the rendered helm template includes user's intended node affinity
				terms := deployment.Spec.Template.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
				require.Len(t, terms, 1)
				require.Equal(t, "example.com/pool", terms[0].Preference.MatchExpressions[0].Key)
				// Check if the rendered helm template includes the HA node affinity
				requireSoftPodAntiAffinity(t, deployment)
			},
		},
		"two replicas with HA keys missing (--reuse-values from an older chart) render soft anti-affinity and a PDB": {
			// A null value deletes the key from the merged values. This copies the
			// values that an older release has: the release has no podAntiAffinity
			// or podDisruptionBudget keys.
			values: `
operator:
  replicaCount: 2
  podAntiAffinity: null
  podDisruptionBudget: null
`,
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				requireSoftPodAntiAffinity(t, deployment)
				require.NotNil(t, pdb)
				require.Equal(t, deployment.Spec.Selector, pdb.Spec.Selector)
			},
		},
		"two replicas with HA features disabled render no anti-affinity and no PDB": {
			values: `
operator:
  replicaCount: 2
  podAntiAffinity: {enabled: false}
  podDisruptionBudget: {enabled: false}
`,
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				require.Nil(t, deployment.Spec.Template.Spec.Affinity.PodAntiAffinity)
				require.Nil(t, pdb)
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			deployment, pdb := renderChart(t, tc.values)
			tc.check(t, deployment, pdb)
		})
	}
}
