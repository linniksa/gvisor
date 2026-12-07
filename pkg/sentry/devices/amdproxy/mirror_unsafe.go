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

// This file isolates the raw memory-management system calls used to mirror
// guest pages into the sentry's address space.

package amdproxy

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
)

// hostReserve reserves length bytes of inaccessible sentry address space.
func hostReserve(length uintptr) (uintptr, unix.Errno) {
	m, _, errno := unix.RawSyscall6(unix.SYS_MMAP, 0, length, unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, ^uintptr(0), 0)
	return m, errno
}

// hostRemapFixed creates a second mapping of the shared mapping [src,
// src+length) at dst, replacing whatever was mapped at dst. An old_size of 0
// asks mremap(2) to duplicate rather than move the source mapping.
func hostRemapFixed(src, length, dst uintptr) unix.Errno {
	_, _, errno := unix.RawSyscall6(unix.SYS_MREMAP, src, 0, length, linux.MREMAP_MAYMOVE|linux.MREMAP_FIXED, dst, 0)
	return errno
}

// hostUnmap unmaps [addr, addr+length).
func hostUnmap(addr, length uintptr) unix.Errno {
	_, _, errno := unix.RawSyscall(unix.SYS_MUNMAP, addr, length, 0)
	return errno
}

// hostPopulateWrite prefaults [addr, addr+length) for writing.
func hostPopulateWrite(addr, length uintptr) unix.Errno {
	_, _, errno := unix.Syscall(unix.SYS_MADVISE, addr, length, unix.MADV_POPULATE_WRITE)
	return errno
}

// hostProbePopulateWrite applies MADV_POPULATE_WRITE to a new one-page private
// anonymous read/write mapping, which every kernel that supports the advice
// can populate, and classifies the result (see classifyPopulateProbe). A
// failure to create the probe mapping is inconclusive.
func hostProbePopulateWrite() populateProbeResult {
	length := uintptr(hostarch.PageSize)
	m, _, errno := unix.RawSyscall6(unix.SYS_MMAP, 0, length, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, ^uintptr(0), 0)
	if errno != 0 {
		return classifyPopulateProbe(errno, 0)
	}
	defer hostUnmap(m, length)
	return classifyPopulateProbe(0, hostPopulateWrite(m, length))
}
