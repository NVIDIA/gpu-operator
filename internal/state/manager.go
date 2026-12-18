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
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

type Manager interface {
	GetWatchSources(ctrlManager) []SyncingSource
	SyncState(ctx context.Context, customResource any, infoCatalog InfoCatalog) Results
}

type stateManager struct {
	crdKind   string
	states    []State
	client    client.Client
	namespace string
}

var _ Manager = (*stateManager)(nil)

func NewManager(crdKind string, namespace string, k8sClient client.Client, scheme *runtime.Scheme) (Manager, error) {
	states, err := newStates(crdKind, namespace, k8sClient, scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to add states: %v", err)
	}

	manager := &stateManager{
		crdKind:   crdKind,
		namespace: namespace,
		states:    states,
		client:    k8sClient,
	}
	return manager, nil
}

func (m *stateManager) GetWatchSources(ctrlManager ctrlManager) []SyncingSource {
	sourceMap := make(map[string]SyncingSource)
	for _, state := range m.states {
		wr := state.GetWatchSources(ctrlManager)
		// append to kindMap
		for name, source := range wr {
			if _, ok := sourceMap[name]; !ok {
				sourceMap[name] = source
			}
		}
	}

	sources := make([]SyncingSource, 0, len(sourceMap))
	for _, source := range sourceMap {
		sources = append(sources, source)
	}
	return sources
}

func (m *stateManager) SyncState(ctx context.Context, customResource any, infoCatalog InfoCatalog) Results {
	logger := log.FromContext(ctx)
	logger.V(consts.LogLevelInfo).Info("Syncing system state")

	managerResult := Results{
		Status: SyncStateNotReady,
	}
	statesReady := true

	for _, state := range m.states {
		logger.V(consts.LogLevelInfo).Info("Sync State", "Name", state.Name(), "Description", state.Description())
		stateCtx := log.IntoContext(ctx, logger.WithName("state").WithName(state.Name()))
		stateStart := time.Now()
		ss, err := state.Sync(stateCtx, customResource, infoCatalog)
		StateDurationSeconds.WithLabelValues(m.crdKind, state.Name()).Observe(time.Since(stateStart).Seconds())
		result := Result{StateName: state.Name(), Status: ss, ErrInfo: err}
		managerResult.StatesStatus = append(managerResult.StatesStatus, result)

		if result.Status == SyncStateNotReady || result.Status == SyncStateError {
			statesReady = false
		}

		if result.ErrInfo != nil {
			logger.V(consts.LogLevelWarning).Error(result.ErrInfo, "Error while syncing state")
		}
	}

	if statesReady {
		// Done Syncing CR
		managerResult.Status = SyncStateReady
		logger.V(consts.LogLevelInfo).Info("Sync Done for custom resource")
	} else {
		logger.V(consts.LogLevelInfo).Info("Sync not Done for custom resource")
	}

	return managerResult
}

func newStates(crdKind string, namespace string, k8sClient client.Client, scheme *runtime.Scheme) ([]State, error) {
	switch crdKind {
	case nvidiav1alpha1.NVIDIADriverCRDName:
		return newNVIDIADriverStates(k8sClient, namespace, scheme)
	case nvidiav1alpha1.GPUClusterCRDName:
		return newGPUClusterStates(k8sClient, namespace, scheme)
	default:
		break
	}
	return nil, fmt.Errorf("unsupported CRD for state manager factory: %s", crdKind)
}

func newNVIDIADriverStates(k8sClient client.Client, namespace string, scheme *runtime.Scheme) ([]State, error) {
	driverState, err := NewStateDriver(k8sClient, namespace, scheme, "/opt/gpu-operator/manifests/state-driver")
	if err != nil {
		return nil, fmt.Errorf("failed to create NVIDIA driver state: %v", err)
	}

	return []State{driverState}, nil
}

// newGPUClusterStates returns the states reconciled for a GPUCluster.
// DRADriverManifestDir contains the plugin and its ResourceSlice admission controls.
const DRADriverManifestDir = "/opt/gpu-operator/manifests/state-dra-driver"

func newGPUClusterStates(k8sClient client.Client, namespace string, scheme *runtime.Scheme) ([]State, error) {
	operands := []struct {
		name        string
		manifestDir string
		newState    func(client.Client, string, *runtime.Scheme, string) (State, error)
	}{
		// The GPU configuration manager precedes the DRA driver: the kubelet
		// plugin's gpu-config init container doesn't wait when the manager's
		// DaemonSet doesn't exist.
		{"GPU configuration manager", "/opt/gpu-operator/manifests/state-gpu-config-manager", NewStateGPUConfigManager},
		{"DRA driver", DRADriverManifestDir, NewStateDRADriver},
		{"DCGM", "/opt/gpu-operator/manifests/state-dcgm", NewStateDCGM},
		{"DCGM Exporter", "/opt/gpu-operator/manifests/state-dcgm-exporter", NewStateDCGMExporter},
		{"DRA validator", "/opt/gpu-operator/manifests/state-dra-validation", NewStateDRAValidation},
	}

	states := make([]State, 0, len(operands))
	for _, operand := range operands {
		state, err := operand.newState(k8sClient, namespace, scheme, operand.manifestDir)
		if err != nil {
			return nil, fmt.Errorf("failed to create %s state: %v", operand.name, err)
		}
		states = append(states, state)
	}
	return states, nil
}
