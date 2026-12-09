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
	"errors"
	"slices"
	"strings"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	// Linux limits each argument or environment entry to 128 KiB on 4 KiB page systems.
	maxOptionBytes = 128*1024 - 1
	// Charge both scanned and copied bytes, with room for a typical 2 MiB process limit.
	maxOptionWork = 4 * 1024 * 1024
)

var (
	errOptionSize = errors.New("dcgmExporter.args and env contain a value larger than the 128 KiB option limit")
	errOptionWork = errors.New("dcgmExporter.args and env exceed the cumulative option expansion limit")
)

type optionExpansion struct {
	env  map[string]expandedValue
	work int
}

type expandedValue struct {
	value string
	known bool
}

// expand evaluates Kubernetes' $(NAME) and $$ syntax for explicitly declared literals.
func (e *optionExpansion) expand(input string) (expandedValue, error) {
	if len(input) > maxOptionBytes {
		return expandedValue{}, errOptionSize
	}
	if err := e.charge(len(input) + 1); err != nil {
		return expandedValue{}, err
	}
	if !strings.Contains(input, "$") {
		return expandedValue{value: input, known: true}, nil
	}

	var result strings.Builder
	write := func(part string) error {
		if len(part) > maxOptionBytes-result.Len() {
			return errOptionSize
		}
		if err := e.charge(len(part)); err != nil {
			return err
		}
		result.WriteString(part)
		return nil
	}

	known, mayContainReference := true, true
	for len(input) > 0 {
		before, rest, hasDollar := strings.Cut(input, "$")
		if err := write(before); err != nil {
			return expandedValue{}, err
		}
		if !hasDollar {
			break
		}

		part := "$"
		switch {
		case strings.HasPrefix(rest, "$"):
			rest = rest[1:]
		case mayContainReference && strings.HasPrefix(rest, "("):
			name, tail, closed := strings.Cut(rest[1:], ")")
			if closed {
				if value, exists := e.env[name]; exists && value.known {
					part = value.value
				} else {
					known = false
					part = input[len(before) : len(before)+len(name)+3]
				}
				rest = tail
			} else {
				// There is no closing parenthesis anywhere in the remaining input.
				mayContainReference = false
			}
		}
		if err := write(part); err != nil {
			return expandedValue{}, err
		}
		input = rest
	}

	return expandedValue{value: result.String(), known: known}, nil
}

// charge bounds the total work before scanning or copying another segment.
func (e *optionExpansion) charge(size int) error {
	if size > maxOptionWork-e.work {
		return errOptionWork
	}
	e.work += size
	return nil
}

// expandListenerAddress checks the values available when kubelet expands the listener.
// An environment value sees earlier variables, while an argument sees the entire environment.
func expandListenerAddress(address string, fromFlag bool, env []gpuv1.EnvVar) (expandedValue, error) {
	if !strings.Contains(address, "$") {
		return expandedValue{value: address, known: true}, nil
	}

	if !fromFlag {
		for i, variable := range slices.Backward(env) {
			if variable.Name == metricsListenEnvName {
				env = env[:i]
				break
			}
		}
	}

	expansion := optionExpansion{env: make(map[string]expandedValue)}
	for _, variable := range env {
		if err := expansion.charge(len(variable.Name) + 1); err != nil {
			return expandedValue{}, err
		}
		value, err := expansion.expand(variable.Value)
		if err != nil {
			return expandedValue{}, err
		}
		expansion.env[variable.Name] = value
	}

	return expansion.expand(address)
}
