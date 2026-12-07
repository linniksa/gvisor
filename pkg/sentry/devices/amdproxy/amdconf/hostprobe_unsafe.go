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
	"bytes"
	"fmt"
	"path"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
)

// drmVersionNameLen is the size of the buffer used to receive the DRM
// driver name from DRM_IOCTL_VERSION.
const drmVersionNameLen = 64

// hostDeviceProber is the HostDeviceProber for the real host.
type hostDeviceProber struct {
	// devRoot is the host /dev directory.
	devRoot string
}

// NewHostDeviceProber returns a HostDeviceProber that queries the host's
// /dev/kfd and /dev/dri/renderD* device files.
func NewHostDeviceProber() HostDeviceProber {
	return &hostDeviceProber{devRoot: "/dev"}
}

func (p *hostDeviceProber) open(name string) (int, error) {
	devPath := path.Join(p.devRoot, name)
	fd, err := unix.Openat(-1, devPath, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, fmt.Errorf("failed to open %s: %w", devPath, err)
	}
	return fd, nil
}

func (p *hostDeviceProber) openRender(renderMinor uint32) (int, error) {
	return p.open(fmt.Sprintf("dri/renderD%d", renderMinor))
}

// KFDVersion implements HostDeviceProber.KFDVersion.
func (p *hostDeviceProber) KFDVersion() (KFDABIVersion, error) {
	fd, err := p.open(amdgpu.KFDDeviceName)
	if err != nil {
		return KFDABIVersion{}, err
	}
	defer unix.Close(fd)
	var args amdgpu.KFDGetVersionArgs
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(amdgpu.AMDKFD_IOC_GET_VERSION), uintptr(unsafe.Pointer(&args))); errno != 0 {
		return KFDABIVersion{}, fmt.Errorf("AMDKFD_IOC_GET_VERSION ioctl error: %w", errno)
	}
	return KFDABIVersion{Major: args.MajorVersion, Minor: args.MinorVersion}, nil
}

func (p *hostDeviceProber) GBAddrConfig(gpuID uint32) (uint32, error) {
	fd, err := p.open(amdgpu.KFDDeviceName)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	args := amdgpu.KFDGetTileConfigArgs{GPUID: gpuID}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(amdgpu.AMDKFD_IOC_GET_TILE_CONFIG), uintptr(unsafe.Pointer(&args))); errno != 0 {
		return 0, errno
	}
	return args.GbAddrConfig, nil
}

// DRMVersion implements HostDeviceProber.DRMVersion.
func (p *hostDeviceProber) DRMVersion(renderMinor uint32) (DRMVersionInfo, error) {
	fd, err := p.openRender(renderMinor)
	if err != nil {
		return DRMVersionInfo{}, err
	}
	defer unix.Close(fd)

	// The name buffer's address is passed to the kernel inside the ioctl
	// argument, so it must not move; pinning also forces heap allocation.
	var pinner runtime.Pinner
	defer pinner.Unpin()
	name := new([drmVersionNameLen]byte)
	pinner.Pin(name)
	args := amdgpu.DRMVersion{
		NameLen: drmVersionNameLen,
		Name:    amdgpu.P64(uintptr(unsafe.Pointer(name))),
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(amdgpu.DRM_IOCTL_VERSION), uintptr(unsafe.Pointer(&args))); errno != 0 {
		return DRMVersionInfo{}, fmt.Errorf("DRM_IOCTL_VERSION ioctl error: %w", errno)
	}
	// On return, NameLen is the full length of the name, which may exceed
	// the buffer.
	n := min(args.NameLen, drmVersionNameLen)
	nameBytes := name[:n]
	if i := bytes.IndexByte(nameBytes, 0); i >= 0 {
		nameBytes = nameBytes[:i]
	}
	return DRMVersionInfo{
		Name:       string(nameBytes),
		Major:      args.VersionMajor,
		Minor:      args.VersionMinor,
		Patchlevel: args.VersionPatchlevel,
	}, nil
}

// DRMUserQSupported implements HostDeviceProber.DRMUserQSupported.
func (p *hostDeviceProber) DRMUserQSupported(renderMinor uint32) (bool, error) {
	fd, err := p.openRender(renderMinor)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)

	var pinner runtime.Pinner
	defer pinner.Unpin()
	info := new(amdgpu.DRMAmdgpuInfoDevice)
	pinner.Pin(info)
	args := amdgpu.DRMAmdgpuInfo{
		ReturnPointer: amdgpu.P64(uintptr(unsafe.Pointer(info))),
		ReturnSize:    uint32(unsafe.Sizeof(*info)),
		Query:         amdgpu.AMDGPU_INFO_DEV_INFO,
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(amdgpu.DRM_IOCTL_AMDGPU_INFO), uintptr(unsafe.Pointer(&args))); errno != 0 {
		return false, fmt.Errorf("DRM_IOCTL_AMDGPU_INFO(AMDGPU_INFO_DEV_INFO) ioctl error: %w", errno)
	}
	return info.UserqIPMask != 0, nil
}
