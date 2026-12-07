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
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// syncobjFD wraps a host DRM syncobj FD, as returned by
// DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD (without
// DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE) and by
// DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE (AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ_FD).
//
// A syncobj FD is an opaque handle that can only be imported into a DRM
// file with DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE: like Linux's drm_syncobj_file_fops,
// it supports no ioctls, mmap(2) or poll(2). (Waitable sync_file FDs are
// syncFileFDs.)
//
// syncobjFD is not savable.
type syncobjFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD

	// amdp is the amdproxy that created the FD. Guest syncobj FDs are only
	// translated by render node FDs of the same amdproxy.
	amdp   *amdproxy
	hostFD int32
}

// newSyncobjFD wraps hostFD in a syncobjFD and installs it in env's FD table
// (with O_CLOEXEC if cloexec is true), returning the guest FD and a function
// that uninstalls it again (see installFDWithRollback). newSyncobjFD takes
// ownership of hostFD, closing it on failure.
func newSyncobjFD(ctx context.Context, env taskEnv, amdp *amdproxy, hostFD int32, cloexec bool) (int32, func(), error) {
	vd := amdp.vfsObj.NewAnonVirtualDentry("drm_syncobj")
	defer vd.DecRef(ctx)
	fd := &syncobjFD{
		amdp:   amdp,
		hostFD: hostFD,
	}
	if err := fd.vfsfd.Init(fd, linux.O_RDWR, auth.CredentialsFromContext(ctx), vd.Mount(), vd.Dentry(), &vfs.FileDescriptionOptions{
		UseDentryMetadata: true,
		DenyPRead:         true,
		DenyPWrite:        true,
	}); err != nil {
		amdp.hostOps.Close(hostFD)
		return -1, nil, err
	}
	// From here, Release (via DecRef in installFDWithRollback, or via
	// rollback) closes hostFD on failure.
	return installFDWithRollback(ctx, env, &fd.vfsfd, cloexec)
}

// Release implements vfs.FileDescriptionImpl.Release.
func (fd *syncobjFD) Release(ctx context.Context) {
	fd.amdp.hostOps.Close(fd.hostFD)
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (fd *syncobjFD) Ioctl(ctx context.Context, uio usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	ctx.Debugf("amdproxy: unsupported DRM syncobj FD ioctl %#x", args[1].Uint())
	return 0, linuxerr.ENOTTY
}

// syncobjFD does not implement ConfigureMMap (the vfs default fails with
// ENODEV) or Epollable (Linux's drm_syncobj_file_fops has no poll
// operation).
