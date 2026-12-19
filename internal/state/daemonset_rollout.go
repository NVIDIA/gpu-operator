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

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/daemonset"
)

// renderWithDaemonSetRollout renders the state's objects and applies the GPUCluster's
// shared DaemonSet rollout settings before any objects are synced.
func (s *stateSkel) renderWithDaemonSetRollout(
	ctx context.Context, data any, settings *gpuv1.DaemonsetsSpec,
) ([]*unstructured.Unstructured, error) {
	objects, err := s.renderObjects(ctx, data)
	if err != nil {
		return nil, err
	}
	if err := applyDaemonSetRollout(objects, settings); err != nil {
		return nil, err
	}
	return objects, nil
}

// applyDaemonSetRollout applies the GPUCluster rollout overrides to rendered DaemonSets.
// daemonset.ApplyUpdateStrategy leaves a strategy unchanged when nothing overrides it.
func applyDaemonSetRollout(objects []*unstructured.Unstructured, settings *gpuv1.DaemonsetsSpec) error {
	for _, object := range objects {
		if object.GroupVersionKind() != appsv1.SchemeGroupVersion.WithKind("DaemonSet") {
			continue
		}

		fields, _, err := unstructured.NestedMap(object.Object, "spec", "updateStrategy")
		if err != nil {
			return fmt.Errorf("read %s update strategy: %w", object.GetName(), err)
		}
		var strategy appsv1.DaemonSetUpdateStrategy
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(fields, &strategy); err != nil {
			return fmt.Errorf("decode %s update strategy: %w", object.GetName(), err)
		}
		if err := daemonset.ApplyUpdateStrategy(&strategy, settings); err != nil {
			return err
		}
		fields, err = runtime.DefaultUnstructuredConverter.ToUnstructured(&strategy)
		if err != nil {
			return fmt.Errorf("encode %s update strategy: %w", object.GetName(), err)
		}
		if err := unstructured.SetNestedMap(object.Object, fields, "spec", "updateStrategy"); err != nil {
			return fmt.Errorf("set %s update strategy: %w", object.GetName(), err)
		}
	}
	return nil
}
