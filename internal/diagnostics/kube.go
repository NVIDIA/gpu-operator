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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"
	"sigs.k8s.io/yaml"
)

// defaultContainerAnnotation selects the container that kubectl targets when none
// is given; honoured here so logs/exec hit the same container kubectl would.
const defaultContainerAnnotation = "kubectl.kubernetes.io/default-container"

// tableGetter fetches the server-side rendered table (what `kubectl get` prints)
// for a resource. An empty namespace lists across all namespaces.
type tableGetter func(ctx context.Context, gvr schema.GroupVersionResource, namespace, labelSelector string) (*metav1.Table, error)

// podExecer runs a command in a container of a pod.
type podExecer func(ctx context.Context, pod *corev1.Pod, container string, command []string, stdout, stderr io.Writer) error

func newTableGetter(restClient rest.Interface) tableGetter {
	return func(ctx context.Context, gvr schema.GroupVersionResource, namespace, labelSelector string) (*metav1.Table, error) {
		segments := []string{"/apis", gvr.Group, gvr.Version}
		if gvr.Group == "" {
			segments = []string{"/api", gvr.Version}
		}
		if namespace != "" {
			segments = append(segments, "namespaces", namespace)
		}
		segments = append(segments, gvr.Resource)

		req := restClient.Get().
			AbsPath(path.Join(segments...)).
			SetHeader("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io")
		if labelSelector != "" {
			req = req.Param("labelSelector", labelSelector)
		}
		raw, err := req.Do(ctx).Raw()
		if err != nil {
			return nil, err
		}
		table := &metav1.Table{}
		if err := json.Unmarshal(raw, table); err != nil {
			return nil, fmt.Errorf("failed to decode table: %w", err)
		}
		// The printer reads the namespace column from the decoded row object.
		for i := range table.Rows {
			if len(table.Rows[i].Object.Raw) == 0 {
				continue
			}
			partial := &metav1.PartialObjectMetadata{}
			if err := json.Unmarshal(table.Rows[i].Object.Raw, partial); err == nil {
				table.Rows[i].Object.Object = partial
			}
		}
		return table, nil
	}
}

func newPodExecer(restConfig *rest.Config, kubeClient kubernetes.Interface) podExecer {
	return func(ctx context.Context, pod *corev1.Pod, container string, command []string, stdout, stderr io.Writer) error {
		req := kubeClient.CoreV1().RESTClient().Post().
			Resource("pods").
			Namespace(pod.Namespace).
			Name(pod.Name).
			SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: container,
				Command:   command,
				Stdout:    true,
				Stderr:    true,
			}, scheme.ParameterCodec)

		websocketExec, err := remotecommand.NewWebSocketExecutor(restConfig, "GET", req.URL().String())
		if err != nil {
			return err
		}
		spdyExec, err := remotecommand.NewSPDYExecutor(restConfig, "POST", req.URL())
		if err != nil {
			return err
		}
		// Older API servers and some proxies only support SPDY.
		executor, err := remotecommand.NewFallbackExecutor(websocketExec, spdyExec, func(err error) bool {
			return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
		})
		if err != nil {
			return err
		}
		return executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: stdout, Stderr: stderr})
	}
}

// list returns the objects of the given resource type. It returns no objects and
// no error when the resource type is not served by the cluster (e.g. an optional
// CRD that is not installed).
func (g *gatherer) list(ctx context.Context, gr schema.GroupResource, namespace string, opts metav1.ListOptions) ([]unstructured.Unstructured, error) {
	gvr, err := g.mapper.ResourceFor(gr.WithVersion(""))
	if err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	list, err := g.dynamic.Resource(gvr).Namespace(namespace).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// collectYAML writes the objects of the given resource type to a file, formatted
// like `kubectl get -oyaml`. An empty List is written when there are no objects,
// so that gathering again into the same directory never leaves a stale inventory
// behind.
func (g *gatherer) collectYAML(ctx context.Context, gr schema.GroupResource, namespace string, opts metav1.ListOptions, fileName string) error {
	items, err := g.list(ctx, gr, namespace, opts)
	if err != nil {
		return fmt.Errorf("failed to list %s: %w", gr, err)
	}
	return g.writeYAML(fileName, items, false)
}

// collectOptionalYAML is like collectYAML, for cluster-wide resources that may
// legitimately be absent: nothing is written when there are no objects, and it
// reports whether any were found. With unwrapSingle, a lone object is written
// as-is instead of as a single-item List.
func (g *gatherer) collectOptionalYAML(ctx context.Context, gr schema.GroupResource, opts metav1.ListOptions, fileName string, unwrapSingle bool) (bool, error) {
	items, err := g.list(ctx, gr, metav1.NamespaceAll, opts)
	if err != nil {
		return false, fmt.Errorf("failed to list %s: %w", gr, err)
	}
	if len(items) == 0 {
		return false, nil
	}
	return true, g.writeYAML(fileName, items, unwrapSingle)
}

func (g *gatherer) writeYAML(fileName string, items []unstructured.Unstructured, unwrapSingle bool) error {
	objects := make([]any, 0, len(items))
	for i := range items {
		// Managed fields are noise for troubleshooting; kubectl hides them too.
		items[i].SetManagedFields(nil)
		objects = append(objects, items[i].Object)
	}
	var out any = map[string]any{
		"apiVersion": "v1",
		"kind":       "List",
		"metadata":   map[string]any{"resourceVersion": ""},
		"items":      objects,
	}
	if unwrapSingle && len(objects) == 1 {
		out = objects[0]
	}
	data, err := yaml.Marshal(out)
	if err != nil {
		return fmt.Errorf("failed to marshal %s: %w", fileName, err)
	}
	return g.writeFile(fileName, data)
}

// collectTable writes the `kubectl get` style table of a resource type to a file.
func (g *gatherer) collectTable(ctx context.Context, gr schema.GroupResource, namespace, labelSelector, fileName string, opts printers.PrintOptions) error {
	gvr, err := g.mapper.ResourceFor(gr.WithVersion(""))
	if err != nil {
		return fmt.Errorf("failed to resolve %s: %w", gr, err)
	}
	table, err := g.getTable(ctx, gvr, namespace, labelSelector)
	if err != nil {
		return fmt.Errorf("failed to get %s: %w", gr, err)
	}
	f, err := g.createFile(fileName)
	if err != nil {
		return err
	}
	defer f.Close()
	return printers.NewTablePrinter(opts).PrintObj(table, f)
}

// podLogRequest describes the logs to collect from a pod.
type podLogRequest struct {
	pod        *corev1.Pod
	containers []string
	// previous selects the logs of the previous instance of each container, to
	// capture what a crashed container logged before it was restarted.
	previous bool
	// prefix prepends its origin to every line, as done by `kubectl logs
	// --prefix`, to keep multi-container logs attributable.
	prefix   bool
	fileName string
}

// collectPodLogs writes the timestamped logs of the requested containers to a file.
func (g *gatherer) collectPodLogs(ctx context.Context, req podLogRequest) error {
	f, err := g.createFile(req.fileName)
	if err != nil {
		return err
	}
	defer f.Close()

	var errs []error
	for _, container := range req.containers {
		linePrefix := ""
		if req.prefix {
			linePrefix = fmt.Sprintf("[pod/%s/%s] ", req.pod.Name, container)
		}
		if err := g.streamContainerLogs(ctx, req.pod, container, req.previous, linePrefix, f); err != nil {
			errs = append(errs, fmt.Errorf("container %s: %w", container, err))
		}
	}
	return errors.Join(errs...)
}

func (g *gatherer) streamContainerLogs(ctx context.Context, pod *corev1.Pod, container string, previous bool, linePrefix string, w io.Writer) error {
	stream, err := g.kube.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container:  container,
		Timestamps: true,
		Previous:   previous,
	}).Stream(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()

	if linePrefix == "" {
		_, err = io.Copy(w, stream)
		return err
	}
	reader := bufio.NewReader(stream)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if _, werr := io.WriteString(w, linePrefix); werr != nil {
				return werr
			}
			if _, werr := w.Write(line); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (g *gatherer) createFile(fileName string) (*os.File, error) {
	return createArtifact(g.artifactDir, fileName)
}

func (g *gatherer) writeFile(fileName string, data []byte) error {
	return writeArtifact(g.artifactDir, fileName, data)
}

// writeArtifact creates the file the same way streamed artifacts are created, so
// that all artifacts end up with the same permissions.
func writeArtifact(artifactDir, fileName string, data []byte) error {
	f, err := createArtifact(artifactDir, fileName)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func createArtifact(artifactDir, fileName string) (*os.File, error) {
	return os.Create(filepath.Join(artifactDir, fileName)) //nolint:gosec
}

// defaultContainer returns the container kubectl would pick for logs/exec.
func defaultContainer(pod *corev1.Pod) string {
	if name := pod.Annotations[defaultContainerAnnotation]; name != "" {
		return name
	}
	if len(pod.Spec.Containers) > 0 {
		return pod.Spec.Containers[0].Name
	}
	return ""
}

// allContainers returns the names of the init, regular and ephemeral containers.
func allContainers(pod *corev1.Pod) []string {
	var names []string
	for _, c := range pod.Spec.InitContainers {
		names = append(names, c.Name)
	}
	for _, c := range pod.Spec.Containers {
		names = append(names, c.Name)
	}
	for _, c := range pod.Spec.EphemeralContainers {
		names = append(names, c.Name)
	}
	return names
}
