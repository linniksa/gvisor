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
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/devutil"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/lisafs"
	"gvisor.dev/gvisor/pkg/unet"
)

type testDeviceGofer struct {
	direct bool
}

func (g testDeviceGofer) SupportedMessages() []lisafs.MID {
	return []lisafs.MID{lisafs.Mount, lisafs.Walk, lisafs.OpenAt, lisafs.Close}
}

func (g testDeviceGofer) MaxMessageSize() uint32 { return lisafs.MaxMessageSize() }

func (g testDeviceGofer) Mount(c *lisafs.Connection, node *lisafs.Node) (*lisafs.ControlFD, lisafs.Statx, int, error) {
	file, stat, err := statTestGoferPath(node.FilePath())
	if err != nil {
		return nil, lisafs.Statx{}, -1, err
	}
	donated := -1
	if g.direct {
		donated, err = unix.Dup(file)
	}
	unix.Close(file)
	if err != nil {
		return nil, lisafs.Statx{}, -1, err
	}
	node.IncRef()
	return newTestGoferControl(c, node, stat), stat, donated, nil
}

func statTestGoferPath(path string) (int, lisafs.Statx, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, lisafs.Statx{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, lisafs.Statx{}, err
	}
	return fd, lisafs.Statx{Mask: linux.STATX_TYPE | linux.STATX_MODE, Mode: uint16(st.Mode)}, nil
}

// testGoferControl implements the control operations used by GoferClient.OpenAt.
type testGoferControl struct {
	lisafs.ControlFD
	lisafs.ControlFDImpl
}

func newTestGoferControl(c *lisafs.Connection, node *lisafs.Node, st lisafs.Statx) *lisafs.ControlFD {
	f := &testGoferControl{}
	f.ControlFD.Init(c, node, linux.FileMode(st.Mode), f)
	return &f.ControlFD
}

func (f *testGoferControl) FD() *lisafs.ControlFD { return &f.ControlFD }
func (*testGoferControl) Close()                  {}

func (f *testGoferControl) Walk(name string) (*lisafs.ControlFD, lisafs.Statx, error) {
	parent := f.Node()
	fd, st, err := statTestGoferPath(filepath.Join(parent.FilePath(), name))
	if err != nil {
		return nil, lisafs.Statx{}, err
	}
	unix.Close(fd)
	var node *lisafs.Node
	parent.WithChildrenMu(func() {
		node = parent.LookupChildLocked(name)
		if node == nil {
			node = &lisafs.Node{}
			node.InitLocked(name, parent)
		} else {
			node.IncRef()
		}
	})
	return newTestGoferControl(f.Conn(), node, st), st, nil
}

func (f *testGoferControl) Open(flags uint32) (*lisafs.OpenFD, int, error) {
	fd, err := unix.Open(f.Node().FilePath(), int(flags)|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, -1, err
	}
	of := &testGoferOpen{}
	of.OpenFD.Init(&f.ControlFD, flags, of)
	return &of.OpenFD, fd, nil
}

type testGoferOpen struct {
	lisafs.OpenFD
	lisafs.OpenFDImpl
}

func (*testGoferOpen) Close() {}

func TestHostOpenDeviceGofer(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "dri"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"kfd", "dri/renderD128"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name   string
		direct bool
	}{
		{"LISAFS", false},
		{"DirectFS", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := lisafs.NewServer()
			defer server.Destroy()
			sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			sock, err := unet.NewSocket(sockets[0])
			if err != nil {
				unix.Close(sockets[0])
				unix.Close(sockets[1])
				t.Fatal(err)
			}
			conn, err := server.CreateConnection(sock, dir, lisafs.ConnectionOpts{}, testDeviceGofer{direct: tc.direct})
			if err != nil {
				sock.Close()
				unix.Close(sockets[1])
				t.Fatal(err)
			}
			server.StartConnection(conn)
			ctx := context.Background()
			const containerName = "device-gofer-test"
			client, err := devutil.NewGoferClient(ctx, containerName, sockets[1])
			if err != nil {
				sock.Close()
				server.Wait()
				t.Fatal(err)
			}
			defer server.Wait()
			defer client.Close()
			if got := client.Direct(); got != tc.direct {
				t.Errorf("GoferClient.Direct() = %t, want %t", got, tc.direct)
			}
			ctx = context.WithValue(ctx, devutil.CtxDevGoferClient, client)
			host := osHostOps{}
			for _, path := range []string{"kfd", "dri/renderD128"} {
				fd, name, err := host.Open(ctx, path, true, unix.O_RDWR)
				if fd >= 0 {
					defer host.Close(fd)
				}
				if path == "kfd" && !tc.direct {
					if !linuxerr.Equals(linuxerr.EOPNOTSUPP, err) || fd != -1 {
						t.Errorf("Open(%q) = %d, %v, want EOPNOTSUPP", path, fd, err)
					}
					continue
				}
				if err != nil || fd < 0 || name != containerName {
					t.Fatalf("Open(%q) = %d, %q, %v", path, fd, name, err)
				}
				buf := make([]byte, len(path))
				if n, err := unix.Pread(int(fd), buf, 0); err != nil || n != len(buf) || string(buf) != path {
					t.Errorf("read %q: %q, %d bytes, %v", path, buf, n, err)
				}
			}
		})
	}
}
