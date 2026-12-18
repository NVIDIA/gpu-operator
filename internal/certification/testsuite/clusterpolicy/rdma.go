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

// RDMA bandwidth test per NVIDIA GPUDirect RDMA verification procedure:
// https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-operator-rdma.html
package clusterpolicy

import (
	"context"
	"fmt"
	"log"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/gpu-operator/internal/certification"
	"github.com/NVIDIA/gpu-operator/internal/certification/k8s"
)

const (
	rdmaServerPodName = "rdma-bw-server"
	rdmaClientPodName = "rdma-bw-client"
	rdmaContainerName = "rdma-test"

	// DOCA runtime image whose perftest ships ib_write_bw built with CUDA DMA-BUF support. It has no CUDA
	// libraries: ib_write_bw loads the host driver's libcuda, which the container toolkit injects.
	defaultRDMABaseImage = "nvcr.io/nvidia/doca/doca:full-rt-3.6.0-host"

	maxLogTailBytes = 4096
)

const ibWriteBWCheckScript = `command -v ib_write_bw >/dev/null || { echo "ERROR: ib_write_bw not found; set RDMA_BASE_IMAGE to an image that provides ib_write_bw built with CUDA DMA-BUF support"; exit 1; }
`

// rdmaDeviceDetectScript auto-detects an active RDMA device, sets RDMA_DEV and RDMA_GID.
// For RoCE (Ethernet) devices, selects a RoCE v2 GID when available.
const rdmaDeviceDetectScript = `
RDMA_DEV=""
RDMA_GID=""
for path in /sys/class/infiniband/*; do
  [ -d "$path" ] || continue
  state=$(cat "$path/ports/1/state" 2>/dev/null)
  case "$state" in *ACTIVE*) ;; *) continue ;; esac
  RDMA_DEV=${path##*/}
  link=$(cat "$path/ports/1/link_layer" 2>/dev/null)
  if [ "$link" = "Ethernet" ]; then
    RDMA_GID=0
    for i in 0 1 2 3 4 5 6 7; do
      gtype=$(cat "$path/ports/1/gid_attrs/types/$i" 2>/dev/null)
      gid=$(cat "$path/ports/1/gids/$i" 2>/dev/null)
      if [ "$gtype" = "RoCE v2" ] && [ -n "$gid" ] && \
         [ "$gid" != "0000:0000:0000:0000:0000:0000:0000:0000" ]; then
        RDMA_GID=$i
        break
      fi
    done
  fi
  break
done

if [ -z "$RDMA_DEV" ]; then
  echo "ERROR: No active RDMA device found"
  echo "Available devices:"
  for path in /sys/class/infiniband/*; do
    [ -d "$path" ] || continue
    echo "  ${path##*/}: state=$(cat "$path/ports/1/state" 2>/dev/null) link=$(cat "$path/ports/1/link_layer" 2>/dev/null)"
  done
  exit 1
fi
echo "Using RDMA device: $RDMA_DEV (GID index: ${RDMA_GID:-none})"
`

// rdmaScript builds the ib_write_bw command for server (serverIP="") or client mode.
func rdmaScript(serverIP string) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString(ibWriteBWCheckScript)
	b.WriteString("nvidia-smi\n")
	b.WriteString(rdmaDeviceDetectScript)

	if serverIP != "" {
		fmt.Fprintf(&b, "sleep 5\necho 'Running RDMA write bandwidth test to %s...'\n", serverIP)
	}

	b.WriteString("ib_write_bw --use_cuda=0 --use_cuda_dmabuf")
	b.WriteString(` -d "$RDMA_DEV" ${RDMA_GID:+-x "$RDMA_GID"} -a -F --report_gbits -q 1`)
	if serverIP != "" {
		b.WriteString(" " + serverIP)
	}
	b.WriteString("\n")

	return b.String()
}

// RDMA runs a GPUDirect RDMA bandwidth test over DMA-BUF between two GPU nodes.
type RDMA struct{}

func (t *RDMA) Name() string {
	return "gpudirect-rdma-dmabuf"
}

func (t *RDMA) Run(ctx context.Context, clients *k8s.Clients, cfg certification.Config) *certification.TestResult {
	result := certification.NewTestResult(t.Name())
	defer result.Finalize()

	if !clients.HasDriverPods(ctx, cfg.Namespace) {
		result.Skip("no operator-managed driver pods found (driver may be disabled or pre-installed on host)")
		return result
	}

	timeout := cfg.ParseTimeout()

	gpuNodes, err := clients.GetGPUNodes(ctx)
	if err != nil {
		result.Fail("failed to get GPU nodes: %v", err)
		return result
	}
	if len(gpuNodes) < 2 {
		result.Skip("RDMA test requires at least 2 GPU nodes, found %d", len(gpuNodes))
		return result
	}
	result.AddDetail("found %d GPU nodes for RDMA test", len(gpuNodes))

	// Step 1: Deploy server-client ib_write_bw bandwidth test
	result.AddDetail("deploying RDMA bandwidth test: server on %s, client on %s", gpuNodes[0], gpuNodes[1])

	baseImage := cfg.RDMABaseImage
	if baseImage == "" {
		baseImage = defaultRDMABaseImage
	}

	t.cleanupRDMAPods(ctx, clients, cfg.Namespace)

	serverPod := t.buildRDMAPod(cfg.Namespace, rdmaServerPodName, gpuNodes[0], rdmaScript(""), baseImage)
	if err := clients.CreatePod(ctx, cfg.Namespace, serverPod); err != nil {
		result.Fail("failed to create RDMA server pod: %v", err)
		return result
	}
	defer t.cleanupRDMAPods(ctx, clients, cfg.Namespace)

	// Step 2: Wait for server to be running and get its IP
	var serverIP string
	err = clients.WaitForCondition(ctx, timeout, func(ctx context.Context) (bool, error) {
		pod, err := clients.GetPod(ctx, cfg.Namespace, rdmaServerPodName)
		if err != nil {
			return false, nil
		}
		if pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" {
			serverIP = pod.Status.PodIP
			return true, nil
		}
		if pod.Status.Phase == corev1.PodFailed {
			return false, fmt.Errorf("server pod failed")
		}
		return false, nil
	})
	if err != nil {
		t.attachPodLogs(ctx, clients, cfg.Namespace, rdmaServerPodName, result)
		result.Fail("RDMA server pod not running: %v", err)
		return result
	}
	result.AddDetail("RDMA server running on %s at %s", gpuNodes[0], serverIP)

	// Step 3: Deploy client on a different node
	clientPod := t.buildRDMAPod(cfg.Namespace, rdmaClientPodName, gpuNodes[1], rdmaScript(serverIP), baseImage)
	if err := clients.CreatePod(ctx, cfg.Namespace, clientPod); err != nil {
		result.Fail("failed to create RDMA client pod: %v", err)
		return result
	}

	// Step 4: Wait for bandwidth test to complete
	result.AddDetail("running RDMA write bandwidth test across nodes")
	succeeded, err := clients.WaitForPodComplete(ctx, cfg.Namespace, rdmaClientPodName, timeout)
	if err != nil {
		result.Fail("RDMA bandwidth test did not complete: %v", err)
		return result
	}
	if !succeeded {
		t.attachPodLogs(ctx, clients, cfg.Namespace, rdmaClientPodName, result)
		result.Fail("RDMA bandwidth test failed")
		return result
	}

	result.AddDetail("RDMA write bandwidth test completed successfully across 2 GPU nodes")
	return result
}

// attachPodLogs attaches the tail of a pod's logs to the result for debugging.
func (t *RDMA) attachPodLogs(ctx context.Context, clients *k8s.Clients, namespace, podName string, result *certification.TestResult) {
	logs, err := clients.GetPodLogs(ctx, namespace, podName, rdmaContainerName)
	if err != nil || logs == "" {
		return
	}
	if len(logs) > maxLogTailBytes {
		logs = logs[len(logs)-maxLogTailBytes:]
	}
	result.AddDetail("%s logs: %s", podName, strings.TrimSpace(logs))
}

func (t *RDMA) cleanupRDMAPods(ctx context.Context, clients *k8s.Clients, namespace string) {
	for _, name := range []string{rdmaServerPodName, rdmaClientPodName} {
		if err := clients.DeletePod(ctx, namespace, name); err != nil {
			log.Printf("WARNING: failed to delete RDMA pod %s: %v", name, err)
		}
	}
}

func (t *RDMA) buildRDMAPod(namespace, name, nodeName, script, baseImage string) *corev1.Pod {
	privileged := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			HostNetwork:   true,
			NodeSelector:  map[string]string{"kubernetes.io/hostname": nodeName},
			Containers: []corev1.Container{{
				Name:    rdmaContainerName,
				Image:   baseImage,
				Command: []string{"/bin/bash", "-c", script},
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"nvidia.com/gpu": resource.MustParse("1"),
					},
				},
				// Privileged is required for RDMA verbs to open uverbs devices.
				SecurityContext: &corev1.SecurityContext{
					Privileged: &privileged,
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "infiniband", MountPath: "/dev/infiniband"},
				},
			}},
			Volumes: []corev1.Volume{
				{
					Name: "infiniband",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{Path: "/dev/infiniband"},
					},
				},
			},
		},
	}
}
