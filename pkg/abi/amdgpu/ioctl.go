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

package amdgpu

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/marshal"
)

// Ioctl type ("magic") numbers.
const (
	// AMDKFD_IOCTL_BASE is the ioctl type of /dev/kfd
	// (include/uapi/linux/kfd_ioctl.h).
	AMDKFD_IOCTL_BASE = 'K'

	// DRM_IOCTL_BASE is the ioctl type of DRM device nodes
	// (include/uapi/drm/drm.h).
	DRM_IOCTL_BASE = 'd'

	// DMA_BUF_BASE is the ioctl type of dma-buf file descriptors
	// (include/uapi/linux/dma-buf.h).
	DMA_BUF_BASE = 'b'

	// SYNC_IOC_MAGIC is the ioctl type of sync_file file descriptors
	// (include/uapi/linux/sync_file.h).
	SYNC_IOC_MAGIC = '>'
)

// Driver-specific DRM ioctl numbers (DRM_IOCTL_AMDGPU_*) lie in
// [DRM_COMMAND_BASE, DRM_COMMAND_END); see include/uapi/drm/drm.h.
const (
	DRM_COMMAND_BASE = 0x40
	DRM_COMMAND_END  = 0xA0
)

// AMDKFD_IO is the AMDKFD_IO(nr) macro.
func AMDKFD_IO(nr uint32) uint32 {
	return linux.IO(AMDKFD_IOCTL_BASE, nr)
}

// AMDKFD_IOR is the AMDKFD_IOR(nr, type) macro, given sizeof(type).
func AMDKFD_IOR(nr, size uint32) uint32 {
	return linux.IOR(AMDKFD_IOCTL_BASE, nr, size)
}

// AMDKFD_IOW is the AMDKFD_IOW(nr, type) macro, given sizeof(type).
func AMDKFD_IOW(nr, size uint32) uint32 {
	return linux.IOW(AMDKFD_IOCTL_BASE, nr, size)
}

// AMDKFD_IOWR is the AMDKFD_IOWR(nr, type) macro, given sizeof(type).
func AMDKFD_IOWR(nr, size uint32) uint32 {
	return linux.IOWR(AMDKFD_IOCTL_BASE, nr, size)
}

// DRM_IO is the DRM_IO(nr) macro.
func DRM_IO(nr uint32) uint32 {
	return linux.IO(DRM_IOCTL_BASE, nr)
}

// DRM_IOR is the DRM_IOR(nr, type) macro, given sizeof(type).
func DRM_IOR(nr, size uint32) uint32 {
	return linux.IOR(DRM_IOCTL_BASE, nr, size)
}

// DRM_IOW is the DRM_IOW(nr, type) macro, given sizeof(type).
func DRM_IOW(nr, size uint32) uint32 {
	return linux.IOW(DRM_IOCTL_BASE, nr, size)
}

// DRM_IOWR is the DRM_IOWR(nr, type) macro, given sizeof(type).
func DRM_IOWR(nr, size uint32) uint32 {
	return linux.IOWR(DRM_IOCTL_BASE, nr, size)
}

// sizeOf returns the marshalled size of T, i.e. sizeof(T) in C, for encoding
// ioctl numbers.
func sizeOf[T any, PT interface {
	*T
	marshal.Marshallable
}]() uint32 {
	return uint32(PT(nil).SizeBytes())
}
