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

package fs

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
	"gvisor.dev/gvisor/runsc/gofer/fs/filter"
)

const parentENOSYSEnv = "GOFER_FS_TEST_OPENAT2_ENOSYS_DIR"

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
	prog := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4}, // seccomp_data.arch
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 3, K: arch},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}, // seccomp_data.nr
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 1, K: unix.SYS_OPENAT2},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("PR_SET_NO_NEW_PRIVS: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&fprog))); errno != 0 {
		return fmt.Errorf("seccomp: %w", errno)
	}
	runtime.KeepAlive(prog)
	return nil
}

// runParentENOSYSChild runs in a child process. Under an inherited filter
// that fails openat2(2) with ENOSYS and the gofer's own seccomp filters, it
// opens parents as getParentFD does and creates a symlink like SymlinkAt.
// Any syscall that the gofer filters reject kills the child.
func runParentENOSYSChild(dir string) {
	fail := func(format string, args ...any) {
		fmt.Printf("CHILD FAIL: "+format+"\n", args...)
		os.Exit(1)
	}
	if err := installOpenat2ENOSYSFilter(); err != nil {
		fmt.Printf("CHILD SKIP: %v\n", err)
		os.Exit(0)
	}
	procSelfFD, err := unix.Open("/proc/self/fd", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		fail("opening /proc/self/fd: %v", err)
	}
	if err := filter.Install(filter.Options{HostFS: filter.HostFSReadWrite, ProcSelfFD: uint32(procSelfFD)}); err != nil {
		fail("installing gofer filters: %v", err)
	}
	if _, err := unix.Openat2(unix.AT_FDCWD, "/", &unix.OpenHow{Flags: unix.O_PATH}); err != unix.ENOSYS {
		fail("openat2() = %v under the filters, want ENOSYS", err)
	}

	parent, name, err := openParentNoSymlinks(filepath.Join(dir, "real", "link"))
	if err != nil {
		fail("openParentNoSymlinks(real/link) = %v", err)
	}
	if name != "link" {
		fail("name = %q, want link", name)
	}
	if err := unix.Symlinkat("target", parent, name); err != nil {
		fail("symlinkat: %v", err)
	}
	unix.Close(parent)

	// A symlink as the last component of the parent path is opened as the
	// link itself, like openat2(2) with O_PATH|O_NOFOLLOW, so no file can be
	// created through it.
	linkFD, _, err := openParentNoSymlinks(filepath.Join(dir, "dirlink", "escape"))
	if err != nil {
		fail("openParentNoSymlinks(dirlink/escape) = %v", err)
	}
	if err := unix.Symlinkat("target", linkFD, "escape"); err != unix.ENOTDIR {
		fail("symlinkat through dirlink = %v, want ENOTDIR", err)
	}
	unix.Close(linkFD)
	if _, _, err := openParentNoSymlinks(filepath.Join(dir, "dirlink", "sub", "escape")); err != unix.ELOOP {
		fail("openParentNoSymlinks(dirlink/sub/escape) = %v, want ELOOP", err)
	}
	fmt.Println("CHILD PASS")
	os.Exit(0)
}

// TestOpenParentNoSymlinksENOSYSUnderGoferFilters checks the getParentFD
// fallback for openat2(2) ENOSYS with the gofer's real seccomp filters.
func TestOpenParentNoSymlinksENOSYSUnderGoferFilters(t *testing.T) {
	if dir := os.Getenv(parentENOSYSEnv); dir != "" {
		runParentENOSYSChild(dir)
		return
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenParentNoSymlinksENOSYSUnderGoferFilters$", "-test.count=1")
	cmd.Env = append(os.Environ(), parentENOSYSEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	t.Logf("child output:\n%s", out)
	if strings.Contains(string(out), "CHILD SKIP") {
		t.Skip("child could not install the seccomp filter")
	}
	if err != nil || !strings.Contains(string(out), "CHILD PASS") {
		t.Fatalf("child failed: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "real", "link")); err != nil || target != "target" {
		t.Errorf("Readlink(real/link) = %q, %v, want target", target, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "real", "escape")); !os.IsNotExist(err) {
		t.Errorf("Lstat(real/escape) = %v, want ENOENT", err)
	}
}

func TestOpenParentNoSymlinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	parent, name, err := openParentNoSymlinks(filepath.Join(dir, "file"))
	if err != nil {
		t.Fatalf("openParentNoSymlinks() failed: %v", err)
	}
	defer unix.Close(parent)
	if name != "file" {
		t.Errorf("name = %q, want file", name)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(parent, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		t.Errorf("parent mode %#o, %v, want a directory", stat.Mode, err)
	}
	if _, _, err := openParentNoSymlinks(filepath.Join(dir, "dirlink", "sub", "file")); err != unix.ELOOP {
		t.Errorf("openParentNoSymlinks(dirlink/sub/file) = %v, want ELOOP", err)
	}
}
