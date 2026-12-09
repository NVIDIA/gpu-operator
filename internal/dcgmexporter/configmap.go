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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The generated config ConfigMap has a fixed name, so a user may already have a ConfigMap
// with that name. These checks make sure the Operator only changes the one its CR controls.

// CheckConfigMapOwner returns an error if a ConfigMap named ConfigMapName exists in
// namespace and owner does not control it.
func CheckConfigMapOwner(ctx context.Context, c client.Client, namespace string, owner metav1.Object) error {
	configMap, err := getConfigMap(ctx, c, namespace)
	if err != nil || configMap == nil {
		return err
	}
	if !metav1.IsControlledBy(configMap, owner) {
		return fmt.Errorf("ConfigMap %s/%s already exists and is not controlled by %s; "+
			"rename or delete it so the Operator can write the dcgm-exporter config",
			namespace, ConfigMapName, owner.GetName())
	}
	return nil
}

// DeleteOwnedConfigMap deletes the ConfigMap named ConfigMapName only if owner controls it.
func DeleteOwnedConfigMap(ctx context.Context, c client.Client, namespace string, owner metav1.Object) error {
	configMap, err := getConfigMap(ctx, c, namespace)
	if err != nil || configMap == nil || !metav1.IsControlledBy(configMap, owner) {
		return err
	}
	// The precondition stops the delete if the ConfigMap changed after the ownership check.
	resourceVersion := configMap.GetResourceVersion()
	err = c.Delete(ctx, configMap, client.Preconditions{ResourceVersion: &resourceVersion})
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
