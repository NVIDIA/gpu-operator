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

package allocator

import (
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpuv1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

func TestAdmissionRetentionAndIdempotence(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, admissionv1.AddToScheme(scheme))
	// Controller reconciliation must preserve the chart's ownership of the policy.
	policy := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{
		Name:        admissionPolicyName,
		Annotations: map[string]string{"meta.helm.sh/release-name": "gpu-operator"},
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()
	require.NoError(t, EnsureAdmission(t.Context(), c))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(policy), policy))
	require.Equal(t, "gpu-operator", policy.Annotations["meta.helm.sh/release-name"])
	require.Empty(t, policy.OwnerReferences, "deleting a source must not garbage-collect admission")
	require.NotNil(t, policy.Spec.FailurePolicy)
	require.Equal(t, admissionv1.Ignore, *policy.Spec.FailurePolicy)
	require.Equal(t, "GPUCluster", policy.Spec.ParamKind.Kind)
	require.Equal(t, []admissionv1.OperationType{admissionv1.Create, admissionv1.Update}, policy.Spec.MatchConstraints.ResourceRules[0].Operations)
	require.Equal(t, []string{"clusterpolicies"}, policy.Spec.MatchConstraints.ResourceRules[0].Resources)
	require.Len(t, policy.Spec.Validations, 2)
	require.Equal(t, "request.operation != 'CREATE'", policy.Spec.Validations[0].Expression)
	require.Equal(t, "request.operation != 'UPDATE' || !variables.usesLegacyDriver || variables.usedLegacyDriver", policy.Spec.Validations[1].Expression)
	revision := policy.ResourceVersion
	require.NoError(t, EnsureAdmission(t.Context(), c))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(policy), policy))
	require.Equal(t, revision, policy.ResourceVersion)
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: admissionPolicyName}, binding))
	require.Empty(t, binding.OwnerReferences, "deleting a source must not garbage-collect admission")
	require.NotNil(t, binding.Spec.ParamRef.Selector)
	require.Equal(t, admissionv1.AllowAction, *binding.Spec.ParamRef.ParameterNotFoundAction)
	require.Equal(t, []admissionv1.ValidationAction{admissionv1.Deny}, binding.Spec.ValidationActions)
}

func TestNodeModeAdmissionOwnership(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, gpuv1alpha1.AddToScheme(scheme))
	cp := &gpuv1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy", UID: "cp"}}
	gc := &gpuv1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "gpu-cluster", UID: "gc"}}
	key := client.ObjectKey{Name: NodeModePolicyName}

	t.Run("operator-managed", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		require.NoError(t, EnsureNodeModeAdmission(t.Context(), c, cp))
		policy := &admissionv1.ValidatingAdmissionPolicy{}
		binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
		require.NoError(t, c.Get(t.Context(), key, policy))
		require.NoError(t, c.Get(t.Context(), key, binding))
		require.Nil(t, policy.Spec.ParamKind)
		require.Nil(t, binding.Spec.ParamRef)
		require.Equal(t, policy.Name, binding.Spec.PolicyName)
		require.Equal(t, []admissionv1.ValidationAction{admissionv1.Deny}, binding.Spec.ValidationActions)
		require.Len(t, policy.OwnerReferences, 1)
		require.Equal(t, cp.UID, policy.OwnerReferences[0].UID)
		require.Equal(t, policy.OwnerReferences, binding.OwnerReferences)

		require.NoError(t, EnsureNodeModeAdmission(t.Context(), c, gc))
		for _, obj := range []client.Object{policy, binding} {
			require.NoError(t, c.Get(t.Context(), key, obj))
			owners := obj.GetOwnerReferences()
			require.Len(t, owners, 2)
			require.Equal(t, cp.UID, owners[0].UID)
			require.Equal(t, gc.UID, owners[1].UID)
		}
		policyRevision, bindingRevision := policy.ResourceVersion, binding.ResourceVersion
		require.NoError(t, EnsureNodeModeAdmission(t.Context(), c, gc))
		require.NoError(t, c.Get(t.Context(), key, policy))
		require.NoError(t, c.Get(t.Context(), key, binding))
		require.Equal(t, policyRevision, policy.ResourceVersion)
		require.Equal(t, bindingRevision, binding.ResourceVersion)
	})

	t.Run("Helm-managed", func(t *testing.T) {
		meta := metav1.ObjectMeta{Name: NodeModePolicyName, Annotations: map[string]string{"meta.helm.sh/release-name": "gpu-operator"}}
		policy := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: meta}
		binding := &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: meta}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, binding).Build()
		require.NoError(t, EnsureNodeModeAdmission(t.Context(), c, gc))
		for _, obj := range []client.Object{policy, binding} {
			require.NoError(t, c.Get(t.Context(), key, obj))
			require.Equal(t, meta.Annotations, obj.GetAnnotations())
			require.Empty(t, obj.GetOwnerReferences())
		}
	})
}
