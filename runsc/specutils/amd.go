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

package specutils

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/runsc/config"
)

const (
	// AnnotationAMDProxy enables amdproxy.
	AnnotationAMDProxy = "dev.gvisor.internal.amdproxy"

	// amdDriverCapsEnv is the environment variable through which a
	// container requests AMD GPU driver capabilities, analogous to
	// NVIDIA_DRIVER_CAPABILITIES.
	amdDriverCapsEnv = "AMD_DRIVER_CAPABILITIES"

	// amdKFDDevicePath is the path of the KFD device.
	amdKFDDevicePath = "/dev/kfd"
)

// amdRenderDevRegex matches the path of a DRM render node. Primary nodes
// (/dev/dri/card*) are not matched: amdproxy only proxies render nodes.
var amdRenderDevRegex = regexp.MustCompile(`^/dev/dri/renderD(\d+)$`)

// AMDRenderMinorFromPath returns the DRM render node minor of the device at
// path, if path is /dev/dri/renderD<N> for a valid render node minor N.
func AMDRenderMinorFromPath(path string) (uint32, bool) {
	m := amdRenderDevRegex.FindStringSubmatch(path)
	if m == nil {
		return 0, false
	}
	minor, err := strconv.ParseUint(m[1], 10, 32)
	if err != nil || !amdgpu.IsDRMRenderMinorInRange(int64(minor)) {
		return 0, false
	}
	return uint32(minor), true
}

// AMDDevicesInSpec returns whether the OCI spec lists /dev/kfd, and the
// sorted, deduplicated minors of the /dev/dri/renderD* devices that it
// lists.
func AMDDevicesInSpec(spec *specs.Spec) (hasKFD bool, renderMinors []uint32) {
	if spec.Linux == nil {
		return false, nil
	}
	for _, dev := range spec.Linux.Devices {
		if dev.Path == amdKFDDevicePath {
			hasKFD = true
			continue
		}
		if minor, ok := AMDRenderMinorFromPath(dev.Path); ok {
			renderMinors = append(renderMinors, minor)
		}
	}
	slices.Sort(renderMinors)
	return hasKFD, slices.Compact(renderMinors)
}

// AMDFunctionalityRequested returns true if the container should have
// access to AMD GPU functionality based on the spec.
func AMDFunctionalityRequested(spec *specs.Spec) bool {
	hasKFD, renderMinors := AMDDevicesInSpec(spec)
	return hasKFD || len(renderMinors) > 0
}

// AMDProxyEnabled returns true if amdproxy should be enabled: it is enabled
// by flag or annotation, and the spec requests AMD GPU devices.
func AMDProxyEnabled(spec *specs.Spec, conf *config.Config) bool {
	return (conf.AMDProxy == config.AMDProxyEnabled || AnnotationToBool(spec, AnnotationAMDProxy)) && AMDFunctionalityRequested(spec)
}

// AMDProxyDriverCapsAllowed returns the AMD GPU driver capabilities that are
// allowed to be requested by the container. It never returns an empty set
// without an error: amdproxy with no allowed capabilities is unusable (see
// AMDProxyDriverCapsFromEnv).
func AMDProxyDriverCapsAllowed(conf *config.Config) (amdconf.DriverCaps, error) {
	allowedDriverCaps, hasAll, err := amdconf.DriverCapsFromString(conf.AMDProxyAllowedDriverCapabilities)
	if err != nil {
		return 0, fmt.Errorf("invalid set of allowed AMD GPU driver capabilities %q: %w", conf.AMDProxyAllowedDriverCapabilities, err)
	}
	// allowedDriverCaps is already a subset of `amdconf.SupportedDriverCaps`
	// as this was checked by `config.Config.validate`.
	if hasAll {
		allowedDriverCaps |= amdconf.AllContainerDriverCaps
	}
	if allowedDriverCaps == 0 {
		return 0, fmt.Errorf("no AMD GPU driver capabilities are allowed by --amdproxy-allowed-driver-capabilities")
	}
	return allowedDriverCaps, nil
}

// AMDProxyDriverCapsFromEnv returns the AMD GPU driver capabilities
// requested by the application via the AMD_DRIVER_CAPABILITIES env var,
// which follows the semantics of NVIDIA_DRIVER_CAPABILITIES (see
// NVProxyDriverCapsFromEnv).
//
// It never returns an empty capability set without an error: amdproxy with
// no capabilities would expose devices whose operations all fail, and the
// sandbox's seccomp filters would not permit the host ioctls that even
// capability-independent operations (e.g. AMDKFD_IOC_GET_VERSION) issue.
func AMDProxyDriverCapsFromEnv(spec *specs.Spec, conf *config.Config) (amdconf.DriverCaps, error) {
	allowedDriverCaps, err := AMDProxyDriverCapsAllowed(conf)
	if err != nil {
		return 0, err
	}
	caps, err := amdProxyDriverCapsFromEnv(spec, allowedDriverCaps)
	if err != nil {
		return 0, err
	}
	if caps == 0 {
		// Defensive: every branch above should already have rejected an
		// empty set.
		return 0, fmt.Errorf("container requests an empty set of AMD GPU driver capabilities")
	}
	return caps, nil
}

// amdProxyDriverCapsFromEnv implements AMDProxyDriverCapsFromEnv given the
// non-empty set of allowed capabilities.
func amdProxyDriverCapsFromEnv(spec *specs.Spec, allowedDriverCaps amdconf.DriverCaps) (amdconf.DriverCaps, error) {
	// Extract the set of driver capabilities requested by the application.
	var driverCapsEnvStr string
	ok := false
	if spec.Process != nil {
		driverCapsEnvStr, ok = EnvVar(spec.Process.Env, amdDriverCapsEnv)
	}
	if !ok || len(driverCapsEnvStr) == 0 {
		// Nothing requested. Fallback to amdconf.DefaultDriverCaps.
		caps := amdconf.DefaultDriverCaps & allowedDriverCaps
		if caps == 0 {
			return 0, fmt.Errorf("default AMD GPU driver capabilities (%v) have no overlap with --amdproxy-allowed-driver-capabilities (%v); set %s explicitly or widen the allowed capabilities", amdconf.DefaultDriverCaps, allowedDriverCaps, amdDriverCapsEnv)
		}
		return caps, nil
	}
	envDriverCaps, enableAll, err := amdconf.DriverCapsFromString(driverCapsEnvStr)
	if err != nil {
		return 0, fmt.Errorf("invalid set of requested AMD GPU driver capabilities %q: %w", driverCapsEnvStr, err)
	}
	if enableAll {
		// As for NVIDIA_DRIVER_CAPABILITIES, "all" expands to every allowed
		// capability, silently dropping disallowed ones.
		if intuitiveCaps := envDriverCaps | allowedDriverCaps; intuitiveCaps != allowedDriverCaps {
			log.Warningf("Container requested AMD GPU driver capabilities %q; this expands to %v which is a larger set than allowed capabilities (%v). The extra capabilities (%v) will be dropped.", driverCapsEnvStr, intuitiveCaps, allowedDriverCaps, intuitiveCaps&^allowedDriverCaps)
		}
		return allowedDriverCaps, nil
	}
	// Intersect what's requested with what's allowed.
	if driverCaps := allowedDriverCaps & envDriverCaps; driverCaps != envDriverCaps {
		return 0, fmt.Errorf(`disallowed AMD GPU driver capabilities requested: "%v" (allowed "%v"), update --amdproxy-allowed-driver-capabilities to allow them`, envDriverCaps, driverCaps)
	}
	if envDriverCaps == 0 {
		return 0, fmt.Errorf("%s=%q requests no AMD GPU driver capabilities", amdDriverCapsEnv, driverCapsEnvStr)
	}
	return envDriverCaps, nil
}
