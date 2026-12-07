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

// Package amdgpu contains constants and structs from the Linux AMD GPU
// userspace ABI, as used by ROCm (libhsakmt / ROCr) and Mesa (RADV,
// radeonsi):
//
//   - the KFD compute interface on /dev/kfd (include/uapi/linux/kfd_ioctl.h,
//     kfd.go),
//   - the amdgpu DRM driver interface on /dev/dri/renderD*
//     (include/uapi/drm/amdgpu_drm.h, amdgpu_drm.go),
//   - the core DRM interface on the same render nodes
//     (include/uapi/drm/drm.h, drm.go), and
//   - the dma-buf and sync_file interfaces used to share buffers and fences
//     (include/uapi/linux/dma-buf.h and sync_file.h, dmabuf.go).
//
// All structs use the LP64 C layout (amd64 and arm64), with implicit C
// padding written out as blank fields that serialization clears. C unions
// are represented as suitably aligned opaque storage with typed accessor
// methods.
package amdgpu

import (
	"gvisor.dev/gvisor/pkg/hostarch"
)

// Device nodes.
const (
	// KFDDeviceName is the name of the KFD device node, /dev/kfd. Its major
	// number is dynamically assigned.
	KFDDeviceName = "kfd"

	// DRMMajor is the fixed char-device major of DRM device nodes
	// (/dev/dri/*), DRM_MAJOR in include/drm/drm_device.h.
	DRMMajor = 226

	// DRMRenderMinorMin is the smallest DRM render node minor
	// (/dev/dri/renderD128).
	DRMRenderMinorMin = 128

	// DRMRenderMinorLegacyMax is the last minor of the legacy render node
	// range [128, 191] (DRM_MINOR_LIMIT(DRM_MINOR_RENDER) in
	// drivers/gpu/drm/drm_drv.c), which holds only render nodes.
	DRMRenderMinorLegacyMax = 191

	// DRMExtendedMinorMin is the first extended DRM minor. Once a legacy
	// minor range is exhausted, drm_minor_alloc() allocates from
	// [DRMExtendedMinorMin, DRMMinorMax] (DRM_EXTENDED_MINOR_LIMIT). That
	// range is shared by primary and render nodes, so a minor in it does
	// not by itself identify a render node; callers must verify the node
	// type, e.g. through /sys/class/drm/renderD<N>.
	DRMExtendedMinorMin = 192

	// DRMMinorMax is the largest DRM minor, (1 << MINORBITS) - 1.
	DRMMinorMax = 1<<20 - 1
)

// IsDRMRenderMinorInRange returns true if minor is in the range of minors
// that Linux can assign to DRM render nodes: the legacy render range or the
// extended range. Extended minors may also belong to primary nodes; see
// DRMExtendedMinorMin.
func IsDRMRenderMinorInRange(minor int64) bool {
	return minor >= DRMRenderMinorMin && minor <= DRMMinorMax
}

// P64 is a __u64 ioctl argument field that holds a pointer into the calling
// process' address space. Such fields must be translated or validated before
// being passed to the host.
// +marshal strict
type P64 uint64

// Addr returns p as a hostarch.Addr.
func (p P64) Addr() hostarch.Addr {
	return hostarch.Addr(p)
}

// KFD topology properties, from drivers/gpu/drm/amd/amdkfd/kfd_sysfs.h.
// These are kernel-internal definitions, but their values are ABI: they are
// reported through the "capability", "capability2" and "debug_prop"
// properties of /sys/devices/virtual/kfd/kfd/topology/nodes/*/properties,
// which libhsakmt parses into HsaNodeProperties.
const (
	HSA_CAP_HOT_PLUGGABLE                 = 0x00000001
	HSA_CAP_ATS_PRESENT                   = 0x00000002
	HSA_CAP_SHARED_WITH_GRAPHICS          = 0x00000004
	HSA_CAP_QUEUE_SIZE_POW2               = 0x00000008
	HSA_CAP_QUEUE_SIZE_32BIT              = 0x00000010
	HSA_CAP_QUEUE_IDLE_EVENT              = 0x00000020
	HSA_CAP_VA_LIMIT                      = 0x00000040
	HSA_CAP_WATCH_POINTS_SUPPORTED        = 0x00000080
	HSA_CAP_WATCH_POINTS_TOTALBITS_MASK   = 0x00000f00
	HSA_CAP_WATCH_POINTS_TOTALBITS_SHIFT  = 8
	HSA_CAP_DOORBELL_TYPE_TOTALBITS_MASK  = 0x00003000
	HSA_CAP_DOORBELL_TYPE_TOTALBITS_SHIFT = 12

	HSA_CAP_DOORBELL_TYPE_PRE_1_0 = 0x0
	HSA_CAP_DOORBELL_TYPE_1_0     = 0x1
	HSA_CAP_DOORBELL_TYPE_2_0     = 0x2

	HSA_CAP_AQL_QUEUE_DOUBLE_MAP                           = 0x00004000
	HSA_CAP_TRAP_DEBUG_SUPPORT                             = 0x00008000
	HSA_CAP_TRAP_DEBUG_WAVE_LAUNCH_TRAP_OVERRIDE_SUPPORTED = 0x00010000
	HSA_CAP_TRAP_DEBUG_WAVE_LAUNCH_MODE_SUPPORTED          = 0x00020000
	HSA_CAP_TRAP_DEBUG_PRECISE_MEMORY_OPERATIONS_SUPPORTED = 0x00040000

	// HSA_CAP_RESERVED_WAS_SRAM_EDCSUPPORTED must be reported as 0; old
	// userspace depends on it.
	HSA_CAP_RESERVED_WAS_SRAM_EDCSUPPORTED = 0x00080000

	HSA_CAP_MEM_EDCSUPPORTED    = 0x00100000
	HSA_CAP_RASEVENTNOTIFY      = 0x00200000
	HSA_CAP_ASIC_REVISION_MASK  = 0x03c00000
	HSA_CAP_ASIC_REVISION_SHIFT = 22
	HSA_CAP_SRAM_EDCSUPPORTED   = 0x04000000

	// HSA_CAP_SVMAPI_SUPPORTED is set if the node supports AMDKFD_IOC_SVM
	// (HMM-based shared virtual memory). If it is clear, libhsakmt falls
	// back to AMDKFD_IOC_ALLOC_MEMORY_OF_GPU with
	// KFD_IOC_ALLOC_MEM_FLAGS_USERPTR for system memory.
	HSA_CAP_SVMAPI_SUPPORTED = 0x08000000

	HSA_CAP_FLAGS_COHERENTHOSTACCESS                    = 0x10000000
	HSA_CAP_TRAP_DEBUG_FIRMWARE_SUPPORTED               = 0x20000000
	HSA_CAP_TRAP_DEBUG_PRECISE_ALU_OPERATIONS_SUPPORTED = 0x40000000
	HSA_CAP_PER_QUEUE_RESET_SUPPORTED                   = 0x80000000
	HSA_CAP_RESERVED                                    = 0x000f8000
)

// KFD topology "capability2" property bits.
const (
	HSA_CAP2_PER_SDMA_QUEUE_RESET_SUPPORTED             = 0x00000001
	HSA_CAP2_TRAP_DEBUG_LDS_OUT_OF_ADDR_RANGE_SUPPORTED = 0x00000002
	HSA_CAP2_RESERVED                                   = 0xfffffffc
)

// KFD topology "debug_prop" property bits.
const (
	HSA_DBG_WATCH_ADDR_MASK_LO_BIT_MASK  = 0x0000000f
	HSA_DBG_WATCH_ADDR_MASK_LO_BIT_SHIFT = 0
	HSA_DBG_WATCH_ADDR_MASK_HI_BIT_MASK  = 0x000003f0
	HSA_DBG_WATCH_ADDR_MASK_HI_BIT_SHIFT = 4
	HSA_DBG_DISPATCH_INFO_ALWAYS_VALID   = 0x00000400
	HSA_DBG_WATCHPOINTS_EXCLUSIVE        = 0x00000800
	HSA_DBG_RESERVED                     = 0xfffffffffffff000
)

// KFD topology memory bank ("mem_banks/*/properties") heap types and flags.
const (
	HSA_MEM_HEAP_TYPE_SYSTEM      = 0
	HSA_MEM_HEAP_TYPE_FB_PUBLIC   = 1
	HSA_MEM_HEAP_TYPE_FB_PRIVATE  = 2
	HSA_MEM_HEAP_TYPE_GPU_GDS     = 3
	HSA_MEM_HEAP_TYPE_GPU_LDS     = 4
	HSA_MEM_HEAP_TYPE_GPU_SCRATCH = 5

	HSA_MEM_FLAGS_HOT_PLUGGABLE = 0x00000001
	HSA_MEM_FLAGS_NON_VOLATILE  = 0x00000002
	HSA_MEM_FLAGS_RESERVED      = 0xfffffffc
)

// KFD topology cache ("caches/*/properties") types.
const (
	HSA_CACHE_TYPE_DATA        = 0x00000001
	HSA_CACHE_TYPE_INSTRUCTION = 0x00000002
	HSA_CACHE_TYPE_CPU         = 0x00000004
	HSA_CACHE_TYPE_HSACU       = 0x00000008
	HSA_CACHE_TYPE_RESERVED    = 0xfffffff0
)

// KFD topology IO link ("io_links/*/properties" and "p2p_links/*/properties")
// types, matching the CRAT link types.
const (
	HSA_IOLINK_TYPE_UNDEFINED      = 0
	HSA_IOLINK_TYPE_HYPERTRANSPORT = 1
	HSA_IOLINK_TYPE_PCIEXPRESS     = 2
	HSA_IOLINK_TYPE_AMBA           = 3
	HSA_IOLINK_TYPE_MIPI           = 4
	HSA_IOLINK_TYPE_QPI_1_1        = 5
	HSA_IOLINK_TYPE_RESERVED1      = 6
	HSA_IOLINK_TYPE_RESERVED2      = 7
	HSA_IOLINK_TYPE_RAPID_IO       = 8
	HSA_IOLINK_TYPE_INFINIBAND     = 9
	HSA_IOLINK_TYPE_RESERVED3      = 10
	HSA_IOLINK_TYPE_XGMI           = 11
	HSA_IOLINK_TYPE_XGOP           = 12
	HSA_IOLINK_TYPE_GZ             = 13
	HSA_IOLINK_TYPE_ETHERNET_RDMA  = 14
	HSA_IOLINK_TYPE_RDMA_OTHER     = 15
	HSA_IOLINK_TYPE_OTHER          = 16
)

// KFD topology IO link flags.
const (
	HSA_IOLINK_FLAGS_ENABLED             = 1 << 0
	HSA_IOLINK_FLAGS_NON_COHERENT        = 1 << 1
	HSA_IOLINK_FLAGS_NO_ATOMICS_32_BIT   = 1 << 2
	HSA_IOLINK_FLAGS_NO_ATOMICS_64_BIT   = 1 << 3
	HSA_IOLINK_FLAGS_NO_PEER_TO_PEER_DMA = 1 << 4
	HSA_IOLINK_FLAGS_RESERVED            = 0xffffffe0
)
