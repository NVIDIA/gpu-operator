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

// Package apply writes resolved GPU settings through NVML: range checks, the
// ECC step and the setters.
package apply

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/NVIDIA/gpu-operator/internal/gpuconfig/config"
)

// Every error Apply returns wraps one of these.
var (
	// ErrRange marks a value outside the range the GPU reports, or a value
	// NVML rejects at write time with NVML_ERROR_INVALID_ARGUMENT.
	ErrRange = errors.New("range error")
	// ErrNVML marks an NVML read or set error other than not supported.
	ErrNVML = errors.New("NVML error")
)

// Setting names, as the configuration spells them.
const (
	PowerLimit   = "powerLimit"
	GPUClocks    = "gpuClocks"
	MemoryClocks = "memoryClocks"
	ECCMode      = "eccMode"
)

// Target is one GPU and the settings it takes.
type Target struct {
	Device Device
	config.Assignment
}

// Skip is a managed setting that wasn't written because NVML reported it, or
// the query of its range, not supported on that GPU. It isn't an error; the
// caller logs it.
type Skip struct {
	UUID    string
	Setting string
}

// Apply checks every value against its GPU's range before any write, then
// stages ECC modes, then writes the other settings one device at a time. A
// setting whose range can't be queried is skipped, so no unchecked value is
// written. Apply stops at the first error; settings already written stay
// written, and the error lists them.
func Apply(targets []Target) ([]Skip, error) {
	var skips []Skip
	plans := make([]plan, 0, len(targets))
	for _, t := range targets {
		p, err := checkRanges(t)
		if err != nil {
			return skips, err
		}
		skips = append(skips, p.skips...)
		plans = append(plans, p)
	}

	w := &written{}
	eccSkips, err := stageECC(targets, w)
	skips = append(skips, eccSkips...)
	if err != nil {
		return skips, w.wrap(err)
	}

	for _, p := range plans {
		s, err := p.write(w)
		skips = append(skips, s...)
		if err != nil {
			return skips, w.wrap(err)
		}
	}
	return skips, nil
}

// written records the settings Apply has written, per GPU in write order.
type written struct {
	uuids    []string
	settings map[string][]string
}

func (w *written) add(uuid, setting string) {
	if w.settings == nil {
		w.settings = map[string][]string{}
	}
	if _, ok := w.settings[uuid]; !ok {
		w.uuids = append(w.uuids, uuid)
	}
	w.settings[uuid] = append(w.settings[uuid], setting)
}

func (w *written) wrap(err error) error {
	if len(w.uuids) == 0 {
		return err
	}
	parts := make([]string, 0, len(w.uuids))
	for _, uuid := range w.uuids {
		parts = append(parts, uuid+": "+strings.Join(w.settings[uuid], ", "))
	}
	return fmt.Errorf("%w; written before the failure: %s", err, strings.Join(parts, "; "))
}

// plan is a target whose settings passed the range checks. A setting whose
// range query isn't supported is cleared from its Settings, so it isn't
// written, and listed in skips.
type plan struct {
	Target
	skips []Skip
}

func (p *plan) skip(setting string) {
	p.skips = append(p.skips, Skip{p.GPU.UUID, setting})
}

func checkRanges(t Target) (plan, error) {
	p := plan{Target: t}
	if err := p.checkPower(); err != nil {
		return p, err
	}
	// Both clock checks use one memory clock query, since the graphics-clock
	// query takes a memory clock.
	var mem []uint32
	var memErr error
	if t.Settings.GPUClocks != nil || t.Settings.MemoryClocks != nil {
		mem, memErr = t.Device.SupportedMemoryClocks()
	}
	if err := p.checkGPUClocks(mem, memErr); err != nil {
		return p, err
	}
	if err := p.checkMemoryClocks(mem, memErr); err != nil {
		return p, err
	}
	return p, nil
}

func (p *plan) checkPower() error {
	s := &p.Settings
	if s.PowerLimit == nil {
		return nil
	}
	lo, hi, err := p.Device.PowerLimitConstraints()
	switch {
	case errors.Is(err, ErrNotSupported):
		s.PowerLimit = nil
		p.skip(PowerLimit)
	case err != nil:
		return nvmlError(p.Target, PowerLimit, err)
	case milliwatts(*s.PowerLimit) < lo || milliwatts(*s.PowerLimit) > hi:
		return fmt.Errorf("%w: GPU %s: %s %d W (%d mW) is outside %d-%d mW",
			ErrRange, p.GPU.UUID, PowerLimit, *s.PowerLimit, milliwatts(*s.PowerLimit), lo, hi)
	}
	return nil
}

func (p *plan) checkGPUClocks(mem []uint32, memErr error) error {
	s := &p.Settings
	if s.GPUClocks == nil {
		return nil
	}
	var clocks []uint32
	err := memErr
	if err == nil {
		clocks, err = graphicsClocks(p.Device, mem)
	}
	switch {
	case errors.Is(err, ErrNotSupported):
		s.GPUClocks = nil
		p.skip(GPUClocks)
		return nil
	case err != nil:
		return nvmlError(p.Target, GPUClocks, err)
	}
	return checkClocks(p.Target, GPUClocks, *s.GPUClocks, clocks)
}

func (p *plan) checkMemoryClocks(mem []uint32, memErr error) error {
	s := &p.Settings
	if s.MemoryClocks == nil {
		return nil
	}
	switch {
	case errors.Is(memErr, ErrNotSupported):
		s.MemoryClocks = nil
		p.skip(MemoryClocks)
		return nil
	case memErr != nil:
		return nvmlError(p.Target, MemoryClocks, memErr)
	}
	return checkClocks(p.Target, MemoryClocks, *s.MemoryClocks, mem)
}

func graphicsClocks(d Device, mem []uint32) ([]uint32, error) {
	var out []uint32
	for _, m := range mem {
		g, err := d.SupportedGraphicsClocks(m)
		if err != nil {
			return nil, err
		}
		out = append(out, g...)
	}
	return out, nil
}

func checkClocks(t Target, setting string, r config.ClockRange, supported []uint32) error {
	if len(supported) == 0 {
		return fmt.Errorf("%w: GPU %s: %s: the GPU reports no supported clocks", ErrRange, t.GPU.UUID, setting)
	}
	lo, hi := slices.Min(supported), slices.Max(supported)
	if r.Min < lo || r.Max > hi {
		return fmt.Errorf("%w: GPU %s: %s %d-%d MHz is outside %d-%d MHz",
			ErrRange, t.GPU.UUID, setting, r.Min, r.Max, lo, hi)
	}
	return nil
}

// stageECC stages the ECC mode of every target that sets one. It writes the
// pending mode only where it differs, to avoid an InfoROM write on every apply.
func stageECC(targets []Target, w *written) ([]Skip, error) {
	var skips []Skip
	for _, t := range targets {
		if t.Settings.ECCMode == nil {
			continue
		}
		enabled := *t.Settings.ECCMode == config.ECCEnabled
		_, pending, err := t.Device.ECCModes()
		if err == nil && pending != enabled {
			err = t.Device.SetECCMode(enabled)
			if err == nil {
				w.add(t.GPU.UUID, ECCMode+" staged")
			}
		}
		if errors.Is(err, ErrNotSupported) {
			skips = append(skips, Skip{t.GPU.UUID, ECCMode})
			continue
		}
		if err != nil {
			return skips, nvmlError(t, ECCMode, err)
		}
	}
	return skips, nil
}

// write sets power limit and clocks on one device. Unlike ECC, these are
// written unconditionally, because a value read back can reflect what a
// workload did.
func (p plan) write(w *written) ([]Skip, error) {
	var skips []Skip
	s := p.Settings
	set := func(setting string, err error) error {
		switch {
		case err == nil:
			w.add(p.GPU.UUID, setting)
			return nil
		case errors.Is(err, ErrNotSupported):
			skips = append(skips, Skip{p.GPU.UUID, setting})
			return nil
		case errors.Is(err, ErrInvalidArgument):
			return fmt.Errorf("%w: GPU %s: %s rejected by NVML: %w", ErrRange, p.GPU.UUID, setting, err)
		default:
			return nvmlError(p.Target, setting, err)
		}
	}

	if s.PowerLimit != nil {
		if err := set(PowerLimit, p.Device.SetPowerLimit(milliwatts(*s.PowerLimit))); err != nil {
			return skips, err
		}
	}
	if s.GPUClocks != nil {
		if err := set(GPUClocks, p.Device.SetGPULockedClocks(s.GPUClocks.Min, s.GPUClocks.Max)); err != nil {
			return skips, err
		}
	}
	if s.MemoryClocks != nil {
		if err := set(MemoryClocks, p.Device.SetMemoryLockedClocks(s.MemoryClocks.Min, s.MemoryClocks.Max)); err != nil {
			return skips, err
		}
	}
	return skips, nil
}

// milliwatts converts a configured power limit; config.ParseSource
// guarantees the product fits a uint32.
func milliwatts(watts uint32) uint32 {
	return watts * 1000
}

func nvmlError(t Target, setting string, err error) error {
	return fmt.Errorf("%w: GPU %s: %s: %w", ErrNVML, t.GPU.UUID, setting, err)
}
