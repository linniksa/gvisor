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

package specutils

import (
	"errors"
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

const mountPointENOSYSEnv = "SPECUTILS_TEST_OPENAT2_ENOSYS"

func checkCreateMountPointFile(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "target"), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(dir, "existing")
	if err := os.WriteFile(existing, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}

	t.Run("new mount point", func(t *testing.T) {
		dst := filepath.Join(realDir, "kfd")
		if err := CreateMountPointFile(dst); err != nil {
			t.Fatalf("CreateMountPointFile(%q) failed: %v", dst, err)
		}
		fi, err := os.Lstat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.Mode().IsRegular() || fi.Size() != 0 || fi.Mode().Perm()&^0644 != 0 {
			t.Errorf("mount point mode %v, size %d, want an empty regular file with mode <= 0644", fi.Mode(), fi.Size())
		}
	})
	t.Run("existing file", func(t *testing.T) {
		if err := CreateMountPointFile(existing); err != nil {
			t.Errorf("CreateMountPointFile(%q) = %v, want nil", existing, err)
		}
		if data, err := os.ReadFile(existing); err != nil || string(data) != "data" {
			t.Errorf("existing file changed: %q, %v", data, err)
		}
	})
	t.Run("existing directory", func(t *testing.T) {
		if err := CreateMountPointFile(realDir); err != nil {
			t.Errorf("CreateMountPointFile(%q) = %v, want nil", realDir, err)
		}
	})
	t.Run("symlink in last component", func(t *testing.T) {
		dst := filepath.Join(dir, "dangling")
		if err := CreateMountPointFile(dst); err != nil {
			t.Errorf("CreateMountPointFile(%q) = %v, want nil", dst, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "target")); !os.IsNotExist(err) {
			t.Errorf("symlink target was created: %v", err)
		}
		if fi, err := os.Lstat(dst); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("Lstat(%q) = %v, %v, want the symlink", dst, fi, err)
		}
	})
	t.Run("symlink in parent component", func(t *testing.T) {
		dst := filepath.Join(dir, "dirlink", "renderD128")
		if err := CreateMountPointFile(dst); !errors.Is(err, unix.ELOOP) {
			t.Errorf("CreateMountPointFile(%q) = %v, want ELOOP", dst, err)
		}
		if _, err := os.Lstat(filepath.Join(realDir, "renderD128")); !os.IsNotExist(err) {
			t.Errorf("mount point was created through the symlink: %v", err)
		}
	})
	t.Run("relative path", func(t *testing.T) {
		if err := CreateMountPointFile("relative/kfd"); !errors.Is(err, unix.EINVAL) {
			t.Errorf("CreateMountPointFile(relative) = %v, want EINVAL", err)
		}
	})
}

func TestCreateMountPointFileOpenat2(t *testing.T) {
	fd, err := unix.Openat2(unix.AT_FDCWD, "/", &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC})
	if err != nil {
		t.Skipf("openat2(2) is not available: %v", err)
	}
	unix.Close(fd)
	checkCreateMountPointFile(t)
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

// TestCreateMountPointFileENOSYS runs CreateMountPointFile in a child process
// whose seccomp filter fails openat2(2) with ENOSYS, like the filter that the
// gofer inherited from its container runtime on GTR9.
func TestCreateMountPointFileENOSYS(t *testing.T) {
	if os.Getenv(mountPointENOSYSEnv) == "1" {
		if err := installOpenat2ENOSYSFilter(); err != nil {
			t.Skipf("cannot install seccomp filter: %v", err)
		}
		if _, err := unix.Openat2(unix.AT_FDCWD, "/", &unix.OpenHow{Flags: unix.O_PATH}); err != unix.ENOSYS {
			t.Fatalf("openat2() = %v under the filter, want ENOSYS", err)
		}
		if status := SeccompStatus(); !strings.Contains(status, "Seccomp=2") {
			t.Errorf("SeccompStatus() = %q, want Seccomp=2", status)
		}
		checkCreateMountPointFile(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCreateMountPointFileENOSYS$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), mountPointENOSYSEnv+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("child output:\n%s", out)
	if err != nil {
		t.Fatalf("child failed: %v", err)
	}
	if strings.Contains(string(out), "--- SKIP: TestCreateMountPointFileENOSYS") {
		t.Skip("child could not install the seccomp filter")
	}
	if !strings.Contains(string(out), "--- PASS: TestCreateMountPointFileENOSYS") {
		t.Fatalf("child did not run the test")
	}
}
