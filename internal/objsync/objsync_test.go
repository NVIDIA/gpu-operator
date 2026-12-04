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

package objsync

import (
	"context"
	"fmt"
	"testing"

	secv1 "github.com/openshift/api/security/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	nodev1beta1 "k8s.io/api/node/v1beta1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	resourcev1beta1 "k8s.io/api/resource/v1beta1"
	resourcev1beta2 "k8s.io/api/resource/v1beta2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/NVIDIA/gpu-operator/internal/consts"
)

func newTestRole(verbs ...string) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "role-a", Namespace: "test-ns", Labels: map[string]string{"app": "test"}},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: verbs}},
	}
}

// newLiveRole returns a Role with the metadata that the API server sets on a stored object.
func newLiveRole(verbs ...string) *rbacv1.Role {
	role := newTestRole(verbs...)
	role.UID = "uid-a"
	role.ResourceVersion = "42"
	return role
}

func toUnstructured(t *testing.T, obj client.Object) *unstructured.Unstructured {
	t.Helper()
	gvk, err := apiutil.GVKForObject(obj, scheme.Scheme)
	require.NoError(t, err)
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: content}
	u.SetGroupVersionKind(gvk)
	return u
}

func newRenderedConfigMap(data any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "cm-a", "namespace": "test-ns"},
		"data":       data,
	}}
}

func TestContentEqual(t *testing.T) {
	liveConfigMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm-a", Namespace: "test-ns", ResourceVersion: "7"}}
	liveConfigMapWithData := liveConfigMap.DeepCopy()
	liveConfigMapWithData.Data = map[string]string{"key": "value"}
	annotatedRole := newLiveRole("get")
	annotatedRole.Annotations = map[string]string{"example.com/note": "added"}
	ownedRole := newLiveRole("get")
	ownedRole.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "uid-owner"}}
	newRuntimeClass := func(handler string) *nodev1.RuntimeClass {
		return &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "nvidia", Labels: map[string]string{"app": "test"}}, Handler: handler}
	}
	liveRuntimeClass := newRuntimeClass("nvidia")
	liveRuntimeClass.ResourceVersion = "3"
	newLegacyRuntimeClass := func() *nodev1beta1.RuntimeClass {
		return &nodev1beta1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "nvidia"}, Handler: "nvidia"}
	}
	liveLegacyRuntimeClass := newLegacyRuntimeClass()
	liveLegacyRuntimeClass.ResourceVersion = "3"
	newServiceAccount := func() *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "sa-a", Namespace: "test-ns"}}
	}
	liveServiceAccount := newServiceAccount()
	liveServiceAccount.ResourceVersion = "3"
	liveServiceAccountWithSecrets := liveServiceAccount.DeepCopy()
	liveServiceAccountWithSecrets.Secrets = []corev1.ObjectReference{{Name: "sa-token"}}
	const gpuSelector = "device.driver == 'gpu.nvidia.com'"
	newDeviceClass := func(expression string) *resourcev1.DeviceClass {
		return &resourcev1.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: "gpu.nvidia.com"},
			Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{
				{CEL: &resourcev1.CELDeviceSelector{Expression: expression}},
			}},
		}
	}
	liveDeviceClass := newDeviceClass(gpuSelector)
	liveDeviceClass.ResourceVersion = "3"
	newV1beta2DeviceClass := func() *resourcev1beta2.DeviceClass {
		return &resourcev1beta2.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: "gpu.nvidia.com"},
			Spec: resourcev1beta2.DeviceClassSpec{Selectors: []resourcev1beta2.DeviceSelector{
				{CEL: &resourcev1beta2.CELDeviceSelector{Expression: gpuSelector}},
			}},
		}
	}
	liveV1beta2DeviceClass := newV1beta2DeviceClass()
	liveV1beta2DeviceClass.ResourceVersion = "3"
	newV1beta1DeviceClass := func() *resourcev1beta1.DeviceClass {
		return &resourcev1beta1.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: "gpu.nvidia.com"},
			Spec: resourcev1beta1.DeviceClassSpec{Selectors: []resourcev1beta1.DeviceSelector{
				{CEL: &resourcev1beta1.CELDeviceSelector{Expression: gpuSelector}},
			}},
		}
	}
	liveV1beta1DeviceClass := newV1beta1DeviceClass()
	liveV1beta1DeviceClass.ResourceVersion = "3"

	testCases := map[string]struct {
		// scheme defaults to the client-go scheme.
		scheme  *runtime.Scheme
		desired client.Object
		live    client.Object
		want    bool
	}{
		"typed objects with the same content": {
			desired: newTestRole("get"),
			live:    newLiveRole("get"),
			want:    true,
		},
		"unstructured objects with the same content": {
			desired: toUnstructured(t, newTestRole("get")),
			live:    toUnstructured(t, newLiveRole("get")),
			want:    true,
		},
		"unstructured desired and typed live with the same content": {
			desired: toUnstructured(t, newTestRole("get")),
			live:    newLiveRole("get"),
			want:    true,
		},
		"different rules": {
			desired: newTestRole("get", "list"),
			live:    newLiveRole("get"),
			want:    false,
		},
		"extra annotation on live": {
			desired: newTestRole("get"),
			live:    annotatedRole,
			want:    false,
		},
		"extra owner reference on live": {
			desired: newTestRole("get"),
			live:    ownedRole,
			want:    false,
		},
		"empty data and missing data": {
			desired: newRenderedConfigMap(map[string]any{}),
			live:    liveConfigMap,
			want:    true,
		},
		"null data and missing data": {
			desired: newRenderedConfigMap(nil),
			live:    liveConfigMap,
			want:    true,
		},
		"empty data and live data": {
			desired: newRenderedConfigMap(map[string]any{}),
			live:    liveConfigMapWithData,
			want:    false,
		},
		"RuntimeClass with the same content": {
			desired: newRuntimeClass("nvidia"),
			live:    liveRuntimeClass,
			want:    true,
		},
		"RuntimeClass with a different handler": {
			desired: newRuntimeClass("nvidia-cdi"),
			live:    liveRuntimeClass,
			want:    false,
		},
		"legacy RuntimeClass with the same content": {
			desired: newLegacyRuntimeClass(),
			live:    liveLegacyRuntimeClass,
			want:    true,
		},
		"ServiceAccount with the same content": {
			desired: newServiceAccount(),
			live:    liveServiceAccount,
			want:    true,
		},
		"ServiceAccount with secrets only on live": {
			desired: newServiceAccount(),
			live:    liveServiceAccountWithSecrets,
			want:    false,
		},
		"DeviceClass with the same content": {
			desired: toUnstructured(t, newDeviceClass(gpuSelector)),
			live:    liveDeviceClass,
			want:    true,
		},
		"DeviceClass with a different selector": {
			desired: toUnstructured(t, newDeviceClass("device.driver == 'mig.nvidia.com'")),
			live:    liveDeviceClass,
			want:    false,
		},
		"v1beta2 DeviceClass with the same content": {
			desired: toUnstructured(t, newV1beta2DeviceClass()),
			live:    liveV1beta2DeviceClass,
			want:    true,
		},
		"v1beta1 DeviceClass with the same content": {
			desired: toUnstructured(t, newV1beta1DeviceClass()),
			live:    liveV1beta1DeviceClass,
			want:    true,
		},
		"data that cannot be converted": {
			desired: newRenderedConfigMap("not-a-map"),
			live:    liveConfigMap,
			want:    false,
		},
		"typed kind not in the scheme": {
			scheme:  runtime.NewScheme(),
			desired: newTestRole("get"),
			live:    newLiveRole("get"),
			want:    false,
		},
		"unstructured kind not in the scheme": {
			scheme:  runtime.NewScheme(),
			desired: toUnstructured(t, newTestRole("get")),
			live:    toUnstructured(t, newLiveRole("get")),
			want:    false,
		},
	}
	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			testScheme := testCase.scheme
			if testScheme == nil {
				testScheme = scheme.Scheme
			}
			assert.Equal(t, testCase.want, ContentEqual(testScheme, testCase.desired, testCase.live))
		})
	}
}

func TestHashEqual(t *testing.T) {
	sccGVK := secv1.GroupVersion.WithKind("SecurityContextConstraints")
	newHashedObject := func(hash string) *unstructured.Unstructured {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(sccGVK)
		object.SetName("object-a")
		if hash != "" {
			object.SetAnnotations(map[string]string{consts.NvidiaAnnotationHashKey: hash})
		}
		return object
	}
	liveWithDefaults := newHashedObject("123")
	liveWithDefaults.Object["priority"] = int64(10)

	testCases := map[string]struct {
		desired client.Object
		live    client.Object
		want    bool
	}{
		"same hash and fields that the API server filled in": {
			desired: newHashedObject("123"),
			live:    liveWithDefaults,
			want:    true,
		},
		"different hash": {
			desired: newHashedObject("123"),
			live:    newHashedObject("456"),
			want:    false,
		},
		"no hash on live": {
			desired: newHashedObject("123"),
			live:    newHashedObject(""),
			want:    false,
		},
		"no hash on desired or live": {
			desired: newHashedObject(""),
			live:    newHashedObject(""),
			want:    false,
		},
	}
	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, testCase.want, HashEqual(scheme.Scheme, testCase.desired, testCase.live))
		})
	}
}

type syncCalls struct {
	creates, updates, deletes int
}

func TestSync(t *testing.T) {
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "test-ns", UID: "uid-owner"}}
	owned := func(obj client.Object) client.Object {
		require.NoError(t, controllerutil.SetControllerReference(owner, obj, scheme.Scheme))
		return obj
	}
	// synced returns obj as an earlier Sync stored it.
	synced := func(obj client.Object) client.Object {
		owned(obj)
		SetHashAnnotation(obj)
		return obj
	}
	newServiceAccount := func(labels map[string]string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "sa-a", Namespace: "test-ns", Labels: labels}}
	}
	getStoredRole := func(t *testing.T, c client.Client) *rbacv1.Role {
		stored := &rbacv1.Role{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "role-a", Namespace: "test-ns"}, stored))
		return stored
	}

	testCases := map[string]struct {
		existing  []client.Object
		desired   client.Object
		live      client.Object
		opts      Options
		failOn    string
		wantErr   bool
		wantCalls syncCalls
		// check inspects the stored object and the last object sent in an update.
		check func(t *testing.T, c client.Client, updated client.Object)
	}{
		"object that should not exist and is missing": {
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			opts:      Options{EnsureAbsent: true},
			wantCalls: syncCalls{},
		},
		"object that should not exist and is present is deleted": {
			existing:  []client.Object{newTestRole("get")},
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			opts:      Options{EnsureAbsent: true},
			wantCalls: syncCalls{deletes: 1},
			check: func(t *testing.T, c client.Client, _ client.Object) {
				err := c.Get(context.Background(), client.ObjectKey{Name: "role-a", Namespace: "test-ns"}, &rbacv1.Role{})
				assert.True(t, apierrors.IsNotFound(err))
			},
		},
		"missing object is created with an owner reference and a hash": {
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			opts:      Options{UpToDate: ContentEqual},
			wantCalls: syncCalls{creates: 1},
			check: func(t *testing.T, c client.Client, _ client.Object) {
				stored := getStoredRole(t, c)
				require.NotNil(t, metav1.GetControllerOf(stored))
				assert.Equal(t, owner.UID, metav1.GetControllerOf(stored).UID)
				assert.NotEmpty(t, stored.Annotations[consts.NvidiaAnnotationHashKey])
			},
		},
		"Exists keeps an existing object": {
			existing:  []client.Object{newServiceAccount(map[string]string{"version": "old"})},
			desired:   newServiceAccount(map[string]string{"version": "new"}),
			live:      &corev1.ServiceAccount{},
			opts:      Options{UpToDate: Exists},
			wantCalls: syncCalls{},
		},
		"unchanged object is not updated": {
			existing:  []client.Object{synced(newTestRole("get"))},
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			opts:      Options{UpToDate: ContentEqual},
			wantCalls: syncCalls{},
		},
		"unchanged object without a hash is updated to add the hash": {
			existing:  []client.Object{owned(newTestRole("get"))},
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			opts:      Options{UpToDate: ContentEqual},
			wantCalls: syncCalls{updates: 1},
			check: func(t *testing.T, c client.Client, _ client.Object) {
				assert.NotEmpty(t, getStoredRole(t, c).Annotations[consts.NvidiaAnnotationHashKey])
			},
		},
		"unchanged object is updated when UpToDate is nil": {
			existing:  []client.Object{synced(newTestRole("get"))},
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			wantCalls: syncCalls{updates: 1},
		},
		"changed object is updated with the live resource version": {
			existing:  []client.Object{synced(newTestRole("get"))},
			desired:   newTestRole("get", "list"),
			live:      &rbacv1.Role{},
			opts:      Options{UpToDate: ContentEqual},
			wantCalls: syncCalls{updates: 1},
			check: func(t *testing.T, c client.Client, updated client.Object) {
				assert.Equal(t, "999", updated.GetResourceVersion())
				assert.Equal(t, []string{"get", "list"}, getStoredRole(t, c).Rules[0].Verbs)
			},
		},
		"read error is returned": {
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			failOn:    "get",
			wantErr:   true,
			wantCalls: syncCalls{},
		},
		"create error is returned": {
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			failOn:    "create",
			wantErr:   true,
			wantCalls: syncCalls{creates: 1},
		},
		"update error is returned": {
			existing:  []client.Object{synced(newTestRole("get"))},
			desired:   newTestRole("get", "list"),
			live:      &rbacv1.Role{},
			opts:      Options{UpToDate: ContentEqual},
			failOn:    "update",
			wantErr:   true,
			wantCalls: syncCalls{updates: 1},
		},
		"delete error is returned": {
			existing:  []client.Object{newTestRole("get")},
			desired:   newTestRole("get"),
			live:      &rbacv1.Role{},
			opts:      Options{EnsureAbsent: true},
			failOn:    "delete",
			wantErr:   true,
			wantCalls: syncCalls{deletes: 1},
		},
	}
	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			var gotCalls syncCalls
			var updated client.Object
			injectedError := func(call string) error {
				if testCase.failOn == call {
					return fmt.Errorf("injected %s error", call)
				}
				return nil
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(testCase.existing...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, wrappedClient client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
						if err := injectedError("get"); err != nil {
							return err
						}
						return wrappedClient.Get(ctx, key, object, opts...)
					},
					Create: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.CreateOption) error {
						gotCalls.creates++
						if err := injectedError("create"); err != nil {
							return err
						}
						return wrappedClient.Create(ctx, object, opts...)
					},
					Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
						gotCalls.updates++
						updated = object.DeepCopyObject().(client.Object)
						if err := injectedError("update"); err != nil {
							return err
						}
						return wrappedClient.Update(ctx, object, opts...)
					},
					Delete: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
						gotCalls.deletes++
						if err := injectedError("delete"); err != nil {
							return err
						}
						return wrappedClient.Delete(ctx, object, opts...)
					},
				}).Build()

			err := Sync(context.Background(), fakeClient, owner, testCase.desired, testCase.live, testCase.opts)
			if testCase.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, testCase.wantCalls, gotCalls)
			if testCase.check != nil {
				testCase.check(t, fakeClient, updated)
			}
		})
	}
}

func TestSyncComparesSCCByHash(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, secv1.Install(testScheme))
	owner := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "owner", UID: "uid-owner"}}
	newSCC := func(privileged bool) *secv1.SecurityContextConstraints {
		return &secv1.SecurityContextConstraints{ObjectMeta: metav1.ObjectMeta{Name: "scc-a"}, AllowPrivilegedContainer: privileged}
	}
	updates := 0
	fakeClient := fake.NewClientBuilder().WithScheme(testScheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
				updates++
				return wrappedClient.Update(ctx, object, opts...)
			},
		}).Build()
	sync := func(desired *secv1.SecurityContextConstraints) {
		t.Helper()
		require.NoError(t, Sync(t.Context(), fakeClient, owner, desired, &secv1.SecurityContextConstraints{}, Options{UpToDate: HashEqual}))
	}

	sync(newSCC(false))
	stored := &secv1.SecurityContextConstraints{}
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "scc-a"}, stored))
	require.NotEmpty(t, stored.Annotations[consts.NvidiaAnnotationHashKey], "the create must store the hash")

	// OpenShift fills in a field that the manifest leaves empty.
	priority := int32(10)
	stored.Priority = &priority
	require.NoError(t, fakeClient.Update(t.Context(), stored))
	updates = 0

	sync(newSCC(false))
	assert.Zero(t, updates, "an SCC whose manifest did not change must not be updated")

	sync(newSCC(true))
	assert.Equal(t, 1, updates, "an SCC whose manifest changed must be updated")
}

func TestSyncIgnoresAlreadyExistsAfterStaleRead(t *testing.T) {
	// The read reports the object missing while the create reports it present, as when the
	// cache has not yet seen an object that an earlier reconcile created.
	updates := 0
	fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return apierrors.NewNotFound(schema.GroupResource{Group: rbacv1.GroupName, Resource: "roles"}, key.Name)
			},
			Create: func(_ context.Context, _ client.WithWatch, object client.Object, _ ...client.CreateOption) error {
				return apierrors.NewAlreadyExists(schema.GroupResource{Group: rbacv1.GroupName, Resource: "roles"}, object.GetName())
			},
			Update: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.UpdateOption) error {
				updates++
				return nil
			},
		}).Build()
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "test-ns", UID: "uid-owner"}}

	err := Sync(context.Background(), fakeClient, owner, newTestRole("get"), &rbacv1.Role{}, Options{UpToDate: ContentEqual})
	require.NoError(t, err)
	assert.Zero(t, updates)
}
