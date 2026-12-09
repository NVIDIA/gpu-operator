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

package dcgmexporter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestConfigMapOwnership(t *testing.T) {
	const namespace = "gpu-operator"
	owner := &metav1.ObjectMeta{Name: "cluster-policy", UID: "owner-uid"}

	tests := map[string]struct {
		existing    *corev1.ConfigMap
		wantCheck   string
		wantDeleted bool
	}{
		"absent": {},
		"controlled by the owner": {
			existing: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{{Name: "cluster-policy", UID: "owner-uid", Controller: new(true)}},
			}},
			wantDeleted: true,
		},
		"created by a user": {
			existing:  &corev1.ConfigMap{},
			wantCheck: "ConfigMap gpu-operator/nvidia-dcgm-exporter-generated-config already exists and is not controlled by cluster-policy",
		},
		"controlled by another object": {
			existing: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: "other-uid", Controller: new(true)}},
			}},
			wantCheck: "not controlled by cluster-policy",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if test.existing != nil {
				test.existing.Name = ConfigMapName
				test.existing.Namespace = namespace
				builder = builder.WithObjects(test.existing)
			}
			c := builder.Build()
			ctx := context.Background()

			err := CheckConfigMapOwner(ctx, c, namespace, owner)
			if test.wantCheck == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantCheck)
			}

			require.NoError(t, DeleteOwnedConfigMap(ctx, c, namespace, owner))
			err = c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ConfigMapName}, &corev1.ConfigMap{})
			if test.existing == nil || test.wantDeleted {
				require.True(t, apierrors.IsNotFound(err), "ConfigMap must be absent")
			} else {
				require.NoError(t, err, "a ConfigMap the owner does not control must be kept")
			}
		})
	}
}
