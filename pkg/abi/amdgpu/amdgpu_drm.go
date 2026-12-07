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

// Constants, ioctl numbers and argument structs of the amdgpu DRM driver
// (/dev/dri/renderD*), from include/uapi/drm/amdgpu_drm.h.

package amdgpu

import "structs"

// Constants from include/uapi/drm/amdgpu_drm.h.

const (
	DRM_AMDGPU_GEM_CREATE = 0x00
	DRM_AMDGPU_GEM_MMAP   = 0x01
)

const DRM_AMDGPU_CTX = 0x02

const DRM_AMDGPU_BO_LIST = 0x03

const (
	DRM_AMDGPU_CS   = 0x04
	DRM_AMDGPU_INFO = 0x05
)

const (
	DRM_AMDGPU_GEM_METADATA  = 0x06
	DRM_AMDGPU_GEM_WAIT_IDLE = 0x07
	DRM_AMDGPU_GEM_VA        = 0x08
)

const DRM_AMDGPU_WAIT_CS = 0x09

const (
	DRM_AMDGPU_GEM_OP      = 0x10
	DRM_AMDGPU_GEM_USERPTR = 0x11
)

const DRM_AMDGPU_WAIT_FENCES = 0x12

const DRM_AMDGPU_VM = 0x13

const DRM_AMDGPU_FENCE_TO_HANDLE = 0x14

const (
	DRM_AMDGPU_SCHED = 0x15
	DRM_AMDGPU_USERQ = 0x16
)

const (
	DRM_AMDGPU_USERQ_SIGNAL = 0x17
	DRM_AMDGPU_USERQ_WAIT   = 0x18
)

const DRM_AMDGPU_GEM_LIST_HANDLES = 0x19

const DRM_AMDGPU_PROC_OPTIONS = 0x1A

const DRM_AMDGPU_UALINK_HANDLE = 0x1B

const (
	AMDGPU_GEM_DOMAIN_CPU        = 0x1
	AMDGPU_GEM_DOMAIN_GTT        = 0x2
	AMDGPU_GEM_DOMAIN_VRAM       = 0x4
	AMDGPU_GEM_DOMAIN_GDS        = 0x8
	AMDGPU_GEM_DOMAIN_GWS        = 0x10
	AMDGPU_GEM_DOMAIN_OA         = 0x20
	AMDGPU_GEM_DOMAIN_DOORBELL   = 0x40
	AMDGPU_GEM_DOMAIN_MMIO_REMAP = 0x80
	AMDGPU_GEM_DOMAIN_NPA        = 0x100
	AMDGPU_GEM_DOMAIN_MASK       = AMDGPU_GEM_DOMAIN_CPU | AMDGPU_GEM_DOMAIN_GTT | AMDGPU_GEM_DOMAIN_VRAM | AMDGPU_GEM_DOMAIN_GDS | AMDGPU_GEM_DOMAIN_GWS | AMDGPU_GEM_DOMAIN_OA | AMDGPU_GEM_DOMAIN_DOORBELL
)

const (
	AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED  = 1 << 0
	AMDGPU_GEM_CREATE_NO_CPU_ACCESS        = 1 << 1
	AMDGPU_GEM_CREATE_CPU_GTT_USWC         = 1 << 2
	AMDGPU_GEM_CREATE_VRAM_CLEARED         = 1 << 3
	AMDGPU_GEM_CREATE_VRAM_CONTIGUOUS      = 1 << 5
	AMDGPU_GEM_CREATE_VM_ALWAYS_VALID      = 1 << 6
	AMDGPU_GEM_CREATE_EXPLICIT_SYNC        = 1 << 7
	AMDGPU_GEM_CREATE_CP_MQD_GFX9          = 1 << 8
	AMDGPU_GEM_CREATE_VRAM_WIPE_ON_RELEASE = 1 << 9
	AMDGPU_GEM_CREATE_ENCRYPTED            = 1 << 10
	AMDGPU_GEM_CREATE_PREEMPTIBLE          = 1 << 11
	AMDGPU_GEM_CREATE_DISCARDABLE          = 1 << 12
	AMDGPU_GEM_CREATE_COHERENT             = 1 << 13
	AMDGPU_GEM_CREATE_UNCACHED             = 1 << 14
	AMDGPU_GEM_CREATE_EXT_COHERENT         = 1 << 15
	AMDGPU_GEM_CREATE_GFX12_DCC            = 1 << 16
)

const (
	AMDGPU_BO_LIST_OP_CREATE  = 0
	AMDGPU_BO_LIST_OP_DESTROY = 1
	AMDGPU_BO_LIST_OP_UPDATE  = 2
)

const (
	AMDGPU_CTX_OP_ALLOC_CTX         = 1
	AMDGPU_CTX_OP_FREE_CTX          = 2
	AMDGPU_CTX_OP_QUERY_STATE       = 3
	AMDGPU_CTX_OP_QUERY_STATE2      = 4
	AMDGPU_CTX_OP_GET_STABLE_PSTATE = 5
	AMDGPU_CTX_OP_SET_STABLE_PSTATE = 6
)

const AMDGPU_CTX_NO_RESET = 0

const AMDGPU_CTX_GUILTY_RESET = 1

const AMDGPU_CTX_INNOCENT_RESET = 2

const AMDGPU_CTX_UNKNOWN_RESET = 3

const (
	AMDGPU_CTX_QUERY2_FLAGS_RESET             = 1 << 0
	AMDGPU_CTX_QUERY2_FLAGS_VRAMLOST          = 1 << 1
	AMDGPU_CTX_QUERY2_FLAGS_GUILTY            = 1 << 2
	AMDGPU_CTX_QUERY2_FLAGS_RAS_CE            = 1 << 3
	AMDGPU_CTX_QUERY2_FLAGS_RAS_UE            = 1 << 4
	AMDGPU_CTX_QUERY2_FLAGS_RESET_IN_PROGRESS = 1 << 5
)

const (
	AMDGPU_CTX_PRIORITY_UNSET     = -2048
	AMDGPU_CTX_PRIORITY_VERY_LOW  = -1023
	AMDGPU_CTX_PRIORITY_LOW       = -512
	AMDGPU_CTX_PRIORITY_NORMAL    = 0
	AMDGPU_CTX_PRIORITY_HIGH      = 512
	AMDGPU_CTX_PRIORITY_VERY_HIGH = 1023
)

const (
	AMDGPU_CTX_STABLE_PSTATE_FLAGS_MASK = 0xf
	AMDGPU_CTX_STABLE_PSTATE_NONE       = 0
	AMDGPU_CTX_STABLE_PSTATE_STANDARD   = 1
	AMDGPU_CTX_STABLE_PSTATE_MIN_SCLK   = 2
	AMDGPU_CTX_STABLE_PSTATE_MIN_MCLK   = 3
	AMDGPU_CTX_STABLE_PSTATE_PEAK       = 4
)

const (
	AMDGPU_USERQ_OP_CREATE = 1
	AMDGPU_USERQ_OP_FREE   = 2
)

const (
	AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_MASK        = 0x3
	AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_SHIFT       = 0
	AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_NORMAL_LOW  = 0
	AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_LOW         = 1
	AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_NORMAL_HIGH = 2
	AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_HIGH        = 3
	AMDGPU_USERQ_CREATE_FLAGS_QUEUE_SECURE               = 1 << 2
)

const (
	AMDGPU_VM_OP_RESERVE_VMID   = 1
	AMDGPU_VM_OP_UNRESERVE_VMID = 2
)

const (
	AMDGPU_SCHED_OP_PROCESS_PRIORITY_OVERRIDE = 1
	AMDGPU_SCHED_OP_CONTEXT_PRIORITY_OVERRIDE = 2
)

const (
	AMDGPU_GEM_USERPTR_READONLY = 1 << 0
	AMDGPU_GEM_USERPTR_ANONONLY = 1 << 1
	AMDGPU_GEM_USERPTR_VALIDATE = 1 << 2
	AMDGPU_GEM_USERPTR_REGISTER = 1 << 3
)

const (
	AMDGPU_TILING_ARRAY_MODE_SHIFT = 0
	AMDGPU_TILING_ARRAY_MODE_MASK  = 0xf
)

const (
	AMDGPU_TILING_PIPE_CONFIG_SHIFT = 4
	AMDGPU_TILING_PIPE_CONFIG_MASK  = 0x1f
)

const (
	AMDGPU_TILING_TILE_SPLIT_SHIFT = 9
	AMDGPU_TILING_TILE_SPLIT_MASK  = 0x7
)

const (
	AMDGPU_TILING_MICRO_TILE_MODE_SHIFT = 12
	AMDGPU_TILING_MICRO_TILE_MODE_MASK  = 0x7
)

const (
	AMDGPU_TILING_BANK_WIDTH_SHIFT  = 15
	AMDGPU_TILING_BANK_WIDTH_MASK   = 0x3
	AMDGPU_TILING_BANK_HEIGHT_SHIFT = 17
	AMDGPU_TILING_BANK_HEIGHT_MASK  = 0x3
)

const (
	AMDGPU_TILING_MACRO_TILE_ASPECT_SHIFT = 19
	AMDGPU_TILING_MACRO_TILE_ASPECT_MASK  = 0x3
)

const (
	AMDGPU_TILING_NUM_BANKS_SHIFT = 21
	AMDGPU_TILING_NUM_BANKS_MASK  = 0x3
)

const (
	AMDGPU_TILING_SWIZZLE_MODE_SHIFT = 0
	AMDGPU_TILING_SWIZZLE_MODE_MASK  = 0x1f
)

const (
	AMDGPU_TILING_DCC_OFFSET_256B_SHIFT      = 5
	AMDGPU_TILING_DCC_OFFSET_256B_MASK       = 0xFFFFFF
	AMDGPU_TILING_DCC_PITCH_MAX_SHIFT        = 29
	AMDGPU_TILING_DCC_PITCH_MAX_MASK         = 0x3FFF
	AMDGPU_TILING_DCC_INDEPENDENT_64B_SHIFT  = 43
	AMDGPU_TILING_DCC_INDEPENDENT_64B_MASK   = 0x1
	AMDGPU_TILING_DCC_INDEPENDENT_128B_SHIFT = 44
	AMDGPU_TILING_DCC_INDEPENDENT_128B_MASK  = 0x1
)

const (
	AMDGPU_TILING_SCANOUT_SHIFT = 63
	AMDGPU_TILING_SCANOUT_MASK  = 0x1
)

const (
	AMDGPU_TILING_GFX12_SWIZZLE_MODE_SHIFT               = 0
	AMDGPU_TILING_GFX12_SWIZZLE_MODE_MASK                = 0x7
	AMDGPU_TILING_GFX12_DCC_MAX_COMPRESSED_BLOCK_SHIFT   = 3
	AMDGPU_TILING_GFX12_DCC_MAX_COMPRESSED_BLOCK_MASK    = 0x3
	AMDGPU_TILING_GFX12_DCC_NUMBER_TYPE_SHIFT            = 5
	AMDGPU_TILING_GFX12_DCC_NUMBER_TYPE_MASK             = 0x7
	AMDGPU_TILING_GFX12_DCC_DATA_FORMAT_SHIFT            = 8
	AMDGPU_TILING_GFX12_DCC_DATA_FORMAT_MASK             = 0x3f
	AMDGPU_TILING_GFX12_DCC_WRITE_COMPRESS_DISABLE_SHIFT = 14
	AMDGPU_TILING_GFX12_DCC_WRITE_COMPRESS_DISABLE_MASK  = 0x1
	AMDGPU_TILING_GFX12_SCANOUT_SHIFT                    = 63
	AMDGPU_TILING_GFX12_SCANOUT_MASK                     = 0x1
)

const (
	AMDGPU_GEM_METADATA_OP_SET_METADATA = 1
	AMDGPU_GEM_METADATA_OP_GET_METADATA = 2
)

const (
	AMDGPU_GEM_OP_GET_GEM_CREATE_INFO = 0
	AMDGPU_GEM_OP_SET_PLACEMENT       = 1
	AMDGPU_GEM_OP_GET_MAPPING_INFO    = 2
)

const AMDGPU_GEM_LIST_HANDLES_FLAG_IS_IMPORT = 1 << 0

const (
	AMDGPU_VA_OP_MAP     = 1
	AMDGPU_VA_OP_UNMAP   = 2
	AMDGPU_VA_OP_CLEAR   = 3
	AMDGPU_VA_OP_REPLACE = 4
)

const AMDGPU_VM_DELAY_UPDATE = 1 << 0

const (
	AMDGPU_VM_PAGE_READABLE   = 1 << 1
	AMDGPU_VM_PAGE_WRITEABLE  = 1 << 2
	AMDGPU_VM_PAGE_EXECUTABLE = 1 << 3
	AMDGPU_VM_PAGE_PRT        = 1 << 4
)

const (
	AMDGPU_VM_MTYPE_MASK    = 0xf << 5
	AMDGPU_VM_MTYPE_DEFAULT = 0 << 5
	AMDGPU_VM_MTYPE_NC      = 1 << 5
	AMDGPU_VM_MTYPE_WC      = 2 << 5
	AMDGPU_VM_MTYPE_CC      = 3 << 5
	AMDGPU_VM_MTYPE_UC      = 4 << 5
	AMDGPU_VM_MTYPE_RW      = 5 << 5
)

const AMDGPU_VM_PAGE_NOALLOC = 1 << 9

const (
	AMDGPU_HW_IP_GFX                = 0
	AMDGPU_HW_IP_COMPUTE            = 1
	AMDGPU_HW_IP_DMA                = 2
	AMDGPU_HW_IP_UVD                = 3
	AMDGPU_HW_IP_VCE                = 4
	AMDGPU_HW_IP_UVD_ENC            = 5
	AMDGPU_HW_IP_VCN_DEC            = 6
	AMDGPU_HW_IP_VCN_ENC            = 7
	AMDGPU_HW_IP_VCN_JPEG           = 8
	AMDGPU_HW_IP_VPE                = 9
	AMDGPU_HW_IP_NUM                = 10
	AMDGPU_HW_IP_INSTANCE_MAX_COUNT = 1
)

const (
	AMDGPU_CHUNK_ID_IB                      = 0x01
	AMDGPU_CHUNK_ID_FENCE                   = 0x02
	AMDGPU_CHUNK_ID_DEPENDENCIES            = 0x03
	AMDGPU_CHUNK_ID_SYNCOBJ_IN              = 0x04
	AMDGPU_CHUNK_ID_SYNCOBJ_OUT             = 0x05
	AMDGPU_CHUNK_ID_BO_HANDLES              = 0x06
	AMDGPU_CHUNK_ID_SCHEDULED_DEPENDENCIES  = 0x07
	AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_WAIT   = 0x08
	AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL = 0x09
	AMDGPU_CHUNK_ID_CP_GFX_SHADOW           = 0x0a
)

const (
	AMDGPU_IB_FLAG_CE                    = 1 << 0
	AMDGPU_IB_FLAG_PREAMBLE              = 1 << 1
	AMDGPU_IB_FLAG_PREEMPT               = 1 << 2
	AMDGPU_IB_FLAG_TC_WB_NOT_INVALIDATE  = 1 << 3
	AMDGPU_IB_FLAG_RESET_GDS_MAX_WAVE_ID = 1 << 4
)

const AMDGPU_IB_FLAGS_SECURE = 1 << 5

const AMDGPU_IB_FLAG_EMIT_MEM_SYNC = 1 << 6

const (
	AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ      = 0
	AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ_FD   = 1
	AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD = 2
)

const AMDGPU_CS_CHUNK_CP_GFX_SHADOW_FLAGS_INIT_SHADOW = 0x1

const (
	AMDGPU_IDS_FLAGS_FUSION                 = 0x01
	AMDGPU_IDS_FLAGS_PREEMPTION             = 0x02
	AMDGPU_IDS_FLAGS_TMZ                    = 0x04
	AMDGPU_IDS_FLAGS_CONFORMANT_TRUNC_COORD = 0x08
	AMDGPU_IDS_FLAGS_GANG_SUBMIT            = 0x10
	AMDGPU_IDS_FLAGS_MODE_MASK              = 0x300
	AMDGPU_IDS_FLAGS_MODE_SHIFT             = 0x8
	AMDGPU_IDS_FLAGS_MODE_PF                = 0x0
	AMDGPU_IDS_FLAGS_MODE_VF                = 0x1
	AMDGPU_IDS_FLAGS_MODE_PT                = 0x2
)

const AMDGPU_INFO_ACCEL_WORKING = 0x00

const AMDGPU_INFO_CRTC_FROM_ID = 0x01

const (
	AMDGPU_INFO_HW_IP_INFO  = 0x02
	AMDGPU_INFO_HW_IP_COUNT = 0x03
)

const AMDGPU_INFO_TIMESTAMP = 0x05

const (
	AMDGPU_INFO_FW_VERSION                      = 0x0e
	AMDGPU_INFO_FW_VCE                          = 0x1
	AMDGPU_INFO_FW_UVD                          = 0x2
	AMDGPU_INFO_FW_GMC                          = 0x03
	AMDGPU_INFO_FW_GFX_ME                       = 0x04
	AMDGPU_INFO_FW_GFX_PFP                      = 0x05
	AMDGPU_INFO_FW_GFX_CE                       = 0x06
	AMDGPU_INFO_FW_GFX_RLC                      = 0x07
	AMDGPU_INFO_FW_GFX_MEC                      = 0x08
	AMDGPU_INFO_FW_SMC                          = 0x0a
	AMDGPU_INFO_FW_SDMA                         = 0x0b
	AMDGPU_INFO_FW_SOS                          = 0x0c
	AMDGPU_INFO_FW_ASD                          = 0x0d
	AMDGPU_INFO_FW_VCN                          = 0x0e
	AMDGPU_INFO_FW_GFX_RLC_RESTORE_LIST_CNTL    = 0x0f
	AMDGPU_INFO_FW_GFX_RLC_RESTORE_LIST_GPM_MEM = 0x10
	AMDGPU_INFO_FW_GFX_RLC_RESTORE_LIST_SRM_MEM = 0x11
	AMDGPU_INFO_FW_DMCU                         = 0x12
	AMDGPU_INFO_FW_TA                           = 0x13
	AMDGPU_INFO_FW_DMCUB                        = 0x14
	AMDGPU_INFO_FW_TOC                          = 0x15
	AMDGPU_INFO_FW_CAP                          = 0x16
	AMDGPU_INFO_FW_GFX_RLCP                     = 0x17
	AMDGPU_INFO_FW_GFX_RLCV                     = 0x18
	AMDGPU_INFO_FW_MES_KIQ                      = 0x19
	AMDGPU_INFO_FW_MES                          = 0x1a
	AMDGPU_INFO_FW_IMU                          = 0x1b
	AMDGPU_INFO_FW_VPE                          = 0x1c
	AMDGPU_INFO_FW_MP5                          = 0x1d
)

const AMDGPU_INFO_NUM_BYTES_MOVED = 0x0f

const AMDGPU_INFO_VRAM_USAGE = 0x10

const AMDGPU_INFO_GTT_USAGE = 0x11

const AMDGPU_INFO_GDS_CONFIG = 0x13

const AMDGPU_INFO_VRAM_GTT = 0x14

const AMDGPU_INFO_READ_MMR_REG = 0x15

const AMDGPU_INFO_DEV_INFO = 0x16

const AMDGPU_INFO_VIS_VRAM_USAGE = 0x17

const AMDGPU_INFO_NUM_EVICTIONS = 0x18

const AMDGPU_INFO_MEMORY = 0x19

const AMDGPU_INFO_VCE_CLOCK_TABLE = 0x1A

const AMDGPU_INFO_VBIOS = 0x1B

const (
	AMDGPU_INFO_VBIOS_SIZE  = 0x1
	AMDGPU_INFO_VBIOS_IMAGE = 0x2
	AMDGPU_INFO_VBIOS_INFO  = 0x3
)

const AMDGPU_INFO_NUM_HANDLES = 0x1C

const AMDGPU_INFO_SENSOR = 0x1D

const (
	AMDGPU_INFO_SENSOR_GFX_SCLK               = 0x1
	AMDGPU_INFO_SENSOR_GFX_MCLK               = 0x2
	AMDGPU_INFO_SENSOR_GPU_TEMP               = 0x3
	AMDGPU_INFO_SENSOR_GPU_LOAD               = 0x4
	AMDGPU_INFO_SENSOR_GPU_AVG_POWER          = 0x5
	AMDGPU_INFO_SENSOR_VDDNB                  = 0x6
	AMDGPU_INFO_SENSOR_VDDGFX                 = 0x7
	AMDGPU_INFO_SENSOR_STABLE_PSTATE_GFX_SCLK = 0x8
	AMDGPU_INFO_SENSOR_STABLE_PSTATE_GFX_MCLK = 0x9
	AMDGPU_INFO_SENSOR_PEAK_PSTATE_GFX_SCLK   = 0xa
	AMDGPU_INFO_SENSOR_PEAK_PSTATE_GFX_MCLK   = 0xb
	AMDGPU_INFO_SENSOR_GPU_INPUT_POWER        = 0xc
)

const AMDGPU_INFO_NUM_VRAM_CPU_PAGE_FAULTS = 0x1E

const AMDGPU_INFO_VRAM_LOST_COUNTER = 0x1F

const (
	AMDGPU_INFO_RAS_ENABLED_FEATURES = 0x20
	AMDGPU_INFO_RAS_ENABLED_UMC      = 1 << 0
	AMDGPU_INFO_RAS_ENABLED_SDMA     = 1 << 1
	AMDGPU_INFO_RAS_ENABLED_GFX      = 1 << 2
	AMDGPU_INFO_RAS_ENABLED_MMHUB    = 1 << 3
	AMDGPU_INFO_RAS_ENABLED_ATHUB    = 1 << 4
	AMDGPU_INFO_RAS_ENABLED_PCIE     = 1 << 5
	AMDGPU_INFO_RAS_ENABLED_HDP      = 1 << 6
	AMDGPU_INFO_RAS_ENABLED_XGMI     = 1 << 7
	AMDGPU_INFO_RAS_ENABLED_DF       = 1 << 8
	AMDGPU_INFO_RAS_ENABLED_SMN      = 1 << 9
	AMDGPU_INFO_RAS_ENABLED_SEM      = 1 << 10
	AMDGPU_INFO_RAS_ENABLED_MP0      = 1 << 11
	AMDGPU_INFO_RAS_ENABLED_MP1      = 1 << 12
	AMDGPU_INFO_RAS_ENABLED_FUSE     = 1 << 13
)

const (
	AMDGPU_INFO_VIDEO_CAPS        = 0x21
	AMDGPU_INFO_VIDEO_CAPS_DECODE = 0
	AMDGPU_INFO_VIDEO_CAPS_ENCODE = 1
)

const AMDGPU_INFO_MAX_IBS = 0x22

const AMDGPU_INFO_GPUVM_FAULT = 0x23

const AMDGPU_INFO_UQ_FW_AREAS = 0x24

const (
	AMDGPU_INFO_MMR_SE_INDEX_SHIFT = 0
	AMDGPU_INFO_MMR_SE_INDEX_MASK  = 0xff
	AMDGPU_INFO_MMR_SH_INDEX_SHIFT = 8
	AMDGPU_INFO_MMR_SH_INDEX_MASK  = 0xff
)

const (
	AMDGPU_VRAM_TYPE_UNKNOWN = 0
	AMDGPU_VRAM_TYPE_GDDR1   = 1
	AMDGPU_VRAM_TYPE_DDR2    = 2
	AMDGPU_VRAM_TYPE_GDDR3   = 3
	AMDGPU_VRAM_TYPE_GDDR4   = 4
	AMDGPU_VRAM_TYPE_GDDR5   = 5
	AMDGPU_VRAM_TYPE_HBM     = 6
	AMDGPU_VRAM_TYPE_DDR3    = 7
	AMDGPU_VRAM_TYPE_DDR4    = 8
	AMDGPU_VRAM_TYPE_GDDR6   = 9
	AMDGPU_VRAM_TYPE_DDR5    = 10
	AMDGPU_VRAM_TYPE_LPDDR4  = 11
	AMDGPU_VRAM_TYPE_LPDDR5  = 12
	AMDGPU_VRAM_TYPE_HBM3E   = 13
	AMDGPU_VRAM_TYPE_HBM4    = 14
)

const AMDGPU_VCE_CLOCK_TABLE_ENTRIES = 6

const (
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_MPEG2     = 0
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_MPEG4     = 1
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_VC1       = 2
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_MPEG4_AVC = 3
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_HEVC      = 4
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_JPEG      = 5
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_VP9       = 6
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_AV1       = 7
	AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_COUNT     = 8
)

const (
	AMDGPU_VMHUB_TYPE_MASK  = 0xff
	AMDGPU_VMHUB_TYPE_SHIFT = 0
	AMDGPU_VMHUB_TYPE_GFX   = 0
	AMDGPU_VMHUB_TYPE_MM0   = 1
	AMDGPU_VMHUB_TYPE_MM1   = 2
)

const (
	AMDGPU_VMHUB_IDX_MASK  = 0xff00
	AMDGPU_VMHUB_IDX_SHIFT = 8
)

const (
	AMDGPU_FAMILY_UNKNOWN = 0
	AMDGPU_FAMILY_SI      = 110
	AMDGPU_FAMILY_CI      = 120
	AMDGPU_FAMILY_KV      = 125
	AMDGPU_FAMILY_VI      = 130
	AMDGPU_FAMILY_CZ      = 135
	AMDGPU_FAMILY_AI      = 141
	AMDGPU_FAMILY_RV      = 142
	AMDGPU_FAMILY_NV      = 143
	AMDGPU_FAMILY_VGH     = 144
)

const AMDGPU_FAMILY_GC_11_0_0 = 145

const AMDGPU_FAMILY_YC = 146

const (
	AMDGPU_FAMILY_GC_11_0_1 = 148
	AMDGPU_FAMILY_GC_10_3_6 = 149
	AMDGPU_FAMILY_GC_10_3_7 = 151
	AMDGPU_FAMILY_GC_11_5_0 = 150
	AMDGPU_FAMILY_GC_11_5_4 = 154
	AMDGPU_FAMILY_GC_12_0_0 = 152
)

const (
	AMDGPU_PROC_OPTIONS_OP_KFD_SIGBUS_DELAY       = 0
	AMDGPU_PROC_OPTIONS_KFD_SIGBUS_DELAY_DISABLED = 0xFFFFFFFF
)

const (
	DRM_AMDGPU_UALINK_HANDLE_OP_EXPORT = 0
	DRM_AMDGPU_UALINK_HANDLE_OP_IMPORT = 1
)

// Ioctl commands from include/uapi/drm/amdgpu_drm.h.
var (
	DRM_IOCTL_AMDGPU_GEM_CREATE       = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_CREATE, sizeOf[UnionDRMAmdgpuGemCreate]())
	DRM_IOCTL_AMDGPU_GEM_MMAP         = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_MMAP, sizeOf[UnionDRMAmdgpuGemMmap]())
	DRM_IOCTL_AMDGPU_CTX              = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_CTX, sizeOf[UnionDRMAmdgpuCtx]())
	DRM_IOCTL_AMDGPU_BO_LIST          = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_BO_LIST, sizeOf[UnionDRMAmdgpuBoList]())
	DRM_IOCTL_AMDGPU_CS               = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_CS, sizeOf[UnionDRMAmdgpuCs]())
	DRM_IOCTL_AMDGPU_INFO             = DRM_IOW(DRM_COMMAND_BASE+DRM_AMDGPU_INFO, sizeOf[DRMAmdgpuInfo]())
	DRM_IOCTL_AMDGPU_GEM_METADATA     = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_METADATA, sizeOf[DRMAmdgpuGemMetadata]())
	DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE    = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_WAIT_IDLE, sizeOf[UnionDRMAmdgpuGemWaitIdle]())
	DRM_IOCTL_AMDGPU_GEM_VA           = DRM_IOW(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_VA, sizeOf[DRMAmdgpuGemVA]())
	DRM_IOCTL_AMDGPU_WAIT_CS          = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_WAIT_CS, sizeOf[UnionDRMAmdgpuWaitCS]())
	DRM_IOCTL_AMDGPU_GEM_OP           = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_OP, sizeOf[DRMAmdgpuGemOp]())
	DRM_IOCTL_AMDGPU_GEM_USERPTR      = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_USERPTR, sizeOf[DRMAmdgpuGemUserptr]())
	DRM_IOCTL_AMDGPU_WAIT_FENCES      = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_WAIT_FENCES, sizeOf[UnionDRMAmdgpuWaitFences]())
	DRM_IOCTL_AMDGPU_VM               = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_VM, sizeOf[UnionDRMAmdgpuVM]())
	DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE  = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_FENCE_TO_HANDLE, sizeOf[UnionDRMAmdgpuFenceToHandle]())
	DRM_IOCTL_AMDGPU_SCHED            = DRM_IOW(DRM_COMMAND_BASE+DRM_AMDGPU_SCHED, sizeOf[UnionDRMAmdgpuSched]())
	DRM_IOCTL_AMDGPU_USERQ            = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_USERQ, sizeOf[UnionDRMAmdgpuUserq]())
	DRM_IOCTL_AMDGPU_USERQ_SIGNAL     = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_USERQ_SIGNAL, sizeOf[DRMAmdgpuUserqSignal]())
	DRM_IOCTL_AMDGPU_USERQ_WAIT       = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_USERQ_WAIT, sizeOf[DRMAmdgpuUserqWait]())
	DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_GEM_LIST_HANDLES, sizeOf[DRMAmdgpuGemListHandles]())
	DRM_IOCTL_AMDGPU_PROC_OPTIONS     = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_PROC_OPTIONS, sizeOf[DRMAmdgpuProcOptions]())
	DRM_IOCTL_AMDGPU_UALINK_HANDLE    = DRM_IOWR(DRM_COMMAND_BASE+DRM_AMDGPU_UALINK_HANDLE, sizeOf[UnionDRMAmdgpuUalinkHandle]())
)

// AMDGPU_TILING_SET implements the AMDGPU_TILING_SET(field, value) macro:
// it returns value placed in the tiling field described by shift and mask
// (AMDGPU_TILING_<field>_SHIFT and AMDGPU_TILING_<field>_MASK).
func AMDGPU_TILING_SET(shift, mask, value uint64) uint64 {
	return (value & mask) << shift
}

// AMDGPU_TILING_GET implements the AMDGPU_TILING_GET(value, field) macro: it
// returns the tiling field described by shift and mask from value.
func AMDGPU_TILING_GET(value, shift, mask uint64) uint64 {
	return (value >> shift) & mask
}

// DRMAmdgpuGemCreateIn is struct drm_amdgpu_gem_create_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemCreateIn struct {
	_           structs.HostLayout
	BOSize      uint64
	Alignment   uint64
	Domains     uint64
	DomainFlags uint64
}

// DRMAmdgpuGemCreateOut is struct drm_amdgpu_gem_create_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemCreateOut struct {
	_      structs.HostLayout
	Handle uint32
	Pad    uint32
}

// UnionDRMAmdgpuGemCreate is union drm_amdgpu_gem_create, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuGemCreate struct {
	_    structs.HostLayout
	Data [4]uint64
}

// DRMAmdgpuBoListIn is struct drm_amdgpu_bo_list_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuBoListIn struct {
	_          structs.HostLayout
	Operation  uint32
	ListHandle uint32
	BONumber   uint32
	BOInfoSize uint32
	BOInfoPtr  P64
}

// DRMAmdgpuBoListEntry is struct drm_amdgpu_bo_list_entry, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuBoListEntrySlice
type DRMAmdgpuBoListEntry struct {
	_          structs.HostLayout
	BOHandle   uint32
	BOPriority uint32
}

// DRMAmdgpuBoListOut is struct drm_amdgpu_bo_list_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuBoListOut struct {
	_          structs.HostLayout
	ListHandle uint32
	Pad        uint32
}

// UnionDRMAmdgpuBoList is union drm_amdgpu_bo_list, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuBoList struct {
	_    structs.HostLayout
	Data [3]uint64
}

// DRMAmdgpuCtxIn is struct drm_amdgpu_ctx_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuCtxIn struct {
	_        structs.HostLayout
	Op       uint32
	Flags    uint32
	CtxID    uint32
	Priority int32
}

// UnionDRMAmdgpuCtxOut is union drm_amdgpu_ctx_out, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// Alloc(), State() and Pstate() methods.
// +marshal strict
type UnionDRMAmdgpuCtxOut struct {
	_    structs.HostLayout
	Data [2]uint64
}

// DRMAmdgpuCtxOutAlloc is the anonymous struct drm_amdgpu_ctx_out.alloc.
// +marshal strict
type DRMAmdgpuCtxOutAlloc struct {
	_     structs.HostLayout
	CtxID uint32
	Pad   uint32
}

// DRMAmdgpuCtxOutState is the anonymous struct drm_amdgpu_ctx_out.state.
// +marshal strict
type DRMAmdgpuCtxOutState struct {
	_           structs.HostLayout
	Flags       uint64
	Hangs       uint32
	ResetStatus uint32
}

// DRMAmdgpuCtxOutPstate is the anonymous struct drm_amdgpu_ctx_out.pstate.
// +marshal strict
type DRMAmdgpuCtxOutPstate struct {
	_     structs.HostLayout
	Flags uint32
	Pad   uint32
}

// UnionDRMAmdgpuCtx is union drm_amdgpu_ctx, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuCtx struct {
	_    structs.HostLayout
	Data [2]uint64
}

// DRMAmdgpuUserqIn is struct drm_amdgpu_userq_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuUserqIn struct {
	_              structs.HostLayout
	Op             uint32
	QueueID        uint32
	IPType         uint32
	DoorbellHandle uint32
	DoorbellOffset uint32
	Flags          uint32
	QueueVA        uint64
	QueueSize      uint64
	RptrVA         uint64
	WptrVA         uint64
	// MQD points to the IP-specific MQD properties struct
	// (struct drm_amdgpu_userq_mqd_*) of MQDSize bytes.
	MQD     P64
	MQDSize uint64
}

// DRMAmdgpuUserqOut is struct drm_amdgpu_userq_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuUserqOut struct {
	_       structs.HostLayout
	QueueID uint32
	Pad     uint32
}

// UnionDRMAmdgpuUserq is union drm_amdgpu_userq, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuUserq struct {
	_    structs.HostLayout
	Data [9]uint64
}

// DRMAmdgpuUserqMqdGfx11 is struct drm_amdgpu_userq_mqd_gfx11, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuUserqMqdGfx11 struct {
	_        structs.HostLayout
	ShadowVA uint64
	CSAVA    uint64
}

// DRMAmdgpuUserqMqdSdmaGfx11 is struct drm_amdgpu_userq_mqd_sdma_gfx11, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuUserqMqdSdmaGfx11 struct {
	_     structs.HostLayout
	CSAVA uint64
}

// DRMAmdgpuUserqMqdComputeGfx11 is struct
// drm_amdgpu_userq_mqd_compute_gfx11, from include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuUserqMqdComputeGfx11 struct {
	_     structs.HostLayout
	EOPVA uint64
}

// DRMAmdgpuUserqSignal is struct drm_amdgpu_userq_signal, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuUserqSignal struct {
	_                 structs.HostLayout
	QueueID           uint32
	Pad               uint32
	SyncobjHandles    P64
	NumSyncobjHandles uint16
	Pad0              uint16
	Pad1              uint32
	BOReadHandles     P64
	BOWriteHandles    P64
	NumBOReadHandles  uint32
	NumBOWriteHandles uint32
	SyncobjPoints     P64
}

// DRMAmdgpuUserqFenceInfo is struct drm_amdgpu_userq_fence_info, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuUserqFenceInfoSlice
type DRMAmdgpuUserqFenceInfo struct {
	_     structs.HostLayout
	VA    uint64
	Value uint64
}

// DRMAmdgpuUserqWait is struct drm_amdgpu_userq_wait, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuUserqWait struct {
	_                         structs.HostLayout
	WaitqID                   uint32
	Pad                       uint32
	SyncobjHandles            P64
	SyncobjTimelineHandles    P64
	SyncobjTimelinePoints     P64
	BOReadHandles             P64
	BOWriteHandles            P64
	NumSyncobjTimelineHandles uint16
	NumFences                 uint16
	NumSyncobjHandles         uint16
	Pad0                      uint16
	NumBOReadHandles          uint32
	NumBOWriteHandles         uint32
	OutFences                 P64
}

// DRMAmdgpuVMIn is struct drm_amdgpu_vm_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuVMIn struct {
	_     structs.HostLayout
	Op    uint32
	Flags uint32
}

// DRMAmdgpuVMOut is struct drm_amdgpu_vm_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuVMOut struct {
	_     structs.HostLayout
	Flags uint64
}

// UnionDRMAmdgpuVM is union drm_amdgpu_vm, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuVM struct {
	_    structs.HostLayout
	Data [1]uint64
}

// DRMAmdgpuSchedIn is struct drm_amdgpu_sched_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuSchedIn struct {
	_        structs.HostLayout
	Op       uint32
	FD       uint32
	Priority int32
	CtxID    uint32
}

// UnionDRMAmdgpuSched is union drm_amdgpu_sched, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() methods.
// +marshal strict
type UnionDRMAmdgpuSched struct {
	_    structs.HostLayout
	Data [4]uint32
}

// DRMAmdgpuGemUserptr is struct drm_amdgpu_gem_userptr, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemUserptr struct {
	_      structs.HostLayout
	Addr   P64
	Size   uint64
	Flags  uint32
	Handle uint32
}

// DRMAmdgpuGemMetadata is struct drm_amdgpu_gem_metadata, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemMetadata struct {
	_      structs.HostLayout
	Handle uint32
	Op     uint32
	Data   DRMAmdgpuGemMetadataData
}

// DRMAmdgpuGemMetadataData is the anonymous struct
// drm_amdgpu_gem_metadata.data.
// +marshal strict
type DRMAmdgpuGemMetadataData struct {
	_             structs.HostLayout
	Flags         uint64
	TilingInfo    uint64
	DataSizeBytes uint32
	Data          [64]uint32
	_             [4]byte
}

// DRMAmdgpuGemMmapIn is struct drm_amdgpu_gem_mmap_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemMmapIn struct {
	_      structs.HostLayout
	Handle uint32
	Pad    uint32
}

// DRMAmdgpuGemMmapOut is struct drm_amdgpu_gem_mmap_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemMmapOut struct {
	_ structs.HostLayout
	// AddrPtr is, despite its name, not an address: it is the fake mmap
	// offset (from the DRM vma offset manager) to pass to mmap(2) on the
	// render node to CPU-map the BO.
	AddrPtr uint64
}

// UnionDRMAmdgpuGemMmap is union drm_amdgpu_gem_mmap, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuGemMmap struct {
	_    structs.HostLayout
	Data [1]uint64
}

// DRMAmdgpuGemWaitIdleIn is struct drm_amdgpu_gem_wait_idle_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemWaitIdleIn struct {
	_       structs.HostLayout
	Handle  uint32
	Flags   uint32
	Timeout uint64
}

// DRMAmdgpuGemWaitIdleOut is struct drm_amdgpu_gem_wait_idle_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemWaitIdleOut struct {
	_      structs.HostLayout
	Status uint32
	Domain uint32
}

// UnionDRMAmdgpuGemWaitIdle is union drm_amdgpu_gem_wait_idle, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuGemWaitIdle struct {
	_    structs.HostLayout
	Data [2]uint64
}

// DRMAmdgpuWaitCSIn is struct drm_amdgpu_wait_cs_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuWaitCSIn struct {
	_          structs.HostLayout
	Handle     uint64
	Timeout    uint64
	IPType     uint32
	IPInstance uint32
	Ring       uint32
	CtxID      uint32
}

// DRMAmdgpuWaitCSOut is struct drm_amdgpu_wait_cs_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuWaitCSOut struct {
	_      structs.HostLayout
	Status uint64
}

// UnionDRMAmdgpuWaitCS is union drm_amdgpu_wait_cs, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuWaitCS struct {
	_    structs.HostLayout
	Data [4]uint64
}

// DRMAmdgpuFence is struct drm_amdgpu_fence, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuFenceSlice
type DRMAmdgpuFence struct {
	_          structs.HostLayout
	CtxID      uint32
	IPType     uint32
	IPInstance uint32
	Ring       uint32
	SeqNo      uint64
}

// DRMAmdgpuWaitFencesIn is struct drm_amdgpu_wait_fences_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuWaitFencesIn struct {
	_          structs.HostLayout
	Fences     P64
	FenceCount uint32
	WaitAll    uint32
	TimeoutNS  uint64
}

// DRMAmdgpuWaitFencesOut is struct drm_amdgpu_wait_fences_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuWaitFencesOut struct {
	_             structs.HostLayout
	Status        uint32
	FirstSignaled uint32
}

// UnionDRMAmdgpuWaitFences is union drm_amdgpu_wait_fences, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuWaitFences struct {
	_    structs.HostLayout
	Data [3]uint64
}

// DRMAmdgpuGemVMEntry is struct drm_amdgpu_gem_vm_entry, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuGemVMEntrySlice
type DRMAmdgpuGemVMEntry struct {
	_      structs.HostLayout
	Addr   uint64
	Size   uint64
	Offset uint64
	Flags  uint64
}

// DRMAmdgpuGemOp is struct drm_amdgpu_gem_op, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemOp struct {
	_      structs.HostLayout
	Handle uint32
	Op     uint32
	// Value is an input or output value whose meaning depends on Op. For
	// AMDGPU_GEM_OP_GET_MAPPING_INFO it is a pointer to an array of
	// NumEntries DRMAmdgpuGemVMEntry in the calling process; it is
	// therefore a uint64, not a P64.
	Value      uint64
	NumEntries uint32
	Padding    uint32
}

// DRMAmdgpuGemListHandles is struct drm_amdgpu_gem_list_handles, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemListHandles struct {
	_          structs.HostLayout
	Entries    P64
	NumEntries uint32
	Padding    uint32
}

// DRMAmdgpuGemListHandlesEntry is struct drm_amdgpu_gem_list_handles_entry,
// from include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuGemListHandlesEntrySlice
type DRMAmdgpuGemListHandlesEntry struct {
	_                structs.HostLayout
	GemHandle        uint32
	Flags            uint32
	Size             uint64
	PreferredDomains uint64
	AllocFlags       uint64
	Alignment        uint64
}

// DRMAmdgpuGemVA is struct drm_amdgpu_gem_va, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuGemVA struct {
	_                        structs.HostLayout
	Handle                   uint32
	Pad                      uint32
	Operation                uint32
	Flags                    uint32
	VAAddress                uint64
	OffsetInBO               uint64
	MapSize                  uint64
	VMTimelinePoint          uint64
	VMTimelineSyncobjOut     uint32
	NumSyncobjHandles        uint32
	InputFenceSyncobjHandles P64
}

// DRMAmdgpuCsChunk is struct drm_amdgpu_cs_chunk, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuCsChunkSlice
type DRMAmdgpuCsChunk struct {
	_         structs.HostLayout
	ChunkID   uint32
	LengthDW  uint32
	ChunkData P64
}

// DRMAmdgpuCsIn is struct drm_amdgpu_cs_in, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuCsIn struct {
	_            structs.HostLayout
	CtxID        uint32
	BOListHandle uint32
	NumChunks    uint32
	Flags        uint32
	Chunks       P64
}

// DRMAmdgpuCsOut is struct drm_amdgpu_cs_out, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuCsOut struct {
	_      structs.HostLayout
	Handle uint64
}

// UnionDRMAmdgpuCs is union drm_amdgpu_cs, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuCs struct {
	_    structs.HostLayout
	Data [3]uint64
}

// DRMAmdgpuCsChunkIB is struct drm_amdgpu_cs_chunk_ib, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuCsChunkIB struct {
	_          structs.HostLayout
	Pad        uint32
	Flags      uint32
	VAStart    uint64
	IBBytes    uint32
	IPType     uint32
	IPInstance uint32
	Ring       uint32
}

// DRMAmdgpuCsChunkDep is struct drm_amdgpu_cs_chunk_dep, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuCsChunkDepSlice
type DRMAmdgpuCsChunkDep struct {
	_          structs.HostLayout
	IPType     uint32
	IPInstance uint32
	Ring       uint32
	CtxID      uint32
	Handle     uint64
}

// DRMAmdgpuCsChunkFence is struct drm_amdgpu_cs_chunk_fence, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuCsChunkFence struct {
	_      structs.HostLayout
	Handle uint32
	Offset uint32
}

// DRMAmdgpuCsChunkSem is struct drm_amdgpu_cs_chunk_sem, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuCsChunkSemSlice
type DRMAmdgpuCsChunkSem struct {
	_      structs.HostLayout
	Handle uint32
}

// DRMAmdgpuCsChunkSyncobj is struct drm_amdgpu_cs_chunk_syncobj, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict slice:DRMAmdgpuCsChunkSyncobjSlice
type DRMAmdgpuCsChunkSyncobj struct {
	_      structs.HostLayout
	Handle uint32
	Flags  uint32
	Point  uint64
}

// UnionDRMAmdgpuFenceToHandle is union drm_amdgpu_fence_to_handle, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuFenceToHandle struct {
	_    structs.HostLayout
	Data [4]uint64
}

// DRMAmdgpuFenceToHandleIn is the anonymous struct
// drm_amdgpu_fence_to_handle.in.
// +marshal strict
type DRMAmdgpuFenceToHandleIn struct {
	_     structs.HostLayout
	Fence DRMAmdgpuFence
	What  uint32
	Pad   uint32
}

// DRMAmdgpuFenceToHandleOut is the anonymous struct
// drm_amdgpu_fence_to_handle.out.
// +marshal strict
type DRMAmdgpuFenceToHandleOut struct {
	_      structs.HostLayout
	Handle uint32
}

// DRMAmdgpuCsChunkData is struct drm_amdgpu_cs_chunk_data, from
// include/uapi/drm/amdgpu_drm.h.
//
// The anonymous union members of the C struct are accessed through the
// IBData() and FenceData() methods.
// +marshal strict
type DRMAmdgpuCsChunkData struct {
	_    structs.HostLayout
	Data [4]uint64
}

// DRMAmdgpuCsChunkCpGfxShadow is struct drm_amdgpu_cs_chunk_cp_gfx_shadow,
// from include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuCsChunkCpGfxShadow struct {
	_        structs.HostLayout
	ShadowVA uint64
	CSAVA    uint64
	GDSVA    uint64
	Flags    uint64
}

// DRMAmdgpuQueryFW is struct drm_amdgpu_query_fw, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuQueryFW struct {
	_          structs.HostLayout
	FWType     uint32
	IPInstance uint32
	Index      uint32
	Pad        uint32
}

// DRMAmdgpuInfo is struct drm_amdgpu_info, from
// include/uapi/drm/amdgpu_drm.h.
//
// The anonymous union members of the C struct are accessed through the
// ModeCRTC(), QueryHWIP(), ReadMMRReg(), QueryFW(), VbiosInfo(), SensorInfo() and VideoCap() methods.
// +marshal strict
type DRMAmdgpuInfo struct {
	_             structs.HostLayout
	ReturnPointer P64
	ReturnSize    uint32
	Query         uint32
	Data          [4]uint32
}

// DRMAmdgpuInfoModeCrtc is the anonymous struct drm_amdgpu_info.mode_crtc.
// +marshal strict
type DRMAmdgpuInfoModeCrtc struct {
	_   structs.HostLayout
	ID  uint32
	Pad uint32
}

// DRMAmdgpuInfoQueryHWIP is the anonymous struct
// drm_amdgpu_info.query_hw_ip.
// +marshal strict
type DRMAmdgpuInfoQueryHWIP struct {
	_          structs.HostLayout
	Type       uint32
	IPInstance uint32
}

// DRMAmdgpuInfoReadMMRReg is the anonymous struct
// drm_amdgpu_info.read_mmr_reg.
// +marshal strict
type DRMAmdgpuInfoReadMMRReg struct {
	_           structs.HostLayout
	DwordOffset uint32
	Count       uint32
	Instance    uint32
	Flags       uint32
}

// DRMAmdgpuInfoVbiosInfo is the anonymous struct drm_amdgpu_info.vbios_info.
// +marshal strict
type DRMAmdgpuInfoVbiosInfo struct {
	_      structs.HostLayout
	Type   uint32
	Offset uint32
}

// DRMAmdgpuInfoSensorInfo is the anonymous struct
// drm_amdgpu_info.sensor_info.
// +marshal strict
type DRMAmdgpuInfoSensorInfo struct {
	_    structs.HostLayout
	Type uint32
}

// DRMAmdgpuInfoVideoCap is the anonymous struct drm_amdgpu_info.video_cap.
// +marshal strict
type DRMAmdgpuInfoVideoCap struct {
	_    structs.HostLayout
	Type uint32
}

// DRMAmdgpuInfoGDS is struct drm_amdgpu_info_gds, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoGDS struct {
	_                      structs.HostLayout
	GDSGFXPartitionSize    uint32
	ComputePartitionSize   uint32
	GDSTotalSize           uint32
	GWSPerGFXPartition     uint32
	GWSPerComputePartition uint32
	OAPerGFXPartition      uint32
	OAPerComputePartition  uint32
	Pad                    uint32
}

// DRMAmdgpuInfoVramGtt is struct drm_amdgpu_info_vram_gtt, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoVramGtt struct {
	_                     structs.HostLayout
	VRAMSize              uint64
	VRAMCPUAccessibleSize uint64
	GTTSize               uint64
}

// DRMAmdgpuHeapInfo is struct drm_amdgpu_heap_info, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuHeapInfo struct {
	_              structs.HostLayout
	TotalHeapSize  uint64
	UsableHeapSize uint64
	HeapUsage      uint64
	MaxAllocation  uint64
}

// DRMAmdgpuInfoMemory is struct drm_amdgpu_memory_info, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoMemory struct {
	_                 structs.HostLayout
	VRAM              DRMAmdgpuHeapInfo
	CPUAccessibleVRAM DRMAmdgpuHeapInfo
	GTT               DRMAmdgpuHeapInfo
}

// DRMAmdgpuInfoFirmware is struct drm_amdgpu_info_firmware, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoFirmware struct {
	_       structs.HostLayout
	Ver     uint32
	Feature uint32
}

// DRMAmdgpuInfoVbios is struct drm_amdgpu_info_vbios, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoVbios struct {
	_           structs.HostLayout
	Name        [64]uint8
	VbiosPn     [64]uint8
	Version     uint32
	Pad         uint32
	VbiosVerStr [32]uint8
	Date        [32]uint8
}

// +marshal
type cuBitmapRow [4]uint32

// DRMAmdgpuInfoDevice is struct drm_amdgpu_info_device, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoDevice struct {
	_                        structs.HostLayout
	DeviceID                 uint32
	ChipRev                  uint32
	ExternalRev              uint32
	PCIRev                   uint32
	Family                   uint32
	NumShaderEngines         uint32
	NumShaderArraysPerEngine uint32
	GPUCounterFreq           uint32
	MaxEngineClock           uint64
	MaxMemoryClock           uint64
	CUActiveNumber           uint32
	CUAoMask                 uint32
	CUBitmap                 [4]cuBitmapRow
	EnabledRBPipesMask       uint32
	NumRBPipes               uint32
	NumHWGFXContexts         uint32
	PCIEGen                  uint32
	IDsFlags                 uint64
	VirtualAddressOffset     uint64
	VirtualAddressMax        uint64
	VirtualAddressAlignment  uint32
	PteFragmentSize          uint32
	GartPageSize             uint32
	CERamSize                uint32
	VRAMType                 uint32
	VRAMBitWidth             uint32
	VCEHarvestConfig         uint32
	GcDoubleOffchipLDSBuf    uint32
	PrimBufGPUAddr           uint64
	PosBufGPUAddr            uint64
	CntlSbBufGPUAddr         uint64
	ParamBufGPUAddr          uint64
	PrimBufSize              uint32
	PosBufSize               uint32
	CntlSbBufSize            uint32
	ParamBufSize             uint32
	WaveFrontSize            uint32
	NumShaderVisibleVGPRs    uint32
	NumCUPerSh               uint32
	NumTCCBlocks             uint32
	GsVgtTableDepth          uint32
	GsPrimBufferDepth        uint32
	MaxGsWavesPerVgt         uint32
	PCIENumLanes             uint32
	CUAoBitmap               [4]cuBitmapRow
	HighVAOffset             uint64
	HighVAMax                uint64
	PaScTileSteeringOverride uint32
	Pad                      uint32
	TCCDisabledMask          uint64
	MinEngineClock           uint64
	MinMemoryClock           uint64
	TCPCacheSize             uint32
	NumSQCPerWGP             uint32
	SQCDataCacheSize         uint32
	SQCInstCacheSize         uint32
	GL1CCacheSize            uint32
	GL2CCacheSize            uint32
	MALLSize                 uint64
	EnabledRBPipesMaskHi     uint32
	ShadowSize               uint32
	ShadowAlignment          uint32
	CSASize                  uint32
	CSAAlignment             uint32
	UserqIPMask              uint32
}

// DRMAmdgpuInfoHWIP is struct drm_amdgpu_info_hw_ip, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoHWIP struct {
	_                  structs.HostLayout
	HWIPVersionMajor   uint32
	HWIPVersionMinor   uint32
	CapabilitiesFlags  uint64
	IBStartAlignment   uint32
	IBSizeAlignment    uint32
	AvailableRings     uint32
	IPDiscoveryVersion uint32
	UserqNumSlots      uint32
	_                  [4]byte
}

// DRMAmdgpuInfoNumHandles is struct drm_amdgpu_info_num_handles, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoNumHandles struct {
	_              structs.HostLayout
	UVDMaxHandles  uint32
	UVDUsedHandles uint32
}

// DRMAmdgpuInfoVceClockTableEntry is struct
// drm_amdgpu_info_vce_clock_table_entry, from include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoVceClockTableEntry struct {
	_    structs.HostLayout
	Sclk uint32
	Mclk uint32
	Eclk uint32
	Pad  uint32
}

// DRMAmdgpuInfoVceClockTable is struct drm_amdgpu_info_vce_clock_table, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoVceClockTable struct {
	_               structs.HostLayout
	Entries         [6]DRMAmdgpuInfoVceClockTableEntry
	NumValidEntries uint32
	Pad             uint32
}

// DRMAmdgpuInfoVideoCodecInfo is struct drm_amdgpu_info_video_codec_info,
// from include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoVideoCodecInfo struct {
	_                 structs.HostLayout
	Valid             uint32
	MaxWidth          uint32
	MaxHeight         uint32
	MaxPixelsPerFrame uint32
	MaxLevel          uint32
	Pad               uint32
}

// DRMAmdgpuInfoVideoCaps is struct drm_amdgpu_info_video_caps, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoVideoCaps struct {
	_         structs.HostLayout
	CodecInfo [8]DRMAmdgpuInfoVideoCodecInfo
}

// DRMAmdgpuInfoGpuvmFault is struct drm_amdgpu_info_gpuvm_fault, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoGpuvmFault struct {
	_      structs.HostLayout
	Addr   uint64
	Status uint32
	VMHub  uint32
}

// DRMAmdgpuInfoUQMetadataGfx is struct drm_amdgpu_info_uq_metadata_gfx, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoUQMetadataGfx struct {
	_               structs.HostLayout
	ShadowSize      uint32
	ShadowAlignment uint32
	CSASize         uint32
	CSAAlignment    uint32
}

// DRMAmdgpuInfoUQMetadataCompute is struct
// drm_amdgpu_info_uq_metadata_compute, from include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoUQMetadataCompute struct {
	_            structs.HostLayout
	EOPSize      uint32
	EOPAlignment uint32
}

// DRMAmdgpuInfoUQMetadataSdma is struct drm_amdgpu_info_uq_metadata_sdma,
// from include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuInfoUQMetadataSdma struct {
	_            structs.HostLayout
	CSASize      uint32
	CSAAlignment uint32
}

// DRMAmdgpuInfoUQMetadata is struct drm_amdgpu_info_uq_metadata, from
// include/uapi/drm/amdgpu_drm.h.
//
// The anonymous union members of the C struct are accessed through the
// GFX(), Compute() and SDMA() methods.
// +marshal strict
type DRMAmdgpuInfoUQMetadata struct {
	_    structs.HostLayout
	Data [4]uint32
}

// DRMAmdgpuProcOptions is struct drm_amdgpu_proc_options, from
// include/uapi/drm/amdgpu_drm.h.
// +marshal strict
type DRMAmdgpuProcOptions struct {
	_              structs.HostLayout
	Op             uint32
	KFDSigbusDelay DRMAmdgpuProcOptionsKFDSigbusDelay
}

// DRMAmdgpuProcOptionsKFDSigbusDelay is the anonymous struct
// drm_amdgpu_proc_options.kfd_sigbus_delay.
// +marshal strict
type DRMAmdgpuProcOptionsKFDSigbusDelay struct {
	_     structs.HostLayout
	Value uint32
}

// DRMAmdgpuUalinkHandleIn is struct drm_amdgpu_ualink_handle_in, from
// include/uapi/drm/amdgpu_drm.h.
//
// The anonymous union members of the C struct are accessed through the
// GemHandle() and ImportUALinkHandle() methods.
// +marshal strict
type DRMAmdgpuUalinkHandleIn struct {
	_     structs.HostLayout
	Op    uint32
	Flags uint32
	Data  [2]uint64
}

// UnionDRMAmdgpuUalinkHandleOut is union drm_amdgpu_ualink_handle_out, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// ExportUALinkHandle() and ImportDMABufHandle() methods.
// +marshal strict
type UnionDRMAmdgpuUalinkHandleOut struct {
	_    structs.HostLayout
	Data [2]uint64
}

// UnionDRMAmdgpuUalinkHandle is union drm_amdgpu_ualink_handle, from
// include/uapi/drm/amdgpu_drm.h.
//
// The union members of the C union are accessed through the
// In() and Out() methods.
// +marshal strict
type UnionDRMAmdgpuUalinkHandle struct {
	_    structs.HostLayout
	Data [3]uint64
}
