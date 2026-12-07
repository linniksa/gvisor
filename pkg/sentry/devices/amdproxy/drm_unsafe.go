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

// This file isolates the unsafe surface of the render node proxy: passing
// variably-sized DRM ioctl arguments to the host, and the layout of info
// structures filtered by amdproxy.

package amdproxy

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/marshal"
)

// hostIoctlSized invokes DRM ioctl cmd on hostFD with a sentry copy of args
// in a heap-allocated buffer of at least maxSize bytes, and updates args from
// the copy afterwards. cmd may encode a size smaller than args (an older
// version of the struct); the host then only accesses a prefix of the
// buffer, the remainder of which is zero (as Linux's drm_ioctl() zero-extends
// short arguments).
//
// See hostIoctlArgs for the rules on staging buffers referenced by args.
func hostIoctlSized(ops HostOps, hostFD int32, cmd uint32, args marshal.Marshallable, maxSize int) (uintptr, unix.Errno) {
	buf := make([]byte, max(maxSize, args.SizeBytes()))
	args.MarshalUnsafe(buf)
	n, errno := ops.Ioctl(hostFD, cmd, uintptr(unsafe.Pointer(&buf[0])))
	runtime.KeepAlive(buf)
	args.UnmarshalUnsafe(buf)
	return n, errno
}

// Byte offsets of the amdgpu info fields that report user queue support,
// which amdproxy hides for GPUs on which it does not support user queues.
var (
	devInfoUserqIPMaskOffset = int(unsafe.Offsetof(amdgpu.DRMAmdgpuInfoDevice{}.UserqIPMask))
	hwIPInfoUserqSlotsOffset = int(unsafe.Offsetof(amdgpu.DRMAmdgpuInfoHWIP{}.UserqNumSlots))
)
