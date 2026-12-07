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
	"runtime"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
)

// maxSyncFileFences bounds SYNC_IOC_FILE_INFO's num_fences.
const maxSyncFileFences = 1024

// syncFileFD wraps a host sync_file FD.
//
// syncFileFD is not savable.
type syncFileFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD

	amdp   *amdproxy
	hostFD int32
	queue  waiter.Queue
}

// newSyncFileFD wraps hostFD in a syncFileFD and installs it in env's FD
// table with O_CLOEXEC, returning the guest FD and a function that
// uninstalls it again (see installFDWithRollback). newSyncFileFD takes
// ownership of hostFD, closing it on failure.
func newSyncFileFD(ctx context.Context, env taskEnv, amdp *amdproxy, hostFD int32) (int32, func(), error) {
	vd := amdp.vfsObj.NewAnonVirtualDentry("sync_file")
	defer vd.DecRef(ctx)
	fd := &syncFileFD{
		amdp:   amdp,
		hostFD: hostFD,
	}
	if err := amdp.hostOps.NotifierAdd(hostFD, &fd.queue); err != nil {
		amdp.hostOps.Close(hostFD)
		return -1, nil, err
	}
	if err := fd.vfsfd.Init(fd, linux.O_RDONLY, auth.CredentialsFromContext(ctx), vd.Mount(), vd.Dentry(), &vfs.FileDescriptionOptions{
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
func (fd *syncFileFD) Release(ctx context.Context) {
	fd.amdp.hostOps.NotifierRemove(fd.hostFD)
	fd.queue.Notify(waiter.EventHUp)
	fd.amdp.hostOps.Close(fd.hostFD)
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (fd *syncFileFD) Ioctl(ctx context.Context, uio usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	cmd := args[1].Uint()
	cc := &ioCopyContext{ctx: ctx, io: uio}
	addr := args[2].Pointer()
	switch cmd {
	case amdgpu.SYNC_IOC_MERGE:
		env, err := fd.amdp.env(ctx)
		if err != nil {
			return 0, err
		}
		var data amdgpu.SyncMergeData
		if _, err := data.CopyIn(cc, addr); err != nil {
			return 0, err
		}
		file := env.GetFile(data.FD2)
		if file == nil {
			return 0, linuxerr.EBADF
		}
		defer file.DecRef(ctx)
		other, ok := file.Impl().(*syncFileFD)
		if !ok || other.amdp != fd.amdp {
			return 0, linuxerr.EINVAL
		}
		guestFD2, guestFence := data.FD2, data.Fence
		data.FD2 = other.hostFD
		_, errno := hostIoctlArgs(fd.amdp.hostOps, fd.hostFD, cmd, &data)
		data.FD2 = guestFD2
		if errno != 0 {
			return 0, errno
		}
		newFD, rollback, err := newSyncFileFD(ctx, env, fd.amdp, data.Fence)
		if err != nil {
			data.Fence = guestFence
			return 0, err
		}
		data.Fence = newFD
		if _, err := data.CopyOut(cc, addr); err != nil {
			// Like Linux's sync_file_ioctl_merge(), which only installs the
			// FD once the guest has been told about it.
			rollback()
			return 0, err
		}
		return 0, nil

	case amdgpu.SYNC_IOC_FILE_INFO:
		var info amdgpu.SyncFileInfo
		if _, err := info.CopyIn(cc, addr); err != nil {
			return 0, err
		}
		if info.NumFences > maxSyncFileFences {
			return 0, linuxerr.EINVAL
		}
		guestPtr, guestNum := info.SyncFenceInfo, info.NumFences
		var fences []amdgpu.SyncFenceInfo
		if guestNum != 0 {
			fences = newStaging[amdgpu.SyncFenceInfo](int(guestNum))
		}
		info.SyncFenceInfo = amdgpu.P64(stagingAddr(fences))
		_, errno := hostIoctlArgs(fd.amdp.hostOps, fd.hostFD, cmd, &info)
		runtime.KeepAlive(fences)
		info.SyncFenceInfo = guestPtr
		if errno != 0 {
			return 0, errno
		}
		// With num_fences == 0, the host only reports the number of fences.
		if num := min(info.NumFences, uint32(len(fences))); num != 0 {
			if _, err := amdgpu.CopySyncFenceInfoSliceOut(cc, guestPtr.Addr(), fences[:num]); err != nil {
				return 0, err
			}
		}
		if _, err := info.CopyOut(cc, addr); err != nil {
			return 0, err
		}
		return 0, nil

	default:
		ctx.Debugf("amdproxy: unsupported sync_file ioctl %#x", cmd)
		return 0, linuxerr.ENOTTY
	}
}

// EventRegister implements waiter.Waitable.EventRegister.
func (fd *syncFileFD) EventRegister(e *waiter.Entry) error {
	fd.queue.EventRegister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		fd.queue.EventUnregister(e)
		return err
	}
	return nil
}

// EventUnregister implements waiter.Waitable.EventUnregister.
func (fd *syncFileFD) EventUnregister(e *waiter.Entry) {
	fd.queue.EventUnregister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		panic(fmt.Sprint("UpdateFD:", err))
	}
}

// Readiness implements waiter.Waitable.Readiness.
func (fd *syncFileFD) Readiness(mask waiter.EventMask) waiter.EventMask {
	return fd.amdp.hostOps.NonBlockingPoll(fd.hostFD, mask)
}

// Epollable implements vfs.FileDescriptionImpl.Epollable.
func (fd *syncFileFD) Epollable() bool {
	return true
}
