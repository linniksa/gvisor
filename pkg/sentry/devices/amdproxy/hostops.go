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
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/devutil"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fdnotifier"
	"gvisor.dev/gvisor/pkg/waiter"
)

// osHostOps implements HostOps using the real host kernel.
type osHostOps struct{}

// Open implements HostOps.Open.
func (osHostOps) Open(ctx context.Context, relpath string, useDevGofer bool, flags uint32) (int32, string, error) {
	if useDevGofer {
		devClient := devutil.GoferClientFromContext(ctx)
		if devClient == nil {
			ctx.Warningf("amdproxy: failed to open device gofer %s: devutil.CtxDevGoferClient is not set", relpath)
			return -1, "", linuxerr.ENOENT
		}
		if relpath == amdgpu.KFDDeviceName && !devClient.Direct() {
			ctx.Warningf("amdproxy: opening /dev/kfd over LISAFS binds it to the device gofer process instead of the sentry (requires --directfs=true)")
			return -1, "", linuxerr.EOPNOTSUPP
		}
		containerName := devClient.ContainerName()
		hostFD, err := devClient.OpenAt(ctx, relpath, flags)
		if err != nil {
			ctx.Warningf("amdproxy: failed to open device gofer %s: %v", relpath, err)
			return -1, "", err
		}
		return int32(hostFD), containerName, nil
	}
	abspath := filepath.Join("/dev", relpath)
	hostFD, err := unix.Openat(-1, abspath, int(flags&unix.O_ACCMODE|unix.O_NOFOLLOW|unix.O_CLOEXEC), 0)
	if err != nil {
		ctx.Warningf("amdproxy: failed to open host %s: %v", abspath, err)
		return -1, "", err
	}
	return int32(hostFD), "", nil
}

// Close implements HostOps.Close.
func (osHostOps) Close(fd int32) error {
	return unix.Close(int(fd))
}

// Ioctl implements HostOps.Ioctl.
func (osHostOps) Ioctl(fd int32, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	n, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(cmd), arg)
	return n, errno
}

// Read implements HostOps.Read.
func (osHostOps) Read(fd int32, buf []byte) (int, unix.Errno) {
	n, err := unix.Read(int(fd), buf)
	if err != nil {
		return 0, err.(unix.Errno)
	}
	return n, 0
}

// Write implements HostOps.Write.
func (osHostOps) Write(fd int32, buf []byte) (int, unix.Errno) {
	n, err := unix.Write(int(fd), buf)
	if err != nil {
		return 0, err.(unix.Errno)
	}
	return n, 0
}

// NotifierAdd implements HostOps.NotifierAdd.
func (osHostOps) NotifierAdd(fd int32, queue *waiter.Queue) error {
	return fdnotifier.AddFD(fd, queue)
}

// NotifierUpdate implements HostOps.NotifierUpdate.
func (osHostOps) NotifierUpdate(fd int32) error {
	return fdnotifier.UpdateFD(fd)
}

// NotifierRemove implements HostOps.NotifierRemove.
func (osHostOps) NotifierRemove(fd int32) {
	fdnotifier.RemoveFD(fd)
}

// NonBlockingPoll implements HostOps.NonBlockingPoll.
func (osHostOps) NonBlockingPoll(fd int32, mask waiter.EventMask) waiter.EventMask {
	return fdnotifier.NonBlockingPoll(fd, mask)
}

// MonotonicNowNS implements HostOps.MonotonicNowNS.
func (osHostOps) MonotonicNowNS() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		// CLOCK_MONOTONIC is always supported on Linux.
		panic(fmt.Sprintf("clock_gettime(CLOCK_MONOTONIC): %v", err))
	}
	return ts.Nano()
}
