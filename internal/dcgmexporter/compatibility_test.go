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

// TestUsesDedicatedHealth checks which release tags select the health listener, including
// mirrored tags and digest pins.
func TestUsesDedicatedHealth(t *testing.T) {
	for image, want := range map[string]bool{
		"dcgm-exporter:4.4.2-4.7.0-ubuntu22.04":           false,
		"dcgm-exporter:4.8.4":                             false,
		"dcgm-exporter:4.9.0":                             false,
		"mirror:5000/gpu/exporter:4.7.0-4.9.0-distroless": false,
		"dcgm-exporter:4.10.0":                            true,
		"dcgm-exporter:v4.10.0":                           true,
		"dcgm-exporter:4.10.0-ubi10":                      true,
		"dcgm-exporter:4.10.0-ubuntu24.04":                true,
		"dcgm-exporter:v4.8.0-4.10.0":                     true,
		"dcgm-exporter:4.10.0-rc.1":                       false,
		"dcgm-exporter:4.8.0-4.10.0-distroless":           true,
		"dcgm-exporter:4.11.0@sha256:6cb85cec88759cd5c71565db2dc9b77588ab3a43981bdc87ac5258589bdee1ed": true,
		"dcgm-exporter:preview": false,
		"dcgm-exporter@sha256:6cb85cec88759cd5c71565db2dc9b77588ab3a43981bdc87ac5258589bdee1ed": true,
		"dcgm-exporter@sha256:2490e1dfb5baaee6765ef2841813af7d978bb459a566c22c326a8fc27c64eea9": false,
	} {
		t.Run(image, func(t *testing.T) {
			require.Equal(t, want, usesDedicatedHealth(image))
		})
	}
}
