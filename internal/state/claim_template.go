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
	"context"
	"fmt"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/utils"
)

var claimTemplateGroupKind = schema.GroupKind{Group: resourcev1.GroupName, Kind: "ResourceClaimTemplate"}

// useClaimTemplateSpecHash is the beforeSync hook of the states that render
// ResourceClaimTemplates. The API server rejects any change to the spec of a
// ResourceClaimTemplate, so a changed spec must get a new template. The new name also
// rolls the pods that use the template, and the claim controller cannot copy an outdated
// spec from its cache into the claim of a new pod.
func useClaimTemplateSpecHash(_ context.Context, _ *configurableState, objs []*unstructured.Unstructured) error {
	newNames, err := appendSpecHashToClaimTemplateNames(objs)
	if err != nil {
		return err
	}
	return updateClaimTemplateReferences(objs, newNames)
}

// deleteStaleClaimTemplates is the afterSyncReady hook of the states that render
// ResourceClaimTemplates. When the state is ready, no pod of the state uses an earlier
// template, so delete them. For the same reason, a failed delete only logs a warning and
// does not make the state not ready. The next sync where the state is ready tries again.
func deleteStaleClaimTemplates(ctx context.Context, s *configurableState, objs []*unstructured.Unstructured) error {
	if err := s.deleteStaleObjects(ctx, claimTemplateGroupKind, objs); err != nil {
		log.FromContext(ctx).V(consts.LogLevelWarning).Error(err, "Failed to delete stale ResourceClaimTemplates")
	}
	return nil
}

// appendSpecHashToClaimTemplateNames appends "-<hash of spec>" to the name of each
// ResourceClaimTemplate in objs. It returns the new names, keyed by the rendered names.
func appendSpecHashToClaimTemplateNames(objs []*unstructured.Unstructured) (map[string]string, error) {
	newNames := map[string]string{}
	for _, obj := range objs {
		if obj.GroupVersionKind().GroupKind() != claimTemplateGroupKind {
			continue
		}
		spec, _, err := unstructured.NestedMap(obj.Object, "spec")
		if err != nil {
			return nil, fmt.Errorf("failed to get the spec of %s: %w", obj.GetName(), err)
		}
		newName := fmt.Sprintf("%s-%s", obj.GetName(), utils.GetObjectHash(spec))
		newNames[obj.GetName()] = newName
		obj.SetName(newName)
	}
	return newNames, nil
}

// updateClaimTemplateReferences sets the new names in the resourceClaimTemplateName fields
// of the pod templates in objs. newNames maps a rendered template name to its new name.
func updateClaimTemplateReferences(objs []*unstructured.Unstructured, newNames map[string]string) error {
	if len(newNames) == 0 {
		return nil
	}
	path := []string{"spec", "template", "spec", "resourceClaims"}
	for _, obj := range objs {
		claims, found, err := unstructured.NestedSlice(obj.Object, path...)
		if err != nil {
			return fmt.Errorf("failed to get the resource claims of %s: %w", obj.GetName(), err)
		}
		if !found {
			continue
		}
		for _, c := range claims {
			claim, ok := c.(map[string]any)
			if !ok {
				continue
			}
			name, _ := claim["resourceClaimTemplateName"].(string)
			if newName, ok := newNames[name]; ok {
				claim["resourceClaimTemplateName"] = newName
			}
		}
		if err := unstructured.SetNestedSlice(obj.Object, claims, path...); err != nil {
			return fmt.Errorf("failed to set the resource claims of %s: %w", obj.GetName(), err)
		}
	}
	return nil
}
