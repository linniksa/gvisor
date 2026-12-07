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

// This file isolates the unsafe.Pointer surface of amdproxy: passing sentry
// buffers to host ioctls.

package amdproxy

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/marshal"
)

// hostIoctlArgs invokes ioctl cmd on hostFD with a sentry copy of args, and
// updates args from the copy afterwards (the host kernel's copy_to_user, if
// any, happens regardless of the return value).
//
// The copy is heap-allocated (it has a non-constant size), so its address
// remains valid across the call even though it is passed as a uintptr.
// Callers that point fields of args at other sentry staging buffers must keep
// those buffers alive across this call with runtime.KeepAlive, and must
// allocate them with newStaging.
func hostIoctlArgs(ops HostOps, hostFD int32, cmd uint32, args marshal.Marshallable) (uintptr, unix.Errno) {
	buf := make([]byte, args.SizeBytes())
	args.MarshalUnsafe(buf)
	n, errno := ops.Ioctl(hostFD, cmd, uintptr(unsafe.Pointer(&buf[0])))
	runtime.KeepAlive(buf)
	args.UnmarshalUnsafe(buf)
	return n, errno
}

// newStaging returns a heap-allocated staging slice of n elements. Heap
// objects never move, so their addresses may be passed to the host as
// integers.
//
//go:noinline
func newStaging[T any](n int) []T {
	return make([]T, n)
}

// stagingAddr returns the sentry address of the first element of s, or 0 if s
// is empty.
func stagingAddr[T any](s []T) uint64 {
	if len(s) == 0 {
		return 0
	}
	return uint64(uintptr(unsafe.Pointer(&s[0])))
}
