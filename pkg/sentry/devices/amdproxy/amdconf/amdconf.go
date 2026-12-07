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

// Package amdconf provides configuration structures and utilities for
// amdproxy.
//
// This package is separate from the main amdproxy package to allow reading
// and working with amdproxy configuration (driver capabilities, host
// settings and the KFD topology snapshot) without importing the full
// amdproxy package and its dependencies. runsc collects HostSettings on the
// host before entering the sandbox chroot; the sentry consumes it to build
// the sandbox's view of /sys/devices/virtual/kfd/kfd/topology and to gate
// which ioctls are forwarded.
package amdconf

import "fmt"

// Hardware support gates.
//
// amdproxy targets "Strix Halo and above": RDNA 3.5 APUs starting at gfx1151
// and later discrete or integrated parts (e.g. RDNA 4, gfx1200/gfx1201).
// Earlier targets (gfx1150 Strix Point, gfx110x RDNA 3, gfx103x RDNA 2,
// ...) are rejected unless unsupported hardware is explicitly allowed.
const (
	// MinSupportedGfxTargetVersion is the minimum supported KFD
	// gfx_target_version: gfx1151 (Strix Halo, RDNA 3.5 APU).
	MinSupportedGfxTargetVersion uint32 = 110501
)

// KFD ABI gates (include/uapi/linux/kfd_ioctl.h KFD_IOCTL_{MAJOR,MINOR}_VERSION).
const (
	// SupportedKFDMajorVersion is the only supported KFD ABI major version.
	SupportedKFDMajorVersion uint32 = 1

	// MinKFDMinorVersion is the minimum supported KFD ABI minor version.
	MinKFDMinorVersion uint32 = 16

	// CreateProcessMinKFDMinor is the KFD ABI minor version that introduced
	// AMDKFD_IOC_CREATE_PROCESS (secondary KFD process contexts).
	CreateProcessMinKFDMinor uint32 = 19
)

// amdgpu DRM driver gates (drivers/gpu/drm/amd/amdgpu/amdgpu_drv.c
// KMS_DRIVER_{MAJOR,MINOR}).
const (
	// DRMDriverName is the DRM driver name reported by DRM_IOCTL_VERSION on
	// amdgpu render nodes.
	DRMDriverName = "amdgpu"

	// MinDRMDriverMajor is the minimum supported amdgpu DRM driver major
	// version.
	MinDRMDriverMajor int32 = 3

	// MinDRMDriverMinor is the minimum supported amdgpu DRM driver minor
	// version (when the major version equals MinDRMDriverMajor).
	MinDRMDriverMinor int32 = 59

	// MinDRMUserQDriverMinor is the minimum amdgpu DRM driver minor version
	// (with major MinDRMDriverMajor) whose DRM_AMDGPU_USERQ,
	// DRM_AMDGPU_USERQ_SIGNAL and DRM_AMDGPU_USERQ_WAIT ABI amdproxy
	// supports. Driver version alone is not sufficient: user queues must
	// also be enabled by the amdgpu.user_queue module parameter or reported
	// by the device (see GPUInfo.HasUserQ).
	MinDRMUserQDriverMinor int32 = 63
)

// IsSupportedGfxTarget returns true if the given KFD gfx_target_version is
// supported by amdproxy.
func IsSupportedGfxTarget(gfxTarget uint32) bool {
	return gfxTarget >= MinSupportedGfxTargetVersion
}

// FormatGfxTarget formats a KFD gfx_target_version (major*10000 +
// minor*100 + stepping) as an LLVM AMDGPU processor name, e.g. 110501 ->
// "gfx1151", 120001 -> "gfx1201", 90010 -> "gfx90a".
func FormatGfxTarget(gfxTarget uint32) string {
	major := gfxTarget / 10000
	minor := (gfxTarget / 100) % 100
	stepping := gfxTarget % 100
	if minor > 0xf || stepping > 0xf {
		// Not representable as a processor name; fall back to the raw
		// value rather than producing an ambiguous name.
		return fmt.Sprintf("gfx_target_version=%d", gfxTarget)
	}
	return fmt.Sprintf("gfx%d%x%x", major, minor, stepping)
}

// IsSupportedKFDVersion returns true if the given KFD ABI version is
// supported by amdproxy.
func IsSupportedKFDVersion(v KFDABIVersion) bool {
	return v.Major == SupportedKFDMajorVersion && v.Minor >= MinKFDMinorVersion
}

// IsSupportedDRMVersion returns true if the given DRM driver name and
// version are supported by amdproxy.
func IsSupportedDRMVersion(name string, major, minor int32) bool {
	if name != DRMDriverName {
		return false
	}
	return major > MinDRMDriverMajor || (major == MinDRMDriverMajor && minor >= MinDRMDriverMinor)
}

// drmVersionSupportsUserQ returns true if the given amdgpu DRM driver
// version is new enough for the DRM user queue ABI.
func drmVersionSupportsUserQ(major, minor int32) bool {
	return major > MinDRMDriverMajor || (major == MinDRMDriverMajor && minor >= MinDRMUserQDriverMinor)
}

// HasCreateProcess returns true if the KFD ABI version includes
// AMDKFD_IOC_CREATE_PROCESS.
func (v KFDABIVersion) HasCreateProcess() bool {
	return v.Major == SupportedKFDMajorVersion && v.Minor >= CreateProcessMinKFDMinor
}

// String implements fmt.Stringer.
func (v KFDABIVersion) String() string {
	return fmt.Sprintf("%d.%d", v.Major, v.Minor)
}
