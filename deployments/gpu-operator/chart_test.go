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
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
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

func renderNVIDIADriver(t *testing.T, values string, extraArgs ...string) *nvidiav1alpha1.NVIDIADriver {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	args := append([]string{"template", "gpu-operator", ".", "--namespace", "gpu-operator", "--show-only", "templates/nvidiadriver.yaml", "--values", "-"}, extraArgs...)
	cmd := exec.Command("helm", args...)
	cmd.Stdin = strings.NewReader(values)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, stderr.String())

	var nvidiaDriver nvidiav1alpha1.NVIDIADriver
	require.NoError(t, yaml.Unmarshal(out, &nvidiaDriver))
	require.Equal(t, "NVIDIADriver", nvidiaDriver.Kind)
	return &nvidiaDriver
}

func TestNVIDIADriverLicensingConfig(t *testing.T) {
	sources := map[string]struct {
		key                string
		value              string
		expectedSecretName string
		expectedName       string
	}{
		"secretName": {
			key:                "secretName",
			value:              "vgpu-license",
			expectedSecretName: "vgpu-license",
		},
		"configMapName": {
			key:          "configMapName",
			value:        "vgpu-license-cm",
			expectedName: "vgpu-license-cm",
		},
	}

	testCases := map[string]struct {
		nlsLine            string
		extraArgs          []string
		expectedNLSEnabled bool
	}{
		"explicit false": {
			nlsLine:            "    nlsEnabled: false\n",
			expectedNLSEnabled: false,
		},
		"explicit true": {
			nlsLine:            "    nlsEnabled: true\n",
			expectedNLSEnabled: true,
		},
		"quoted string false": {
			nlsLine:            "    nlsEnabled: \"false\"\n",
			expectedNLSEnabled: false,
		},
		"quoted uppercase string FALSE": {
			nlsLine:            "    nlsEnabled: \"FALSE\"\n",
			expectedNLSEnabled: false,
		},
		"quoted string true": {
			nlsLine:            "    nlsEnabled: \"true\"\n",
			expectedNLSEnabled: true,
		},
		"quoted uppercase string TRUE": {
			nlsLine:            "    nlsEnabled: \"TRUE\"\n",
			expectedNLSEnabled: true,
		},
		"unset defaults to true": {
			expectedNLSEnabled: true,
		},
		"null defaults to true": {
			nlsLine:            "    nlsEnabled: null\n",
			expectedNLSEnabled: true,
		},
		"empty string defaults to true": {
			nlsLine:            "    nlsEnabled: \"\"\n",
			expectedNLSEnabled: true,
		},
		"set-string empty defaults to true": {
			extraArgs:          []string{"--set-string", "driver.licensingConfig.nlsEnabled="},
			expectedNLSEnabled: true,
		},
		"set-string false": {
			extraArgs:          []string{"--set-string", "driver.licensingConfig.nlsEnabled=false"},
			expectedNLSEnabled: false,
		},
		"set-string uppercase FALSE": {
			extraArgs:          []string{"--set-string", "driver.licensingConfig.nlsEnabled=FALSE"},
			expectedNLSEnabled: false,
		},
		"set-string true": {
			extraArgs:          []string{"--set-string", "driver.licensingConfig.nlsEnabled=true"},
			expectedNLSEnabled: true,
		},
	}

	for sourceName, source := range sources {
		t.Run(sourceName, func(t *testing.T) {
			for caseName, tc := range testCases {
				t.Run(caseName, func(t *testing.T) {
					values := fmt.Sprintf("driver:\n  nvidiaDriverCRD:\n    enabled: true\n  licensingConfig:\n    %s: %s\n%s",
						source.key, source.value, tc.nlsLine)
					nvidiaDriver := renderNVIDIADriver(t, values, tc.extraArgs...)
					require.NotNil(t, nvidiaDriver.Spec.LicensingConfig)
					require.Equal(t, source.expectedSecretName, nvidiaDriver.Spec.LicensingConfig.SecretName)
					require.Equal(t, source.expectedName, nvidiaDriver.Spec.LicensingConfig.Name)
					require.NotNil(t, nvidiaDriver.Spec.LicensingConfig.NLSEnabled)
					require.Equal(t, tc.expectedNLSEnabled, *nvidiaDriver.Spec.LicensingConfig.NLSEnabled)
				})
			}
		})
	}
}
