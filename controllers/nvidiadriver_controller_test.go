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

package controllers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/conditions"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/state"
	"github.com/NVIDIA/gpu-operator/internal/validator"
)

// FakeConditionUpdater implements conditions.Updater
// It always returns CustomError if set
type FakeConditionUpdater struct {
	CustomError      error
	LastErrorReason  string
	LastErrorMessage string
}

// SetConditionsError always returns CustomError if set
func (f *FakeConditionUpdater) SetConditionsError(ctx context.Context, obj any, condType, msg string) error {
	f.LastErrorReason = condType
	f.LastErrorMessage = msg
	return f.CustomError
}

// SetConditionsReady always returns CustomError if set
func (f *FakeConditionUpdater) SetConditionsReady(ctx context.Context, obj any, condType, msg string) error {
	return f.CustomError
}

// FakeNodeSelectorValidator always returns CustomError if set
type FakeNodeSelectorValidator struct {
	CustomError error
}

// Validate always returns CustomError if set
func (f *FakeNodeSelectorValidator) Validate(ctx context.Context, cr *nvidiav1alpha1.NVIDIADriver) error {
	return f.CustomError
}

type patchFailingClient struct {
	client.Client
	patchErr error
}

func (c *patchFailingClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return c.patchErr
}

// newTestLogger creates a zap.Logger that writes to an in-memory buffer for testing
func newTestLogger() (logr.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}

	encoder := zapcore.NewConsoleEncoder(zapcore.EncoderConfig{
		MessageKey:   "msg",
		LevelKey:     "level",
		NameKey:      "logger",
		CallerKey:    "caller",
		EncodeLevel:  zapcore.CapitalLevelEncoder,
		EncodeCaller: zapcore.ShortCallerEncoder,
		EncodeName:   zapcore.FullNameEncoder,
	})

	core := zapcore.NewCore(encoder, zapcore.AddSync(buf), zapcore.DebugLevel)
	zapLogger := zap.New(core)

	return zapr.NewLogger(zapLogger), buf
}

// TestReconcile tests that reconciliation proceeds or skips based on the
// ClusterPolicy and NVIDIADriver. Since Reconcile() does in-memory updates,
// we just ensure it does not error out or the error is handled gracefully.
func TestReconcile(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	tests := []struct {
		name             string
		useCRD           *bool
		driverEnabled    *bool
		gpuClusterExists bool
		spec             nvidiav1alpha1.NVIDIADriverSpec
		validator        validator.Validator
		error            error
		expectedLog      string
	}{
		{
			name:   "ClusterPolicy has driver CRD false → reconciliation skips driver",
			useCRD: new(false),
			validator: &FakeNodeSelectorValidator{
				CustomError: errors.New("fake list error"),
			},
			error:       nil,
			expectedLog: "useNvidiaDriverCRD is not enabled in ClusterPolicy",
		},
		{
			name:             "driver CRD false with GPUCluster → reconciliation still skips driver",
			useCRD:           new(false),
			gpuClusterExists: true,
			validator: &FakeNodeSelectorValidator{
				CustomError: errors.New("fake list error"),
			},
			error:       nil,
			expectedLog: "useNvidiaDriverCRD is not enabled in ClusterPolicy",
		},
		{
			name:   "ClusterPolicy has driver CRD true but validator errors",
			useCRD: new(true),
			validator: &FakeNodeSelectorValidator{
				CustomError: errors.New("fake list error"),
			},
			error:       nil,
			expectedLog: "nodeSelector validation failed",
		},
		{
			name:          "ClusterPolicy has driver disabled and driver CRD true but validator errors",
			useCRD:        new(true),
			driverEnabled: new(false),
			validator: &FakeNodeSelectorValidator{
				CustomError: errors.New("fake list error"),
			},
			error:       nil,
			expectedLog: "nodeSelector validation failed",
		},
		{
			name:   "driver CRD true, no validator errors, use precompiled drivers and GDS enabled",
			useCRD: new(true),
			spec: nvidiav1alpha1.NVIDIADriverSpec{
				UsePrecompiled: new(true),
				GPUDirectStorage: &nvidiav1alpha1.GPUDirectStorageSpec{
					Enabled: new(true),
				},
			},
			validator: &FakeNodeSelectorValidator{
				CustomError: nil,
			},
			error:       nil,
			expectedLog: "GPUDirect Storage driver (nvidia-fs) and/or GDRCopy driver is not supported along with pre-compiled NVIDIA drivers",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger, buf := newTestLogger()
			ctx := ctrl.LoggerInto(context.Background(), logger)
			driver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-driver",
					Namespace: "default",
				},
				Spec: tc.spec,
			}

			cp := &gpuv1.ClusterPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: gpuv1.ClusterPolicySpec{
					Driver: gpuv1.DriverSpec{
						UseNvidiaDriverCRD: tc.useCRD,
						Enabled:            tc.driverEnabled,
					},
				},
			}

			// Initialize fake client with ClusterPolicy (driver optional)
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cp, driver).WithStatusSubresource(driver)
			if tc.gpuClusterExists {
				gc := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "config"}}
				clientBuilder = clientBuilder.WithObjects(gc)
			}
			client := clientBuilder.Build()

			reconciler := &NVIDIADriverReconciler{
				Client:                client,
				Scheme:                scheme,
				nodeSelectorValidator: tc.validator,
			}

			req := ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      driver.Name,
					Namespace: driver.Namespace,
				},
			}

			_, err := reconciler.Reconcile(ctx, req)

			if tc.error != nil {
				require.Error(t, err)
				require.EqualError(t, err, tc.error.Error())
			} else {
				require.NoError(t, err)
			}

			logs := buf.String()
			if tc.expectedLog != "" {
				require.Contains(t, logs, tc.expectedLog)
			}
		})
	}
}

func TestNVIDIADriverReconcileHostRoot(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	cp := testSourceCP()
	cp.Spec.Driver.Enabled = new(true)
	cp.Spec.Driver.UseNvidiaDriverCRD = new(true)
	cp.Spec.HostPaths.RootFS = "/cp-root"
	gpuCluster := testSourceGC()
	gpuCluster.Finalizers = nil
	initializedGPUCluster := testSourceGC()
	initializedGPUCluster.Status.State = nvidiav1alpha1.NotReady
	initializedGPUCluster.Status.Conditions = []metav1.Condition{{Type: nodeSelectionInitialized, Status: metav1.ConditionTrue, Reason: "AdoptionComplete"}}

	tests := []struct {
		name             string
		objects          []client.Object
		expectedHostRoot string
		addGPUCluster    bool
	}{
		{
			name:             "GPUCluster present, host root hardcoded",
			objects:          []client.Object{gpuCluster.DeepCopy()},
			expectedHostRoot: "/",
		},
		{
			name:             "adding or removing GPUCluster preserves ClusterPolicy host root",
			objects:          []client.Object{cp},
			expectedHostRoot: "/cp-root",
			addGPUCluster:    true,
		},
		{
			name:             "an initialized GPUCluster keeps the default host root even when temporarily NotReady",
			objects:          []client.Object{cp.DeepCopy(), initializedGPUCluster},
			expectedHostRoot: "/",
		},
		{
			name:             "neither ClusterPolicy nor GPUCluster, host root defaults to /",
			expectedHostRoot: "/",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			driver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "test-driver"},
			}

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(append([]client.Object{driver}, tc.objects...)...).
				WithStatusSubresource(&nvidiav1alpha1.NVIDIADriver{}).
				Build()

			stateManager := &fakeStateManager{results: state.Results{Status: state.SyncStateReady}}

			reconciler := &NVIDIADriverReconciler{
				Client:                c,
				Scheme:                scheme,
				nodeSelectorValidator: &FakeNodeSelectorValidator{},
				stateManager:          stateManager,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: driver.Name}}
			assertHostRoot := func() {
				t.Helper()
				stateManager.lastCatalog = nil
				_, err := reconciler.Reconcile(t.Context(), req)
				require.NoError(t, err)
				require.NotNil(t, stateManager.lastCatalog)
				require.Equal(t, tc.expectedHostRoot, stateManager.lastCatalog.Get(state.InfoTypeHostRoot))
			}
			assertHostRoot()
			if tc.addGPUCluster {
				gc := gpuCluster.DeepCopy()
				require.NoError(t, c.Create(t.Context(), gc))
				assertHostRoot()
				require.NoError(t, c.Delete(t.Context(), gc))
				assertHostRoot()
			}

			instance := &nvidiav1alpha1.NVIDIADriver{}
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: driver.Name}, instance))
			require.Equal(t, nvidiav1alpha1.Ready, instance.Status.State)
		})
	}
}

func TestReconcileGDSKernelModuleType(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	for name, tc := range map[string]struct {
		version                string
		enabled                bool
		precompiled            bool
		gdrcopy                bool
		requiresOpen           bool
		omitGDS                bool
		enabledUnspecified     bool
		precompiledUnspecified bool
		legacyOpen             *bool
	}{
		"deprecated open modules true":             {version: "2.29.4", enabled: true, requiresOpen: true, legacyOpen: new(true)},
		"deprecated open modules false":            {version: "2.29.4", enabled: true, requiresOpen: true, legacyOpen: new(false)},
		"reported version":                         {version: "2.29.4", enabled: true, requiresOpen: true},
		"minimum version":                          {version: "2.17.5", enabled: true, requiresOpen: true},
		"prefixed version":                         {version: "v2.29.4", enabled: true, requiresOpen: true},
		"image digest":                             {version: "sha256:abcdef", enabled: true, requiresOpen: true},
		"older version":                            {version: "2.17.4", enabled: true},
		"GDS unspecified":                          {omitGDS: true},
		"GDS enabled unspecified":                  {version: "2.29.4", enabledUnspecified: true},
		"prefixed older version":                   {version: "v2.17.4", enabled: true},
		"prefixed minimum version":                 {version: "v2.17.5", enabled: true, requiresOpen: true},
		"prerelease below minimum":                 {version: "2.17.5-rc.1", enabled: true},
		"precompiled unspecified":                  {version: "2.29.4", enabled: true, requiresOpen: true, precompiledUnspecified: true},
		"GDS and GDRCopy":                          {version: "2.29.4", enabled: true, gdrcopy: true, requiresOpen: true},
		"precompiled with GDS and GDRCopy":         {version: "2.29.4", enabled: true, gdrcopy: true, precompiled: true},
		"precompiled with GDS unspecified":         {precompiled: true, omitGDS: true},
		"precompiled with GDS enabled unspecified": {precompiled: true, version: "2.29.4", enabledUnspecified: true},
		"GDS disabled":                             {version: "2.29.4"},
		"precompiled with GDS":                     {version: "2.29.4", enabled: true, precompiled: true},
		"precompiled with GDRCopy":                 {precompiled: true, gdrcopy: true},
		"precompiled without GDS or GDRCopy":       {precompiled: true},
	} {
		t.Run(name, func(t *testing.T) {
			for _, moduleType := range []string{"auto", "open", "proprietary", ""} {
				t.Run("kernelModuleType="+moduleType, func(t *testing.T) {
					driver := &nvidiav1alpha1.NVIDIADriver{
						ObjectMeta: metav1.ObjectMeta{Name: "test-driver"},
						Spec: nvidiav1alpha1.NVIDIADriverSpec{
							Version:              "595.91.07",
							KernelModuleType:     moduleType,
							UseOpenKernelModules: tc.legacyOpen, //nolint:staticcheck // Verify the deprecated field cannot override kernelModuleType validation.
							UsePrecompiled:       new(tc.precompiled),
							GDRCopy:              &nvidiav1alpha1.GDRCopySpec{Enabled: new(tc.gdrcopy)},
							GPUDirectStorage: &nvidiav1alpha1.GPUDirectStorageSpec{
								Enabled: new(tc.enabled),
								Version: tc.version,
							},
						},
					}
					if tc.omitGDS {
						driver.Spec.GPUDirectStorage = nil
					} else if tc.enabledUnspecified {
						driver.Spec.GPUDirectStorage.Enabled = nil
					}
					if tc.precompiledUnspecified {
						driver.Spec.UsePrecompiled = nil
					}
					cp := &gpuv1.ClusterPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"},
						Spec: gpuv1.ClusterPolicySpec{
							Driver: gpuv1.DriverSpec{UseNvidiaDriverCRD: new(true)},
						},
					}
					// Existing CRs may retain an error from the obsolete GDS validation.
					driver.Status.State = nvidiav1alpha1.NotReady
					conditions.SetError(&driver.Status.Conditions, conditions.ReconcileFailed, "previous GDS validation failure")
					c := fake.NewClientBuilder().WithScheme(scheme).
						WithObjects(cp, driver).
						WithStatusSubresource(&nvidiav1alpha1.NVIDIADriver{}).Build()
					manager := &fakeStateManager{results: state.Results{Status: state.SyncStateReady}}
					reconciler := &NVIDIADriverReconciler{
						Client:                c,
						Scheme:                scheme,
						nodeSelectorValidator: &FakeNodeSelectorValidator{},
						stateManager:          manager,
					}

					_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
						NamespacedName: types.NamespacedName{Name: driver.Name},
					})
					require.NoError(t, err)

					instance := &nvidiav1alpha1.NVIDIADriver{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(driver), instance))

					expectedError := ""
					if tc.precompiled && (tc.enabled || tc.gdrcopy) {
						expectedError = "not supported along with pre-compiled NVIDIA drivers"
					} else if tc.requiresOpen && moduleType == "proprietary" {
						expectedError = "kernelModuleType=open"
					}
					if expectedError != "" {
						require.Nil(t, manager.lastCatalog, "incompatible settings must not reach state synchronization")
						require.Equal(t, nvidiav1alpha1.NotReady, instance.Status.State)
						errorCondition := meta.FindStatusCondition(instance.Status.Conditions, conditions.Error)
						require.NotNil(t, errorCondition)
						require.Equal(t, metav1.ConditionTrue, errorCondition.Status)
						require.Equal(t, conditions.ReconcileFailed, errorCondition.Reason)
						require.Contains(t, errorCondition.Message, expectedError)
						if !tc.precompiled {
							require.Contains(t, errorCondition.Message, "cannot be used with 'kernelModuleType=proprietary'")
							require.Contains(t, errorCondition.Message, "kernelModuleType=auto")
							require.Contains(t, errorCondition.Message, "based on the GPU and driver branch")
						}
						require.NotContains(t, errorCondition.Message, "useOpenKernelModules")
						require.True(t, meta.IsStatusConditionFalse(instance.Status.Conditions, conditions.Ready))
						// Rejected settings must stay rejected on retries without syncing resources.
						_, err = reconciler.Reconcile(t.Context(), ctrl.Request{
							NamespacedName: types.NamespacedName{Name: driver.Name},
						})
						require.NoError(t, err)
						require.Nil(t, manager.lastCatalog)
						if tc.precompiled {
							return
						}

						// Correcting the explicit module type must clear the error and resume synchronization.
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(driver), instance))
						instance.Spec.KernelModuleType = "auto"
						require.NoError(t, c.Update(t.Context(), instance))
						_, err = reconciler.Reconcile(t.Context(), ctrl.Request{
							NamespacedName: types.NamespacedName{Name: driver.Name},
						})
						require.NoError(t, err)
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(driver), instance))
					}

					require.NotNil(t, manager.lastCatalog, "accepted settings must reach state synchronization")
					require.Equal(t, nvidiav1alpha1.Ready, instance.Status.State)
					require.True(t, meta.IsStatusConditionTrue(instance.Status.Conditions, conditions.Ready))
					require.True(t, meta.IsStatusConditionFalse(instance.Status.Conditions, conditions.Error))

					_, err = reconciler.Reconcile(t.Context(), ctrl.Request{
						NamespacedName: types.NamespacedName{Name: driver.Name},
					})
					require.NoError(t, err)
					repeatedInstance := &nvidiav1alpha1.NVIDIADriver{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(driver), repeatedInstance))
					require.Equal(t, instance.Status, repeatedInstance.Status)

					// Passing validation must not hide an unready driver pod, and readiness must recover.
					for _, syncStatus := range []state.SyncState{state.SyncStateNotReady, state.SyncStateReady} {
						manager.results.Status = syncStatus
						result, err := reconciler.Reconcile(t.Context(), ctrl.Request{
							NamespacedName: types.NamespacedName{Name: driver.Name},
						})
						require.NoError(t, err)
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(driver), repeatedInstance))
						require.Equal(t, nvidiav1alpha1.State(syncStatus), repeatedInstance.Status.State)
						if syncStatus == state.SyncStateNotReady {
							require.Positive(t, result.RequeueAfter)
							errorCondition := meta.FindStatusCondition(repeatedInstance.Status.Conditions, conditions.Error)
							require.NotNil(t, errorCondition)
							require.Equal(t, metav1.ConditionTrue, errorCondition.Status)
							require.Equal(t, conditions.DriverNotReady, errorCondition.Reason)
							require.True(t, meta.IsStatusConditionFalse(repeatedInstance.Status.Conditions, conditions.Ready))
						} else {
							require.Zero(t, result.RequeueAfter)
							require.True(t, meta.IsStatusConditionTrue(repeatedInstance.Status.Conditions, conditions.Ready))
							require.True(t, meta.IsStatusConditionFalse(repeatedInstance.Status.Conditions, conditions.Error))
						}
					}
				})
			}
		})
	}
}

func TestReconcileConflictSetsNotReadyState(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-driver",
			Namespace: "default",
		},
		Status: nvidiav1alpha1.NVIDIADriverStatus{
			State: nvidiav1alpha1.Ready,
		},
	}

	cp := &gpuv1.ClusterPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: gpuv1.ClusterPolicySpec{
			Driver: gpuv1.DriverSpec{
				UseNvidiaDriverCRD: new(true),
			},
		},
	}

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cp, driver).WithStatusSubresource(driver).Build()

	reconciler := &NVIDIADriverReconciler{
		Client: client,
		Scheme: scheme,
		nodeSelectorValidator: &FakeNodeSelectorValidator{
			CustomError: errors.New("conflicting selector"),
		},
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      driver.Name,
			Namespace: driver.Namespace,
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	require.NoError(t, err)

	updated := &nvidiav1alpha1.NVIDIADriver{}
	require.NoError(t, client.Get(context.Background(), req.NamespacedName, updated))
	require.Equal(t, nvidiav1alpha1.NotReady, updated.Status.State)
	errorCond := meta.FindStatusCondition(updated.Status.Conditions, conditions.Error)
	require.NotNil(t, errorCond)
	require.Equal(t, metav1.ConditionTrue, errorCond.Status)
	require.Equal(t, conditions.ConflictingNodeSelector, errorCond.Reason)
}

func TestReconcileMultipleDefaultDriversSetsNotReadyState(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	defaultDriver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "default-a"},
		Spec:       nvidiav1alpha1.NVIDIADriverSpec{Default: true},
	}
	secondDefaultDriver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "default-b"},
		Spec:       nvidiav1alpha1.NVIDIADriverSpec{Default: true},
	}
	cp := &gpuv1.ClusterPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: gpuv1.ClusterPolicySpec{
			Driver: gpuv1.DriverSpec{UseNvidiaDriverCRD: new(true)},
		},
	}

	client := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cp, defaultDriver, secondDefaultDriver).
		WithStatusSubresource(defaultDriver, secondDefaultDriver).
		Build()
	reconciler := &NVIDIADriverReconciler{
		Client:                client,
		Scheme:                scheme,
		nodeSelectorValidator: validator.NewNodeSelectorValidator(client),
	}

	for _, name := range []string{defaultDriver.Name, secondDefaultDriver.Name} {
		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: name},
		})
		require.NoError(t, err)
		updated := &nvidiav1alpha1.NVIDIADriver{}
		require.NoError(t, client.Get(context.Background(), types.NamespacedName{Name: name}, updated))
		require.Equal(t, nvidiav1alpha1.NotReady, updated.Status.State)
		errorCond := meta.FindStatusCondition(updated.Status.Conditions, conditions.Error)
		require.NotNil(t, errorCond)
		require.Equal(t, metav1.ConditionTrue, errorCond.Status)
		require.Equal(t, conditions.ReconcileFailed, errorCond.Reason)
		require.Contains(t, errorCond.Message, "multiple default NVIDIADrivers found")
	}
}

func TestAssignedNodeCount(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	labelsFor := func(gpuPresent, owner, pool string) map[string]string {
		return map[string]string{
			consts.GPUPresentLabel:        gpuPresent,
			consts.NVIDIADriverOwnerLabel: owner,
			"pool":                        pool,
		}
	}
	// Each excluded node differs from a counted node by exactly one label.
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		nodeWithLabels("match-1", labelsFor("true", "test-driver", "h100")),
		nodeWithLabels("match-2", labelsFor("true", "test-driver", "h100")),
		nodeWithLabels("gpu-present-false", labelsFor("false", "test-driver", "h100")),
		nodeWithLabels("other-owner", labelsFor("true", "other-driver", "h100")),
		nodeWithLabels("wrong-pool", labelsFor("true", "test-driver", "a100")),
	).Build()

	for name, nodeSelector := range map[string]map[string]string{
		"nodeSelector narrows the assigned nodes": {"pool": "h100"},
		// The driver state deploys to the nodes matching the required labels
		// whatever the nodeSelector says about them, so the count must too.
		"nodeSelector cannot override the required labels": {
			"pool":                        "h100",
			consts.GPUPresentLabel:        "false",
			consts.NVIDIADriverOwnerLabel: "other-driver",
		},
	} {
		t.Run(name, func(t *testing.T) {
			driver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "test-driver"},
				Spec:       nvidiav1alpha1.NVIDIADriverSpec{NodeSelector: nodeSelector},
			}
			count, err := (&NVIDIADriverReconciler{Client: k8sClient}).assignedNodeCount(context.Background(), driver)
			require.NoError(t, err)
			require.Equal(t, int32(2), count)
		})
	}
}

// A reconcile that reads a stale CR must conflict on the single status write
// without persisting either the new state or conditions.
func TestReconcileStaleReadConflictsThenConverges(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "test-driver"},
		Status:     nvidiav1alpha1.NVIDIADriverStatus{State: nvidiav1alpha1.Ready},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(driver).WithStatusSubresource(driver).Build()
	key := types.NamespacedName{Name: driver.Name}
	newReconciler := func(reader client.Client) *NVIDIADriverReconciler {
		return &NVIDIADriverReconciler{
			Client:                reader,
			Scheme:                scheme,
			stateManager:          &fakeStateManager{results: state.Results{Status: state.SyncStateReady}},
			nodeSelectorValidator: &FakeNodeSelectorValidator{},
		}
	}

	// Keep the CR as a cache would hold it, then move the server past it to NotReady.
	stale := &nvidiav1alpha1.NVIDIADriver{}
	require.NoError(t, k8sClient.Get(context.Background(), key, stale))
	require.Equal(t, nvidiav1alpha1.Ready, stale.Status.State)
	current := stale.DeepCopy()
	current.Status.State = nvidiav1alpha1.NotReady
	require.NoError(t, k8sClient.Status().Update(context.Background(), current))
	require.NotEqual(t, stale.ResourceVersion, current.ResourceVersion)

	staleClient := interceptor.NewClient(k8sClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cr, ok := obj.(*nvidiav1alpha1.NVIDIADriver); ok {
				stale.DeepCopyInto(cr)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	result, err := newReconciler(staleClient).Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)

	updated := &nvidiav1alpha1.NVIDIADriver{}
	require.NoError(t, k8sClient.Get(context.Background(), key, updated))
	require.Equal(t, nvidiav1alpha1.NotReady, updated.Status.State)
	require.False(t, meta.IsStatusConditionTrue(updated.Status.Conditions, conditions.Ready))

	_, err = newReconciler(k8sClient).Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(context.Background(), key, updated))
	require.Equal(t, nvidiav1alpha1.Ready, updated.Status.State)
	require.True(t, meta.IsStatusConditionTrue(updated.Status.Conditions, conditions.Ready))
}

func TestReconcilePersistsStateAndAssignedNodeCount(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	for name, tc := range map[string]struct {
		syncResults   state.Results
		secretEnv     string
		initialCount  *int32
		numNodes      int
		expectedState nvidiav1alpha1.State
		expectedCount int32
		wantReady     bool
		wantReason    string
	}{
		"ready": {
			syncResults:   state.Results{Status: state.SyncStateReady},
			initialCount:  new(int32(1)),
			numNodes:      2,
			expectedState: nvidiav1alpha1.Ready,
			expectedCount: 2,
			wantReady:     true,
			wantReason:    conditions.Reconciled,
		},
		"notReady waiting on pods": {
			syncResults:   state.Results{Status: state.SyncStateNotReady},
			initialCount:  new(int32(1)),
			numNodes:      2,
			expectedState: nvidiav1alpha1.NotReady,
			expectedCount: 2,
			wantReason:    conditions.DriverNotReady,
		},
		"notReady with state error": {
			syncResults: state.Results{
				Status: state.SyncStateNotReady,
				StatesStatus: []state.Result{
					{StateName: "state-driver", Status: state.SyncStateNotReady, ErrInfo: errors.New("sync boom")},
				},
			},
			initialCount:  new(int32(1)),
			numNodes:      2,
			expectedState: nvidiav1alpha1.NotReady,
			expectedCount: 2,
			wantReason:    conditions.ReconcileFailed,
		},
		"missing secret sets NotReady": {
			syncResults:   state.Results{Status: state.SyncStateReady},
			secretEnv:     "missing-secret",
			initialCount:  new(int32(1)),
			numNodes:      2,
			expectedState: nvidiav1alpha1.NotReady,
			expectedCount: 2,
			wantReason:    conditions.ReconcileFailed,
		},
		"zero nodes": {
			syncResults:   state.Results{Status: state.SyncStateReady},
			initialCount:  nil,
			numNodes:      0,
			expectedState: nvidiav1alpha1.Ready,
			expectedCount: 0,
			wantReady:     true,
			wantReason:    conditions.Reconciled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The persisted state is Ready and the count is stale, so the status
			// write must change the count even when the state is unchanged.
			driver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "test-driver"},
				Spec: nvidiav1alpha1.NVIDIADriverSpec{
					NodeSelector: map[string]string{"pool": "h100"},
					SecretEnv:    tc.secretEnv,
				},
				Status: nvidiav1alpha1.NVIDIADriverStatus{State: nvidiav1alpha1.Ready, AssignedNodeCount: tc.initialCount},
			}
			ownedLabels := map[string]string{
				consts.GPUPresentLabel:        "true",
				consts.NVIDIADriverOwnerLabel: driver.Name,
				"pool":                        "h100",
			}
			objs := []client.Object{driver}
			for i := range tc.numNodes {
				objs = append(objs, nodeWithLabels(fmt.Sprintf("gpu-node-%d", i+1), ownedLabels))
			}
			var statusWrites int
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithStatusSubresource(driver).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						statusWrites++
						return c.SubResource(subResourceName).Update(ctx, obj, opts...)
					},
				}).
				Build()
			reconciler := &NVIDIADriverReconciler{
				Client:                k8sClient,
				Scheme:                scheme,
				Namespace:             "gpu-operator",
				stateManager:          &fakeStateManager{results: tc.syncResults},
				nodeSelectorValidator: &FakeNodeSelectorValidator{},
			}

			_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: driver.Name},
			})
			require.NoError(t, err)
			require.Equal(t, 1, statusWrites, "expected exactly one status write per reconcile")

			updated := &nvidiav1alpha1.NVIDIADriver{}
			require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: driver.Name}, updated))
			require.Equal(t, tc.expectedState, updated.Status.State)
			require.Equal(t, new(tc.expectedCount), updated.Status.AssignedNodeCount)
			if tc.wantReady {
				readyCond := meta.FindStatusCondition(updated.Status.Conditions, conditions.Ready)
				require.NotNil(t, readyCond)
				require.Equal(t, metav1.ConditionTrue, readyCond.Status)
				require.Equal(t, tc.wantReason, readyCond.Reason)
				require.True(t, meta.IsStatusConditionFalse(updated.Status.Conditions, conditions.Error))
			} else {
				errorCond := meta.FindStatusCondition(updated.Status.Conditions, conditions.Error)
				require.NotNil(t, errorCond)
				require.Equal(t, metav1.ConditionTrue, errorCond.Status)
				require.Equal(t, tc.wantReason, errorCond.Reason)
				require.True(t, meta.IsStatusConditionFalse(updated.Status.Conditions, conditions.Ready))
			}
		})
	}
}

// The count is computed before the early returns so they persist it. A failed
// node list leaves the persisted status untouched: state, count and conditions.
func TestReconcileEarlyReturnPersistsAssignedNodeCount(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	const persistedCount int32 = 5

	for name, tc := range map[string]struct {
		initialCount       *int32
		failNodeList       bool
		wantErr            bool
		wantState          nvidiav1alpha1.State
		wantCount          *int32
		wantErrorCondition bool
	}{
		"useNvidiaDriverCRD disabled":     {initialCount: new(persistedCount), wantState: nvidiav1alpha1.Disabled, wantCount: new(int32(2)), wantErrorCondition: true},
		"node list error preserves count": {initialCount: new(persistedCount), failNodeList: true, wantErr: true, wantState: nvidiav1alpha1.Ready, wantCount: new(persistedCount)},
		"node list error preserves nil":   {initialCount: nil, failNodeList: true, wantErr: true, wantState: nvidiav1alpha1.Ready, wantCount: nil},
	} {
		t.Run(name, func(t *testing.T) {
			driver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "test-driver"},
				Status:     nvidiav1alpha1.NVIDIADriverStatus{State: nvidiav1alpha1.Ready, AssignedNodeCount: tc.initialCount},
			}
			clusterPolicy := &gpuv1.ClusterPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster-policy"},
				Spec:       gpuv1.ClusterPolicySpec{Driver: gpuv1.DriverSpec{UseNvidiaDriverCRD: new(false)}},
			}
			ownedLabels := map[string]string{
				consts.GPUPresentLabel:        "true",
				consts.NVIDIADriverOwnerLabel: driver.Name,
			}
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(clusterPolicy, driver, nodeWithLabels("gpu-node-1", ownedLabels), nodeWithLabels("gpu-node-2", ownedLabels)).
				WithStatusSubresource(driver).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*corev1.NodeList); ok && tc.failNodeList {
							return errors.New("list failed")
						}
						return c.List(ctx, list, opts...)
					},
				}).
				Build()
			reconciler := &NVIDIADriverReconciler{
				Client:                k8sClient,
				Scheme:                scheme,
				stateManager:          &fakeStateManager{results: state.Results{Status: state.SyncStateReady}},
				nodeSelectorValidator: &FakeNodeSelectorValidator{},
			}

			_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: driver.Name},
			})
			if tc.wantErr {
				require.ErrorContains(t, err, driver.Name)
			} else {
				require.NoError(t, err)
			}

			updated := &nvidiav1alpha1.NVIDIADriver{}
			require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: driver.Name}, updated))
			require.Equal(t, tc.wantState, updated.Status.State)
			require.Equal(t, tc.wantCount, updated.Status.AssignedNodeCount)
			require.Equal(t, tc.wantErrorCondition, meta.IsStatusConditionTrue(updated.Status.Conditions, conditions.Error))
		})
	}
}

func TestReconcileStatusUpdateErrorHandling(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	conflictErr := apierrors.NewConflict(nvidiav1alpha1.SchemeGroupVersion.WithResource("nvidiadrivers").GroupResource(), "test-driver", errors.New("conflict"))
	for name, tc := range map[string]struct {
		failConfigList bool
		statusErr      error
		wantErr        string
	}{
		"non-conflict status error is returned when reconcile succeeds": {
			statusErr: errors.New("status update boom"),
			wantErr:   "status update boom",
		},
		"original reconcile error is preserved when status update also fails": {
			failConfigList: true,
			statusErr:      errors.New("status update boom"),
			wantErr:        "clusterpolicy list failed",
		},
		"original reconcile error is preserved when status update conflicts": {
			failConfigList: true,
			statusErr:      conflictErr,
			wantErr:        "clusterpolicy list failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			driver := &nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "test-driver"}}
			var statusUpdates int
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(driver).
				WithStatusSubresource(driver).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if tc.failConfigList {
							if _, ok := list.(*gpuv1.ClusterPolicyList); ok {
								return errors.New("clusterpolicy list failed")
							}
						}
						return c.List(ctx, list, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						statusUpdates++
						return tc.statusErr
					},
				}).
				Build()
			reconciler := &NVIDIADriverReconciler{
				Client:                k8sClient,
				Scheme:                scheme,
				stateManager:          &fakeStateManager{results: state.Results{Status: state.SyncStateReady}},
				nodeSelectorValidator: &FakeNodeSelectorValidator{},
			}

			res, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: driver.Name}})
			require.ErrorContains(t, err, tc.wantErr)
			require.Zero(t, res.RequeueAfter)
			require.Equal(t, 1, statusUpdates)
		})
	}
}

func TestReconcileSkipsStatusUpdateOnEarlyExit(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	now := metav1.Now()
	for name, tc := range map[string]struct {
		driver  *nvidiav1alpha1.NVIDIADriver
		getErr  error
		wantErr string
	}{
		"not found": {},
		"get error": {getErr: errors.New("apiserver unavailable"), wantErr: "apiserver unavailable"},
		"deleting": {
			driver: &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-driver",
					DeletionTimestamp: &now,
					Finalizers:        []string{"test-finalizer"},
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			statusUpdates := 0
			builder := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.getErr != nil {
						return tc.getErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					statusUpdates++
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
			})
			if tc.driver != nil {
				builder = builder.WithObjects(tc.driver).WithStatusSubresource(tc.driver)
			}
			reconciler := &NVIDIADriverReconciler{Client: builder.Build(), Scheme: scheme}

			res, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-driver"}})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, ctrl.Result{}, res)
			}
			require.Zero(t, statusUpdates)
		})
	}
}

func TestEnqueueAllNVIDIADrivers(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "driver-a", Namespace: "default"}},
		&nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "driver-b", Namespace: "default"}},
	).Build()

	reconciler := &NVIDIADriverReconciler{Client: client}
	requests := reconciler.enqueueAllNVIDIADrivers(context.Background())

	require.Len(t, requests, 2)
	got := []string{
		requests[0].String(),
		requests[1].String(),
	}
	sort.Strings(got)
	require.Equal(t, []string{"default/driver-a", "default/driver-b"}, got)
}

func TestEnqueueAllNVIDIADriversListError(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	errClient := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				return errors.New("list failed")
			},
		}).Build()
	reconciler := &NVIDIADriverReconciler{Client: errClient}
	require.Empty(t, reconciler.enqueueAllNVIDIADrivers(t.Context()))
}

func TestEnqueueNVIDIADriverReconcilersIncludesDeletedDriver(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &NVIDIADriverReconciler{Client: client}
	requests := reconciler.enqueueNVIDIADriverReconcilers(context.Background(), &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: "deleted-driver", Namespace: "default"},
	})

	require.Len(t, requests, 1)
	require.Equal(t, "default/deleted-driver", requests[0].String())
}

func TestEnqueueNVIDIADriverReconcilersDedupesEventDriver(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))

	driver := &nvidiav1alpha1.NVIDIADriver{ObjectMeta: metav1.ObjectMeta{Name: "driver-a", Namespace: "default"}}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(driver).Build()
	reconciler := &NVIDIADriverReconciler{Client: client}
	requests := reconciler.enqueueNVIDIADriverReconcilers(context.Background(), driver)

	require.Len(t, requests, 1)
	require.Equal(t, "default/driver-a", requests[0].String())
}

func TestNVIDIADriverNodeUpdateRequiresReconcile(t *testing.T) {
	const selectorLabel = "example.com/pool"
	base := map[string]string{consts.GPUPresentLabel: "true", consts.NVIDIADriverOwnerLabel: "default"}

	tests := map[string]struct {
		oldLabels      map[string]string
		newLabels      map[string]string
		deletingDriver bool
		listError      bool
		wantReconcile  bool
		wantList       bool
	}{
		"unrelated label changed": {
			oldLabels:     mergeLabels(base, map[string]string{"example.com/heartbeat": "1"}),
			newLabels:     mergeLabels(base, map[string]string{"example.com/heartbeat": "2"}),
			wantReconcile: false,
			wantList:      true,
		},
		"labels unchanged": {
			oldLabels:     base,
			newLabels:     mergeLabels(base),
			wantReconcile: false,
			wantList:      false,
		},
		"non-GPU node label changed": {
			oldLabels:     map[string]string{selectorLabel: "a"},
			newLabels:     map[string]string{selectorLabel: "b"},
			wantReconcile: false,
			wantList:      false,
		},
		// Ignored until the node labeling controller adds gpu.present, which then triggers.
		"PCI-only node label changed": {
			oldLabels:     map[string]string{"feature.node.kubernetes.io/pci-10de.present": "true", selectorLabel: "a"},
			newLabels:     map[string]string{"feature.node.kubernetes.io/pci-10de.present": "true", selectorLabel: "b"},
			wantReconcile: false,
			wantList:      false,
		},
		"GPU label removed": {
			oldLabels:     base,
			newLabels:     map[string]string{consts.NVIDIADriverOwnerLabel: "default"},
			wantReconcile: true,
			wantList:      false,
		},
		"owner label changed": {
			oldLabels:     base,
			newLabels:     mergeLabels(base, map[string]string{consts.NVIDIADriverOwnerLabel: "pool-driver"}),
			wantReconcile: true,
			wantList:      false,
		},
		"gpu.present label changed": {
			oldLabels:     mergeLabels(base, map[string]string{consts.GPUPresentLabel: "true"}),
			newLabels:     mergeLabels(base, map[string]string{consts.GPUPresentLabel: "false"}),
			wantReconcile: true,
			wantList:      false,
		},
		"driver deploy label changed": {
			oldLabels:     mergeLabels(base, map[string]string{driverDeployLabelKey: "true"}),
			newLabels:     mergeLabels(base, map[string]string{driverDeployLabelKey: "false"}),
			wantReconcile: true,
			wantList:      false,
		},
		"vGPU manager deploy label changed": {
			oldLabels:     mergeLabels(base, map[string]string{vgpuManagerDeployLabelKey: "true"}),
			newLabels:     mergeLabels(base, map[string]string{vgpuManagerDeployLabelKey: "false"}),
			wantReconcile: true,
			wantList:      false,
		},
		"NFD OS version label changed": {
			oldLabels:     mergeLabels(base, map[string]string{nfdOSVersionIDLabelKey: "22.04"}),
			newLabels:     mergeLabels(base, map[string]string{nfdOSVersionIDLabelKey: "24.04"}),
			wantReconcile: true,
			wantList:      false,
		},
		"NFD OS major version label changed": {
			oldLabels:     mergeLabels(base, map[string]string{"feature.node.kubernetes.io/system-os_release.VERSION_ID.major": "9"}),
			newLabels:     mergeLabels(base, map[string]string{"feature.node.kubernetes.io/system-os_release.VERSION_ID.major": "10"}),
			wantReconcile: true,
			wantList:      false,
		},
		"NFD kernel label changed": {
			oldLabels:     mergeLabels(base, map[string]string{nfdKernelLabelKey: "6.8.0-1"}),
			newLabels:     mergeLabels(base, map[string]string{nfdKernelLabelKey: "6.8.0-2"}),
			wantReconcile: true,
			wantList:      false,
		},
		"NFD OS label added with an empty value": {
			oldLabels:     base,
			newLabels:     mergeLabels(base, map[string]string{nfdOSReleaseIDLabelKey: ""}),
			wantReconcile: true,
			wantList:      false,
		},
		"selector label of a driver that does not own the node added": {
			oldLabels:     base,
			newLabels:     mergeLabels(base, map[string]string{selectorLabel: "a"}),
			wantReconcile: true,
			wantList:      true,
		},
		"selector label removed": {
			oldLabels:     mergeLabels(base, map[string]string{selectorLabel: "a"}),
			newLabels:     base,
			wantReconcile: true,
			wantList:      true,
		},
		"selector label value changed": {
			oldLabels:     mergeLabels(base, map[string]string{selectorLabel: "a"}),
			newLabels:     mergeLabels(base, map[string]string{selectorLabel: "b"}),
			wantReconcile: true,
			wantList:      true,
		},
		"selector label of a deleting driver added": {
			oldLabels:      base,
			newLabels:      mergeLabels(base, map[string]string{selectorLabel: "a"}),
			deletingDriver: true,
			wantReconcile:  true,
			wantList:       true,
		},
		"list failure passes the update on": {
			oldLabels:     mergeLabels(base, map[string]string{"example.com/heartbeat": "1"}),
			newLabels:     mergeLabels(base, map[string]string{"example.com/heartbeat": "2"}),
			listError:     true,
			wantReconcile: true,
			wantList:      true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
			defaultDriver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       nvidiav1alpha1.NVIDIADriverSpec{Default: true},
			}
			poolDriver := &nvidiav1alpha1.NVIDIADriver{
				ObjectMeta: metav1.ObjectMeta{Name: "pool-driver"},
				Spec:       nvidiav1alpha1.NVIDIADriverSpec{NodeSelector: map[string]string{selectorLabel: "a"}},
			}
			if tc.deletingDriver {
				now := metav1.Now()
				poolDriver.DeletionTimestamp = &now
				poolDriver.Finalizers = []string{"test-finalizer"}
			}
			listCalls := 0
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(defaultDriver, poolDriver).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						listCalls++
						if tc.listError {
							return errors.New("list failed")
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
			r := &NVIDIADriverReconciler{Client: fakeClient}
			oldNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: tc.oldLabels}}
			newNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: tc.newLabels}}

			require.Equal(t, tc.wantReconcile, r.nodeUpdateRequiresReconcile(context.Background(), oldNode, newNode))
			require.Equal(t, tc.wantList, listCalls > 0)
		})
	}
}
