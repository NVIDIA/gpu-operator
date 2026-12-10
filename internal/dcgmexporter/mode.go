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
	"regexp"
	"strconv"

	"github.com/regclient/regclient/types/ref"
)

// releaseTag matches an exporter release tag (4.9.0) or a DCGM version followed by an
// exporter version (4.7.0-4.9.0). Either form can start with v and can end in a base
// image suffix, for example 4.7.0-4.9.0-distroless or 4.4.2-4.7.0-ubuntu22.04.
var releaseTag = regexp.MustCompile(
	`^v?([0-9]+)\.([0-9]+)\.[0-9]+` +
		`(?:-([0-9]+)\.([0-9]+)\.[0-9]+)?` +
		`(?:-(?:distroless|ubuntu[0-9]+\.[0-9]+|ubi[0-9]+))?$`,
)

// UnknownVersionMessage is the warning for an image whose tag does not name an exporter
// version.
const UnknownVersionMessage = "Could not read the DCGM Exporter version from the image tag, " +
	"so the Operator assumes DCGM Exporter 4.10 or later. A DCGM Exporter 4.9 or older image needs a version tag."

// IsLegacyImage reports whether image is an exporter release before 4.10. Those releases
// take their settings from env vars and serve /health on the metrics port. Every other
// image, including prereleases, unknown tags and digest-only references, uses the
// version 2 config file and the dedicated health listener, so future releases work
// without changes here.
func IsLegacyImage(image string) bool {
	legacy, _ := ImageMode(image)
	return legacy
}

// ImageMode is IsLegacyImage that also reports whether the image tag named an exporter
// version. When it did not, the image gets version 2 mode by assumption, and an older
// image would fail to start, so callers warn about it.
func ImageMode(image string) (legacy, versionKnown bool) {
	reference, err := ref.New(image)
	if err != nil {
		return false, false
	}
	match := releaseTag.FindStringSubmatch(reference.Tag)
	if match == nil {
		return false, false
	}

	major, minor := match[1], match[2]
	// In a paired tag, the second version is the exporter's.
	if match[3] != "" {
		major, minor = match[3], match[4]
	}
	majorVersion, _ := strconv.Atoi(major)
	minorVersion, _ := strconv.Atoi(minor)
	return majorVersion < 4 || (majorVersion == 4 && minorVersion < 10), true
}
