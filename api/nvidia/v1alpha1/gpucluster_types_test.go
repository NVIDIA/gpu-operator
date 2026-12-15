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

package v1alpha1

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/regclient/regclient/types/ref"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestDRADriverImagePattern(t *testing.T) {
	testCases := map[string]struct {
		image          string
		matchesPattern bool
	}{
		"basename":              {image: "dra-driver-nvidia-gpu", matchesPattern: true},
		"dotted basename":       {image: "dra.driver", matchesPattern: true},
		"underscored basename":  {image: "dra_driver", matchesPattern: true},
		"tagged reference":      {image: "registry.example.com/nvidia/dra-driver:v0.5.1", matchesPattern: true},
		"digest reference":      {image: "registry.example.com/nvidia/dra-driver@sha256:" + strings.Repeat("a", 64), matchesPattern: true},
		"registry port":         {image: "registry.example.com:5000/nvidia/dra-driver:v0.5.1", matchesPattern: true},
		"IPv6 registry":         {image: "[2001:db8::1]:5000/nvidia/dra-driver:v0.5.1", matchesPattern: true},
		"explicit empty string": {image: "", matchesPattern: false},
		"punctuation only":      {image: "!/@:", matchesPattern: false},
	}

	for name, path := range map[string]string{
		"base": "../../../config/crd/bases/nvidia.com_gpuclusters.yaml",
		"helm": "../../../deployments/gpu-operator/crds/nvidia.com_gpuclusters.yaml",
		"olm":  "../../../bundle/manifests/nvidia.com_gpuclusters.yaml",
	} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var crd apiextensionsv1.CustomResourceDefinition
			require.NoError(t, yaml.Unmarshal(data, &crd))
			require.NotEmpty(t, crd.Spec.Versions)
			for _, version := range crd.Spec.Versions {
				t.Run(version.Name, func(t *testing.T) {
					require.NotNil(t, version.Schema)
					require.NotNil(t, version.Schema.OpenAPIV3Schema)
					imageSchema := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties["draDriver"].Properties["image"]
					require.Equal(t, "string", imageSchema.Type)
					require.NotEmpty(t, imageSchema.Pattern)
					pattern, err := regexp.Compile(imageSchema.Pattern)
					require.NoError(t, err)
					// This checks only the image pattern, not cross-field admission rules.
					for name, tc := range testCases {
						t.Run(name, func(t *testing.T) {
							if tc.matchesPattern {
								_, err := ref.New(tc.image)
								require.NoError(t, err, "positive fixture must be a valid image reference")
							}
							require.Equal(t, tc.matchesPattern, pattern.MatchString(tc.image))
						})
					}
				})
			}
		})
	}
}
