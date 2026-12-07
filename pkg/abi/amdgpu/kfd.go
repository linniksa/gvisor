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

// Constants, ioctl numbers and argument structs of the AMD Kernel Fusion
// Driver (/dev/kfd), from include/uapi/linux/kfd_ioctl.h.

package amdgpu

import "structs"

// Constants from include/uapi/linux/kfd_ioctl.h.

const KFD_IOCTL_MAJOR_VERSION = 1

const KFD_IOCTL_MINOR_VERSION = 23

const (
	KFD_IOC_QUEUE_TYPE_COMPUTE        = 0x0
	KFD_IOC_QUEUE_TYPE_SDMA           = 0x1
	KFD_IOC_QUEUE_TYPE_COMPUTE_AQL    = 0x2
	KFD_IOC_QUEUE_TYPE_SDMA_XGMI      = 0x3
	KFD_IOC_QUEUE_TYPE_SDMA_BY_ENG_ID = 0x4
)

const (
	KFD_MAX_QUEUE_PERCENTAGE = 100
	KFD_MAX_QUEUE_PRIORITY   = 15
)

const KFD_MIN_QUEUE_RING_SIZE = 1024

const (
	KFD_IOC_CACHE_POLICY_COHERENT    = 0
	KFD_IOC_CACHE_POLICY_NONCOHERENT = 1
)

const KFD_PROC_FLAG_MFMA_HIGH_PRECISION = 1 << 0

const NUM_OF_SUPPORTED_GPUS = 7

const MAX_ALLOWED_NUM_POINTS = 100

const MAX_ALLOWED_AW_BUFF_SIZE = 4096

const MAX_ALLOWED_WAC_BUFF_SIZE = 128

const KFD_INVALID_FD = 0xffffffff

const (
	KFD_IOC_EVENT_SIGNAL            = 0
	KFD_IOC_EVENT_NODECHANGE        = 1
	KFD_IOC_EVENT_DEVICESTATECHANGE = 2
	KFD_IOC_EVENT_HW_EXCEPTION      = 3
	KFD_IOC_EVENT_SYSTEM_EVENT      = 4
	KFD_IOC_EVENT_DEBUG_EVENT       = 5
	KFD_IOC_EVENT_PROFILE_EVENT     = 6
	KFD_IOC_EVENT_QUEUE_EVENT       = 7
	KFD_IOC_EVENT_MEMORY            = 8
)

const (
	KFD_IOC_WAIT_RESULT_COMPLETE = 0
	KFD_IOC_WAIT_RESULT_TIMEOUT  = 1
	KFD_IOC_WAIT_RESULT_FAIL     = 2
)

const KFD_SIGNAL_EVENT_LIMIT = 4096

const (
	KFD_HW_EXCEPTION_WHOLE_GPU_RESET  = 0
	KFD_HW_EXCEPTION_PER_ENGINE_RESET = 1
	KFD_HW_EXCEPTION_GPU_HANG         = 0
	KFD_HW_EXCEPTION_ECC              = 1
)

const (
	KFD_MEM_ERR_NO_RAS          = 0
	KFD_MEM_ERR_SRAM_ECC        = 1
	KFD_MEM_ERR_POISON_CONSUMED = 2
	KFD_MEM_ERR_GPU_HANG        = 3
)

const (
	KFD_IOC_ALLOC_MEM_FLAGS_VRAM          = 1 << 0
	KFD_IOC_ALLOC_MEM_FLAGS_GTT           = 1 << 1
	KFD_IOC_ALLOC_MEM_FLAGS_USERPTR       = 1 << 2
	KFD_IOC_ALLOC_MEM_FLAGS_DOORBELL      = 1 << 3
	KFD_IOC_ALLOC_MEM_FLAGS_MMIO_REMAP    = 1 << 4
	KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE      = 1 << 31
	KFD_IOC_ALLOC_MEM_FLAGS_EXECUTABLE    = 1 << 30
	KFD_IOC_ALLOC_MEM_FLAGS_PUBLIC        = 1 << 29
	KFD_IOC_ALLOC_MEM_FLAGS_NO_SUBSTITUTE = 1 << 28
	KFD_IOC_ALLOC_MEM_FLAGS_AQL_QUEUE_MEM = 1 << 27
	KFD_IOC_ALLOC_MEM_FLAGS_COHERENT      = 1 << 26
	KFD_IOC_ALLOC_MEM_FLAGS_UNCACHED      = 1 << 25
	KFD_IOC_ALLOC_MEM_FLAGS_EXT_COHERENT  = 1 << 24
	KFD_IOC_ALLOC_MEM_FLAGS_CONTIGUOUS    = 1 << 23
)

const KFD_SMI_EVENT_MSG_SIZE = 96

const (
	KFD_IOCTL_SVM_FLAG_HOST_ACCESS       = 0x00000001
	KFD_IOCTL_SVM_FLAG_COHERENT          = 0x00000002
	KFD_IOCTL_SVM_FLAG_HIVE_LOCAL        = 0x00000004
	KFD_IOCTL_SVM_FLAG_GPU_RO            = 0x00000008
	KFD_IOCTL_SVM_FLAG_GPU_EXEC          = 0x00000010
	KFD_IOCTL_SVM_FLAG_GPU_READ_MOSTLY   = 0x00000020
	KFD_IOCTL_SVM_FLAG_GPU_ALWAYS_MAPPED = 0x00000040
	KFD_IOCTL_SVM_FLAG_EXT_COHERENT      = 0x00000080
)

const (
	KFD_EC_MASK_QUEUE   = 1<<(EC_QUEUE_WAVE_ABORT-1) | 1<<(EC_QUEUE_WAVE_TRAP-1) | 1<<(EC_QUEUE_WAVE_MATH_ERROR-1) | 1<<(EC_QUEUE_WAVE_ILLEGAL_INSTRUCTION-1) | 1<<(EC_QUEUE_WAVE_MEMORY_VIOLATION-1) | 1<<(EC_QUEUE_WAVE_APERTURE_VIOLATION-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_DIM_INVALID-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_GROUP_SEGMENT_SIZE_INVALID-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_CODE_INVALID-1) | 1<<(EC_QUEUE_PACKET_RESERVED-1) | 1<<(EC_QUEUE_PACKET_UNSUPPORTED-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_WORK_GROUP_SIZE_INVALID-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_REGISTER_INVALID-1) | 1<<(EC_QUEUE_PACKET_VENDOR_UNSUPPORTED-1) | 1<<(EC_QUEUE_PREEMPTION_ERROR-1) | 1<<(EC_QUEUE_NEW-1)
	KFD_EC_MASK_DEVICE  = 1<<(EC_DEVICE_QUEUE_DELETE-1) | 1<<(EC_DEVICE_RAS_ERROR-1) | 1<<(EC_DEVICE_FATAL_HALT-1) | 1<<(EC_DEVICE_MEMORY_VIOLATION-1) | 1<<(EC_DEVICE_NEW-1)
	KFD_EC_MASK_PROCESS = 1<<(EC_PROCESS_RUNTIME-1) | 1<<(EC_PROCESS_DEVICE_REMOVE-1)
	KFD_EC_MASK_PACKET  = 1<<(EC_QUEUE_PACKET_DISPATCH_DIM_INVALID-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_GROUP_SEGMENT_SIZE_INVALID-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_CODE_INVALID-1) | 1<<(EC_QUEUE_PACKET_RESERVED-1) | 1<<(EC_QUEUE_PACKET_UNSUPPORTED-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_WORK_GROUP_SIZE_INVALID-1) | 1<<(EC_QUEUE_PACKET_DISPATCH_REGISTER_INVALID-1) | 1<<(EC_QUEUE_PACKET_VENDOR_UNSUPPORTED-1)
)

const (
	KFD_RUNTIME_ENABLE_MODE_ENABLE_MASK    = 1
	KFD_RUNTIME_ENABLE_MODE_TTMP_SAVE_MASK = 2
)

const (
	KFD_DBG_QUEUE_ERROR_BIT    = 30
	KFD_DBG_QUEUE_INVALID_BIT  = 31
	KFD_DBG_QUEUE_ERROR_MASK   = 1 << KFD_DBG_QUEUE_ERROR_BIT
	KFD_DBG_QUEUE_INVALID_MASK = 1 << KFD_DBG_QUEUE_INVALID_BIT
)

const KFD_IOC_PROFILER_VERSION_NUM = 1

const (
	AMDKFD_COMMAND_START = 0x01
	AMDKFD_COMMAND_END   = 0x29
)

const (
	KFD_SMI_EVENT_NONE             = 0
	KFD_SMI_EVENT_VMFAULT          = 1
	KFD_SMI_EVENT_THERMAL_THROTTLE = 2
	KFD_SMI_EVENT_GPU_PRE_RESET    = 3
	KFD_SMI_EVENT_GPU_POST_RESET   = 4
	KFD_SMI_EVENT_MIGRATE_START    = 5
	KFD_SMI_EVENT_MIGRATE_END      = 6
	KFD_SMI_EVENT_PAGE_FAULT_START = 7
	KFD_SMI_EVENT_PAGE_FAULT_END   = 8
	KFD_SMI_EVENT_QUEUE_EVICTION   = 9
	KFD_SMI_EVENT_QUEUE_RESTORE    = 10
	KFD_SMI_EVENT_UNMAP_FROM_GPU   = 11
	KFD_SMI_EVENT_PROCESS_START    = 12
	KFD_SMI_EVENT_PROCESS_END      = 13
	KFD_SMI_EVENT_ALL_PROCESS      = 64
)

const (
	KFD_MIGRATE_TRIGGER_PREFETCH      = 0
	KFD_MIGRATE_TRIGGER_PAGEFAULT_GPU = 1
	KFD_MIGRATE_TRIGGER_PAGEFAULT_CPU = 2
	KFD_MIGRATE_TRIGGER_TTM_EVICTION  = 3
)

const (
	KFD_QUEUE_EVICTION_TRIGGER_SVM     = 0
	KFD_QUEUE_EVICTION_TRIGGER_USERPTR = 1
	KFD_QUEUE_EVICTION_TRIGGER_TTM     = 2
	KFD_QUEUE_EVICTION_TRIGGER_SUSPEND = 3
	KFD_QUEUE_EVICTION_CRIU_CHECKPOINT = 4
	KFD_QUEUE_EVICTION_CRIU_RESTORE    = 5
)

const (
	KFD_SVM_UNMAP_TRIGGER_MMU_NOTIFY         = 0
	KFD_SVM_UNMAP_TRIGGER_MMU_NOTIFY_MIGRATE = 1
	KFD_SVM_UNMAP_TRIGGER_UNMAP_FROM_CPU     = 2
)

const (
	KFD_CRIU_OP_PROCESS_INFO = 0
	KFD_CRIU_OP_CHECKPOINT   = 1
	KFD_CRIU_OP_UNPAUSE      = 2
	KFD_CRIU_OP_RESTORE      = 3
	KFD_CRIU_OP_RESUME       = 4
)

const (
	KFD_MMIO_REMAP_HDP_MEM_FLUSH_CNTL = 0
	KFD_MMIO_REMAP_HDP_REG_FLUSH_CNTL = 4
)

const (
	KFD_IOCTL_SVM_OP_SET_ATTR          = 0
	KFD_IOCTL_SVM_OP_GET_ATTR          = 1
	KFD_IOCTL_SVM_LOCATION_SYSMEM      = 0
	KFD_IOCTL_SVM_LOCATION_UNDEFINED   = 4294967295
	KFD_IOCTL_SVM_ATTR_PREFERRED_LOC   = 0
	KFD_IOCTL_SVM_ATTR_PREFETCH_LOC    = 1
	KFD_IOCTL_SVM_ATTR_ACCESS          = 2
	KFD_IOCTL_SVM_ATTR_ACCESS_IN_PLACE = 3
	KFD_IOCTL_SVM_ATTR_NO_ACCESS       = 4
	KFD_IOCTL_SVM_ATTR_SET_FLAGS       = 5
	KFD_IOCTL_SVM_ATTR_CLR_FLAGS       = 6
	KFD_IOCTL_SVM_ATTR_GRANULARITY     = 7
)

const (
	KFD_DBG_TRAP_OVERRIDE_OR                = 0
	KFD_DBG_TRAP_OVERRIDE_REPLACE           = 1
	KFD_DBG_TRAP_MASK_FP_INVALID            = 1
	KFD_DBG_TRAP_MASK_FP_INPUT_DENORMAL     = 2
	KFD_DBG_TRAP_MASK_FP_DIVIDE_BY_ZERO     = 4
	KFD_DBG_TRAP_MASK_FP_OVERFLOW           = 8
	KFD_DBG_TRAP_MASK_FP_UNDERFLOW          = 16
	KFD_DBG_TRAP_MASK_FP_INEXACT            = 32
	KFD_DBG_TRAP_MASK_INT_DIVIDE_BY_ZERO    = 64
	KFD_DBG_TRAP_MASK_DBG_ADDRESS_WATCH     = 128
	KFD_DBG_TRAP_MASK_DBG_MEMORY_VIOLATION  = 256
	KFD_DBG_TRAP_MASK_TRAP_ON_WAVE_START    = 1073741824
	KFD_DBG_TRAP_MASK_TRAP_ON_WAVE_END      = 2147483648
	KFD_DBG_TRAP_WAVE_LAUNCH_MODE_NORMAL    = 0
	KFD_DBG_TRAP_WAVE_LAUNCH_MODE_HALT      = 1
	KFD_DBG_TRAP_WAVE_LAUNCH_MODE_DEBUG     = 3
	KFD_DBG_TRAP_ADDRESS_WATCH_MODE_READ    = 0
	KFD_DBG_TRAP_ADDRESS_WATCH_MODE_NONREAD = 1
	KFD_DBG_TRAP_ADDRESS_WATCH_MODE_ATOMIC  = 2
	KFD_DBG_TRAP_ADDRESS_WATCH_MODE_ALL     = 3
	KFD_DBG_TRAP_FLAG_SINGLE_MEM_OP         = 1
	KFD_DBG_TRAP_FLAG_SINGLE_ALU_OP         = 2
	KFD_DBG_TRAP_FLAG_LDS_OUT_OF_ADDR_RANGE = 4
)

const EC_NONE = 0

const (
	EC_QUEUE_WAVE_ABORT               = 1
	EC_QUEUE_WAVE_TRAP                = 2
	EC_QUEUE_WAVE_MATH_ERROR          = 3
	EC_QUEUE_WAVE_ILLEGAL_INSTRUCTION = 4
	EC_QUEUE_WAVE_MEMORY_VIOLATION    = 5
	EC_QUEUE_WAVE_APERTURE_VIOLATION  = 6
)

const (
	EC_QUEUE_PACKET_DISPATCH_DIM_INVALID                = 16
	EC_QUEUE_PACKET_DISPATCH_GROUP_SEGMENT_SIZE_INVALID = 17
	EC_QUEUE_PACKET_DISPATCH_CODE_INVALID               = 18
	EC_QUEUE_PACKET_RESERVED                            = 19
	EC_QUEUE_PACKET_UNSUPPORTED                         = 20
	EC_QUEUE_PACKET_DISPATCH_WORK_GROUP_SIZE_INVALID    = 21
	EC_QUEUE_PACKET_DISPATCH_REGISTER_INVALID           = 22
	EC_QUEUE_PACKET_VENDOR_UNSUPPORTED                  = 23
)

const EC_QUEUE_PREEMPTION_ERROR = 30

const EC_QUEUE_NEW = 31

const EC_DEVICE_QUEUE_DELETE = 32

const EC_DEVICE_MEMORY_VIOLATION = 33

const EC_DEVICE_RAS_ERROR = 34

const EC_DEVICE_FATAL_HALT = 35

const EC_DEVICE_NEW = 36

const EC_PROCESS_RUNTIME = 48

const EC_PROCESS_DEVICE_REMOVE = 49

const EC_MAX = 50

const (
	DEBUG_RUNTIME_STATE_DISABLED      = 0
	DEBUG_RUNTIME_STATE_ENABLED       = 1
	DEBUG_RUNTIME_STATE_ENABLED_BUSY  = 2
	DEBUG_RUNTIME_STATE_ENABLED_ERROR = 3
)

const (
	KFD_IOC_DBG_TRAP_ENABLE                   = 0
	KFD_IOC_DBG_TRAP_DISABLE                  = 1
	KFD_IOC_DBG_TRAP_SEND_RUNTIME_EVENT       = 2
	KFD_IOC_DBG_TRAP_SET_EXCEPTIONS_ENABLED   = 3
	KFD_IOC_DBG_TRAP_SET_WAVE_LAUNCH_OVERRIDE = 4
	KFD_IOC_DBG_TRAP_SET_WAVE_LAUNCH_MODE     = 5
	KFD_IOC_DBG_TRAP_SUSPEND_QUEUES           = 6
	KFD_IOC_DBG_TRAP_RESUME_QUEUES            = 7
	KFD_IOC_DBG_TRAP_SET_NODE_ADDRESS_WATCH   = 8
	KFD_IOC_DBG_TRAP_CLEAR_NODE_ADDRESS_WATCH = 9
	KFD_IOC_DBG_TRAP_SET_FLAGS                = 10
	KFD_IOC_DBG_TRAP_QUERY_DEBUG_EVENT        = 11
	KFD_IOC_DBG_TRAP_QUERY_EXCEPTION_INFO     = 12
	KFD_IOC_DBG_TRAP_GET_QUEUE_SNAPSHOT       = 13
	KFD_IOC_DBG_TRAP_GET_DEVICE_SNAPSHOT      = 14
)

const (
	KFD_IOC_PROFILER_PMC         = 0
	KFD_IOC_PROFILER_VERSION     = 2
	KFD_IOC_PROFILER_PTL_CONTROL = 3
)

// Ioctl commands from include/uapi/linux/kfd_ioctl.h.
var (
	AMDKFD_IOC_GET_VERSION                  = AMDKFD_IOR(0x01, sizeOf[KFDGetVersionArgs]())
	AMDKFD_IOC_CREATE_QUEUE                 = AMDKFD_IOWR(0x02, sizeOf[KFDCreateQueueArgs]())
	AMDKFD_IOC_DESTROY_QUEUE                = AMDKFD_IOWR(0x03, sizeOf[KFDDestroyQueueArgs]())
	AMDKFD_IOC_SET_MEMORY_POLICY            = AMDKFD_IOW(0x04, sizeOf[KFDSetMemoryPolicyArgs]())
	AMDKFD_IOC_GET_CLOCK_COUNTERS           = AMDKFD_IOWR(0x05, sizeOf[KFDGetClockCountersArgs]())
	AMDKFD_IOC_GET_PROCESS_APERTURES        = AMDKFD_IOR(0x06, sizeOf[KFDGetProcessAperturesArgs]())
	AMDKFD_IOC_UPDATE_QUEUE                 = AMDKFD_IOW(0x07, sizeOf[KFDUpdateQueueArgs]())
	AMDKFD_IOC_CREATE_EVENT                 = AMDKFD_IOWR(0x08, sizeOf[KFDCreateEventArgs]())
	AMDKFD_IOC_DESTROY_EVENT                = AMDKFD_IOW(0x09, sizeOf[KFDDestroyEventArgs]())
	AMDKFD_IOC_SET_EVENT                    = AMDKFD_IOW(0x0A, sizeOf[KFDSetEventArgs]())
	AMDKFD_IOC_RESET_EVENT                  = AMDKFD_IOW(0x0B, sizeOf[KFDResetEventArgs]())
	AMDKFD_IOC_WAIT_EVENTS                  = AMDKFD_IOWR(0x0C, sizeOf[KFDWaitEventsArgs]())
	AMDKFD_IOC_DBG_REGISTER_DEPRECATED      = AMDKFD_IOW(0x0D, sizeOf[KFDDbgRegisterArgs]())
	AMDKFD_IOC_DBG_UNREGISTER_DEPRECATED    = AMDKFD_IOW(0x0E, sizeOf[KFDDbgUnregisterArgs]())
	AMDKFD_IOC_DBG_ADDRESS_WATCH_DEPRECATED = AMDKFD_IOW(0x0F, sizeOf[KFDDbgAddressWatchArgs]())
	AMDKFD_IOC_DBG_WAVE_CONTROL_DEPRECATED  = AMDKFD_IOW(0x10, sizeOf[KFDDbgWaveControlArgs]())
	AMDKFD_IOC_SET_SCRATCH_BACKING_VA       = AMDKFD_IOWR(0x11, sizeOf[KFDSetScratchBackingVAArgs]())
	AMDKFD_IOC_GET_TILE_CONFIG              = AMDKFD_IOWR(0x12, sizeOf[KFDGetTileConfigArgs]())
	AMDKFD_IOC_SET_TRAP_HANDLER             = AMDKFD_IOW(0x13, sizeOf[KFDSetTrapHandlerArgs]())
	AMDKFD_IOC_GET_PROCESS_APERTURES_NEW    = AMDKFD_IOWR(0x14, sizeOf[KFDGetProcessAperturesNewArgs]())
	AMDKFD_IOC_ACQUIRE_VM                   = AMDKFD_IOW(0x15, sizeOf[KFDAcquireVMArgs]())
	AMDKFD_IOC_ALLOC_MEMORY_OF_GPU          = AMDKFD_IOWR(0x16, sizeOf[KFDAllocMemoryOfGPUArgs]())
	AMDKFD_IOC_FREE_MEMORY_OF_GPU           = AMDKFD_IOW(0x17, sizeOf[KFDFreeMemoryOfGPUArgs]())
	AMDKFD_IOC_MAP_MEMORY_TO_GPU            = AMDKFD_IOWR(0x18, sizeOf[KFDMapMemoryToGPUArgs]())
	AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU        = AMDKFD_IOWR(0x19, sizeOf[KFDUnmapMemoryFromGPUArgs]())
	AMDKFD_IOC_SET_CU_MASK                  = AMDKFD_IOW(0x1A, sizeOf[KFDSetCUMaskArgs]())
	AMDKFD_IOC_GET_QUEUE_WAVE_STATE         = AMDKFD_IOWR(0x1B, sizeOf[KFDGetQueueWaveStateArgs]())
	AMDKFD_IOC_GET_DMABUF_INFO              = AMDKFD_IOWR(0x1C, sizeOf[KFDGetDMABufInfoArgs]())
	AMDKFD_IOC_IMPORT_DMABUF                = AMDKFD_IOWR(0x1D, sizeOf[KFDImportDMABufArgs]())
	AMDKFD_IOC_ALLOC_QUEUE_GWS              = AMDKFD_IOWR(0x1E, sizeOf[KFDAllocQueueGWSArgs]())
	AMDKFD_IOC_SMI_EVENTS                   = AMDKFD_IOWR(0x1F, sizeOf[KFDSMIEventsArgs]())
	AMDKFD_IOC_SVM                          = AMDKFD_IOWR(0x20, sizeOf[KFDSVMArgs]())
	AMDKFD_IOC_SET_XNACK_MODE               = AMDKFD_IOWR(0x21, sizeOf[KFDSetXnackModeArgs]())
	AMDKFD_IOC_CRIU_OP                      = AMDKFD_IOWR(0x22, sizeOf[KFDCriuArgs]())
	AMDKFD_IOC_AVAILABLE_MEMORY             = AMDKFD_IOWR(0x23, sizeOf[KFDGetAvailableMemoryArgs]())
	AMDKFD_IOC_EXPORT_DMABUF                = AMDKFD_IOWR(0x24, sizeOf[KFDExportDMABufArgs]())
	AMDKFD_IOC_RUNTIME_ENABLE               = AMDKFD_IOWR(0x25, sizeOf[KFDRuntimeEnableArgs]())
	AMDKFD_IOC_DBG_TRAP                     = AMDKFD_IOWR(0x26, sizeOf[KFDDbgTrapArgs]())
	AMDKFD_IOC_CREATE_PROCESS               = AMDKFD_IO(0x27)
	AMDKFD_IOC_PROFILER                     = AMDKFD_IOWR(0x28, sizeOf[KFDProfilerArgs]())
)

// Function-like macros from include/uapi/linux/kfd_ioctl.h.

// KFD_SMI_EVENT_MASK_FROM_INDEX returns the SMI event mask bit for event
// index i (enum kfd_smi_event).
func KFD_SMI_EVENT_MASK_FROM_INDEX(i uint64) uint64 {
	return 1 << (i - 1)
}

// KFD_EC_MASK returns the exception mask bit for exception code ecode (enum
// kfd_dbg_trap_exception_code).
func KFD_EC_MASK(ecode uint64) uint64 {
	return 1 << (ecode - 1)
}

// KFD_DBG_EC_IS_VALID returns true if ecode is a valid exception code.
func KFD_DBG_EC_IS_VALID(ecode uint64) bool {
	return ecode > EC_NONE && ecode < EC_MAX
}

// KFD_DBG_EC_TYPE_IS_QUEUE returns true if ecode is a queue exception.
func KFD_DBG_EC_TYPE_IS_QUEUE(ecode uint64) bool {
	return KFD_DBG_EC_IS_VALID(ecode) && KFD_EC_MASK(ecode)&KFD_EC_MASK_QUEUE != 0
}

// KFD_DBG_EC_TYPE_IS_DEVICE returns true if ecode is a device exception.
func KFD_DBG_EC_TYPE_IS_DEVICE(ecode uint64) bool {
	return KFD_DBG_EC_IS_VALID(ecode) && KFD_EC_MASK(ecode)&KFD_EC_MASK_DEVICE != 0
}

// KFD_DBG_EC_TYPE_IS_PROCESS returns true if ecode is a process exception.
func KFD_DBG_EC_TYPE_IS_PROCESS(ecode uint64) bool {
	return KFD_DBG_EC_IS_VALID(ecode) && KFD_EC_MASK(ecode)&KFD_EC_MASK_PROCESS != 0
}

// KFD_DBG_EC_TYPE_IS_PACKET returns true if ecode is a packet exception.
func KFD_DBG_EC_TYPE_IS_PACKET(ecode uint64) bool {
	return KFD_DBG_EC_IS_VALID(ecode) && KFD_EC_MASK(ecode)&KFD_EC_MASK_PACKET != 0
}

// printf(3) formats of the SMI event messages read from the file returned by
// AMDKFD_IOC_SMI_EVENTS (the KFD_EVENT_FMT_* macros; the event number and a
// space precede each message).
const (
	KFD_EVENT_FMT_UPDATE_GPU_RESET   = "%x %s\n"
	KFD_EVENT_FMT_THERMAL_THROTTLING = "%llx:%llx\n"
	KFD_EVENT_FMT_VMFAULT            = "%x:%s\n"
	KFD_EVENT_FMT_PAGEFAULT_START    = "%lld -%d @%lx(%x) %c\n"
	KFD_EVENT_FMT_PAGEFAULT_END      = "%lld -%d @%lx(%x) %c\n"
	KFD_EVENT_FMT_MIGRATE_START      = "%lld -%d @%lx(%lx) %x->%x %x:%x %d\n"
	KFD_EVENT_FMT_MIGRATE_END        = "%lld -%d @%lx(%lx) %x->%x %d %d\n"
	KFD_EVENT_FMT_QUEUE_EVICTION     = "%lld -%d %x %d\n"
	KFD_EVENT_FMT_QUEUE_RESTORE      = "%lld -%d %x %c\n"
	KFD_EVENT_FMT_UNMAP_FROM_GPU     = "%lld -%d @%lx(%lx) %x %d\n"
	KFD_EVENT_FMT_PROCESS            = "%x %s\n"
)

// /dev/kfd mmap offset encoding, from drivers/gpu/drm/amd/amdkfd/kfd_priv.h
// (kernel-internal, but part of the de-facto ABI: the offsets are returned
// to userspace by AMDKFD_IOC_CREATE_EVENT, AMDKFD_IOC_CREATE_QUEUE and
// AMDKFD_IOC_ALLOC_MEMORY_OF_GPU and passed back to mmap(2) on /dev/kfd).
//
// Bits 63:62 select the mapping type, bits 61:46 carry the GPU ID, and bits
// 45:0 carry a type-specific value (for example a doorbell or event page
// offset).
const (
	KFD_GPU_ID_HASH_WIDTH = 16

	KFD_MMAP_TYPE_SHIFT        = 62
	KFD_MMAP_TYPE_MASK         = 0x3 << KFD_MMAP_TYPE_SHIFT
	KFD_MMAP_TYPE_DOORBELL     = 0x3 << KFD_MMAP_TYPE_SHIFT
	KFD_MMAP_TYPE_EVENTS       = 0x2 << KFD_MMAP_TYPE_SHIFT
	KFD_MMAP_TYPE_RESERVED_MEM = 0x1 << KFD_MMAP_TYPE_SHIFT
	KFD_MMAP_TYPE_MMIO         = 0x0 << KFD_MMAP_TYPE_SHIFT

	KFD_MMAP_GPU_ID_SHIFT = 46
	KFD_MMAP_GPU_ID_MASK  = ((1 << KFD_GPU_ID_HASH_WIDTH) - 1) << KFD_MMAP_GPU_ID_SHIFT

	KFD_MMAP_OFFSET_VALUE_MASK = 0x3FFFFFFFFFFF
)

// KFD_MMAP_GPU_ID returns gpuID encoded into the GPU ID field of a /dev/kfd
// mmap offset.
func KFD_MMAP_GPU_ID(gpuID uint32) uint64 {
	return (uint64(gpuID) << KFD_MMAP_GPU_ID_SHIFT) & KFD_MMAP_GPU_ID_MASK
}

// KFD_MMAP_GET_GPU_ID returns the GPU ID encoded in a /dev/kfd mmap offset.
func KFD_MMAP_GET_GPU_ID(offset uint64) uint32 {
	return uint32((offset & KFD_MMAP_GPU_ID_MASK) >> KFD_MMAP_GPU_ID_SHIFT)
}

// KFD_MMAP_GET_TYPE returns the mapping type (one of KFD_MMAP_TYPE_*) encoded
// in a /dev/kfd mmap offset.
func KFD_MMAP_GET_TYPE(offset uint64) uint64 {
	return offset & KFD_MMAP_TYPE_MASK
}

// KFD_MMAP_OFFSET_VALUE_GET returns the type-specific value encoded in a
// /dev/kfd mmap offset.
func KFD_MMAP_OFFSET_VALUE_GET(offset uint64) uint64 {
	return offset & KFD_MMAP_OFFSET_VALUE_MASK
}

// KFD_MMAP_OFFSET_VALUE_SET returns offset with its type-specific value field
// replaced by value (truncated to KFD_MMAP_OFFSET_VALUE_MASK). It has no
// kfd_priv.h counterpart; it is the inverse of KFD_MMAP_OFFSET_VALUE_GET.
func KFD_MMAP_OFFSET_VALUE_SET(offset, value uint64) uint64 {
	return (offset &^ KFD_MMAP_OFFSET_VALUE_MASK) | (value & KFD_MMAP_OFFSET_VALUE_MASK)
}

// KFDGetVersionArgs is struct kfd_ioctl_get_version_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDGetVersionArgs struct {
	_            structs.HostLayout
	MajorVersion uint32
	MinorVersion uint32
}

// KFDCreateQueueArgs is struct kfd_ioctl_create_queue_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDCreateQueueArgs struct {
	_                     structs.HostLayout
	RingBaseAddress       uint64
	WritePointerAddress   uint64
	ReadPointerAddress    uint64
	DoorbellOffset        uint64
	RingSize              uint32
	GPUID                 uint32
	QueueType             uint32
	QueuePercentage       uint32
	QueuePriority         uint32
	QueueID               uint32
	EOPBufferAddress      uint64
	EOPBufferSize         uint64
	CtxSaveRestoreAddress uint64
	CtxSaveRestoreSize    uint32
	CtlStackSize          uint32
	SDMAEngineID          uint32
	MetadataRingSize      uint32
}

// KFDDestroyQueueArgs is struct kfd_ioctl_destroy_queue_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDestroyQueueArgs struct {
	_       structs.HostLayout
	QueueID uint32
	Pad     uint32
}

// KFDUpdateQueueArgs is struct kfd_ioctl_update_queue_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDUpdateQueueArgs struct {
	_               structs.HostLayout
	RingBaseAddress uint64
	QueueID         uint32
	RingSize        uint32
	QueuePercentage uint32
	QueuePriority   uint32
}

// KFDSetCUMaskArgs is struct kfd_ioctl_set_cu_mask_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDSetCUMaskArgs struct {
	_         structs.HostLayout
	QueueID   uint32
	NumCUMask uint32
	CUMaskPtr P64
}

// KFDGetQueueWaveStateArgs is struct kfd_ioctl_get_queue_wave_state_args,
// from include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDGetQueueWaveStateArgs struct {
	_                structs.HostLayout
	CtlStackAddress  uint64
	CtlStackUsedSize uint32
	SaveAreaUsedSize uint32
	QueueID          uint32
	Pad              uint32
}

// KFDGetAvailableMemoryArgs is struct kfd_ioctl_get_available_memory_args,
// from include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDGetAvailableMemoryArgs struct {
	_         structs.HostLayout
	Available uint64
	GPUID     uint32
	Pad       uint32
}

// KFDDbgDeviceInfoEntry is struct kfd_dbg_device_info_entry, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict slice:KFDDbgDeviceInfoEntrySlice
type KFDDbgDeviceInfoEntry struct {
	_                   structs.HostLayout
	ExceptionStatus     uint64
	LDSBase             uint64
	LDSLimit            uint64
	ScratchBase         uint64
	ScratchLimit        uint64
	GPUVMBase           uint64
	GPUVMLimit          uint64
	GPUID               uint32
	LocationID          uint32
	VendorID            uint32
	DeviceID            uint32
	RevisionID          uint32
	SubsystemVendorID   uint32
	SubsystemDeviceID   uint32
	FWVersion           uint32
	GFXTargetVersion    uint32
	SIMDCount           uint32
	MaxWavesPerSIMD     uint32
	ArrayCount          uint32
	SIMDArraysPerEngine uint32
	NumXCC              uint32
	Capability          uint32
	DebugProp           uint32
	Capability2         uint32
	Pad                 uint32
}

// KFDSetMemoryPolicyArgs is struct kfd_ioctl_set_memory_policy_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDSetMemoryPolicyArgs struct {
	_                     structs.HostLayout
	AlternateApertureBase uint64
	AlternateApertureSize uint64
	GPUID                 uint32
	DefaultPolicy         uint32
	AlternatePolicy       uint32
	MiscProcessFlag       uint32
}

// KFDGetClockCountersArgs is struct kfd_ioctl_get_clock_counters_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDGetClockCountersArgs struct {
	_                  structs.HostLayout
	GPUClockCounter    uint64
	CPUClockCounter    uint64
	SystemClockCounter uint64
	SystemClockFreq    uint64
	GPUID              uint32
	Pad                uint32
}

// KFDProcessDeviceApertures is struct kfd_process_device_apertures, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict slice:KFDProcessDeviceAperturesSlice
type KFDProcessDeviceApertures struct {
	_            structs.HostLayout
	LDSBase      uint64
	LDSLimit     uint64
	ScratchBase  uint64
	ScratchLimit uint64
	GPUVMBase    uint64
	GPUVMLimit   uint64
	GPUID        uint32
	Pad          uint32
}

// KFDGetProcessAperturesArgs is struct kfd_ioctl_get_process_apertures_args,
// from include/uapi/linux/kfd_ioctl.h.
//
// Deprecated by AMDKFD_IOC_GET_PROCESS_APERTURES_NEW, which has no
// NUM_OF_SUPPORTED_GPUS limit.
// +marshal strict
type KFDGetProcessAperturesArgs struct {
	_                structs.HostLayout
	ProcessApertures [7]KFDProcessDeviceApertures
	NumOfNodes       uint32
	Pad              uint32
}

// KFDGetProcessAperturesNewArgs is struct
// kfd_ioctl_get_process_apertures_new_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDGetProcessAperturesNewArgs struct {
	_                            structs.HostLayout
	KFDProcessDeviceAperturesPtr P64
	NumOfNodes                   uint32
	Pad                          uint32
}

// KFDDbgRegisterArgs is struct kfd_ioctl_dbg_register_args, from
// include/uapi/linux/kfd_ioctl.h.
//
// Deprecated: only used to size AMDKFD_IOC_DBG_REGISTER_DEPRECATED.
// +marshal strict
type KFDDbgRegisterArgs struct {
	_     structs.HostLayout
	GPUID uint32
	Pad   uint32
}

// KFDDbgUnregisterArgs is struct kfd_ioctl_dbg_unregister_args, from
// include/uapi/linux/kfd_ioctl.h.
//
// Deprecated: only used to size AMDKFD_IOC_DBG_UNREGISTER_DEPRECATED.
// +marshal strict
type KFDDbgUnregisterArgs struct {
	_     structs.HostLayout
	GPUID uint32
	Pad   uint32
}

// KFDDbgAddressWatchArgs is struct kfd_ioctl_dbg_address_watch_args, from
// include/uapi/linux/kfd_ioctl.h.
//
// Deprecated: only used to size
// AMDKFD_IOC_DBG_ADDRESS_WATCH_DEPRECATED.
// +marshal strict
type KFDDbgAddressWatchArgs struct {
	_              structs.HostLayout
	ContentPtr     P64
	GPUID          uint32
	BufSizeInBytes uint32
}

// KFDDbgWaveControlArgs is struct kfd_ioctl_dbg_wave_control_args, from
// include/uapi/linux/kfd_ioctl.h.
//
// Deprecated: only used to size
// AMDKFD_IOC_DBG_WAVE_CONTROL_DEPRECATED.
// +marshal strict
type KFDDbgWaveControlArgs struct {
	_              structs.HostLayout
	ContentPtr     P64
	GPUID          uint32
	BufSizeInBytes uint32
}

// KFDCreateEventArgs is struct kfd_ioctl_create_event_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDCreateEventArgs struct {
	_                structs.HostLayout
	EventPageOffset  uint64
	EventTriggerData uint32
	EventType        uint32
	AutoReset        uint32
	NodeID           uint32
	EventID          uint32
	EventSlotIndex   uint32
}

// KFDDestroyEventArgs is struct kfd_ioctl_destroy_event_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDestroyEventArgs struct {
	_       structs.HostLayout
	EventID uint32
	Pad     uint32
}

// KFDSetEventArgs is struct kfd_ioctl_set_event_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDSetEventArgs struct {
	_       structs.HostLayout
	EventID uint32
	Pad     uint32
}

// KFDResetEventArgs is struct kfd_ioctl_reset_event_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDResetEventArgs struct {
	_       structs.HostLayout
	EventID uint32
	Pad     uint32
}

// KFDMemoryExceptionFailure is struct kfd_memory_exception_failure, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDMemoryExceptionFailure struct {
	_          structs.HostLayout
	NotPresent uint32
	ReadOnly   uint32
	NoExecute  uint32
	Imprecise  uint32
}

// KFDHsaMemoryExceptionData is struct kfd_hsa_memory_exception_data, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDHsaMemoryExceptionData struct {
	_         structs.HostLayout
	Failure   KFDMemoryExceptionFailure
	VA        uint64
	GPUID     uint32
	ErrorType uint32
}

// KFDHsaHwExceptionData is struct kfd_hsa_hw_exception_data, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDHsaHwExceptionData struct {
	_          structs.HostLayout
	ResetType  uint32
	ResetCause uint32
	MemoryLost uint32
	GPUID      uint32
}

// KFDHsaSignalEventData is struct kfd_hsa_signal_event_data, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDHsaSignalEventData struct {
	_            structs.HostLayout
	LastEventAge uint64
}

// KFDEventData is struct kfd_event_data, from
// include/uapi/linux/kfd_ioctl.h.
//
// The anonymous union members of the C struct are accessed through the
// MemoryExceptionData(), HWExceptionData() and SignalEventData() methods.
// +marshal strict slice:KFDEventDataSlice
type KFDEventData struct {
	_    structs.HostLayout
	Data [4]uint64
	// KFDEventDataExt points to an extension structure for future
	// exception types.
	KFDEventDataExt P64
	EventID         uint32
	Pad             uint32
}

// KFDWaitEventsArgs is struct kfd_ioctl_wait_events_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDWaitEventsArgs struct {
	_          structs.HostLayout
	EventsPtr  P64
	NumEvents  uint32
	WaitForAll uint32
	Timeout    uint32
	WaitResult uint32
}

// KFDSetScratchBackingVAArgs is struct
// kfd_ioctl_set_scratch_backing_va_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDSetScratchBackingVAArgs struct {
	_      structs.HostLayout
	VAAddr uint64
	GPUID  uint32
	Pad    uint32
}

// KFDGetTileConfigArgs is struct kfd_ioctl_get_tile_config_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDGetTileConfigArgs struct {
	_                   structs.HostLayout
	TileConfigPtr       P64
	MacroTileConfigPtr  P64
	NumTileConfigs      uint32
	NumMacroTileConfigs uint32
	GPUID               uint32
	GbAddrConfig        uint32
	NumBanks            uint32
	NumRanks            uint32
}

// KFDSetTrapHandlerArgs is struct kfd_ioctl_set_trap_handler_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDSetTrapHandlerArgs struct {
	_       structs.HostLayout
	TBAAddr uint64
	TMAAddr uint64
	GPUID   uint32
	Pad     uint32
}

// KFDAcquireVMArgs is struct kfd_ioctl_acquire_vm_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDAcquireVMArgs struct {
	_     structs.HostLayout
	DRMFD uint32
	GPUID uint32
}

// KFDAllocMemoryOfGPUArgs is struct kfd_ioctl_alloc_memory_of_gpu_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDAllocMemoryOfGPUArgs struct {
	_      structs.HostLayout
	VAAddr uint64
	Size   uint64
	Handle uint64
	// MmapOffset is in/out and its meaning depends on Flags. If
	// KFD_IOC_ALLOC_MEM_FLAGS_USERPTR is set, it is an input carrying the
	// CPU virtual address of the user memory to map (a pointer into the
	// calling process, which must be translated). Otherwise it is an
	// output: the mmap offset for CPU-mapping the allocation through
	// /dev/kfd or the render node (see KFD_MMAP_*), which is not an
	// address. It is therefore a uint64, not a P64.
	MmapOffset uint64
	GPUID      uint32
	Flags      uint32
}

// KFDFreeMemoryOfGPUArgs is struct kfd_ioctl_free_memory_of_gpu_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDFreeMemoryOfGPUArgs struct {
	_      structs.HostLayout
	Handle uint64
}

// KFDMapMemoryToGPUArgs is struct kfd_ioctl_map_memory_to_gpu_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDMapMemoryToGPUArgs struct {
	_                 structs.HostLayout
	Handle            uint64
	DeviceIDsArrayPtr P64
	NDevices          uint32
	NSuccess          uint32
}

// KFDUnmapMemoryFromGPUArgs is struct kfd_ioctl_unmap_memory_from_gpu_args,
// from include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDUnmapMemoryFromGPUArgs struct {
	_                 structs.HostLayout
	Handle            uint64
	DeviceIDsArrayPtr P64
	NDevices          uint32
	NSuccess          uint32
}

// KFDAllocQueueGWSArgs is struct kfd_ioctl_alloc_queue_gws_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDAllocQueueGWSArgs struct {
	_        structs.HostLayout
	QueueID  uint32
	NumGWS   uint32
	FirstGWS uint32
	Pad      uint32
}

// KFDGetDMABufInfoArgs is struct kfd_ioctl_get_dmabuf_info_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDGetDMABufInfoArgs struct {
	_            structs.HostLayout
	Size         uint64
	MetadataPtr  P64
	MetadataSize uint32
	GPUID        uint32
	Flags        uint32
	DMABufFD     uint32
}

// KFDImportDMABufArgs is struct kfd_ioctl_import_dmabuf_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDImportDMABufArgs struct {
	_        structs.HostLayout
	VAAddr   uint64
	Handle   uint64
	GPUID    uint32
	DMABufFD uint32
}

// KFDExportDMABufArgs is struct kfd_ioctl_export_dmabuf_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDExportDMABufArgs struct {
	_        structs.HostLayout
	Handle   uint64
	Flags    uint32
	DMABufFD uint32
}

// KFDSMIEventsArgs is struct kfd_ioctl_smi_events_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDSMIEventsArgs struct {
	_      structs.HostLayout
	GPUID  uint32
	AnonFD uint32
}

// KFDCriuArgs is struct kfd_ioctl_criu_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDCriuArgs struct {
	_            structs.HostLayout
	Devices      P64
	BOs          P64
	PrivData     P64
	PrivDataSize uint64
	NumDevices   uint32
	NumBOs       uint32
	NumObjects   uint32
	PID          uint32
	Op           uint32
	_            [4]byte
}

// KFDCriuDeviceBucket is struct kfd_criu_device_bucket, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict slice:KFDCriuDeviceBucketSlice
type KFDCriuDeviceBucket struct {
	_           structs.HostLayout
	UserGPUID   uint32
	ActualGPUID uint32
	DRMFD       uint32
	Pad         uint32
}

// KFDCriuBoBucket is struct kfd_criu_bo_bucket, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict slice:KFDCriuBoBucketSlice
type KFDCriuBoBucket struct {
	_              structs.HostLayout
	Addr           uint64
	Size           uint64
	Offset         uint64
	RestoredOffset uint64
	GPUID          uint32
	AllocFlags     uint32
	DMABufFD       uint32
	Pad            uint32
}

// KFDSVMAttribute is struct kfd_ioctl_svm_attribute, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict slice:KFDSVMAttributeSlice
type KFDSVMAttribute struct {
	_     structs.HostLayout
	Type  uint32
	Value uint32
}

// KFDSVMArgs is struct kfd_ioctl_svm_args, from
// include/uapi/linux/kfd_ioctl.h.
//
// In C, NAttr struct kfd_ioctl_svm_attribute (KFDSVMAttribute) follow
// the fixed header as the flexible array member attrs[]; SizeBytes
// covers only the fixed header, which is also the size encoded in
// AMDKFD_IOC_SVM.
// +marshal strict
type KFDSVMArgs struct {
	_         structs.HostLayout
	StartAddr uint64
	Size      uint64
	Op        uint32
	Nattr     uint32
}

// KFDSetXnackModeArgs is struct kfd_ioctl_set_xnack_mode_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDSetXnackModeArgs struct {
	_            structs.HostLayout
	XnackEnabled int32
}

// KFDRuntimeInfo is struct kfd_runtime_info, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDRuntimeInfo struct {
	_            structs.HostLayout
	RDebug       P64
	RuntimeState uint32
	TTMPSetup    uint32
}

// KFDRuntimeEnableArgs is struct kfd_ioctl_runtime_enable_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDRuntimeEnableArgs struct {
	_ structs.HostLayout
	// RDebug points to the ROCr struct r_debug shared with the debugger.
	// KFD only records it (and reports it in KFDRuntimeInfo); it does not
	// dereference it.
	RDebug           P64
	ModeMask         uint32
	CapabilitiesMask uint32
}

// KFDQueueSnapshotEntry is struct kfd_queue_snapshot_entry, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict slice:KFDQueueSnapshotEntrySlice
type KFDQueueSnapshotEntry struct {
	_                      structs.HostLayout
	ExceptionStatus        uint64
	RingBaseAddress        uint64
	WritePointerAddress    uint64
	ReadPointerAddress     uint64
	CtxSaveRestoreAddress  uint64
	QueueID                uint32
	GPUID                  uint32
	RingSize               uint32
	QueueType              uint32
	CtxSaveRestoreAreaSize uint32
	Reserved               uint32
}

// KFDContextSaveAreaHeader is struct kfd_context_save_area_header, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDContextSaveAreaHeader struct {
	_              structs.HostLayout
	WaveState      KFDContextSaveAreaHeaderWaveState
	DebugOffset    uint32
	DebugSize      uint32
	ErrPayloadAddr uint64
	ErrEventID     uint32
	Reserved1      uint32
}

// KFDContextSaveAreaHeaderWaveState is the anonymous struct
// kfd_context_save_area_header.wave_state.
// +marshal strict
type KFDContextSaveAreaHeaderWaveState struct {
	_                  structs.HostLayout
	ControlStackOffset uint32
	ControlStackSize   uint32
	WaveStateOffset    uint32
	WaveStateSize      uint32
}

// KFDDbgTrapEnableArgs is struct kfd_ioctl_dbg_trap_enable_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapEnableArgs struct {
	_             structs.HostLayout
	ExceptionMask uint64
	RinfoPtr      P64
	RinfoSize     uint32
	DbgFD         uint32
}

// KFDDbgTrapSendRuntimeEventArgs is struct
// kfd_ioctl_dbg_trap_send_runtime_event_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapSendRuntimeEventArgs struct {
	_             structs.HostLayout
	ExceptionMask uint64
	GPUID         uint32
	QueueID       uint32
}

// KFDDbgTrapSetExceptionsEnabledArgs is struct
// kfd_ioctl_dbg_trap_set_exceptions_enabled_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapSetExceptionsEnabledArgs struct {
	_             structs.HostLayout
	ExceptionMask uint64
}

// KFDDbgTrapSetWaveLaunchOverrideArgs is struct
// kfd_ioctl_dbg_trap_set_wave_launch_override_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapSetWaveLaunchOverrideArgs struct {
	_                  structs.HostLayout
	OverrideMode       uint32
	EnableMask         uint32
	SupportRequestMask uint32
	Pad                uint32
}

// KFDDbgTrapSetWaveLaunchModeArgs is struct
// kfd_ioctl_dbg_trap_set_wave_launch_mode_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapSetWaveLaunchModeArgs struct {
	_          structs.HostLayout
	LaunchMode uint32
	Pad        uint32
}

// KFDDbgTrapSuspendQueuesArgs is struct
// kfd_ioctl_dbg_trap_suspend_queues_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapSuspendQueuesArgs struct {
	_             structs.HostLayout
	ExceptionMask uint64
	QueueArrayPtr P64
	NumQueues     uint32
	GracePeriod   uint32
}

// KFDDbgTrapResumeQueuesArgs is struct
// kfd_ioctl_dbg_trap_resume_queues_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapResumeQueuesArgs struct {
	_             structs.HostLayout
	QueueArrayPtr P64
	NumQueues     uint32
	Pad           uint32
}

// KFDDbgTrapSetNodeAddressWatchArgs is struct
// kfd_ioctl_dbg_trap_set_node_address_watch_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapSetNodeAddressWatchArgs struct {
	_       structs.HostLayout
	Address uint64
	Mode    uint32
	Mask    uint32
	GPUID   uint32
	ID      uint32
}

// KFDDbgTrapClearNodeAddressWatchArgs is struct
// kfd_ioctl_dbg_trap_clear_node_address_watch_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapClearNodeAddressWatchArgs struct {
	_     structs.HostLayout
	GPUID uint32
	ID    uint32
}

// KFDDbgTrapSetFlagsArgs is struct kfd_ioctl_dbg_trap_set_flags_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapSetFlagsArgs struct {
	_     structs.HostLayout
	Flags uint32
	Pad   uint32
}

// KFDDbgTrapQueryDebugEventArgs is struct
// kfd_ioctl_dbg_trap_query_debug_event_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapQueryDebugEventArgs struct {
	_             structs.HostLayout
	ExceptionMask uint64
	GPUID         uint32
	QueueID       uint32
}

// KFDDbgTrapQueryExceptionInfoArgs is struct
// kfd_ioctl_dbg_trap_query_exception_info_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapQueryExceptionInfoArgs struct {
	_              structs.HostLayout
	InfoPtr        P64
	InfoSize       uint32
	SourceID       uint32
	ExceptionCode  uint32
	ClearException uint32
}

// KFDDbgTrapQueueSnapshotArgs is struct
// kfd_ioctl_dbg_trap_queue_snapshot_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapQueueSnapshotArgs struct {
	_              structs.HostLayout
	ExceptionMask  uint64
	SnapshotBufPtr P64
	NumQueues      uint32
	EntrySize      uint32
}

// KFDDbgTrapDeviceSnapshotArgs is struct
// kfd_ioctl_dbg_trap_device_snapshot_args, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDDbgTrapDeviceSnapshotArgs struct {
	_              structs.HostLayout
	ExceptionMask  uint64
	SnapshotBufPtr P64
	NumDevices     uint32
	EntrySize      uint32
}

// KFDDbgTrapArgs is struct kfd_ioctl_dbg_trap_args, from
// include/uapi/linux/kfd_ioctl.h.
//
// The anonymous union members of the C struct are accessed through the
// Enable(), SendRuntimeEvent(), SetExceptionsEnabled(), LaunchOverride(), LaunchMode(), SuspendQueues(), ResumeQueues(), SetNodeAddressWatch(), ClearNodeAddressWatch(), SetFlags(), QueryDebugEvent(), QueryExceptionInfo(), QueueSnapshot() and DeviceSnapshot() methods.
// +marshal strict
type KFDDbgTrapArgs struct {
	_    structs.HostLayout
	PID  uint32
	Op   uint32
	Data [3]uint64
}

// KFDPmcSettings is struct kfd_ioctl_pmc_settings, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDPmcSettings struct {
	_               structs.HostLayout
	GPUID           uint32
	Lock            uint32
	PerfcountEnable uint32
}

// KFDPtlControl is struct kfd_ioctl_ptl_control, from
// include/uapi/linux/kfd_ioctl.h.
// +marshal strict
type KFDPtlControl struct {
	_      structs.HostLayout
	GPUID  uint32
	Enable uint32
}

// KFDProfilerArgs is struct kfd_ioctl_profiler_args, from
// include/uapi/linux/kfd_ioctl.h.
//
// The anonymous union members of the C struct are accessed through the
// Pmc(), Ptl() and Version() methods.
// +marshal strict
type KFDProfilerArgs struct {
	_    structs.HostLayout
	Op   uint32
	Data [3]uint32
}
