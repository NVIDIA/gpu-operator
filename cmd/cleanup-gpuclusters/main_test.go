/*
Copyright (c), NVIDIA CORPORATION.  All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

func TestDeleteGPUClusterLeavesStaticIMEXConfiguration(t *testing.T) {
	for name, deleting := range map[string]bool{
		"static configuration present":        false,
		"static configuration still deleting": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			scheme := runtime.NewScheme()
			require.NoError(t, nvidiav1alpha1.AddToScheme(scheme))
			gpuCluster := &nvidiav1alpha1.GPUCluster{ObjectMeta: metav1.ObjectMeta{Name: "gpucluster"}}
			staticIMEX := &unstructured.Unstructured{}
			staticIMEX.SetAPIVersion("resource.nvidia.com/v1beta1")
			staticIMEX.SetKind("ComputeDomainDaemonSet")
			staticIMEX.SetName("default")
			staticIMEX.SetFinalizers([]string{"resource.nvidia.com/computeDomainDaemonSet"})
			if deleting {
				now := metav1.Now()
				staticIMEX.SetDeletionTimestamp(&now)
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gpuCluster, staticIMEX).Build()

			require.NoError(t, deleteGPUCluster(t.Context(), kubeClient, gpuCluster.Name))
			err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(gpuCluster), &nvidiav1alpha1.GPUCluster{})
			require.True(t, apierrors.IsNotFound(err), "expected GPUCluster to be deleted, got %v", err)

			remaining := &unstructured.Unstructured{}
			remaining.SetGroupVersionKind(staticIMEX.GroupVersionKind())
			require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(staticIMEX), remaining))
			require.Equal(t, staticIMEX.GetFinalizers(), remaining.GetFinalizers())
			require.Equal(t, deleting, !remaining.GetDeletionTimestamp().IsZero())
		})
	}
}
