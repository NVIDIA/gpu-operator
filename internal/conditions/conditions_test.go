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

package conditions

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSetReady(t *testing.T) {
	var conds []metav1.Condition

	SetReady(&conds, Reconciled, "All resources are successfully reconciled")

	want := []metav1.Condition{
		{
			Type:    Ready,
			Status:  metav1.ConditionTrue,
			Reason:  Reconciled,
			Message: "All resources are successfully reconciled",
		},
		{
			Type:   Error,
			Status: metav1.ConditionFalse,
			Reason: Ready,
		},
	}
	diff := cmp.Diff(want, conds, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime", "ObservedGeneration"))
	assert.Empty(t, diff, "unexpected conditions (-want +got):\n%s", diff)

	before := slices.Clone(conds)
	SetReady(&conds, Reconciled, "All resources are successfully reconciled")
	assert.True(t, equality.Semantic.DeepEqual(before, conds))
}

func TestSetError(t *testing.T) {
	var conds []metav1.Condition

	SetError(&conds, ConflictingNodeSelector, "Conflicting nodes found with given node selector label")

	want := []metav1.Condition{
		{
			Type:   Ready,
			Status: metav1.ConditionFalse,
			Reason: Error,
		},
		{
			Type:    Error,
			Status:  metav1.ConditionTrue,
			Reason:  ConflictingNodeSelector,
			Message: "Conflicting nodes found with given node selector label",
		},
	}
	diff := cmp.Diff(want, conds, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime", "ObservedGeneration"))
	assert.Empty(t, diff, "unexpected conditions (-want +got):\n%s", diff)

	before := slices.Clone(conds)
	SetError(&conds, ConflictingNodeSelector, "Conflicting nodes found with given node selector label")
	assert.True(t, equality.Semantic.DeepEqual(before, conds))
}

func TestSetReadyAndSetErrorTransitions(t *testing.T) {
	var conds []metav1.Condition

	SetError(&conds, ReconcileFailed, "boom")
	SetReady(&conds, Reconciled, "recovered")

	wantReady := []metav1.Condition{
		{Type: Ready, Status: metav1.ConditionTrue, Reason: Reconciled, Message: "recovered"},
		{Type: Error, Status: metav1.ConditionFalse, Reason: Ready},
	}
	diff := cmp.Diff(wantReady, conds, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime", "ObservedGeneration"))
	assert.Empty(t, diff, "unexpected conditions (-want +got):\n%s", diff)

	SetError(&conds, DriverNotReady, "pod not ready")

	wantError := []metav1.Condition{
		{Type: Ready, Status: metav1.ConditionFalse, Reason: Error},
		{Type: Error, Status: metav1.ConditionTrue, Reason: DriverNotReady, Message: "pod not ready"},
	}
	diff = cmp.Diff(wantError, conds, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime", "ObservedGeneration"))
	assert.Empty(t, diff, "unexpected conditions (-want +got):\n%s", diff)
}
