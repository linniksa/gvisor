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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	createFlags = unix.O_RDONLY | unix.O_CREAT | unix.O_EXCL | unix.O_NOFOLLOW | unix.O_NOCTTY | unix.O_CLOEXEC
	pathFlags   = unix.O_PATH | unix.O_CLOEXEC | unix.O_NOFOLLOW
	enosysEnv   = "FSUTIL_TEST_OPENAT2_ENOSYS"
)

type openFunc func(p string, flags int, mode uint32) (int, error)

// realTempDir returns a test directory whose path has no symlinks.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return dir
}

func openat2Supported() bool {
	fd, err := unix.Openat2(unix.AT_FDCWD, "/", &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC})
	if err != nil {
		return false
	}
	unix.Close(fd)
	return true
}

func fileType(t *testing.T, fd int) uint32 {
	t.Helper()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		t.Fatalf("Fstat: %v", err)
	}
	return stat.Mode & unix.S_IFMT
}

func mustNotExist(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Errorf("Lstat(%q) = %v, want ENOENT", p, err)
	}
}

// checkOpenNoSymlinks runs the behavior checks shared by openat2(2) and the
// openat(2) walk against a real filesystem.
func checkOpenNoSymlinks(t *testing.T, open openFunc) {
	dir := realTempDir(t)
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "target"), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "file"), filepath.Join(dir, "filelink")); err != nil {
		t.Fatal(err)
	}

	t.Run("create", func(t *testing.T) {
		p := filepath.Join(realDir, "new")
		fd, err := open(p, createFlags, 0644)
		if err != nil {
			t.Fatalf("open(%q) failed: %v", p, err)
		}
		defer unix.Close(fd)
		if got := fileType(t, fd); got != unix.S_IFREG {
			t.Errorf("file type = %#o, want regular file", got)
		}
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
			t.Errorf("Lstat(%q) = %v, %v, want an empty regular file", p, fi, err)
		}
	})
	t.Run("existing file", func(t *testing.T) {
		if _, err := open(filepath.Join(dir, "file"), createFlags, 0644); err != unix.EEXIST {
			t.Errorf("open() = %v, want EEXIST", err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(data) != "data" {
			t.Errorf("file contents changed: %q, %v", data, err)
		}
	})
	t.Run("symlink in last component is not followed", func(t *testing.T) {
		if _, err := open(filepath.Join(dir, "dangling"), createFlags, 0644); err != unix.EEXIST {
			t.Errorf("open() = %v, want EEXIST", err)
		}
		mustNotExist(t, filepath.Join(dir, "target"))
		if _, err := open(filepath.Join(dir, "filelink"), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0); err != unix.ELOOP {
			t.Errorf("open() = %v, want ELOOP", err)
		}
	})
	t.Run("O_PATH opens symlink in last component", func(t *testing.T) {
		fd, err := open(filepath.Join(dir, "dirlink"), pathFlags, 0)
		if err != nil {
			t.Fatalf("open() failed: %v", err)
		}
		defer unix.Close(fd)
		if got := fileType(t, fd); got != unix.S_IFLNK {
			t.Errorf("file type = %#o, want symlink", got)
		}
	})
	t.Run("symlink in parent component", func(t *testing.T) {
		for _, flags := range []int{createFlags, pathFlags} {
			if _, err := open(filepath.Join(dir, "dirlink", "vialink"), flags, 0644); err != unix.ELOOP {
				t.Errorf("open(flags=%#x) = %v, want ELOOP", flags, err)
			}
		}
		mustNotExist(t, filepath.Join(realDir, "vialink"))
		mustNotExist(t, filepath.Join(dir, "target"))
		if _, err := open(filepath.Join(dir, "dangling", "new"), createFlags, 0644); err != unix.ELOOP {
			t.Errorf("open() through dangling symlink = %v, want ELOOP", err)
		}
		mustNotExist(t, filepath.Join(dir, "target"))
	})
	t.Run("magic link in parent component", func(t *testing.T) {
		dirFD, err := unix.Open(realDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(dirFD)
		p := fmt.Sprintf("/proc/self/fd/%d/magic", dirFD)
		if _, err := open(p, createFlags, 0644); err != unix.ELOOP {
			t.Errorf("open(%q) = %v, want ELOOP", p, err)
		}
		mustNotExist(t, filepath.Join(realDir, "magic"))
	})
	t.Run("regular file in parent component", func(t *testing.T) {
		if _, err := open(filepath.Join(dir, "file", "new"), createFlags, 0644); err != unix.ENOTDIR {
			t.Errorf("open() = %v, want ENOTDIR", err)
		}
	})
	t.Run("missing parent", func(t *testing.T) {
		if _, err := open(filepath.Join(dir, "missing", "new"), createFlags, 0644); err != unix.ENOENT {
			t.Errorf("open() = %v, want ENOENT", err)
		}
	})
	t.Run("root", func(t *testing.T) {
		fd, err := open("/", pathFlags, 0)
		if err != nil {
			t.Fatalf("open(/) failed: %v", err)
		}
		defer unix.Close(fd)
		if got := fileType(t, fd); got != unix.S_IFDIR {
			t.Errorf("file type = %#o, want directory", got)
		}
	})
}

func TestOpenNoSymlinksOpenat2(t *testing.T) {
	if !openat2Supported() {
		t.Skip("openat2(2) is not available")
	}
	checkOpenNoSymlinks(t, OpenNoSymlinks)
}

func TestOpenNoSymlinksWalk(t *testing.T) {
	checkOpenNoSymlinks(t, openNoSymlinksWalk)
}

func TestOpenNoSymlinksInvalidArguments(t *testing.T) {
	dir := realTempDir(t)
	for _, tc := range []struct {
		path  string
		flags int
	}{
		{path: "relative/new", flags: createFlags},
		{path: "", flags: createFlags},
		{path: dir + "/../new", flags: createFlags},
		{path: dir + "/./new", flags: createFlags},
		{path: dir + "//new", flags: createFlags},
		{path: dir + "/new/", flags: createFlags},
		{path: dir + "/new\x00", flags: createFlags},
		{path: dir + "/new", flags: createFlags &^ unix.O_NOFOLLOW},
		{path: dir, flags: unix.O_TMPFILE | unix.O_RDWR | unix.O_NOFOLLOW},
	} {
		if fd, err := OpenNoSymlinks(tc.path, tc.flags, 0644); err != unix.EINVAL {
			if err == nil {
				unix.Close(fd)
			}
			t.Errorf("OpenNoSymlinks(%q, %#x) = %v, want EINVAL", tc.path, tc.flags, err)
		}
	}
	mustNotExist(t, filepath.Join(dir, "new"))
}

// installOpenat2ENOSYSFilter installs a seccomp filter on all threads that
// fails openat2(2) with ENOSYS, as a container runtime's filter does for
// syscalls that its profile does not know.
func installOpenat2ENOSYSFilter() error {
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return fmt.Errorf("unsupported architecture %s", runtime.GOARCH)
	}
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4}, // seccomp_data.arch
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 3, K: arch},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}, // seccomp_data.nr
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 1, K: unix.SYS_OPENAT2},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("PR_SET_NO_NEW_PRIVS: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog))); errno != 0 {
		return fmt.Errorf("seccomp: %w", errno)
	}
	runtime.KeepAlive(filter)
	return nil
}

// TestOpenNoSymlinksENOSYS runs OpenNoSymlinks in a child process whose
// seccomp filter fails openat2(2) with ENOSYS, so it takes the fallback.
func TestOpenNoSymlinksENOSYS(t *testing.T) {
	if os.Getenv(enosysEnv) == "1" {
		if err := installOpenat2ENOSYSFilter(); err != nil {
			t.Skipf("cannot install seccomp filter: %v", err)
		}
		if _, err := unix.Openat2(unix.AT_FDCWD, "/", &unix.OpenHow{Flags: unix.O_PATH}); err != unix.ENOSYS {
			t.Fatalf("openat2() = %v under the filter, want ENOSYS", err)
		}
		checkOpenNoSymlinks(t, OpenNoSymlinks)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenNoSymlinksENOSYS$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), enosysEnv+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("child output:\n%s", out)
	if err != nil {
		t.Fatalf("child failed: %v", err)
	}
	if want := "--- SKIP: TestOpenNoSymlinksENOSYS"; containsLine(string(out), want) {
		t.Skip("child could not install the seccomp filter")
	}
	if !containsLine(string(out), "--- PASS: TestOpenNoSymlinksENOSYS") {
		t.Fatalf("child did not run the test")
	}
}

func containsLine(out, prefix string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}
