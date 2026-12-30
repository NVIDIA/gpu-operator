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
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/NVIDIA/k8s-operator-libs/pkg/upgrade"
	secv1 "github.com/openshift/api/security/v1"
	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	nodev1beta1 "k8s.io/api/node/v1beta1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedv1 "k8s.io/api/scheduling/v1beta1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/allocator"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

const (
	clusterPolicyPath             = "config/samples/v1_clusterpolicy.yaml"
	clusterPolicyName             = "gpu-cluster-policy"
	driverAssetsPath              = "assets/state-driver/"
	vGPUManagerAssetsPath         = "assets/state-vgpu-manager/"
	sandboxDevicePluginAssetsPath = "assets/state-sandbox-device-plugin"
	kataDevicePluginAssetsPath    = "assets/state-kata-device-plugin"
	devicePluginAssetsPath        = "assets/state-device-plugin/"
	dcgmExporterAssetsPath        = "assets/state-dcgm-exporter/"
	migManagerAssetsPath          = "assets/state-mig-manager/"
	vGPUDeviceManagerAssetsPath   = "assets/state-vgpu-device-manager/"
	nfdNvidiaPCILabelKey          = "feature.node.kubernetes.io/pci-10de.present"
	upgradedKernel                = "5.4.135-generic"
)

type testConfig struct {
	root  string
	nodes int
}

var (
	cfg                     *testConfig
	clusterPolicyController ClusterPolicyController
	clusterPolicy           gpuv1.ClusterPolicy
	boolTrue                *bool
	boolFalse               *bool
)

var nfdLabels = map[string]string{
	nfdNvidiaPCILabelKey:   "true",
	nfdKernelLabelKey:      "5.4.0-generic",
	nfdOSReleaseIDLabelKey: "ubuntu",
	nfdOSVersionIDLabelKey: "22.04",
}

var kubernetesResources = []client.Object{
	&corev1.ServiceAccount{},
	&rbacv1.Role{},
	&rbacv1.RoleBinding{},
	&rbacv1.ClusterRole{},
	&rbacv1.ClusterRoleBinding{},
	&corev1.ConfigMap{},
	&corev1.Secret{},
	&appsv1.DaemonSet{},
	&appsv1.Deployment{},
	&corev1.Pod{},
	&corev1.Service{},
	&promv1.ServiceMonitor{},
	&schedv1.PriorityClass{},
	// &corev1.Taint{},
	&secv1.SecurityContextConstraints{},
	&corev1.Namespace{},
	&nodev1.RuntimeClass{},
	&promv1.PrometheusRule{},
}

type commonDaemonsetSpec struct {
	repository         string
	image              string
	version            string
	imagePullPolicy    string
	imagePullSecrets   []corev1.LocalObjectReference
	args               []string
	env                []gpuv1.EnvVar
	resources          *gpuv1.ResourceRequirements
	startupProbe       *gpuv1.ContainerProbeSpec
	kernelModuleConfig *gpuv1.KernelModuleConfigSpec
}

func TestMain(m *testing.M) {
	_, filename, _, _ := goruntime.Caller(0)
	moduleRoot, err := getModuleRoot(filename)
	if err != nil {
		log.Fatalf("error in test setup: could not get module root: %v", err)
	}
	cfg = &testConfig{root: moduleRoot, nodes: 2}

	err = setup()
	if err != nil {
		log.Fatalf("error in test setup: could not setup mock k8s: %v", err)
	}

	exitCode := m.Run()
	os.Exit(exitCode)
}

func TestIsDaemonSetRollingUpdateComplete(t *testing.T) {
	tests := []struct {
		name string
		ds   appsv1.DaemonSet
		want bool
	}{
		{
			name: "ready when observed and all desired pods are updated and available",
			ds: appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     2,
					DesiredNumberScheduled: 3,
					UpdatedNumberScheduled: 3,
					NumberAvailable:        3,
				},
			},
			want: true,
		},
		{
			name: "not ready when controller has not observed latest generation",
			ds: appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     1,
					DesiredNumberScheduled: 3,
					UpdatedNumberScheduled: 3,
					NumberAvailable:        3,
				},
			},
		},
		{
			name: "not ready when rollout has available old pods but not all pods are updated",
			ds: appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     2,
					DesiredNumberScheduled: 3,
					UpdatedNumberScheduled: 2,
					NumberAvailable:        3,
				},
			},
		},
		{
			name: "not ready when all pods are updated but not all are available",
			ds: appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     2,
					DesiredNumberScheduled: 3,
					UpdatedNumberScheduled: 3,
					NumberAvailable:        2,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isDaemonSetRollingUpdateComplete(&tt.ds))
		})
	}
}

func TestIsDaemonSetReadyReturnsNotReadyWhenDaemonSetMissing(t *testing.T) {
	k8sClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	controller := ClusterPolicyController{
		ctx:               context.Background(),
		client:            k8sClient,
		operatorNamespace: "test-namespace",
		logger:            ctrl.Log.WithName("test"),
	}

	require.Equal(t, gpuv1.NotReady, isDaemonSetReady("missing-daemonset", controller))
}

func TestIsDaemonSetReadyWaitsForObservedGenerationWhenNoPodsAreScheduled(t *testing.T) {
	const (
		namespace = "test-namespace"
		dsName    = "test-daemonset"
	)

	tests := []struct {
		name               string
		observedGeneration int64
		want               gpuv1.State
	}{
		{
			name:               "not ready until the current generation is observed",
			observedGeneration: 1,
			want:               gpuv1.NotReady,
		},
		{
			name:               "ready when the current generation has no scheduled pods",
			observedGeneration: 2,
			want:               gpuv1.Ready,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       dsName,
					Namespace:  namespace,
					Generation: 2,
				},
				Status: appsv1.DaemonSetStatus{
					ObservedGeneration:     tt.observedGeneration,
					DesiredNumberScheduled: 0,
				},
			}

			k8sClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(ds).Build()
			controller := ClusterPolicyController{
				ctx:               context.Background(),
				client:            k8sClient,
				operatorNamespace: namespace,
				logger:            ctrl.Log.WithName("test"),
			}

			require.Equal(t, tt.want, isDaemonSetReady(dsName, controller))
		})
	}
}

func TestIsDaemonSetReadyWaitsForObservedGenerationWithOnDeleteStrategy(t *testing.T) {
	const (
		namespace = "test-namespace"
		dsName    = "test-daemonset"
		revHash   = "565dcf5cc9"
	)

	dsUID := types.UID("test-daemonset-uid")
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       dsName,
			Namespace:  namespace,
			UID:        dsUID,
			Generation: 2,
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": dsName}},
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
				Type: appsv1.OnDeleteDaemonSetStrategyType,
			},
		},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration:     1,
			DesiredNumberScheduled: 1,
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: namespace,
			Labels: map[string]string{
				"app":                             dsName,
				PodControllerRevisionHashLabelKey: revHash,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "DaemonSet",
				Name:       dsName,
				UID:        dsUID,
			}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
		},
	}
	revision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dsName + "-" + revHash,
			Namespace: namespace,
			Labels:    map[string]string{"app": dsName},
		},
		Revision: 1,
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(ds, pod, revision).
		Build()
	controller := ClusterPolicyController{
		ctx:               context.Background(),
		client:            k8sClient,
		operatorNamespace: namespace,
		logger:            ctrl.Log.WithName("test"),
	}

	require.Equal(t, gpuv1.NotReady, isDaemonSetReady(dsName, controller))
}

func TestIsDaemonSetReadyUsesSelectorLabelsForOnDeletePods(t *testing.T) {
	const (
		namespace = "test-namespace"
		dsName    = "nvidia-driver-daemonset"
		oldHash   = "565dcf5cc9"
		newHash   = "69b97fbcbf"
	)

	dsUID := types.UID("driver-daemonset-uid")
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dsName,
			Namespace: namespace,
			UID:       dsUID,
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": dsName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":           dsName,
						"helm.sh/chart": "gpu-operator-v26.3.2",
					},
				},
			},
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType},
		},
		Status: appsv1.DaemonSetStatus{
			DesiredNumberScheduled: 3,
			NumberUnavailable:      0,
		},
	}

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "old-driver-pod",
			Namespace: namespace,
			Labels: map[string]string{
				"app":                             dsName,
				"helm.sh/chart":                   "gpu-operator-v25.10.1",
				PodControllerRevisionHashLabelKey: oldHash,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "DaemonSet",
				Name:       dsName,
				UID:        dsUID,
			}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
		},
	}
	newPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "new-driver-pod",
			Namespace: namespace,
			Labels: map[string]string{
				"app":                             dsName,
				"helm.sh/chart":                   "gpu-operator-v26.3.2",
				PodControllerRevisionHashLabelKey: newHash,
			},
			OwnerReferences: oldPod.OwnerReferences,
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
		},
	}
	oldRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dsName + "-" + oldHash,
			Namespace: namespace,
			Labels:    map[string]string{"app": dsName},
		},
		Revision: 1,
	}
	newRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dsName + "-" + newHash,
			Namespace: namespace,
			Labels:    map[string]string{"app": dsName},
		},
		Revision: 2,
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(ds, oldPod, newPod, oldRevision, newRevision).
		Build()
	controller := ClusterPolicyController{
		ctx:               context.Background(),
		client:            k8sClient,
		operatorNamespace: namespace,
		logger:            ctrl.Log.WithName("test"),
	}

	require.Equal(t, gpuv1.NotReady, isDaemonSetReady(dsName, controller))
}

func TestLabelNodesWithOrphanedDriverPodsRequestsUpgradeOnlyForOwnedAllowedStates(t *testing.T) {
	const namespace = "test-namespace"
	const driverName = "demo-gold"

	testScheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(testScheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(testScheme))

	upgradeStateLabel := upgrade.GetUpgradeStateLabelKey()
	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: driverName},
		Spec: nvidiav1alpha1.NVIDIADriverSpec{
			NodeSelector: map[string]string{"gpu": "true"},
		},
	}
	nodeWithoutUpgradeState := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-without-upgrade-state",
			Labels: map[string]string{
				"gpu":                         "true",
				consts.NVIDIADriverOwnerLabel: driverName,
			},
		},
	}
	nodeWithDoneState := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-with-done-state",
			Labels: map[string]string{
				"gpu":                         "true",
				consts.NVIDIADriverOwnerLabel: driverName,
				upgradeStateLabel:             upgrade.UpgradeStateDone,
			},
		},
	}
	nodeWithActiveState := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-with-active-state",
			Labels: map[string]string{
				"gpu":                         "true",
				consts.NVIDIADriverOwnerLabel: driverName,
				upgradeStateLabel:             upgrade.UpgradeStatePodRestartRequired,
			},
		},
	}
	nodeWithFailedState := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-with-failed-state",
			Labels: map[string]string{
				"gpu":                         "true",
				consts.NVIDIADriverOwnerLabel: driverName,
				upgradeStateLabel:             upgrade.UpgradeStateFailed,
			},
		},
	}
	unownedMatchingNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "unowned-matching-node",
			Labels: map[string]string{"gpu": "true"},
		},
	}
	pods := []client.Object{
		orphanedDriverPod("pod-without-upgrade-state", namespace, nodeWithoutUpgradeState.Name),
		orphanedDriverPod("pod-with-done-state", namespace, nodeWithDoneState.Name),
		orphanedDriverPod("pod-with-active-state", namespace, nodeWithActiveState.Name),
		orphanedDriverPod("pod-with-failed-state", namespace, nodeWithFailedState.Name),
		orphanedDriverPod("pod-on-unowned-matching-node", namespace, unownedMatchingNode.Name),
	}

	objects := []client.Object{driver, nodeWithoutUpgradeState, nodeWithDoneState, nodeWithActiveState, nodeWithFailedState, unownedMatchingNode}
	objects = append(objects, pods...)
	k8sClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objects...).Build()
	nlc := &nodeLabelingController{
		client:    k8sClient,
		namespace: namespace,
	}

	require.NoError(t, nlc.labelNodesWithOrphanedDriverPods(context.Background()))

	require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeWithoutUpgradeState.Name}, nodeWithoutUpgradeState))
	require.Equal(t, upgrade.UpgradeStateUpgradeRequired, nodeWithoutUpgradeState.Labels[upgradeStateLabel])

	require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeWithDoneState.Name}, nodeWithDoneState))
	require.Equal(t, upgrade.UpgradeStateUpgradeRequired, nodeWithDoneState.Labels[upgradeStateLabel])

	require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeWithActiveState.Name}, nodeWithActiveState))
	require.Equal(t, upgrade.UpgradeStatePodRestartRequired, nodeWithActiveState.Labels[upgradeStateLabel])

	require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeWithFailedState.Name}, nodeWithFailedState))
	require.Equal(t, upgrade.UpgradeStateFailed, nodeWithFailedState.Labels[upgradeStateLabel])

	require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: unownedMatchingNode.Name}, unownedMatchingNode))
	require.Empty(t, unownedMatchingNode.Labels[upgradeStateLabel])
}

func TestLabelNodesWithOrphanedDriverPodsReturnsPatchError(t *testing.T) {
	const namespace = "test-namespace"
	const driverName = "demo-gold"

	testScheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(testScheme))
	require.NoError(t, nvidiav1alpha1.AddToScheme(testScheme))

	driver := &nvidiav1alpha1.NVIDIADriver{
		ObjectMeta: metav1.ObjectMeta{Name: driverName},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-with-orphaned-pod",
			Labels: map[string]string{
				consts.NVIDIADriverOwnerLabel: driverName,
			},
		},
	}
	pod := orphanedDriverPod("orphaned-driver-pod", namespace, node.Name)
	k8sClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(driver, node, pod).Build()
	nlc := &nodeLabelingController{
		client: &patchFailingClient{
			Client:   k8sClient,
			patchErr: errors.New("patch failed"),
		},
		namespace: namespace,
	}

	err := nlc.labelNodesWithOrphanedDriverPods(context.Background())

	require.ErrorContains(t, err, "failed to label node \"node-with-orphaned-pod\" for orphaned driver pod \"orphaned-driver-pod\"")
	require.ErrorContains(t, err, "patch failed")
}

func orphanedDriverPod(name, namespace, nodeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				AppComponentLabelKey: DriverAppComponentLabelValue,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
}

func getModuleRoot(dir string) (string, error) {
	if dir == "" || dir == "/" {
		return "", fmt.Errorf("module root not found")
	}

	_, err := os.Stat(filepath.Join(dir, "go.mod"))
	if err != nil {
		return getModuleRoot(filepath.Dir(dir))
	}

	// go.mod was found in dir
	return dir, nil
}

// setup creates a mock kubernetes cluster and client. Nodes are labeled with the minimum
// required NFD labels to be detected as GPU nodes by the GPU Operator. A sample
// ClusterPolicy resource is applied to the cluster. The ClusterPolicyController
// object is initialized with the mock kubernetes client as well as other steps
// mimicking init() in state_manager.go
func setup() error {
	ctx := context.Background()
	// Used when updating ClusterPolicy spec
	boolFalse = new(bool)
	boolTrue = new(bool)
	*boolTrue = true

	s := scheme.Scheme
	if err := gpuv1.AddToScheme(s); err != nil {
		return fmt.Errorf("unable to add ClusterPolicy v1 schema: %v", err)
	}
	if err := promv1.AddToScheme(s); err != nil {
		return fmt.Errorf("unable to add promv1 schema: %v", err)
	}
	if err := apiextensionsv1.AddToScheme(s); err != nil {
		return fmt.Errorf("unable to add apiextensionsv1 schema: %v", err)
	}
	if err := secv1.Install(s); err != nil {
		return fmt.Errorf("unable to add secv1 schema: %v", err)
	}

	client, err := newCluster(cfg.nodes, s)
	if err != nil {
		return fmt.Errorf("unable to create cluster: %v", err)
	}

	// Get a sample ClusterPolicy manifest
	manifests := getAssetsFrom(&clusterPolicyController, filepath.Join(cfg.root, clusterPolicyPath), "")
	clusterPolicyManifest := manifests[0]
	ser := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme.Scheme, scheme.Scheme,
		json.SerializerOptions{Yaml: true, Pretty: false, Strict: false})
	_, _, err = ser.Decode(clusterPolicyManifest, nil, &clusterPolicy)
	if err != nil {
		return fmt.Errorf("failed to decode sample ClusterPolicy manifest: %v", err)
	}

	err = client.Create(ctx, &clusterPolicy)
	if err != nil {
		return fmt.Errorf("failed to create ClusterPolicy resource: %v", err)
	}

	// Confirm ClusterPolicy is deployed in mock cluster
	cp := &gpuv1.ClusterPolicy{}
	err = client.Get(ctx, types.NamespacedName{Namespace: "", Name: clusterPolicyName}, cp)
	if err != nil {
		return fmt.Errorf("unable to get ClusterPolicy from client: %v", err)
	}

	opts := zap.Options{
		Development: true,
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	clusterPolicyController = ClusterPolicyController{
		ctx:       ctx,
		singleton: cp,
		client:    client,
		logger:    ctrl.Log.WithName("controller").WithName("ClusterPolicy"),
		scheme:    s,
	}

	clusterPolicyController.operatorMetrics = InitOperatorMetrics()

	// Label GPU nodes via nodeLabelingController (mirrors production behavior)
	nlc := &nodeLabelingController{
		client: client,
	}
	if _, err := nlc.labelGPUNodes(ctx); err != nil {
		return fmt.Errorf("unable to label nodes in cluster: %v", err)
	}

	hasNFDLabels, gpuNodeCount, err := clusterPolicyController.discoverGPUNodes()
	if err != nil {
		return fmt.Errorf("unable to discover GPU nodes in cluster: %v", err)
	}
	if gpuNodeCount == 0 {
		return fmt.Errorf("no gpu nodes in mock cluster")
	}
	gpuNodeOSRelease, gpuNodeOSTag, err := clusterPolicyController.getGPUNodeOSInfo()
	if err != nil {
		return fmt.Errorf("unable to get GPU node tag: %w", err)
	}

	clusterPolicyController.hasGPUNodes = gpuNodeCount != 0
	clusterPolicyController.hasNFDLabels = hasNFDLabels
	clusterPolicyController.gpuNodeOSRelease = gpuNodeOSRelease
	clusterPolicyController.gpuNodeOSTag = gpuNodeOSTag

	// setup kernelVersionMap for pre-compiled driver tests
	kernelVersionMap, err := clusterPolicyController.getKernelVersionsMap()
	if err != nil {
		return fmt.Errorf("Unable to obtain all kernel versions of the GPU nodes in the cluster: %v", err)
	}
	clusterPolicyController.kernelVersionMap = kernelVersionMap
	return nil
}

// newCluster creates a mock kubernetes cluster and returns the corresponding client object
func newCluster(nodes int, s *runtime.Scheme) (client.Client, error) {
	ctx := context.Background()
	// Build fake client
	cl := fake.NewClientBuilder().WithScheme(s).Build()

	for i := range nodes {
		ready := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionTrue}
		name := fmt.Sprintf("node%d", i)
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: nfdLabels,
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					ready,
				},
			},
		}
		// set one node with different kernel for pre-compiled driver tests
		if nodes > 1 && i == nodes-1 {
			n.Labels[nfdKernelLabelKey] = upgradedKernel
		}
		err := cl.Create(ctx, n)
		if err != nil {
			return nil, fmt.Errorf("unable to create node in cluster: %v", err)
		}
	}

	return cl, nil
}

// updateClusterPolicy updates an existing ClusterPolicy instance
func updateClusterPolicy(n *ClusterPolicyController, cp *gpuv1.ClusterPolicy) error {
	n.singleton = cp
	err := n.client.Update(n.ctx, cp)
	if err != nil && !apierrors.IsConflict(err) {
		return fmt.Errorf("failed to update ClusterPolicy: %v", err)
	}
	return nil
}

// removeState deletes all resources, controls, and stateNames tracked
// by ClusterPolicyController at a specific index. It also deletes
// all objects from the mock k8s client
func removeState(n *ClusterPolicyController, idx int) error {
	var err error
	for _, res := range kubernetesResources {
		// TODO: use n.operatorNamespace once MR is merged
		err = n.client.DeleteAllOf(n.ctx, res)
		if err != nil {
			return fmt.Errorf("error deleting objects from k8s client: %v", err)
		}
	}
	n.resources = append(n.resources[:idx], n.resources[idx+1:]...)
	n.controls = append(n.controls[:idx], n.controls[idx+1:]...)
	n.stateNames = append(n.stateNames[:idx], n.stateNames[idx+1:]...)
	return nil
}

// getImagePullSecrets converts a slice of strings (pull secrets)
// to the corev1 type used by k8s
func getImagePullSecrets(secrets []string) []corev1.LocalObjectReference {
	var ret []corev1.LocalObjectReference
	for _, secret := range secrets {
		ret = append(ret, corev1.LocalObjectReference{Name: secret})
	}
	return ret
}

// testDaemonsetCommon executes one test case for a particular Daemonset,
// and checks the values for common fields used throughout all Daemonsets
// managed by the GPU Operator.
func testDaemonsetCommon(t *testing.T, cp *gpuv1.ClusterPolicy, component string, numDaemonsets int) (*appsv1.DaemonSet, error) {
	ctx := context.Background()

	var spec commonDaemonsetSpec
	var dsLabel, mainCtrName, manifestFile, mainCtrImage string
	var err error

	// TODO: add cases for all components
	switch component {
	case "Driver":
		spec = commonDaemonsetSpec{
			repository:       cp.Spec.Driver.Repository,
			image:            cp.Spec.Driver.Image,
			version:          cp.Spec.Driver.Version,
			imagePullPolicy:  cp.Spec.Driver.ImagePullPolicy,
			imagePullSecrets: getImagePullSecrets(cp.Spec.Driver.ImagePullSecrets),
			args:             cp.Spec.Driver.Args,
			env:              cp.Spec.Driver.Env,
			resources:        cp.Spec.Driver.Resources,
			startupProbe:     cp.Spec.Driver.StartupProbe,
		}
		dsLabel = "nvidia-driver-daemonset"
		mainCtrName = "nvidia-driver"
		manifestFile = filepath.Join(cfg.root, driverAssetsPath)
		mainCtrImage, err = resolveDriverTag(clusterPolicyController, &cp.Spec.Driver)
		if err != nil {
			return nil, fmt.Errorf("unable to get mainCtrImage for driver: %v", err)
		}
	case "DevicePlugin":
		spec = commonDaemonsetSpec{
			repository:       cp.Spec.DevicePlugin.Repository,
			image:            cp.Spec.DevicePlugin.Image,
			version:          cp.Spec.DevicePlugin.Version,
			imagePullPolicy:  cp.Spec.DevicePlugin.ImagePullPolicy,
			imagePullSecrets: getImagePullSecrets(cp.Spec.DevicePlugin.ImagePullSecrets),
			args:             cp.Spec.DevicePlugin.Args,
			env:              cp.Spec.DevicePlugin.Env,
			resources:        cp.Spec.DevicePlugin.Resources,
		}
		dsLabel = "nvidia-device-plugin-daemonset"
		mainCtrName = "nvidia-device-plugin"
		manifestFile = filepath.Join(cfg.root, devicePluginAssetsPath)
		mainCtrImage, err = gpuv1.ImagePath(&cp.Spec.DevicePlugin)
		if err != nil {
			return nil, fmt.Errorf("unable to get mainCtrImage for device-plugin: %v", err)
		}
	case "VGPUManager":
		spec = commonDaemonsetSpec{
			repository:         cp.Spec.VGPUManager.Repository,
			image:              cp.Spec.VGPUManager.Image,
			version:            cp.Spec.VGPUManager.Version,
			imagePullPolicy:    cp.Spec.VGPUManager.ImagePullPolicy,
			imagePullSecrets:   getImagePullSecrets(cp.Spec.VGPUManager.ImagePullSecrets),
			args:               cp.Spec.VGPUManager.Args,
			env:                cp.Spec.VGPUManager.Env,
			resources:          cp.Spec.VGPUManager.Resources,
			kernelModuleConfig: cp.Spec.VGPUManager.KernelModuleConfig,
		}
		dsLabel = "nvidia-vgpu-manager-daemonset"
		mainCtrName = "nvidia-vgpu-manager-ctr"
		manifestFile = filepath.Join(cfg.root, vGPUManagerAssetsPath)
		mainCtrImage, err = resolveDriverTag(clusterPolicyController, &cp.Spec.VGPUManager)
		if err != nil {
			return nil, fmt.Errorf("unable to get mainCtrImage for driver: %v", err)
		}
	case "SandboxDevicePlugin":
		spec = commonDaemonsetSpec{
			repository:       cp.Spec.SandboxDevicePlugin.Repository,
			image:            cp.Spec.SandboxDevicePlugin.Image,
			version:          cp.Spec.SandboxDevicePlugin.Version,
			imagePullPolicy:  cp.Spec.SandboxDevicePlugin.ImagePullPolicy,
			imagePullSecrets: getImagePullSecrets(cp.Spec.SandboxDevicePlugin.ImagePullSecrets),
			args:             cp.Spec.SandboxDevicePlugin.Args,
			env:              cp.Spec.SandboxDevicePlugin.Env,
			resources:        cp.Spec.SandboxDevicePlugin.Resources,
		}
		dsLabel = "nvidia-sandbox-device-plugin-daemonset"
		mainCtrName = "nvidia-sandbox-device-plugin-ctr"
		manifestFile = filepath.Join(cfg.root, sandboxDevicePluginAssetsPath)
		mainCtrImage, err = gpuv1.ImagePath(&cp.Spec.SandboxDevicePlugin)
		if err != nil {
			return nil, fmt.Errorf("unable to get mainCtrImage for sandbox-device-plugin: %v", err)
		}
	case "KataDevicePlugin":
		spec = commonDaemonsetSpec{
			repository:       cp.Spec.KataSandboxDevicePlugin.Repository,
			image:            cp.Spec.KataSandboxDevicePlugin.Image,
			version:          cp.Spec.KataSandboxDevicePlugin.Version,
			imagePullPolicy:  cp.Spec.KataSandboxDevicePlugin.ImagePullPolicy,
			imagePullSecrets: getImagePullSecrets(cp.Spec.KataSandboxDevicePlugin.ImagePullSecrets),
			args:             cp.Spec.KataSandboxDevicePlugin.Args,
			env:              cp.Spec.KataSandboxDevicePlugin.Env,
			resources:        cp.Spec.KataSandboxDevicePlugin.Resources,
		}
		dsLabel = "nvidia-kata-sandbox-device-plugin-daemonset"
		mainCtrName = "nvidia-kata-sandbox-device-plugin-ctr"
		manifestFile = filepath.Join(cfg.root, kataDevicePluginAssetsPath)
		mainCtrImage, err = gpuv1.ImagePath(&cp.Spec.KataSandboxDevicePlugin)
		if err != nil {
			return nil, fmt.Errorf("unable to get mainCtrImage for kata-device-plugin: %v", err)
		}
	case "DCGMExporter":
		spec = commonDaemonsetSpec{
			repository:       cp.Spec.DCGMExporter.Repository,
			image:            cp.Spec.DCGMExporter.Image,
			version:          cp.Spec.DCGMExporter.Version,
			imagePullPolicy:  cp.Spec.DCGMExporter.ImagePullPolicy,
			imagePullSecrets: getImagePullSecrets(cp.Spec.DCGMExporter.ImagePullSecrets),
			args:             cp.Spec.DCGMExporter.Args,
			env:              cp.Spec.DCGMExporter.Env,
			resources:        cp.Spec.DCGMExporter.Resources,
		}
		dsLabel = "nvidia-dcgm-exporter"
		mainCtrName = "nvidia-dcgm-exporter"
		manifestFile = filepath.Join(cfg.root, dcgmExporterAssetsPath)
		mainCtrImage, err = gpuv1.ImagePath(&cp.Spec.DCGMExporter)
		if err != nil {
			return nil, fmt.Errorf("unable to get mainCtrImage for dcgm-exporter: %v", err)
		}
	case "MIGManager":
		spec = commonDaemonsetSpec{
			repository:       cp.Spec.MIGManager.Repository,
			image:            cp.Spec.MIGManager.Image,
			version:          cp.Spec.MIGManager.Version,
			imagePullPolicy:  cp.Spec.MIGManager.ImagePullPolicy,
			imagePullSecrets: getImagePullSecrets(cp.Spec.MIGManager.ImagePullSecrets),
			args:             cp.Spec.MIGManager.Args,
			env:              cp.Spec.MIGManager.Env,
			resources:        cp.Spec.MIGManager.Resources,
		}
		dsLabel = "nvidia-mig-manager"
		mainCtrName = "nvidia-mig-manager"
		manifestFile = filepath.Join(cfg.root, migManagerAssetsPath)
		mainCtrImage, err = gpuv1.ImagePath(&cp.Spec.MIGManager)
		if err != nil {
			return nil, fmt.Errorf("unable to get mainCtrImage for mig-manager: %v", err)
		}
	default:
		return nil, fmt.Errorf("invalid component for testDaemonsetCommon(): %s", component)
	}

	// update cluster policy
	err = updateClusterPolicy(&clusterPolicyController, cp)
	if err != nil {
		t.Fatalf("error in test setup: %v", err)
	}

	// add manifests
	addState(&clusterPolicyController, manifestFile)

	// create resources
	_, err = clusterPolicyController.step()
	if err != nil {
		t.Errorf("error creating resources: %v", err)
	}
	// get daemonset
	opts := []client.ListOption{
		client.MatchingLabels{"app": dsLabel},
	}
	list := &appsv1.DaemonSetList{}
	err = clusterPolicyController.client.List(ctx, list, opts...)
	if err != nil {
		t.Fatalf("could not get DaemonSetList from client: %v", err)
	}

	// compare daemonset with expected output
	require.Equal(t, numDaemonsets, len(list.Items), "unexpected # of daemonsets")
	if numDaemonsets == 0 || len(list.Items) == 0 {
		return nil, nil
	}
	ds := list.Items[0]
	// find main container
	mainCtrIdx := -1
	for i, container := range ds.Spec.Template.Spec.Containers {
		if strings.Contains(container.Name, mainCtrName) {
			mainCtrIdx = i
			break
		}
	}
	if mainCtrIdx == -1 {
		return nil, fmt.Errorf("could not find main container index")
	}
	mainCtr := ds.Spec.Template.Spec.Containers[mainCtrIdx]

	if component == "Driver" && cp.Spec.Driver.UsePrecompiledDrivers() {
		// for pre-compiled drivers, container image is kernel specific
		suffix := "-generic-ubuntu22.04"
		if clusterPolicyController.gpuNodeOSTag != "" {
			suffix = fmt.Sprintf("-%s", clusterPolicyController.gpuNodeOSTag)
		}
		require.Contains(t, mainCtr.Image, suffix, "unexpected Image")
	} else {
		require.Equal(t, mainCtrImage, mainCtr.Image, "unexpected Image")
	}
	require.Equal(t, gpuv1.ImagePullPolicy(spec.imagePullPolicy), mainCtr.ImagePullPolicy, "unexpected ImagePullPolicy")
	require.Equal(t, spec.imagePullSecrets, ds.Spec.Template.Spec.ImagePullSecrets, "unexpected ImagePullSecrets")

	if spec.startupProbe != nil {
		require.Equal(t, spec.startupProbe.InitialDelaySeconds, mainCtr.StartupProbe.InitialDelaySeconds)
		require.Equal(t, spec.startupProbe.PeriodSeconds, mainCtr.StartupProbe.PeriodSeconds)
		require.Equal(t, spec.startupProbe.TimeoutSeconds, mainCtr.StartupProbe.TimeoutSeconds)
		require.Equal(t, spec.startupProbe.FailureThreshold, mainCtr.StartupProbe.FailureThreshold)
	}

	if spec.args != nil {
		require.Equal(t, spec.args, mainCtr.Args, "unexpected Args")
	}
	// setContainerEnv replaces earlier entries with the same name.
	expectedEnv := make(map[string]string)
	for _, env := range spec.env {
		expectedEnv[env.Name] = env.Value
	}
	for name, value := range expectedEnv {
		require.Contains(t, mainCtr.Env, corev1.EnvVar{Name: name, Value: value}, "env var not present")
	}
	// TODO: implement checks for other common fields (i.e. Resources, securityContext, Tolerations, etc.)

	return &ds, nil
}

// getDriverTestInput return a ClusterPolicy instance for a particular
// driver test case. This function will grow as new test cases are added
func getDriverTestInput(testCase string) *gpuv1.ClusterPolicy {
	cp := clusterPolicy.DeepCopy()
	// Until we create sample ClusterPolicies that have all fields
	// set, hardcode some default values:
	cp.Spec.Driver.Repository = "nvcr.io/nvidia"
	cp.Spec.Driver.Image = "driver"
	cp.Spec.Driver.Version = "470.57.02"
	cp.Spec.Driver.ImagePullSecrets = []string{"ngc-secret"}

	cp.Spec.Driver.Manager.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.Driver.Manager.Image = "k8s-driver-manager"
	cp.Spec.Driver.Manager.Version = "test"
	cp.Spec.Driver.Manager.ImagePullSecrets = []string{"ngc-secret"}

	cp.Spec.Driver.StartupProbe = &gpuv1.ContainerProbeSpec{InitialDelaySeconds: 20, PeriodSeconds: 5, FailureThreshold: 1, TimeoutSeconds: 60}

	switch testCase {
	case "default":
		// Do nothing
	case "precompiled":
		usePrecompiled := true
		cp.Spec.Driver.UsePrecompiled = &usePrecompiled
	default:
		return nil
	}

	return cp
}

// getDriverTestOutput returns a map containing expected output for
// driver test case. This function will grow as new test cases are added
func getDriverTestOutput(testCase string) map[string]any {
	// default output
	output := map[string]any{
		"numDaemonsets":      1,
		"nvPeerMemPresent":   false,
		"driverManagerImage": "nvcr.io/nvidia/cloud-native/k8s-driver-manager:test",
		"imagePullSecret":    "ngc-secret",
	}

	switch testCase {
	case "default":
		output["driverImage"] = "nvcr.io/nvidia/driver:470.57.02-ubuntu22.04"
	case "precompiled":
		output["driverImage"] = "nvcr.io/nvidia/driver:470.57.02-5.4.0-generic-ubuntu22.04"
		output["numDaemonsets"] = 2
	default:
		return nil
	}
	return output
}

// TestDriver tests that the GPU Operator correctly deploys the driver daemonset
// under various scenarios/config options
func TestDriver(t *testing.T) {
	testCases := []struct {
		description   string
		clusterPolicy *gpuv1.ClusterPolicy
		output        map[string]any
	}{
		{
			"Default",
			getDriverTestInput("default"),
			getDriverTestOutput("default"),
		},
		{
			"Precompiled Drivers",
			getDriverTestInput("precompiled"),
			getDriverTestOutput("precompiled"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ds, err := testDaemonsetCommon(t, tc.clusterPolicy, "Driver", tc.output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			if ds == nil {
				return
			}

			nvPeerMemPresent := false
			driverImage := ""
			driverManagerImage := ""
			for _, initContainer := range ds.Spec.Template.Spec.InitContainers {
				if strings.Contains(initContainer.Name, "k8s-driver-manager") {
					driverManagerImage = initContainer.Image
				}
			}
			for _, container := range ds.Spec.Template.Spec.Containers {
				if strings.Contains(container.Name, "nvidia-driver") {
					driverImage = container.Image
					continue
				}
				if strings.Contains(container.Name, "nvidia-peermem") {
					nvPeerMemPresent = true
				}
			}

			require.Equal(t, tc.output["nvPeerMemPresent"], nvPeerMemPresent, "Unexpected configuration for nv-peermem container")
			require.Equal(t, tc.output["driverImage"], driverImage, "Unexpected configuration for nvidia-driver-ctr image")
			require.Equal(t, tc.output["driverManagerImage"], driverManagerImage, "Unexpected configuration for k8s-driver-manager image")
			require.Equal(t, len(ds.Spec.Template.Spec.ImagePullSecrets), 1, "Incorrect number of imagePullSecrets in the daemon set spec")
			require.Equal(t, tc.output["imagePullSecret"], ds.Spec.Template.Spec.ImagePullSecrets[0].Name, "Incorrect imagePullSecret in the daemon set spec")

			// cleanup by deleting all kubernetes objects
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}

// getDevicePluginTestInput return a ClusterPolicy instance for a particular
// device-plugin test case. This function will grow as new test cases are added
func getDevicePluginTestInput(testCase string) *gpuv1.ClusterPolicy {
	cp := clusterPolicy.DeepCopy()

	// Until we create sample ClusterPolicies that have all fields
	// set, hardcode some default values:
	cp.Spec.DevicePlugin.Repository = "nvcr.io/nvidia"
	cp.Spec.DevicePlugin.Image = "k8s-device-plugin"
	cp.Spec.DevicePlugin.Version = "v0.12.0-ubi8"
	cp.Spec.DevicePlugin.ImagePullSecrets = []string{"ngc-secret"}

	cp.Spec.Validator.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.Validator.Image = "gpu-operator-validator"
	cp.Spec.Validator.Version = "v1.11.0"
	cp.Spec.Validator.ImagePullSecrets = []string{"ngc-secret"}

	switch testCase {
	case "default":
		// Do nothing
	case "custom-config":
		cp.Spec.DevicePlugin.Config = &gpuv1.DevicePluginConfig{Name: "plugin-config", Default: "default"}
	default:
		return nil
	}

	return cp
}

// getDevicePluginTestOutput returns a map containing expected output for
// device-plugin test case. This function will grow as new test cases are added
func getDevicePluginTestOutput(testCase string) map[string]any {
	// default output
	output := map[string]any{
		"numDaemonsets":               1,
		"configManagerInitPresent":    false,
		"configManagerSidecarPresent": false,
		"devicePluginImage":           "nvcr.io/nvidia/k8s-device-plugin:v0.12.0-ubi8",
		"imagePullSecret":             "ngc-secret",
	}

	switch testCase {
	case "default":
		output["env"] = map[string]string{}
	case "custom-config":
		// Ensure config-manager containers are added
		output["configManagerInitPresent"] = true
		output["configManagerSidecarPresent"] = true
		output["env"] = map[string]string{
			"CONFIG_FILE": "/config/config.yaml",
		}
	default:
		return nil
	}

	return output
}

// TestDevicePlugin tests that the GPU Operator correctly deploys the device-plugin daemonset
// under various scenarios/config options
func TestDevicePlugin(t *testing.T) {
	testCases := []struct {
		description   string
		clusterPolicy *gpuv1.ClusterPolicy
		output        map[string]any
	}{
		{
			"Default",
			getDevicePluginTestInput("default"),
			getDevicePluginTestOutput("default"),
		},
		{
			"CustomConfig",
			getDevicePluginTestInput("custom-config"),
			getDevicePluginTestOutput("custom-config"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ds, err := testDaemonsetCommon(t, tc.clusterPolicy, "DevicePlugin", tc.output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			if ds == nil {
				return
			}

			// Every DP operand requires its component label and mode absent or device-plugin.
			require.Equal(t, "true", ds.Spec.Template.Spec.NodeSelector["nvidia.com/gpu.deploy.device-plugin"])
			require.NotNil(t, ds.Spec.Template.Spec.Affinity)
			for _, term := range ds.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
				found := false
				for _, expr := range term.MatchExpressions {
					if expr.Key == "nvidia.com/gpu.deploy.mode" {
						found = true
						require.True(t, expr.Operator == corev1.NodeSelectorOpDoesNotExist || (expr.Operator == corev1.NodeSelectorOpIn && len(expr.Values) == 1 && expr.Values[0] == "device-plugin"))
					}
				}
				require.True(t, found, "each affinity alternative must constrain mode")
			}
			require.NotContains(t, ds.Spec.Template.Spec.NodeSelector, "nvidia.com/gpu-operator.resource-allocation.mode")

			require.Equal(t, consts.DevicePluginStack, ds.Spec.Template.Labels[consts.OperandStackLabel])

			configManagerInitPresent := false
			configManagerSidecarPresent := false
			devicePluginImage := ""
			mainCtrIdx := 0
			for _, initContainer := range ds.Spec.Template.Spec.InitContainers {
				if initContainer.Name == "config-manager-init" {
					configManagerInitPresent = true
				}
			}
			for i, container := range ds.Spec.Template.Spec.Containers {
				if container.Name == "nvidia-device-plugin" {
					devicePluginImage = container.Image
					mainCtrIdx = i
					continue
				}
				if container.Name == "config-manager" {
					configManagerSidecarPresent = true
				}
			}

			require.Equal(t, tc.output["configManagerInitPresent"], configManagerInitPresent, "Unexpected configuration for config-manager init container")
			require.Equal(t, tc.output["configManagerSidecarPresent"], configManagerSidecarPresent, "Unexpected configuration for config-manager sidecar container")
			require.Equal(t, tc.output["devicePluginImage"], devicePluginImage, "Unexpected configuration for nvidia-device-plugin image")

			for key, value := range tc.output["env"].(map[string]string) {
				envFound := false
				for _, envVar := range ds.Spec.Template.Spec.Containers[mainCtrIdx].Env {
					if envVar.Name == key && envVar.Value == value {
						envFound = true
					}
				}
				if !envFound {
					t.Fatalf("Expected env is not set for daemonset nvidia-device-plugin %s->%s", key, value)
				}
			}

			// cleanup by deleting all kubernetes objects
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}

// getVGPUManagerTestInput return a ClusterPolicy instance for a particular
// driver test case. This function will grow as new test cases are added
func getVGPUManagerTestInput(testCase string) *gpuv1.ClusterPolicy {
	cp := clusterPolicy.DeepCopy()

	// Until we create sample ClusterPolicies that have all fields
	// set, hardcode some default values:
	cp.Spec.VGPUManager.Repository = "nvcr.io/nvidia"
	cp.Spec.VGPUManager.Image = "vgpu-manager"
	cp.Spec.VGPUManager.Version = "470.57.02"
	cp.Spec.VGPUManager.DriverManager.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.VGPUManager.DriverManager.Image = "k8s-driver-manager"
	cp.Spec.VGPUManager.DriverManager.Version = "v0.3.0"
	cp.Spec.VGPUManager.ImagePullSecrets = []string{"ngc-secret"}
	cp.Spec.VGPUManager.DriverManager.ImagePullSecrets = []string{"ngc-secret"}
	clusterPolicyController.sandboxEnabled = true
	cp.Spec.VGPUManager.KernelModuleConfig = &gpuv1.KernelModuleConfigSpec{Name: "vgpu-manager-kernel-module-config"}
	switch testCase {
	case "default":
		// Do nothing
	default:
		return nil
	}

	return cp
}

// getVGPUManagerTestOutput returns a map containing expected output for
// driver test case. This function will grow as new test cases are added
func getVGPUManagerTestOutput(testCase string) map[string]any {
	// default output
	output := map[string]any{
		"numDaemonsets":      1,
		"driverImage":        "nvcr.io/nvidia/vgpu-manager:470.57.02-ubuntu22.04",
		"driverManagerImage": "nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.3.0",
		"imagePullSecret":    "ngc-secret",
		"kernelModuleConfig": "vgpu-manager-kernel-module-config",
	}

	switch testCase {
	case "default":
		// Do nothing
	default:
		return nil
	}

	return output
}

// TestClusterPolicySecondStepSendsNoWrites checks that reconciling a ClusterPolicy state whose objects
// already match the cluster sends no create, update, patch, or delete.
func TestClusterPolicySecondStepSendsNoWrites(t *testing.T) {
	baseClient, err := newCluster(cfg.nodes, clusterPolicyController.scheme)
	require.NoError(t, err)
	writes := 0
	countingClient := interceptor.NewClient(baseClient.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			writes++
			return wrappedClient.Create(ctx, object, opts...)
		},
		Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			writes++
			return wrappedClient.Update(ctx, object, opts...)
		},
		Patch: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
			writes++
			return wrappedClient.Patch(ctx, object, patch, opts...)
		},
		Delete: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
			writes++
			return wrappedClient.Delete(ctx, object, opts...)
		},
	})

	// A copy of the shared controller with its own cluster and only the device-plugin state.
	n := clusterPolicyController
	n.client = countingClient
	n.singleton = getDevicePluginTestInput("default")
	n.controls, n.resources, n.stateNames, n.idx = nil, nil, nil, 0
	addState(&n, filepath.Join(cfg.root, devicePluginAssetsPath))

	_, err = n.step()
	require.NoError(t, err)
	require.Equal(t, 7, writes, "the first step creates each object of the state")

	writes = 0
	n.idx = 0
	_, err = n.step()
	require.NoError(t, err)
	require.Zero(t, writes, "the second step must not write objects that did not change")
}

// TestVGPUManager tests that the GPU Operator correctly deploys the driver daemonset
// under various scenarios/config options
func TestVGPUManager(t *testing.T) {
	testCases := []struct {
		description   string
		clusterPolicy *gpuv1.ClusterPolicy
		output        map[string]any
	}{
		{
			"Default",
			getVGPUManagerTestInput("default"),
			getVGPUManagerTestOutput("default"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			// Create the kernel module ConfigMap
			if tc.clusterPolicy.Spec.VGPUManager.KernelModuleConfig != nil && tc.clusterPolicy.Spec.VGPUManager.KernelModuleConfig.Name != "" {
				cm := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tc.clusterPolicy.Spec.VGPUManager.KernelModuleConfig.Name,
						Namespace: clusterPolicyController.operatorNamespace,
					},
					Data: map[string]string{
						"nvidia.conf": "# Test vGPU manager kernel module configuration\n",
					},
				}
				err := clusterPolicyController.client.Create(clusterPolicyController.ctx, cm)
				if err != nil {
					t.Fatalf("error creating kernel module ConfigMap: %v", err)
				}
			}

			ds, err := testDaemonsetCommon(t, tc.clusterPolicy, "VGPUManager", tc.output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			if ds == nil {
				return
			}
			driverImage := ""
			driverManagerImage := ""
			for _, initContainer := range ds.Spec.Template.Spec.InitContainers {
				if strings.Contains(initContainer.Name, "k8s-driver-manager") {
					driverManagerImage = initContainer.Image
					break
				}
			}
			for _, container := range ds.Spec.Template.Spec.Containers {
				if strings.Contains(container.Name, "nvidia-vgpu-manager-ctr") {
					driverImage = container.Image
					continue
				}
			}

			require.Equal(t, tc.output["driverImage"], driverImage, "Unexpected configuration for nvidia-vgpu-manager-ctr image")
			require.Equal(t, tc.output["driverManagerImage"], driverManagerImage, "Unexpected configuration for k8s-driver-manager image")

			// cleanup by deleting all kubernetes objects
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}

func TestVGPUManagerAssets(t *testing.T) {
	// Clear any KernelModuleConfig that might have been set by previous tests to avoid missing ConfigMap errors
	clusterPolicyController.singleton.Spec.VGPUManager.KernelModuleConfig = nil

	manifestPath := filepath.Join(cfg.root, vGPUManagerAssetsPath)
	// add manifests
	addState(&clusterPolicyController, manifestPath)

	// create resources
	_, err := clusterPolicyController.step()
	if err != nil {
		t.Errorf("error creating resources: %v", err)
	}
}

// TestOperandToolkitReadinessWaitsForLiveDriver verifies that every operand
// launched through the NVIDIA runtime waits for a live Linux NVIDIA module, or
// the supported WSL2 kernel path, as well as the toolkit status file. The
// module is live only once its sysfs initstate reads "live"; /proc/modules also
// lists a module that is still loading or already unloading.
func TestOperandToolkitReadinessWaitsForLiveDriver(t *testing.T) {
	manifests := []string{
		"assets/gpu-feature-discovery/0500_daemonset.yaml",
		"assets/state-dcgm-exporter/0800_daemonset.yaml",
		"assets/state-dcgm/0400_dcgm.yml",
		"assets/state-device-plugin/0500_daemonset.yaml",
		"assets/state-mig-manager/0600_daemonset.yaml",
		"assets/state-mps-control-daemon/0400_daemonset.yaml",
	}

	for _, manifest := range manifests {
		t.Run(filepath.Base(filepath.Dir(manifest)), func(t *testing.T) {
			buffer, err := os.ReadFile(filepath.Join(cfg.root, manifest))
			require.NoError(t, err)

			ds := appsv1.DaemonSet{}
			ser := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme.Scheme, scheme.Scheme,
				json.SerializerOptions{Yaml: true, Pretty: false, Strict: false})
			_, _, err = ser.Decode(buffer, nil, &ds)
			require.NoError(t, err)

			var args string
			for _, initContainer := range ds.Spec.Template.Spec.InitContainers {
				if initContainer.Name == "toolkit-validation" {
					args = strings.Join(initContainer.Args, " ")
					break
				}
			}
			require.NotEmpty(t, args, "toolkit-validation init container not found")
			expectedGate := "until [ -f /run/nvidia/validations/toolkit-ready ] && { grep -qsx live /sys/module/nvidia/initstate || [ -e /dev/dxg ]; }; do"
			require.True(t, strings.HasPrefix(args, expectedGate),
				"toolkit readiness and a supported live-driver check must gate operand startup")
		})
	}
}

func TestDCGMLivenessProbe(t *testing.T) {
	manifestPath := filepath.Join(cfg.root, "assets/state-dcgm/0400_dcgm.yml")
	buffer, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	ds := appsv1.DaemonSet{}
	ser := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme.Scheme, scheme.Scheme,
		json.SerializerOptions{Yaml: true, Pretty: false, Strict: false})
	_, _, err = ser.Decode(buffer, nil, &ds)
	require.NoError(t, err)
	require.Len(t, ds.Spec.Template.Spec.Containers, 1)

	probe := ds.Spec.Template.Spec.Containers[0].LivenessProbe
	require.NotNil(t, probe)
	require.NotNil(t, probe.Exec)
	require.Len(t, probe.Exec.Command, 3)
	require.Equal(t, []string{"sh", "-c"}, probe.Exec.Command[:2])
	probeCommand := probe.Exec.Command[2]
	require.Contains(t, probeCommand, "/dev/dxg")
	require.Contains(t, probeCommand, "/sys/module/nvidia/initstate")

	var podIPEnv *corev1.EnvVar
	for i := range ds.Spec.Template.Spec.Containers[0].Env {
		if ds.Spec.Template.Spec.Containers[0].Env[i].Name == "DCGM_LIVENESS_POD_IP" {
			podIPEnv = &ds.Spec.Template.Spec.Containers[0].Env[i]
		}
	}
	require.NotNil(t, podIPEnv, "the probe needs the pod IP for a hostengine not bound to localhost")
	require.NotNil(t, podIPEnv.ValueFrom)
	require.NotNil(t, podIPEnv.ValueFrom.FieldRef)
	require.Equal(t, "status.podIP", podIPEnv.ValueFrom.FieldRef.FieldPath)

	// The stub records each call and exits as the hostengine would on
	// localhost or on --host <pod IP>: 0 with NVML loaded, 200 without it,
	// 235 when nothing answers.
	binDir := t.TempDir()
	dcgmiStub := `#!/bin/sh
printf '%s\n' "$*" >> "$DCGMI_TEST_MARKER"
if [ "$*" = "discovery -c" ]; then
	exit "$DCGMI_TEST_LOCAL_RC"
fi
if [ "$*" = "discovery --host $DCGMI_TEST_HOST -c" ]; then
	exit "$DCGMI_TEST_HOST_RC"
fi
exit 64
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "dcgmi"), []byte(dcgmiStub), 0755))

	tests := []struct {
		name          string
		initState     string
		useDXG        bool
		localRC       string
		podIP         string
		wantHost      string
		hostRC        string
		wantSuccess   bool
		wantDiscovery bool
		wantHostCall  bool
	}{
		{
			name:          "live driver without NVML in the hostengine fails",
			initState:     "live\n",
			localRC:       "200",
			wantSuccess:   false,
			wantDiscovery: true,
		},
		{
			name:          "hostengine without NVML fails on the pod IP too",
			initState:     "live\n",
			localRC:       "200",
			podIP:         "10.0.0.12",
			hostRC:        "200",
			wantSuccess:   false,
			wantDiscovery: true,
			wantHostCall:  true,
		},
		{
			name:          "live driver with NVML loaded succeeds",
			initState:     "live\n",
			wantSuccess:   true,
			wantDiscovery: true,
		},
		{
			name:          "absent driver skips discovery",
			localRC:       "200",
			wantSuccess:   true,
			wantDiscovery: false,
		},
		{
			name:          "WSL2 device checks NVML without nvidia module",
			useDXG:        true,
			wantSuccess:   true,
			wantDiscovery: true,
		},
		{
			name:          "hostengine bound to the pod IP only is checked there",
			initState:     "live\n",
			localRC:       "235",
			podIP:         "10.0.0.12",
			wantSuccess:   true,
			wantDiscovery: true,
			wantHostCall:  true,
		},
		{
			name:          "IPv6 pod IP is passed in brackets",
			initState:     "live\n",
			localRC:       "235",
			podIP:         "2001:db8::12",
			wantHost:      "[2001:db8::12]",
			wantSuccess:   true,
			wantDiscovery: true,
			wantHostCall:  true,
		},
		{
			name:          "pod IP without NVML fails",
			initState:     "live\n",
			localRC:       "235",
			podIP:         "10.0.0.12",
			hostRC:        "200",
			wantSuccess:   false,
			wantDiscovery: true,
			wantHostCall:  true,
		},
		{
			name:          "no pod IP and no localhost hostengine fails",
			initState:     "live\n",
			localRC:       "235",
			wantSuccess:   false,
			wantDiscovery: true,
		},
		{
			name:          "NVML on localhost skips the pod IP",
			initState:     "live\n",
			podIP:         "10.0.0.12",
			hostRC:        "200",
			wantSuccess:   true,
			wantDiscovery: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testDir := t.TempDir()
			initStatePath := filepath.Join(testDir, "initstate")
			dxgPath := filepath.Join(testDir, "dxg")
			markerPath := filepath.Join(testDir, "dcgmi-called")
			if tc.initState != "" {
				require.NoError(t, os.WriteFile(initStatePath, []byte(tc.initState), 0600))
			}
			if tc.useDXG {
				require.NoError(t, os.WriteFile(dxgPath, nil, 0600))
			}

			rcOrZero := func(rc string) string {
				if rc == "" {
					return "0"
				}
				return rc
			}
			wantHost := tc.wantHost
			if wantHost == "" {
				wantHost = tc.podIP
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("DCGMI_TEST_LOCAL_RC", rcOrZero(tc.localRC))
			t.Setenv("DCGMI_TEST_HOST_RC", rcOrZero(tc.hostRC))
			t.Setenv("DCGM_LIVENESS_POD_IP", tc.podIP)
			t.Setenv("DCGMI_TEST_HOST", wantHost)
			t.Setenv("DCGMI_TEST_MARKER", markerPath)
			command := strings.ReplaceAll(probeCommand, "/sys/module/nvidia/initstate", initStatePath)
			command = strings.ReplaceAll(command, "/dev/dxg", dxgPath)
			runErr := exec.Command("sh", "-c", command).Run()
			if tc.wantSuccess {
				require.NoError(t, runErr)
			} else {
				require.Error(t, runErr)
			}

			calls, statErr := os.ReadFile(markerPath)
			if !tc.wantDiscovery {
				require.ErrorIs(t, statErr, os.ErrNotExist, "dcgmi discovery should be skipped")
				return
			}
			require.NoError(t, statErr, "dcgmi discovery was not called")
			for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				require.Contains(t, []string{"discovery -c", "discovery --host " + wantHost + " -c"}, call)
			}
			if tc.wantHostCall {
				require.Contains(t, string(calls), "discovery --host "+wantHost+" -c")
			} else {
				require.NotContains(t, string(calls), "--host")
			}
		})
	}
}

func TestMPSControlDaemonSignalTargetMatchesCommand(t *testing.T) {
	manifestPath := filepath.Join(cfg.root, "assets/state-mps-control-daemon/0400_daemonset.yaml")
	buffer, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	ds := appsv1.DaemonSet{}
	ser := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme.Scheme, scheme.Scheme,
		json.SerializerOptions{Yaml: true, Pretty: false, Strict: false})
	_, _, err = ser.Decode(buffer, nil, &ds)
	require.NoError(t, err)

	mpsControlDaemon := findContainerByName(ds.Spec.Template.Spec.Containers, "mps-control-daemon-ctr")
	require.NotNil(t, mpsControlDaemon)
	require.NotEmpty(t, mpsControlDaemon.Command)

	configManager := findContainerByName(ds.Spec.Template.Spec.Containers, "config-manager")
	require.NotNil(t, configManager)

	processToSignal := findEnvVarByName(configManager.Env, "PROCESS_TO_SIGNAL")
	require.NotNil(t, processToSignal)
	require.Equal(t, mpsControlDaemon.Command[0], processToSignal.Value)
}

// TestVGPUDeviceManagerValidationInitContainer verifies that the vGPU Device
// Manager validates the vGPU Manager directly instead of depending on a status
// file produced by the sandbox validator.
func TestVGPUDeviceManagerValidationInitContainer(t *testing.T) {
	manifestPath := filepath.Join(cfg.root, vGPUDeviceManagerAssetsPath, "0600_daemonset.yaml")
	buffer, err := os.ReadFile(manifestPath)
	require.NoError(t, err, "unable to read vGPU Device Manager daemonset asset")

	ds := appsv1.DaemonSet{}
	ser := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme.Scheme, scheme.Scheme,
		json.SerializerOptions{Yaml: true, Pretty: false, Strict: false})
	_, _, err = ser.Decode(buffer, nil, &ds)
	require.NoError(t, err, "unable to decode vGPU Device Manager daemonset asset")

	var initCtr *corev1.Container
	for i := range ds.Spec.Template.Spec.InitContainers {
		if ds.Spec.Template.Spec.InitContainers[i].Name == "vgpu-manager-validation" {
			initCtr = &ds.Spec.Template.Spec.InitContainers[i]
			break
		}
	}
	require.NotNil(t, initCtr, "vgpu-manager-validation init container not found")

	require.Equal(t, []string{"sh", "-c"}, initCtr.Command)
	require.Equal(t, []string{"nvidia-validator"}, initCtr.Args)

	withWait := findEnvVarByName(initCtr.Env, "WITH_WAIT")
	require.NotNil(t, withWait)
	require.Equal(t, "true", withWait.Value)
	component := findEnvVarByName(initCtr.Env, "COMPONENT")
	require.NotNil(t, component)
	require.Equal(t, "vgpu-manager", component.Value)

	nodeName := findEnvVarByName(initCtr.Env, "NODE_NAME")
	require.NotNil(t, nodeName)
	require.NotNil(t, nodeName.ValueFrom)
	require.NotNil(t, nodeName.ValueFrom.FieldRef)
	require.Equal(t, "spec.nodeName", nodeName.ValueFrom.FieldRef.FieldPath)

	require.NotNil(t, initCtr.SecurityContext)
	require.NotNil(t, initCtr.SecurityContext.SELinuxOptions)
	require.Equal(t, "s0", initCtr.SecurityContext.SELinuxOptions.Level)

	hostRoot := findVolumeMountByName(initCtr.VolumeMounts, "host-root")
	require.NotNil(t, hostRoot)
	require.Equal(t, "/host", hostRoot.MountPath)
	require.True(t, hostRoot.ReadOnly)
	require.NotNil(t, hostRoot.MountPropagation)
	require.Equal(t, corev1.MountPropagationHostToContainer, *hostRoot.MountPropagation)

	driverInstallDir := findVolumeMountByName(initCtr.VolumeMounts, "driver-install-dir")
	require.NotNil(t, driverInstallDir)
	require.Equal(t, "/run/nvidia/driver", driverInstallDir.MountPath)
	require.True(t, driverInstallDir.ReadOnly)
	require.NotNil(t, driverInstallDir.MountPropagation)
	require.Equal(t, corev1.MountPropagationHostToContainer, *driverInstallDir.MountPropagation)

	validations := findVolumeMountByName(initCtr.VolumeMounts, "run-nvidia-validations")
	require.NotNil(t, validations)
	require.Equal(t, "/run/nvidia/validations", validations.MountPath)
	require.NotNil(t, validations.MountPropagation)
	require.Equal(t, corev1.MountPropagationBidirectional, *validations.MountPropagation)
}

func findEnvVarByName(envVars []corev1.EnvVar, name string) *corev1.EnvVar {
	for i := range envVars {
		if envVars[i].Name == name {
			return &envVars[i]
		}
	}
	return nil
}

func findVolumeMountByName(volumeMounts []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range volumeMounts {
		if volumeMounts[i].Name == name {
			return &volumeMounts[i]
		}
	}
	return nil
}

// getSandboxDevicePluginTestInput return a ClusterPolicy instance for a particular
// device plugin test case. This function will grow as new test cases are added
func getSandboxDevicePluginTestInput(testCase string) *gpuv1.ClusterPolicy {
	cp := clusterPolicy.DeepCopy()

	// Until we create sample ClusterPolicies that have all fields
	// set, hardcode some default values:
	cp.Spec.SandboxWorkloads.Mode = "kubevirt"
	cp.Spec.SandboxDevicePlugin.Repository = "nvcr.io/nvidia"
	cp.Spec.SandboxDevicePlugin.Image = "kubevirt-device-plugin"
	cp.Spec.SandboxDevicePlugin.Version = "v1.1.0"
	clusterPolicyController.sandboxEnabled = true
	cp.Spec.SandboxDevicePlugin.ImagePullSecrets = []string{"ngc-secret"}

	cp.Spec.Validator.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.Validator.Image = "gpu-operator-validator"
	cp.Spec.Validator.Version = "v1.11.0"
	cp.Spec.Validator.ImagePullSecrets = []string{"ngc-secret"}

	switch testCase {
	case "default":
		// Do nothing
	default:
		return nil
	}

	return cp
}

// getSandboxDevicePluginTestOutput returns a map containing expected output for
// driver test case. This function will grow as new test cases are added
func getSandboxDevicePluginTestOutput(testCase string) map[string]any {
	// default output
	output := map[string]any{
		"numDaemonsets":   1,
		"image":           "nvcr.io/nvidia/kubevirt-device-plugin:v1.1.0",
		"imagePullSecret": "ngc-secret",
	}

	switch testCase {
	case "default":
		// Do nothing
	default:
		return nil
	}

	return output
}

// TestSandboxDevicePlugin tests that the GPU Operator correctly deploys the sandbox-device-plugin
// daemonset under various scenarios/config options
func TestSandboxDevicePlugin(t *testing.T) {
	testCases := []struct {
		description   string
		clusterPolicy *gpuv1.ClusterPolicy
		output        map[string]any
	}{
		{
			"Default",
			getSandboxDevicePluginTestInput("default"),
			getSandboxDevicePluginTestOutput("default"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ds, err := testDaemonsetCommon(t, tc.clusterPolicy, "SandboxDevicePlugin", tc.output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			if ds == nil {
				return
			}

			image := ""
			for _, container := range ds.Spec.Template.Spec.Containers {
				if strings.Contains(container.Name, "nvidia-sandbox-device-plugin-ctr") {
					image = container.Image
					continue
				}
			}

			require.Equal(t, tc.output["image"], image, "Unexpected configuration for nvidia-sandbox-device-plugin-ctr image")

			// cleanup by deleting all kubernetes objects
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}

func TestSandboxDevicePluginAssets(t *testing.T) {
	manifestPath := filepath.Join(cfg.root, sandboxDevicePluginAssetsPath)
	// add manifests
	addState(&clusterPolicyController, manifestPath)

	// create resources
	_, err := clusterPolicyController.step()
	if err != nil {
		t.Errorf("error creating resources: %v", err)
	}
}

// getKataDevicePluginTestInput returns a ClusterPolicy instance for a particular
// kata device plugin test case. Kata device plugin is implied when sandboxWorkloads.mode is "kata".
func getKataDevicePluginTestInput(testCase string) *gpuv1.ClusterPolicy {
	cp := clusterPolicy.DeepCopy()

	cp.Spec.KataSandboxDevicePlugin.Repository = "nvcr.io/nvidia"
	cp.Spec.KataSandboxDevicePlugin.Image = "kata-gpu-device-plugin"
	cp.Spec.KataSandboxDevicePlugin.Version = "v0.0.1"
	clusterPolicyController.sandboxEnabled = true
	cp.Spec.SandboxWorkloads.Enabled = boolTrue
	cp.Spec.SandboxWorkloads.Mode = "kata"
	cp.Spec.KataSandboxDevicePlugin.Enabled = boolTrue
	cp.Spec.KataSandboxDevicePlugin.ImagePullSecrets = []string{"ngc-secret"}

	cp.Spec.Validator.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.Validator.Image = "gpu-operator-validator"
	cp.Spec.Validator.Version = "v1.11.0"
	cp.Spec.Validator.ImagePullSecrets = []string{"ngc-secret"}

	switch testCase {
	case "default":
		// Do nothing
	default:
		return nil
	}

	return cp
}

// getKataDevicePluginTestOutput returns a map containing expected output for
// kata device plugin test case.
func getKataDevicePluginTestOutput(testCase string) map[string]any {
	output := map[string]any{
		"numDaemonsets":   1,
		"image":           "nvcr.io/nvidia/kata-gpu-device-plugin:v0.0.1",
		"imagePullSecret": "ngc-secret",
	}

	switch testCase {
	case "default":
		// Do nothing
	default:
		return nil
	}

	return output
}

// TestKataDevicePlugin tests that the GPU Operator correctly deploys the kata-device-plugin
// daemonset when sandboxWorkloads.mode is "kata".
func TestKataDevicePlugin(t *testing.T) {
	testCases := []struct {
		description   string
		clusterPolicy *gpuv1.ClusterPolicy
		output        map[string]any
	}{
		{
			"Default",
			getKataDevicePluginTestInput("default"),
			getKataDevicePluginTestOutput("default"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ds, err := testDaemonsetCommon(t, tc.clusterPolicy, "KataDevicePlugin", tc.output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			if ds == nil {
				return
			}

			image := ""
			for _, container := range ds.Spec.Template.Spec.Containers {
				if strings.Contains(container.Name, "nvidia-kata-sandbox-device-plugin-ctr") {
					image = container.Image
					continue
				}
			}

			require.Equal(t, tc.output["image"], image, "Unexpected configuration for nvidia-kata-sandbox-device-plugin-ctr image")

			// cleanup by deleting all kubernetes objects
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}

func TestKataDevicePluginAssets(t *testing.T) {
	manifestPath := filepath.Join(cfg.root, kataDevicePluginAssetsPath)
	// add manifests
	addState(&clusterPolicyController, manifestPath)

	// create resources
	_, err := clusterPolicyController.step()
	if err != nil {
		t.Errorf("error creating resources: %v", err)
	}
}

// getDCGMExporterTestInput return a ClusterPolicy instance for a particular
// dcgm-exporter test case.
func getDCGMExporterTestInput(testCase string) *gpuv1.ClusterPolicy {
	cp := clusterPolicy.DeepCopy()

	// Set some default values
	cp.Spec.DCGMExporter.Repository = "nvcr.io/nvidia/k8s"
	cp.Spec.DCGMExporter.Image = "dcgm-exporter"
	cp.Spec.DCGMExporter.Version = "3.3.0-3.2.0-ubuntu22.04"
	cp.Spec.DCGMExporter.ImagePullSecrets = []string{"ngc-secret"}

	cp.Spec.Validator.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.Validator.Image = "gpu-operator-validator"
	cp.Spec.Validator.Version = "v23.9.2"
	cp.Spec.Validator.ImagePullSecrets = []string{"ngc-secret"}

	switch testCase {
	case "default":
		// Do nothing
	case "standalone-dcgm":
		dcgmEnabled := true
		cp.Spec.DCGM.Enabled = &dcgmEnabled
	case "pod-labels-enabled":
		cp.Spec.DCGMExporter.EnablePodLabels = new(true)
	case "pod-uid-enabled":
		cp.Spec.DCGMExporter.EnablePodUID = new(true)
	case "pod-labels-env":
		cp.Spec.DCGMExporter.Env = []gpuv1.EnvVar{
			{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"},
		}
	case "metadata-overrides":
		cp.Spec.DCGMExporter.EnablePodUID = new(true)
		cp.Spec.DCGMExporter.Env = []gpuv1.EnvVar{
			{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "1"},
			{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID", Value: "false"},
			{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "false"},
		}
	case "configmap-data-env":
		cp.Spec.DCGMExporter.Env = []gpuv1.EnvVar{
			{Name: "DCGM_EXPORTER_CONFIGMAP_DATA", Value: "gpu-operator:custom-metrics"},
		}
	default:
		return nil
	}

	return cp
}

// getDCGMExporterTestOutput returns a map containing expected output for
// dcgm-exporter test case.
func getDCGMExporterTestOutput(testCase string) map[string]any {
	// default output
	output := map[string]any{
		"numDaemonsets":     1,
		"dcgmExporterImage": "nvcr.io/nvidia/k8s/dcgm-exporter:3.3.0-3.2.0-ubuntu22.04",
		"imagePullSecret":   "ngc-secret",
		"clusterRoleExists": false,
		"automountToken":    false,
	}

	switch testCase {
	case "default":
		output["env"] = map[string]string{}
	case "standalone-dcgm":
		output["env"] = map[string]string{
			"DCGM_REMOTE_HOSTENGINE_INFO": "nvidia-dcgm:5555",
		}
	case "pod-labels-enabled":
		output["env"] = map[string]string{
			"DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS": "true",
		}
		output["clusterRoleExists"] = true
		output["automountToken"] = true
	case "pod-uid-enabled":
		output["env"] = map[string]string{
			"DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID": "true",
		}
		output["clusterRoleExists"] = true
		output["automountToken"] = true
	case "pod-labels-env":
		output["env"] = map[string]string{
			"DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS": "true",
		}
		output["clusterRoleExists"] = true
		output["automountToken"] = true
	case "metadata-overrides":
		output["env"] = map[string]string{
			"DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS": "false",
			"DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID":    "false",
		}
	case "configmap-data-env":
		output["env"] = map[string]string{
			"DCGM_EXPORTER_CONFIGMAP_DATA": "gpu-operator:custom-metrics",
		}
		output["automountToken"] = true
	default:
		return nil
	}

	return output
}

func TestDCGMExporterAccessOverrides(t *testing.T) {
	const uid = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID"
	const config = "DCGM_EXPORTER_CONFIGMAP_DATA"
	disabled := []gpuv1.EnvVar{{Name: config, Value: "ns:metrics"}, {Name: config, Value: "none"}}

	for name, tc := range map[string]struct {
		env              []gpuv1.EnvVar
		args             []string
		uid, pods, token bool
	}{
		"file can still enable labels": {
			uid: true, args: []string{"--config-file=/exporter.yaml", "--kubernetes-enable-pod-uid=false"},
			pods: true, token: true,
		},
		"file selected by env with explicit access": {
			uid: true, env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/exporter.yaml"}},
			args: []string{"--kubernetes-enable-pod-uid=false"}, pods: true, token: true,
		},
		"expanded flag enables Pod reads": {
			env:  []gpuv1.EnvVar{{Name: "FEATURE", Value: "pod-labels"}},
			args: []string{"--kubernetes-enable-$(FEATURE)"}, pods: true, token: true,
		},
		"escaped reference is not expanded twice": {
			env:  []gpuv1.EnvVar{{Name: "YES", Value: "true"}, {Name: "VALUE", Value: "$$(YES)"}},
			args: []string{"--kubernetes-enable-pod-labels=$(VALUE)"},
		},
		"positional argument ends flag parsing": {
			uid: true, args: []string{"--debug", "true", "--kubernetes=false"}, pods: true, token: true,
		},
		"separate option value keeps flag parsing active": {
			uid: true, args: []string{"--collect-interval", "1000", "--kubernetes=false"},
		},
		"expanded positional argument cannot enable Pod reads": {
			env:  []gpuv1.EnvVar{{Name: "ARG", Value: "positional"}},
			args: []string{"$(ARG)", "--kubernetes-enable-pod-uid"},
		},
		"Kubernetes disabled by environment": {
			uid: true, env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_KUBERNETES", Value: "false"}},
		},
		"Kubernetes disabled by flag despite pod labels": {
			args: []string{"--kubernetes-enable-pod-labels", "--kubernetes=false"},
		},
		"ConfigMap still needs a token with Kubernetes enrichment off": {
			uid: true, env: disabled[:1], args: []string{"-k=false"}, token: true,
		},
		"file alone does not authorize Pod reads": {args: []string{"--config-file=/exporter.yaml"}},
		"both features explicitly disabled": {
			uid: true, args: []string{"--config-file", "/exporter.yaml", "--kubernetes-enable-pod-uid=false", "--kubernetes-enable-pod-labels=false"},
		},
		"last ConfigMap value disables token": {env: disabled},
		"ConfigMap argument":                  {env: disabled, args: []string{"--configmap-data=ns:metrics"}, token: true},
		"disabled ConfigMap argument":         {env: disabled[:1], args: []string{"-m=none"}},
		"ConfigMap alias":                     {env: disabled, args: []string{"-m", "ns:metrics"}, token: true},
		"UID argument":                        {uid: true, env: []gpuv1.EnvVar{{Name: uid, Value: "false"}}, args: []string{"--kubernetes-enable-pod-uid=true"}, pods: true, token: true},
		"expanded UID":                        {uid: true, env: []gpuv1.EnvVar{{Name: uid, Value: "$(DCGM_EXPORTER_KUBERNETES)"}}, pods: true, token: true},
		"disabled by argument":                {uid: true, args: []string{"--kubernetes-enable-pod-uid=false"}},
		"explicit label flag":                 {args: []string{"--kubernetes-enable-pod-labels", "--kubernetes-pod-label-allowlist-regex=^app$"}, pods: true, token: true},
		"unresolved reference":                {env: []gpuv1.EnvVar{{Name: uid, Value: "$(UNKNOWN)"}}},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.ClusterPolicySpec{DCGMExporter: gpuv1.DCGMExporterSpec{
				Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
				EnablePodUID: &tc.uid, Env: tc.env, Args: tc.args,
			}}
			ds := NewDaemonset().WithContainer(corev1.Container{Name: "dcgm-exporter"})
			ds.Spec.Template.Spec.AutomountServiceAccountToken = new(false)
			require.NoError(t, TransformDCGMExporter(ds.DaemonSet, spec, ClusterPolicyController{runtime: gpuv1.Containerd, logger: ctrl.Log.WithName("test")}))
			require.Equal(t, tc.pods, isRBACEnabled("nvidia-dcgm-exporter-read-pods", spec))
			require.Equal(t, &tc.token, ds.Spec.Template.Spec.AutomountServiceAccountToken)
		})
	}
}

// TestDCGMExporter tests that the GPU Operator correctly deploys the dcgm-exporter daemonset
// under various scenarios/config options
func TestDCGMExporter(t *testing.T) {
	testCases := []struct {
		description   string
		clusterPolicy *gpuv1.ClusterPolicy
		output        map[string]any
	}{
		{
			"Default",
			getDCGMExporterTestInput("default"),
			getDCGMExporterTestOutput("default"),
		},
		{
			"StandalongDCGM",
			getDCGMExporterTestInput("standalone-dcgm"),
			getDCGMExporterTestOutput("standalone-dcgm"),
		},
		{
			"PodLabelsEnabled",
			getDCGMExporterTestInput("pod-labels-enabled"),
			getDCGMExporterTestOutput("pod-labels-enabled"),
		},
		{
			"PodUIDEnabled",
			getDCGMExporterTestInput("pod-uid-enabled"),
			getDCGMExporterTestOutput("pod-uid-enabled"),
		},
		{
			"PodLabelsViaEnv",
			getDCGMExporterTestInput("pod-labels-env"),
			getDCGMExporterTestOutput("pod-labels-env"),
		},
		{
			"MetadataOverrides",
			getDCGMExporterTestInput("metadata-overrides"),
			getDCGMExporterTestOutput("metadata-overrides"),
		},
		{
			"ConfigMapDataViaEnv",
			getDCGMExporterTestInput("configmap-data-env"),
			getDCGMExporterTestOutput("configmap-data-env"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ds, err := testDaemonsetCommon(t, tc.clusterPolicy, "DCGMExporter", tc.output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			if ds == nil {
				return
			}

			// dcgm-exporter is shared with the DRA stack, but the mode gate resolving
			// per-node ownership is rendered only once a GPUCluster exists.
			require.Equal(t, "true", ds.Spec.Template.Spec.NodeSelector["nvidia.com/gpu.deploy.dcgm-exporter"])
			require.NotContains(t, ds.Spec.Template.Spec.NodeSelector, "nvidia.com/gpu-operator.resource-allocation.mode")

			dcgmExporterImage := ""
			for _, container := range ds.Spec.Template.Spec.Containers {
				if container.Name == "nvidia-dcgm-exporter" {
					dcgmExporterImage = container.Image
					break
				}
			}
			for key, value := range tc.output["env"].(map[string]string) {
				require.Equal(t, value, getContainerEnv(&ds.Spec.Template.Spec.Containers[0], key), "unexpected value for env var %s on daemonset nvidia-dcgm-exporter", key)
			}

			// A slow start gets up to 5 minutes before the liveness probe applies.
			startupProbe := ds.Spec.Template.Spec.Containers[0].StartupProbe
			require.NotNil(t, startupProbe, "dcgm-exporter must have a startup probe")
			require.NotNil(t, startupProbe.HTTPGet)
			require.Equal(t, "/health", startupProbe.HTTPGet.Path)
			require.Equal(t, int32(5), startupProbe.PeriodSeconds)
			require.Equal(t, int32(60), startupProbe.FailureThreshold)

			// Liveness and readiness start once the startup probe succeeds, so a
			// delay would only hold back a pod that is already serving.
			require.Zero(t, ds.Spec.Template.Spec.Containers[0].LivenessProbe.InitialDelaySeconds)
			require.Zero(t, ds.Spec.Template.Spec.Containers[0].ReadinessProbe.InitialDelaySeconds)

			// Verify cluster-scoped RBAC and SA token mount match the feature toggle.
			clusterRoleKey := client.ObjectKey{Name: "nvidia-dcgm-exporter-read-pods"}
			clusterRole := &rbacv1.ClusterRole{}
			clusterRoleGetErr := clusterPolicyController.client.Get(context.Background(), clusterRoleKey, clusterRole)
			clusterRoleBinding := &rbacv1.ClusterRoleBinding{}
			clusterRoleBindingGetErr := clusterPolicyController.client.Get(context.Background(), clusterRoleKey, clusterRoleBinding)
			if tc.output["clusterRoleExists"].(bool) {
				require.NoError(t, clusterRoleGetErr, "ClusterRole should exist when pod metadata enrichment is enabled")
				require.NoError(t, clusterRoleBindingGetErr, "ClusterRoleBinding should exist when pod metadata enrichment is enabled")
			} else {
				require.True(t, apierrors.IsNotFound(clusterRoleGetErr), "ClusterRole should not exist when pod metadata enrichment is disabled (got err=%v)", clusterRoleGetErr)
				require.True(t, apierrors.IsNotFound(clusterRoleBindingGetErr), "ClusterRoleBinding should not exist when pod metadata enrichment is disabled (got err=%v)", clusterRoleBindingGetErr)
			}

			require.NotNil(t, ds.Spec.Template.Spec.AutomountServiceAccountToken, "AutomountServiceAccountToken should always be set explicitly")
			require.Equal(t, tc.output["automountToken"].(bool), *ds.Spec.Template.Spec.AutomountServiceAccountToken,
				"unexpected AutomountServiceAccountToken on daemonset nvidia-dcgm-exporter")

			require.Equal(t, tc.output["dcgmExporterImage"], dcgmExporterImage, "Unexpected configuration for dcgm-exporter image")

			// cleanup by deleting all kubernetes objects
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}

func TestGetSanitizedKernelVersion(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"5.14.0-427.37.1.el9_4.aarch64_64k", "5.14.0-427.37.1.el9.4"},
		{"5.14.0-427.37.1.el9_4.aarch64", "5.14.0-427.37.1.el9.4"},
		{"5.14.0-427.37.1.el9_4.x86_64_64k", "5.14.0-427.37.1.el9.4"},
		{"5.14.0-427.37.1.el9_4.x86_64", "5.14.0-427.37.1.el9.4"},
	}

	for _, test := range tests {
		result := getSanitizedKernelVersion(test.input)
		require.NotEmpty(t, result)
		require.Equal(t, test.expected, result)
	}
}

func TestServiceMonitor(t *testing.T) {
	const (
		testNamespace      = "test-namespace"
		testServiceMonitor = "test-service-monitor"
		filledNamespace    = "FILLED BY THE OPERATOR"
	)

	// Create scheme with required types
	scheme := runtime.NewScheme()
	require.NoError(t, promv1.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	serviceMonitor := promv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: testServiceMonitor, Labels: map[string]string{}},
		Spec: promv1.ServiceMonitorSpec{
			NamespaceSelector: promv1.NamespaceSelector{MatchNames: []string{filledNamespace}},
			Endpoints:         []promv1.Endpoint{{}},
		},
	}

	// Create controller with given spec and state
	newController := func(k8s client.Client, scheme *runtime.Scheme, spec gpuv1.ClusterPolicySpec, state string) ClusterPolicyController {
		clusterPolicy := &gpuv1.ClusterPolicy{Spec: spec}
		resources := []Resources{{ServiceMonitor: serviceMonitor}}

		return ClusterPolicyController{
			client:            k8s,
			ctx:               context.Background(),
			singleton:         clusterPolicy,
			scheme:            scheme,
			operatorNamespace: testNamespace,
			resources:         resources,
			stateNames:        []string{state},
			idx:               0,
			logger:            ctrl.Log.WithName("test"),
		}
	}

	// CRD object for tests that need ServiceMonitor CRD present
	serviceMonitorCRD := &apiextensionsv1.CustomResourceDefinition{
		TypeMeta:   metav1.TypeMeta{Kind: "CustomResourceDefinition"},
		ObjectMeta: metav1.ObjectMeta{Name: consts.ServiceMonitorCRDName},
	}

	tests := []struct {
		description            string
		stateName              string
		k8sObjects             []client.Object
		clusterPolicySpec      gpuv1.ClusterPolicySpec
		expectedState          gpuv1.State
		expectedServiceMonitor *promv1.ServiceMonitor
	}{
		{
			description: "dcgm-exporter disabled, CRD missing -> Ready",
			stateName:   "state-dcgm-exporter",
			k8sObjects:  nil,
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{Enabled: new(false)},
			},
			expectedState:          gpuv1.Ready,
			expectedServiceMonitor: nil,
		},
		{
			description: "dcgm-exporter SM explicitly enabled, CRD missing -> Ready (skip gracefully)",
			stateName:   "state-dcgm-exporter",
			k8sObjects:  nil,
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled:        new(true),
					ServiceMonitor: &gpuv1.DCGMExporterServiceMonitorConfig{Enabled: new(true)},
				},
			},
			expectedState:          gpuv1.Ready,
			expectedServiceMonitor: nil,
		},
		{
			description: "dcgm-exporter SM nil config, CRD missing -> Ready (cleanup path; CRD absent)",
			stateName:   "state-dcgm-exporter",
			k8sObjects:  nil,
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled: new(true),
				},
			},
			expectedState:          gpuv1.Ready,
			expectedServiceMonitor: nil,
		},
		{
			description: "dcgm-exporter SM provided but Enabled nil, CRD missing -> Ready (skip cleanup)",
			stateName:   "state-dcgm-exporter",
			k8sObjects:  nil,
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled:        new(true),
					ServiceMonitor: &gpuv1.DCGMExporterServiceMonitorConfig{},
				},
			},
			expectedState:          gpuv1.Ready,
			expectedServiceMonitor: nil,
		},
		{
			description: "dcgm-exporter SM provided but Enabled nil, CRD present -> Disabled (default false)",
			stateName:   "state-dcgm-exporter",
			k8sObjects:  []client.Object{serviceMonitorCRD},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled:        new(true),
					ServiceMonitor: &gpuv1.DCGMExporterServiceMonitorConfig{},
				},
			},
			expectedState:          gpuv1.Disabled,
			expectedServiceMonitor: nil,
		},
		{
			description: "dcgm-exporter SM disabled, CRD present -> Disabled (delete if exists)",
			stateName:   "state-dcgm-exporter",
			k8sObjects: []client.Object{serviceMonitorCRD, &promv1.ServiceMonitor{
				ObjectMeta: metav1.ObjectMeta{Name: testServiceMonitor, Namespace: testNamespace},
			}},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled:        new(true),
					ServiceMonitor: &gpuv1.DCGMExporterServiceMonitorConfig{Enabled: new(false)},
				},
			},
			expectedState:          gpuv1.Disabled,
			expectedServiceMonitor: nil,
		},
		{
			description:            "operator-metrics, CRD missing -> Ready (ignore create)",
			stateName:              "state-operator-metrics",
			k8sObjects:             nil,
			clusterPolicySpec:      gpuv1.ClusterPolicySpec{},
			expectedState:          gpuv1.Ready,
			expectedServiceMonitor: nil,
		},
		{
			description: "node-status-exporter disabled, CRD present -> Disabled",
			stateName:   "state-node-status-exporter",
			k8sObjects:  []client.Object{serviceMonitorCRD},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				NodeStatusExporter: gpuv1.NodeStatusExporterSpec{Enabled: new(false)},
			},
			expectedState:          gpuv1.Disabled,
			expectedServiceMonitor: nil,
		},
		{
			description:       "operator-metrics SM nil config, CRD present -> Ready with defaults",
			stateName:         "state-operator-metrics",
			k8sObjects:        []client.Object{serviceMonitorCRD},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{},
			expectedState:     gpuv1.Ready,
			expectedServiceMonitor: &promv1.ServiceMonitor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service-monitor",
					Namespace: "test-namespace",
					Labels:    nil,
				},
				Spec: promv1.ServiceMonitorSpec{
					NamespaceSelector: promv1.NamespaceSelector{MatchNames: []string{"test-namespace"}},
					Endpoints:         []promv1.Endpoint{{}},
				},
			},
		},
		{
			description: "operator-metrics SM enabled, CRD present -> Ready and applies edits",
			stateName:   "state-operator-metrics",
			k8sObjects:  []client.Object{serviceMonitorCRD},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				Operator: gpuv1.OperatorSpec{
					Metrics: gpuv1.OperatorMetricsSpec{
						ServiceMonitor: &gpuv1.ServiceMonitorConfig{
							Enabled:          new(true),
							Interval:         promv1.Duration("30s"),
							HonorLabels:      new(true),
							AdditionalLabels: map[string]string{"custom": "label"},
							Relabelings:      []*promv1.RelabelConfig{{Action: "drop"}},
						},
					},
				},
			},
			expectedState: gpuv1.Ready,
			expectedServiceMonitor: &promv1.ServiceMonitor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service-monitor",
					Namespace: "test-namespace",
					Labels:    map[string]string{"custom": "label"},
				},
				Spec: promv1.ServiceMonitorSpec{
					NamespaceSelector: promv1.NamespaceSelector{MatchNames: []string{"test-namespace"}},
					Endpoints: []promv1.Endpoint{{
						Interval:    promv1.Duration("30s"),
						HonorLabels: true,
						RelabelConfigs: []promv1.RelabelConfig{{
							Action: "drop",
						}},
					}},
				},
			},
		},
		{
			description: "dcgm-exporter SM enabled, CRD present -> Ready and applies edits",
			stateName:   "state-dcgm-exporter",
			k8sObjects:  []client.Object{serviceMonitorCRD},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled: new(true),
					ServiceMonitor: &gpuv1.DCGMExporterServiceMonitorConfig{
						Enabled:          new(true),
						Interval:         promv1.Duration("15s"),
						ScrapeTimeout:    promv1.Duration("10s"),
						HonorLabels:      new(true),
						AdditionalLabels: map[string]string{"a": "b"},
						Relabelings:      []*promv1.RelabelConfig{{Action: "keep"}},
						MetricRelabelings: []*promv1.RelabelConfig{{
							Action:       "replace",
							Regex:        "(.+)",
							SourceLabels: []promv1.LabelName{"exported_namespace"},
							TargetLabel:  "namespace",
						}},
					},
				},
			},
			expectedState: gpuv1.Ready,
			expectedServiceMonitor: &promv1.ServiceMonitor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service-monitor",
					Namespace: "test-namespace",
					Labels:    map[string]string{"a": "b"},
				},
				Spec: promv1.ServiceMonitorSpec{
					NamespaceSelector: promv1.NamespaceSelector{MatchNames: []string{"test-namespace"}},
					Endpoints: []promv1.Endpoint{{
						Interval:      promv1.Duration("15s"),
						ScrapeTimeout: promv1.Duration("10s"),
						HonorLabels:   true,
						RelabelConfigs: []promv1.RelabelConfig{{
							Action: "keep",
						}},
						MetricRelabelConfigs: []promv1.RelabelConfig{{
							Action:       "replace",
							Regex:        "(.+)",
							SourceLabels: []promv1.LabelName{"exported_namespace"},
							TargetLabel:  "namespace",
						}},
					}},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tc.k8sObjects...).
				Build()

			controller := newController(k8sClient, scheme, tc.clusterPolicySpec, tc.stateName)

			// Calls the actual ServiceMonitor function under test and validates the state
			state, err := ServiceMonitor(controller)

			require.NoError(t, err)
			require.Equal(t, tc.expectedState, state)

			found := &promv1.ServiceMonitor{}
			err = k8sClient.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testServiceMonitor}, found)
			if tc.expectedServiceMonitor == nil {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)

			require.Equal(t, tc.expectedServiceMonitor.Name, found.Name)
			require.Equal(t, tc.expectedServiceMonitor.Namespace, found.Namespace)
			require.Equal(t, tc.expectedServiceMonitor.Labels, found.Labels)
			require.Equal(t, tc.expectedServiceMonitor.Spec, found.Spec)
		})
	}
}

func TestService(t *testing.T) {
	const (
		testNamespace = "test-namespace"
		testService   = "nvidia-dcgm-exporter"
	)

	// Helper to create scheme with required types
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	// Template Service
	service := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: testService},
		Spec:       corev1.ServiceSpec{},
	}

	// Helper to create controller with given spec
	newController := func(k8s client.Client, scheme *runtime.Scheme, spec gpuv1.ClusterPolicySpec) ClusterPolicyController {
		clusterPolicy := &gpuv1.ClusterPolicy{Spec: spec}
		resources := []Resources{{Service: service}}
		return ClusterPolicyController{
			client:            k8s,
			ctx:               context.Background(),
			singleton:         clusterPolicy,
			scheme:            scheme,
			operatorNamespace: testNamespace,
			resources:         resources,
			stateNames:        []string{"state-dcgm-exporter"},
			idx:               0,
			logger:            ctrl.Log.WithName("test"),
		}
	}

	localPolicy := corev1.ServiceInternalTrafficPolicyLocal

	tests := []struct {
		description       string
		k8sObjects        []client.Object
		clusterPolicySpec gpuv1.ClusterPolicySpec
		expectedState     gpuv1.State
		expectService     bool
		expectedType      corev1.ServiceType
		expectedPolicy    *corev1.ServiceInternalTrafficPolicy
	}{
		{
			description: "create and preprocess",
			k8sObjects:  nil,
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled: new(true),
					ServiceSpec: &gpuv1.DCGMExporterServiceConfig{
						Type:                  corev1.ServiceTypeNodePort,
						InternalTrafficPolicy: &localPolicy,
					},
				},
			},
			expectedState:  gpuv1.Ready,
			expectService:  true,
			expectedType:   corev1.ServiceTypeNodePort,
			expectedPolicy: &localPolicy,
		},
		{
			description: "update Service type and internal traffic policy",
			k8sObjects: []client.Object{&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: testService, Namespace: testNamespace},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeClusterIP,
					ClusterIP: "10.0.0.42",
				},
			}},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{
					Enabled: new(true),
					ServiceSpec: &gpuv1.DCGMExporterServiceConfig{
						Type:                  corev1.ServiceTypeNodePort,
						InternalTrafficPolicy: &localPolicy,
					},
				},
			},
			expectedState:  gpuv1.Ready,
			expectService:  true,
			expectedType:   corev1.ServiceTypeNodePort,
			expectedPolicy: &localPolicy,
		},
		{
			description: "disabled deletes and returns Disabled",
			k8sObjects: []client.Object{&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: testService, Namespace: testNamespace},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeClusterIP,
					ClusterIP: "10.0.0.42",
				},
			}},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				DCGMExporter: gpuv1.DCGMExporterSpec{Enabled: new(false)},
			},
			expectedState: gpuv1.Disabled,
			expectService: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tc.k8sObjects...).
				Build()

			controller := newController(k8sClient, scheme, tc.clusterPolicySpec)

			state, err := Service(controller)
			require.NoError(t, err)
			require.Equal(t, tc.expectedState, state)

			found := &corev1.Service{}
			err = k8sClient.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testService}, found)
			if !tc.expectService {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expectedType, found.Spec.Type)
			if tc.expectedPolicy != nil {
				require.NotNil(t, found.Spec.InternalTrafficPolicy)
				require.Equal(t, *tc.expectedPolicy, *found.Spec.InternalTrafficPolicy)
			}
		})
	}
}

func TestCertConfigPathMap(t *testing.T) {
	expectedPaths := map[string]string{
		"centos":   "/etc/pki/ca-trust/extracted/pem",
		"debian":   "/usr/local/share/ca-certificates",
		"ubuntu":   "/usr/local/share/ca-certificates",
		"rhcos":    "/etc/pki/ca-trust/extracted/pem",
		"rhel":     "/etc/pki/ca-trust/extracted/pem",
		"sles":     "/etc/pki/trust/anchors",
		"sl-micro": "/etc/pki/trust/anchors",
	}

	for os, expectedPath := range expectedPaths {
		path, ok := CertConfigPathMap[os]
		require.True(t, ok, "OS %s not found in CertConfigPathMap", os)
		require.Equal(t, expectedPath, path, "Incorrect path for OS %s", os)
	}
}

func TestRepoConfigPathMap(t *testing.T) {
	expected := map[string]string{
		"ubuntu":   "/etc/apt/sources.list.d",
		"rhcos":    "/etc/yum.repos.d",
		"rhel":     "/etc/yum.repos.d",
		"sles":     "/etc/zypp/repos.d",
		"sl-micro": "/etc/zypp/repos.d",
	}

	for os, path := range expected {
		val, ok := RepoConfigPathMap[os]
		require.True(t, ok, "Expected %s to be in RepoConfigPathMap", os)
		require.Equal(t, path, val, "Expected path for %s to be %s", os, path)
	}
}

func TestRuntimeClasses(t *testing.T) {
	const (
		testNamespace = "test-namespace"
	)

	// Create scheme with required types
	scheme := runtime.NewScheme()
	require.NoError(t, nodev1.AddToScheme(scheme))
	require.NoError(t, nodev1beta1.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))

	// Create controller with given spec and state
	newController := func(k8s client.Client, scheme *runtime.Scheme, spec gpuv1.ClusterPolicySpec, state string) ClusterPolicyController {
		clusterPolicy := &gpuv1.ClusterPolicy{Spec: spec}
		resources := []Resources{
			{
				RuntimeClasses: []nodev1.RuntimeClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "nvidia",
						},
						TypeMeta: metav1.TypeMeta{
							Kind:       "RuntimeClass",
							APIVersion: "node.k8s.io/v1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "nvidia-cdi",
						},
						TypeMeta: metav1.TypeMeta{
							Kind:       "RuntimeClass",
							APIVersion: "node.k8s.io/v1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "nvidia-legacy",
						},
						TypeMeta: metav1.TypeMeta{
							Kind:       "RuntimeClass",
							APIVersion: "node.k8s.io/v1",
						},
					},
				},
			},
		}

		return ClusterPolicyController{
			client:            k8s,
			ctx:               context.Background(),
			singleton:         clusterPolicy,
			scheme:            scheme,
			operatorNamespace: testNamespace,
			resources:         resources,
			stateNames:        []string{state},
			idx:               0,
			logger:            ctrl.Log.WithName("test"),
		}
	}

	tests := []struct {
		description            string
		stateName              string
		k8sVersion             string
		k8sObjects             []client.Object
		clusterPolicySpec      gpuv1.ClusterPolicySpec
		expectedState          gpuv1.State
		expectedRuntimeClasses []string
		deletedRuntimeClasses  []string
	}{
		{
			description: "CDI enabled",
			stateName:   "pre-requisites",
			k8sVersion:  "v1.33.0",
			k8sObjects:  nil,
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{Enabled: new(true)},
			},
			expectedState:          gpuv1.Ready,
			expectedRuntimeClasses: []string{"nvidia", "nvidia-legacy", "nvidia-cdi"},
		},
		{
			description: "CDI and NRI Plugin Enabled",
			stateName:   "pre-requisites",
			k8sVersion:  "v1.33.0",
			k8sObjects:  nil,
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          new(true),
					NRIPluginEnabled: new(true),
				},
			},
			expectedState:          gpuv1.Ready,
			expectedRuntimeClasses: []string{},
		},
		{
			description: "CDI and NRI Plugin Enabled with pre-existing runtime class",
			stateName:   "pre-requisites",
			k8sVersion:  "v1.33.0",
			k8sObjects: []client.Object{
				&nodev1.RuntimeClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "nvidia",
					},
				},
				&nodev1.RuntimeClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "nvidia-legacy",
					},
				},
				&nodev1.RuntimeClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "nvidia-cdi",
					},
				},
			},
			clusterPolicySpec: gpuv1.ClusterPolicySpec{
				CDI: gpuv1.CDIConfigSpec{
					Enabled:          new(true),
					NRIPluginEnabled: new(true),
				},
			},
			expectedState:          gpuv1.Ready,
			expectedRuntimeClasses: []string{},
			deletedRuntimeClasses:  []string{"nvidia", "nvidia-legacy", "nvidia-cdi"},
		},
	}

	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(test.k8sObjects...).
				Build()

			controller := newController(k8sClient, scheme, test.clusterPolicySpec, test.stateName)
			controller.k8sVersion = test.k8sVersion

			state, err := RuntimeClasses(controller)
			require.NoError(t, err)
			require.Equal(t, test.expectedState, state)

			for _, expectedRuntimeClass := range test.expectedRuntimeClasses {
				rcObject := &nodev1.RuntimeClass{}
				err := k8sClient.Get(t.Context(), client.ObjectKey{Name: expectedRuntimeClass}, rcObject)
				require.NoError(t, err)
				require.Equal(t, expectedRuntimeClass, rcObject.Name)
			}
			for _, deletedRuntimeClass := range test.deletedRuntimeClasses {
				err := k8sClient.Get(t.Context(), client.ObjectKey{Name: deletedRuntimeClass}, &nodev1.RuntimeClass{})
				require.True(t, apierrors.IsNotFound(err), "runtime class %q must be deleted", deletedRuntimeClass)
			}

		})
	}
}

func TestRuntimeClassesSecondCallSendsNoWrites(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, nodev1.AddToScheme(scheme))
	require.NoError(t, nodev1beta1.AddToScheme(scheme))
	require.NoError(t, gpuv1.AddToScheme(scheme))
	runtimeClasses := []nodev1.RuntimeClass{
		{ObjectMeta: metav1.ObjectMeta{Name: "FILLED_BY_OPERATOR"}, Handler: "FILLED_BY_OPERATOR"},
		{ObjectMeta: metav1.ObjectMeta{Name: "nvidia-cdi"}, Handler: "nvidia-cdi"},
		{ObjectMeta: metav1.ObjectMeta{Name: "nvidia-legacy"}, Handler: "nvidia-legacy"},
	}

	testCases := map[string]struct {
		k8sVersion string
	}{
		"node.k8s.io/v1 RuntimeClasses":      {k8sVersion: "v1.33.0"},
		"node.k8s.io/v1beta1 RuntimeClasses": {k8sVersion: "v1.19.0"},
	}
	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			writes := 0
			countingClient := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{
				Create: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.CreateOption) error {
					writes++
					return wrappedClient.Create(ctx, object, opts...)
				},
				Update: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
					writes++
					return wrappedClient.Update(ctx, object, opts...)
				},
				Delete: func(ctx context.Context, wrappedClient client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
					writes++
					return wrappedClient.Delete(ctx, object, opts...)
				},
			})
			controller := ClusterPolicyController{
				client:     countingClient,
				ctx:        t.Context(),
				singleton:  &gpuv1.ClusterPolicy{Spec: gpuv1.ClusterPolicySpec{CDI: gpuv1.CDIConfigSpec{Enabled: new(true)}}},
				scheme:     scheme,
				resources:  []Resources{{RuntimeClasses: runtimeClasses}},
				stateNames: []string{"pre-requisites"},
				k8sVersion: testCase.k8sVersion,
				logger:     ctrl.Log.WithName("test"),
			}

			_, err := RuntimeClasses(controller)
			require.NoError(t, err)
			require.Equal(t, 3, writes, "the first call creates each RuntimeClass")

			writes = 0
			_, err = RuntimeClasses(controller)
			require.NoError(t, err)
			require.Zero(t, writes, "the second call must not write RuntimeClasses that did not change")
		})
	}
}

// getMIGManagerTestInput returns a ClusterPolicy instance for a given MIG Manager test case
func getMIGManagerTestInput(testCase string) *gpuv1.ClusterPolicy {
	cp := clusterPolicy.DeepCopy()

	// Set default values for MIG Manager
	cp.Spec.MIGManager.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.MIGManager.Image = "k8s-mig-manager"
	cp.Spec.MIGManager.Version = "v0.5.0"
	cp.Spec.MIGManager.ImagePullSecrets = []string{"ngc-secret"}

	// Validator is required for all daemonset tests
	cp.Spec.Validator.Repository = "nvcr.io/nvidia/cloud-native"
	cp.Spec.Validator.Image = "gpu-operator-validator"
	cp.Spec.Validator.Version = "v1.11.0"
	cp.Spec.Validator.ImagePullSecrets = []string{"ngc-secret"}

	switch testCase {
	case "default":
		// No custom config
	case "custom-config":
		cp.Spec.MIGManager.Config = &gpuv1.MIGPartedConfigSpec{Name: "custom-mig-config"}
	default:
		return nil
	}

	return cp
}

// getMIGManagerTestOutput returns expected output for a MIG Manager test case
func getMIGManagerTestOutput(testCase string) map[string]any {
	output := map[string]any{
		"numDaemonsets":          1,
		"migManagerImage":        "nvcr.io/nvidia/cloud-native/k8s-mig-manager:v0.5.0",
		"imagePullSecret":        "ngc-secret",
		"migConfigVolumePresent": false,
		"env":                    map[string]string{},
	}

	switch testCase {
	case "default":
		// No config volume
	case "custom-config":
		output["migConfigVolumePresent"] = true
		output["env"] = map[string]string{
			"CONFIG_FILE": "/mig-parted-config/config.yaml",
		}
	default:
		return nil
	}

	return output
}

// TestMIGManager tests that the GPU Operator correctly deploys the mig-manager daemonset
// under various scenarios/config options
func TestMIGManager(t *testing.T) {
	testCases := []struct {
		description   string
		clusterPolicy *gpuv1.ClusterPolicy
		output        map[string]any
	}{
		{
			"Default",
			getMIGManagerTestInput("default"),
			getMIGManagerTestOutput("default"),
		},
		{
			"CustomConfig",
			getMIGManagerTestInput("custom-config"),
			getMIGManagerTestOutput("custom-config"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ds, err := testDaemonsetCommon(t, tc.clusterPolicy, "MIGManager", tc.output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			if ds == nil {
				return
			}

			migManagerImage := ""
			mainCtrIdx := 0
			migConfigVolumePresent := false

			// Find nvidia-mig-manager container and check image
			for i, container := range ds.Spec.Template.Spec.Containers {
				if container.Name == "nvidia-mig-manager" {
					migManagerImage = container.Image
					mainCtrIdx = i
					break
				}
			}

			// Check for mig-parted-config volume
			for _, vol := range ds.Spec.Template.Spec.Volumes {
				if vol.Name == "mig-parted-config" {
					migConfigVolumePresent = true
					break
				}
			}

			require.Equal(t, tc.output["migManagerImage"], migManagerImage, "Unexpected configuration for mig-manager image")
			require.Equal(t, tc.output["migConfigVolumePresent"], migConfigVolumePresent, "Unexpected configuration for mig-parted-config volume")

			// Check expected env vars
			for key, value := range tc.output["env"].(map[string]string) {
				envFound := false
				for _, envVar := range ds.Spec.Template.Spec.Containers[mainCtrIdx].Env {
					if envVar.Name == key && envVar.Value == value {
						envFound = true
					}
				}
				if !envFound {
					t.Fatalf("Expected env is not set for daemonset mig-manager %s->%s", key, value)
				}
			}
			for _, envVar := range ds.Spec.Template.Spec.Containers[mainCtrIdx].Env {
				if envVar.Name != "CONFIG_FILE" && envVar.Name != "DEFAULT_CONFIG_FILE" {
					continue
				}
				_, expected := tc.output["env"].(map[string]string)[envVar.Name]
				require.True(t, expected, "Unexpected env %s set for daemonset mig-manager", envVar.Name)
			}

			// cleanup by deleting all kubernetes objects
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}

func TestRenamedDriverDaemonSetsAreExemptFromModeAffinity(t *testing.T) {
	for name, tc := range map[string]struct {
		assetsPath   string
		templateName string
		precompiled  bool
	}{
		"precompiled driver": {driverAssetsPath, commonDriverDaemonsetName, true},
		"DTK driver":         {driverAssetsPath, commonDriverDaemonsetName, false},
		"DTK vGPU manager":   {vGPUManagerAssetsPath, commonVGPUManagerDaemonsetName, false},
	} {
		t.Run(name, func(t *testing.T) {
			n := clusterPolicyController
			n.singleton = getDriverTestInput("default")
			if tc.precompiled {
				n.singleton = getDriverTestInput("precompiled")
				n.currentKernelVersion = "5.4.0-generic"
				n.kernelVersionMap = map[string]string{n.currentKernelVersion: "ubuntu22.04"}
			} else {
				n.ocpDriverToolkit.enabled = true
				n.ocpDriverToolkit.currentRhcosVersion = "test-rhcos"
				n.ocpDriverToolkit.rhcosDriverToolkitImages = map[string]string{"test-rhcos": "example.com/dtk:latest"}
			}
			if tc.templateName == commonVGPUManagerDaemonsetName {
				manager := &n.singleton.Spec.VGPUManager
				manager.Repository = n.singleton.Spec.Driver.Repository
				manager.Image = "vgpu-manager"
				manager.Version = n.singleton.Spec.Driver.Version
				manager.DriverManager = n.singleton.Spec.Driver.Manager
			}

			resources, _ := addResourcesControls(&n, filepath.Join(cfg.root, tc.assetsPath))
			ds := &resources.DaemonSet
			require.Equal(t, tc.templateName, ds.Name)
			require.NoError(t, preProcessDaemonSet(ds, n))
			require.NotEqual(t, tc.templateName, ds.Name, "the transform must rename the DaemonSet")
			affinity := ds.Spec.Template.Spec.Affinity
			if affinity != nil && affinity.NodeAffinity != nil && affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
				for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
					for _, requirement := range term.MatchExpressions {
						require.NotEqual(t, allocator.ModeLabel, requirement.Key)
					}
				}
			}
		})
	}
}

// TestDriverPrecompiledLibModulesUbuntu tests that /lib/modules is NOT mounted for precompiled drivers on Ubuntu
func TestDriverPrecompiledLibModulesUbuntu(t *testing.T) {
	cp := getDriverTestInput("precompiled")
	output := getDriverTestOutput("precompiled")

	ds, err := testDaemonsetCommon(t, cp, "Driver", output["numDaemonsets"].(int))
	if err != nil {
		t.Fatalf("error in testDaemonsetCommon(): %v", err)
	}
	require.NotNil(t, ds)

	// Check that /lib/modules volume and mount are NOT present
	for _, vol := range ds.Spec.Template.Spec.Volumes {
		require.NotEqual(t, "lib-modules", vol.Name, "lib-modules volume should not be present for ubuntu")
	}

	driverContainer := findContainerByName(ds.Spec.Template.Spec.Containers, "nvidia-driver-ctr")
	require.NotNil(t, driverContainer)

	for _, mount := range driverContainer.VolumeMounts {
		require.NotEqual(t, "lib-modules", mount.Name, "lib-modules volume mount should not be present for ubuntu")
	}

	// Cleanup
	err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
	if err != nil {
		t.Fatalf("error removing state %v:", err)
	}
	clusterPolicyController.idx--
}

// TestDriverPrecompiledLibModulesSuse tests that /lib/modules is mounted for precompiled drivers on SLES and SL-Micro
func TestDriverPrecompiledLibModulesSuse(t *testing.T) {
	osTags := []string{"sles16.0", "sl-micro6.1"}

	for _, osTag := range osTags {
		t.Run(osTag, func(t *testing.T) {
			// Save original OS info and restore after test
			originalOSRelease := clusterPolicyController.gpuNodeOSRelease
			originalOSTag := clusterPolicyController.gpuNodeOSTag
			defer func() {
				clusterPolicyController.gpuNodeOSRelease = originalOSRelease
				clusterPolicyController.gpuNodeOSTag = originalOSTag
			}()

			switch {
			case strings.HasPrefix(osTag, "sles"):
				clusterPolicyController.gpuNodeOSRelease = "sles"
			case strings.HasPrefix(osTag, "sl-micro"):
				clusterPolicyController.gpuNodeOSRelease = "sl-micro"
			default:
				t.Fatalf("unsupported SUSE osTag in test: %s", osTag)
			}
			clusterPolicyController.gpuNodeOSTag = osTag

			cp := getDriverTestInput("precompiled")
			output := getDriverTestOutput("precompiled")

			ds, err := testDaemonsetCommon(t, cp, "Driver", output["numDaemonsets"].(int))
			if err != nil {
				t.Fatalf("error in testDaemonsetCommon(): %v", err)
			}
			require.NotNil(t, ds)

			// Check for /lib/modules volume and mount
			foundVolume := false
			for _, vol := range ds.Spec.Template.Spec.Volumes {
				if vol.Name == "lib-modules" {
					foundVolume = true
					require.NotNil(t, vol.HostPath)
					require.Equal(t, "/lib/modules", vol.HostPath.Path)
				}
			}
			require.Truef(t, foundVolume, "lib-modules volume not found for precompiled drivers on %s", osTag)

			foundMount := false
			driverContainer := findContainerByName(ds.Spec.Template.Spec.Containers, "nvidia-driver-ctr")
			require.NotNil(t, driverContainer)

			for _, mount := range driverContainer.VolumeMounts {
				if mount.Name == "lib-modules" {
					foundMount = true
					require.Equal(t, "/run/host/lib/modules", mount.MountPath)
					require.True(t, mount.ReadOnly)
				}
			}
			require.Truef(t, foundMount, "lib-modules volume mount not found for precompiled drivers on %s", osTag)

			// Cleanup
			err = removeState(&clusterPolicyController, clusterPolicyController.idx-1)
			if err != nil {
				t.Fatalf("error removing state %v:", err)
			}
			clusterPolicyController.idx--
		})
	}
}
