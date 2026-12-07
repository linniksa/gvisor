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

// dma-buf and sync_file constants, ioctl numbers and argument structs, from
// include/uapi/linux/dma-buf.h and include/uapi/linux/sync_file.h.

package amdgpu

import (
	"structs"

	"gvisor.dev/gvisor/pkg/abi/linux"
)

// Constants from include/uapi/linux/dma-buf.h.

const (
	DMA_BUF_SYNC_READ             = 1 << 0
	DMA_BUF_SYNC_WRITE            = 2 << 0
	DMA_BUF_SYNC_RW               = DMA_BUF_SYNC_READ | DMA_BUF_SYNC_WRITE
	DMA_BUF_SYNC_START            = 0 << 2
	DMA_BUF_SYNC_END              = 1 << 2
	DMA_BUF_SYNC_VALID_FLAGS_MASK = DMA_BUF_SYNC_RW | DMA_BUF_SYNC_END
)

const DMA_BUF_NAME_LEN = 32

// Ioctl commands from include/uapi/linux/dma-buf.h.
var (
	DMA_BUF_IOCTL_SYNC             = linux.IOW(DMA_BUF_BASE, 0, sizeOf[DMABufSync]())
	DMA_BUF_SET_NAME               = linux.IOW(DMA_BUF_BASE, 1, 8 /* sizeof(const char *) */)
	DMA_BUF_SET_NAME_A             = linux.IOW(DMA_BUF_BASE, 1, 4 /* sizeof(__u32) */)
	DMA_BUF_SET_NAME_B             = linux.IOW(DMA_BUF_BASE, 1, 8 /* sizeof(__u64) */)
	DMA_BUF_IOCTL_EXPORT_SYNC_FILE = linux.IOWR(DMA_BUF_BASE, 2, sizeOf[DMABufExportSyncFile]())
	DMA_BUF_IOCTL_IMPORT_SYNC_FILE = linux.IOW(DMA_BUF_BASE, 3, sizeOf[DMABufImportSyncFile]())
)

// Constants from include/uapi/linux/sync_file.h.

// Ioctl commands from include/uapi/linux/sync_file.h.
var (
	SYNC_IOC_MERGE        = linux.IOWR(SYNC_IOC_MAGIC, 3, sizeOf[SyncMergeData]())
	SYNC_IOC_FILE_INFO    = linux.IOWR(SYNC_IOC_MAGIC, 4, sizeOf[SyncFileInfo]())
	SYNC_IOC_SET_DEADLINE = linux.IOW(SYNC_IOC_MAGIC, 5, sizeOf[SyncSetDeadline]())
)

// DMABufSync is struct dma_buf_sync, from include/uapi/linux/dma-buf.h.
// +marshal strict
type DMABufSync struct {
	_     structs.HostLayout
	Flags uint64
}

// DMABufExportSyncFile is struct dma_buf_export_sync_file, from
// include/uapi/linux/dma-buf.h.
// +marshal strict
type DMABufExportSyncFile struct {
	_     structs.HostLayout
	Flags uint32
	FD    int32
}

// DMABufImportSyncFile is struct dma_buf_import_sync_file, from
// include/uapi/linux/dma-buf.h.
// +marshal strict
type DMABufImportSyncFile struct {
	_     structs.HostLayout
	Flags uint32
	FD    int32
}

// SyncMergeData is struct sync_merge_data, from
// include/uapi/linux/sync_file.h.
// +marshal strict
type SyncMergeData struct {
	_     structs.HostLayout
	Name  [32]byte
	FD2   int32
	Fence int32
	Flags uint32
	Pad   uint32
}

// SyncFenceInfo is struct sync_fence_info, from
// include/uapi/linux/sync_file.h.
// +marshal strict slice:SyncFenceInfoSlice
type SyncFenceInfo struct {
	_           structs.HostLayout
	ObjName     [32]byte
	DriverName  [32]byte
	Status      int32
	Flags       uint32
	TimestampNS uint64
}

// SyncFileInfo is struct sync_file_info, from
// include/uapi/linux/sync_file.h.
// +marshal strict
type SyncFileInfo struct {
	_             structs.HostLayout
	Name          [32]byte
	Status        int32
	Flags         uint32
	NumFences     uint32
	Pad           uint32
	SyncFenceInfo P64
}

// SyncSetDeadline is struct sync_set_deadline, from
// include/uapi/linux/sync_file.h.
// +marshal strict
type SyncSetDeadline struct {
	_          structs.HostLayout
	DeadlineNS uint64
	Pad        uint64
}
