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

package dcgmexporter

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsLegacyImage(t *testing.T) {
	const repo = "nvcr.io/nvidia/k8s/dcgm-exporter"
	const digest = "@sha256:6cb85cec88759cd5c71565db2dc9b77588ab3a43981bdc87ac5258589bdee1ed"

	tests := map[string]struct {
		image string
		want  bool
		// unknown means the tag does not name an exporter version.
		unknown bool
	}{
		"release":                {image: repo + ":4.9.0", want: true},
		"release with v prefix":  {image: repo + ":v4.9.0", want: true},
		"paired distroless":      {image: repo + ":4.7.0-4.9.0-distroless", want: true},
		"paired ubuntu":          {image: repo + ":4.4.2-4.7.0-ubuntu22.04", want: true},
		"legacy tag and digest":  {image: repo + ":4.9.0" + digest, want: true},
		"mirror with port":       {image: "mirror:5000/gpu/exporter:4.7.0-4.9.0-distroless", want: true},
		"4.10 release":           {image: repo + ":4.10.0", want: false},
		"4.10 paired":            {image: repo + ":4.8.0-4.10.0-distroless", want: false},
		"4.10 prerelease":        {image: repo + ":4.10.0-rc.1", want: false, unknown: true},
		"4.10 dotted prerelease": {image: repo + ":4.10.0.rc5", want: false, unknown: true},
		"4.10 tag and digest":    {image: repo + ":4.10.0" + digest, want: false},
		"later major":            {image: repo + ":5.0.0", want: false},
		"unknown suffix":         {image: repo + ":4.9.0-custom", want: false, unknown: true},
		"latest":                 {image: repo + ":latest", want: false, unknown: true},
		"no tag":                 {image: repo, want: false, unknown: true},
		"digest only":            {image: repo + digest, want: false, unknown: true},
		"unparseable reference":  {image: "Not A Reference", want: false, unknown: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.want, IsLegacyImage(test.image))
			legacy, versionKnown := ImageMode(test.image)
			require.Equal(t, test.want, legacy)
			require.Equal(t, !test.unknown, versionKnown)
		})
	}
}
