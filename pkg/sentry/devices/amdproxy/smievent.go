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

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
)

// smiEventReadLen bounds a single guest read(2) of an SMI event FD. Each
// event is a text line of at most KFD_SMI_EVENT_MSG_SIZE bytes.
const smiEventReadLen = 4096

// smiEventFD wraps the host anonymous FD returned by AMDKFD_IOC_SMI_EVENTS.
// Clients write(2) a 64-bit mask of KFD_SMI_EVENT_MASK_FROM_INDEX() bits to
// select events, then read(2) event text lines, waiting with poll(2).
//
// smiEventFD is not savable.
type smiEventFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD

	amdp   *amdproxy
	hostFD int32
	queue  waiter.Queue
	// caps are the driver capabilities of the kfdFD that created the FD.
	// Immutable.
	caps amdconf.DriverCaps
}

// hasCaps returns true if any capability in caps is enabled for fd.
func (fd *smiEventFD) hasCaps(caps amdconf.DriverCaps) bool {
	return fd.caps&caps != 0
}

// newSMIEventFD wraps hostFD in an smiEventFD and installs it in env's FD
// table with O_CLOEXEC, returning the guest FD and a function that
// uninstalls it again (see installFDWithRollback). newSMIEventFD takes
// ownership of hostFD, closing it on failure.
func newSMIEventFD(ctx context.Context, env taskEnv, amdp *amdproxy, caps amdconf.DriverCaps, hostFD int32) (int32, func(), error) {
	vd := amdp.vfsObj.NewAnonVirtualDentry("[kfd_smi_ev]")
	defer vd.DecRef(ctx)
	fd := &smiEventFD{
		amdp:   amdp,
		hostFD: hostFD,
		caps:   caps,
	}
	if err := amdp.hostOps.NotifierAdd(hostFD, &fd.queue); err != nil {
		amdp.hostOps.Close(hostFD)
		return -1, nil, err
	}
	if err := fd.vfsfd.Init(fd, linux.O_RDWR, auth.CredentialsFromContext(ctx), vd.Mount(), vd.Dentry(), &vfs.FileDescriptionOptions{
		UseDentryMetadata: true,
		DenyPRead:         true,
		DenyPWrite:        true,
	}); err != nil {
		amdp.hostOps.NotifierRemove(hostFD)
		amdp.hostOps.Close(hostFD)
		return -1, nil, err
	}
	return installFDWithRollback(ctx, env, &fd.vfsfd, true /* cloexec */)
}

// Release implements vfs.FileDescriptionImpl.Release.
func (fd *smiEventFD) Release(ctx context.Context) {
	fd.amdp.hostOps.NotifierRemove(fd.hostFD)
	fd.queue.Notify(waiter.EventHUp)
	fd.amdp.hostOps.Close(fd.hostFD)
}

// Read implements vfs.FileDescriptionImpl.Read.
func (fd *smiEventFD) Read(ctx context.Context, dst usermem.IOSequence, opts vfs.ReadOptions) (int64, error) {
	n := dst.NumBytes()
	if n == 0 {
		return 0, nil
	}
	if fd.amdp.hostOps.NonBlockingPoll(fd.hostFD, waiter.ReadableEvents) == 0 {
		return 0, linuxerr.ErrWouldBlock
	}
	buf := make([]byte, min(n, smiEventReadLen))
	got, errno := fd.amdp.hostOps.Read(fd.hostFD, buf)
	if errno != 0 {
		if errno == unix.EAGAIN || errno == unix.EWOULDBLOCK {
			return 0, linuxerr.ErrWouldBlock
		}
		return 0, errno
	}
	if got <= 0 {
		return 0, nil
	}
	w, err := dst.CopyOut(ctx, buf[:got])
	return int64(w), err
}

// Write implements vfs.FileDescriptionImpl.Write. Like Linux's
// kfd_smi_ev_write(), it consumes a 64-bit event mask.
func (fd *smiEventFD) Write(ctx context.Context, src usermem.IOSequence, opts vfs.WriteOptions) (int64, error) {
	if src.NumBytes() < 8 {
		return 0, linuxerr.EINVAL
	}
	buf := make([]byte, 8)
	if _, err := src.CopyIn(ctx, buf); err != nil {
		return 0, err
	}
	mask := hostarch.ByteOrder.Uint64(buf)
	// Events of all host processes would reveal activity outside the
	// sandbox.
	if mask&amdgpu.KFD_SMI_EVENT_MASK_FROM_INDEX(amdgpu.KFD_SMI_EVENT_ALL_PROCESS) != 0 && !fd.hasCaps(amdconf.CapProfiling) {
		return 0, linuxerr.EPERM
	}
	n, errno := fd.amdp.hostOps.Write(fd.hostFD, buf)
	if errno != 0 {
		return 0, errno
	}
	return int64(n), nil
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (fd *smiEventFD) Ioctl(ctx context.Context, uio usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	// kfd_smi_ev_fops has no ioctl operation.
	return 0, linuxerr.ENOTTY
}

// EventRegister implements waiter.Waitable.EventRegister.
func (fd *smiEventFD) EventRegister(e *waiter.Entry) error {
	fd.queue.EventRegister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		fd.queue.EventUnregister(e)
		return err
	}
	return nil
}

// EventUnregister implements waiter.Waitable.EventUnregister.
func (fd *smiEventFD) EventUnregister(e *waiter.Entry) {
	fd.queue.EventUnregister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		panic(fmt.Sprint("UpdateFD:", err))
	}
}

// Readiness implements waiter.Waitable.Readiness.
func (fd *smiEventFD) Readiness(mask waiter.EventMask) waiter.EventMask {
	return fd.amdp.hostOps.NonBlockingPoll(fd.hostFD, mask)
}

// Epollable implements vfs.FileDescriptionImpl.Epollable.
func (fd *smiEventFD) Epollable() bool {
	return true
}
