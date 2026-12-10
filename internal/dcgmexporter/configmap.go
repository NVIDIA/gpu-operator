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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The generated config ConfigMap has a fixed name, so a user may already have a ConfigMap
// with that name. These checks make sure the Operator only changes the one its CR controls.

// CheckConfigMapOwner returns an error if a ConfigMap named ConfigMapName exists in
// namespace and owner does not control it. Otherwise it returns the UID of the checked
// ConfigMap, or an empty UID if there is none. Set that UID on the desired ConfigMap so
// that the API server rejects the update if the ConfigMap was replaced after this check.
func CheckConfigMapOwner(ctx context.Context, c client.Client, namespace string, owner metav1.Object) (types.UID, error) {
	configMap, err := getConfigMap(ctx, c, namespace)
	if err != nil || configMap == nil {
		return "", err
	}
	if !metav1.IsControlledBy(configMap, owner) {
		return "", fmt.Errorf("ConfigMap %s/%s already exists and is not controlled by %s; "+
			"rename or delete it so the Operator can write the dcgm-exporter config",
			namespace, ConfigMapName, owner.GetName())
	}
	return configMap.UID, nil
}

// DeleteOwnedConfigMap deletes the ConfigMap named ConfigMapName only if owner controls it.
func DeleteOwnedConfigMap(ctx context.Context, c client.Client, namespace string, owner metav1.Object) error {
	configMap, err := getConfigMap(ctx, c, namespace)
	if err != nil || configMap == nil || !metav1.IsControlledBy(configMap, owner) {
		return err
	}
	// The UID precondition keeps a ConfigMap that replaced the checked one after the read.
	// A conflict means that happened, so the ConfigMap is no longer this owner's to delete,
	// and the next reconcile checks the new one.
	err = c.Delete(ctx, configMap, client.Preconditions{UID: &configMap.UID})
	if apierrors.IsConflict(err) {
		return nil
	}
	return client.IgnoreNotFound(err)
}

// getConfigMap returns nil when the ConfigMap does not exist.
func getConfigMap(ctx context.Context, c client.Client, namespace string) (*corev1.ConfigMap, error) {
	configMap := &corev1.ConfigMap{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ConfigMapName}, configMap)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return configMap, nil
}
