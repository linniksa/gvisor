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

package fsutil

import (
	"path"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/log"
)

var openat2FallbackOnce sync.Once

// OpenNoSymlinks opens the absolute path p like openat2(2) with AT_FDCWD and
// RESOLVE_NO_SYMLINKS: it never follows a symbolic link in any component of
// p. A symbolic link in a parent component fails with ELOOP. Magic links,
// such as /proc/[pid]/fd/*, are symbolic links and are rejected the same way.
//
// p must be absolute and clean, so it has no "." or ".." components. flags
// apply to the last component and must contain O_NOFOLLOW. mode is used only
// with O_CREAT. O_TMPFILE is not supported.
//
// If openat2(2) fails with ENOSYS, for example because a seccomp filter
// inherited from the container runtime rejects it, OpenNoSymlinks resolves p
// one component at a time from "/" with openat(2) and O_NOFOLLOW instead.
// The fallback only uses openat(2), newfstatat(2) and close(2).
func OpenNoSymlinks(p string, flags int, mode uint32) (int, error) {
	if err := checkNoSymlinksArgs(p, flags); err != nil {
		return -1, err
	}
	how := unix.OpenHow{
		Flags:   uint64(flags),
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	}
	if flags&unix.O_CREAT != 0 {
		how.Mode = uint64(mode)
	}
	for {
		fd, err := unix.Openat2(unix.AT_FDCWD, p, &how)
		switch err {
		case unix.EINTR:
			continue
		case unix.ENOSYS:
			openat2FallbackOnce.Do(func() {
				log.Warningf("openat2(2) is not available (ENOSYS), probably because an inherited seccomp filter rejects it. Paths are resolved without symlinks by openat(2) with O_NOFOLLOW for each component instead.")
			})
			return openNoSymlinksWalk(p, flags, mode)
		}
		return fd, err
	}
}

func checkNoSymlinksArgs(p string, flags int) error {
	if !path.IsAbs(p) || path.Clean(p) != p || strings.IndexByte(p, 0) >= 0 {
		return unix.EINVAL
	}
	if flags&unix.O_NOFOLLOW == 0 || flags&unix.O_TMPFILE == unix.O_TMPFILE {
		return unix.EINVAL
	}
	return nil
}

// openNoSymlinksWalk implements OpenNoSymlinks without openat2(2).
//
// Each parent component is opened relative to the FD of the previous one
// with O_PATH|O_DIRECTORY|O_NOFOLLOW, so the walk never follows a symbolic
// link and every component it enters is pinned by an FD. Renames cannot
// redirect the walk outside of the directories it has already opened.
//
// Precondition: checkNoSymlinksArgs(p, flags) == nil.
func openNoSymlinksWalk(p string, flags int, mode uint32) (int, error) {
	if flags&unix.O_CREAT == 0 {
		mode = 0
	}
	if p == "/" {
		// The root has no component that can be a symlink.
		return openatRetry(unix.AT_FDCWD, "/", flags, mode)
	}
	dirFD, err := openatRetry(unix.AT_FDCWD, "/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	components := strings.Split(p[1:], "/")
	for _, name := range components[:len(components)-1] {
		fd, err := openatRetry(dirFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == unix.ENOTDIR {
			// O_PATH|O_NOFOLLOW resolves a symlink to the link itself, which
			// then fails the O_DIRECTORY check. Report it with the same error
			// as openat2(2) with RESOLVE_NO_SYMLINKS. This check only selects
			// the error number: the walk has already failed.
			var stat unix.Stat_t
			if unix.Fstatat(dirFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW) == nil && stat.Mode&unix.S_IFMT == unix.S_IFLNK {
				err = unix.ELOOP
			}
		}
		_ = unix.Close(dirFD)
		if err != nil {
			return -1, err
		}
		dirFD = fd
	}
	defer unix.Close(dirFD)
	return openatRetry(dirFD, components[len(components)-1], flags, mode)
}

func openatRetry(dirFD int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirFD, name, flags, mode)
		if err != unix.EINTR {
			return fd, err
		}
	}
}
