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
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// checkMMapRange returns the token authorizing guest mmap(2) of [offset,
// offset+length) on fd: either a token registered by
// DRM_IOCTL_AMDGPU_GEM_MMAP on fd, or a token registered for fd by
// AMDKFD_IOC_ALLOC_MEMORY_OF_GPU (KFD buffer objects are mapped through the
// render node file bound by AMDKFD_IOC_ACQUIRE_VM).
func (fd *drmRenderFD) checkMMapRange(offset, length uint64) (drmMMapToken, error) {
	if !fd.hasCaps(capsSubmit) {
		return drmMMapToken{}, linuxerr.EPERM
	}
	if length == 0 {
		return drmMMapToken{}, linuxerr.EINVAL
	}
	if offset+length < offset {
		return drmMMapToken{}, linuxerr.EOVERFLOW
	}
	// Only mmapMu (not mu) may be acquired here; see drmRenderFD.mmapMu.
	fd.mmapMu.Lock()
	if tok, ok := fd.mmapTokens[offset]; ok && tok.contains(offset, length) {
		t := *tok
		fd.mmapMu.Unlock()
		return t, nil
	}
	// Mapping a subrange of a buffer object is permitted, as in Linux's
	// drm_gem_mmap().
	for _, tok := range fd.mmapTokens {
		if tok.contains(offset, length) {
			t := *tok
			fd.mmapMu.Unlock()
			return t, nil
		}
	}
	fd.mmapMu.Unlock()
	if tok, ok := fd.amdp.LookupMMapOffset(fd.id, fd.minor, offset, length); ok {
		return drmMMapToken{
			offset:  tok.offset,
			size:    tok.size,
			memType: tok.memType,
		}, nil
	}
	// Like drm_gem_mmap_obj() for an unknown offset.
	return drmMMapToken{}, linuxerr.EACCES
}

// fileForMemType returns the view of fd.memmapFile with memory type mt.
func (fd *drmRenderFD) fileForMemType(mt hostarch.MemoryType) memmap.File {
	switch mt {
	case hostarch.MemoryTypeWriteBack:
		return &fd.memmapWB
	case hostarch.MemoryTypeWriteCombine:
		return &fd.memmapWC
	default:
		return &fd.memmapUC
	}
}

// ConfigureMMap implements vfs.FileDescriptionImpl.ConfigureMMap.
func (fd *drmRenderFD) ConfigureMMap(ctx context.Context, opts *memmap.MMapOpts) error {
	if _, err := fd.checkMMapRange(opts.Offset, opts.Length); err != nil {
		return err
	}
	return vfs.GenericProxyDeviceConfigureMMap(&fd.vfsfd, fd, opts)
}

// Translate implements memmap.Mappable.Translate.
func (fd *drmRenderFD) Translate(ctx context.Context, required, optional memmap.MappableRange, at hostarch.AccessType) ([]memmap.Translation, error) {
	// Revalidate, since mremap(2) can extend mappings beyond the range that
	// was validated by ConfigureMMap, and since the buffer object may have
	// been closed (or moved to a different domain) since.
	tok, err := fd.checkMMapRange(optional.Start, optional.Length())
	if err != nil {
		tok, err = fd.checkMMapRange(required.Start, required.Length())
		if err != nil {
			return nil, &memmap.BusError{Err: err}
		}
		optional = required
	}
	return []memmap.Translation{
		{
			Source: optional,
			File:   fd.fileForMemType(tok.memType),
			Offset: optional.Start,
			Perms:  hostarch.AnyAccess,
		},
	}, nil
}
