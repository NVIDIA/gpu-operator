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
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/kubectl/pkg/describe"
)

const (
	operatorAppLabel    = "gpu-operator"
	operatorPodSelector = "app=" + operatorAppLabel
	gpuNodeSelector     = "nvidia.com/gpu.present=true"

	// clusterVersionName is the name of the singleton ClusterVersion on OpenShift.
	clusterVersionName = "version"

	bugReportPath = "/tmp/nvidia-bug-report.log.gz"
)

var (
	clusterVersionResource = schema.GroupResource{Group: "config.openshift.io", Resource: "clusterversions"}
	machineResource        = schema.GroupResource{Group: "machine.openshift.io", Resource: "machines"}
	hyperConvergedResource = schema.GroupResource{Group: "hco.kubevirt.io", Resource: "hyperconvergeds"}
	kubeVirtResource       = schema.GroupResource{Group: "kubevirt.io", Resource: "kubevirts"}
	clusterPolicyResource  = schema.GroupResource{Group: "nvidia.com", Resource: "clusterpolicies"}
	nvidiaDriverResource   = schema.GroupResource{Group: "nvidia.com", Resource: "nvidiadrivers"}
	gpuClusterResource     = schema.GroupResource{Group: "nvidia.com", Resource: "gpuclusters"}
	deviceClassResource    = schema.GroupResource{Group: "resource.k8s.io", Resource: "deviceclasses"}
	resourceSliceResource  = schema.GroupResource{Group: "resource.k8s.io", Resource: "resourceslices"}
	nodeResource           = schema.GroupResource{Resource: "nodes"}
	podResource            = schema.GroupResource{Resource: "pods"}
	daemonSetResource      = schema.GroupResource{Group: "apps", Resource: "daemonsets"}
	leaseResource          = schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}

	// The NVIDIA DRA Driver for GPUs publishes ResourceSlices under both the GPU
	// driver and the compute-domain (IMEX) driver.
	nvidiaDRADrivers = []string{"gpu.nvidia.com", "compute-domain.nvidia.com"}

	// NFD labels identifying nodes with NVIDIA PCI devices.
	gpuPCILabels = []string{
		"feature.node.kubernetes.io/pci-10de.present",
		"feature.node.kubernetes.io/pci-0302_10de.present",
		"feature.node.kubernetes.io/pci-0300_10de.present",
	}

	// Driver pods are labelled differently depending on how the driver is deployed
	// (OpenShift driver toolkit, ClusterPolicy/NVIDIADriver, vGPU manager).
	driverPodSelectors = []string{
		"openshift.driver-toolkit",
		"app.kubernetes.io/component=nvidia-driver",
		"app=nvidia-vgpu-manager-daemonset",
	}

	// hostCommandPrefix runs a command in the host mount and PID namespaces so
	// that processes outside the driver container are visible.
	hostCommandPrefix = []string{"nsenter", "--target", "1", "--mount", "--pid", "--", "bash", "-c"}
)

const gpuProcessDetailsScript = `
pids=$(lsof /run/nvidia/driver/dev/nvidia* 2>/dev/null | awk "NR>1 {print \$2}" | sort -u)
if [ -n "$pids" ]; then
    echo "PIDs using GPU: $pids"
    echo ""
    for pid in $pids; do
        echo "=== Process $pid ==="
        ps -p $pid -o pid,ppid,user,stat,start,etime,pcpu,pmem,vsz,rss,args 2>&1 || echo "Process $pid not found"
        echo ""
    done
else
    echo "No processes found using GPU devices"
fi
`

type gatherer struct {
	log         *log.Logger
	artifactDir string
	// execOutput receives the output of commands whose output is only of interest
	// when they fail.
	execOutput io.Writer

	kube     kubernetes.Interface
	dynamic  dynamic.Interface
	mapper   meta.RESTMapper
	getTable tableGetter
	exec     podExecer
}

// gather collects all artifacts. Individual collection failures are logged and
// do not abort the run, since a partial must-gather is still valuable; only a
// missing GPU Operator is fatal.
func (g *gatherer) gather(ctx context.Context) error {
	isOpenShift := g.gatherOpenShiftVersion(ctx)

	g.section("KubeVirt HyperConverged Resources")
	g.gatherOptionalYAML(ctx, "HyperConverged", hyperConvergedResource, metav1.ListOptions{}, "hyperconverged.yaml", false)

	operatorPods, err := g.kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: operatorPodSelector})
	if err != nil {
		return fmt.Errorf("failed to list the GPU Operator pods: %w", err)
	}
	if len(operatorPods.Items) == 0 {
		return errors.New("could not find the GPU Operator Pod")
	}
	namespace := operatorPods.Items[0].Namespace
	g.log.Infof("Using '%s' as operator namespace", namespace)

	var driverPods []corev1.Pod
	steps := []struct {
		title string
		run   func()
	}{
		{"KubeVirt Resources", func() {
			g.gatherOptionalYAML(ctx, "KubeVirt", kubeVirtResource, metav1.ListOptions{}, "kubevirt.yaml", false)
		}},
		{"ClusterPolicy", func() {
			if !g.gatherOptionalYAML(ctx, "ClusterPolicy", clusterPolicyResource, metav1.ListOptions{}, "cluster_policy.yaml", true) {
				g.log.Info("Mark the ClusterPolicy as missing")
				g.logError("Failed to mark the ClusterPolicy as missing", g.writeFile("cluster_policy.missing", nil))
			}
		}},
		{"NVIDIADriver", func() {
			g.gatherOptionalYAML(ctx, "NVIDIADriver", nvidiaDriverResource, metav1.ListOptions{}, "nvidiadrivers.yaml", false)
		}},
		{"GPUCluster", func() {
			g.gatherOptionalYAML(ctx, "GPUCluster", gpuClusterResource, metav1.ListOptions{}, "gpu_cluster.yaml", true)
		}},
		{"DRA resources (NVIDIA DRA Driver for GPUs)", func() {
			g.gatherOptionalYAML(ctx, "DeviceClass", deviceClassResource, metav1.ListOptions{}, "deviceclasses.yaml", false)
			for _, driver := range nvidiaDRADrivers {
				opts := metav1.ListOptions{FieldSelector: "spec.driver=" + driver}
				g.gatherOptionalYAML(ctx, "ResourceSlice for driver "+driver, resourceSliceResource, opts, "resourceslices-"+driver+".yaml", false)
			}
		}},
		{"Nodes and machines", func() {
			if isOpenShift {
				g.log.Info("Get all the machines")
				g.logError("Failed to get the machines",
					g.collectTable(ctx, machineResource, metav1.NamespaceAll, "", "all_machines.list", printers.PrintOptions{WithNamespace: true}))
			}
			g.gatherNodes(ctx)
		}},
		{"Operator Pod", func() { g.gatherOperatorPods(ctx, namespace, operatorPods.Items) }},
		{"Operand Pods", func() { g.gatherOperandPods(ctx, namespace) }},
		{"Operand DaemonSets", func() { g.gatherDaemonSets(ctx, namespace) }},
		{"nvidia-bug-report.sh", func() {
			driverPods = g.listDriverPods(ctx, namespace)
			for i := range driverPods {
				if ctx.Err() != nil {
					return
				}
				g.gatherBugReport(ctx, &driverPods[i])
			}
		}},
		{"GPU device usage (nvidia-smi, lsof, fuser, ps)", func() {
			for i := range driverPods {
				if ctx.Err() != nil {
					return
				}
				g.gatherDeviceUsage(ctx, &driverPods[i])
			}
		}},
	}
	for _, step := range steps {
		if ctx.Err() != nil {
			break
		}
		g.section(step.title)
		step.run()
	}

	// Failures caused by an interruption are only logged by the steps above, like
	// any other collection failure; report the bundle as incomplete rather than
	// claiming success.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("collection interrupted, the collected artifacts are incomplete: %w", err)
	}
	return nil
}

func (g *gatherer) section(title string) {
	g.log.Infof("# %s", title)
}

func (g *gatherer) logError(msg string, err error) {
	if err != nil {
		g.log.Errorf("%s: %v", msg, err)
	}
}

// gatherOptionalYAML collects resources that may legitimately be absent from the
// cluster and reports whether any were found.
func (g *gatherer) gatherOptionalYAML(ctx context.Context, kind string, gr schema.GroupResource, opts metav1.ListOptions, fileName string, unwrapSingle bool) bool {
	found, err := g.collectOptionalYAML(ctx, gr, opts, fileName, unwrapSingle)
	if err != nil {
		g.log.Errorf("Failed to get %s resource(s): %v", kind, err)
		return false
	}
	if !found {
		g.log.Infof("%s resource(s) not found in the cluster.", kind)
		return false
	}
	g.log.Infof("Got %s resource(s)", kind)
	return true
}

// gatherOpenShiftVersion collects the ClusterVersion and reports whether the
// cluster is an OpenShift cluster.
func (g *gatherer) gatherOpenShiftVersion(ctx context.Context) bool {
	gvr, err := g.mapper.ResourceFor(clusterVersionResource.WithVersion(""))
	if err != nil {
		if !meta.IsNoMatchError(err) {
			g.log.Errorf("Failed to get the cluster version: %v", err)
		}
		return false
	}
	// A named lookup rather than a filtered list, so that "get" permission on
	// clusterversions is sufficient.
	clusterVersion, err := g.dynamic.Resource(gvr).Get(ctx, clusterVersionName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			g.log.Errorf("Failed to get the cluster version: %v", err)
		}
		return false
	}
	g.log.Info("Running in OpenShift, got the cluster version")
	g.logError("Failed to save the cluster version",
		g.writeYAML("openshift_version.yaml", []unstructured.Unstructured{*clusterVersion}, true))
	return true
}

func (g *gatherer) gatherNodes(ctx context.Context) {
	g.log.Info("Get the labels of the nodes with NVIDIA PCI cards")
	nodeLabels := map[string]map[string]string{}
	for _, label := range gpuPCILabels {
		nodes, err := g.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: label})
		if err != nil {
			g.log.Errorf("Failed to list nodes with label %s: %v", label, err)
			continue
		}
		for _, node := range nodes.Items {
			nodeLabels[node.Name] = node.Labels
		}
	}
	if len(nodeLabels) == 0 {
		g.log.Warn("Could not find nodes with NVIDIA PCI labels")
	} else {
		g.logError("Failed to save the GPU node labels", g.writeFile("gpu_nodes.labels", []byte(formatNodeLabels(nodeLabels))))
	}

	g.log.Info("Get the GPU nodes (status)")
	g.logError("Failed to get the GPU nodes status",
		g.collectTable(ctx, nodeResource, "", gpuNodeSelector, "gpu_nodes.status", printers.PrintOptions{Wide: true}))

	g.log.Info("Get the GPU nodes (description)")
	nodes, err := g.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: gpuNodeSelector})
	if err != nil {
		g.log.Errorf("Failed to list the GPU nodes: %v", err)
		return
	}
	var descriptions []string
	for _, node := range nodes.Items {
		if ctx.Err() != nil {
			break
		}
		description, err := g.describe(ctx, nodeResource, "", node.Name)
		if err != nil {
			g.log.Errorf("Failed to describe node %s: %v", node.Name, err)
			continue
		}
		descriptions = append(descriptions, description)
	}
	// Keep what was described before an interruption, but do not replace an
	// earlier description with an empty one because of it.
	if ctx.Err() != nil && len(descriptions) == 0 {
		return
	}
	g.logError("Failed to save the GPU nodes description", g.writeFile("gpu_nodes.descr", []byte(strings.Join(descriptions, "\n\n"))))
}

func (g *gatherer) gatherOperatorPods(ctx context.Context, namespace string, operatorPods []corev1.Pod) {
	g.log.Info("Get the GPU Operator Pods (status)")
	g.logError("Failed to get the GPU Operator Pods status",
		g.collectTable(ctx, podResource, namespace, operatorPodSelector, "gpu_operator_pod.status", printers.PrintOptions{Wide: true}))

	g.log.Info("Get the GPU Operator Pods (yaml)")
	g.logError("Failed to get the GPU Operator Pods yaml",
		g.collectYAML(ctx, podResource, namespace, metav1.ListOptions{LabelSelector: operatorPodSelector}, "gpu_operator_pod.yaml"))

	g.log.Infof("Get the Leases in %s", namespace)
	g.logError("Failed to get the Leases",
		g.collectYAML(ctx, leaseResource, namespace, metav1.ListOptions{}, "gpu_operator_namespace_leases.yaml"))

	for i := range operatorPods {
		pod := &operatorPods[i]
		if ctx.Err() != nil {
			return
		}
		if pod.Namespace != namespace {
			continue
		}
		g.log.Infof("Get the GPU Operator Pod logs (%s)", pod.Name)
		req := podLogRequest{
			pod:        pod,
			containers: []string{defaultContainer(pod)},
			fileName:   fmt.Sprintf("gpu_operator_pod_%s.log", pod.Name),
		}
		g.logError("Failed to get the logs of "+pod.Name, g.collectPodLogs(ctx, req))

		req.containers = filterRestartedContainers(pod, req.containers)
		if len(req.containers) > 0 {
			req.previous = true
			req.fileName = fmt.Sprintf("gpu_operator_pod_%s.previous.log", pod.Name)
			g.logError("Failed to get the previous logs of "+pod.Name, g.collectPodLogs(ctx, req))
		}
	}
}

func (g *gatherer) gatherOperandPods(ctx context.Context, namespace string) {
	g.log.Infof("Get the Pods in %s (status)", namespace)
	g.logError("Failed to get the Pods status",
		g.collectTable(ctx, podResource, namespace, "", "gpu_operand_pods.status", printers.PrintOptions{Wide: true}))

	g.log.Infof("Get the Pods in %s (yaml)", namespace)
	g.logError("Failed to get the Pods yaml",
		g.collectYAML(ctx, podResource, namespace, metav1.ListOptions{}, "gpu_operand_pods.yaml"))

	pods, err := g.kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		g.log.Errorf("Failed to list the Pods in %s: %v", namespace, err)
		return
	}

	g.log.Info("Get the GPU Operator Pods Images")
	g.logError("Failed to save the Pods images", g.writeFile("gpu_operand_pod_images.txt", []byte(formatPodImages(pods.Items))))

	g.log.Info("Get the description and logs of the GPU Operator Pods")
	for i := range pods.Items {
		pod := &pods.Items[i]
		if ctx.Err() != nil {
			return
		}
		if !hasNVIDIALabel(pod.Labels) {
			g.log.Infof("Skipping pod %s, not a NVIDIA/GPU Pod ...", pod.Name)
			continue
		}
		// The operator pods are gathered separately.
		if pod.Labels["app"] == operatorAppLabel {
			g.log.Infof("Skipping operator pod %s ...", pod.Name)
			continue
		}

		req := podLogRequest{
			pod:        pod,
			containers: allContainers(pod),
			prefix:     true,
			fileName:   fmt.Sprintf("gpu_operand_pod_%s.log", pod.Name),
		}
		g.logError("Failed to get the logs of "+pod.Name, g.collectPodLogs(ctx, req))

		req.containers = filterRestartedContainers(pod, req.containers)
		if len(req.containers) > 0 {
			req.previous = true
			req.fileName = fmt.Sprintf("gpu_operand_pod_%s.previous.log", pod.Name)
			g.logError("Failed to get the previous logs of "+pod.Name, g.collectPodLogs(ctx, req))
		}
		g.describeToFile(ctx, podResource, namespace, pod.Name, fmt.Sprintf("gpu_operand_pod_%s.descr", pod.Name))
	}
}

func (g *gatherer) gatherDaemonSets(ctx context.Context, namespace string) {
	g.log.Infof("Get the DaemonSets in %s (status)", namespace)
	g.logError("Failed to get the DaemonSets status",
		g.collectTable(ctx, daemonSetResource, namespace, "", "gpu_operand_ds.status", printers.PrintOptions{}))

	g.log.Infof("Get the DaemonSets in %s (yaml)", namespace)
	g.logError("Failed to get the DaemonSets yaml",
		g.collectYAML(ctx, daemonSetResource, namespace, metav1.ListOptions{}, "gpu_operand_ds.yaml"))

	g.log.Info("Get the description of the GPU Operator DaemonSets")
	daemonSets, err := g.kube.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		g.log.Errorf("Failed to list the DaemonSets in %s: %v", namespace, err)
		return
	}
	for _, ds := range daemonSets.Items {
		if ctx.Err() != nil {
			return
		}
		if !hasNVIDIALabel(ds.Labels) {
			g.log.Infof("Skipping daemonset %s, not a NVIDIA/GPU DaemonSet ...", ds.Name)
			continue
		}
		g.describeToFile(ctx, daemonSetResource, namespace, ds.Name, fmt.Sprintf("gpu_operand_ds_%s.descr", ds.Name))
	}
}

// listDriverPods returns the driver pods in the namespace, sorted by name.
func (g *gatherer) listDriverPods(ctx context.Context, namespace string) []corev1.Pod {
	byName := map[string]corev1.Pod{}
	for _, selector := range driverPodSelectors {
		pods, err := g.kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			g.log.Errorf("Failed to list the driver pods with selector %s: %v", selector, err)
			continue
		}
		for _, pod := range pods.Items {
			byName[pod.Name] = pod
		}
	}
	driverPods := make([]corev1.Pod, 0, len(byName))
	for _, pod := range byName {
		driverPods = append(driverPods, pod)
	}
	sort.Slice(driverPods, func(i, j int) bool { return driverPods[i].Name < driverPods[j].Name })
	return driverPods
}

func (g *gatherer) gatherBugReport(ctx context.Context, pod *corev1.Pod) {
	nodeName := pod.Spec.NodeName
	container := defaultContainer(pod)
	g.log.Infof("Saving nvidia-bug-report from %s ...", nodeName)

	generate := []string{"bash", "-c", "cd /tmp && nvidia-bug-report.sh"}
	if err := g.exec(ctx, pod, container, generate, g.execOutput, g.execOutput); err != nil {
		g.log.Errorf("Failed to collect nvidia-bug-report from %s: %v", nodeName, err)
		return
	}

	fileName := fmt.Sprintf("nvidia-bug-report_%s.log.gz", nodeName)
	f, err := g.createFile(fileName)
	if err != nil {
		g.log.Errorf("Failed to save nvidia-bug-report from %s: %v", nodeName, err)
		return
	}
	defer f.Close()
	if err := g.exec(ctx, pod, container, []string{"cat", bugReportPath}, f, g.execOutput); err != nil {
		g.log.Errorf("Failed to save nvidia-bug-report from %s: %v", nodeName, err)
		// Do not leave a truncated archive behind.
		_ = os.Remove(f.Name()) //nolint:gosec
	}
}

func (g *gatherer) gatherDeviceUsage(ctx context.Context, pod *corev1.Pod) {
	nodeName := pod.Spec.NodeName
	container := defaultContainer(pod)
	g.log.Infof("Collecting GPU device usage info from %s ...", nodeName)

	f, err := g.createFile(fmt.Sprintf("gpu_device_usage_%s.log", nodeName))
	if err != nil {
		g.log.Errorf("Failed to save GPU device usage info from %s: %v", nodeName, err)
		return
	}
	defer f.Close()

	hostCommand := func(script string) []string {
		return append(append([]string{}, hostCommandPrefix...), script)
	}
	steps := []struct {
		title   string
		command []string
	}{
		{"nvidia-smi", []string{"nvidia-smi"}},
		{"lsof /run/nvidia/driver/dev/nvidia*", hostCommand("lsof /run/nvidia/driver/dev/nvidia* 2>&1 || true")},
		{"Process details for PIDs using GPU devices", hostCommand(gpuProcessDetailsScript)},
		{"fuser -v /run/nvidia/driver/dev/nvidia*", hostCommand("fuser -v /run/nvidia/driver/dev/nvidia* 2>&1 || true")},
		{"ls -la /run/nvidia/driver/dev/nvidia*", hostCommand("ls -la /run/nvidia/driver/dev/nvidia* 2>&1 || true")},
	}
	for i, step := range steps {
		if i > 0 {
			fmt.Fprintln(f)
		}
		fmt.Fprintf(f, "# %s output from %s\n", step.title, nodeName)
		if err := g.exec(ctx, pod, container, step.command, f, f); err != nil {
			fmt.Fprintf(f, "Failed to run %s on %s: %v\n", step.title, nodeName, err)
		}
	}
}

func (g *gatherer) describer(gr schema.GroupResource) describe.ResourceDescriber {
	switch gr {
	case nodeResource:
		return &describe.NodeDescriber{Interface: g.kube}
	case daemonSetResource:
		return &describe.DaemonSetDescriber{Interface: g.kube}
	default:
		return &describe.PodDescriber{Interface: g.kube}
	}
}

// describe returns the `kubectl describe` output of an object. The kubectl
// describers do not accept a context, so the call cannot be cancelled; on
// interruption it is abandoned instead of waited for, so that Ctrl-C is not held
// up by a slow API server.
func (g *gatherer) describe(ctx context.Context, gr schema.GroupResource, namespace, name string) (string, error) {
	type result struct {
		description string
		err         error
	}
	// Buffered so that an abandoned call can still deliver its result and exit.
	done := make(chan result, 1)
	go func() {
		description, err := g.describer(gr).Describe(namespace, name, describe.DescriberSettings{ShowEvents: true})
		done <- result{description, err}
	}()
	select {
	case r := <-done:
		return r.description, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (g *gatherer) describeToFile(ctx context.Context, gr schema.GroupResource, namespace, name, fileName string) {
	description, err := g.describe(ctx, gr, namespace, name)
	if err != nil {
		g.log.Errorf("Failed to describe %s %s: %v", gr.Resource, name, err)
		return
	}
	g.logError("Failed to save the description of "+name, g.writeFile(fileName, []byte(description)))
}

// hasNVIDIALabel reports whether any label key or value identifies the object as
// an NVIDIA/GPU component.
func hasNVIDIALabel(labels map[string]string) bool {
	for key, value := range labels {
		for _, s := range []string{key, value} {
			if strings.Contains(s, "nvidia") || strings.Contains(s, "gpu") {
				return true
			}
		}
	}
	return false
}

// formatNodeLabels renders, for every node, its name followed by its labels.
func formatNodeLabels(nodeLabels map[string]map[string]string) string {
	nodeNames := make([]string, 0, len(nodeLabels))
	for name := range nodeLabels {
		nodeNames = append(nodeNames, name)
	}
	sort.Strings(nodeNames)

	var sb strings.Builder
	for _, name := range nodeNames {
		sb.WriteString(name + "\n")
		labels := nodeLabels[name]
		keys := make([]string, 0, len(labels))
		for key := range labels {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Fprintf(&sb, "- %s=%s\n", key, labels[key])
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// formatPodImages renders one line per pod listing the images of its containers.
func formatPodImages(pods []corev1.Pod) string {
	var sb strings.Builder
	for _, pod := range pods {
		images := make([]string, 0, len(pod.Spec.Containers))
		for _, c := range pod.Spec.Containers {
			images = append(images, c.Image)
		}
		fmt.Fprintf(&sb, "%s:\t%s\n", pod.Name, strings.Join(images, " "))
	}
	return sb.String()
}
