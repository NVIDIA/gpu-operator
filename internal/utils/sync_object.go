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

package utils

import (
	"context"
	"fmt"

	secv1 "github.com/openshift/api/security/v1"
	"github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/NVIDIA/gpu-operator/internal/consts"
)

// SyncOptions controls how SyncObject reconciles an object.
type SyncOptions struct {
	// EnsureAbsent deletes the object if it exists. By default, SyncObject ensures it is present.
	EnsureAbsent bool

	// SkipUpdateIfExists leaves an existing object untouched on the create-or-update path.
	SkipUpdateIfExists bool
}

// SyncObject makes the cluster match desired. If EnsureAbsent is true, SyncObject deletes
// the object. Otherwise, it adds a controlling owner reference from desired to owner, so
// that deleting owner deletes desired. Then it creates the object, or updates it unless
// SkipUpdateIfExists is true or ContentEqual reports no change. live must be an empty
// object of the same type as desired.
func SyncObject(ctx context.Context, c client.Client, owner, desired, live client.Object, opts SyncOptions) error {
	gvk, kindErr := apiutil.GVKForObject(desired, c.Scheme())
	kind := gvk.Kind
	if kindErr != nil {
		kind = fmt.Sprintf("%T", desired)
	}
	logger := log.FromContext(ctx).WithValues("Kind", kind, "Name", desired.GetName(), "Namespace", desired.GetNamespace())
	key := client.ObjectKeyFromObject(desired)

	if opts.EnsureAbsent {
		if err := c.Get(ctx, key, live); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		logger.V(consts.LogLevelDebug).Info("Deleting")
		if err := c.Delete(ctx, live); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s %s: %w", kind, key, err)
		}
		return nil
	}

	if err := controllerutil.SetControllerReference(owner, desired, c.Scheme()); err != nil {
		return err
	}
	SetHashAnnotation(c.Scheme(), desired)

	// Read from cache
	err := c.Get(ctx, key, live)
	if apierrors.IsNotFound(err) {
		logger.Info("Not found, creating")
		if err := c.Create(ctx, desired); err != nil && !apierrors.IsAlreadyExists(err) {
			logger.Info("Couldn't create", "Error", err)
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}

	if opts.SkipUpdateIfExists {
		return nil
	}

	if ContentEqual(c.Scheme(), desired, live) {
		logger.V(consts.LogLevelDebug).Info("Identical, skipping update")
		return nil
	}

	desiredSvc, desiredIsService := desired.(*corev1.Service)
	liveSvc, liveIsService := live.(*corev1.Service)
	if desiredIsService && liveIsService {
		// Keep the ClusterIP assigned by the API server.
		desiredSvc.Spec.ClusterIP = liveSvc.Spec.ClusterIP
	}
	desired.SetResourceVersion(live.GetResourceVersion())

	logger.Info("Different, updating")
	if err := c.Update(ctx, desired); err != nil {
		logger.Info("Couldn't update", "Error", err)
		return err
	}
	return nil
}

// contentEqualKinds lists the kinds that ContentEqual compares. It holds only kinds whose
// content the API server stores exactly as sent, so a live object matches the desired
// object when nothing has changed.
var contentEqualKinds = map[schema.GroupKind]bool{
	{Group: rbacv1.GroupName, Kind: "Role"}:               true,
	{Group: rbacv1.GroupName, Kind: "ClusterRole"}:        true,
	{Group: rbacv1.GroupName, Kind: "RoleBinding"}:        true,
	{Group: rbacv1.GroupName, Kind: "ClusterRoleBinding"}: true,
	{Group: corev1.GroupName, Kind: "ConfigMap"}:          true,
	// ServiceAccount matches only because createOrUpdateObjs merges the live secrets first.
	{Group: corev1.GroupName, Kind: "ServiceAccount"}: true,
	{Group: nodev1.GroupName, Kind: "RuntimeClass"}:   true,
	// Note: DRA API is still gaining fields: a DeviceClass field newer than the vendored
	// k8s.io/api is dropped before comparison.
	{Group: resourcev1.GroupName, Kind: "DeviceClass"}: true,
}

// hashComparedKinds lists the kinds whose live object never matches the manifest, so
// ContentEqual compares them by a hash of the desired object instead. The API server fills
// in DaemonSet defaults. The CRDs of ServiceMonitor and PrometheusRule come from the
// Prometheus installation, so live objects can have fields and defaults that the vendored
// types do not. OpenShift fills in SCC fields that the manifests leave empty.
var hashComparedKinds = map[schema.GroupKind]bool{
	{Group: appsv1.GroupName, Kind: "DaemonSet"}:                 true,
	{Group: monitoring.GroupName, Kind: "ServiceMonitor"}:        true,
	{Group: monitoring.GroupName, Kind: "PrometheusRule"}:        true,
	{Group: secv1.GroupName, Kind: "SecurityContextConstraints"}: true,
}

// SetHashAnnotation stores a hash of obj in its annotations when ContentEqual compares its
// kind by hash. Call it after obj is fully rendered and before it is created or updated.
func SetHashAnnotation(scheme *runtime.Scheme, obj client.Object) {
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil || !hashComparedKinds[gvk.GroupKind()] {
		return
	}
	hash := GetObjectHash(obj)
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[consts.NvidiaAnnotationHashKey] = hash
	obj.SetAnnotations(annotations)
}

// ContentEqual reports whether live matches desired. For a kind in contentEqualKinds, it
// compares labels, annotations, owner references, and content. For a kind in
// hashComparedKinds, it compares only the hash annotations. For any other kind, it returns
// false, because the API server adds defaults that desired does not have. desired and live
// can be typed or unstructured.
func ContentEqual(scheme *runtime.Scheme, desired, live client.Object) bool {
	gvk, err := apiutil.GVKForObject(desired, scheme)
	if err != nil {
		return false
	}
	if hashComparedKinds[gvk.GroupKind()] {
		hash := desired.GetAnnotations()[consts.NvidiaAnnotationHashKey]
		return hash != "" && hash == live.GetAnnotations()[consts.NvidiaAnnotationHashKey]
	}
	if !contentEqualKinds[gvk.GroupKind()] {
		return false
	}
	if !equality.Semantic.DeepEqual(desired.GetLabels(), live.GetLabels()) ||
		!equality.Semantic.DeepEqual(desired.GetAnnotations(), live.GetAnnotations()) ||
		!equality.Semantic.DeepEqual(desired.GetOwnerReferences(), live.GetOwnerReferences()) {
		return false
	}
	desiredContent, err := storedContent(scheme, gvk, desired)
	if err != nil {
		return false
	}
	liveContent, err := storedContent(scheme, gvk, live)
	if err != nil {
		return false
	}
	return equality.Semantic.DeepEqual(desiredContent, liveContent)
}

// storedContent returns the fields of obj other than its type, metadata, and status, in the
// form that the API server stores. An unstructured object is converted to its typed struct, so
// that an empty field and a missing field become the same value. The conversion back to a map
// then drops the empty fields that the JSON encoding omits, and returns a new map that can be
// changed without changing obj.
func storedContent(scheme *runtime.Scheme, gvk schema.GroupVersionKind, obj client.Object) (map[string]any, error) {
	var typed any = obj
	if u, ok := obj.(*unstructured.Unstructured); ok {
		newObj, err := scheme.New(gvk)
		if err != nil {
			return nil, err
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, newObj); err != nil {
			return nil, err
		}
		typed = newObj
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(typed)
	if err != nil {
		return nil, err
	}
	for _, field := range []string{"apiVersion", "kind", "metadata", "status"} {
		delete(content, field)
	}
	return content, nil
}
