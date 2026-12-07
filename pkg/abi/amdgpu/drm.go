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

// Core DRM constants, ioctl numbers and argument structs used on amdgpu
// render nodes, from include/uapi/drm/drm.h.

package amdgpu

import (
	"structs"

	"gvisor.dev/gvisor/pkg/abi/linux"
)

// Constants from include/uapi/drm/drm.h.

const DRM_NAME = "drm"

const DRM_CAP_DUMB_BUFFER = 0x1

const DRM_CAP_VBLANK_HIGH_CRTC = 0x2

const (
	DRM_CAP_DUMB_PREFERRED_DEPTH = 0x3
	DRM_CAP_DUMB_PREFER_SHADOW   = 0x4
)

const DRM_CAP_PRIME = 0x5

const (
	DRM_PRIME_CAP_IMPORT = 0x1
	DRM_PRIME_CAP_EXPORT = 0x2
)

const DRM_CAP_TIMESTAMP_MONOTONIC = 0x6

const DRM_CAP_ASYNC_PAGE_FLIP = 0x7

const (
	DRM_CAP_CURSOR_WIDTH  = 0x8
	DRM_CAP_CURSOR_HEIGHT = 0x9
)

const DRM_CAP_ADDFB2_MODIFIERS = 0x10

const DRM_CAP_PAGE_FLIP_TARGET = 0x11

const DRM_CAP_CRTC_IN_VBLANK_EVENT = 0x12

const DRM_CAP_SYNCOBJ = 0x13

const DRM_CAP_SYNCOBJ_TIMELINE = 0x14

const DRM_CAP_ATOMIC_ASYNC_PAGE_FLIP = 0x15

const (
	DRM_CLIENT_CAP_STEREO_3D            = 1
	DRM_CLIENT_CAP_UNIVERSAL_PLANES     = 2
	DRM_CLIENT_CAP_ATOMIC               = 3
	DRM_CLIENT_CAP_ASPECT_RATIO         = 4
	DRM_CLIENT_CAP_WRITEBACK_CONNECTORS = 5
	DRM_CLIENT_CAP_CURSOR_PLANE_HOTSPOT = 6
	DRM_CLIENT_CAP_PLANE_COLOR_PIPELINE = 7
)

const (
	DRM_RDWR    = linux.O_RDWR
	DRM_CLOEXEC = linux.O_CLOEXEC
)

const DRM_SYNCOBJ_CREATE_SIGNALED = 1 << 0

const (
	DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE = 1 << 0
	DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_TIMELINE         = 1 << 1
)

const (
	DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE = 1 << 0
	DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_TIMELINE         = 1 << 1
)

const (
	DRM_SYNCOBJ_WAIT_FLAGS_WAIT_ALL        = 1 << 0
	DRM_SYNCOBJ_WAIT_FLAGS_WAIT_FOR_SUBMIT = 1 << 1
	DRM_SYNCOBJ_WAIT_FLAGS_WAIT_AVAILABLE  = 1 << 2
	DRM_SYNCOBJ_WAIT_FLAGS_WAIT_DEADLINE   = 1 << 3
)

const DRM_SYNCOBJ_QUERY_FLAGS_LAST_SUBMITTED = 1 << 0

const DRM_CLIENT_NAME_MAX_LEN = 64

// Ioctl commands from include/uapi/drm/drm.h.
var (
	DRM_IOCTL_VERSION                 = DRM_IOWR(0x00, sizeOf[DRMVersion]())
	DRM_IOCTL_GET_UNIQUE              = DRM_IOWR(0x01, sizeOf[DRMUnique]())
	DRM_IOCTL_GET_MAGIC               = DRM_IOR(0x02, sizeOf[DRMAuth]())
	DRM_IOCTL_SET_VERSION             = DRM_IOWR(0x07, sizeOf[DRMSetVersion]())
	DRM_IOCTL_GEM_CLOSE               = DRM_IOW(0x09, sizeOf[DRMGEMClose]())
	DRM_IOCTL_GEM_FLINK               = DRM_IOWR(0x0a, sizeOf[DRMGEMFlink]())
	DRM_IOCTL_GEM_OPEN                = DRM_IOWR(0x0b, sizeOf[DRMGEMOpen]())
	DRM_IOCTL_GET_CAP                 = DRM_IOWR(0x0c, sizeOf[DRMGetCap]())
	DRM_IOCTL_SET_CLIENT_CAP          = DRM_IOW(0x0d, sizeOf[DRMSetClientCap]())
	DRM_IOCTL_AUTH_MAGIC              = DRM_IOW(0x11, sizeOf[DRMAuth]())
	DRM_IOCTL_SET_MASTER              = DRM_IO(0x1e)
	DRM_IOCTL_DROP_MASTER             = DRM_IO(0x1f)
	DRM_IOCTL_PRIME_HANDLE_TO_FD      = DRM_IOWR(0x2d, sizeOf[DRMPrimeHandle]())
	DRM_IOCTL_PRIME_FD_TO_HANDLE      = DRM_IOWR(0x2e, sizeOf[DRMPrimeHandle]())
	DRM_IOCTL_SYNCOBJ_CREATE          = DRM_IOWR(0xBF, sizeOf[DRMSyncobjCreate]())
	DRM_IOCTL_SYNCOBJ_DESTROY         = DRM_IOWR(0xC0, sizeOf[DRMSyncobjDestroy]())
	DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD    = DRM_IOWR(0xC1, sizeOf[DRMSyncobjHandle]())
	DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE    = DRM_IOWR(0xC2, sizeOf[DRMSyncobjHandle]())
	DRM_IOCTL_SYNCOBJ_WAIT            = DRM_IOWR(0xC3, sizeOf[DRMSyncobjWait]())
	DRM_IOCTL_SYNCOBJ_RESET           = DRM_IOWR(0xC4, sizeOf[DRMSyncobjArray]())
	DRM_IOCTL_SYNCOBJ_SIGNAL          = DRM_IOWR(0xC5, sizeOf[DRMSyncobjArray]())
	DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT   = DRM_IOWR(0xCA, sizeOf[DRMSyncobjTimelineWait]())
	DRM_IOCTL_SYNCOBJ_QUERY           = DRM_IOWR(0xCB, sizeOf[DRMSyncobjTimelineArray]())
	DRM_IOCTL_SYNCOBJ_TRANSFER        = DRM_IOWR(0xCC, sizeOf[DRMSyncobjTransfer]())
	DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL = DRM_IOWR(0xCD, sizeOf[DRMSyncobjTimelineArray]())
	DRM_IOCTL_SYNCOBJ_EVENTFD         = DRM_IOWR(0xCF, sizeOf[DRMSyncobjEventfd]())
	DRM_IOCTL_SET_CLIENT_NAME         = DRM_IOWR(0xD1, sizeOf[DRMSetClientName]())
	DRM_IOCTL_GEM_CHANGE_HANDLE       = DRM_IOWR(0xD2, sizeOf[DRMGEMChangeHandle]())
)

// DRMVersion is struct drm_version, from include/uapi/drm/drm.h.
//
// Name, Date and Desc are char __user * and the *Len fields are
// __kernel_size_t, so on LP64 there are 4 bytes of padding after
// VersionPatchlevel.
// +marshal strict
type DRMVersion struct {
	_                 structs.HostLayout
	VersionMajor      int32
	VersionMinor      int32
	VersionPatchlevel int32
	_                 [4]byte
	NameLen           uint64
	Name              P64
	DateLen           uint64
	Date              P64
	DescLen           uint64
	Desc              P64
}

// DRMUnique is struct drm_unique, from include/uapi/drm/drm.h.
//
// Unique is a char __user * buffer of UniqueLen bytes.
// +marshal strict
type DRMUnique struct {
	_         structs.HostLayout
	UniqueLen uint64
	Unique    P64
}

// DRMAuth is struct drm_auth, from include/uapi/drm/drm.h.
// +marshal strict
type DRMAuth struct {
	_     structs.HostLayout
	Magic uint32
}

// DRMSetVersion is struct drm_set_version, from include/uapi/drm/drm.h.
// +marshal strict
type DRMSetVersion struct {
	_          structs.HostLayout
	DRMDIMajor int32
	DRMDIMinor int32
	DRMDDMajor int32
	DRMDDMinor int32
}

// DRMGEMClose is struct drm_gem_close, from include/uapi/drm/drm.h.
// +marshal strict
type DRMGEMClose struct {
	_      structs.HostLayout
	Handle uint32
	Pad    uint32
}

// DRMGEMFlink is struct drm_gem_flink, from include/uapi/drm/drm.h.
// +marshal strict
type DRMGEMFlink struct {
	_      structs.HostLayout
	Handle uint32
	Name   uint32
}

// DRMGEMOpen is struct drm_gem_open, from include/uapi/drm/drm.h.
// +marshal strict
type DRMGEMOpen struct {
	_      structs.HostLayout
	Name   uint32
	Handle uint32
	Size   uint64
}

// DRMGEMChangeHandle is struct drm_gem_change_handle, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMGEMChangeHandle struct {
	_         structs.HostLayout
	Handle    uint32
	NewHandle uint32
}

// DRMGetCap is struct drm_get_cap, from include/uapi/drm/drm.h.
// +marshal strict
type DRMGetCap struct {
	_          structs.HostLayout
	Capability uint64
	Value      uint64
}

// DRMSetClientCap is struct drm_set_client_cap, from include/uapi/drm/drm.h.
// +marshal strict
type DRMSetClientCap struct {
	_          structs.HostLayout
	Capability uint64
	Value      uint64
}

// DRMPrimeHandle is struct drm_prime_handle, from include/uapi/drm/drm.h.
// +marshal strict
type DRMPrimeHandle struct {
	_      structs.HostLayout
	Handle uint32
	Flags  uint32
	FD     int32
}

// DRMSyncobjCreate is struct drm_syncobj_create, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjCreate struct {
	_      structs.HostLayout
	Handle uint32
	Flags  uint32
}

// DRMSyncobjDestroy is struct drm_syncobj_destroy, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjDestroy struct {
	_      structs.HostLayout
	Handle uint32
	Pad    uint32
}

// DRMSyncobjHandle is struct drm_syncobj_handle, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjHandle struct {
	_      structs.HostLayout
	Handle uint32
	Flags  uint32
	FD     int32
	Pad    uint32
	Point  uint64
}

// DRMSyncobjTransfer is struct drm_syncobj_transfer, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjTransfer struct {
	_         structs.HostLayout
	SrcHandle uint32
	DstHandle uint32
	SrcPoint  uint64
	DstPoint  uint64
	Flags     uint32
	Pad       uint32
}

// DRMSyncobjWait is struct drm_syncobj_wait, from include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjWait struct {
	_             structs.HostLayout
	Handles       P64
	TimeoutNsec   int64
	CountHandles  uint32
	Flags         uint32
	FirstSignaled uint32
	Pad           uint32
	DeadlineNsec  uint64
}

// DRMSyncobjTimelineWait is struct drm_syncobj_timeline_wait, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjTimelineWait struct {
	_             structs.HostLayout
	Handles       P64
	Points        P64
	TimeoutNsec   int64
	CountHandles  uint32
	Flags         uint32
	FirstSignaled uint32
	Pad           uint32
	DeadlineNsec  uint64
}

// DRMSyncobjEventfd is struct drm_syncobj_eventfd, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjEventfd struct {
	_      structs.HostLayout
	Handle uint32
	Flags  uint32
	Point  uint64
	FD     int32
	Pad    uint32
}

// DRMSyncobjArray is struct drm_syncobj_array, from include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjArray struct {
	_            structs.HostLayout
	Handles      P64
	CountHandles uint32
	Pad          uint32
}

// DRMSyncobjTimelineArray is struct drm_syncobj_timeline_array, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSyncobjTimelineArray struct {
	_            structs.HostLayout
	Handles      P64
	Points       P64
	CountHandles uint32
	Flags        uint32
}

// DRMSetClientName is struct drm_set_client_name, from
// include/uapi/drm/drm.h.
// +marshal strict
type DRMSetClientName struct {
	_       structs.HostLayout
	NameLen uint64
	Name    P64
}
