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
	"context"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const admissionPolicyName = "gpu-operator-clusterpolicy-creation"
const NodeModePolicyName = "gpu-operator-node-allocation-mode"

// EnsureAdmission also covers installations without Helm (including OLM).
// Retain this parameterized policy after source deletion: absence of GPUCluster
// allows CP creation. Ignore evaluation errors so a retained policy cannot block
// CP creation if the GPUCluster CRD is removed. The CP controller enforces ordering
// during reconciliation while admission registration or the parameter cache catches up.
func EnsureAdmission(ctx context.Context, c client.Client) error {
	spec := admissionv1.ValidatingAdmissionPolicySpec{
		FailurePolicy: new(admissionv1.Ignore),
		ParamKind:     &admissionv1.ParamKind{APIVersion: "nvidia.com/v1alpha1", Kind: "GPUCluster"},
		MatchConstraints: &admissionv1.MatchResources{MatchPolicy: new(admissionv1.Equivalent), NamespaceSelector: &metav1.LabelSelector{}, ObjectSelector: &metav1.LabelSelector{}, ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
			Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
			Rule:       admissionv1.Rule{APIGroups: []string{"nvidia.com"}, APIVersions: []string{"v1"}, Resources: []string{"clusterpolicies"}, Scope: new(admissionv1.ClusterScope)},
		}}}},
		// Missing driver fields default to an enabled, ClusterPolicy-managed driver.
		Variables: []admissionv1.Variable{
			{Name: "usesLegacyDriver", Expression: "object.?spec.?driver.?enabled.orValue(true) && !object.?spec.?driver.?useNvidiaDriverCRD.orValue(false)"},
			{Name: "usedLegacyDriver", Expression: "oldObject.?spec.?driver.?enabled.orValue(true) && !oldObject.?spec.?driver.?useNvidiaDriverCRD.orValue(false)"},
		},
		Validations: []admissionv1.Validation{
			{Expression: "request.operation != 'CREATE'", Message: "Cannot create ClusterPolicy while GPUCluster exists."},
			{
				Expression: "request.operation != 'UPDATE' || !variables.usesLegacyDriver || variables.usedLegacyDriver",
				Message:    "Cannot switch to the ClusterPolicy-managed driver while GPUCluster exists. Set spec.driver.useNvidiaDriverCRD=true or spec.driver.enabled=false.",
			},
		},
	}
	params := &admissionv1.ParamRef{Selector: &metav1.LabelSelector{}, ParameterNotFoundAction: new(admissionv1.AllowAction)}
	return ensurePolicyAndBinding(ctx, c, admissionPolicyName, spec, params, nil)
}

// EnsureNodeModeAdmission also protects standalone ClusterPolicy and GPUCluster installs.
func EnsureNodeModeAdmission(ctx context.Context, c client.Client, source client.Object) error {
	const mode = "object.metadata.?labels[?'" + ModeLabel + "']"
	const oldMode = "oldObject.metadata.?labels[?'" + ModeLabel + "']"
	spec := admissionv1.ValidatingAdmissionPolicySpec{
		FailurePolicy: new(admissionv1.Fail),
		MatchConstraints: &admissionv1.MatchResources{
			MatchPolicy:       new(admissionv1.Equivalent),
			NamespaceSelector: &metav1.LabelSelector{},
			ObjectSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: ModeLabel, Operator: metav1.LabelSelectorOpExists,
			}}},
			ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
				Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
				Rule: admissionv1.Rule{
					APIGroups: []string{""}, APIVersions: []string{"v1"},
					Resources: []string{"nodes"}, Scope: new(admissionv1.ClusterScope),
				},
			}}},
		},
		Variables: []admissionv1.Variable{{Name: "mode", Expression: mode}},
		Validations: []admissionv1.Validation{{
			// Allow unrelated updates to Nodes that already carry an invalid value.
			Expression: "!variables.mode.hasValue() || " +
				"variables.mode.value() in ['" + DP + "', '" + DRA + "'] || " +
				"(oldObject != null && " + oldMode + " == variables.mode)",
			Message: ModeLabel + " must be device-plugin or dra, or the label can be removed.",
		}},
	}
	err := ensurePolicyAndBinding(ctx, c, NodeModePolicyName, spec, nil, source)
	if meta.IsNoMatchError(err) {
		// Older clusters can run ClusterPolicy without the v1 admission policy API.
		return nil
	}
	return err
}

func ensurePolicyAndBinding(ctx context.Context, c client.Client, name string, spec admissionv1.ValidatingAdmissionPolicySpec, params *admissionv1.ParamRef, source client.Object) error {
	// Helm owns its rendered resources. In other installs, keep the node policy
	// as long as either source exists and let garbage collection remove it afterward.
	setOwner := func(obj client.Object) error {
		if source == nil || obj.GetAnnotations()["meta.helm.sh/release-name"] != "" {
			return nil
		}
		return controllerutil.SetOwnerReference(source, obj, c.Scheme())
	}
	policy := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, policy, func() error {
		policy.Spec = spec
		return setOwner(policy)
	}); err != nil {
		return err
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, binding, func() error {
		binding.Spec = admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: name, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny}, ParamRef: params,
		}
		return setOwner(binding)
	})
	return err
}
