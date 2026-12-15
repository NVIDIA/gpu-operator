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

package diagnostics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/printers"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

const testNamespace = "gpu-operator"

var (
	clusterPolicyGVK  = schema.GroupVersionKind{Group: "nvidia.com", Version: "v1", Kind: "ClusterPolicy"}
	nvidiaDriverGVK   = schema.GroupVersionKind{Group: "nvidia.com", Version: "v1alpha1", Kind: "NVIDIADriver"}
	clusterVersionGVK = schema.GroupVersionKind{Group: "config.openshift.io", Version: "v1", Kind: "ClusterVersion"}
)

func newPod(name string, labels map[string]string, containers ...string) *corev1.Pod {
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: labels},
		Spec:       corev1.PodSpec{NodeName: "node-1"},
	}
	for _, c := range containers {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: c, Image: c + ":v1"})
	}
	return pod
}

func restartedStatus(name string) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Name:                 name,
		RestartCount:         1,
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
	}
}

func newClusterPolicy() *unstructured.Unstructured {
	cp := &unstructured.Unstructured{}
	cp.SetGroupVersionKind(clusterPolicyGVK)
	cp.SetName("cluster-policy")
	cp.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "helm"}})
	return cp
}

// newTestGatherer returns a gatherer backed by fake clients. Only the resource
// types of the given objects, plus the NVIDIA CRDs, are served by the "cluster".
func newTestGatherer(t *testing.T, exec podExecer, objects ...runtime.Object) *gatherer {
	t.Helper()

	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(clusterPolicyGVK, meta.RESTScopeRoot)
	mapper.Add(nvidiaDriverGVK, meta.RESTScopeRoot)
	mapper.Add(clusterVersionGVK, meta.RESTScopeRoot)
	for _, gvk := range []schema.GroupVersionKind{
		corev1.SchemeGroupVersion.WithKind("Pod"),
		appsv1.SchemeGroupVersion.WithKind("DaemonSet"),
		{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"},
	} {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Node"), meta.RESTScopeRoot)

	var typed, all []runtime.Object
	for _, obj := range objects {
		all = append(all, obj)
		if _, isUnstructured := obj.(*unstructured.Unstructured); !isUnstructured {
			typed = append(typed, obj)
		}
	}
	listKinds := map[schema.GroupVersionResource]string{
		{Group: "nvidia.com", Version: "v1", Resource: "clusterpolicies"}:          "ClusterPolicyList",
		{Group: "nvidia.com", Version: "v1alpha1", Resource: "nvidiadrivers"}:      "NVIDIADriverList",
		{Group: "config.openshift.io", Version: "v1", Resource: "clusterversions"}: "ClusterVersionList",
	}

	logger := log.New()
	logger.SetOutput(io.Discard)
	if exec == nil {
		exec = func(_ context.Context, _ *corev1.Pod, _ string, command []string, stdout, _ io.Writer) error {
			_, err := io.WriteString(stdout, "output of "+command[0]+"\n")
			return err
		}
	}
	return &gatherer{
		log:         logger,
		artifactDir: t.TempDir(),
		execOutput:  io.Discard,
		kube:        kubefake.NewClientset(typed...),
		dynamic:     dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, listKinds, all...),
		mapper:      mapper,
		getTable: func(_ context.Context, gvr schema.GroupVersionResource, _, _ string) (*metav1.Table, error) {
			return &metav1.Table{
				ColumnDefinitions: []metav1.TableColumnDefinition{{Name: "Name", Type: "string"}},
				Rows:              []metav1.TableRow{{Cells: []any{gvr.Resource + "-row"}}},
			}, nil
		},
		exec: exec,
	}
}

func readArtifact(t *testing.T, g *gatherer, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(g.artifactDir, name))
	require.NoError(t, err)
	return string(data)
}

func TestGather(t *testing.T) {
	gpuNode := &corev1.Node{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
		ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{
			"feature.node.kubernetes.io/pci-10de.present": "true",
			"nvidia.com/gpu.present":                      "true",
		}},
	}
	driverDaemonSet := &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Name: "nvidia-driver-daemonset", Namespace: testNamespace, Labels: map[string]string{"app": "nvidia-driver-daemonset"}},
	}
	driverPod := newPod("nvidia-driver-daemonset-abcde", map[string]string{"app.kubernetes.io/component": "nvidia-driver"}, "nvidia-driver-ctr")
	driverPod.Spec.InitContainers = []corev1.Container{{Name: "k8s-driver-manager"}}
	// Only the driver container has restarted, so only it has previous logs.
	driverPod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "k8s-driver-manager"}}
	driverPod.Status.ContainerStatuses = []corev1.ContainerStatus{restartedStatus("nvidia-driver-ctr")}
	operatorPod := newPod("gpu-operator-12345", map[string]string{"app": "gpu-operator"}, "gpu-operator")
	operatorPod.Status.ContainerStatuses = []corev1.ContainerStatus{restartedStatus("gpu-operator")}

	g := newTestGatherer(t, nil,
		newClusterPolicy(),
		gpuNode,
		driverDaemonSet,
		operatorPod,
		driverPod,
		newPod("unrelated", map[string]string{"app": "nfd-worker"}, "worker"),
	)
	// Serve distinguishable current and previous logs, so that the assertions
	// below prove which logs ended up in which file.
	g.kube.(*kubefake.Clientset).PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "log" {
			return false, nil, nil
		}
		logs := "current logs\n"
		if action.(k8stesting.GenericAction).GetValue().(*corev1.PodLogOptions).Previous {
			logs = "previous logs\n"
		}
		return true, &runtime.Unknown{Raw: []byte(logs)}, nil
	})
	require.NoError(t, g.gather(context.Background()))

	clusterPolicy := readArtifact(t, g, "cluster_policy.yaml")
	require.Contains(t, clusterPolicy, "kind: ClusterPolicy")
	require.NotContains(t, clusterPolicy, "kind: List")
	require.NotContains(t, clusterPolicy, "managedFields")
	require.NoFileExists(t, filepath.Join(g.artifactDir, "cluster_policy.missing"))

	// Resource types that have no objects, or are not served at all, produce no file.
	for _, name := range []string{"nvidiadrivers.yaml", "gpu_cluster.yaml", "openshift_version.yaml", "all_machines.list"} {
		require.NoFileExists(t, filepath.Join(g.artifactDir, name))
	}

	require.Equal(t,
		"node-1\n- feature.node.kubernetes.io/pci-10de.present=true\n- nvidia.com/gpu.present=true\n\n",
		readArtifact(t, g, "gpu_nodes.labels"))
	require.Contains(t, readArtifact(t, g, "gpu_nodes.status"), "nodes-row")
	require.Contains(t, readArtifact(t, g, "gpu_nodes.descr"), "node-1")

	require.Contains(t, readArtifact(t, g, "gpu_operator_pod.yaml"), "kind: List")
	require.Equal(t, "current logs\n", readArtifact(t, g, "gpu_operator_pod_gpu-operator-12345.log"))
	require.Equal(t, "previous logs\n", readArtifact(t, g, "gpu_operator_pod_gpu-operator-12345.previous.log"))

	require.Contains(t, readArtifact(t, g, "gpu_operand_pod_images.txt"), "unrelated:\tworker:v1\n")
	operandLog := readArtifact(t, g, "gpu_operand_pod_nvidia-driver-daemonset-abcde.log")
	require.Equal(t,
		"[pod/nvidia-driver-daemonset-abcde/k8s-driver-manager] current logs\n"+
			"[pod/nvidia-driver-daemonset-abcde/nvidia-driver-ctr] current logs\n",
		operandLog)
	require.Equal(t,
		"[pod/nvidia-driver-daemonset-abcde/nvidia-driver-ctr] previous logs\n",
		readArtifact(t, g, "gpu_operand_pod_nvidia-driver-daemonset-abcde.previous.log"))
	require.Contains(t, readArtifact(t, g, "gpu_operand_pod_nvidia-driver-daemonset-abcde.descr"), "nvidia-driver-ctr")
	// Neither non-NVIDIA pods nor the operator pods are gathered as operands.
	require.NoFileExists(t, filepath.Join(g.artifactDir, "gpu_operand_pod_unrelated.log"))
	require.NoFileExists(t, filepath.Join(g.artifactDir, "gpu_operand_pod_gpu-operator-12345.log"))

	require.Contains(t, readArtifact(t, g, "gpu_operand_ds_nvidia-driver-daemonset.descr"), "nvidia-driver-daemonset")

	require.Equal(t, "output of cat\n", readArtifact(t, g, "nvidia-bug-report_node-1.log.gz"))
	deviceUsage := readArtifact(t, g, "gpu_device_usage_node-1.log")
	require.Contains(t, deviceUsage, "# nvidia-smi output from node-1\noutput of nvidia-smi\n")
	require.Contains(t, deviceUsage, "# fuser -v /run/nvidia/driver/dev/nvidia* output from node-1\noutput of nsenter\n")
}

// Previous logs are requested only for containers that have restarted, as the
// API server rejects the request for any other container.
func TestGatherSkipsPreviousLogsWithoutRestart(t *testing.T) {
	g := newTestGatherer(t, nil,
		newPod("gpu-operator-12345", map[string]string{"app": "gpu-operator"}, "gpu-operator"),
		newPod("nvidia-driver-daemonset-abcde", map[string]string{"app.kubernetes.io/component": "nvidia-driver"}, "nvidia-driver-ctr"),
	)
	g.kube.(*kubefake.Clientset).PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "log" && action.(k8stesting.GenericAction).GetValue().(*corev1.PodLogOptions).Previous {
			t.Errorf("unexpected request for previous logs: %v", action)
		}
		return false, nil, nil
	})
	require.NoError(t, g.gather(context.Background()))

	require.FileExists(t, filepath.Join(g.artifactDir, "gpu_operator_pod_gpu-operator-12345.log"))
	require.NoFileExists(t, filepath.Join(g.artifactDir, "gpu_operator_pod_gpu-operator-12345.previous.log"))
	require.FileExists(t, filepath.Join(g.artifactDir, "gpu_operand_pod_nvidia-driver-daemonset-abcde.log"))
	require.NoFileExists(t, filepath.Join(g.artifactDir, "gpu_operand_pod_nvidia-driver-daemonset-abcde.previous.log"))
}

func TestFilterRestartedContainers(t *testing.T) {
	testCases := map[string]struct {
		status     corev1.PodStatus
		containers []string
		expected   []string
	}{
		"no statuses": {
			containers: []string{"main"},
		},
		"running without restart": {
			status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "main"}}},
			containers: []string{"main"},
		},
		"restarted containers of every kind": {
			status: corev1.PodStatus{
				InitContainerStatuses:      []corev1.ContainerStatus{restartedStatus("init")},
				ContainerStatuses:          []corev1.ContainerStatus{restartedStatus("main"), {Name: "sidecar"}},
				EphemeralContainerStatuses: []corev1.ContainerStatus{restartedStatus("debug")},
			},
			containers: []string{"init", "main", "sidecar", "debug"},
			expected:   []string{"init", "main", "debug"},
		},
		"only requested containers": {
			status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{restartedStatus("main"), restartedStatus("sidecar")}},
			containers: []string{"sidecar"},
			expected:   []string{"sidecar"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.expected, filterRestartedContainers(&corev1.Pod{Status: tc.status}, tc.containers))
		})
	}
}

func TestGatherWithoutOperatorPod(t *testing.T) {
	g := newTestGatherer(t, nil, newClusterPolicy())
	require.ErrorContains(t, g.gather(context.Background()), "could not find the GPU Operator Pod")
}

func TestGatherMarksMissingClusterPolicy(t *testing.T) {
	g := newTestGatherer(t, nil, newPod("gpu-operator-12345", map[string]string{"app": "gpu-operator"}, "gpu-operator"))
	require.NoError(t, g.gather(context.Background()))
	require.FileExists(t, filepath.Join(g.artifactDir, "cluster_policy.missing"))
	require.NoFileExists(t, filepath.Join(g.artifactDir, "cluster_policy.yaml"))
}

func TestGatherBugReport(t *testing.T) {
	testCases := map[string]struct {
		failCommand string
		expectFile  bool
	}{
		"bug report is saved":                         {expectFile: true},
		"generation failure saves nothing":            {failCommand: "bash"},
		"download failure leaves no truncated report": {failCommand: "cat"},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			exec := func(_ context.Context, _ *corev1.Pod, _ string, command []string, stdout, _ io.Writer) error {
				_, _ = io.WriteString(stdout, "partial")
				if command[0] == tc.failCommand {
					return errors.New("exec failed")
				}
				return nil
			}
			g := newTestGatherer(t, exec)
			g.gatherBugReport(context.Background(), newPod("driver", nil, "nvidia-driver-ctr"))

			reportPath := filepath.Join(g.artifactDir, "nvidia-bug-report_node-1.log.gz")
			if tc.expectFile {
				require.FileExists(t, reportPath)
			} else {
				require.NoFileExists(t, reportPath)
			}
		})
	}
}

func TestCollectOptionalYAMLWrapsMultipleObjectsInList(t *testing.T) {
	second := newClusterPolicy()
	second.SetName("another-policy")
	g := newTestGatherer(t, nil, newClusterPolicy(), second)

	found, err := g.collectOptionalYAML(context.Background(), clusterPolicyResource, metav1.ListOptions{}, "out.yaml", true)
	require.NoError(t, err)
	require.True(t, found)
	out := readArtifact(t, g, "out.yaml")
	require.Contains(t, out, "kind: List")
	require.Equal(t, 2, strings.Count(out, "kind: ClusterPolicy"))
}

// Gathering again into the same directory must not leave the inventory of a
// previous run behind once the resources are gone.
func TestGatherReplacesInventoriesThatBecameEmpty(t *testing.T) {
	ctx := context.Background()
	daemonSet := &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Name: "nvidia-driver-daemonset", Namespace: testNamespace, Labels: map[string]string{"app": "nvidia-driver-daemonset"}},
	}
	lease := &coordinationv1.Lease{
		TypeMeta:   metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"},
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-operator-leader", Namespace: testNamespace},
	}
	operatorPod := newPod("gpu-operator-12345", map[string]string{"app": "gpu-operator"}, "gpu-operator")
	g := newTestGatherer(t, nil, daemonSet, lease, operatorPod)

	require.NoError(t, g.gather(ctx))
	require.Contains(t, readArtifact(t, g, "gpu_operand_ds.yaml"), "nvidia-driver-daemonset")
	require.Contains(t, readArtifact(t, g, "gpu_operator_namespace_leases.yaml"), "gpu-operator-leader")

	daemonSets := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	leases := schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}
	require.NoError(t, g.dynamic.Resource(daemonSets).Namespace(testNamespace).Delete(ctx, daemonSet.Name, metav1.DeleteOptions{}))
	require.NoError(t, g.dynamic.Resource(leases).Namespace(testNamespace).Delete(ctx, lease.Name, metav1.DeleteOptions{}))
	require.NoError(t, g.kube.AppsV1().DaemonSets(testNamespace).Delete(ctx, daemonSet.Name, metav1.DeleteOptions{}))

	require.NoError(t, g.gather(ctx))
	for _, name := range []string{"gpu_operand_ds.yaml", "gpu_operator_namespace_leases.yaml"} {
		inventory := readArtifact(t, g, name)
		require.Contains(t, inventory, "kind: List")
		require.Contains(t, inventory, "items: []")
	}
}

// Detecting OpenShift must work with only "get" permission on clusterversions.
func TestGatherOpenShiftVersionDoesNotList(t *testing.T) {
	clusterVersion := &unstructured.Unstructured{}
	clusterVersion.SetGroupVersionKind(clusterVersionGVK)
	clusterVersion.SetName(clusterVersionName)

	g := newTestGatherer(t, nil, clusterVersion)
	g.dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "clusterversions",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "clusterversions"}, "", errors.New("list is not allowed"))
		})

	require.True(t, g.gatherOpenShiftVersion(context.Background()))
	openShiftVersion := readArtifact(t, g, "openshift_version.yaml")
	require.Contains(t, openShiftVersion, "kind: ClusterVersion")
	require.NotContains(t, openShiftVersion, "kind: List")
}

// An interrupted run must stop collecting and must not be reported as complete.
func TestGatherReportsInterruption(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var execs []string
	exec := func(ctx context.Context, pod *corev1.Pod, _ string, command []string, _, _ io.Writer) error {
		execs = append(execs, pod.Name+":"+command[0])
		// Simulate Ctrl-C while the first driver pod generates its bug report.
		cancel()
		return ctx.Err()
	}
	driverLabels := map[string]string{"app.kubernetes.io/component": "nvidia-driver"}
	g := newTestGatherer(t, exec,
		newPod("gpu-operator-12345", map[string]string{"app": "gpu-operator"}, "gpu-operator"),
		newPod("nvidia-driver-daemonset-aaaaa", driverLabels, "nvidia-driver-ctr"),
		newPod("nvidia-driver-daemonset-bbbbb", driverLabels, "nvidia-driver-ctr"),
	)

	require.ErrorIs(t, g.gather(ctx), context.Canceled)
	require.Equal(t, []string{"nvidia-driver-daemonset-aaaaa:bash"}, execs)
	// What was collected before the interruption is kept; nothing new is started.
	require.FileExists(t, filepath.Join(g.artifactDir, "gpu_operand_pods.yaml"))
	require.NoFileExists(t, filepath.Join(g.artifactDir, "gpu_device_usage_node-1.log"))
}

func TestGatherNodesKeepsDescriptionsCollectedBeforeInterruption(t *testing.T) {
	newGPUNode := func(name string) *corev1.Node {
		return &corev1.Node{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"nvidia.com/gpu.present": "true"}},
		}
	}

	testCases := map[string]struct {
		interruptAfterDescriptions int
		expectedDescriptions       int
	}{
		"interrupted after the first node keeps its description": {interruptAfterDescriptions: 1, expectedDescriptions: 1},
		"interrupted before any node writes nothing":             {interruptAfterDescriptions: 0, expectedDescriptions: 0},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			g := newTestGatherer(t, nil, newGPUNode("node-1"), newGPUNode("node-2"))

			if tc.interruptAfterDescriptions == 0 {
				cancel()
			}
			// The interruption arrives while the next node is being described;
			// that describe stays stuck so that it cannot complete regardless.
			release := make(chan struct{})
			defer close(release)
			described := 0
			g.kube.(*kubefake.Clientset).PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				if described == tc.interruptAfterDescriptions {
					cancel()
					<-release
				}
				described++
				return false, nil, nil
			})
			g.gatherNodes(ctx)

			descriptionPath := filepath.Join(g.artifactDir, "gpu_nodes.descr")
			if tc.expectedDescriptions == 0 {
				require.NoFileExists(t, descriptionPath)
				return
			}
			require.Equal(t, tc.expectedDescriptions, strings.Count(readArtifact(t, g, "gpu_nodes.descr"), "Name:"))
		})
	}
}

// The kubectl describers cannot be cancelled, so an interruption must not wait
// for a describe that is stuck on the API server.
func TestDescribeDoesNotOutliveInterruption(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newTestGatherer(t, nil, newPod("stuck", nil, "ctr"))

	release := make(chan struct{})
	defer close(release)
	g.kube.(*kubefake.Clientset).PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		cancel()
		<-release
		return false, nil, nil
	})

	returned := make(chan error, 1)
	go func() {
		_, err := g.describe(ctx, podResource, testNamespace, "stuck")
		returned <- err
	}()
	select {
	case err := <-returned:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("describe did not return after the context was cancelled")
	}
}

func TestHasNVIDIALabel(t *testing.T) {
	testCases := map[string]struct {
		labels   map[string]string
		expected bool
	}{
		"no labels":         {labels: nil, expected: false},
		"unrelated labels":  {labels: map[string]string{"app": "nfd-worker"}, expected: false},
		"nvidia in a key":   {labels: map[string]string{"nvidia.com/foo": "bar"}, expected: true},
		"gpu in a value":    {labels: map[string]string{"app": "gpu-feature-discovery"}, expected: true},
		"nvidia in a value": {labels: map[string]string{"app": "nvidia-driver-daemonset"}, expected: true},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.expected, hasNVIDIALabel(tc.labels))
		})
	}
}

func TestDefaultContainer(t *testing.T) {
	annotated := newPod("pod", nil, "first", "second")
	annotated.Annotations = map[string]string{defaultContainerAnnotation: "second"}

	testCases := map[string]struct {
		pod      *corev1.Pod
		expected string
	}{
		"first container by default":   {pod: newPod("pod", nil, "first", "second"), expected: "first"},
		"annotation selects container": {pod: annotated, expected: "second"},
		"no containers":                {pod: newPod("pod", nil), expected: ""},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.expected, defaultContainer(tc.pod))
		})
	}
}

func TestTableGetter(t *testing.T) {
	const tableJSON = `{
		"kind": "Table", "apiVersion": "meta.k8s.io/v1",
		"columnDefinitions": [
			{"name": "Name", "type": "string", "format": "name", "priority": 0},
			{"name": "Phase", "type": "string", "priority": 0},
			{"name": "Node", "type": "string", "priority": 1}
		],
		"rows": [{
			"cells": ["worker-0", "Running", "node-1"],
			"object": {"kind": "PartialObjectMetadata", "apiVersion": "meta.k8s.io/v1", "metadata": {"name": "worker-0", "namespace": "machine-api"}}
		}]
	}`

	testCases := map[string]struct {
		gvr           schema.GroupVersionResource
		namespace     string
		labelSelector string
		printOptions  printers.PrintOptions
		expectedPath  string
		expectedQuery string
		expectedTable string
	}{
		"core resource in a namespace, wide": {
			gvr:           schema.GroupVersionResource{Version: "v1", Resource: "pods"},
			namespace:     testNamespace,
			labelSelector: "app=gpu-operator",
			printOptions:  printers.PrintOptions{Wide: true},
			expectedPath:  "/api/v1/namespaces/gpu-operator/pods",
			expectedQuery: "labelSelector=app%3Dgpu-operator",
			expectedTable: "NAME       PHASE     NODE\nworker-0   Running   node-1\n",
		},
		"grouped resource across namespaces": {
			gvr:           schema.GroupVersionResource{Group: "machine.openshift.io", Version: "v1beta1", Resource: "machines"},
			printOptions:  printers.PrintOptions{WithNamespace: true},
			expectedPath:  "/apis/machine.openshift.io/v1beta1/machines",
			expectedTable: "NAMESPACE     NAME       PHASE\nmachine-api   worker-0   Running\n",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, tc.expectedPath, r.URL.Path)
				require.Equal(t, tc.expectedQuery, r.URL.RawQuery)
				require.Contains(t, r.Header.Get("Accept"), "as=Table")
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tableJSON)
			}))
			defer server.Close()

			kubeClient, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			require.NoError(t, err)
			table, err := newTableGetter(kubeClient.CoreV1().RESTClient())(context.Background(), tc.gvr, tc.namespace, tc.labelSelector)
			require.NoError(t, err)

			var out strings.Builder
			require.NoError(t, printers.NewTablePrinter(tc.printOptions).PrintObj(table, &out))
			require.Equal(t, tc.expectedTable, out.String())
		})
	}
}
