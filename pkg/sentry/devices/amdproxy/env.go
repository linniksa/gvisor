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

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// taskEnv abstracts the resources of the task invoking an ioctl that ioctl
// handlers need beyond its memory (which is accessed through the usermem.IO
// passed to Ioctl). *kernel.Task provides the production implementation;
// tests substitute a fake FD table and page mirror.
type taskEnv interface {
	// GetFile returns the file in the task's FD table at fd, with a reference
	// held, or nil.
	GetFile(fd int32) *vfs.FileDescription

	// NewFDFrom installs file in the task's FD table at the lowest FD >=
	// minFD.
	NewFDFrom(minFD int32, file *vfs.FileDescription, flags kernel.FDFlags) (int32, error)

	// RemoveFile removes every entry of the task's FD table that refers to
	// file (whatever their FD numbers), dropping the table's references.
	RemoveFile(ctx context.Context, file *vfs.FileDescription)

	// Interrupted returns true if the task has a pending interrupt.
	Interrupted() bool

	// MirrorGuestPages implements MirrorGuestPages for the task.
	MirrorGuestPages(addr, length uint64, writable bool) (*MirroredPages, uintptr, error)

	// MonotonicNowNS returns the sandbox's (virtualized) CLOCK_MONOTONIC time
	// in nanoseconds, as observed by the task.
	MonotonicNowNS() int64
}

// kernelTaskEnv implements taskEnv for a *kernel.Task.
type kernelTaskEnv struct {
	*kernel.Task
}

// MirrorGuestPages implements taskEnv.MirrorGuestPages.
func (e kernelTaskEnv) MirrorGuestPages(addr, length uint64, writable bool) (*MirroredPages, uintptr, error) {
	return MirrorGuestPages(e.Task, addr, length, writable)
}

// MonotonicNowNS implements taskEnv.MonotonicNowNS.
func (e kernelTaskEnv) MonotonicNowNS() int64 {
	return e.Task.Kernel().MonotonicClock().Now().Nanoseconds()
}

// RemoveFile implements taskEnv.RemoveFile.
func (e kernelTaskEnv) RemoveFile(ctx context.Context, file *vfs.FileDescription) {
	e.Task.FDTable().RemoveIf(ctx, func(f *vfs.FileDescription, _ kernel.FDFlags) bool {
		return f == file
	})
}

// env returns the taskEnv for the task invoking an ioctl.
func (amdp *amdproxy) env(ctx context.Context) (taskEnv, error) {
	if amdp.envFn != nil {
		return amdp.envFn(ctx)
	}
	t := kernel.TaskFromContext(ctx)
	if t == nil {
		// Ioctls are only invoked from task goroutines.
		return nil, fmt.Errorf("amdproxy: ioctl invoked without a task context: %w", linuxerr.EINVAL)
	}
	return kernelTaskEnv{t}, nil
}

// ioCopyContext implements marshal.CopyContext for the memory of the task
// invoking an ioctl.
type ioCopyContext struct {
	ctx context.Context
	io  usermem.IO
}

var _ marshal.CopyContext = (*ioCopyContext)(nil)

// CopyScratchBuffer implements marshal.CopyContext.CopyScratchBuffer.
func (cc *ioCopyContext) CopyScratchBuffer(size int) []byte {
	return make([]byte, size)
}

// CopyInBytes implements marshal.CopyContext.CopyInBytes.
func (cc *ioCopyContext) CopyInBytes(addr hostarch.Addr, dst []byte) (int, error) {
	return cc.io.CopyIn(cc.ctx, addr, dst, usermem.IOOpts{})
}

// CopyOutBytes implements marshal.CopyContext.CopyOutBytes.
func (cc *ioCopyContext) CopyOutBytes(addr hostarch.Addr, src []byte) (int, error) {
	return cc.io.CopyOut(cc.ctx, addr, src, usermem.IOOpts{})
}

// ioctlDir returns the direction bits of ioctl request cmd.
func ioctlDir(cmd uint32) (in, out bool) {
	dir := cmd >> linux.IOC_DIRSHIFT
	return dir&linux.IOC_WRITE != 0, dir&linux.IOC_READ != 0
}

// marshalPtr is satisfied by pointers to marshallable ioctl argument types.
type marshalPtr[T any] interface {
	*T
	marshal.Marshallable
}

// installFDWithRollback installs file in env's FD table, with O_CLOEXEC if
// cloexec is true, consuming the caller's reference on file in all cases.
//
// On success, it returns the guest FD and a rollback function, which the
// caller must invoke if it fails to report the FD to the guest (e.g. if the
// final copyout of the ioctl argument faults).
//
// Linux reserves the FD number (get_unused_fd_flags()), copies it out and
// only publishes the file (fd_install()) once the copy succeeded. gVisor's
// kernel.FDTable does not expose such a reservation of a slot with a nil
// placeholder, so, like gVisor's own pipe(2) (sys_pipe.go, which installs
// both FDs, copies them out and removes them again on failure), the file is
// installed before the copyout and removed again on failure. Unlike
// sys_pipe.go, rollback does not remove FDs by number: it uses
// FDTable.RemoveIf to remove every entry that refers to file (by pointer
// identity). That never closes an unrelated file if another thread already
// closed the FD and the number was reused, and it also removes duplicates
// (dup(2)) that another thread created in the same table meanwhile, which
// refer to an object that the guest was told was never created. Removing the
// last reference releases file, closing the host resource it wraps.
//
// Since the file is published before the copyout, rollback can not reach
// references that escaped the installing FD table in that window (e.g. an FD
// table copied by a concurrent fork(2), or a file sent over a Unix socket);
// those keep the host resource alive until they are closed, exactly as if
// the guest had duplicated the FD after a successful ioctl. This is the same
// window that sys_pipe.go has.
//
// cloexec only affects the guest FD; host FDs held by amdproxy are always
// close-on-exec.
func installFDWithRollback(ctx context.Context, env taskEnv, file *vfs.FileDescription, cloexec bool) (int32, func(), error) {
	defer file.DecRef(ctx)
	fd, err := env.NewFDFrom(0, file, kernel.FDFlags{CloseOnExec: cloexec})
	if err != nil {
		return -1, nil, err
	}
	// The FD table's reference keeps file alive while it is installed, and
	// rollback only compares the pointer.
	rollback := func() {
		env.RemoveFile(ctx, file)
	}
	return fd, rollback, nil
}
