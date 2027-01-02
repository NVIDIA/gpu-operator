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

package certification

import (
	"testing"
	"time"
)

func TestParseTimeout(t *testing.T) {
	testCases := []struct {
		name    string
		timeout string
		want    time.Duration
	}{
		{name: "blank", timeout: "", want: DefaultTimeout},
		{name: "invalid", timeout: "abc", want: DefaultTimeout},
		{name: "negative", timeout: "-5m", want: DefaultTimeout},
		{name: "zero", timeout: "0s", want: DefaultTimeout},
		{name: "positive", timeout: "5m", want: 5 * time.Minute},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := Config{Timeout: tc.timeout}.ParseTimeout()
			if got != tc.want {
				t.Fatalf("ParseTimeout(%q) = %s, want %s", tc.timeout, got, tc.want)
			}
		})
	}
}
