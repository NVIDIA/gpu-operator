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
	"maps"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	secv1 "github.com/openshift/api/security/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/objsync"
	"github.com/NVIDIA/gpu-operator/internal/utils"
)

func newDeploymentUnstructured(name, namespace string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"})
	object.SetName(name)
	object.SetNamespace(namespace)
	return object
}

// skelTestScheme deliberately omits NVIDIADriver: TestSyncObjects relies on
// SetControllerReference failing for an owner whose type is not registered.
func skelTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	return scheme
}

func newTestSkel(t *testing.T, k8sClient client.Client) *stateSkel {
	t.Helper()
	return &stateSkel{
		name:        "test-state",
		description: "test description",
		namespace:   "test-ns",
		client:      k8sClient,
		scheme:      skelTestScheme(t),
	}
}

func newConfigMapUnstructured(name, namespace string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"})
	object.SetName(name)
	object.SetNamespace(namespace)
	_ = unstructured.SetNestedStringMap(object.Object, map[string]string{"key": "value"}, "data")
	return object
}

func newServiceAccountUnstructured(name, namespace string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ServiceAccount"})
	object.SetName(name)
	object.SetNamespace(namespace)
	return object
}

func newDaemonSetUnstructured(name, namespace string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DaemonSet"})
	object.SetName(name)
	object.SetNamespace(namespace)
	return object
}

func setDaemonSetStatusCounts(object *unstructured.Unstructured, desiredNumberScheduled, numberAvailable, updatedNumberScheduled int64) {
	_ = unstructured.SetNestedField(object.Object, desiredNumberScheduled, "status", "desiredNumberScheduled")
	_ = unstructured.SetNestedField(object.Object, numberAvailable, "status", "numberAvailable")
	_ = unstructured.SetNestedField(object.Object, updatedNumberScheduled, "status", "updatedNumberScheduled")
}

func TestSkelNameAndDescription(t *testing.T) {
	skel := newTestSkel(t, fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build())
	assert.Equal(t, "test-state", skel.Name())
	assert.Equal(t, "test description", skel.Description())
}

func TestGetObj(t *testing.T) {
	existingConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	require.NoError(t, unstructured.SetNestedStringMap(existingConfigMap.Object, map[string]string{"key": "stored"}, "data"))
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(existingConfigMap).Build()
	skel := newTestSkel(t, fakeClient)

	fetchedConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	require.NoError(t, skel.getObj(context.Background(), fetchedConfigMap))
	configMapData, found, err := unstructured.NestedStringMap(fetchedConfigMap.Object, "data")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "stored", configMapData["key"])

	missingConfigMap := newConfigMapUnstructured("cm-missing", "test-ns")
	assert.True(t, apierrors.IsNotFound(skel.getObj(context.Background(), missingConfigMap)))
}

func TestCreateObj(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build()
	skel := newTestSkel(t, fakeClient)

	configMap := newConfigMapUnstructured("cm-new", "test-ns")
	_, err := skel.createObj(context.Background(), configMap)
	require.NoError(t, err)

	_, err = skel.createObj(context.Background(), configMap)
	assert.True(t, apierrors.IsAlreadyExists(err))
}

func TestCheckDeleteSupported(t *testing.T) {
	unsupportedKindObject := &unstructured.Unstructured{}
	unsupportedKindObject.SetGroupVersionKind(schema.GroupVersionKind{Group: "custom.io", Version: "v1", Kind: "Widget"})
	unsupportedKindObject.SetName("widget")
	unsupportedKindObject.SetNamespace("test-ns")

	testCases := []struct {
		name          string
		object        *unstructured.Unstructured
		expectWarning bool
	}{
		{
			name:   "supported GVK",
			object: newConfigMapUnstructured("cm", "test-ns"),
		},
		{
			name:          "unsupported GVK",
			object:        unsupportedKindObject,
			expectWarning: true,
		},
	}

	skel := newTestSkel(t, fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build())
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var logs strings.Builder
			logger := funcr.New(func(_, args string) { logs.WriteString(args + "\n") }, funcr.Options{})
			skel.checkDeleteSupported(log.IntoContext(context.Background(), logger), testCase.object)

			if testCase.expectWarning {
				assert.Contains(t, logs.String(), "Object will not be deleted if needed")
				return
			}
			assert.Empty(t, logs.String())
		})
	}
}

func TestUpdateObj(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).
		WithObjects(newConfigMapUnstructured("cm-a", "test-ns")).Build()
	skel := newTestSkel(t, fakeClient)

	// The fake client rejects an update carrying no resourceVersion, so the object
	// has to be read back before it is written.
	currentConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	require.NoError(t, skel.getObj(context.Background(), currentConfigMap))
	require.NoError(t, unstructured.SetNestedStringMap(currentConfigMap.Object, map[string]string{"key": "updated"}, "data"))
	_, err := skel.updateObj(context.Background(), currentConfigMap)
	require.NoError(t, err)

	storedConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	require.NoError(t, skel.getObj(context.Background(), storedConfigMap))
	configMapData, found, err := unstructured.NestedStringMap(storedConfigMap.Object, "data")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "updated", configMapData["key"])

	failingUpdateClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).
		WithObjects(newConfigMapUnstructured("cm-a", "test-ns")).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.UpdateOption) error {
				return fmt.Errorf("injected update error")
			},
		}).Build()
	failingUpdateSkel := newTestSkel(t, failingUpdateClient)
	_, err = failingUpdateSkel.updateObj(context.Background(), newConfigMapUnstructured("cm-a", "test-ns"))
	require.ErrorContains(t, err, "failed to update resource")
}

func TestAddStateSpecificLabels(t *testing.T) {
	skel := newTestSkel(t, fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build())
	configMap := newConfigMapUnstructured("cm", "test-ns")
	skel.addStateSpecificLabels(configMap)
	assert.Equal(t, "test-state", configMap.GetLabels()[consts.StateLabel])
}

func TestMergeObjectsResourceVersion(t *testing.T) {
	skel := newTestSkel(t, fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build())

	updatedConfigMap := newConfigMapUnstructured("cm", "test-ns")
	currentConfigMap := newConfigMapUnstructured("cm", "test-ns")
	currentConfigMap.SetResourceVersion("1234")

	require.NoError(t, skel.mergeObjects(updatedConfigMap, currentConfigMap))
	assert.Equal(t, "1234", updatedConfigMap.GetResourceVersion())
}

func TestMergeObjectsIgnoresRevisionForOtherGroupKinds(t *testing.T) {
	skel := newTestSkel(t, nil)
	for _, gvk := range []schema.GroupVersionKind{
		appsv1.SchemeGroupVersion.WithKind("DaemonSet"),
		{Group: "example.com", Version: "v1", Kind: "Deployment"},
	} {
		t.Run(gvk.String(), func(t *testing.T) {
			desired := &unstructured.Unstructured{}
			desired.SetGroupVersionKind(gvk)
			live := desired.DeepCopy()
			live.SetAnnotations(map[string]string{deploymentRevisionAnnotation: "1"})
			require.NoError(t, skel.mergeObjects(desired, live))
			assert.NotContains(t, desired.GetAnnotations(), deploymentRevisionAnnotation)
		})
	}
}

func TestMergeServiceAccount(t *testing.T) {
	skel := newTestSkel(t, fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build())

	updatedServiceAccount := newServiceAccountUnstructured("sa", "test-ns")
	currentServiceAccount := newServiceAccountUnstructured("sa", "test-ns")
	currentServiceAccount.SetResourceVersion("42")
	require.NoError(t, unstructured.SetNestedSlice(currentServiceAccount.Object,
		[]any{map[string]any{"name": "sa-token"}}, "secrets"))
	require.NoError(t, unstructured.SetNestedSlice(currentServiceAccount.Object,
		[]any{map[string]any{"name": "pull-secret"}}, "imagePullSecrets"))

	require.NoError(t, skel.mergeObjects(updatedServiceAccount, currentServiceAccount))

	secrets, found, err := unstructured.NestedSlice(updatedServiceAccount.Object, "secrets")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, []any{map[string]any{"name": "sa-token"}}, secrets)

	pullSecrets, found, err := unstructured.NestedSlice(updatedServiceAccount.Object, "imagePullSecrets")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, []any{map[string]any{"name": "pull-secret"}}, pullSecrets)
}

func TestCreateOrUpdateObjsCreatesNewObject(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build()
	skel := newTestSkel(t, fakeClient)

	desiredDaemonSet := newDaemonSetUnstructured("ds-a", "test-ns")

	_, err := skel.createOrUpdateObjs(context.Background(), noopSetControllerReference,
		[]*unstructured.Unstructured{desiredDaemonSet})
	require.NoError(t, err)

	storedDaemonSet := newDaemonSetUnstructured("ds-a", "test-ns")
	require.NoError(t, skel.getObj(context.Background(), storedDaemonSet))
	assert.NotEmpty(t, storedDaemonSet.GetAnnotations()[consts.NvidiaAnnotationHashKey])
	assert.Equal(t, "test-state", storedDaemonSet.GetLabels()[consts.StateLabel])
}

func TestCreateOrUpdateObjsUpdatesExistingObject(t *testing.T) {
	existingConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(existingConfigMap).Build()
	skel := newTestSkel(t, fakeClient)

	desiredConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	require.NoError(t, unstructured.SetNestedStringMap(desiredConfigMap.Object, map[string]string{"key": "new"}, "data"))

	_, err := skel.createOrUpdateObjs(context.Background(), noopSetControllerReference,
		[]*unstructured.Unstructured{desiredConfigMap})
	require.NoError(t, err)

	storedConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	require.NoError(t, skel.getObj(context.Background(), storedConfigMap))
	configMapData, found, err := unstructured.NestedStringMap(storedConfigMap.Object, "data")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "new", configMapData["key"])
}

func TestCreateOrUpdateObjsSkipsUnchangedDaemonSet(t *testing.T) {
	// createOrUpdateObjs hashes a DaemonSet after labelling it and before writing the
	// hash annotation, so the fixture has to be hashed at exactly that point.
	desiredDaemonSet := newDaemonSetUnstructured("ds-a", "test-ns")
	newTestSkel(t, nil).addStateSpecificLabels(desiredDaemonSet)
	desiredHash := utils.GetObjectHash(desiredDaemonSet)

	currentDaemonSet := newDaemonSetUnstructured("ds-a", "test-ns")
	currentDaemonSet.SetLabels(map[string]string{consts.StateLabel: "test-state"})
	currentDaemonSet.SetAnnotations(map[string]string{consts.NvidiaAnnotationHashKey: desiredHash})

	// A matching hash must short-circuit before updateObj is reached; the interceptor
	// is what asserts that.
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(currentDaemonSet).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.UpdateOption) error {
				return fmt.Errorf("unexpected update of an unchanged object")
			},
		}).Build()

	skel := newTestSkel(t, fakeClient)
	_, err := skel.createOrUpdateObjs(context.Background(), noopSetControllerReference,
		[]*unstructured.Unstructured{desiredDaemonSet})
	require.NoError(t, err)
}

func TestCreateOrUpdateObjsSkipsUnchangedSCC(t *testing.T) {
	scheme := skelTestScheme(t)
	require.NoError(t, secv1.Install(scheme))
	updates := 0
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
				updates++
				return wrappedClient.Update(ctx, object, opts...)
			},
		}).Build()
	skel := newTestSkel(t, fakeClient)
	newSCC := func() *unstructured.Unstructured {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(secv1.GroupVersion.WithKind("SecurityContextConstraints"))
		object.SetName("scc-a")
		return object
	}

	for range 2 {
		_, err := skel.createOrUpdateObjs(context.Background(), noopSetControllerReference,
			[]*unstructured.Unstructured{newSCC()})
		require.NoError(t, err)
	}
	stored := &secv1.SecurityContextConstraints{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Name: "scc-a"}, stored))
	assert.NotEmpty(t, stored.Annotations[consts.NvidiaAnnotationHashKey], "the first sync must create the SCC with its hash")
	assert.Zero(t, updates, "the second sync must not update an SCC whose manifest did not change")
}

func TestCreateOrUpdateObjsDoesNotCreateExistingObject(t *testing.T) {
	existingConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(existingConfigMap).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
				return fmt.Errorf("unexpected create of an existing object")
			},
		}).Build()
	skel := newTestSkel(t, fakeClient)

	_, err := skel.createOrUpdateObjs(context.Background(), noopSetControllerReference,
		[]*unstructured.Unstructured{newConfigMapUnstructured("cm-a", "test-ns")})
	require.NoError(t, err)
}

func TestCreateOrUpdateObjsIgnoresAlreadyExistsAfterStaleRead(t *testing.T) {
	// The read reports the object missing while the create reports it present, as when the
	// cache has not yet seen an object that an earlier reconcile created.
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
			},
			Create: func(_ context.Context, _ client.WithWatch, object client.Object, _ ...client.CreateOption) error {
				return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, object.GetName())
			},
			Update: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.UpdateOption) error {
				return fmt.Errorf("unexpected update")
			},
		}).Build()
	skel := newTestSkel(t, fakeClient)

	_, err := skel.createOrUpdateObjs(context.Background(), noopSetControllerReference,
		[]*unstructured.Unstructured{newConfigMapUnstructured("cm-a", "test-ns")})
	require.NoError(t, err)
}

func TestCreateOrUpdateObjsUpdatesOnlyChangedObject(t *testing.T) {
	testCases := map[string]struct {
		desiredData  map[string]string
		liveRevision string
		wantUpdates  int
	}{
		"unchanged object is not updated": {
			desiredData: map[string]string{"key": "value"},
			wantUpdates: 0,
		},
		"changed object is updated": {
			desiredData: map[string]string{"key": "new"},
			wantUpdates: 1,
		},
		"live-only Deployment revision is removed from the ConfigMap": {
			desiredData:  map[string]string{"key": "value"},
			liveRevision: "1",
			wantUpdates:  1,
		},
	}
	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			existingConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
			existingConfigMap.SetLabels(map[string]string{consts.StateLabel: "test-state"})
			// The ConfigMap has already been synced before the live edit.
			objsync.SetHashAnnotation(existingConfigMap)
			if testCase.liveRevision != "" {
				require.NoError(t, unstructured.SetNestedField(existingConfigMap.Object, testCase.liveRevision,
					"metadata", "annotations", deploymentRevisionAnnotation))
			}
			updates := 0
			fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(existingConfigMap).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
						updates++
						return wrappedClient.Update(ctx, object, opts...)
					},
				}).Build()
			desiredConfigMap := newConfigMapUnstructured("cm-a", "test-ns")
			require.NoError(t, unstructured.SetNestedStringMap(desiredConfigMap.Object, testCase.desiredData, "data"))

			_, err := newTestSkel(t, fakeClient).createOrUpdateObjs(context.Background(), noopSetControllerReference,
				[]*unstructured.Unstructured{desiredConfigMap})
			require.NoError(t, err)
			assert.Equal(t, testCase.wantUpdates, updates)
			stored := &corev1.ConfigMap{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(desiredConfigMap), stored))
			assert.NotContains(t, stored.Annotations, deploymentRevisionAnnotation)
		})
	}
}

func TestCreateOrUpdateObjsSkipsServiceAccountWithLiveSecrets(t *testing.T) {
	// Other controllers add secrets to a ServiceAccount, and the rendered ServiceAccount has
	// none. The merge copies them into the desired object, so the two still compare equal.
	existingServiceAccount := newServiceAccountUnstructured("sa-a", "test-ns")
	existingServiceAccount.SetLabels(map[string]string{consts.StateLabel: "test-state"})
	objsync.SetHashAnnotation(existingServiceAccount)
	require.NoError(t, unstructured.SetNestedSlice(existingServiceAccount.Object,
		[]any{map[string]any{"name": "sa-token"}}, "secrets"))
	require.NoError(t, unstructured.SetNestedSlice(existingServiceAccount.Object,
		[]any{map[string]any{"name": "pull-secret"}}, "imagePullSecrets"))
	updates := 0
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(existingServiceAccount).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
				updates++
				return wrappedClient.Update(ctx, object, opts...)
			},
		}).Build()

	_, err := newTestSkel(t, fakeClient).createOrUpdateObjs(context.Background(), noopSetControllerReference,
		[]*unstructured.Unstructured{newServiceAccountUnstructured("sa-a", "test-ns")})
	require.NoError(t, err)
	assert.Zero(t, updates)
}

func TestCreateOrUpdateObjsSetControllerReferenceError(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build()
	skel := newTestSkel(t, fakeClient)

	configMap := newConfigMapUnstructured("cm-a", "test-ns")
	failingSetControllerReference := func(_ *unstructured.Unstructured) error { return fmt.Errorf("ref error") }

	_, err := skel.createOrUpdateObjs(context.Background(), failingSetControllerReference,
		[]*unstructured.Unstructured{configMap})
	require.ErrorContains(t, err, "failed to set controller reference")
}

func TestCreateOrUpdateObjsCreateError(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
				return fmt.Errorf("injected create error")
			},
		}).Build()
	skel := newTestSkel(t, fakeClient)

	configMap := newConfigMapUnstructured("cm-a", "test-ns")
	_, err := skel.createOrUpdateObjs(context.Background(), noopSetControllerReference,
		[]*unstructured.Unstructured{configMap})
	require.ErrorContains(t, err, "injected create error")
}

func TestGetSyncState(t *testing.T) {
	t.Run("all objects ready", func(t *testing.T) {
		configMap := newConfigMapUnstructured("cm-a", "test-ns")
		daemonSet := newDaemonSetUnstructured("ds-a", "test-ns")
		setDaemonSetStatusCounts(daemonSet, 2, 2, 2)
		fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(configMap, daemonSet).Build()
		skel := newTestSkel(t, fakeClient)

		syncState, err := skel.getSyncState(context.Background(),
			[]*unstructured.Unstructured{newConfigMapUnstructured("cm-a", "test-ns"), newDaemonSetUnstructured("ds-a", "test-ns")}, nil)
		require.NoError(t, err)
		assert.Equal(t, SyncState(SyncStateReady), syncState)
	})

	t.Run("object not found is not ready", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).Build()
		skel := newTestSkel(t, fakeClient)
		syncState, err := skel.getSyncState(context.Background(),
			[]*unstructured.Unstructured{newConfigMapUnstructured("cm-missing", "test-ns")}, nil)
		require.NoError(t, err)
		assert.Equal(t, SyncState(SyncStateNotReady), syncState)
	})

	t.Run("daemonset not ready", func(t *testing.T) {
		daemonSet := newDaemonSetUnstructured("ds-a", "test-ns")
		setDaemonSetStatusCounts(daemonSet, 3, 1, 1)
		fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(daemonSet).Build()
		skel := newTestSkel(t, fakeClient)
		syncState, err := skel.getSyncState(context.Background(),
			[]*unstructured.Unstructured{newDaemonSetUnstructured("ds-a", "test-ns")}, nil)
		require.NoError(t, err)
		assert.Equal(t, SyncState(SyncStateNotReady), syncState)
	})

	t.Run("get error propagates", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
					return fmt.Errorf("injected get error")
				},
			}).Build()
		skel := newTestSkel(t, fakeClient)
		syncState, err := skel.getSyncState(context.Background(),
			[]*unstructured.Unstructured{newConfigMapUnstructured("cm-a", "test-ns")}, nil)
		require.Error(t, err)
		assert.Equal(t, SyncState(SyncStateNotReady), syncState)
	})

	t.Run("deployment ready", func(t *testing.T) {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "dep-a", Namespace: "test-ns"},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](1)},
			Status:     appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(deployment).Build()
		skel := newTestSkel(t, fakeClient)
		syncState, err := skel.getSyncState(context.Background(),
			[]*unstructured.Unstructured{newDeploymentUnstructured("dep-a", "test-ns")}, nil)
		require.NoError(t, err)
		assert.Equal(t, SyncState(SyncStateReady), syncState)
	})

	t.Run("deployment not ready", func(t *testing.T) {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "dep-a", Namespace: "test-ns"},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
			Status:     appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).WithObjects(deployment).Build()
		skel := newTestSkel(t, fakeClient)
		syncState, err := skel.getSyncState(context.Background(),
			[]*unstructured.Unstructured{newDeploymentUnstructured("dep-a", "test-ns")}, nil)
		require.NoError(t, err)
		assert.Equal(t, SyncState(SyncStateNotReady), syncState)
	})
}

func TestSyncObjects(t *testing.T) {
	ownerDriverCR := &nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "driver-a", UID: "uid-a"}}

	t.Run("creates objects with owner reference", func(t *testing.T) {
		// driverTestScheme registers NVIDIADriver, so SetControllerReference resolves the owner.
		scheme := driverTestScheme(t)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		skel := &stateSkel{name: "state-driver", namespace: "test-ns", client: fakeClient, scheme: scheme}

		_, err := skel.syncObjects(context.Background(), ownerDriverCR,
			[]*unstructured.Unstructured{newDaemonSetUnstructured("ds-a", "test-ns")})
		require.NoError(t, err)

		daemonSetList := &appsv1.DaemonSetList{}
		require.NoError(t, fakeClient.List(context.Background(), daemonSetList))
		require.Len(t, daemonSetList.Items, 1)
		require.Len(t, daemonSetList.Items[0].OwnerReferences, 1)
		assert.Equal(t, "driver-a", daemonSetList.Items[0].OwnerReferences[0].Name)
	})

	t.Run("second sync of unchanged objects sends no writes", func(t *testing.T) {
		scheme := driverTestScheme(t)
		writes := 0
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.CreateOption) error {
					writes++
					return wrappedClient.Create(ctx, object, opts...)
				},
				Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
					writes++
					return wrappedClient.Update(ctx, object, opts...)
				},
			}).Build()
		skel := &stateSkel{name: "state-driver", namespace: "test-ns", client: fakeClient, scheme: scheme}
		// syncObjects changes the objects it is given, so each sync gets new copies.
		desiredObjects := func() []*unstructured.Unstructured {
			role := &unstructured.Unstructured{}
			role.SetGroupVersionKind(rbacv1.SchemeGroupVersion.WithKind("Role"))
			role.SetName("role-a")
			role.SetNamespace("test-ns")
			require.NoError(t, unstructured.SetNestedSlice(role.Object, []any{map[string]any{
				"apiGroups": []any{""}, "resources": []any{"configmaps"}, "verbs": []any{"get"},
			}}, "rules"))
			return []*unstructured.Unstructured{
				newConfigMapUnstructured("cm-a", "test-ns"),
				role,
				newDaemonSetUnstructured("ds-a", "test-ns"),
			}
		}

		_, err := skel.syncObjects(context.Background(), ownerDriverCR, desiredObjects())
		require.NoError(t, err)
		require.Equal(t, 3, writes, "the first sync creates each object")

		writes = 0
		_, err = skel.syncObjects(context.Background(), ownerDriverCR, desiredObjects())
		require.NoError(t, err)
		assert.Zero(t, writes, "the second sync must not write objects that did not change")
	})

	t.Run("uses the updated DaemonSet while the cache is stale", func(t *testing.T) {
		scheme := driverTestScheme(t)
		cached := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "ds-a", Namespace: "test-ns", ResourceVersion: "1", Generation: 1},
			Spec: appsv1.DaemonSetSpec{
				UpdateStrategy: appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType},
			},
			Status: appsv1.DaemonSetStatus{
				ObservedGeneration:     1,
				DesiredNumberScheduled: 2,
				NumberAvailable:        2,
				UpdatedNumberScheduled: 2,
			},
		}
		reads := 0
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cached).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, object client.Object, _ ...client.GetOption) error {
					reads++
					cached.DeepCopyInto(object.(*appsv1.DaemonSet))
					return nil
				},
				Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
					// The API advances the generation while the cache still holds the old object.
					object.SetGeneration(cached.Generation + 1)
					return wrappedClient.Update(ctx, object, opts...)
				},
			}).Build()
		skel := &stateSkel{name: "state-driver", namespace: "test-ns", client: fakeClient, scheme: scheme}
		desired := newDaemonSetUnstructured(cached.Name, cached.Namespace)
		require.NoError(t, unstructured.SetNestedField(desired.Object, string(appsv1.RollingUpdateDaemonSetStrategyType),
			"spec", "updateStrategy", "type"))

		syncState, err := skel.syncObjects(t.Context(), ownerDriverCR, []*unstructured.Unstructured{desired})
		require.NoError(t, err)
		require.Equal(t, SyncState(SyncStateNotReady), syncState)
		assert.Equal(t, 1, reads, "readiness should reuse the update response")
	})

	t.Run("keeps the Deployment revision so a ready Deployment stays ready", func(t *testing.T) {
		scheme := driverTestScheme(t)
		updates := 0
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&appsv1.Deployment{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
					updates++
					// The API server keeps a Deployment's generation and bumps it when its annotations change.
					stored := &appsv1.Deployment{}
					if err := wrappedClient.Get(ctx, client.ObjectKeyFromObject(object), stored); err != nil {
						return err
					}
					generation := stored.Generation
					if !maps.Equal(stored.Annotations, object.GetAnnotations()) {
						generation++
					}
					object.SetGeneration(generation)
					return wrappedClient.Update(ctx, object, opts...)
				},
			}).Build()
		skel := &stateSkel{name: "state-driver", namespace: "test-ns", client: fakeClient, scheme: scheme}
		desiredObjects := func() []*unstructured.Unstructured {
			return []*unstructured.Unstructured{newDeploymentUnstructured("dep-a", "test-ns")}
		}

		_, err := skel.syncObjects(t.Context(), ownerDriverCR, desiredObjects())
		require.NoError(t, err)

		// The Deployment controller adds the revision annotation and reports a finished rollout.
		stored := &appsv1.Deployment{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "dep-a", Namespace: "test-ns"}, stored))
		stored.Annotations[deploymentRevisionAnnotation] = "1"
		require.NoError(t, fakeClient.Update(t.Context(), stored))
		stored.Status = appsv1.DeploymentStatus{ObservedGeneration: stored.Generation, UpdatedReplicas: 1, AvailableReplicas: 1}
		require.NoError(t, fakeClient.Status().Update(t.Context(), stored))
		updates = 0

		syncState, err := skel.syncObjects(t.Context(), ownerDriverCR, desiredObjects())
		require.NoError(t, err)
		assert.Equal(t, 1, updates, "the Deployment must be updated, so the merge runs")
		assert.Equal(t, SyncState(SyncStateReady), syncState)
		after := &appsv1.Deployment{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(stored), after))
		assert.Equal(t, "1", after.Annotations[deploymentRevisionAnnotation])
		assert.Equal(t, stored.Generation, after.Generation, "keeping the annotation must not bump the generation")
	})

	t.Run("set controller reference error", func(t *testing.T) {
		// skelTestScheme omits NVIDIADriver, so SetControllerReference on the owner fails.
		scheme := skelTestScheme(t)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		skel := &stateSkel{name: "state-driver", namespace: "test-ns", client: fakeClient, scheme: scheme}

		_, err := skel.syncObjects(context.Background(), ownerDriverCR,
			[]*unstructured.Unstructured{newDaemonSetUnstructured("ds-a", "test-ns")})
		require.ErrorContains(t, err, "failed to create/update objects")
	})
}

func toUnstructuredDaemonSet(t *testing.T, daemonSet *appsv1.DaemonSet) *unstructured.Unstructured {
	t.Helper()
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(daemonSet)
	require.NoError(t, err)
	return &unstructured.Unstructured{Object: object}
}

func TestIsDaemonSetReady(t *testing.T) {
	testCases := []struct {
		name          string
		daemonSet     *appsv1.DaemonSet
		expectedReady bool
	}{
		{
			name: "zero desired pods after the DaemonSet controller processed the object",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status:     appsv1.DaemonSetStatus{ObservedGeneration: 1},
			},
			expectedReady: true,
		},
		{
			name: "zero desired pods but the DaemonSet controller has not processed the object yet",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status:     appsv1.DaemonSetStatus{ObservedGeneration: 0},
			},
			expectedReady: false,
		},
		{
			name: "zero desired pods with a misscheduled pod still running",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration: 1,
					NumberMisscheduled: 1,
				},
			},
			expectedReady: false,
		},
		{
			name: "zero desired pods with a pod still scheduled (draining)",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     1,
					CurrentNumberScheduled: 1,
				},
			},
			expectedReady: false,
		},
		{
			name: "all desired pods available but none updated",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     2,
					DesiredNumberScheduled: 2,
					CurrentNumberScheduled: 2,
					NumberAvailable:        2,
					UpdatedNumberScheduled: 0,
				},
			},
			expectedReady: false,
		},
		{
			name: "all desired pods available but only some updated",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     2,
					DesiredNumberScheduled: 2,
					CurrentNumberScheduled: 2,
					NumberAvailable:        2,
					UpdatedNumberScheduled: 1,
				},
			},
			expectedReady: false,
		},
		{
			name: "all desired pods updated but only some available",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     2,
					DesiredNumberScheduled: 2,
					CurrentNumberScheduled: 2,
					NumberAvailable:        1,
					UpdatedNumberScheduled: 2,
				},
			},
			expectedReady: false,
		},
		{
			name: "all desired pods available and updated",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     2,
					DesiredNumberScheduled: 2,
					CurrentNumberScheduled: 2,
					NumberAvailable:        2,
					UpdatedNumberScheduled: 2,
				},
			},
			expectedReady: true,
		},
		{
			name: "desired pods not yet available",
			daemonSet: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     1,
					DesiredNumberScheduled: 1,
					CurrentNumberScheduled: 1,
					NumberAvailable:        0,
				},
			},
			expectedReady: false,
		},
	}

	skel := &stateSkel{}
	// OnDelete waits for manual replacement of old pods; availability alone does
	// not mean the requested configuration has been applied.
	for _, strategy := range []appsv1.DaemonSetUpdateStrategyType{appsv1.RollingUpdateDaemonSetStrategyType, appsv1.OnDeleteDaemonSetStrategyType} {
		t.Run(string(strategy), func(t *testing.T) {
			for _, testCase := range testCases {
				t.Run(testCase.name, func(t *testing.T) {
					ds := testCase.daemonSet.DeepCopy()
					ds.Spec.UpdateStrategy.Type = strategy
					ready, err := skel.isDaemonSetReady(toUnstructuredDaemonSet(t, ds), logr.Discard())
					require.NoError(t, err)
					assert.Equal(t, testCase.expectedReady, ready)
				})
			}
		})
	}
}

func TestGetSupportedGVKs(t *testing.T) {
	// deleteStateRelatedObjects deletes every kind in this list, so a kind dropped
	// from it silently leaks objects: assert the whole set, not a sample of it.
	expectedGVKs := []schema.GroupVersionKind{
		{Group: "", Version: "v1", Kind: "ServiceAccount"},
		{Group: "", Version: "v1", Kind: "ConfigMap"},
		{Group: "apps", Version: "v1", Kind: "DaemonSet"},
		{Group: "apps", Version: "v1", Kind: "Deployment"},
		{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"},
		{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"},
		{Group: "batch", Version: "v1", Kind: "CronJob"},
		{Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraints"},
		{Group: "", Version: "v1", Kind: "Pod"},
		{Group: "", Version: "v1", Kind: "Service"},
		{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"},
		{Group: "scheduling.k8s.io", Version: "v1", Kind: "PriorityClass"},
		{Group: "", Version: "v1", Kind: "Taint"},
		{Group: "policy", Version: "v1beta1", Kind: "PodSecurityPolicy"},
		{Group: "node.k8s.io", Version: "v1", Kind: "RuntimeClass"},
		{Group: "monitoring.coreos.com", Version: "v1", Kind: "PrometheusRule"},
		{Group: "resource.k8s.io", Version: "v1", Kind: "ResourceClaimTemplate"},
		{Group: "resource.k8s.io", Version: "v1beta2", Kind: "ResourceClaimTemplate"},
		{Group: "resource.k8s.io", Version: "v1beta1", Kind: "ResourceClaimTemplate"},
	}
	assert.ElementsMatch(t, expectedGVKs, getSupportedGVKs())
}

func TestDaemonSetReadinessRequiresObservedGeneration(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		generation int64
		observed   int64
		desired    int32
		available  int32
		updated    int32
		wantReady  bool
	}{
		"initial generation not observed": {1, 0, 2, 2, 2, false},
		"previous generation still ready": {3, 2, 2, 2, 2, false},
		"current generation ready":        {3, 3, 2, 2, 2, true},
		"newer observed generation":       {3, 4, 2, 2, 2, true},
		"current generation rolling out":  {3, 3, 2, 2, 1, false},
		"current generation unavailable":  {3, 3, 2, 1, 2, false},
		"OnDelete update not rolled out":  {3, 3, 2, 2, 0, false},
		"zero nodes not observed":         {3, 2, 0, 0, 0, false},
		"zero nodes observed":             {3, 3, 0, 0, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ds := &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: tc.generation},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     tc.observed,
					DesiredNumberScheduled: tc.desired,
					NumberAvailable:        tc.available,
					UpdatedNumberScheduled: tc.updated,
				},
			}
			ready, err := (&stateSkel{}).isDaemonSetReady(toUnstructuredDaemonSet(t, ds), logr.Discard())
			require.NoError(t, err)
			require.Equal(t, tc.wantReady, ready)
		})
	}
}

func TestGetSyncStateWaitsForDaemonSetController(t *testing.T) {
	t.Parallel()

	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "updating-operand", Namespace: "test-ns", Generation: 2},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration:     1,
			DesiredNumberScheduled: 2,
			CurrentNumberScheduled: 2,
			NumberAvailable:        2,
			UpdatedNumberScheduled: 2,
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(skelTestScheme(t)).
		WithStatusSubresource(&appsv1.DaemonSet{}).WithObjects(ds).Build()
	skel := newTestSkel(t, k8sClient)
	objects := []*unstructured.Unstructured{newDaemonSetUnstructured(ds.Name, ds.Namespace)}

	state, err := skel.getSyncState(context.Background(), objects, nil)
	require.NoError(t, err)
	require.Equal(t, SyncState(SyncStateNotReady), state)

	current := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(ds), current))
	current.Status.ObservedGeneration = current.Generation
	require.NoError(t, k8sClient.Status().Update(context.Background(), current))

	state, err = skel.getSyncState(context.Background(), objects, nil)
	require.NoError(t, err)
	require.Equal(t, SyncState(SyncStateReady), state)
}
