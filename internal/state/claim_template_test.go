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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func testClaimTemplate(name, deviceClassName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "resource.k8s.io/v1",
		"kind":       "ResourceClaimTemplate",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{"spec": map[string]any{"devices": map[string]any{"requests": []any{
			map[string]any{"name": "gpus", "exactly": map[string]any{"deviceClassName": deviceClassName}},
		}}}},
	}}
}

func testDaemonSetWithClaims(claims ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   map[string]any{"name": "ds"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"resourceClaims": claims,
		}}},
	}}
}

func TestAppendSpecHashToClaimTemplateNames(t *testing.T) {
	first := testClaimTemplate("first", "admin.gpu.nvidia.com")
	sameSpec := testClaimTemplate("same-spec", "admin.gpu.nvidia.com")
	otherSpec := testClaimTemplate("other-spec", "gpu.nvidia.com")
	ds := testDaemonSetWithClaims()

	newNames, err := appendSpecHashToClaimTemplateNames([]*unstructured.Unstructured{first, sameSpec, otherSpec, ds})
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"first":      first.GetName(),
		"same-spec":  sameSpec.GetName(),
		"other-spec": otherSpec.GetName(),
	}, newNames)
	firstHash, found := strings.CutPrefix(first.GetName(), "first-")
	require.True(t, found, "name %q", first.GetName())
	assert.Equal(t, "same-spec-"+firstHash, sameSpec.GetName(), "the same spec gives the same hash")
	assert.NotEqual(t, "other-spec-"+firstHash, otherSpec.GetName(), "a different spec gives a different hash")
	assert.True(t, strings.HasPrefix(otherSpec.GetName(), "other-spec-"), "name %q", otherSpec.GetName())
	assert.Equal(t, "ds", ds.GetName(), "other kinds keep their names")
}

func TestUpdateClaimTemplateReferences(t *testing.T) {
	tests := map[string]struct {
		claim map[string]any
		want  map[string]any
	}{
		"renamed template": {
			claim: map[string]any{"name": "gpus", "resourceClaimTemplateName": "admin"},
			want:  map[string]any{"name": "gpus", "resourceClaimTemplateName": "admin-123"},
		},
		"other template": {
			claim: map[string]any{"name": "gpus", "resourceClaimTemplateName": "other"},
			want:  map[string]any{"name": "gpus", "resourceClaimTemplateName": "other"},
		},
		"claim without template": {
			claim: map[string]any{"name": "gpus", "resourceClaimName": "admin"},
			want:  map[string]any{"name": "gpus", "resourceClaimName": "admin"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ds := testDaemonSetWithClaims(tc.claim)
			err := updateClaimTemplateReferences([]*unstructured.Unstructured{ds}, map[string]string{"admin": "admin-123"})
			require.NoError(t, err)

			claims, _, err := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "resourceClaims")
			require.NoError(t, err)
			assert.Equal(t, []any{tc.want}, claims)
		})
	}
}
