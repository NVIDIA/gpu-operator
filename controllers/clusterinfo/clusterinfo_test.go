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

package clusterinfo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/NVIDIA/gpu-operator/internal/consts"
)

func TestGetRuntimeString(t *testing.T) {
	tests := []struct {
		description string
		runtimeVer  string
		expected    string
		expectError bool
	}{
		{
			description: "docker runtime",
			runtimeVer:  "docker://20.10.7",
			expected:    consts.Docker,
		},
		{
			description: "containerd runtime",
			runtimeVer:  "containerd://1.6.8",
			expected:    consts.Containerd,
		},
		{
			description: "cri-o runtime",
			runtimeVer:  "cri-o://1.24.1",
			expected:    consts.CRIO,
		},
		{
			description: "unrecognized runtime returns error",
			runtimeVer:  "unknown-runtime://1.0.0",
			expectError: true,
		},
		{
			description: "empty runtime version returns error",
			runtimeVer:  "",
			expectError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			node := corev1.Node{
				Status: corev1.NodeStatus{
					NodeInfo: corev1.NodeSystemInfo{
						ContainerRuntimeVersion: tc.runtimeVer,
					},
				},
			}

			result, err := GetRuntimeString(node)

			if tc.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expected, result)
		})
	}
}

func TestGetContainerRuntimeOpenShiftDiscoveryFailure(t *testing.T) {
	nodeListRequested := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/config.openshift.io/v1/clusterversions/version":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{
				"apiVersion": "v1",
				"kind": "Status",
				"status": "Failure",
				"message": "simulated OpenShift discovery failure",
				"reason": "InternalError",
				"code": 500
			}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	config := &rest.Config{
		Host: server.URL,
	}
	reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			nodeListRequested = true
			return c.List(ctx, list, opts...)
		},
	}).Build()

	runtime, err := getContainerRuntime(context.Background(), config, reader)

	require.Error(t, err)
	require.Contains(t, err.Error(), "simulated OpenShift discovery failure")
	require.Empty(t, runtime)
	require.False(t, nodeListRequested,
		"node listing should not happen when OpenShift discovery fails")
}

func newNode(name string, gpu bool, runtimeVer string) *corev1.Node {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{ContainerRuntimeVersion: runtimeVer},
		},
	}
	if gpu {
		node.Labels = map[string]string{consts.GPUPresentLabel: "true"}
	}
	return node
}

func TestGetContainerRuntimeListsNodesWithClient(t *testing.T) {
	tests := []struct {
		description string
		nodes       []client.Object
		expected    string
	}{
		{
			description: "containerd on one GPU node",
			nodes: []client.Object{
				newNode("gpu-crio", true, "cri-o://1.24.1"),
				newNode("gpu-containerd", true, "containerd://1.6.8"),
			},
			expected: consts.Containerd,
		},
		{
			description: "nodes without a GPU are ignored",
			nodes: []client.Object{
				newNode("gpu-crio", true, "cri-o://1.24.1"),
				newNode("cpu-containerd", false, "containerd://1.6.8"),
			},
			expected: consts.CRIO,
		},
		{
			description: "no GPU nodes defaults to containerd",
			nodes: []client.Object{
				newNode("cpu-docker", false, "docker://20.10.7"),
			},
			expected: consts.Containerd,
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			apiServerNodeRequests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/v1/nodes") {
					apiServerNodeRequests++
				}
				// The ClusterVersion GET returns 404: the cluster is not OpenShift.
				http.NotFound(w, r)
			}))
			defer server.Close()

			reader := fake.NewClientBuilder().WithObjects(tc.nodes...).Build()

			runtime, err := getContainerRuntime(context.Background(), &rest.Config{Host: server.URL}, reader)
			require.NoError(t, err)
			require.Equal(t, tc.expected, runtime)
			require.Zero(t, apiServerNodeRequests, "nodes must be read with the client, not from the API server")
		})
	}
}

func TestGetContainerRuntimeIgnoresListOrder(t *testing.T) {
	// The ClusterVersion GET returns 404: the cluster is not OpenShift.
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	// No GPU node runs containerd, so the result depends on which node is last.
	nodes := []corev1.Node{
		*newNode("gpu-a-docker", true, "docker://20.10.7"),
		*newNode("gpu-b-crio", true, "cri-o://1.24.1"),
	}

	for _, reverse := range []bool{false, true} {
		reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
				items := slices.Clone(nodes)
				if reverse {
					slices.Reverse(items)
				}
				list.(*corev1.NodeList).Items = items
				return nil
			},
		}).Build()

		runtime, err := getContainerRuntime(context.Background(), &rest.Config{Host: server.URL}, reader)
		require.NoError(t, err)
		require.Equal(t, consts.CRIO, runtime, "reverse=%t", reverse)
	}
}
