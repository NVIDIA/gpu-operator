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

// Package objsync creates, updates, and deletes the objects that the operator manages, and
// skips an update when the live object already matches the desired object.
package objsync

import (
	"context"
	"fmt"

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
	"github.com/NVIDIA/gpu-operator/internal/utils"
)

// UpToDateFunc reports whether live already matches desired, so that no update is necessary.
type UpToDateFunc func(scheme *runtime.Scheme, desired, live client.Object) bool

// Options controls how Sync reconciles an object.
type Options struct {
	// EnsureAbsent deletes the object if it exists. By default, Sync ensures it is present.
	EnsureAbsent bool

	// UpToDate decides whether Sync updates an existing object. Sync skips the update when
	// UpToDate returns true. If UpToDate is nil, Sync updates the object on every call.
	UpToDate UpToDateFunc
}

// Sync makes the cluster match desired. If EnsureAbsent is true, Sync deletes the object.
// Otherwise, it adds a controlling owner reference from desired to owner, so that deleting
// owner deletes desired, and stores a hash of desired in its annotations. Then it creates the
// object, or updates it unless UpToDate reports that live already matches desired. live must
// be an empty object of the same type as desired.
func Sync(ctx context.Context, c client.Client, owner, desired, live client.Object, opts Options) error {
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
	SetHashAnnotation(desired)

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

	if opts.UpToDate != nil && opts.UpToDate(c.Scheme(), desired, live) {
		logger.V(consts.LogLevelDebug).Info("Identical, skipping update")
		return nil
	}

	desired.SetResourceVersion(live.GetResourceVersion())

	logger.V(consts.LogLevelDebug).Info("Different, updating")
	if err := c.Update(ctx, desired); err != nil {
		logger.Info("Couldn't update", "Error", err)
		return err
	}
	return nil
}

// SetHashAnnotation stores a hash of obj in its annotations, so that HashEqual can compare a
// later desired object with the live object. Call it after obj is fully rendered and before
// it is created or updated.
func SetHashAnnotation(obj client.Object) {
	hash := utils.GetObjectHash(obj)
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[consts.NvidiaAnnotationHashKey] = hash
	obj.SetAnnotations(annotations)
}

// Exists treats every existing object as up to date, so that Sync only creates a missing
// object and never updates it.
func Exists(*runtime.Scheme, client.Object, client.Object) bool {
	return true
}

// HashEqual reports whether live has the same hash annotation as desired. Use it for a kind
// whose live object never matches the manifest, because the API server or another component
// fills in fields. HashEqual does not detect a change that is made directly to the live object.
// If desired has no hash, HashEqual returns false.
func HashEqual(_ *runtime.Scheme, desired, live client.Object) bool {
	hash := desired.GetAnnotations()[consts.NvidiaAnnotationHashKey]
	return hash != "" && hash == live.GetAnnotations()[consts.NvidiaAnnotationHashKey]
}

// ContentEqual reports whether live matches desired in labels, annotations, owner references,
// and content. Use it only for a kind whose content the API server stores exactly as sent. For
// a kind that the API server fills in defaults for, ContentEqual returns false on every call.
// desired and live can be typed or unstructured.
func ContentEqual(scheme *runtime.Scheme, desired, live client.Object) bool {
	gvk, err := apiutil.GVKForObject(desired, scheme)
	if err != nil {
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
