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

package amdproxy

import (
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// checkKFDMMapRange validates guest mmap(2) of /dev/kfd offsets [offset,
// offset+length).
//
// Linux's kfd_mmap() decodes the mapping type and GPU from the offset.
// Guests may only map doorbells (KFD_MMAP_TYPE_DOORBELL, offsets returned by
// AMDKFD_IOC_CREATE_QUEUE) and the MMIO remap page (KFD_MMAP_TYPE_MMIO,
// returned by AMDKFD_IOC_ALLOC_MEMORY_OF_GPU) of GPUs available to fd.
// KFD_MMAP_TYPE_EVENTS is only used by APUs whose GPU shares a topology node
// with the CPU, which amdproxy does not support (signal event pages are
// buffer objects mapped through render nodes), and KFD_MMAP_TYPE_RESERVED_MEM
// is only mapped by the kernel itself (CWSR trap handlers).
func (fd *kfdFD) checkKFDMMapRange(offset, length uint64) error {
	if !fd.hasCaps(amdconf.CapCompute) {
		return linuxerr.EPERM
	}
	if length == 0 {
		return linuxerr.EINVAL
	}
	last := offset + length - 1
	if last < offset {
		return linuxerr.EOVERFLOW
	}
	// The mapping type and GPU ID must be constant over the whole range.
	mmapType := offset & amdgpu.KFD_MMAP_TYPE_MASK
	gpuID := amdgpu.KFD_MMAP_GET_GPU_ID(offset)
	if last&amdgpu.KFD_MMAP_TYPE_MASK != mmapType || amdgpu.KFD_MMAP_GET_GPU_ID(last) != gpuID {
		return linuxerr.EINVAL
	}
	switch mmapType {
	case amdgpu.KFD_MMAP_TYPE_DOORBELL, amdgpu.KFD_MMAP_TYPE_MMIO:
	default:
		return linuxerr.EINVAL
	}
	if !fd.isAllowedGPUID(gpuID) {
		return linuxerr.ENODEV
	}
	return nil
}

// ConfigureMMap implements vfs.FileDescriptionImpl.ConfigureMMap.
func (fd *kfdFD) ConfigureMMap(ctx context.Context, opts *memmap.MMapOpts) error {
	if err := fd.checkKFDMMapRange(opts.Offset, opts.Length); err != nil {
		return err
	}
	// Linux's kfd_doorbell_mmap() and kfd_mmio_mmap() require the mapping
	// to be established in its entirety, so map it into the host immediately.
	return proxyDeviceConfigureMMap(&fd.vfsfd, fd, opts)
}

// proxyDeviceConfigureMMap is equivalent to
// vfs.GenericProxyDeviceConfigureMMap, except that it permits offsets above
// math.MaxInt64: /dev/kfd mmap offsets encode the mapping type in bits 63:62
// (KFD_MMAP_TYPE_DOORBELL is 0x3 << 62), and Linux's mmap(2) takes an
// unsigned long offset on 64-bit architectures, so such offsets are valid.
func proxyDeviceConfigureMMap(fd *vfs.FileDescription, m memmap.Mappable, opts *memmap.MMapOpts) error {
	if opts.Offset+opts.Length < opts.Offset {
		return linuxerr.EOVERFLOW
	}
	// kfd_doorbell_mmap() and kfd_mmio_mmap() map uncached PCIe BARs
	// synchronously via io_remap_pfn_range(). Precommit reads can touch
	// write-only registers.
	opts.PlatformEffect = memmap.PlatformEffectPopulate
	opts.RequirePlatformEffect = true
	opts.Mappable = m
	opts.MappingIdentity = fd
	fd.IncRef()
	return nil
}

// Translate implements memmap.Mappable.Translate.
func (fd *kfdFD) Translate(ctx context.Context, required, optional memmap.MappableRange, at hostarch.AccessType) ([]memmap.Translation, error) {
	// Revalidate, since mremap(2) can extend mappings beyond the range that
	// was validated by ConfigureMMap.
	if err := fd.checkKFDMMapRange(optional.Start, optional.Length()); err != nil {
		if err := fd.checkKFDMMapRange(required.Start, required.Length()); err != nil {
			return nil, &memmap.BusError{Err: err}
		}
		optional = required
	}
	return []memmap.Translation{
		{
			Source: optional,
			File:   &fd.memmapFile,
			Offset: optional.Start,
			Perms:  hostarch.AnyAccess,
		},
	}, nil
}
