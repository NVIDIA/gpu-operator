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
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestApplyUpdateStrategy(t *testing.T) {
	full := intstr.FromString("100%")
	workloadDefault := appsv1.DaemonSetUpdateStrategy{
		Type:          appsv1.RollingUpdateDaemonSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &full},
	}
	rolling := func(limit intstr.IntOrString) appsv1.DaemonSetUpdateStrategy {
		return appsv1.DaemonSetUpdateStrategy{
			Type:          appsv1.RollingUpdateDaemonSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &limit},
		}
	}

	tests := map[string]struct {
		updateStrategy string
		maxUnavailable string
		want           appsv1.DaemonSetUpdateStrategy
		wantErr        bool
	}{
		"empty keeps the workload default": {want: workloadDefault},
		"a count":                          {maxUnavailable: "2", want: rolling(intstr.FromInt32(2))},
		"1%":                               {maxUnavailable: "1%", want: rolling(intstr.FromString("1%"))},
		"100%":                             {maxUnavailable: "100%", want: rolling(intstr.FromString("100%"))},
		"OnDelete replaces the strategy": {
			updateStrategy: "OnDelete", maxUnavailable: "2",
			want: appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType},
		},
		"0":             {maxUnavailable: "0", wantErr: true},
		"-1":            {maxUnavailable: "-1", wantErr: true},
		"0%":            {maxUnavailable: "0%", wantErr: true},
		"101%":          {maxUnavailable: "101%", wantErr: true},
		"+5%":           {maxUnavailable: "+5%", wantErr: true},
		"1.5%":          {maxUnavailable: "1.5%", wantErr: true},
		"leading space": {maxUnavailable: " 1", wantErr: true},
		"10%abc":        {maxUnavailable: "10%abc", wantErr: true},
		"abc":           {maxUnavailable: "abc", wantErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			strategy := *workloadDefault.DeepCopy()
			settings := &gpuv1.DaemonsetsSpec{
				UpdateStrategy: test.updateStrategy,
				RollingUpdate:  &gpuv1.RollingUpdateSpec{MaxUnavailable: test.maxUnavailable},
			}
			err := ApplyUpdateStrategy(&strategy, settings)
			if test.wantErr {
				require.EqualError(t, err, `spec.daemonsets.rollingUpdate.maxUnavailable "`+test.maxUnavailable+
					`" must be a positive whole number or a percentage from 1% to 100%`)
				require.Equal(t, workloadDefault, strategy, "a rejected limit must leave the strategy unchanged")
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, strategy)
		})
	}
}
