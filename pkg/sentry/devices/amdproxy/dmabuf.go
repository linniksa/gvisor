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
	"fmt"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
)

// dmabufFD wraps a host dma-buf FD exported by amdproxy (e.g. by
// AMDKFD_IOC_EXPORT_DMABUF). Guest ioctls that consume dma-buf FDs only
// accept dmabufFDs created by the same amdproxy, and translate them to
// hostFD.
//
// dmabufFD is not savable.
type dmabufFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD
	memmap.MappableNoTrackMappings
	memmap.MappableNoHugepages

	amdp       *amdproxy
	hostFD     int32
	queue      waiter.Queue
	memmapFile fsutil.MmapPreciseFile

	// size is the size of the exported buffer object, or 0 if unknown.
	// Immutable. If it is known, guest mappings are bounded by it (rounded
	// up to a page), like Linux's dma_buf_mmap_internal().
	size uint64
	// memType is the CPU caching mode with which the exporter maps the
	// buffer object, and with which the dma-buf is mapped. Immutable.
	memType hostarch.MemoryType
}

// newDMABufFD wraps hostFD in a dmabufFD with access mode accMode and
// installs it in env's FD table (with O_CLOEXEC if cloexec is true),
// returning the guest FD and a function that uninstalls it again (see
// installFDWithRollback). size and memType describe the exported buffer
// object; callers that do not know its CPU caching mode must pass
// hostarch.MemoryTypeUncached, which is coherent with every mode.
// newDMABufFD takes ownership of hostFD, closing it on failure.
func newDMABufFD(ctx context.Context, env taskEnv, amdp *amdproxy, hostFD int32, accMode uint32, size uint64, memType hostarch.MemoryType, cloexec bool) (int32, func(), error) {
	vd := amdp.vfsObj.NewSizedAnonVirtualDentry("dmabuf", size)
	defer vd.DecRef(ctx)
	fd := &dmabufFD{
		amdp:    amdp,
		hostFD:  hostFD,
		size:    size,
		memType: memType,
	}
	if err := amdp.hostOps.NotifierAdd(hostFD, &fd.queue); err != nil {
		amdp.hostOps.Close(hostFD)
		return -1, nil, err
	}
	if err := fd.vfsfd.Init(fd, accMode, auth.CredentialsFromContext(ctx), vd.Mount(), vd.Dentry(), &vfs.FileDescriptionOptions{
		UseDentryMetadata: true,
		DenyPRead:         true,
		DenyPWrite:        true,
	}); err != nil {
		amdp.hostOps.NotifierRemove(hostFD)
		amdp.hostOps.Close(hostFD)
		return -1, nil, err
	}
	// From here, hostFD is owned by fd.memmapFile, and is closed by Release
	// (via DecRef in installFDWithRollback, or by rollback) on failure. The host exporter maps
	// the dma-buf with the buffer object's caching mode, so the sentry must
	// use the same one to avoid conflicting cache attributes.
	fd.memmapFile.SetFD(int(hostFD))
	fd.memmapFile.SetMemType(memType)
	return installFDWithRollback(ctx, env, &fd.vfsfd, cloexec)
}

// Release implements vfs.FileDescriptionImpl.Release.
func (fd *dmabufFD) Release(ctx context.Context) {
	fd.amdp.hostOps.NotifierRemove(fd.hostFD)
	fd.queue.Notify(waiter.EventHUp)
	fd.memmapFile.MappableRelease()
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (fd *dmabufFD) Ioctl(ctx context.Context, uio usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	cmd := args[1].Uint()
	cc := &ioCopyContext{ctx: ctx, io: uio}
	switch cmd {
	case amdgpu.DMA_BUF_IOCTL_SYNC:
		var sync amdgpu.DMABufSync
		if _, err := sync.CopyIn(cc, args[2].Pointer()); err != nil {
			return 0, err
		}
		if sync.Flags&^amdgpu.DMA_BUF_SYNC_VALID_FLAGS_MASK != 0 {
			return 0, linuxerr.EINVAL
		}
		n, errno := hostIoctlArgs(fd.amdp.hostOps, fd.hostFD, cmd, &sync)
		if errno != 0 {
			return 0, errno
		}
		return n, nil
	default:
		ctx.Debugf("amdproxy: unsupported dma-buf ioctl %#x", cmd)
		return 0, linuxerr.ENOTTY
	}
}

// mappedSize returns fd.size rounded up to a page, or 0 if it is unknown.
func (fd *dmabufFD) mappedSize() uint64 {
	if fd.size == 0 {
		return 0
	}
	ps := uint64(hostarch.PageSize)
	if rounded := (fd.size + ps - 1) &^ (ps - 1); rounded >= fd.size {
		return rounded
	}
	// Rounding up overflows; only whole pages can be mapped.
	return fd.size &^ (ps - 1)
}

// ConfigureMMap implements vfs.FileDescriptionImpl.ConfigureMMap.
func (fd *dmabufFD) ConfigureMMap(ctx context.Context, opts *memmap.MMapOpts) error {
	if opts.Length == 0 {
		return linuxerr.EINVAL
	}
	end := opts.Offset + opts.Length
	if end < opts.Offset {
		return linuxerr.EOVERFLOW
	}
	// Like dma_buf_mmap_internal(), which rejects mappings that extend past
	// the (page-aligned) size of the buffer.
	if fd.size != 0 && end > fd.mappedSize() {
		return linuxerr.EINVAL
	}
	return vfs.GenericProxyDeviceConfigureMMap(&fd.vfsfd, fd, opts)
}

// Translate implements memmap.Mappable.Translate.
func (fd *dmabufFD) Translate(ctx context.Context, required, optional memmap.MappableRange, at hostarch.AccessType) ([]memmap.Translation, error) {
	// mremap(2) can extend mappings beyond the range that was validated by
	// ConfigureMMap; never translate beyond the end of the buffer.
	if fd.size != 0 {
		mappedSize := fd.mappedSize()
		if required.Start >= mappedSize || required.End > mappedSize {
			return nil, &memmap.BusError{Err: linuxerr.EFAULT}
		}
		if optional.End > mappedSize {
			optional.End = mappedSize
		}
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

// EventRegister implements waiter.Waitable.EventRegister.
func (fd *dmabufFD) EventRegister(e *waiter.Entry) error {
	fd.queue.EventRegister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		fd.queue.EventUnregister(e)
		return err
	}
	return nil
}

// EventUnregister implements waiter.Waitable.EventUnregister.
func (fd *dmabufFD) EventUnregister(e *waiter.Entry) {
	fd.queue.EventUnregister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		panic(fmt.Sprint("UpdateFD:", err))
	}
}

// Readiness implements waiter.Waitable.Readiness.
func (fd *dmabufFD) Readiness(mask waiter.EventMask) waiter.EventMask {
	return fd.amdp.hostOps.NonBlockingPoll(fd.hostFD, mask)
}

// Epollable implements vfs.FileDescriptionImpl.Epollable.
func (fd *dmabufFD) Epollable() bool {
	return true
}
