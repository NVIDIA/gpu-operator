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

package daemonset

import (
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// ApplyUpdateStrategy changes strategy to match settings: OnDelete replaces it, a
// non-empty maxUnavailable makes it RollingUpdate with that limit, and otherwise it is left
// unchanged.
func ApplyUpdateStrategy(strategy *appsv1.DaemonSetUpdateStrategy, settings *gpuv1.DaemonsetsSpec) error {
	if settings.UpdateStrategy == string(appsv1.OnDeleteDaemonSetStrategyType) {
		*strategy = appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType}
		return nil
	}

	if settings.RollingUpdate == nil || settings.RollingUpdate.MaxUnavailable == "" {
		return nil
	}

	maxUnavailable, err := parseMaxUnavailable(settings.RollingUpdate.MaxUnavailable)
	if err != nil {
		return err
	}
	if strategy.RollingUpdate == nil {
		strategy.RollingUpdate = &appsv1.RollingUpdateDaemonSet{}
	}
	strategy.Type = appsv1.RollingUpdateDaemonSetStrategyType
	strategy.RollingUpdate.MaxUnavailable = &maxUnavailable
	return nil
}

// parseMaxUnavailable accepts a positive whole number or a percentage from 1% to 100%.
// Kubernetes would reject 0, and more than 100% means nothing for a DaemonSet.
func parseMaxUnavailable(limit string) (intstr.IntOrString, error) {
	invalid := fmt.Errorf("spec.daemonsets.rollingUpdate.maxUnavailable %q must be a positive whole number "+
		"or a percentage from 1%% to 100%%", limit)

	if number, isPercent := strings.CutSuffix(limit, "%"); isPercent {
		if len(validation.IsValidPercent(limit)) != 0 {
			return intstr.IntOrString{}, invalid
		}
		percent, err := strconv.Atoi(number)
		if err != nil || percent < 1 || percent > 100 {
			return intstr.IntOrString{}, invalid
		}
		return intstr.FromString(limit), nil
	}

	count, err := strconv.ParseInt(limit, 10, 32)
	if err != nil || count < 1 {
		return intstr.IntOrString{}, invalid
	}
	return intstr.FromInt32(int32(count)), nil
}
