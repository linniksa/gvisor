// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package amdconf

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// DriverCaps is a set of AMD GPU driver capabilities as a bitmask.
//
// +stateify savable
type DriverCaps uint16

// Individual AMD GPU driver capabilities.
const (
	// CapCompute enables ROCm compute: /dev/kfd and the KFD topology, plus
	// the amdgpu render node ioctls that ROCr needs.
	CapCompute DriverCaps = 1 << iota

	// CapUtility enables management and monitoring interfaces (e.g. the
	// read-only amdgpu info queries used by rocm-smi and amd-smi).
	CapUtility

	// CapGraphics enables the amdgpu graphics command submission paths used
	// by Mesa (RADV and radeonsi).
	CapGraphics

	// CapVideo enables the VCN/JPEG video encode and decode engines.
	CapVideo

	// CapProfiling enables GPU hardware performance counter and debugger
	// access (rocprofiler, KFD debug trap, amdgpu perfmon). It is
	// privileged: it is not covered by "all" and must be enabled
	// explicitly.
	CapProfiling

	numValidCaps int = iota
)

const (
	// AllCapabilitiesName is a special capability name that can be used to
	// represent all capabilities.
	AllCapabilitiesName = "all"

	// ValidCapabilities is the set of all valid capabilities.
	ValidCapabilities = DriverCaps(1<<numValidCaps - 1)

	// AllContainerDriverCaps is the subset of SupportedDriverCaps that is
	// enabled when "all" capabilities are requested. It excludes privileged
	// capabilities.
	AllContainerDriverCaps = CapCompute | CapUtility | CapGraphics | CapVideo

	// SupportedDriverCaps is the set of driver capabilities that are
	// supported by amdproxy.
	SupportedDriverCaps = AllContainerDriverCaps | CapProfiling

	// DefaultDriverCaps is the set of driver capabilities that are enabled
	// by default in the absence of any other configuration.
	DefaultDriverCaps = CapCompute | CapUtility
)

// individualString returns the string representation of the given
// capability. It must be one of the individual capabilities, or this will
// panic.
func (c DriverCaps) individualString() string {
	switch c {
	case CapCompute:
		return "compute"
	case CapUtility:
		return "utility"
	case CapGraphics:
		return "graphics"
	case CapVideo:
		return "video"
	case CapProfiling:
		return "profiling"
	default:
		panic(fmt.Sprintf("capability has no string mapping: %#x", uint16(c)))
	}
}

// individualCapabilityFromString returns the individual capability for the
// given string.
func individualCapabilityFromString(capName string) (DriverCaps, bool) {
	for i := 0; i < numValidCaps; i++ {
		cap := DriverCaps(1 << i)
		if cap.individualString() == capName {
			return cap, true
		}
	}
	return 0, false
}

// DriverCapsFromString creates a new capability set from the given
// comma-separated list of capability names. The returned boolean represents
// whether the "all" keyword was used. Note that the "all" keyword is not
// expanded into the set of capabilities returned here; it is up to the
// caller to decide how to handle it (usually by OR-ing in
// AllContainerDriverCaps).
func DriverCapsFromString(commaSeparatedCaps string) (DriverCaps, bool, error) {
	cs := DriverCaps(0)
	hasAll := false
	for _, capName := range strings.Split(commaSeparatedCaps, ",") {
		capName = strings.TrimSpace(capName)
		if capName == "" {
			continue
		}
		if capName == AllCapabilitiesName {
			hasAll = true
			continue
		}
		cap, ok := individualCapabilityFromString(capName)
		if !ok {
			return 0, false, fmt.Errorf("invalid AMD GPU driver capability: %q", capName)
		}
		cs |= cap
	}
	return cs, hasAll, nil
}

// String returns the comma-separated string representation of the
// capability set. Bits outside ValidCapabilities are rendered as a trailing
// hexadecimal value so that they are never silently dropped.
func (c DriverCaps) String() string {
	return strings.Join(c.Slice(), ",")
}

// Slice returns the names of the individual capabilities in the set, in bit
// order. Bits outside ValidCapabilities are rendered as a single trailing
// hexadecimal value.
func (c DriverCaps) Slice() []string {
	if c == 0 {
		return nil
	}
	names := make([]string, 0, numValidCaps+1)
	for i := 0; i < numValidCaps; i++ {
		cap := DriverCaps(1 << i)
		if c&cap != 0 {
			names = append(names, cap.individualString())
		}
	}
	if unknown := c &^ ValidCapabilities; unknown != 0 {
		names = append(names, fmt.Sprintf("%#x", uint16(unknown)))
	}
	return names
}

// PopularCapabilitySets returns the most commonly used capability sets.
func PopularCapabilitySets() []DriverCaps {
	capSets := make(map[DriverCaps]struct{})
	capSets[DefaultDriverCaps] = struct{}{}
	capSets[DefaultDriverCaps|CapGraphics] = struct{}{}
	capSets[DefaultDriverCaps|CapVideo] = struct{}{}
	capSets[AllContainerDriverCaps] = struct{}{}
	capSets[AllContainerDriverCaps|CapProfiling] = struct{}{}
	// Return as a sorted list.
	return slices.Sorted(maps.Keys(capSets))
}
