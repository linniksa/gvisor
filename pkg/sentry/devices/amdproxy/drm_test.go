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
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	gerrors "gvisor.dev/gvisor/pkg/errors"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// drmCaps enables every unprivileged capability.
const drmCaps = amdconf.CapCompute | amdconf.CapUtility | amdconf.CapGraphics | amdconf.CapVideo

// mockClockStart is the initial mock CLOCK_MONOTONIC time.
const mockClockStart = int64(1000 * time.Second)

// withUserQ enables DRM user queues on every GPU.
func withUserQ(hs *amdconf.HostSettings) {
	for i := range hs.GPUs {
		hs.GPUs[i].HasUserQ = true
	}
}

// newDRMEnv returns a testEnv with the given capabilities (drmCaps if 0) and
// user queue support.
func newDRMEnv(t *testing.T, caps amdconf.DriverCaps, userq bool) *testEnv {
	t.Helper()
	if caps == 0 {
		caps = drmCaps
	}
	o := envOpts{caps: caps}
	if userq {
		o.settingsTransformer = withUserQ
	}
	e := newTestEnv(t, o)
	e.host.clock = mockClockStart
	return e
}

func drmOf(f *vfs.FileDescription) *drmRenderFD {
	return f.Impl().(*drmRenderFD)
}

// gem returns a copy of the state of GEM handle handle, if it exists.
func (fd *drmRenderFD) gem(handle uint32) (drmGEMObj, bool) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	obj, ok := fd.gemHandles[handle]
	if !ok {
		return drmGEMObj{}, false
	}
	return *obj, true
}

// counts returns the sizes of fd's ownership tables.
func (fd *drmRenderFD) counts() (gems, ctxs, boLists, syncobjs, userqs, tokens int) {
	fd.mmapMu.Lock()
	tokens = len(fd.mmapTokens)
	fd.mmapMu.Unlock()
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return len(fd.gemHandles), len(fd.ctxs), len(fd.boLists), len(fd.syncobjs), len(fd.userqs), tokens
}

func (fd *drmRenderFD) ownsSyncobj(handle uint32) bool {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	_, ok := fd.syncobjs[handle]
	return ok
}

// put copies m to newly allocated guest memory.
func (e *testEnv) put(m marshal.Marshallable) hostarch.Addr {
	e.t.Helper()
	addr := e.alloc(m.SizeBytes())
	if _, err := m.CopyOut(e.cc(), addr); err != nil {
		e.t.Fatalf("CopyOut: %v", err)
	}
	return addr
}

func (e *testEnv) putU64s(vals ...uint64) hostarch.Addr {
	addr := e.alloc(8 * len(vals))
	if _, err := primitive.CopyUint64SliceOut(e.cc(), addr, vals); err != nil {
		e.t.Fatalf("CopyUint64SliceOut: %v", err)
	}
	return addr
}

func (e *testEnv) getU64s(addr hostarch.Addr, n int) []uint64 {
	vals := make([]uint64, n)
	if _, err := primitive.CopyUint64SliceIn(e.cc(), addr, vals); err != nil {
		e.t.Fatalf("CopyUint64SliceIn: %v", err)
	}
	return vals
}

func (e *testEnv) getBytes(addr hostarch.Addr, n int) []byte {
	b := make([]byte, n)
	if _, err := e.cc().CopyInBytes(addr, b); err != nil {
		e.t.Fatalf("CopyInBytes: %v", err)
	}
	return b
}

// drmCmd returns DRM ioctl request nr with direction dir and size size.
func drmCmd(dir, nr, size uint32) uint32 {
	return linux.IOC(dir, amdgpu.DRM_IOCTL_BASE, nr, size)
}

func gemCreateArgs(size, domains, flags uint64) *amdgpu.UnionDRMAmdgpuGemCreate {
	var a amdgpu.UnionDRMAmdgpuGemCreate
	a.In().BOSize = size
	a.In().Alignment = uint64(hostarch.PageSize)
	a.In().Domains = domains
	a.In().DomainFlags = flags
	return &a
}

func (e *testEnv) gemCreate(f *vfs.FileDescription, size, domains, flags uint64) uint32 {
	e.t.Helper()
	a := gemCreateArgs(size, domains, flags)
	if err := e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, a); err != nil {
		e.t.Fatalf("GEM_CREATE(domains=%#x, flags=%#x): %v", domains, flags, err)
	}
	return a.Out().Handle
}

func (e *testEnv) gemMmap(f *vfs.FileDescription, handle uint32) (uint64, error) {
	var a amdgpu.UnionDRMAmdgpuGemMmap
	a.In().Handle = handle
	err := e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, &a)
	return a.Out().AddrPtr, err
}

func (e *testEnv) mustGemMmap(f *vfs.FileDescription, handle uint32) uint64 {
	e.t.Helper()
	off, err := e.gemMmap(f, handle)
	if err != nil {
		e.t.Fatalf("GEM_MMAP(%d): %v", handle, err)
	}
	return off
}

func (e *testEnv) gemClose(f *vfs.FileDescription, handle uint32) error {
	return e.ioctl(f, amdgpu.DRM_IOCTL_GEM_CLOSE, &amdgpu.DRMGEMClose{Handle: handle})
}

func (e *testEnv) ctxAlloc(f *vfs.FileDescription) uint32 {
	e.t.Helper()
	var a amdgpu.UnionDRMAmdgpuCtx
	a.In().Op = amdgpu.AMDGPU_CTX_OP_ALLOC_CTX
	if err := e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CTX, &a); err != nil {
		e.t.Fatalf("CTX ALLOC: %v", err)
	}
	return a.Out().Alloc().CtxID
}

func (e *testEnv) syncobjCreate(f *vfs.FileDescription, flags uint32) uint32 {
	e.t.Helper()
	a := amdgpu.DRMSyncobjCreate{Flags: flags}
	if err := e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_CREATE, &a); err != nil {
		e.t.Fatalf("SYNCOBJ_CREATE: %v", err)
	}
	return a.Handle
}

func (e *testEnv) boListCreate(f *vfs.FileDescription, handles ...uint32) uint32 {
	e.t.Helper()
	a := e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_CREATE, 0, handles...)
	if err := e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, a); err != nil {
		e.t.Fatalf("BO_LIST CREATE: %v", err)
	}
	return a.Out().ListHandle
}

func (e *testEnv) boListArgs(op, list uint32, handles ...uint32) *amdgpu.UnionDRMAmdgpuBoList {
	var a amdgpu.UnionDRMAmdgpuBoList
	in := a.In()
	in.Operation = op
	in.ListHandle = list
	in.BONumber = uint32(len(handles))
	in.BOInfoSize = 8
	if len(handles) != 0 {
		entries := make([]amdgpu.DRMAmdgpuBoListEntry, len(handles))
		for i, h := range handles {
			entries[i] = amdgpu.DRMAmdgpuBoListEntry{BOHandle: h, BOPriority: uint32(i)}
		}
		addr := e.alloc(8 * len(entries))
		amdgpu.CopyDRMAmdgpuBoListEntrySliceOut(e.cc(), addr, entries)
		in.BOInfoPtr = amdgpu.P64(addr)
	}
	return &a
}

// mmapRender mmaps [off, off+length) of render FD f and returns the
// translation of the whole range.
func (e *testEnv) mmapRender(f *vfs.FileDescription, off, length uint64) (memmap.Translation, error) {
	opts := &memmap.MMapOpts{Length: length, Offset: off, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
	if err := f.ConfigureMMap(e.ctx, opts); err != nil {
		return memmap.Translation{}, err
	}
	defer opts.MappingIdentity.DecRef(e.ctx)
	r := memmap.MappableRange{Start: off, End: off + length}
	ts, err := opts.Mappable.Translate(e.ctx, r, r, hostarch.Read)
	if err != nil {
		return memmap.Translation{}, err
	}
	if len(ts) != 1 || ts[0].Source != r || ts[0].Offset != off {
		e.t.Errorf("Translate(%#x+%#x): %+v", off, length, ts)
	}
	return ts[0], nil
}

// mmapType returns the memory type with which [off, off+length) of f is
// mapped.
func (e *testEnv) mmapType(f *vfs.FileDescription, off, length uint64) (hostarch.MemoryType, error) {
	ts, err := e.mmapRender(f, off, length)
	if err != nil {
		return 0, err
	}
	if ts.File.FD() != drmOf(f).memmapFile.FD() {
		e.t.Errorf("translation FD %d, want render host FD %d", ts.File.FD(), drmOf(f).memmapFile.FD())
	}
	return ts.File.MemoryType(), nil
}

func TestDRMOpen(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorB)
	fd := drmOf(f)
	if fd.gpu.GPUID != gpuB || fd.minor != minorB || !fd.Epollable() {
		t.Errorf("render FD: gpu %+v minor %d", fd.gpu, fd.minor)
	}
	for _, tc := range []struct {
		f    memmap.File
		want hostarch.MemoryType
	}{
		{&fd.memmapWB, hostarch.MemoryTypeWriteBack},
		{&fd.memmapWC, hostarch.MemoryTypeWriteCombine},
		{&fd.memmapUC, hostarch.MemoryTypeUncached},
		{fd.fileForMemType(hostarch.MemoryTypeWriteCombine), hostarch.MemoryTypeWriteCombine},
	} {
		if tc.f.MemoryType() != tc.want || tc.f.FD() != fd.memmapFile.FD() {
			t.Errorf("memmap view: type %v FD %d, want %v FD %d", tc.f.MemoryType(), tc.f.FD(), tc.want, fd.memmapFile.FD())
		}
	}
	// A render minor that is not exposed fails before reaching the host.
	before := e.log.count("open:")
	dev := &drmRenderDevice{amdp: e.amdp, minor: minorHidden}
	vd := e.vfsObj.NewAnonVirtualDentry("dev")
	defer vd.DecRef(e.ctx)
	if _, err := dev.Open(e.ctx, vd.Mount(), vd.Dentry(), vfs.OpenOptions{Flags: linux.O_RDWR}); !linuxerr.Equals(linuxerr.ENODEV, err) {
		t.Errorf("open hidden minor: %v", err)
	}
	if e.log.count("open:") != before {
		t.Errorf("open hidden minor reached the host")
	}
}

func TestDRMIoctlDecoding(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)

	var cap amdgpu.DRMGetCap
	e.expectDenied("non-DRM type", f, linux.IOWR('K', 0x0c, 16), &cap, linuxerr.ENOTTY)
	e.expectDenied("unknown DRM nr", f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0x30, 16), &cap, linuxerr.EINVAL)
	e.expectDenied("unknown amdgpu nr", f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, amdgpu.DRM_COMMAND_BASE+0x50, 16), &cap, linuxerr.EINVAL)
	e.expectDenied("GET_CAP wrong direction", f, drmCmd(linux.IOC_WRITE, 0x0c, 16), &cap, linuxerr.EINVAL)
	e.expectDenied("GET_CAP short", f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0x0c, 8), &cap, linuxerr.EINVAL)
	e.expectDenied("GET_CAP long", f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0x0c, 24), &amdgpu.DRMSyncobjHandle{}, linuxerr.EINVAL)

	var va amdgpu.DRMAmdgpuGemVA
	vaNR := uint32(amdgpu.DRM_COMMAND_BASE + amdgpu.DRM_AMDGPU_GEM_VA)
	for _, size := range []uint32{32, 39, 65, 72} {
		e.expectDenied(fmt.Sprintf("GEM_VA %d bytes", size), f, drmCmd(linux.IOC_WRITE, vaNR, size), &va, linuxerr.EINVAL)
	}
	opNR := uint32(amdgpu.DRM_COMMAND_BASE + amdgpu.DRM_AMDGPU_GEM_OP)
	for _, size := range []uint32{8, 15, 32} {
		e.expectDenied(fmt.Sprintf("GEM_OP %d bytes", size), f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, opNR, size), &amdgpu.DRMAmdgpuGemVA{}, linuxerr.EINVAL)
	}
	for _, tc := range []struct {
		nr, min, max uint32
	}{{0xC3, 32, 40}, {0xCA, 40, 48}, {0xC1, 16, 24}, {0xC2, 16, 24}} {
		e.expectDenied(fmt.Sprintf("nr %#x too small", tc.nr), f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, tc.nr, tc.min-8), &amdgpu.DRMSyncobjTimelineWait{}, linuxerr.EINVAL)
		e.expectDenied(fmt.Sprintf("nr %#x too large", tc.nr), f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, tc.nr, tc.max+8), &amdgpu.DRMAmdgpuGemVA{}, linuxerr.EINVAL)
		// Only the sizes of actual versions of the struct are accepted.
		e.expectDenied(fmt.Sprintf("nr %#x intermediate", tc.nr), f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, tc.nr, tc.min+4), &amdgpu.DRMSyncobjTimelineWait{}, linuxerr.EINVAL)
	}
	for _, size := range []uint32{44, 48, 56, 60} {
		e.expectDenied(fmt.Sprintf("GEM_VA %d bytes", size), f, drmCmd(linux.IOC_WRITE, vaNR, size), &va, linuxerr.EINVAL)
	}
	e.expectDenied("GEM_OP 20 bytes", f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, opNR, 20), &amdgpu.DRMAmdgpuGemVA{}, linuxerr.EINVAL)

	for _, tc := range []struct {
		name string
		cmd  uint32
		args marshal.Marshallable
		want *gerrors.Error
	}{
		{"GEM_FLINK", amdgpu.DRM_IOCTL_GEM_FLINK, &amdgpu.DRMGEMFlink{Handle: 1}, linuxerr.EPERM},
		{"GEM_OPEN", amdgpu.DRM_IOCTL_GEM_OPEN, &amdgpu.DRMGEMOpen{Name: 1}, linuxerr.EPERM},
		{"GET_MAGIC", amdgpu.DRM_IOCTL_GET_MAGIC, &amdgpu.DRMAuth{}, linuxerr.EACCES},
		{"AUTH_MAGIC", amdgpu.DRM_IOCTL_AUTH_MAGIC, &amdgpu.DRMAuth{}, linuxerr.EACCES},
		{"SET_MASTER", amdgpu.DRM_IOCTL_SET_MASTER, &amdgpu.DRMAuth{}, linuxerr.EACCES},
		{"DROP_MASTER", amdgpu.DRM_IOCTL_DROP_MASTER, &amdgpu.DRMAuth{}, linuxerr.EACCES},
		{"SET_VERSION", amdgpu.DRM_IOCTL_SET_VERSION, &amdgpu.DRMSetVersion{DRMDIMajor: 1, DRMDIMinor: 4}, linuxerr.EOPNOTSUPP},
		{"SET_CLIENT_CAP", amdgpu.DRM_IOCTL_SET_CLIENT_CAP, &amdgpu.DRMSetClientCap{Capability: amdgpu.DRM_CLIENT_CAP_ATOMIC, Value: 1}, linuxerr.EOPNOTSUPP},
		{"SYNCOBJ_EVENTFD", amdgpu.DRM_IOCTL_SYNCOBJ_EVENTFD, &amdgpu.DRMSyncobjEventfd{}, linuxerr.EOPNOTSUPP},
		{"AMDGPU_SCHED", amdgpu.DRM_IOCTL_AMDGPU_SCHED, &amdgpu.UnionDRMAmdgpuSched{}, linuxerr.EPERM},
		{"AMDGPU_PROC_OPTIONS", amdgpu.DRM_IOCTL_AMDGPU_PROC_OPTIONS, &amdgpu.DRMAmdgpuProcOptions{}, linuxerr.EOPNOTSUPP},
		{"AMDGPU_UALINK_HANDLE", amdgpu.DRM_IOCTL_AMDGPU_UALINK_HANDLE, &amdgpu.UnionDRMAmdgpuUalinkHandle{}, linuxerr.EOPNOTSUPP},
	} {
		e.expectDenied(tc.name, f, tc.cmd, tc.args, tc.want)
	}
}

func TestDRMVersion(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	name, desc := e.alloc(16), e.alloc(64)
	copy(e.mem.Bytes[name:name+16], bytes.Repeat([]byte{'x'}, 16))
	args := amdgpu.DRMVersion{NameLen: 4, Name: amdgpu.P64(name), DateLen: 32, DescLen: 8192, Desc: amdgpu.P64(desc)}
	expectErr(t, "VERSION", e.ioctl(f, amdgpu.DRM_IOCTL_VERSION, &args), nil)
	if args.VersionMajor != 3 || args.VersionMinor != 64 {
		t.Errorf("VERSION: %d.%d", args.VersionMajor, args.VersionMinor)
	}
	// Truncated, with the full length reported, as by drm_copy_field().
	if got := string(e.getBytes(name, 6)); got != "amdgxx" || args.NameLen != 6 {
		t.Errorf("VERSION name: %q, len %d", got, args.NameLen)
	}
	// A nil date buffer is never written, but its length is reported.
	if args.Date != 0 || args.DateLen != 8 {
		t.Errorf("VERSION date: %#x len %d", args.Date, args.DateLen)
	}
	if got := string(e.getBytes(desc, 7)); got != "AMD GPU" || args.DescLen != 7 {
		t.Errorf("VERSION desc: %q len %d", got, args.DescLen)
	}
	if args.Name != amdgpu.P64(name) || args.Desc != amdgpu.P64(desc) {
		t.Errorf("VERSION: guest pointers not restored: %+v", args)
	}

	// GET_UNIQUE only copies the string if it fits.
	buf := e.alloc(64)
	u := amdgpu.DRMUnique{UniqueLen: 64, Unique: amdgpu.P64(buf)}
	expectErr(t, "GET_UNIQUE", e.ioctl(f, amdgpu.DRM_IOCTL_GET_UNIQUE, &u), nil)
	if got := string(e.getBytes(buf, int(u.UniqueLen))); got != "pci:0000:c3:00.0" || u.Unique != amdgpu.P64(buf) {
		t.Errorf("GET_UNIQUE: %q, %+v", got, u)
	}
	small := e.alloc(16)
	u = amdgpu.DRMUnique{UniqueLen: 4, Unique: amdgpu.P64(small)}
	expectErr(t, "GET_UNIQUE short", e.ioctl(f, amdgpu.DRM_IOCTL_GET_UNIQUE, &u), nil)
	if u.UniqueLen != 16 || !bytes.Equal(e.getBytes(small, 16), make([]byte, 16)) {
		t.Errorf("GET_UNIQUE short: len %d, buffer %q", u.UniqueLen, e.getBytes(small, 16))
	}
}

func TestDRMGetCapAndClientName(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	for _, c := range []uint64{amdgpu.DRM_CAP_PRIME, amdgpu.DRM_CAP_SYNCOBJ, amdgpu.DRM_CAP_SYNCOBJ_TIMELINE, amdgpu.DRM_CAP_TIMESTAMP_MONOTONIC, amdgpu.DRM_CAP_ATOMIC_ASYNC_PAGE_FLIP} {
		args := amdgpu.DRMGetCap{Capability: c}
		expectErr(t, fmt.Sprintf("GET_CAP %#x", c), e.ioctl(f, amdgpu.DRM_IOCTL_GET_CAP, &args), nil)
		if args.Value != 1 {
			t.Errorf("GET_CAP %#x: %d", c, args.Value)
		}
	}
	e.expectDenied("GET_CAP unknown", f, amdgpu.DRM_IOCTL_GET_CAP, &amdgpu.DRMGetCap{Capability: 0x99}, linuxerr.EINVAL)

	d := e.host.drm(drmOf(f).hostFD)
	name := e.alloc(16)
	copy(e.mem.Bytes[name:], "radv-client!")
	args := amdgpu.DRMSetClientName{NameLen: 4, Name: amdgpu.P64(name)}
	expectErr(t, "SET_CLIENT_NAME", e.ioctl(f, amdgpu.DRM_IOCTL_SET_CLIENT_NAME, &args), nil)
	if d.clientName != "radv" || args.Name != amdgpu.P64(name) {
		t.Errorf("SET_CLIENT_NAME: host saw %q, guest %+v", d.clientName, args)
	}
	expectErr(t, "SET_CLIENT_NAME empty", e.ioctl(f, amdgpu.DRM_IOCTL_SET_CLIENT_NAME, &amdgpu.DRMSetClientName{}), nil)
	e.expectDenied("SET_CLIENT_NAME too long", f, amdgpu.DRM_IOCTL_SET_CLIENT_NAME, &amdgpu.DRMSetClientName{NameLen: amdgpu.DRM_CLIENT_NAME_MAX_LEN + 1, Name: amdgpu.P64(name)}, linuxerr.EINVAL)
	e.expectDenied("SET_CLIENT_NAME nil", f, amdgpu.DRM_IOCTL_SET_CLIENT_NAME, &amdgpu.DRMSetClientName{NameLen: 4}, linuxerr.EINVAL)
}

func TestDRMIoctlCopySemantics(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	h := e.gemCreate(f, uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)

	// _IOW requests are never copied out, even if the host writes to the
	// argument.
	va := amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, VAAddress: 0x400000, MapSize: uint64(hostarch.PageSize)}
	expectErr(t, "GEM_VA", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &va), nil)
	if va.Pad != 0 {
		t.Errorf("_IOW GEM_VA copied out: pad %#x", va.Pad)
	}

	// Like Linux's drm_ioctl(), _IOWR requests are copied out even if the
	// host fails: here, the host wrote first_signaled before timing out.
	// Guest pointers and inputs that amdproxy rewrote are restored.
	s := e.syncobjCreate(f, 0)
	handles := e.putU32s(s)
	wait := amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles), CountHandles: 1, FirstSignaled: 0x55}
	expectErr(t, "SYNCOBJ_WAIT poll", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_WAIT, &wait), linuxerr.ETIME)
	if wait.FirstSignaled != ^uint32(0) || wait.Handles != amdgpu.P64(handles) || wait.TimeoutNsec != 0 {
		t.Errorf("failed _IOWR not copied out faithfully: %+v", wait)
	}
	// Host errors are propagated, along with the (here unmodified) args.
	e.host.failNext[amdgpu.DRM_IOCTL_GET_CAP] = unix.EIO
	cap := amdgpu.DRMGetCap{Capability: amdgpu.DRM_CAP_PRIME, Value: 77}
	expectErr(t, "GET_CAP host failure", e.ioctl(f, amdgpu.DRM_IOCTL_GET_CAP, &cap), linuxerr.EIO)
	if cap.Value != 77 || cap.Capability != amdgpu.DRM_CAP_PRIME {
		t.Errorf("GET_CAP host failure: %+v", cap)
	}
	// A copyout fault takes precedence over success.
	e.failNextCopyOut = true
	expectErr(t, "GET_CAP copyout fault", e.ioctl(f, amdgpu.DRM_IOCTL_GET_CAP, &amdgpu.DRMGetCap{Capability: amdgpu.DRM_CAP_PRIME}), linuxerr.EFAULT)

	// Hosts that write outputs and then fail: the guest sees the outputs,
	// but never a staging address, a sentry-chosen deadline or a host FD.
	d := e.host.drm(drmOf(f).hostFD)
	isGuestPtr := func(p amdgpu.P64) bool { return p != 0 && uint64(p) < minGuestPtr }

	var idle amdgpu.UnionDRMAmdgpuGemWaitIdle
	idle.In().Handle = h
	idle.In().Timeout = ^uint64(0)
	e.host.failAfter[amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE] = unix.EIO
	expectErr(t, "GEM_WAIT_IDLE host failure", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, &idle), linuxerr.EIO)
	if idle.Out().Domain != amdgpu.AMDGPU_GEM_DOMAIN_GTT || idle.In().Timeout != ^uint64(0) {
		t.Errorf("GEM_WAIT_IDLE host failure: out %+v, timeout %#x", *idle.Out(), idle.In().Timeout)
	}

	ctx := e.ctxAlloc(f)
	fences := e.alloc(3 * 8 * 4)
	amdgpu.CopyDRMAmdgpuFenceSliceOut(e.cc(), fences, []amdgpu.DRMAmdgpuFence{{CtxID: ctx, SeqNo: 1}})
	var wf amdgpu.UnionDRMAmdgpuWaitFences
	*wf.In() = amdgpu.DRMAmdgpuWaitFencesIn{Fences: amdgpu.P64(fences), FenceCount: 1, TimeoutNS: ^uint64(0)}
	e.host.failAfter[amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES] = unix.EIO
	expectErr(t, "WAIT_FENCES host failure", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES, &wf), linuxerr.EIO)
	if wf.In().Fences != amdgpu.P64(fences) || wf.In().TimeoutNS != ^uint64(0) {
		t.Errorf("WAIT_FENCES host failure: %+v", *wf.In())
	}

	cs := e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0))
	guestChunks := cs.In().Chunks
	e.host.failAfter[amdgpu.DRM_IOCTL_AMDGPU_CS] = unix.EIO
	expectErr(t, "CS host failure", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, cs), linuxerr.EIO)
	if cs.Out().Handle != d.seq || cs.In().Chunks != guestChunks || !isGuestPtr(cs.In().Chunks) {
		t.Errorf("CS host failure: out.handle %d (want %d), chunks %#x (want %#x)", cs.Out().Handle, d.seq, cs.In().Chunks, guestChunks)
	}

	list := e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_CREATE, 0, h)
	guestInfo := list.In().BOInfoPtr
	e.host.failAfter[amdgpu.DRM_IOCTL_AMDGPU_BO_LIST] = unix.EIO
	expectErr(t, "BO_LIST host failure", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, list), linuxerr.EIO)
	if list.In().BOInfoPtr != guestInfo || list.Out().ListHandle == 0 {
		t.Errorf("BO_LIST host failure: %+v", *list.In())
	}
	if _, _, lists, _, _, _ := drmOf(f).counts(); lists != 0 {
		t.Errorf("BO_LIST host failure: %d lists tracked", lists)
	}

	fdsBefore := e.numFDs()
	exp := amdgpu.DRMPrimeHandle{Handle: h, FD: 1234}
	e.host.failAfter[amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD] = unix.EIO
	expectErr(t, "PRIME_HANDLE_TO_FD host failure", e.ioctl(f, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &exp), linuxerr.EIO)
	var f2h amdgpu.UnionDRMAmdgpuFenceToHandle
	*f2h.In() = amdgpu.DRMAmdgpuFenceToHandleIn{Fence: amdgpu.DRMAmdgpuFence{CtxID: ctx, SeqNo: 1}, What: amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD}
	guestF2H := *f2h.In()
	e.host.failAfter[amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE] = unix.EIO
	expectErr(t, "FENCE_TO_HANDLE host failure", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, &f2h), linuxerr.EIO)
	if exp.FD != 1234 || *f2h.In() != guestF2H || e.numFDs() != fdsBefore {
		t.Errorf("host FD reached the guest: PRIME FD %d, FENCE_TO_HANDLE %+v, %d -> %d guest FDs", exp.FD, *f2h.In(), fdsBefore, e.numFDs())
	}

	u := newDRMEnv(t, 0, true)
	_, uf := u.openRender(minorA)
	db := u.gemCreate(uf, uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL, 0)
	q := u.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, 0)
	guestMQD := q.In().MQD
	u.host.failAfter[amdgpu.DRM_IOCTL_AMDGPU_USERQ] = unix.EIO
	expectErr(t, "USERQ CREATE host failure", u.ioctl(uf, amdgpu.DRM_IOCTL_AMDGPU_USERQ, q), linuxerr.EIO)
	if q.In().MQD != guestMQD || q.Out().QueueID == 0 {
		t.Errorf("USERQ CREATE host failure: %+v", *q.In())
	}
	if _, _, _, _, userqs, _ := drmOf(uf).counts(); userqs != 0 {
		t.Errorf("USERQ CREATE host failure: %d queues tracked", userqs)
	}
}

func TestDRMVersionedSizes(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	d := e.host.drm(drmOf(f).hostFD)
	h := e.gemCreate(f, uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	s := e.syncobjCreate(f, amdgpu.DRM_SYNCOBJ_CREATE_SIGNALED)
	lastSize := func() uint32 {
		e.host.mu.Lock()
		defer e.host.mu.Unlock()
		return e.host.drmCalls[len(e.host.drmCalls)-1].size
	}

	// Older (shorter) versions of extended structs are zero-extended, and
	// the host always receives the canonical size, so that it never
	// truncates fields that amdproxy rewrites. Only the guest's size is
	// copied back.
	//
	// GEM_VA: 40-byte (pre-timeline) struct. The trailing guest fields are
	// ignored (and zero for the host).
	vaNR := uint32(amdgpu.DRM_COMMAND_BASE + amdgpu.DRM_AMDGPU_GEM_VA)
	va := amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, VAAddress: 0x500000, MapSize: 4096, VMTimelineSyncobjOut: 999, NumSyncobjHandles: 5000, InputFenceSyncobjHandles: 0xbad}
	expectErr(t, "GEM_VA 40", e.ioctl(f, drmCmd(linux.IOC_WRITE, vaNR, 40), &va), nil)
	if d.lastVASize != 64 || d.lastVA.VAAddress != 0x500000 || d.lastVA.VMTimelinePoint != 0 || d.lastVA.VMTimelineSyncobjOut != 0 || d.lastVA.NumSyncobjHandles != 0 || d.lastVA.InputFenceSyncobjHandles != 0 {
		t.Errorf("GEM_VA 40: host saw %d bytes, %+v", d.lastVASize, d.lastVA)
	}
	if va.VMTimelineSyncobjOut != 999 || va.InputFenceSyncobjHandles != 0xbad {
		t.Errorf("GEM_VA 40: guest memory modified: %+v", va)
	}
	// GEM_VA: 64-byte struct, whose staged input fence pointer reaches the
	// host in full.
	fences := e.putU32s(s)
	expectErr(t, "GEM_VA 64", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_UNMAP, VAAddress: 0x500000, MapSize: 4096, VMTimelineSyncobjOut: s, NumSyncobjHandles: 1, InputFenceSyncobjHandles: amdgpu.P64(fences)}), nil)
	if d.lastVASize != 64 || d.lastVA.VMTimelineSyncobjOut != s || uint64(d.lastVA.InputFenceSyncobjHandles) < minGuestPtr || fmt.Sprint(d.lastVAFences) != fmt.Sprint([]uint32{s}) {
		t.Errorf("GEM_VA 64: host saw %d bytes, %+v, fences %v", d.lastVASize, d.lastVA, d.lastVAFences)
	}

	// GEM_OP: 16-byte (pre-num_entries) struct; only 16 bytes are copied
	// back.
	opNR := uint32(amdgpu.DRM_COMMAND_BASE + amdgpu.DRM_AMDGPU_GEM_OP)
	ci := e.alloc(32)
	op := amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_GEM_CREATE_INFO, Value: uint64(ci), NumEntries: 0x77, Padding: 0x88}
	expectErr(t, "GEM_OP 16", e.ioctl(f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, opNR, 16), &op), nil)
	if lastSize() != 24 || op.NumEntries != 0x77 || op.Padding != 0x88 || op.Value != uint64(ci) {
		t.Errorf("GEM_OP 16: %+v (host size %d)", op, lastSize())
	}
	e.expectDenied("GEM_OP 16 GET_MAPPING_INFO", f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, opNR, 16), &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_MAPPING_INFO}, linuxerr.EINVAL)

	// SYNCOBJ_WAIT (32) and SYNCOBJ_TIMELINE_WAIT (40), without deadline_nsec.
	wait := amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(e.putU32s(s)), CountHandles: 1, FirstSignaled: 7, DeadlineNsec: 0x1234}
	expectErr(t, "SYNCOBJ_WAIT 32", e.ioctl(f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0xC3, 32), &wait), nil)
	if lastSize() != 40 || wait.FirstSignaled != 0 || wait.DeadlineNsec != 0x1234 {
		t.Errorf("SYNCOBJ_WAIT 32: %+v", wait)
	}
	tl := amdgpu.DRMSyncobjTimelineWait{Handles: amdgpu.P64(e.putU32s(s)), Points: amdgpu.P64(e.putU64s(0)), CountHandles: 1, DeadlineNsec: 0x4321}
	expectErr(t, "SYNCOBJ_TIMELINE_WAIT 40", e.ioctl(f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0xCA, 40), &tl), nil)
	if lastSize() != 48 || tl.DeadlineNsec != 0x4321 {
		t.Errorf("SYNCOBJ_TIMELINE_WAIT 40: %+v", tl)
	}

	// SYNCOBJ_HANDLE_TO_FD / FD_TO_HANDLE (16, without point).
	h2f := amdgpu.DRMSyncobjHandle{Handle: s, FD: -1, Point: 0x5555}
	expectErr(t, "HANDLE_TO_FD 16", e.ioctl(f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0xC1, 16), &h2f), nil)
	if lastSize() != 24 || h2f.Point != 0x5555 {
		t.Errorf("HANDLE_TO_FD 16: %+v", h2f)
	}
	if _, ok := e.fileAt(h2f.FD).Impl().(*syncobjFD); !ok {
		t.Errorf("HANDLE_TO_FD 16: %T", e.fileAt(h2f.FD).Impl())
	}
	f2h := amdgpu.DRMSyncobjHandle{FD: h2f.FD, Point: 0x6666}
	expectErr(t, "FD_TO_HANDLE 16", e.ioctl(f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0xC2, 16), &f2h), nil)
	if f2h.Handle == 0 || f2h.Point != 0x6666 || !drmOf(f).ownsSyncobj(f2h.Handle) {
		t.Errorf("FD_TO_HANDLE 16: %+v", f2h)
	}
	// Timeline points can not be passed in the old struct.
	e.expectDenied("HANDLE_TO_FD 16 timeline", f, drmCmd(linux.IOC_READ|linux.IOC_WRITE, 0xC1, 16), &amdgpu.DRMSyncobjHandle{Handle: s, Flags: amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE | amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_TIMELINE}, linuxerr.EINVAL)
}

func TestDRMGEMCreateMmapClose(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	ps := uint64(hostarch.PageSize)

	for _, tc := range []struct {
		name           string
		domains, flags uint64
		want           hostarch.MemoryType
	}{
		{"GTT", amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0, hostarch.MemoryTypeWriteBack},
		{"VRAM", amdgpu.AMDGPU_GEM_DOMAIN_VRAM, amdgpu.AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED, hostarch.MemoryTypeWriteCombine},
		{"VRAM|GTT", amdgpu.AMDGPU_GEM_DOMAIN_VRAM | amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0, hostarch.MemoryTypeWriteCombine},
		{"GTT USWC", amdgpu.AMDGPU_GEM_DOMAIN_GTT, amdgpu.AMDGPU_GEM_CREATE_CPU_GTT_USWC, hostarch.MemoryTypeWriteCombine},
		{"GTT UNCACHED", amdgpu.AMDGPU_GEM_DOMAIN_GTT, amdgpu.AMDGPU_GEM_CREATE_UNCACHED | amdgpu.AMDGPU_GEM_CREATE_CPU_GTT_USWC, hostarch.MemoryTypeUncached},
		{"VRAM GFX12 DCC", amdgpu.AMDGPU_GEM_DOMAIN_VRAM, amdgpu.AMDGPU_GEM_CREATE_GFX12_DCC, hostarch.MemoryTypeWriteCombine},
	} {
		h := e.gemCreate(f, 3*ps-100, tc.domains, tc.flags)
		obj, ok := fd.gem(h)
		if !ok || obj.size != 3*ps-100 || obj.domains != tc.domains || obj.flags != tc.flags || obj.memType != tc.want {
			t.Errorf("%s: GEM object %+v", tc.name, obj)
		}
		off := e.mustGemMmap(f, h)
		if off != mockMmapOffset(h) {
			t.Errorf("%s: mmap offset %#x", tc.name, off)
		}
		mt, err := e.mmapType(f, off, 3*ps)
		if err != nil || mt != tc.want {
			t.Errorf("%s: mmap type %v, %v; want %v", tc.name, mt, err, tc.want)
		}
		if mt, err := e.mmapType(f, off+ps, ps); err != nil || mt != tc.want {
			t.Errorf("%s: subrange mmap type %v, %v", tc.name, mt, err)
		}
		if _, err := e.mmapRender(f, off, 4*ps); !linuxerr.Equals(linuxerr.EACCES, err) {
			t.Errorf("%s: mmap past end: %v", tc.name, err)
		}
	}
	_, err := e.mmapRender(f, mockMmapOffset(1), 0)
	expectErr(t, "zero-length mmap", err, linuxerr.EINVAL)

	for _, tc := range []struct {
		name           string
		size           uint64
		domains, flags uint64
		want           *gerrors.Error
	}{
		{"zero size", 0, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0, linuxerr.EINVAL},
		{"no domain", ps, 0, 0, linuxerr.EINVAL},
		{"NPA", ps, amdgpu.AMDGPU_GEM_DOMAIN_NPA, 0, linuxerr.EINVAL},
		{"unknown domain", ps, 1 << 20, 0, linuxerr.EINVAL},
		{"doorbell without user queues", ps, amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL, 0, linuxerr.EOPNOTSUPP},
		{"encrypted", ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, amdgpu.AMDGPU_GEM_CREATE_ENCRYPTED, linuxerr.EPERM},
		{"unknown flag", ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 1 << 30, linuxerr.EINVAL},
	} {
		e.expectDenied("GEM_CREATE "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(tc.size, tc.domains, tc.flags), tc.want)
	}
	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("GEM_CREATE without submit caps", uf, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0), linuxerr.EPERM)

	// GEM_CLOSE revokes mmap authorization.
	h := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	off := e.mustGemMmap(f, h)
	opts := &memmap.MMapOpts{Length: ps, Offset: off, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
	expectErr(t, "mmap before close", f.ConfigureMMap(e.ctx, opts), nil)
	var mmapNotFound amdgpu.UnionDRMAmdgpuGemMmap
	mmapNotFound.In().Handle = 999
	e.expectDenied("GEM_MMAP unowned", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, &mmapNotFound, linuxerr.ENOENT)

	e.host.failNext[amdgpu.DRM_IOCTL_GEM_CLOSE] = unix.EIO
	expectErr(t, "GEM_CLOSE host failure", e.gemClose(f, h), linuxerr.EIO)
	if _, ok := fd.gem(h); !ok {
		t.Errorf("handle dropped after failed GEM_CLOSE")
	}
	expectErr(t, "GEM_CLOSE", e.gemClose(f, h), nil)
	if _, ok := fd.gem(h); ok {
		t.Errorf("handle still tracked after GEM_CLOSE")
	}
	if _, err := e.mmapRender(f, off, ps); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("mmap after close: %v", err)
	}
	// An existing mapping can no longer be faulted in.
	r := memmap.MappableRange{Start: off, End: off + ps}
	var busErr *memmap.BusError
	if _, err := opts.Mappable.Translate(e.ctx, r, r, hostarch.Read); !errors.As(err, &busErr) {
		t.Errorf("Translate after close: %v", err)
	}
	opts.MappingIdentity.DecRef(e.ctx)
	e.expectDenied("GEM_CLOSE twice", f, amdgpu.DRM_IOCTL_GEM_CLOSE, &amdgpu.DRMGEMClose{Handle: h}, linuxerr.ENOENT)
}

func TestDRMRenderIsolation(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, a := e.openRender(minorA)
	_, b := e.openRender(minorA)
	_, other := e.openRender(minorB)
	ps := uint64(hostarch.PageSize)

	h := e.gemCreate(a, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	off := e.mustGemMmap(a, h)
	if _, err := e.mmapType(a, off, ps); err != nil {
		t.Errorf("mmap on owning FD: %v", err)
	}
	// Another open of the same render node, and another render node, can
	// not use a's mmap offsets or GEM handles.
	for name, f := range map[string]*vfs.FileDescription{"same minor": b, "other minor": other} {
		if _, err := e.mmapRender(f, off, ps); !linuxerr.Equals(linuxerr.EACCES, err) {
			t.Errorf("%s: mmap of other FD's BO: %v", name, err)
		}
		var mm amdgpu.UnionDRMAmdgpuGemMmap
		mm.In().Handle = h
		e.expectDenied(name+": GEM_MMAP of other FD's handle", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, &mm, linuxerr.ENOENT)
		e.expectDenied(name+": GEM_CLOSE of other FD's handle", f, amdgpu.DRM_IOCTL_GEM_CLOSE, &amdgpu.DRMGEMClose{Handle: h}, linuxerr.ENOENT)
		e.expectDenied(name+": PRIME export of other FD's handle", f, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &amdgpu.DRMPrimeHandle{Handle: h}, linuxerr.ENOENT)
	}
	// b's own (identically numbered) handle is independent.
	hb := e.gemCreate(b, 2*ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	if hb != h {
		t.Logf("note: handles differ (%d, %d)", h, hb)
	}
	offB := e.mustGemMmap(b, hb)
	if mt, err := e.mmapType(b, offB, 2*ps); err != nil || mt != hostarch.MemoryTypeWriteBack {
		t.Errorf("b mmap: %v, %v", mt, err)
	}
	if mt, err := e.mmapType(a, off, ps); err != nil || mt != hostarch.MemoryTypeWriteCombine {
		t.Errorf("a mmap after b's GEM_MMAP: %v, %v", mt, err)
	}
	if _, err := e.mmapRender(a, off, 2*ps); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("a mapping b's larger range: %v", err)
	}

	// Non-render amdproxy files can not be mmapped through render tokens
	// (and KFD tokens on another minor are not honored).
	_, kfd := e.openKFD()
	bound := e.acquireVM(kfd, gpuB, minorB)
	kbo := e.mustAllocBO(kfd, gpuB, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, ps, 0)
	if _, err := e.mmapRender(a, kbo.MmapOffset, ps); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("KFD token of renderD129 on renderD128: %v", err)
	}
	if mt, err := e.mmapType(bound, kbo.MmapOffset, ps); err != nil || mt != hostarch.MemoryTypeWriteBack {
		t.Errorf("KFD token on bound renderD129: %v, %v", mt, err)
	}
	// KFD tokens are scoped to the render node file bound by ACQUIRE_VM.
	if _, err := e.mmapRender(other, kbo.MmapOffset, ps); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("KFD token on separately opened renderD129: %v", err)
	}
}

func TestDRMGEMUserptr(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	ps := uint64(hostarch.PageSize)
	guestAddr := uint64(e.guest.base) + 2*ps
	e.guest.page(2)[0] = 0x42

	args := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestAddr), Size: 2 * ps, Flags: amdgpu.AMDGPU_GEM_USERPTR_ANONONLY | amdgpu.AMDGPU_GEM_USERPTR_VALIDATE | amdgpu.AMDGPU_GEM_USERPTR_REGISTER}
	expectErr(t, "GEM_USERPTR", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &args), nil)
	if args.Addr != amdgpu.P64(guestAddr) {
		t.Errorf("GEM_USERPTR: sentry address leaked: %#x", args.Addr)
	}
	d := e.host.drm(fd.hostFD)
	g := d.gems[args.Handle]
	if g == nil || g.userptr == guestAddr || g.userptrByte != 0x42 || g.userptrSize != 2*ps {
		t.Fatalf("GEM_USERPTR: host object %+v", g)
	}
	// The host's write through the mirror reached the guest page.
	if b := e.guest.page(2)[1]; b != 0xa5 {
		t.Errorf("host write through mirror not visible to guest: %#x", b)
	}
	if !e.mops.lastPinAt.Write {
		t.Errorf("writable userptr not pinned for writing")
	}
	obj, ok := fd.gem(args.Handle)
	if !ok || !obj.userptr || obj.mirror == nil || obj.mirror.Released() || obj.memType != hostarch.MemoryTypeWriteBack {
		t.Fatalf("userptr not tracked: %+v", obj)
	}
	var mm amdgpu.UnionDRMAmdgpuGemMmap
	mm.In().Handle = args.Handle
	e.expectDenied("GEM_MMAP userptr", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, &mm, linuxerr.EPERM)
	e.expectDenied("PRIME export userptr", f, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &amdgpu.DRMPrimeHandle{Handle: args.Handle, Flags: amdgpu.DRM_CLOEXEC}, linuxerr.EPERM)

	ro := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(uint64(e.guest.base)), Size: ps, Flags: amdgpu.AMDGPU_GEM_USERPTR_READONLY}
	expectErr(t, "GEM_USERPTR read-only", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &ro), nil)
	if e.mops.lastPinAt.Write {
		t.Errorf("read-only userptr pinned for writing")
	}

	for _, tc := range []struct {
		name string
		args amdgpu.DRMAmdgpuGemUserptr
	}{
		{"nil", amdgpu.DRMAmdgpuGemUserptr{Size: ps}},
		{"unaligned address", amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestAddr + 8), Size: ps}},
		{"unaligned size", amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestAddr), Size: ps + 8}},
		{"zero size", amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestAddr)}},
		{"unknown flags", amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestAddr), Size: ps, Flags: 1 << 4}},
	} {
		a := tc.args
		e.expectDenied("GEM_USERPTR "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &a, linuxerr.EINVAL)
	}
	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("GEM_USERPTR without caps", uf, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestAddr), Size: ps}, linuxerr.EPERM)

	// A host failure releases the mirror and restores the guest address.
	_, _, pinnedBefore, _, _ := e.mops.stats()
	e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR] = unix.ENOMEM
	failed := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestAddr), Size: ps}
	expectErr(t, "GEM_USERPTR host failure", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &failed), linuxerr.ENOMEM)
	if _, _, pinned, _, _ := e.mops.stats(); pinned != pinnedBefore || failed.Addr != amdgpu.P64(guestAddr) {
		t.Errorf("GEM_USERPTR host failure: pinned %d -> %d, addr %#x", pinnedBefore, pinned, failed.Addr)
	}
}

func TestDRMGEMCloseUserptr(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)

	// Idle: one non-blocking wait, then close, then unpin.
	h, mp := e.userptr(f, 0)
	e.log.reset()
	d.lastIdleTimeout = nil
	expectErr(t, "GEM_CLOSE idle userptr", e.gemClose(f, h), nil)
	if !mp.Released() || fmt.Sprint(d.lastIdleTimeout) != "[0]" {
		t.Errorf("idle userptr: released %v, waits %v", mp.Released(), d.lastIdleTimeout)
	}
	if wait, cl, unpin := e.log.index(fmt.Sprintf("drm:wait_idle:%d", h)), e.log.index(fmt.Sprintf("drm:gem_close:%d", h)), e.log.index("mirror:unpin"); wait < 0 || wait > cl || cl > unpin {
		t.Errorf("idle userptr close order: %v", e.log.snapshot())
	}

	t.Run("busy until idle", func(t *testing.T) {
		e := newDRMEnv(t, 0, false)
		_, f := e.openRender(minorA)
		d := e.host.drm(drmOf(f).hostFD)
		h, mp := e.userptr(f, 0)
		start := e.host.clock
		d.gems[h].busyUntil = start + int64(250*time.Millisecond)
		expectErr(t, "GEM_CLOSE busy userptr", e.gemClose(f, h), nil)
		want := []uint64{0, uint64(start + waitSliceNS), uint64(start + 2*waitSliceNS), uint64(start + 3*waitSliceNS)}
		if !mp.Released() || e.mockGEMOpen(d, h) || !slices.Equal(d.lastIdleTimeout, want) {
			t.Errorf("busy userptr: released %v, host handle open %v, waits %v, want %v", mp.Released(), e.mockGEMOpen(d, h), d.lastIdleTimeout, want)
		}
	})

	for _, tc := range []struct {
		name      string
		interrupt bool
		elapsed   time.Duration
	}{
		{"budget exhausted", false, drmUserptrWaitBudget},
		{"guest interrupted", true, time.Duration(waitSliceNS)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDRMEnv(t, 0, false)
			guestFD, f := e.openRender(minorA)
			d := e.host.drm(drmOf(f).hostFD)
			h, mp := e.userptr(f, 0)
			start := e.host.clock
			d.gems[h].busyUntil = start + int64(2*drmUserptrWaitBudget)
			if tc.interrupt {
				e.onInterruptCheck = func() {
					e.mu.Lock()
					e.interrupted = e.host.MonotonicNowNS() > start
					e.mu.Unlock()
				}
			}
			expectErr(t, "GEM_CLOSE busy userptr", e.gemClose(f, h), nil)
			want := []uint64{0}
			for elapsed := int64(waitSliceNS); elapsed <= int64(tc.elapsed); elapsed += waitSliceNS {
				want = append(want, uint64(start+elapsed))
			}
			if elapsed := time.Duration(e.host.MonotonicNowNS() - start); elapsed != tc.elapsed {
				t.Errorf("elapsed %v, want %v", elapsed, tc.elapsed)
			}
			if mp.Released() || !e.mockGEMOpen(d, h) || !slices.Equal(d.lastIdleTimeout, want) {
				t.Errorf("busy userptr: released %v, host handle open %v, waits %v, want %v", mp.Released(), e.mockGEMOpen(d, h), d.lastIdleTimeout, want)
			}
			e.checkDeferredUserptr(f, h, mp)
			e.expectDenied("GEM_CLOSE detached", f, amdgpu.DRM_IOCTL_GEM_CLOSE, &amdgpu.DRMGEMClose{Handle: h}, linuxerr.ENOENT)
			e.expectDenied("GEM_VA detached", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, MapSize: uint64(hostarch.PageSize)}, linuxerr.ENOENT)
			e.host.clock = d.gems[h].busyUntil
			e.closeFD(guestFD)
			e.checkReapedUserptr(f, d, h, mp)

		})
	}

	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("initial poll EINTR interrupted=%t", interrupted), func(t *testing.T) {
			e := newDRMEnv(t, 0, false)
			guestFD, f := e.openRender(minorA)
			d := e.host.drm(drmOf(f).hostFD)
			h, mp := e.userptr(f, 0)
			e.interrupted = interrupted
			e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE] = unix.EINTR
			expectErr(t, "GEM_CLOSE", e.gemClose(f, h), nil)
			if interrupted {
				e.checkDeferredUserptr(f, h, mp)
				e.closeFD(guestFD)
			}
			e.checkReapedUserptr(f, d, h, mp)
		})
	}

	t.Run("user queue created during wait", func(t *testing.T) {
		e := newDRMEnv(t, 0, true)
		_, f := e.openRender(minorA)
		fd := drmOf(f)
		d := e.host.drm(fd.hostFD)
		h, mp := e.userptr(f, 0)
		var queue uint32
		d.waitIdleHook = func() {
			queue, _ = e.createUserq(f, amdgpu.AMDGPU_HW_IP_COMPUTE)
		}
		expectErr(t, "GEM_CLOSE", e.gemClose(f, h), nil)
		d.waitIdleHook = nil
		if _, ok := fd.detachedObj(h); !ok || !e.mockGEMOpen(d, h) || mp.Released() {
			t.Fatal("userptr was not retained while the new queue could access it")
		}
		expectErr(t, "USERQ FREE", e.freeUserq(f, queue), nil)
		e.checkReapedUserptr(f, d, h, mp)
	})

	// A hard idle wait error quarantines the pages after the host close.
	h, mp = e.userptr(f, 2)
	e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE] = unix.EIO
	expectErr(t, "GEM_CLOSE userptr wait failure", e.gemClose(f, h), nil)
	if mp.Released() {
		t.Errorf("userptr released after failed idle wait")
	}
	if _, ok := fd.gem(h); ok {
		t.Errorf("handle still tracked after GEM_CLOSE")
	}

	mp.Release(e.ctx)

	// A failed close keeps the handle and the pinned pages.
	h, mp = e.userptr(f, 3)
	e.host.failNext[amdgpu.DRM_IOCTL_GEM_CLOSE] = unix.EIO
	expectErr(t, "GEM_CLOSE userptr close failure", e.gemClose(f, h), linuxerr.EIO)
	if obj, ok := fd.gem(h); !ok || obj.closing || mp.Released() {
		t.Errorf("userptr after failed close: %+v, released %v", obj, mp.Released())
	}
	expectErr(t, "GEM_CLOSE userptr retry", e.gemClose(f, h), nil)
	if !mp.Released() {
		t.Errorf("userptr not released after retried close")
	}

	// With user queues, release is deferred until the last queue is freed.
	u := newDRMEnv(t, 0, true)
	_, uf := u.openRender(minorA)
	q, _ := u.createUserq(uf, amdgpu.AMDGPU_HW_IP_COMPUTE)
	h, mp = u.userptr(uf, 0)
	expectErr(t, "GEM_CLOSE userptr with user queues", u.gemClose(uf, h), nil)
	if mp.Released() {
		t.Errorf("userptr released while user queues exist")
	}
	// The host handle stays open (and the guest can not name it) until then.
	drmOf(uf).mu.Lock()
	detached := len(drmOf(uf).detachedHandles)
	drmOf(uf).mu.Unlock()
	if _, ok := drmOf(uf).gem(h); ok || detached != 1 || u.host.drm(drmOf(uf).hostFD).gems[h] == nil {
		t.Errorf("userptr closed with user queues: guest handle %v, %d detached, host handle %v", ok, detached, u.host.drm(drmOf(uf).hostFD).gems[h] != nil)
	}
	expectErr(t, "USERQ FREE", u.freeUserq(uf, q), nil)
	if !mp.Released() {
		t.Errorf("deferred userptr not released after the last user queue was freed")
	}
}

func TestDRMGEMChangeHandle(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	ps := uint64(hostarch.PageSize)
	h1 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	h2 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	off := e.mustGemMmap(f, h1)

	expectErr(t, "GEM_CHANGE_HANDLE", e.ioctl(f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: h1, NewHandle: 100}), nil)
	if obj, ok := fd.gem(100); !ok || obj.handle != 100 || obj.memType != hostarch.MemoryTypeWriteCombine {
		t.Errorf("moved handle: %+v", obj)
	}
	if _, ok := fd.gem(h1); ok {
		t.Errorf("old handle still tracked")
	}
	fd.mmapMu.Lock()
	tokHandle := fd.mmapTokens[off].handle
	fd.mmapMu.Unlock()
	if tokHandle != 100 {
		t.Errorf("mmap token handle %d", tokHandle)
	}
	// Closing the new handle revokes the token.
	expectErr(t, "GEM_CLOSE moved", e.gemClose(f, 100), nil)
	if _, err := e.mmapRender(f, off, ps); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("mmap after closing moved handle: %v", err)
	}
	expectErr(t, "GEM_CHANGE_HANDLE h2", e.ioctl(f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: h2, NewHandle: h2 + 1000}), nil)
	h3 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	e.expectDenied("collision with owned handle", f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: h3, NewHandle: h2 + 1000}, linuxerr.EEXIST)
	e.expectDenied("missing", f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: 999, NewHandle: 5000}, linuxerr.ENOENT)
	e.expectDenied("zero new handle", f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: h3}, linuxerr.EINVAL)
	e.expectDenied("same handle", f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: h3, NewHandle: h3}, nil)
}

func TestDRMPrime(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, a := e.openRender(minorA)
	_, b := e.openRender(minorA)
	fa, fb := drmOf(a), drmOf(b)
	ps := uint64(hostarch.PageSize)
	gtt := e.gemCreate(a, 2*ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	vram := e.gemCreate(a, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)

	// Export with DRM_CLOEXEC.
	exp := amdgpu.DRMPrimeHandle{Handle: gtt, Flags: amdgpu.DRM_CLOEXEC | amdgpu.DRM_RDWR, FD: -1}
	expectErr(t, "PRIME_HANDLE_TO_FD", e.ioctl(a, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &exp), nil)
	dfd, ok := e.fileAt(exp.FD).Impl().(*dmabufFD)
	if !ok || dfd.size != 2*ps || dfd.memType != hostarch.MemoryTypeWriteBack || dfd.memmapFile.MemoryType() != hostarch.MemoryTypeWriteBack {
		t.Fatalf("PRIME_HANDLE_TO_FD: %T %+v", e.fileAt(exp.FD).Impl(), dfd)
	}
	if exp.Flags != amdgpu.DRM_CLOEXEC|amdgpu.DRM_RDWR || !e.isCloexec(exp.FD) || e.fileAt(exp.FD).StatusFlags()&linux.O_ACCMODE != linux.O_RDWR {
		t.Errorf("PRIME_HANDLE_TO_FD: flags %#x cloexec %v", exp.Flags, e.isCloexec(exp.FD))
	}
	// Without DRM_CLOEXEC, only the host FD is close-on-exec.
	exp2 := amdgpu.DRMPrimeHandle{Handle: vram}
	expectErr(t, "PRIME_HANDLE_TO_FD without CLOEXEC", e.ioctl(a, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &exp2), nil)
	if e.host.drm(fa.hostFD).lastPrimeFlags != amdgpu.DRM_CLOEXEC || exp2.Flags != 0 || e.isCloexec(exp2.FD) {
		t.Errorf("PRIME_HANDLE_TO_FD without CLOEXEC: host flags %#x, guest flags %#x, cloexec %v", e.host.drm(fa.hostFD).lastPrimeFlags, exp2.Flags, e.isCloexec(exp2.FD))
	}
	if vdfd := e.fileAt(exp2.FD).Impl().(*dmabufFD); vdfd.memType != hostarch.MemoryTypeWriteCombine || e.fileAt(exp2.FD).StatusFlags()&linux.O_ACCMODE != linux.O_RDONLY {
		t.Errorf("VRAM dma-buf: memType %v", vdfd.memType)
	}
	e.expectDenied("PRIME_HANDLE_TO_FD bad flags", a, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &amdgpu.DRMPrimeHandle{Handle: gtt, Flags: linux.O_NONBLOCK}, linuxerr.EINVAL)
	e.expectDenied("PRIME_HANDLE_TO_FD unowned", a, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &amdgpu.DRMPrimeHandle{Handle: 999}, linuxerr.ENOENT)
	e.host.failNext[amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD] = unix.ENOMEM
	failed := amdgpu.DRMPrimeHandle{Handle: gtt, FD: 1234}
	expectErr(t, "PRIME_HANDLE_TO_FD host failure", e.ioctl(a, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &failed), linuxerr.ENOMEM)
	if failed.FD != 1234 {
		t.Errorf("PRIME_HANDLE_TO_FD host failure wrote FD %d", failed.FD)
	}

	// Import into another FD.
	imp := amdgpu.DRMPrimeHandle{FD: exp.FD}
	expectErr(t, "PRIME_FD_TO_HANDLE", e.ioctl(b, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &imp), nil)
	if imp.FD != exp.FD || imp.Handle == 0 {
		t.Errorf("PRIME_FD_TO_HANDLE: %+v", imp)
	}
	if obj, ok := fb.gem(imp.Handle); !ok || obj.size != 2*ps || obj.memType != hostarch.MemoryTypeWriteBack {
		t.Errorf("imported object: %+v", obj)
	}
	off := e.mustGemMmap(b, imp.Handle)
	if mt, err := e.mmapType(b, off, 2*ps); err != nil || mt != hostarch.MemoryTypeWriteBack {
		t.Errorf("imported mmap: %v %v", mt, err)
	}

	// Re-importing a BO into the FD that owns it returns the existing
	// handle, whose state is preserved.
	before, _ := fa.gem(gtt)
	reimp := amdgpu.DRMPrimeHandle{FD: exp.FD}
	expectErr(t, "PRIME_FD_TO_HANDLE re-import", e.ioctl(a, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &reimp), nil)
	if after, _ := fa.gem(gtt); reimp.Handle != gtt || after != before {
		t.Errorf("re-import: handle %d, state %+v -> %+v", reimp.Handle, before, after)
	}

	// A dma-buf of unknown size is described by GET_GEM_CREATE_INFO.
	hostDB := e.host.newFile(&mockFile{kind: "dmabuf", gem: &mockGEM{size: 5 * ps, domains: amdgpu.AMDGPU_GEM_DOMAIN_VRAM, flags: amdgpu.AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED}})
	unknown, _, err := newDMABufFD(e.ctx, e, e.amdp, hostDB, linux.O_RDWR, 0, hostarch.MemoryTypeUncached, true)
	if err != nil {
		t.Fatalf("newDMABufFD: %v", err)
	}
	opsBefore := e.host.drmCallCount(linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_OP))
	imp3 := amdgpu.DRMPrimeHandle{FD: unknown}
	expectErr(t, "PRIME_FD_TO_HANDLE unknown size", e.ioctl(b, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &imp3), nil)
	if obj, ok := fb.gem(imp3.Handle); !ok || obj.size != 5*ps || obj.domains != amdgpu.AMDGPU_GEM_DOMAIN_VRAM || obj.memType != hostarch.MemoryTypeWriteCombine {
		t.Errorf("unknown-size import: %+v", obj)
	}
	if e.host.drmCallCount(linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_OP)) != opsBefore+1 {
		t.Errorf("GET_GEM_CREATE_INFO not issued")
	}

	dummy := e.installDummyFD()
	sync, _, err := newSyncFileFD(e.ctx, e, e.amdp, e.host.newFile(&mockFile{kind: "sync"}))
	if err != nil {
		t.Fatalf("newSyncFileFD: %v", err)
	}
	other := newDRMEnv(t, 0, false)
	otherDB, _, err := newDMABufFD(other.ctx, other, other.amdp, other.host.newFile(&mockFile{kind: "dmabuf", gem: &mockGEM{size: ps}}), linux.O_RDWR, ps, hostarch.MemoryTypeWriteBack, true)
	if err != nil {
		t.Fatalf("newDMABufFD: %v", err)
	}
	foreign := e.install(other.fileAt(otherDB))
	for _, tc := range []struct {
		name string
		fd   int32
		want *gerrors.Error
	}{
		{"bad FD", 999, linuxerr.EBADF},
		{"non-proxy FD", dummy, linuxerr.EINVAL},
		{"sync_file", sync, linuxerr.EINVAL},
		{"other amdproxy's dma-buf", foreign, linuxerr.EINVAL},
	} {
		e.expectDenied("PRIME_FD_TO_HANDLE "+tc.name, b, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &amdgpu.DRMPrimeHandle{FD: tc.fd}, tc.want)
	}
	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("PRIME_FD_TO_HANDLE without caps", uf, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &amdgpu.DRMPrimeHandle{FD: 3}, linuxerr.EPERM)
}

func TestDRMSyncobj(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, a := e.openRender(minorA)
	_, b := e.openRender(minorA)
	fa := drmOf(a)
	d := e.host.drm(fa.hostFD)

	s1 := e.syncobjCreate(a, 0)
	s2 := e.syncobjCreate(a, amdgpu.DRM_SYNCOBJ_CREATE_SIGNALED)
	if !fa.ownsSyncobj(s1) || !fa.ownsSyncobj(s2) || !d.syncobjs[s2].signaled || d.syncobjs[s1].signaled {
		t.Errorf("SYNCOBJ_CREATE: %d %d", s1, s2)
	}
	e.expectDenied("SYNCOBJ_CREATE bad flags", a, amdgpu.DRM_IOCTL_SYNCOBJ_CREATE, &amdgpu.DRMSyncobjCreate{Flags: 2}, linuxerr.EINVAL)

	// SIGNAL / RESET.
	handles := e.putU32s(s1, s2)
	sig := amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(handles), CountHandles: 2}
	expectErr(t, "SYNCOBJ_SIGNAL", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL, &sig), nil)
	if !d.syncobjs[s1].signaled || sig.Handles != amdgpu.P64(handles) {
		t.Errorf("SYNCOBJ_SIGNAL: %+v", sig)
	}
	expectErr(t, "SYNCOBJ_RESET", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_RESET, &amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(e.putU32s(s1)), CountHandles: 1}), nil)
	if d.syncobjs[s1].signaled {
		t.Errorf("SYNCOBJ_RESET did not reset")
	}
	for _, tc := range []struct {
		name string
		args amdgpu.DRMSyncobjArray
		want *gerrors.Error
	}{
		{"zero count", amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(handles)}, linuxerr.EINVAL},
		{"too many", amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(handles), CountHandles: maxSyncobjCount + 1}, linuxerr.EINVAL},
		{"pad", amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(handles), CountHandles: 1, Pad: 1}, linuxerr.EINVAL},
		{"unowned", amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(e.putU32s(s1, 999)), CountHandles: 2}, linuxerr.ENOENT},
	} {
		args := tc.args
		e.expectDenied("SYNCOBJ_SIGNAL "+tc.name, a, amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL, &args, tc.want)
	}

	// TIMELINE_SIGNAL / QUERY / TRANSFER.
	tl := amdgpu.DRMSyncobjTimelineArray{Handles: amdgpu.P64(e.putU32s(s1)), Points: amdgpu.P64(e.putU64s(42)), CountHandles: 1}
	expectErr(t, "TIMELINE_SIGNAL", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL, &tl), nil)
	e.expectDenied("TIMELINE_SIGNAL flags", a, amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL, &amdgpu.DRMSyncobjTimelineArray{Handles: tl.Handles, Points: tl.Points, CountHandles: 1, Flags: 1}, linuxerr.EINVAL)
	points := e.putU64s(0, 0)
	q := amdgpu.DRMSyncobjTimelineArray{Handles: amdgpu.P64(handles), Points: amdgpu.P64(points), CountHandles: 2, Flags: amdgpu.DRM_SYNCOBJ_QUERY_FLAGS_LAST_SUBMITTED}
	expectErr(t, "SYNCOBJ_QUERY", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_QUERY, &q), nil)
	if got := e.getU64s(points, 2); got[0] != 42 || got[1] != 0 || q.Points != amdgpu.P64(points) || q.Handles != amdgpu.P64(handles) {
		t.Errorf("SYNCOBJ_QUERY: %v %+v", got, q)
	}
	e.expectDenied("SYNCOBJ_QUERY bad flags", a, amdgpu.DRM_IOCTL_SYNCOBJ_QUERY, &amdgpu.DRMSyncobjTimelineArray{Handles: amdgpu.P64(handles), Points: amdgpu.P64(points), CountHandles: 2, Flags: 2}, linuxerr.EINVAL)
	expectErr(t, "SYNCOBJ_TRANSFER", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_TRANSFER, &amdgpu.DRMSyncobjTransfer{SrcHandle: s1, DstHandle: s2, SrcPoint: 42, DstPoint: 7}), nil)
	if d.syncobjs[s2].point != 7 {
		t.Errorf("SYNCOBJ_TRANSFER: dst point %d", d.syncobjs[s2].point)
	}
	e.expectDenied("SYNCOBJ_TRANSFER unowned", a, amdgpu.DRM_IOCTL_SYNCOBJ_TRANSFER, &amdgpu.DRMSyncobjTransfer{SrcHandle: s1, DstHandle: 999}, linuxerr.ENOENT)
	e.expectDenied("SYNCOBJ_TRANSFER flags", a, amdgpu.DRM_IOCTL_SYNCOBJ_TRANSFER, &amdgpu.DRMSyncobjTransfer{SrcHandle: s1, DstHandle: s2, Flags: amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_ALL}, linuxerr.EINVAL)

	// HANDLE_TO_FD as a syncobj FD, and FD_TO_HANDLE into another FD.
	h2f := amdgpu.DRMSyncobjHandle{Handle: s1, FD: -1}
	expectErr(t, "HANDLE_TO_FD", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, &h2f), nil)
	sf := e.fileAt(h2f.FD)
	sfd, ok := sf.Impl().(*syncobjFD)
	if !ok || sfd.amdp != e.amdp || e.host.file(sfd.hostFD).kind != "syncobj" || !e.isCloexec(h2f.FD) {
		t.Fatalf("HANDLE_TO_FD: %T", sf.Impl())
	}
	if sfd.Epollable() {
		t.Errorf("syncobj FD is epollable")
	}
	if err := sf.ConfigureMMap(e.ctx, &memmap.MMapOpts{Length: uint64(hostarch.PageSize)}); !linuxerr.Equals(linuxerr.ENODEV, err) {
		t.Errorf("syncobj FD mmap: %v", err)
	}
	if _, err := sf.Ioctl(e.ctx, e.mem, 0, arch.SyscallArguments{{}, {Value: uintptr(amdgpu.SYNC_IOC_FILE_INFO)}, {Value: 0x1000}}); !linuxerr.Equals(linuxerr.ENOTTY, err) {
		t.Errorf("syncobj FD ioctl: %v", err)
	}
	f2h := amdgpu.DRMSyncobjHandle{FD: h2f.FD}
	expectErr(t, "FD_TO_HANDLE", e.ioctl(b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &f2h), nil)
	if f2h.FD != h2f.FD || !drmOf(b).ownsSyncobj(f2h.Handle) {
		t.Errorf("FD_TO_HANDLE: %+v", f2h)
	}
	// The other FD's handle numbers are not usable by a.
	if f2h.Handle != s1 && f2h.Handle != s2 {
		e.expectDenied("SYNCOBJ_DESTROY of b's handle on a", a, amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, &amdgpu.DRMSyncobjDestroy{Handle: f2h.Handle}, linuxerr.ENOENT)
	}
	e.expectDenied("b signaling a's syncobj", b, amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL, &amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(e.putU32s(s2)), CountHandles: 1}, linuxerr.ENOENT)

	// EXPORT_SYNC_FILE, and IMPORT_SYNC_FILE into an existing syncobj.
	exp := amdgpu.DRMSyncobjHandle{Handle: s2, Flags: amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE | amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_TIMELINE, Point: 7}
	expectErr(t, "HANDLE_TO_FD sync_file", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, &exp), nil)
	if _, ok := e.fileAt(exp.FD).Impl().(*syncFileFD); !ok || !e.isCloexec(exp.FD) {
		t.Errorf("HANDLE_TO_FD sync_file: %T", e.fileAt(exp.FD).Impl())
	}
	sb := e.syncobjCreate(b, 0)
	imp := amdgpu.DRMSyncobjHandle{Handle: sb, FD: exp.FD, Flags: amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE}
	expectErr(t, "FD_TO_HANDLE sync_file", e.ioctl(b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &imp), nil)
	if imp.Handle != sb || imp.FD != exp.FD || !e.host.drm(drmOf(b).hostFD).syncobjs[sb].signaled {
		t.Errorf("FD_TO_HANDLE sync_file: %+v", imp)
	}
	e.expectDenied("IMPORT_SYNC_FILE into unowned syncobj", b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{Handle: 999, FD: exp.FD, Flags: amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE}, linuxerr.ENOENT)
	e.expectDenied("IMPORT_SYNC_FILE of syncobj FD", b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{Handle: sb, FD: h2f.FD, Flags: amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE}, linuxerr.EINVAL)
	e.expectDenied("FD_TO_HANDLE of sync_file without flag", b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{FD: exp.FD}, linuxerr.EINVAL)
	dummy := e.installDummyFD()
	e.expectDenied("FD_TO_HANDLE non-proxy FD", b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{FD: dummy}, linuxerr.EINVAL)
	e.expectDenied("FD_TO_HANDLE bad FD", b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{FD: 999}, linuxerr.EBADF)
	other := newDRMEnv(t, 0, false)
	otherSO, _, err := newSyncobjFD(other.ctx, other, other.amdp, other.host.newFile(&mockFile{kind: "syncobj", syncobj: &mockSyncobj{}}), true)
	if err != nil {
		t.Fatalf("newSyncobjFD: %v", err)
	}
	foreign := e.install(other.fileAt(otherSO))
	e.expectDenied("FD_TO_HANDLE other amdproxy's syncobj", b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{FD: foreign}, linuxerr.EINVAL)
	e.expectDenied("FD_TO_HANDLE timeline without import", b, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{FD: h2f.FD, Flags: amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_TIMELINE}, linuxerr.EINVAL)
	e.expectDenied("HANDLE_TO_FD timeline without export", a, amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, &amdgpu.DRMSyncobjHandle{Handle: s1, Flags: amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_TIMELINE}, linuxerr.EINVAL)
	e.expectDenied("HANDLE_TO_FD bad flags", a, amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, &amdgpu.DRMSyncobjHandle{Handle: s1, Flags: 4}, linuxerr.EINVAL)
	e.expectDenied("HANDLE_TO_FD unowned", b, amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, &amdgpu.DRMSyncobjHandle{Handle: 999}, linuxerr.ENOENT)

	// The syncobj FD keeps working after the exporting FD's handle is
	// destroyed; closing it closes the host FD.
	e.expectDenied("SYNCOBJ_DESTROY pad", a, amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, &amdgpu.DRMSyncobjDestroy{Handle: s1, Pad: 1}, linuxerr.EINVAL)
	expectErr(t, "SYNCOBJ_DESTROY", e.ioctl(a, amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, &amdgpu.DRMSyncobjDestroy{Handle: s1}), nil)
	if fa.ownsSyncobj(s1) {
		t.Errorf("destroyed syncobj still tracked")
	}
	e.expectDenied("SYNCOBJ_DESTROY twice", a, amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, &amdgpu.DRMSyncobjDestroy{Handle: s1}, linuxerr.ENOENT)
	e.log.reset()
	e.closeFD(h2f.FD)
	if e.log.count("close:syncobj") != 1 {
		t.Errorf("syncobj FD release: %v", e.log.snapshot())
	}

	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("SYNCOBJ_CREATE without caps", uf, amdgpu.DRM_IOCTL_SYNCOBJ_CREATE, &amdgpu.DRMSyncobjCreate{}, linuxerr.EPERM)
}

func TestDRMSyncobjWaitSlicing(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	d := e.host.drm(drmOf(f).hostFD)
	s := e.syncobjCreate(f, 0)
	handles := e.putU32s(s)
	slice := waitSliceNS

	// A wait that times out is split into slices ending at the guest's
	// deadline.
	start := e.host.MonotonicNowNS()
	deadline := start + 2*slice + slice/2
	d.lastWaitTimeout = nil
	wait := amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles), CountHandles: 1, TimeoutNsec: deadline}
	expectErr(t, "SYNCOBJ_WAIT timeout", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_WAIT, &wait), linuxerr.ETIME)
	if want := fmt.Sprint([]int64{start + slice, start + 2*slice, deadline}); fmt.Sprint(d.lastWaitTimeout) != want {
		t.Errorf("SYNCOBJ_WAIT slices: %v, want %v", d.lastWaitTimeout, want)
	}

	// A wait that succeeds within the deadline.
	d.syncobjs[s].signalAfterWaits = 2
	d.lastWaitTimeout = nil
	wait = amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles), CountHandles: 1, TimeoutNsec: math.MaxInt64, Flags: amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_ALL, FirstSignaled: 9}
	expectErr(t, "SYNCOBJ_WAIT infinite", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_WAIT, &wait), nil)
	if len(d.lastWaitTimeout) != 2 || wait.TimeoutNsec != math.MaxInt64 || wait.Handles != amdgpu.P64(handles) || wait.FirstSignaled != 0 {
		t.Errorf("SYNCOBJ_WAIT infinite: slices %v, args %+v", d.lastWaitTimeout, wait)
	}

	// Polls are forwarded unchanged.
	expectErr(t, "SYNCOBJ_RESET", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_RESET, &amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(handles), CountHandles: 1}), nil)
	d.lastWaitTimeout = nil
	expectErr(t, "SYNCOBJ_WAIT poll", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_WAIT, &amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles), CountHandles: 1}), linuxerr.ETIME)
	if fmt.Sprint(d.lastWaitTimeout) != "[0]" {
		t.Errorf("SYNCOBJ_WAIT poll: %v", d.lastWaitTimeout)
	}

	// Interrupts end long waits with ERESTARTSYS, without copying out.
	e.interrupted = true
	d.lastWaitTimeout = nil
	tw := amdgpu.DRMSyncobjTimelineWait{Handles: amdgpu.P64(handles), Points: amdgpu.P64(e.putU64s(5)), CountHandles: 1, TimeoutNsec: math.MaxInt64, FirstSignaled: 0x77}
	expectErr(t, "SYNCOBJ_TIMELINE_WAIT interrupted", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT, &tw), linuxerr.ERESTARTSYS)
	if len(d.lastWaitTimeout) != 1 || tw.FirstSignaled != 0x77 {
		t.Errorf("interrupted wait: slices %v, first_signaled %#x", d.lastWaitTimeout, tw.FirstSignaled)
	}
	e.interrupted = false

	// Timeline waits check points.
	expectErr(t, "TIMELINE_SIGNAL", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL, &amdgpu.DRMSyncobjTimelineArray{Handles: amdgpu.P64(handles), Points: amdgpu.P64(e.putU64s(5)), CountHandles: 1}), nil)
	tw = amdgpu.DRMSyncobjTimelineWait{Handles: amdgpu.P64(handles), Points: amdgpu.P64(e.putU64s(5)), CountHandles: 1, TimeoutNsec: e.host.MonotonicNowNS() + int64(time.Second)}
	expectErr(t, "SYNCOBJ_TIMELINE_WAIT", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT, &tw), nil)

	for _, tc := range []struct {
		name string
		args amdgpu.DRMSyncobjWait
		want *gerrors.Error
	}{
		{"bad flags", amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles), CountHandles: 1, Flags: 1 << 4}, linuxerr.EINVAL},
		{"pad", amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles), CountHandles: 1, Pad: 1}, linuxerr.EINVAL},
		{"no handles", amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles)}, linuxerr.EINVAL},
		{"too many handles", amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(handles), CountHandles: maxSyncobjCount + 1}, linuxerr.EINVAL},
		{"unowned", amdgpu.DRMSyncobjWait{Handles: amdgpu.P64(e.putU32s(999)), CountHandles: 1}, linuxerr.ENOENT},
	} {
		args := tc.args
		e.expectDenied("SYNCOBJ_WAIT "+tc.name, f, amdgpu.DRM_IOCTL_SYNCOBJ_WAIT, &args, tc.want)
	}
}

// info issues AMDGPU_INFO query with a returnSize-byte buffer pre-filled
// with fill, returning the buffer.
func (e *testEnv) amdgpuInfo(f *vfs.FileDescription, query uint32, returnSize int, fill byte, data ...uint32) ([]byte, error) {
	buf := e.alloc(max(returnSize, 1))
	copy(e.mem.Bytes[buf:int(buf)+returnSize], bytes.Repeat([]byte{fill}, returnSize))
	args := amdgpu.DRMAmdgpuInfo{ReturnPointer: amdgpu.P64(buf), ReturnSize: uint32(returnSize), Query: query}
	copy(args.Data[:], data)
	err := e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_INFO, &args)
	if args.ReturnPointer != amdgpu.P64(buf) {
		e.t.Errorf("AMDGPU_INFO %#x: return_pointer modified to %#x", query, args.ReturnPointer)
	}
	return e.getBytes(buf, returnSize), err
}

func TestDRMInfo(t *testing.T) {
	devSize := (&amdgpu.DRMAmdgpuInfoDevice{}).SizeBytes()
	hwSize := (&amdgpu.DRMAmdgpuInfoHWIP{}).SizeBytes()
	for _, userq := range []bool{false, true} {
		e := newDRMEnv(t, 0, userq)
		_, f := e.openRender(minorA)

		buf, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_DEV_INFO, devSize, 0xff)
		expectErr(t, "DEV_INFO", err, nil)
		var dev amdgpu.DRMAmdgpuInfoDevice
		dev.UnmarshalUnsafe(buf)
		wantMask := mockDevInfo.UserqIPMask
		if !userq {
			wantMask = 0
		}
		if dev.DeviceID != mockDevInfo.DeviceID || dev.UserqIPMask != wantMask {
			t.Errorf("userq=%v: DEV_INFO device %#x userq mask %#x, want %#x", userq, dev.DeviceID, dev.UserqIPMask, wantMask)
		}
		// A short buffer that ends inside userq_ip_mask.
		short := devInfoUserqIPMaskOffset + 2
		buf, err = e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_DEV_INFO, short, 0xff)
		expectErr(t, "DEV_INFO short", err, nil)
		if tail := buf[devInfoUserqIPMaskOffset:]; !userq && !bytes.Equal(tail, []byte{0, 0}) {
			t.Errorf("DEV_INFO short: userq mask bytes %x", tail)
		}

		buf, err = e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_HW_IP_INFO, hwSize, 0xff, amdgpu.AMDGPU_HW_IP_GFX)
		expectErr(t, "HW_IP_INFO", err, nil)
		var hw amdgpu.DRMAmdgpuInfoHWIP
		hw.UnmarshalUnsafe(buf)
		wantSlots := mockHWIPInfo.UserqNumSlots
		if !userq {
			wantSlots = 0
		}
		if hw.HWIPVersionMajor != 11 || hw.UserqNumSlots != wantSlots {
			t.Errorf("userq=%v: HW_IP_INFO %+v", userq, hw)
		}

		uq, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_UQ_FW_AREAS, 16, 0, amdgpu.AMDGPU_HW_IP_GFX)
		if !userq {
			expectErr(t, "UQ_FW_AREAS without user queues", err, linuxerr.EOPNOTSUPP)
		} else {
			expectErr(t, "UQ_FW_AREAS", err, nil)
			if hostarch.ByteOrder.Uint32(uq) != 0x1000 {
				t.Errorf("UQ_FW_AREAS: %x", uq)
			}
			_, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_UQ_FW_AREAS, 16, 0, amdgpu.AMDGPU_HW_IP_VCN_ENC)
			expectErr(t, "UQ_FW_AREAS VCN", err, linuxerr.EINVAL)
		}
	}

	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	// Bytes that the host does not write are preserved.
	buf, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_ACCEL_WORKING, 16, 0xee)
	expectErr(t, "ACCEL_WORKING", err, nil)
	if want := append([]byte{1, 0, 0, 0}, bytes.Repeat([]byte{0xee}, 12)...); !bytes.Equal(buf, want) {
		t.Errorf("ACCEL_WORKING: %x", buf)
	}
	for _, q := range []uint32{amdgpu.AMDGPU_INFO_MEMORY, amdgpu.AMDGPU_INFO_VRAM_GTT, amdgpu.AMDGPU_INFO_FW_VERSION, amdgpu.AMDGPU_INFO_HW_IP_COUNT, amdgpu.AMDGPU_INFO_TIMESTAMP, amdgpu.AMDGPU_INFO_GPUVM_FAULT, amdgpu.AMDGPU_INFO_MAX_IBS, amdgpu.AMDGPU_INFO_SENSOR} {
		_, err := e.amdgpuInfo(f, q, 8, 0)
		expectErr(t, fmt.Sprintf("query %#x", q), err, nil)
	}
	_, err = e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_VIDEO_CAPS, 8, 0, amdgpu.AMDGPU_INFO_VIDEO_CAPS_DECODE)
	expectErr(t, "VIDEO_CAPS", err, nil)
	expectErr(t, "zero-size query", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_INFO, &amdgpu.DRMAmdgpuInfo{Query: amdgpu.AMDGPU_INFO_ACCEL_WORKING}), nil)

	for _, tc := range []struct {
		name  string
		query uint32
		size  uint32
		data  uint32
		want  *gerrors.Error
	}{
		{"too large", amdgpu.AMDGPU_INFO_ACCEL_WORKING, maxInfoReturnSize + 1, 0, linuxerr.EINVAL},
		{"READ_MMR_REG", amdgpu.AMDGPU_INFO_READ_MMR_REG, 4, 0, linuxerr.EPERM},
		{"VBIOS", amdgpu.AMDGPU_INFO_VBIOS, 4, amdgpu.AMDGPU_INFO_VBIOS_SIZE, linuxerr.EPERM},
		{"CRTC_FROM_ID", amdgpu.AMDGPU_INFO_CRTC_FROM_ID, 4, 0, linuxerr.EOPNOTSUPP},
		{"VCE_CLOCK_TABLE", amdgpu.AMDGPU_INFO_VCE_CLOCK_TABLE, 4, 0, linuxerr.EOPNOTSUPP},
		{"unknown", 0x99, 4, 0, linuxerr.EINVAL},
		{"VIDEO_CAPS bad type", amdgpu.AMDGPU_INFO_VIDEO_CAPS, 4, 7, linuxerr.EINVAL},
	} {
		args := amdgpu.DRMAmdgpuInfo{ReturnPointer: 0x1000, ReturnSize: tc.size, Query: tc.query}
		args.Data[0] = tc.data
		e.expectDenied("AMDGPU_INFO "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_INFO, &args, tc.want)
	}
	compute := newDRMEnv(t, amdconf.CapCompute, false)
	_, cf := compute.openRender(minorA)
	cf.Impl().(*drmRenderFD).gpu.GBAddrConfig = 0x1234
	layout, err := compute.amdgpuInfo(cf, amdgpu.AMDGPU_INFO_READ_MMR_REG, 4, 0, 0x263e, 1, 0xffffffff, 0)
	expectErr(t, "GB_ADDR_CONFIG", err, nil)
	if !bytes.Equal(layout, []byte{0x34, 0x12, 0, 0}) {
		t.Fatalf("GB_ADDR_CONFIG: got %x", layout)
	}
	for _, data := range [][4]uint32{{0x263f, 1, 0xffffffff, 0}, {0x263e, 2, 0xffffffff, 0}, {0x263e, 1, 0, 0}, {0x263e, 1, 0xffffffff, 1}} {
		compute.expectDenied("other MMR read", cf, amdgpu.DRM_IOCTL_AMDGPU_INFO, &amdgpu.DRMAmdgpuInfo{ReturnSize: 4, Query: amdgpu.AMDGPU_INFO_READ_MMR_REG, Data: data}, linuxerr.EPERM)
	}
	compute.expectDenied("SENSOR without utility", cf, amdgpu.DRM_IOCTL_AMDGPU_INFO, &amdgpu.DRMAmdgpuInfo{ReturnPointer: 0x1000, ReturnSize: 4, Query: amdgpu.AMDGPU_INFO_SENSOR}, linuxerr.EPERM)
	compute.expectDenied("VIDEO_CAPS without video", cf, amdgpu.DRM_IOCTL_AMDGPU_INFO, &amdgpu.DRMAmdgpuInfo{ReturnPointer: 0x1000, ReturnSize: 4, Query: amdgpu.AMDGPU_INFO_VIDEO_CAPS}, linuxerr.EPERM)
	video := newDRMEnv(t, amdconf.CapVideo, true)
	_, vf := video.openRender(minorA)
	video.expectDenied("UQ_FW_AREAS without compute", vf, amdgpu.DRM_IOCTL_AMDGPU_INFO, &amdgpu.DRMAmdgpuInfo{ReturnPointer: 0x1000, ReturnSize: 4, Query: amdgpu.AMDGPU_INFO_UQ_FW_AREAS}, linuxerr.EPERM)
}

func TestDRMGEMVA(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	d := e.host.drm(drmOf(f).hostFD)
	ps := uint64(hostarch.PageSize)
	h := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	s := e.syncobjCreate(f, 0)
	fences := e.putU32s(s)

	va := amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, Flags: amdgpu.AMDGPU_VM_PAGE_READABLE | amdgpu.AMDGPU_VM_PAGE_WRITEABLE | amdgpu.AMDGPU_VM_MTYPE_UC, VAAddress: 0x800000, MapSize: ps, VMTimelineSyncobjOut: s, VMTimelinePoint: 3, NumSyncobjHandles: 1, InputFenceSyncobjHandles: amdgpu.P64(fences)}
	expectErr(t, "GEM_VA MAP", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &va), nil)
	if va.InputFenceSyncobjHandles != amdgpu.P64(fences) || fmt.Sprint(d.lastVAFences) != fmt.Sprint([]uint32{s}) || d.gems[h].vaMappings[0x800000] != ps {
		t.Errorf("GEM_VA MAP: guest %+v, host fences %v", va, d.lastVAFences)
	}
	expectErr(t, "GEM_VA CLEAR", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Operation: amdgpu.AMDGPU_VA_OP_CLEAR, VAAddress: 0x900000, MapSize: ps}), nil)
	expectErr(t, "GEM_VA PRT", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Operation: amdgpu.AMDGPU_VA_OP_MAP, Flags: amdgpu.AMDGPU_VM_PAGE_PRT, VAAddress: 0xa00000, MapSize: ps}), nil)

	for _, tc := range []struct {
		name string
		args amdgpu.DRMAmdgpuGemVA
		want *gerrors.Error
	}{
		{"bad op", amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: 9}, linuxerr.EINVAL},
		{"bad flags", amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, Flags: 1 << 12}, linuxerr.EINVAL},
		{"unowned BO", amdgpu.DRMAmdgpuGemVA{Handle: 999, Operation: amdgpu.AMDGPU_VA_OP_MAP, MapSize: ps}, linuxerr.ENOENT},
		{"overflow", amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, OffsetInBO: ^uint64(0), MapSize: ps}, linuxerr.EINVAL},
		{"unowned timeline syncobj", amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, MapSize: ps, VMTimelineSyncobjOut: 999}, linuxerr.ENOENT},
		{"unowned fence", amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, MapSize: ps, NumSyncobjHandles: 1, InputFenceSyncobjHandles: amdgpu.P64(e.putU32s(999))}, linuxerr.ENOENT},
		{"too many fences", amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, MapSize: ps, NumSyncobjHandles: maxSyncobjCount + 1, InputFenceSyncobjHandles: amdgpu.P64(fences)}, linuxerr.EINVAL},
	} {
		args := tc.args
		e.expectDenied("GEM_VA "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &args, tc.want)
	}
	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("GEM_VA without caps", uf, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Operation: amdgpu.AMDGPU_VA_OP_CLEAR}, linuxerr.EPERM)

	// GET_MAPPING_INFO, with the two-call count pattern.
	opArgs := amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_MAPPING_INFO}
	expectErr(t, "GET_MAPPING_INFO count", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &opArgs), nil)
	if opArgs.NumEntries != 1 || opArgs.Value != 0 {
		t.Errorf("GET_MAPPING_INFO count: %+v", opArgs)
	}
	entries := e.alloc(4 * 32)
	opArgs = amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_MAPPING_INFO, Value: uint64(entries), NumEntries: 4}
	expectErr(t, "GET_MAPPING_INFO", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &opArgs), nil)
	got := make([]amdgpu.DRMAmdgpuGemVMEntry, 2)
	amdgpu.CopyDRMAmdgpuGemVMEntrySliceIn(e.cc(), entries, got)
	if opArgs.NumEntries != 1 || opArgs.Value != uint64(entries) || got[0].Addr != 0x800000 || got[0].Size != ps || got[1] != (amdgpu.DRMAmdgpuGemVMEntry{}) {
		t.Errorf("GET_MAPPING_INFO: %+v, %+v", opArgs, got)
	}
	e.expectDenied("GET_MAPPING_INFO too many", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_MAPPING_INFO, Value: uint64(entries), NumEntries: maxGemVMEntries + 1}, linuxerr.EINVAL)
	e.expectDenied("GET_MAPPING_INFO nil", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_MAPPING_INFO, NumEntries: 1}, linuxerr.EFAULT)
}

func TestDRMGEMMetadataAndOp(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	ps := uint64(hostarch.PageSize)
	h := e.gemCreate(f, 2*ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, amdgpu.AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED)

	set := amdgpu.DRMAmdgpuGemMetadata{Handle: h, Op: amdgpu.AMDGPU_GEM_METADATA_OP_SET_METADATA}
	set.Data.TilingInfo = 0x1234
	set.Data.DataSizeBytes = 8
	set.Data.Data[1] = 0xabcd
	expectErr(t, "SET_METADATA", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, &set), nil)
	get := amdgpu.DRMAmdgpuGemMetadata{Handle: h, Op: amdgpu.AMDGPU_GEM_METADATA_OP_GET_METADATA}
	expectErr(t, "GET_METADATA", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, &get), nil)
	if get.Data.TilingInfo != 0x1234 || get.Data.Data[1] != 0xabcd {
		t.Errorf("GET_METADATA: %+v", get.Data)
	}
	bad := amdgpu.DRMAmdgpuGemMetadata{Handle: h, Op: amdgpu.AMDGPU_GEM_METADATA_OP_SET_METADATA}
	bad.Data.DataSizeBytes = 257
	e.expectDenied("SET_METADATA too large", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, &bad, linuxerr.EINVAL)
	e.expectDenied("METADATA bad op", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, &amdgpu.DRMAmdgpuGemMetadata{Handle: h, Op: 3}, linuxerr.EINVAL)
	e.expectDenied("METADATA unowned", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, &amdgpu.DRMAmdgpuGemMetadata{Handle: 999, Op: amdgpu.AMDGPU_GEM_METADATA_OP_GET_METADATA}, linuxerr.ENOENT)

	// GET_GEM_CREATE_INFO is copied to the guest's buffer.
	ciAddr := e.alloc(32)
	op := amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_GEM_CREATE_INFO, Value: uint64(ciAddr)}
	expectErr(t, "GET_GEM_CREATE_INFO", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &op), nil)
	var ci amdgpu.DRMAmdgpuGemCreateIn
	ci.CopyIn(e.cc(), ciAddr)
	if op.Value != uint64(ciAddr) || ci.BOSize != 2*ps || ci.Domains != amdgpu.AMDGPU_GEM_DOMAIN_VRAM {
		t.Errorf("GET_GEM_CREATE_INFO: %+v, %+v", op, ci)
	}
	e.expectDenied("GET_GEM_CREATE_INFO nil", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_GET_GEM_CREATE_INFO}, linuxerr.EFAULT)
	e.expectDenied("GEM_OP unowned", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: 999, Op: amdgpu.AMDGPU_GEM_OP_GET_GEM_CREATE_INFO, Value: uint64(ciAddr)}, linuxerr.ENOENT)
	e.expectDenied("GEM_OP bad op", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: 7}, linuxerr.EINVAL)

	// SET_PLACEMENT before any mmap updates the memory type with which the
	// object will be mapped.
	expectErr(t, "SET_PLACEMENT GTT", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT, Value: amdgpu.AMDGPU_GEM_DOMAIN_GTT}), nil)
	if obj, _ := fd.gem(h); obj.domains != amdgpu.AMDGPU_GEM_DOMAIN_GTT || obj.memType != hostarch.MemoryTypeWriteBack {
		t.Errorf("SET_PLACEMENT: %+v", obj)
	}
	off := e.mustGemMmap(f, h)
	if mt, _ := e.mmapType(f, off, 2*ps); mt != hostarch.MemoryTypeWriteBack {
		t.Errorf("GTT mmap after SET_PLACEMENT: %v", mt)
	}
	e.expectDenied("SET_PLACEMENT NPA", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT, Value: amdgpu.AMDGPU_GEM_DOMAIN_NPA}, linuxerr.EINVAL)
	e.expectDenied("SET_PLACEMENT doorbell", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT, Value: amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL}, linuxerr.EOPNOTSUPP)
	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("SET_PLACEMENT without caps", uf, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &amdgpu.DRMAmdgpuGemOp{Op: amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT, Value: amdgpu.AMDGPU_GEM_DOMAIN_GTT}, linuxerr.EPERM)
}

func TestDRMGEMListHandles(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	d := e.host.drm(drmOf(f).hostFD)
	ps := uint64(hostarch.PageSize)
	h1 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	// A host handle that the guest does not own (e.g. created by KFD).
	e.host.mu.Lock()
	hidden := d.addGEM(&mockGEM{size: 64 * ps, domains: amdgpu.AMDGPU_GEM_DOMAIN_VRAM})
	e.host.mu.Unlock()
	h2 := e.gemCreate(f, 2*ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)

	count := amdgpu.DRMAmdgpuGemListHandles{}
	expectErr(t, "LIST_HANDLES count", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, &count), nil)
	if count.NumEntries != 2 || count.Entries != 0 {
		t.Errorf("LIST_HANDLES count: %+v", count)
	}
	entrySize := (&amdgpu.DRMAmdgpuGemListHandlesEntry{}).SizeBytes()
	ptr := e.alloc(4 * entrySize)
	one := amdgpu.DRMAmdgpuGemListHandles{Entries: amdgpu.P64(ptr), NumEntries: 1}
	expectErr(t, "LIST_HANDLES too small", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, &one), nil)
	if one.NumEntries != 2 || !bytes.Equal(e.getBytes(ptr, entrySize), make([]byte, entrySize)) {
		t.Errorf("LIST_HANDLES too small: %+v", one)
	}
	all := amdgpu.DRMAmdgpuGemListHandles{Entries: amdgpu.P64(ptr), NumEntries: 4}
	expectErr(t, "LIST_HANDLES", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, &all), nil)
	entries := make([]amdgpu.DRMAmdgpuGemListHandlesEntry, 4)
	amdgpu.CopyDRMAmdgpuGemListHandlesEntrySliceIn(e.cc(), ptr, entries)
	if all.NumEntries != 2 || all.Entries != amdgpu.P64(ptr) || entries[0].GemHandle != h1 || entries[1].GemHandle != h2 || entries[1].Size != 2*ps || entries[2] != (amdgpu.DRMAmdgpuGemListHandlesEntry{}) {
		t.Errorf("LIST_HANDLES: %+v %+v", all, entries)
	}
	for _, e := range entries {
		if e.GemHandle == hidden && hidden != 0 {
			t.Errorf("LIST_HANDLES revealed unowned handle %d", hidden)
		}
	}
	e.expectDenied("LIST_HANDLES too many", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, &amdgpu.DRMAmdgpuGemListHandles{Entries: amdgpu.P64(ptr), NumEntries: maxGemListHandles + 1}, linuxerr.EINVAL)
}

func TestDRMCtx(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	id := e.ctxAlloc(f)
	ctxArgs := func(op uint32, ctxID uint32, flags uint32, prio int32) *amdgpu.UnionDRMAmdgpuCtx {
		var a amdgpu.UnionDRMAmdgpuCtx
		*a.In() = amdgpu.DRMAmdgpuCtxIn{Op: op, CtxID: ctxID, Flags: flags, Priority: prio}
		return &a
	}
	expectErr(t, "ALLOC low priority", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_ALLOC_CTX, 0, 0, amdgpu.AMDGPU_CTX_PRIORITY_LOW)), nil)
	expectErr(t, "ALLOC unset priority", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_ALLOC_CTX, 0, 0, amdgpu.AMDGPU_CTX_PRIORITY_UNSET)), nil)
	expectErr(t, "QUERY_STATE2", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_QUERY_STATE2, id, 0, 0)), nil)
	expectErr(t, "GET_STABLE_PSTATE", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_GET_STABLE_PSTATE, id, 0, 0)), nil)
	for _, tc := range []struct {
		name string
		args *amdgpu.UnionDRMAmdgpuCtx
		want *gerrors.Error
	}{
		{"high priority", ctxArgs(amdgpu.AMDGPU_CTX_OP_ALLOC_CTX, 0, 0, amdgpu.AMDGPU_CTX_PRIORITY_HIGH), linuxerr.EACCES},
		{"very high priority", ctxArgs(amdgpu.AMDGPU_CTX_OP_ALLOC_CTX, 0, 0, amdgpu.AMDGPU_CTX_PRIORITY_VERY_HIGH), linuxerr.EACCES},
		{"invalid priority", ctxArgs(amdgpu.AMDGPU_CTX_OP_ALLOC_CTX, 0, 0, amdgpu.AMDGPU_CTX_PRIORITY_UNSET-1), linuxerr.EINVAL},
		{"alloc flags", ctxArgs(amdgpu.AMDGPU_CTX_OP_ALLOC_CTX, 0, 1, 0), linuxerr.EINVAL},
		{"free unowned", ctxArgs(amdgpu.AMDGPU_CTX_OP_FREE_CTX, 999, 0, 0), linuxerr.EINVAL},
		{"query unowned", ctxArgs(amdgpu.AMDGPU_CTX_OP_QUERY_STATE, 999, 0, 0), linuxerr.EINVAL},
		{"set pstate without profiling", ctxArgs(amdgpu.AMDGPU_CTX_OP_SET_STABLE_PSTATE, id, amdgpu.AMDGPU_CTX_STABLE_PSTATE_PEAK, 0), linuxerr.EPERM},
		{"bad op", ctxArgs(9, id, 0, 0), linuxerr.EINVAL},
	} {
		e.expectDenied("CTX "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_CTX, tc.args, tc.want)
	}
	expectErr(t, "FREE_CTX", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_FREE_CTX, id, 0, 0)), nil)
	e.expectDenied("FREE_CTX twice", f, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_FREE_CTX, id, 0, 0), linuxerr.EINVAL)

	p := newDRMEnv(t, drmCaps|amdconf.CapProfiling, false)
	_, pf := p.openRender(minorA)
	pid := p.ctxAlloc(pf)
	expectErr(t, "SET_STABLE_PSTATE with profiling", p.ioctl(pf, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_SET_STABLE_PSTATE, pid, amdgpu.AMDGPU_CTX_STABLE_PSTATE_PEAK, 0)), nil)
	p.expectDenied("SET_STABLE_PSTATE invalid", pf, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_SET_STABLE_PSTATE, pid, 5, 0), linuxerr.EINVAL)
	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("ALLOC without caps", uf, amdgpu.DRM_IOCTL_AMDGPU_CTX, ctxArgs(amdgpu.AMDGPU_CTX_OP_ALLOC_CTX, 0, 0, 0), linuxerr.EPERM)
}

// mockListHandles returns the handles of the members of mock BO list list.
func mockListHandles(d *mockDRM, list uint32) []uint32 {
	var hs []uint32
	for _, g := range d.boLists[list] {
		for h, other := range d.gems {
			if other == g {
				hs = append(hs, h)
			}
		}
	}
	return hs
}

func TestDRMBOList(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	d := e.host.drm(drmOf(f).hostFD)
	ps := uint64(hostarch.PageSize)
	h1 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	h2 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)

	create := e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_CREATE, 0, h1, h2)
	guestPtr := create.In().BOInfoPtr
	expectErr(t, "BO_LIST CREATE", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, create), nil)
	list := create.Out().ListHandle
	if got := mockListHandles(d, list); fmt.Sprint(got) != fmt.Sprint([]uint32{h1, h2}) || create.In().BOInfoPtr != guestPtr {
		t.Errorf("BO_LIST CREATE: host %v, guest ptr %#x", got, create.In().BOInfoPtr)
	}
	members := func() []uint32 {
		fd := drmOf(f)
		fd.mu.Lock()
		defer fd.mu.Unlock()
		var hs []uint32
		if l := fd.boLists[list]; l != nil {
			for _, obj := range l.objs {
				hs = append(hs, obj.handle)
			}
		}
		return hs
	}
	if obj1, _ := drmOf(f).gem(h1); fmt.Sprint(members()) != fmt.Sprint([]uint32{h1, h2}) || obj1.listRefs != 1 {
		t.Errorf("BO_LIST CREATE: members %v, refs %d", members(), obj1.listRefs)
	}
	expectErr(t, "BO_LIST UPDATE", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_UPDATE, list, h2, h2)), nil)
	if got := mockListHandles(d, list); fmt.Sprint(got) != fmt.Sprint([]uint32{h2, h2}) {
		t.Errorf("BO_LIST UPDATE: %v", got)
	}
	// Members are tracked once each, and replaced members are dropped.
	obj1, _ := drmOf(f).gem(h1)
	obj2, _ := drmOf(f).gem(h2)
	if fmt.Sprint(members()) != fmt.Sprint([]uint32{h2}) || obj1.listRefs != 0 || obj2.listRefs != 1 {
		t.Errorf("BO_LIST UPDATE: members %v, refs %d, %d", members(), obj1.listRefs, obj2.listRefs)
	}
	badSize := e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_CREATE, 0, h1)
	badSize.In().BOInfoSize = 16
	tooMany := e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_CREATE, 0, h1)
	tooMany.In().BONumber = maxBOListEntries + 1
	var badOp amdgpu.UnionDRMAmdgpuBoList
	badOp.In().Operation = 7
	for _, tc := range []struct {
		name string
		args *amdgpu.UnionDRMAmdgpuBoList
		want *gerrors.Error
	}{
		{"unowned BO", e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_CREATE, 0, h1, 999), linuxerr.ENOENT},
		{"bad entry size", badSize, linuxerr.EINVAL},
		{"too many", tooMany, linuxerr.EINVAL},
		{"update unowned list", e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_UPDATE, 999, h1), linuxerr.ENOENT},
		{"destroy unowned list", e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, 999), linuxerr.ENOENT},
		{"bad op", &badOp, linuxerr.EINVAL},
	} {
		e.expectDenied("BO_LIST "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, tc.args, tc.want)
	}
	expectErr(t, "BO_LIST DESTROY", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list)), nil)
	if _, ok := d.boLists[list]; ok {
		t.Errorf("BO list not destroyed on host")
	}
	if obj2, _ := drmOf(f).gem(h2); obj2.listRefs != 0 {
		t.Errorf("BO_LIST DESTROY: refs %d", obj2.listRefs)
	}
	e.expectDenied("BO_LIST DESTROY twice", f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list), linuxerr.ENOENT)
}

// csChunk is a guest CS chunk under construction.
type csChunk struct {
	id   uint32
	data []byte
}

func chunkOf(id uint32, ms ...marshal.Marshallable) csChunk {
	var data []byte
	for _, m := range ms {
		buf := make([]byte, m.SizeBytes())
		m.MarshalUnsafe(buf)
		data = append(data, buf...)
	}
	return csChunk{id: id, data: data}
}

// csArgs lays out a three-level CS argument in guest memory.
func (e *testEnv) csArgs(ctxID, boList uint32, chunks ...csChunk) *amdgpu.UnionDRMAmdgpuCs {
	ptrs := make([]uint64, len(chunks))
	for i, c := range chunks {
		data := e.alloc(len(c.data))
		copy(e.mem.Bytes[data:], c.data)
		ch := amdgpu.DRMAmdgpuCsChunk{ChunkID: c.id, LengthDW: uint32(len(c.data) / 4), ChunkData: amdgpu.P64(data)}
		ptrs[i] = uint64(e.put(&ch))
	}
	var a amdgpu.UnionDRMAmdgpuCs
	*a.In() = amdgpu.DRMAmdgpuCsIn{CtxID: ctxID, BOListHandle: boList, NumChunks: uint32(len(chunks)), Chunks: amdgpu.P64(e.putU64s(ptrs...))}
	return &a
}

// boHandlesChunk returns an AMDGPU_CHUNK_ID_BO_HANDLES chunk.
func (e *testEnv) boHandlesChunk(handles ...uint32) csChunk {
	l := e.boListArgs(0, 0, handles...)
	return chunkOf(amdgpu.AMDGPU_CHUNK_ID_BO_HANDLES, l.In())
}

func ibChunk(ip, flags uint32) csChunk {
	return chunkOf(amdgpu.AMDGPU_CHUNK_ID_IB, &amdgpu.DRMAmdgpuCsChunkIB{Flags: flags, VAStart: 0x400000, IBBytes: 64, IPType: ip})
}

func TestDRMCS(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	d := e.host.drm(drmOf(f).hostFD)
	ps := uint64(hostarch.PageSize)
	ctx := e.ctxAlloc(f)
	ctx2 := e.ctxAlloc(f)
	vram := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	gtt := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	in, out := e.syncobjCreate(f, amdgpu.DRM_SYNCOBJ_CREATE_SIGNALED), e.syncobjCreate(f, 0)
	tl := e.syncobjCreate(f, 0)

	args := e.csArgs(ctx, 0,
		ibChunk(amdgpu.AMDGPU_HW_IP_GFX, amdgpu.AMDGPU_IB_FLAG_PREAMBLE),
		ibChunk(amdgpu.AMDGPU_HW_IP_COMPUTE, 0),
		e.boHandlesChunk(vram, gtt),
		chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_IN, &amdgpu.DRMAmdgpuCsChunkSem{Handle: in}),
		chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_OUT, &amdgpu.DRMAmdgpuCsChunkSem{Handle: out}),
		chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_WAIT, &amdgpu.DRMAmdgpuCsChunkSyncobj{Handle: tl, Point: 1}),
		chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL, &amdgpu.DRMAmdgpuCsChunkSyncobj{Handle: tl, Point: 2}),
		chunkOf(amdgpu.AMDGPU_CHUNK_ID_DEPENDENCIES, &amdgpu.DRMAmdgpuCsChunkDep{CtxID: ctx2, Handle: 1}),
		chunkOf(amdgpu.AMDGPU_CHUNK_ID_FENCE, &amdgpu.DRMAmdgpuCsChunkFence{Handle: gtt, Offset: 16}),
		chunkOf(amdgpu.AMDGPU_CHUNK_ID_CP_GFX_SHADOW, &amdgpu.DRMAmdgpuCsChunkCpGfxShadow{ShadowVA: 0x10000, CSAVA: 0x20000, Flags: amdgpu.AMDGPU_CS_CHUNK_CP_GFX_SHADOW_FLAGS_INIT_SHADOW}),
	)
	guestChunks := args.In().Chunks
	expectErr(t, "CS", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, args), nil)
	cs := d.lastCS
	if cs == nil {
		t.Fatalf("CS did not reach the host")
	}
	if args.Out().Handle != 1 || args.In().Chunks != guestChunks {
		t.Errorf("CS: seq %d, chunks %#x (want guest %#x)", args.Out().Handle, args.In().Chunks, guestChunks)
	}
	if fmt.Sprint(cs.ibIPs) != fmt.Sprint([]uint32{amdgpu.AMDGPU_HW_IP_GFX, amdgpu.AMDGPU_HW_IP_COMPUTE}) ||
		fmt.Sprint(cs.boHandles) != fmt.Sprint([]uint32{vram, gtt}) ||
		fmt.Sprint(cs.inputSyncobjs) != fmt.Sprint([]uint32{in}) || fmt.Sprint(cs.syncOut) != fmt.Sprint([]uint32{out}) ||
		len(cs.tlWait) != 1 || len(cs.tlSignal) != 1 || cs.tlSignal[0].Point != 2 ||
		len(cs.deps) != 1 || cs.deps[0].CtxID != ctx2 || cs.fence == nil || cs.fence.Offset != 16 || cs.shadow == nil || cs.shadow.CSAVA != 0x20000 {
		t.Errorf("CS: host saw %+v", cs)
	}
	if !d.syncobjs[out].signaled || d.syncobjs[tl].point != 2 {
		t.Errorf("CS: output syncobjs not signaled")
	}
	// With a BO list handle.
	list := e.boListCreate(f, vram)
	expectErr(t, "CS with BO list", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, e.csArgs(ctx, list, ibChunk(amdgpu.AMDGPU_HW_IP_DMA, 0))), nil)
	if d.lastCS.listHandle != list {
		t.Errorf("CS BO list: %d", d.lastCS.listHandle)
	}

	shortIB := chunkOf(amdgpu.AMDGPU_CHUNK_ID_IB, &amdgpu.DRMAmdgpuCsChunkFence{})
	badShadow := chunkOf(amdgpu.AMDGPU_CHUNK_ID_CP_GFX_SHADOW, &amdgpu.DRMAmdgpuCsChunkCpGfxShadow{Flags: 2})
	badBOList := e.boHandlesChunk(vram)
	badBOList.data[12] = 16 // bo_info_size
	for _, tc := range []struct {
		name string
		args *amdgpu.UnionDRMAmdgpuCs
		want *gerrors.Error
	}{
		{"secure IB", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, amdgpu.AMDGPU_IB_FLAGS_SECURE)), linuxerr.EPERM},
		{"unknown IP", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_NUM, 0)), linuxerr.EINVAL},
		{"short IB", e.csArgs(ctx, 0, shortIB), linuxerr.EINVAL},
		{"unknown chunk", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), chunkOf(0x42, &amdgpu.DRMAmdgpuCsChunkSem{})), linuxerr.EINVAL},
		{"unowned ctx", e.csArgs(999, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0)), linuxerr.EINVAL},
		{"unowned BO list", e.csArgs(ctx, 999, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0)), linuxerr.ENOENT},
		{"unowned BO", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), e.boHandlesChunk(vram, 999)), linuxerr.ENOENT},
		{"bad BO entry size", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), badBOList), linuxerr.EINVAL},
		{"unowned syncobj", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_IN, &amdgpu.DRMAmdgpuCsChunkSem{Handle: 999})), linuxerr.ENOENT},
		{"unowned timeline syncobj", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL, &amdgpu.DRMAmdgpuCsChunkSyncobj{Handle: 999})), linuxerr.ENOENT},
		{"unowned dependency ctx", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), chunkOf(amdgpu.AMDGPU_CHUNK_ID_SCHEDULED_DEPENDENCIES, &amdgpu.DRMAmdgpuCsChunkDep{CtxID: 999})), linuxerr.EINVAL},
		{"unowned fence BO", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), chunkOf(amdgpu.AMDGPU_CHUNK_ID_FENCE, &amdgpu.DRMAmdgpuCsChunkFence{Handle: 999})), linuxerr.ENOENT},
		{"empty syncobj chunk", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), csChunk{id: amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_OUT}), linuxerr.EINVAL},
		{"bad shadow flags", e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), badShadow), linuxerr.EINVAL},
		{"no chunks", e.csArgs(ctx, 0), linuxerr.EINVAL},
	} {
		e.expectDenied("CS "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_CS, tc.args, tc.want)
	}
	flags := e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0))
	flags.In().Flags = 1
	e.expectDenied("CS flags", f, amdgpu.DRM_IOCTL_AMDGPU_CS, flags, linuxerr.EINVAL)
	many := e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0))
	many.In().NumChunks = maxCSChunks + 1
	e.expectDenied("CS too many chunks", f, amdgpu.DRM_IOCTL_AMDGPU_CS, many, linuxerr.EINVAL)

	// IP types are gated by capabilities.
	compute := newDRMEnv(t, amdconf.CapCompute, false)
	_, cf := compute.openRender(minorA)
	cctx := compute.ctxAlloc(cf)
	expectErr(t, "compute CS", compute.ioctl(cf, amdgpu.DRM_IOCTL_AMDGPU_CS, compute.csArgs(cctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_COMPUTE, 0), ibChunk(amdgpu.AMDGPU_HW_IP_DMA, 0))), nil)
	for _, ip := range []uint32{amdgpu.AMDGPU_HW_IP_GFX, amdgpu.AMDGPU_HW_IP_VCN_DEC, amdgpu.AMDGPU_HW_IP_VCN_ENC, amdgpu.AMDGPU_HW_IP_VCN_JPEG, amdgpu.AMDGPU_HW_IP_VPE} {
		compute.expectDenied(fmt.Sprintf("compute-only CS on IP %d", ip), cf, amdgpu.DRM_IOCTL_AMDGPU_CS, compute.csArgs(cctx, 0, ibChunk(ip, 0)), linuxerr.EPERM)
	}
	compute.expectDenied("compute-only CP_GFX_SHADOW", cf, amdgpu.DRM_IOCTL_AMDGPU_CS, compute.csArgs(cctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_COMPUTE, 0), chunkOf(amdgpu.AMDGPU_CHUNK_ID_CP_GFX_SHADOW, &amdgpu.DRMAmdgpuCsChunkCpGfxShadow{})), linuxerr.EPERM)
	video := newDRMEnv(t, amdconf.CapVideo, false)
	_, vf := video.openRender(minorA)
	vctx := video.ctxAlloc(vf)
	expectErr(t, "video CS", video.ioctl(vf, amdgpu.DRM_IOCTL_AMDGPU_CS, video.csArgs(vctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_VCN_DEC, 0), ibChunk(amdgpu.AMDGPU_HW_IP_VCN_JPEG, 0))), nil)
	video.expectDenied("video-only CS on COMPUTE", vf, amdgpu.DRM_IOCTL_AMDGPU_CS, video.csArgs(vctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_COMPUTE, 0)), linuxerr.EPERM)
}

func TestDRMFenceToHandleAndVM(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	ctx := e.ctxAlloc(f)
	f2h := func(what, ctxID, pad uint32) *amdgpu.UnionDRMAmdgpuFenceToHandle {
		var a amdgpu.UnionDRMAmdgpuFenceToHandle
		*a.In() = amdgpu.DRMAmdgpuFenceToHandleIn{Fence: amdgpu.DRMAmdgpuFence{CtxID: ctxID, IPType: amdgpu.AMDGPU_HW_IP_GFX, SeqNo: 1}, What: what, Pad: pad}
		return &a
	}
	so := f2h(amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ, ctx, 0)
	expectErr(t, "FENCE_TO_HANDLE SYNCOBJ", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, so), nil)
	if !fd.ownsSyncobj(so.Out().Handle) {
		t.Errorf("FENCE_TO_HANDLE SYNCOBJ: handle %d not tracked", so.Out().Handle)
	}
	sofd := f2h(amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ_FD, ctx, 0)
	expectErr(t, "FENCE_TO_HANDLE SYNCOBJ_FD", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, sofd), nil)
	if _, ok := e.fileAt(int32(sofd.Out().Handle)).Impl().(*syncobjFD); !ok || !e.isCloexec(int32(sofd.Out().Handle)) {
		t.Errorf("FENCE_TO_HANDLE SYNCOBJ_FD: %T", e.fileAt(int32(sofd.Out().Handle)).Impl())
	}
	sf := f2h(amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD, ctx, 0)
	expectErr(t, "FENCE_TO_HANDLE SYNC_FILE_FD", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, sf), nil)
	sff := e.fileAt(int32(sf.Out().Handle))
	if _, ok := sff.Impl().(*syncFileFD); !ok {
		t.Fatalf("FENCE_TO_HANDLE SYNC_FILE_FD: %T", sff.Impl())
	}
	var info amdgpu.SyncFileInfo
	expectErr(t, "SYNC_IOC_FILE_INFO", e.ioctl(sff, amdgpu.SYNC_IOC_FILE_INFO, &info), nil)
	if info.NumFences != 2 {
		t.Errorf("SYNC_IOC_FILE_INFO: %+v", info)
	}
	e.expectDenied("FENCE_TO_HANDLE bad what", f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, f2h(3, ctx, 0), linuxerr.EINVAL)
	e.expectDenied("FENCE_TO_HANDLE pad", f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, f2h(0, ctx, 1), linuxerr.EINVAL)
	e.expectDenied("FENCE_TO_HANDLE unowned ctx", f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, f2h(0, 999, 0), linuxerr.EINVAL)

	vm := func(op, flags uint32) *amdgpu.UnionDRMAmdgpuVM {
		var a amdgpu.UnionDRMAmdgpuVM
		*a.In() = amdgpu.DRMAmdgpuVMIn{Op: op, Flags: flags}
		return &a
	}
	expectErr(t, "VM RESERVE_VMID", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_VM, vm(amdgpu.AMDGPU_VM_OP_RESERVE_VMID, 0)), nil)
	expectErr(t, "VM UNRESERVE_VMID", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_VM, vm(amdgpu.AMDGPU_VM_OP_UNRESERVE_VMID, 0)), nil)
	e.expectDenied("VM bad op", f, amdgpu.DRM_IOCTL_AMDGPU_VM, vm(3, 0), linuxerr.EINVAL)
	e.expectDenied("VM flags", f, amdgpu.DRM_IOCTL_AMDGPU_VM, vm(amdgpu.AMDGPU_VM_OP_RESERVE_VMID, 1), linuxerr.EINVAL)
	util := newDRMEnv(t, amdconf.CapUtility, false)
	_, uf := util.openRender(minorA)
	util.expectDenied("VM without caps", uf, amdgpu.DRM_IOCTL_AMDGPU_VM, vm(amdgpu.AMDGPU_VM_OP_RESERVE_VMID, 0), linuxerr.EPERM)
	util.expectDenied("FENCE_TO_HANDLE without caps", uf, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, f2h(0, 1, 0), linuxerr.EPERM)
}

func TestDRMAmdgpuWaits(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	d := e.host.drm(drmOf(f).hostFD)
	ps := uint64(hostarch.PageSize)
	h := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	ctx := e.ctxAlloc(f)
	slice := uint64(waitSliceNS)

	// GEM_WAIT_IDLE with an infinite timeout: sliced until idle.
	d.gems[h].busy = 3
	d.lastIdleTimeout = nil
	var idle amdgpu.UnionDRMAmdgpuGemWaitIdle
	*idle.In() = amdgpu.DRMAmdgpuGemWaitIdleIn{Handle: h, Timeout: ^uint64(0)}
	expectErr(t, "GEM_WAIT_IDLE", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, &idle), nil)
	if len(d.lastIdleTimeout) != 4 || idle.Out().Status != 0 || idle.Out().Domain != amdgpu.AMDGPU_GEM_DOMAIN_GTT {
		t.Errorf("GEM_WAIT_IDLE: slices %v, out %+v", d.lastIdleTimeout, *idle.Out())
	}
	for _, to := range d.lastIdleTimeout {
		if to == ^uint64(0) {
			t.Errorf("GEM_WAIT_IDLE: infinite timeout reached the host")
		}
	}
	// A finite timeout: slices end at the guest's deadline, and the
	// timed-out status is returned.
	d.gems[h].busy = 100
	d.lastIdleTimeout = nil
	start := uint64(e.host.MonotonicNowNS())
	deadline := start + slice + slice/2
	*idle.In() = amdgpu.DRMAmdgpuGemWaitIdleIn{Handle: h, Timeout: deadline}
	expectErr(t, "GEM_WAIT_IDLE timeout", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, &idle), nil)
	if fmt.Sprint(d.lastIdleTimeout) != fmt.Sprint([]uint64{start + slice, deadline}) || idle.Out().Status != 1 {
		t.Errorf("GEM_WAIT_IDLE timeout: slices %v, status %d", d.lastIdleTimeout, idle.Out().Status)
	}
	// Interrupted.
	e.interrupted = true
	*idle.In() = amdgpu.DRMAmdgpuGemWaitIdleIn{Handle: h, Timeout: ^uint64(0)}
	expectErr(t, "GEM_WAIT_IDLE interrupted", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, &idle), linuxerr.ERESTARTSYS)
	e.interrupted = false
	d.gems[h].busy = 0
	var unowned amdgpu.UnionDRMAmdgpuGemWaitIdle
	unowned.In().Handle = 999
	e.expectDenied("GEM_WAIT_IDLE unowned", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, &unowned, linuxerr.ENOENT)

	// WAIT_CS.
	d.csBusy = 2
	d.lastIdleTimeout = nil
	var wcs amdgpu.UnionDRMAmdgpuWaitCS
	*wcs.In() = amdgpu.DRMAmdgpuWaitCSIn{Handle: 1, Timeout: ^uint64(0), IPType: amdgpu.AMDGPU_HW_IP_GFX, CtxID: ctx}
	expectErr(t, "WAIT_CS", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS, &wcs), nil)
	if len(d.lastIdleTimeout) != 3 || wcs.Out().Status != 0 {
		t.Errorf("WAIT_CS: slices %v status %d", d.lastIdleTimeout, wcs.Out().Status)
	}
	d.lastIdleTimeout = nil
	d.csBusy = 1
	*wcs.In() = amdgpu.DRMAmdgpuWaitCSIn{Handle: 1, Timeout: 0, CtxID: ctx}
	expectErr(t, "WAIT_CS poll", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS, &wcs), nil)
	if fmt.Sprint(d.lastIdleTimeout) != "[0]" || wcs.Out().Status != 1 {
		t.Errorf("WAIT_CS poll: slices %v status %d", d.lastIdleTimeout, wcs.Out().Status)
	}
	var wcsBad amdgpu.UnionDRMAmdgpuWaitCS
	wcsBad.In().CtxID = 999
	e.expectDenied("WAIT_CS unowned ctx", f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS, &wcsBad, linuxerr.EINVAL)

	// WAIT_FENCES: status 1 means signaled; the fences are staged.
	fences := []amdgpu.DRMAmdgpuFence{{CtxID: ctx, SeqNo: 1}, {CtxID: ctx, SeqNo: 2}}
	fptr := e.alloc(len(fences) * 24)
	amdgpu.CopyDRMAmdgpuFenceSliceOut(e.cc(), fptr, fences)
	d.fencesBusy = 1
	d.lastIdleTimeout = nil
	var wf amdgpu.UnionDRMAmdgpuWaitFences
	*wf.In() = amdgpu.DRMAmdgpuWaitFencesIn{Fences: amdgpu.P64(fptr), FenceCount: 2, WaitAll: 1, TimeoutNS: ^uint64(0)}
	expectErr(t, "WAIT_FENCES", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES, &wf), nil)
	if len(d.lastIdleTimeout) != 2 || wf.Out().Status != 1 || wf.In().TimeoutNS != 0 {
		t.Errorf("WAIT_FENCES: slices %v out %+v", d.lastIdleTimeout, *wf.Out())
	}
	var raw [3]uint64 = wf.Data
	for _, v := range raw {
		if v >= minGuestPtr && v != ^uint64(0) {
			t.Errorf("WAIT_FENCES leaked a sentry pointer: %#x", raw)
		}
	}
	badFences := []amdgpu.DRMAmdgpuFence{{CtxID: ctx}, {CtxID: 999}}
	amdgpu.CopyDRMAmdgpuFenceSliceOut(e.cc(), fptr, badFences)
	*wf.In() = amdgpu.DRMAmdgpuWaitFencesIn{Fences: amdgpu.P64(fptr), FenceCount: 2}
	e.expectDenied("WAIT_FENCES unowned ctx", f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES, &wf, linuxerr.EINVAL)
	*wf.In() = amdgpu.DRMAmdgpuWaitFencesIn{Fences: amdgpu.P64(fptr), FenceCount: maxWaitFences + 1}
	e.expectDenied("WAIT_FENCES too many", f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES, &wf, linuxerr.EINVAL)
	*wf.In() = amdgpu.DRMAmdgpuWaitFencesIn{Fences: amdgpu.P64(fptr)}
	e.expectDenied("WAIT_FENCES none", f, amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES, &wf, linuxerr.EINVAL)
}

// createUserq creates a doorbell BO and a user queue of IP type ip, returning
// the queue ID and doorbell handle.
func (e *testEnv) createUserq(f *vfs.FileDescription, ip uint32) (uint32, uint32) {
	e.t.Helper()
	db := e.gemCreate(f, uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL, 0)
	a := e.userqArgs(ip, db, 0)
	if err := e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ, a); err != nil {
		e.t.Fatalf("USERQ CREATE: %v", err)
	}
	return a.Out().QueueID, db
}

// userqArgs returns AMDGPU_USERQ_OP_CREATE arguments with an MQD of the
// right size for ip.
func (e *testEnv) userqArgs(ip, doorbell, flags uint32) *amdgpu.UnionDRMAmdgpuUserq {
	var mqd []uint64
	switch ip {
	case amdgpu.AMDGPU_HW_IP_GFX:
		mqd = []uint64{0x700000, 0x710000}
	default:
		mqd = []uint64{0x720000}
	}
	var a amdgpu.UnionDRMAmdgpuUserq
	*a.In() = amdgpu.DRMAmdgpuUserqIn{
		Op:             amdgpu.AMDGPU_USERQ_OP_CREATE,
		IPType:         ip,
		DoorbellHandle: doorbell,
		DoorbellOffset: 2,
		Flags:          flags,
		QueueVA:        0x600000,
		QueueSize:      0x1000,
		RptrVA:         0x610000,
		WptrVA:         0x610008,
		MQD:            amdgpu.P64(e.putU64s(mqd...)),
		MQDSize:        uint64(8 * len(mqd)),
	}
	return &a
}

func (e *testEnv) freeUserq(f *vfs.FileDescription, q uint32) error {
	var a amdgpu.UnionDRMAmdgpuUserq
	a.In().Op = amdgpu.AMDGPU_USERQ_OP_FREE
	a.In().QueueID = q
	return e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ, &a)
}

func TestDRMUserQ(t *testing.T) {
	// Without user queue support, all user queue ioctls fail.
	no := newDRMEnv(t, 0, false)
	_, nf := no.openRender(minorA)
	no.expectDenied("USERQ without support", nf, amdgpu.DRM_IOCTL_AMDGPU_USERQ, no.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, 1, 0), linuxerr.EOPNOTSUPP)
	no.expectDenied("USERQ_SIGNAL without support", nf, amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, &amdgpu.DRMAmdgpuUserqSignal{}, linuxerr.EOPNOTSUPP)
	no.expectDenied("USERQ_WAIT without support", nf, amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, &amdgpu.DRMAmdgpuUserqWait{}, linuxerr.EOPNOTSUPP)

	e := newDRMEnv(t, 0, true)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)
	ps := uint64(hostarch.PageSize)

	db := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL, 0)
	dbOff := e.mustGemMmap(f, db)
	if mt, err := e.mmapType(f, dbOff, ps); err != nil || mt != hostarch.MemoryTypeUncached {
		t.Errorf("doorbell mmap: %v %v", mt, err)
	}
	queues := map[uint32]uint32{}
	for _, ip := range []uint32{amdgpu.AMDGPU_HW_IP_GFX, amdgpu.AMDGPU_HW_IP_COMPUTE, amdgpu.AMDGPU_HW_IP_DMA} {
		a := e.userqArgs(ip, db, amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_NORMAL_HIGH)
		guestMQD := a.In().MQD
		expectErr(t, fmt.Sprintf("USERQ CREATE IP %d", ip), e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ, a), nil)
		q := a.Out().QueueID
		hq := d.userqs[q]
		if hq == nil || hq.in.IPType != ip || hq.mqd[0] < 0x700000 || a.In().MQD != guestMQD {
			t.Errorf("USERQ CREATE IP %d: host %+v, guest mqd %#x", ip, hq, a.In().MQD)
		}
		queues[ip] = q
	}
	gtt := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	wrongSize := e.userqArgs(amdgpu.AMDGPU_HW_IP_GFX, db, 0)
	wrongSize.In().MQDSize = 8
	unaligned := e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, 0)
	unaligned.In().WptrVA = 0x610004
	badQueueSize := e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, 0)
	badQueueSize.In().QueueSize = 100
	oob := e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, 0)
	oob.In().DoorbellOffset = uint32(ps / 4)
	var badOp amdgpu.UnionDRMAmdgpuUserq
	badOp.In().Op = 9
	for _, tc := range []struct {
		name string
		args *amdgpu.UnionDRMAmdgpuUserq
		want *gerrors.Error
	}{
		{"wrong MQD size", wrongSize, linuxerr.EINVAL},
		{"VCN", e.userqArgs(amdgpu.AMDGPU_HW_IP_VCN_ENC, db, 0), linuxerr.EINVAL},
		{"secure", e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_SECURE), linuxerr.EPERM},
		{"high priority", e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_HIGH), linuxerr.EACCES},
		{"unknown flags", e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, 1<<8), linuxerr.EINVAL},
		{"non-doorbell BO", e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, gtt, 0), linuxerr.EINVAL},
		{"unowned doorbell", e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, 999, 0), linuxerr.ENOENT},
		{"doorbell offset out of bounds", oob, linuxerr.EINVAL},
		{"unaligned wptr", unaligned, linuxerr.EINVAL},
		{"bad queue size", badQueueSize, linuxerr.EINVAL},
		{"bad op", &badOp, linuxerr.EINVAL},
	} {
		e.expectDenied("USERQ "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_USERQ, tc.args, tc.want)
	}
	compute := newDRMEnv(t, amdconf.CapCompute, true)
	_, cf := compute.openRender(minorA)
	cdb := compute.gemCreate(cf, ps, amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL, 0)
	compute.expectDenied("GFX USERQ without graphics", cf, amdgpu.DRM_IOCTL_AMDGPU_USERQ, compute.userqArgs(amdgpu.AMDGPU_HW_IP_GFX, cdb, 0), linuxerr.EPERM)
	video := newDRMEnv(t, amdconf.CapVideo, true)
	_, vf := video.openRender(minorA)
	video.expectDenied("USERQ video-only", vf, amdgpu.DRM_IOCTL_AMDGPU_USERQ, video.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, 1, 0), linuxerr.EPERM)

	// USERQ_SIGNAL.
	q := queues[amdgpu.AMDGPU_HW_IP_COMPUTE]
	s := e.syncobjCreate(f, 0)
	sig := amdgpu.DRMAmdgpuUserqSignal{
		QueueID:           q,
		SyncobjHandles:    amdgpu.P64(e.putU32s(s)),
		NumSyncobjHandles: 1,
		SyncobjPoints:     amdgpu.P64(e.putU64s(3)),
		BOReadHandles:     amdgpu.P64(e.putU32s(gtt)),
		NumBOReadHandles:  1,
		BOWriteHandles:    amdgpu.P64(e.putU32s(gtt, db)),
		NumBOWriteHandles: 2,
	}
	guestSig := sig
	expectErr(t, "USERQ_SIGNAL", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, &sig), nil)
	if sig != guestSig || !d.syncobjs[s].signaled || d.lastSignal.NumBOWriteHandles != 2 {
		t.Errorf("USERQ_SIGNAL: guest %+v, host %+v", sig, d.lastSignal)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*amdgpu.DRMAmdgpuUserqSignal)
		want   *gerrors.Error
	}{
		{"unowned queue", func(a *amdgpu.DRMAmdgpuUserqSignal) { a.QueueID = 999 }, linuxerr.ENOENT},
		{"unowned syncobj", func(a *amdgpu.DRMAmdgpuUserqSignal) { a.SyncobjHandles = amdgpu.P64(e.putU32s(999)) }, linuxerr.ENOENT},
		{"unowned read BO", func(a *amdgpu.DRMAmdgpuUserqSignal) { a.BOReadHandles = amdgpu.P64(e.putU32s(999)) }, linuxerr.ENOENT},
		{"pad", func(a *amdgpu.DRMAmdgpuUserqSignal) { a.Pad1 = 1 }, linuxerr.EINVAL},
		{"too many syncobjs", func(a *amdgpu.DRMAmdgpuUserqSignal) { a.NumSyncobjHandles = maxSyncobjCount + 1 }, linuxerr.EINVAL},
		{"too many BOs", func(a *amdgpu.DRMAmdgpuUserqSignal) { a.NumBOWriteHandles = maxBOListEntries + 1 }, linuxerr.EINVAL},
	} {
		a := guestSig
		tc.mutate(&a)
		e.expectDenied("USERQ_SIGNAL "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, &a, tc.want)
	}

	// USERQ_WAIT, with the two-call fence count pattern.
	wait := amdgpu.DRMAmdgpuUserqWait{
		WaitqID:                   q,
		SyncobjHandles:            amdgpu.P64(e.putU32s(s)),
		NumSyncobjHandles:         1,
		SyncobjTimelineHandles:    amdgpu.P64(e.putU32s(s)),
		SyncobjTimelinePoints:     amdgpu.P64(e.putU64s(3)),
		NumSyncobjTimelineHandles: 1,
		BOReadHandles:             amdgpu.P64(e.putU32s(gtt)),
		NumBOReadHandles:          1,
	}
	expectErr(t, "USERQ_WAIT count", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, &wait), nil)
	if wait.NumFences != 2 || wait.OutFences != 0 || d.lastWait.OutFences != 0 {
		t.Errorf("USERQ_WAIT count: %+v", wait)
	}
	out := e.alloc(4 * 16)
	wait.OutFences = amdgpu.P64(out)
	wait.NumFences = 4
	guestWait := wait
	expectErr(t, "USERQ_WAIT", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, &wait), nil)
	fences := make([]amdgpu.DRMAmdgpuUserqFenceInfo, 4)
	amdgpu.CopyDRMAmdgpuUserqFenceInfoSliceIn(e.cc(), out, fences)
	if wait.NumFences != 2 || fences[1].Value != 11 || fences[1].VA != 0x800000001008 || fences[2] != (amdgpu.DRMAmdgpuUserqFenceInfo{}) {
		t.Errorf("USERQ_WAIT: %+v, fences %+v", wait, fences)
	}
	wait.NumFences = guestWait.NumFences
	if wait != guestWait {
		t.Errorf("USERQ_WAIT: guest pointers not restored: %+v, want %+v", wait, guestWait)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*amdgpu.DRMAmdgpuUserqWait)
		want   *gerrors.Error
	}{
		{"unowned queue", func(a *amdgpu.DRMAmdgpuUserqWait) { a.WaitqID = 999 }, linuxerr.ENOENT},
		{"unowned timeline syncobj", func(a *amdgpu.DRMAmdgpuUserqWait) { a.SyncobjTimelineHandles = amdgpu.P64(e.putU32s(999)) }, linuxerr.ENOENT},
		{"unowned BO", func(a *amdgpu.DRMAmdgpuUserqWait) { a.BOReadHandles = amdgpu.P64(e.putU32s(999)) }, linuxerr.ENOENT},
		{"pad", func(a *amdgpu.DRMAmdgpuUserqWait) { a.Pad0 = 1 }, linuxerr.EINVAL},
		{"too many fences", func(a *amdgpu.DRMAmdgpuUserqWait) { a.NumFences = maxUserqFences + 1 }, linuxerr.EINVAL},
		{"fences without buffer", func(a *amdgpu.DRMAmdgpuUserqWait) { a.OutFences = 0 }, linuxerr.EFAULT},
	} {
		a := guestWait
		tc.mutate(&a)
		e.expectDenied("USERQ_WAIT "+tc.name, f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, &a, tc.want)
	}

	// FREE.
	expectErr(t, "USERQ FREE", e.freeUserq(f, q), nil)
	if d.userqs[q] != nil {
		t.Errorf("user queue not freed on host")
	}
	before := e.hostCalls()
	expectErr(t, "USERQ FREE twice", e.freeUserq(f, q), linuxerr.ENOENT)
	if e.hostCalls() != before {
		t.Errorf("USERQ FREE twice reached the host")
	}
}

func TestDRMReleaseTeardownOrder(t *testing.T) {
	e := newDRMEnv(t, 0, true)
	guestFD, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)
	ps := uint64(hostarch.PageSize)

	q, _ := e.createUserq(f, amdgpu.AMDGPU_HW_IP_COMPUTE)
	vram := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	off := e.mustGemMmap(f, vram)
	list := e.boListCreate(f, vram)
	ctx := e.ctxAlloc(f)
	up := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(uint64(e.guest.base)), Size: 2 * ps}
	expectErr(t, "GEM_USERPTR", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &up), nil)
	obj, _ := fd.gem(up.Handle)
	d.gems[up.Handle].busyUntil = e.host.MonotonicNowNS() + int64(10*time.Millisecond)
	s := e.syncobjCreate(f, 0)
	// A second, idle userptr BO.
	idle := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(uint64(e.guest.base) + 4*ps), Size: ps}
	expectErr(t, "GEM_USERPTR idle", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &idle), nil)
	idleObj, _ := fd.gem(idle.Handle)

	// An existing mapping holds a reference on the FD, deferring Release.
	opts := &memmap.MMapOpts{Length: ps, Offset: off, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
	expectErr(t, "mmap", f.ConfigureMMap(e.ctx, opts), nil)

	// The guest exits without freeing anything.
	e.log.reset()
	d.lastIdleTimeout = nil
	e.closeFD(guestFD)
	if len(e.log.snapshot()) != 0 || fd.memmapFile.FD() < 0 {
		t.Errorf("render FD released while mapped: %v", e.log.snapshot())
	}
	opts.MappingIdentity.DecRef(e.ctx)
	if len(d.lastIdleTimeout) != 2 {
		t.Fatalf("Release wait_idle count: got %d, want 2 (%v)", len(d.lastIdleTimeout), d.lastIdleTimeout)
	}
	for i, to := range d.lastIdleTimeout {
		if int64(to) < 0 {
			t.Errorf("Release wait_idle[%d] used infinite timeout %#x", i, to)
		}
		if to != d.lastIdleTimeout[0] {
			t.Errorf("Release wait_idle[%d] deadline = %d, want shared %d", i, to, d.lastIdleTimeout[0])
		}
	}

	idx := func(prefix string) int {
		i := e.log.index(prefix)
		if i < 0 {
			t.Errorf("no %q in %v", prefix, e.log.snapshot())
		}
		return i
	}
	userqFree := idx(fmt.Sprintf("drm:userq_free:%d", q))
	listDestroy := idx(fmt.Sprintf("drm:bo_list_destroy:%d", list))
	ctxFree := idx(fmt.Sprintf("drm:ctx_free:%d", ctx))
	waitIdle := idx(fmt.Sprintf("drm:wait_idle:%d", up.Handle))
	gemClose := idx(fmt.Sprintf("drm:gem_close:%d", up.Handle))
	vramClose := idx(fmt.Sprintf("drm:gem_close:%d", vram))
	syncDestroy := idx(fmt.Sprintf("drm:syncobj_destroy:%d", s))
	unpin := idx("mirror:unpin")
	if !(userqFree < listDestroy && listDestroy < ctxFree && ctxFree < vramClose && ctxFree < waitIdle && waitIdle < gemClose && gemClose < syncDestroy && syncDestroy < unpin) {
		t.Errorf("teardown order: %v", e.log.snapshot())
	}
	if !obj.mirror.Released() || !idleObj.mirror.Released() {
		t.Errorf("mirrors not released")
	}
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 {
		t.Errorf("pinned pages after release: %d", pinned)
	}
	if len(d.gems) != 0 || len(d.ctxs) != 0 || len(d.boLists) != 0 || len(d.syncobjs) != 0 || len(d.userqs) != 0 {
		t.Errorf("host state leaked: gems %v ctxs %v lists %v syncobjs %v userqs %v", d.gems, d.ctxs, d.boLists, d.syncobjs, d.userqs)
	}
	if g, c, l, so, u, tok := fd.counts(); g+c+l+so+u+tok != 0 {
		t.Errorf("ownership tables not cleared: %d %d %d %d %d %d", g, c, l, so, u, tok)
	}
	if fd.memmapFile.FD() != -1 || e.log.index("notifier:remove") < 0 {
		t.Errorf("host FD not closed after release")
	}
}

func TestDRMReleaseLeaksBusyUserptr(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	guestFD, f := e.openRender(minorA)
	fd := drmOf(f)
	ps := uint64(hostarch.PageSize)
	up := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(uint64(e.guest.base)), Size: ps}
	expectErr(t, "GEM_USERPTR", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &up), nil)
	obj, _ := fd.gem(up.Handle)
	// The host fails the idle wait: the pages must stay pinned.
	e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE] = unix.EIO
	e.closeFD(guestFD)
	if obj.mirror.Released() {
		t.Errorf("userptr pages released although the host may still access them")
	}
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 1 {
		t.Errorf("pinned pages: %d", pinned)
	}
	obj.mirror.Release(e.ctx)
}

// TestDRMTranslateWithoutMu checks that Translate does not acquire
// drmRenderFD.mu, which ioctl handlers hold while copying to guest memory
// that may itself be a mapping of the render FD.
func TestDRMTranslateWithoutMu(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	ps := uint64(hostarch.PageSize)
	off := e.mustGemMmap(f, e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0))
	opts := &memmap.MMapOpts{Length: ps, Offset: off, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
	expectErr(t, "mmap", f.ConfigureMMap(e.ctx, opts), nil)
	defer opts.MappingIdentity.DecRef(e.ctx)

	fd.mu.Lock()
	done := make(chan error, 1)
	go func() {
		r := memmap.MappableRange{Start: off, End: off + ps}
		_, err := fd.Translate(e.ctx, r, r, hostarch.Read)
		done <- err
	}()
	select {
	case err := <-done:
		expectErr(t, "Translate while mu is held", err, nil)
	case <-time.After(10 * time.Second):
		t.Errorf("Translate blocked on drmRenderFD.mu")
	}
	fd.mu.Unlock()
}

func TestDRMReleaseUserqFreeFailure(t *testing.T) {
	e := newDRMEnv(t, 0, true)
	guestFD, f := e.openRender(minorA)
	fd := drmOf(f)
	e.createUserq(f, amdgpu.AMDGPU_HW_IP_COMPUTE)
	up := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(uint64(e.guest.base)), Size: uint64(hostarch.PageSize)}
	expectErr(t, "GEM_USERPTR", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &up), nil)
	obj, _ := fd.gem(up.Handle)
	// The user queue can not be freed, so it may still access the pages.
	e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_USERQ] = unix.EIO
	e.closeFD(guestFD)
	if obj.mirror.Released() {
		t.Errorf("userptr pages released although a user queue may still run")
	}
	obj.mirror.Release(e.ctx)
}

// mockGEMOpen returns true if the mock host still has handle h open on d.
func (e *testEnv) mockGEMOpen(d *mockDRM, h uint32) bool {
	e.host.mu.Lock()
	defer e.host.mu.Unlock()
	return d.gems[h] != nil
}

// userptr creates a one-page userptr object of guest page page.
func (e *testEnv) userptr(f *vfs.FileDescription, page int) (uint32, *MirroredPages) {
	e.t.Helper()
	args := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(uint64(e.guest.base) + uint64(page)*uint64(hostarch.PageSize)), Size: uint64(hostarch.PageSize)}
	if err := e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &args); err != nil {
		e.t.Fatalf("GEM_USERPTR: %v", err)
	}
	obj, _ := drmOf(f).gem(args.Handle)
	return args.Handle, obj.mirror
}

func TestDRMGEMCloseUserptrWithBOList(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	guestFD, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)
	ctx := e.ctxAlloc(f)
	h, mp := e.userptr(f, 0)
	g := e.gemCreate(f, uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	list := e.boListCreate(f, h, g, h)
	if obj, _ := fd.gem(h); obj.listRefs != 1 {
		t.Errorf("userptr in BO list: listRefs %d", obj.listRefs)
	}

	// Closing the guest's handle while a BO list holds the object detaches
	// it: the host handle (and the pages) remain until the list drops it.
	e.log.reset()
	expectErr(t, "GEM_CLOSE userptr in BO list", e.gemClose(f, h), nil)
	if _, ok := fd.gem(h); ok {
		t.Errorf("guest handle still tracked")
	}
	if !e.mockGEMOpen(d, h) || mp.Released() || e.log.count("drm:") != 0 {
		t.Errorf("detached userptr: host handle open %v, released %v, log %v", e.mockGEMOpen(d, h), mp.Released(), e.log.snapshot())
	}
	// The guest can no longer name the object.
	e.expectDenied("GEM_CLOSE detached", f, amdgpu.DRM_IOCTL_GEM_CLOSE, &amdgpu.DRMGEMClose{Handle: h}, linuxerr.ENOENT)
	e.expectDenied("GEM_VA detached", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, MapSize: uint64(hostarch.PageSize)}, linuxerr.ENOENT)
	e.expectDenied("BO_LIST detached", f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_CREATE, 0, h), linuxerr.ENOENT)
	e.expectDenied("GEM_CHANGE_HANDLE onto detached", f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: g, NewHandle: h}, linuxerr.EEXIST)
	lh := amdgpu.DRMAmdgpuGemListHandles{NumEntries: 8, Entries: amdgpu.P64(e.alloc(8 * 32))}
	expectErr(t, "GEM_LIST_HANDLES", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, &lh), nil)
	if lh.NumEntries != 1 {
		t.Errorf("GEM_LIST_HANDLES reports %d handles, want 1", lh.NumEntries)
	}
	// Submissions using the list still work (the mock host checks that the
	// list's userptr BO is still open).
	cs := e.csArgs(ctx, list, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0))
	expectErr(t, "CS with BO list", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, cs), nil)
	if len(d.lastCS.listBOs) != 3 {
		t.Errorf("CS: host list has %d BOs", len(d.lastCS.listBOs))
	}
	if mp.Released() {
		t.Errorf("userptr released by CS")
	}

	// Once the list no longer contains the object, it is waited for, closed
	// on the host, and only then released.
	expectErr(t, "BO_LIST UPDATE", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_UPDATE, list, g)), nil)
	if e.mockGEMOpen(d, h) || !mp.Released() {
		t.Errorf("after BO_LIST UPDATE: host handle open %v, released %v", e.mockGEMOpen(d, h), mp.Released())
	}
	if wait, cl, unpin := e.log.index(fmt.Sprintf("drm:wait_idle:%d", h)), e.log.index(fmt.Sprintf("drm:gem_close:%d", h)), e.log.index("mirror:unpin"); wait < 0 || wait > cl || cl > unpin {
		t.Errorf("detached userptr close order: %v", e.log.snapshot())
	}
	fd.mu.Lock()
	detached := len(fd.detachedHandles)
	fd.mu.Unlock()
	if detached != 0 {
		t.Errorf("%d detached userptrs remain", detached)
	}

	// BO_LIST DESTROY drops the last reference and waits for the busy object.
	h2, mp2 := e.userptr(f, 1)
	list2 := e.boListCreate(f, h2)
	expectErr(t, "GEM_CLOSE userptr in BO list 2", e.gemClose(f, h2), nil)
	e.host.mu.Lock()
	start := e.host.clock
	d.gems[h2].busyUntil = start + int64(250*time.Millisecond)
	d.lastIdleTimeout = nil
	e.host.mu.Unlock()
	expectErr(t, "BO_LIST DESTROY", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list2)), nil)
	if e.mockGEMOpen(d, h2) || !mp2.Released() || len(d.lastIdleTimeout) < 2 {
		t.Errorf("after BO_LIST DESTROY: host handle open %v, released %v, waits %#x", e.mockGEMOpen(d, h2), mp2.Released(), d.lastIdleTimeout)
	}

	for _, deadline := range d.lastIdleTimeout {
		if int64(deadline) <= 0 || deadline > uint64(start+int64(drmUserptrWaitBudget)) {
			t.Errorf("invalid wait deadline %d", deadline)
		}
	}

	// A hard idle wait error quarantines the pages.
	h3, mp3 := e.userptr(f, 2)
	list3 := e.boListCreate(f, h3)
	expectErr(t, "GEM_CLOSE userptr in BO list 3", e.gemClose(f, h3), nil)
	e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE] = unix.EIO
	expectErr(t, "BO_LIST DESTROY 3", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list3)), nil)
	if e.mockGEMOpen(d, h3) || mp3.Released() {
		t.Errorf("after failed wait: host handle open %v, released %v", e.mockGEMOpen(d, h3), mp3.Released())
	}

	mp3.Release(e.ctx)

	// Release closes detached objects (after destroying their lists).
	h4, mp4 := e.userptr(f, 3)
	e.boListCreate(f, h4)
	expectErr(t, "GEM_CLOSE userptr in BO list 4", e.gemClose(f, h4), nil)
	e.log.reset()
	e.closeFD(guestFD)
	if !mp4.Released() || e.log.index(fmt.Sprintf("drm:gem_close:%d", h4)) < 0 || e.log.index(fmt.Sprintf("drm:gem_close:%d", h4)) > e.log.index("mirror:unpin") {
		t.Errorf("Release of detached userptr: released %v, log %v", mp4.Released(), e.log.snapshot())
	}
}

func (e *testEnv) checkDeferredUserptr(f *vfs.FileDescription, h uint32, mp *MirroredPages) {
	e.t.Helper()
	fd := drmOf(f)
	fd.mu.Lock()
	obj := fd.detachedHandles[h]
	deferred := obj != nil && obj.waitDeferred && !obj.closing
	fd.mu.Unlock()
	if !deferred || mp.Released() || !e.mockGEMOpen(e.host.drm(fd.hostFD), h) {
		e.t.Errorf("GEM handle %d was not retained for a deferred poll", h)
	}
}

func (e *testEnv) checkReapedUserptr(f *vfs.FileDescription, d *mockDRM, h uint32, mp *MirroredPages) {
	e.t.Helper()
	fd := drmOf(f)
	fd.mu.Lock()
	remaining := len(fd.detachedHandles)
	fd.mu.Unlock()
	if e.mockGEMOpen(d, h) || !mp.Released() || remaining != 0 {
		e.t.Errorf("GEM handle %d was not closed and released", h)
	}
}

func TestDRMDetachedUserptrWaitBudget(t *testing.T) {
	t.Run("shared deadline and deferred polls", func(t *testing.T) {
		e := newDRMEnv(t, 0, false)
		start := mockClockStart
		fake := newReleaseWaitFakeHostOps(e.host, start)
		e.amdp.hostOps = fake
		_, f := e.openRender(minorA)
		d := e.host.drm(drmOf(f).hostFD)
		h1, mp1 := e.userptr(f, 0)
		h2, mp2 := e.userptr(f, 1)
		h3, mp3 := e.userptr(f, 2)
		fake.rules[h1] = &fakeWaitRule{idleAt: start + int64(2*time.Second)}
		fake.rules[h2] = &fakeWaitRule{idleAt: start + int64(10*time.Second)}

		list := e.boListCreate(f, h1, h2, h3)
		for _, h := range []uint32{h1, h2, h3} {
			expectErr(t, "GEM_CLOSE userptr in BO list", e.gemClose(f, h), nil)
			if !e.mockGEMOpen(d, h) {
				t.Fatalf("host handle %d closed before BO list destruction", h)
			}
		}
		expectErr(t, "BO_LIST DESTROY", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list)), nil)

		deadline := start + int64(drmUserptrWaitBudget)
		var want []waitIdleCall
		for target := start + waitSliceNS; target <= deadline; target += waitSliceNS {
			handle := h2
			if target <= start+int64(2*time.Second) {
				handle = h1
			}
			want = append(want, waitIdleCall{handle: handle, timeout: uint64(target)})
		}
		want = append(want, waitIdleCall{handle: h3})
		if calls := fake.calls(); !slices.Equal(calls, want) {
			t.Errorf("WAIT_IDLE calls = %+v, want %+v", calls, want)
		}
		if fake.MonotonicNowNS() != deadline || e.mockGEMOpen(d, h1) || !mp1.Released() || e.mockGEMOpen(d, h3) || !mp3.Released() {
			t.Error("initial reap did not honor the shared deadline or release idle handles")
		}
		e.checkDeferredUserptr(f, h2, mp2)

		before := len(fake.calls())
		e.userptr(f, 3) // Allocation polls detached handles.
		if calls := fake.calls()[before:]; !slices.Equal(calls, []waitIdleCall{{handle: h2}}) || fake.MonotonicNowNS() != deadline {
			t.Errorf("second reap calls = %+v at %d, want one poll at %d", calls, fake.MonotonicNowNS(), deadline)
		}
		e.checkDeferredUserptr(f, h2, mp2)

		fake.clock = fake.rules[h2].idleAt
		e.userptr(f, 4)
		e.checkReapedUserptr(f, d, h2, mp2)
	})

	t.Run("guest interrupt", func(t *testing.T) {
		e := newDRMEnv(t, 0, false)
		start := e.host.clock
		_, f := e.openRender(minorA)
		d := e.host.drm(drmOf(f).hostFD)
		h, mp := e.userptr(f, 0)
		d.gems[h].busyUntil = start + int64(time.Second)
		e.onInterruptCheck = func() {
			e.mu.Lock()
			e.interrupted = e.host.MonotonicNowNS() > start
			e.mu.Unlock()
		}
		list := e.boListCreate(f, h)
		expectErr(t, "GEM_CLOSE", e.gemClose(f, h), nil)
		expectErr(t, "BO_LIST DESTROY", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list)), nil)
		if elapsed := e.host.MonotonicNowNS() - start; elapsed != waitSliceNS {
			t.Errorf("reap took %d ns, want %d", elapsed, waitSliceNS)
		}
		e.checkDeferredUserptr(f, h, mp)
		e.host.clock = d.gems[h].busyUntil
		e.userptr(f, 1)
		e.checkReapedUserptr(f, d, h, mp)
	})
}

func TestDRMGEMVAFenceWaitWithoutMu(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)
	ps := uint64(hostarch.PageSize)
	s := e.syncobjCreate(f, 0)
	h, mp := e.userptr(f, 0)

	// The host's GEM_VA waits for its input fence, which is only signaled by
	// a later SYNCOBJ_SIGNAL on the same FD.
	started, signaled := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.host.mu.Lock()
	d.vaHook = func() {
		once.Do(func() { close(started) })
		select {
		case <-signaled:
		case <-time.After(10 * time.Second):
			t.Errorf("GEM_VA input fence was never signaled")
		}
	}
	e.host.mu.Unlock()
	vaDone := make(chan error, 1)
	go func() {
		vaDone <- e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, VAAddress: 0x800000, MapSize: ps, NumSyncobjHandles: 1, InputFenceSyncobjHandles: amdgpu.P64(e.putU32s(s))})
	}()
	<-started

	sigDone := make(chan error, 1)
	go func() {
		sigDone <- e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL, &amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(e.putU32s(s)), CountHandles: 1})
	}()
	select {
	case err := <-sigDone:
		expectErr(t, "SYNCOBJ_SIGNAL during GEM_VA", err, nil)
	case <-time.After(10 * time.Second):
		t.Fatalf("SYNCOBJ_SIGNAL blocked behind GEM_VA's fence wait (deadlock)")
	}
	// Closing the userptr while GEM_VA uses it detaches it.
	expectErr(t, "GEM_CLOSE during GEM_VA", e.gemClose(f, h), nil)
	if !e.mockGEMOpen(d, h) || mp.Released() {
		t.Errorf("userptr closed while GEM_VA was in progress: host handle open %v, released %v", e.mockGEMOpen(d, h), mp.Released())
	}

	close(signaled)
	select {
	case err := <-vaDone:
		expectErr(t, "GEM_VA", err, nil)
	case <-time.After(10 * time.Second):
		t.Fatalf("GEM_VA did not complete")
	}
	// Once GEM_VA returned, the detached userptr is closed and released.
	if e.mockGEMOpen(d, h) || !mp.Released() {
		t.Errorf("after GEM_VA: host handle open %v, released %v", e.mockGEMOpen(d, h), mp.Released())
	}
	e.host.mu.Lock()
	d.vaHook = nil
	e.host.mu.Unlock()
	if obj, ok := fd.gem(h); ok {
		t.Errorf("handle still tracked: %+v", obj)
	}
}

func TestDRMSetPlacementCacheAttributes(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	ps := uint64(hostarch.PageSize)
	placement := func(h uint32, domains uint64) *amdgpu.DRMAmdgpuGemOp {
		return &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT, Value: domains}
	}
	memType := func(h uint32) hostarch.MemoryType {
		obj, _ := fd.gem(h)
		return obj.memType
	}

	// Before any mmap or export, the memory type may change.
	h := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, amdgpu.AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED)
	expectErr(t, "SET_PLACEMENT VRAM->GTT", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(h, amdgpu.AMDGPU_GEM_DOMAIN_GTT)), nil)
	if mt := memType(h); mt != hostarch.MemoryTypeWriteBack {
		t.Errorf("SET_PLACEMENT VRAM->GTT: %v", mt)
	}
	// After GEM_MMAP, changes of the memory type are refused...
	off := e.mustGemMmap(f, h)
	e.expectDenied("SET_PLACEMENT GTT->VRAM after mmap", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(h, amdgpu.AMDGPU_GEM_DOMAIN_VRAM), linuxerr.EBUSY)
	if mt, err := e.mmapType(f, off, ps); err != nil || mt != hostarch.MemoryTypeWriteBack || memType(h) != hostarch.MemoryTypeWriteBack {
		t.Errorf("mmap after refused SET_PLACEMENT: %v, %v", mt, err)
	}
	// ... but placement changes that keep it are not.
	expectErr(t, "SET_PLACEMENT GTT->CPU|GTT after mmap", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(h, amdgpu.AMDGPU_GEM_DOMAIN_CPU|amdgpu.AMDGPU_GEM_DOMAIN_GTT)), nil)
	if obj, _ := fd.gem(h); obj.domains != amdgpu.AMDGPU_GEM_DOMAIN_CPU|amdgpu.AMDGPU_GEM_DOMAIN_GTT || obj.memType != hostarch.MemoryTypeWriteBack {
		t.Errorf("SET_PLACEMENT GTT->CPU|GTT: %+v", obj)
	}

	// Likewise after PRIME export (the dma-buf maps with the exported type).
	x := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	exp := amdgpu.DRMPrimeHandle{Handle: x, Flags: amdgpu.DRM_CLOEXEC}
	expectErr(t, "PRIME_HANDLE_TO_FD", e.ioctl(f, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &exp), nil)
	e.expectDenied("SET_PLACEMENT VRAM->GTT after export", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(x, amdgpu.AMDGPU_GEM_DOMAIN_GTT), linuxerr.EBUSY)
	expectErr(t, "SET_PLACEMENT VRAM->VRAM|GTT after export", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(x, amdgpu.AMDGPU_GEM_DOMAIN_VRAM|amdgpu.AMDGPU_GEM_DOMAIN_GTT)), nil)
	if dfd := e.fileAt(exp.FD).Impl().(*dmabufFD); dfd.memType != memType(x) {
		t.Errorf("dma-buf memType %v, object %v", dfd.memType, memType(x))
	}

	// Creation flags that fix the memory type permit any placement.
	uc := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, amdgpu.AMDGPU_GEM_CREATE_UNCACHED)
	e.mustGemMmap(f, uc)
	expectErr(t, "SET_PLACEMENT uncached", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(uc, amdgpu.AMDGPU_GEM_DOMAIN_VRAM)), nil)
	if mt := memType(uc); mt != hostarch.MemoryTypeUncached {
		t.Errorf("SET_PLACEMENT uncached: %v", mt)
	}
}

func TestDRMCopyOutWithoutMu(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	ps := uint64(hostarch.PageSize)
	h := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	ctx := e.ctxAlloc(f)

	// While the first copyout to the guest is delayed (e.g. by a page
	// fault), another ioctl on the same FD must not block on fd.mu.
	var blocked atomic.Bool
	e.onCopyOut = func(hostarch.Addr) {
		if !blocked.CompareAndSwap(false, true) {
			return
		}
		done := make(chan error, 1)
		go func() {
			done <- e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0))
		}()
		select {
		case err := <-done:
			expectErr(t, "GEM_CREATE during delayed copyout", err, nil)
		case <-time.After(10 * time.Second):
			// Let the delayed copyout (and thus GEM_CREATE) complete.
			t.Errorf("GEM_CREATE blocked behind a delayed copyout")
		}
	}
	defer func() { e.onCopyOut = nil }()
	for _, tc := range []struct {
		name string
		cmd  uint32
		args marshal.Marshallable
	}{
		{"GEM_MMAP", amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, func() marshal.Marshallable {
			var a amdgpu.UnionDRMAmdgpuGemMmap
			a.In().Handle = h
			return &a
		}()},
		{"CS", amdgpu.DRM_IOCTL_AMDGPU_CS, e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), e.boHandlesChunk(h))},
		{"CTX", amdgpu.DRM_IOCTL_AMDGPU_CTX, func() marshal.Marshallable {
			var a amdgpu.UnionDRMAmdgpuCtx
			a.In().Op = amdgpu.AMDGPU_CTX_OP_QUERY_STATE2
			a.In().CtxID = ctx
			return &a
		}()},
		{"GEM_METADATA", amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, &amdgpu.DRMAmdgpuGemMetadata{Handle: h, Op: amdgpu.AMDGPU_GEM_METADATA_OP_GET_METADATA}},
	} {
		blocked.Store(false)
		expectErr(t, tc.name, e.ioctl(f, tc.cmd, tc.args), nil)
		if !blocked.Load() {
			t.Errorf("%s: no copyout", tc.name)
		}
	}
}

func TestDRMInstallFDRollback(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	h := e.gemCreate(f, uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	s := e.syncobjCreate(f, amdgpu.DRM_SYNCOBJ_CREATE_SIGNALED)
	ctx := e.ctxAlloc(f)
	f2h := func(what uint32) func() marshal.Marshallable {
		return func() marshal.Marshallable {
			var a amdgpu.UnionDRMAmdgpuFenceToHandle
			*a.In() = amdgpu.DRMAmdgpuFenceToHandleIn{Fence: amdgpu.DRMAmdgpuFence{CtxID: ctx, SeqNo: 1}, What: what}
			return &a
		}
	}
	for _, tc := range []struct {
		name string
		cmd  uint32
		args func() marshal.Marshallable
	}{
		{"PRIME_HANDLE_TO_FD", amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, func() marshal.Marshallable {
			return &amdgpu.DRMPrimeHandle{Handle: h, Flags: amdgpu.DRM_CLOEXEC | amdgpu.DRM_RDWR, FD: -1}
		}},
		{"SYNCOBJ_HANDLE_TO_FD", amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, func() marshal.Marshallable {
			return &amdgpu.DRMSyncobjHandle{Handle: s, FD: -1}
		}},
		{"SYNCOBJ_HANDLE_TO_FD sync_file", amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, func() marshal.Marshallable {
			return &amdgpu.DRMSyncobjHandle{Handle: s, Flags: amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE, FD: -1}
		}},
		{"FENCE_TO_HANDLE SYNCOBJ_FD", amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, f2h(amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ_FD)},
		{"FENCE_TO_HANDLE SYNC_FILE_FD", amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, f2h(amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD)},
	} {
		check := e.fdLeakCheck()
		e.failNewFD = true
		expectErr(t, tc.name+" NewFDFrom failure", e.ioctl(f, tc.cmd, tc.args()), linuxerr.EMFILE)
		check(tc.name + " NewFDFrom failure")

		check = e.fdLeakCheck()
		e.failNextCopyOut = true
		expectErr(t, tc.name+" copyout failure", e.ioctl(f, tc.cmd, tc.args()), linuxerr.EFAULT)
		check(tc.name + " copyout failure")

		fds := e.numFDs()
		expectErr(t, tc.name, e.ioctl(f, tc.cmd, tc.args()), nil)
		if e.numFDs() != fds+1 {
			t.Errorf("%s: %d -> %d guest FDs", tc.name, fds, e.numFDs())
		}
	}
}

// blockedHostCall runs ioctl in a goroutine while the mock host's hook (set
// by setHook, e.g. mockDRM.vaHook or csHook) blocks it before it resolves
// any handle. It returns once the host call is blocked; release unblocks it
// and returns the ioctl's result.
func (e *testEnv) blockedHostCall(setHook func(func()), ioctl func() error) (release func() error) {
	e.t.Helper()
	started, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.host.mu.Lock()
	setHook(func() {
		once.Do(func() { close(started) })
		select {
		case <-unblock:
		case <-time.After(10 * time.Second):
			e.t.Errorf("blocked host call was never released")
		}
	})
	e.host.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- ioctl() }()
	select {
	case <-started:
	case err := <-done:
		e.t.Fatalf("ioctl returned (%v) without reaching the host", err)
	case <-time.After(10 * time.Second):
		e.t.Fatalf("ioctl did not reach the host")
	}
	return func() error {
		e.host.mu.Lock()
		setHook(nil)
		e.host.mu.Unlock()
		close(unblock)
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			e.t.Fatalf("blocked ioctl did not complete")
			return nil
		}
	}
}

func TestDRMGEMChangeHandleInFlight(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)
	ps := uint64(hostarch.PageSize)
	ctx := e.ctxAlloc(f)
	vaHook := func(h func()) { d.vaHook = h }
	csHook := func(h func()) { d.csHook = h }

	for _, tc := range []struct {
		name    string
		setHook func(func())
		ioctl   func(h uint32) func() error
	}{
		{"GEM_VA", vaHook, func(h uint32) func() error {
			return func() error {
				return e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, VAAddress: 0x800000, MapSize: ps})
			}
		}},
		{"CS", csHook, func(h uint32) func() error {
			return func() error {
				return e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), e.boHandlesChunk(h)))
			}
		}},
	} {
		h := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
		release := e.blockedHostCall(tc.setHook, tc.ioctl(h))
		// The host has not resolved h yet, so it must not be renamed.
		e.expectDenied(tc.name+": GEM_CHANGE_HANDLE of in-flight handle", f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: h, NewHandle: h + 1000}, linuxerr.EBUSY)
		if _, ok := fd.gem(h); !ok || !e.mockGEMOpen(d, h) {
			t.Errorf("%s: in-flight handle %d renamed", tc.name, h)
		}
		expectErr(t, tc.name, release(), nil)
		if tc.name == "CS" && fmt.Sprint(d.lastCS.boHandles) != fmt.Sprint([]uint32{h}) {
			t.Errorf("CS resolved handles %v, want [%d]", d.lastCS.boHandles, h)
		}
		// Once the call completed, the handle may be renamed.
		expectErr(t, tc.name+": GEM_CHANGE_HANDLE after completion", e.ioctl(f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: h, NewHandle: h + 1000}), nil)
		if obj, ok := fd.gem(h + 1000); !ok || obj.inFlight != 0 || !e.mockGEMOpen(d, h+1000) {
			t.Errorf("%s: renamed handle: %+v, %v", tc.name, obj, ok)
		}
	}
}

func TestDRMBOListInFlightCS(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)
	ps := uint64(hostarch.PageSize)
	ctx := e.ctxAlloc(f)
	s := e.syncobjCreate(f, 0)
	h1 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	h2 := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	list := e.boListCreate(f, h1)
	listInFlight := func() int {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		return fd.boLists[list].inFlight
	}

	// The CS waits (on the host) for a fence that only a later
	// SYNCOBJ_SIGNAL on the same FD signals.
	release := e.blockedHostCall(func(h func()) { d.csHook = h }, func() error {
		return e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, e.csArgs(ctx, list, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0)))
	})
	if n := listInFlight(); n != 1 {
		t.Errorf("BO list inFlight %d during CS, want 1", n)
	}
	if obj, _ := fd.gem(h1); obj.inFlight != 1 {
		t.Errorf("BO list member inFlight %d during CS, want 1", obj.inFlight)
	}
	// The list generation that CS counted can be neither replaced nor
	// destroyed until the host resolved it.
	e.expectDenied("BO_LIST UPDATE during CS", f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_UPDATE, list, h2), linuxerr.EBUSY)
	e.expectDenied("BO_LIST DESTROY during CS", f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list), linuxerr.EBUSY)
	// Signaling fences on the same FD is not blocked by the CS.
	sigDone := make(chan error, 1)
	go func() {
		sigDone <- e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL, &amdgpu.DRMSyncobjArray{Handles: amdgpu.P64(e.putU32s(s)), CountHandles: 1})
	}()
	select {
	case err := <-sigDone:
		expectErr(t, "SYNCOBJ_SIGNAL during CS", err, nil)
	case <-time.After(10 * time.Second):
		t.Fatalf("SYNCOBJ_SIGNAL blocked behind CS (deadlock)")
	}

	expectErr(t, "CS", release(), nil)
	// The host used the generation that was counted.
	if len(d.lastCS.listBOs) != 1 || d.lastCS.listBOs[0] != d.gems[h1] {
		t.Errorf("CS used list members %v, want [%p]", d.lastCS.listBOs, d.gems[h1])
	}
	if n := listInFlight(); n != 0 {
		t.Errorf("BO list inFlight %d after CS", n)
	}
	expectErr(t, "BO_LIST UPDATE after CS", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_UPDATE, list, h2)), nil)
	if got := mockListHandles(d, list); fmt.Sprint(got) != fmt.Sprint([]uint32{h2}) {
		t.Errorf("BO_LIST UPDATE after CS: host list %v", got)
	}
	o1, _ := fd.gem(h1)
	o2, _ := fd.gem(h2)
	if o1.listRefs != 0 || o2.listRefs != 1 || o1.inFlight != 0 {
		t.Errorf("after UPDATE: h1 listRefs %d inFlight %d, h2 listRefs %d", o1.listRefs, o1.inFlight, o2.listRefs)
	}
	expectErr(t, "BO_LIST DESTROY after CS", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list)), nil)
	if o2, _ := fd.gem(h2); o2.listRefs != 0 {
		t.Errorf("after DESTROY: h2 listRefs %d", o2.listRefs)
	}
	if _, _, lists, _, _, _ := fd.counts(); lists != 0 {
		t.Errorf("%d BO lists remain", lists)
	}
}

func TestDRMGEMCloseInFlightDefersHostClose(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, f := e.openRender(minorA)
	fd := drmOf(f)
	d := e.host.drm(fd.hostFD)
	ps := uint64(hostarch.PageSize)
	ctx := e.ctxAlloc(f)
	detached := func() int {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		return len(fd.detachedHandles)
	}

	for _, tc := range []struct {
		name    string
		setHook func(func())
		ioctl   func(h uint32) func() error
	}{
		{"GEM_VA", func(h func()) { d.vaHook = h }, func(h uint32) func() error {
			return func() error {
				return e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, VAAddress: 0x800000, MapSize: ps})
			}
		}},
		{"CS", func(h func()) { d.csHook = h }, func(h uint32) func() error {
			return func() error {
				return e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0), e.boHandlesChunk(h)))
			}
		}},
	} {
		h := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
		e.host.mu.Lock()
		g := d.gems[h]
		e.host.mu.Unlock()
		off := e.mustGemMmap(f, h)
		release := e.blockedHostCall(tc.setHook, tc.ioctl(h))

		// Closing the regular BO while the host has not resolved its
		// handle only detaches it: the host handle stays open, so that the
		// host can not reuse the number for another object.
		e.log.reset()
		expectErr(t, tc.name+": GEM_CLOSE during call", e.gemClose(f, h), nil)
		if e.log.count("drm:gem_close") != 0 || !e.mockGEMOpen(d, h) || detached() != 1 {
			t.Errorf("%s: GEM_CLOSE during call: log %v, host handle open %v, %d detached", tc.name, e.log.snapshot(), e.mockGEMOpen(d, h), detached())
		}
		// The guest can no longer name it, map it, or rename onto it.
		if _, ok := fd.gem(h); ok {
			t.Errorf("%s: closed handle still guest-visible", tc.name)
		}
		if _, err := e.mmapRender(f, off, ps); !linuxerr.Equals(linuxerr.EACCES, err) {
			t.Errorf("%s: mmap of closed handle: %v", tc.name, err)
		}
		e.expectDenied(tc.name+": GEM_CLOSE again", f, amdgpu.DRM_IOCTL_GEM_CLOSE, &amdgpu.DRMGEMClose{Handle: h}, linuxerr.ENOENT)
		other := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
		if other == h {
			t.Errorf("%s: host reused handle %d mid-call", tc.name, h)
		}
		e.expectDenied(tc.name+": GEM_CHANGE_HANDLE onto detached", f, amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, &amdgpu.DRMGEMChangeHandle{Handle: other, NewHandle: h}, linuxerr.EEXIST)
		lh := amdgpu.DRMAmdgpuGemListHandles{NumEntries: 32, Entries: amdgpu.P64(e.alloc(32 * 32))}
		expectErr(t, tc.name+": GEM_LIST_HANDLES", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, &lh), nil)
		gems, _, _, _, _, _ := fd.counts()
		if int(lh.NumEntries) != gems {
			t.Errorf("%s: GEM_LIST_HANDLES reports %d handles, want %d (detached handle hidden)", tc.name, lh.NumEntries, gems)
		}

		// The host call resolves the original object.
		expectErr(t, tc.name, release(), nil)
		switch tc.name {
		case "GEM_VA":
			if g.vaMappings[0x800000] != ps {
				t.Errorf("GEM_VA did not map the original object: %v", g.vaMappings)
			}
		case "CS":
			if fmt.Sprint(d.lastCS.boHandles) != fmt.Sprint([]uint32{h}) {
				t.Errorf("CS resolved handles %v, want [%d]", d.lastCS.boHandles, h)
			}
		}
		// Only now is the host handle closed.
		if e.log.count(fmt.Sprintf("drm:gem_close:%d", h)) != 1 || e.mockGEMOpen(d, h) || detached() != 0 {
			t.Errorf("%s: after call: log %v, host handle open %v, %d detached", tc.name, e.log.snapshot(), e.mockGEMOpen(d, h), detached())
		}
		expectErr(t, tc.name+": GEM_CLOSE other", e.gemClose(f, other), nil)
	}

	// Re-importing a detached object through a dma-buf returns its (still
	// open) host handle, which the guest owns again.
	x := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	exp := amdgpu.DRMPrimeHandle{Handle: x, Flags: amdgpu.DRM_CLOEXEC}
	expectErr(t, "PRIME_HANDLE_TO_FD", e.ioctl(f, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &exp), nil)
	release := e.blockedHostCall(func(h func()) { d.vaHook = h }, func() error {
		return e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{Handle: x, Operation: amdgpu.AMDGPU_VA_OP_MAP, VAAddress: 0x900000, MapSize: ps})
	})
	expectErr(t, "GEM_CLOSE exported during GEM_VA", e.gemClose(f, x), nil)
	imp := amdgpu.DRMPrimeHandle{FD: exp.FD}
	expectErr(t, "PRIME_FD_TO_HANDLE of detached", e.ioctl(f, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &imp), nil)
	if obj, ok := fd.gem(imp.Handle); imp.Handle != x || !ok || !obj.aliased || detached() != 0 {
		t.Errorf("re-import of detached handle: handle %d (want %d), tracked %v, %+v, %d detached", imp.Handle, x, ok, obj, detached())
	}
	expectErr(t, "GEM_VA of re-imported", release(), nil)
	if _, ok := fd.gem(x); !ok || !e.mockGEMOpen(d, x) {
		t.Errorf("re-imported handle closed when GEM_VA completed")
	}
}

func TestDRMDetachedNonUserptrCloseFailureReap(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, render := e.openRender(minorA)
	fd := drmOf(render)
	d := e.host.drm(fd.hostFD)
	ps := uint64(hostarch.PageSize)
	h := e.gemCreate(render, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	release := e.blockedHostCall(func(hook func()) { d.vaHook = hook }, func() error {
		return e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &amdgpu.DRMAmdgpuGemVA{
			Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, VAAddress: 0x900000, MapSize: ps,
		})
	})

	expectErr(t, "GEM_CLOSE during GEM_VA", e.gemClose(render, h), nil)
	if _, ok := fd.detachedObj(h); !ok || !e.mockGEMOpen(d, h) {
		t.Errorf("handle %d was not detached and kept open during GEM_VA", h)
	}
	e.host.mu.Lock()
	e.host.failNext[amdgpu.DRM_IOCTL_GEM_CLOSE] = unix.EIO
	e.host.mu.Unlock()
	expectErr(t, "GEM_VA", release(), nil)

	if !e.mockGEMOpen(d, h) {
		t.Errorf("host handle %d closed despite the injected failure", h)
	}
	if _, ok := fd.detachedObj(h); !ok {
		t.Errorf("handle %d is missing from detached handles after the failed close", h)
	}
	expectErr(t, "GEM_CLOSE of detached handle", e.gemClose(render, h), linuxerr.ENOENT)

	list := e.boListCreate(render)
	expectErr(t, "BO_LIST DESTROY", e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list)), nil)
	if e.mockGEMOpen(d, h) {
		t.Errorf("host handle %d remains open after retry", h)
	}
	if _, ok := fd.detachedObj(h); ok {
		t.Errorf("handle %d remains detached after retry", h)
	}
}

func TestDRMSetPlacementPrimeImport(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	_, a := e.openRender(minorA)
	_, b := e.openRender(minorA)
	ps := uint64(hostarch.PageSize)
	placement := func(h uint32, domains uint64) *amdgpu.DRMAmdgpuGemOp {
		return &amdgpu.DRMAmdgpuGemOp{Handle: h, Op: amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT, Value: domains}
	}

	x := e.gemCreate(a, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	exp := amdgpu.DRMPrimeHandle{Handle: x, Flags: amdgpu.DRM_CLOEXEC}
	expectErr(t, "PRIME_HANDLE_TO_FD", e.ioctl(a, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &exp), nil)
	imp := amdgpu.DRMPrimeHandle{FD: exp.FD}
	expectErr(t, "PRIME_FD_TO_HANDLE", e.ioctl(b, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &imp), nil)
	y := imp.Handle
	obj, ok := drmOf(b).gem(y)
	if !ok || !obj.aliased || obj.mmapAuthorized || obj.memType != hostarch.MemoryTypeWriteCombine {
		t.Fatalf("imported handle: %+v, %v", obj, ok)
	}
	// The dma-buf (and the exporter) map the object write-combined, so the
	// fresh import may not change its cache type, even though it was never
	// mmapped or exported through b.
	e.expectDenied("SET_PLACEMENT VRAM->GTT on import", b, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(y, amdgpu.AMDGPU_GEM_DOMAIN_GTT), linuxerr.EBUSY)
	if obj, _ := drmOf(b).gem(y); obj.memType != hostarch.MemoryTypeWriteCombine {
		t.Errorf("refused SET_PLACEMENT changed memType to %v", obj.memType)
	}
	// Placement changes that keep the cache type are allowed.
	expectErr(t, "SET_PLACEMENT VRAM->VRAM|GTT on import", e.ioctl(b, amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, placement(y, amdgpu.AMDGPU_GEM_DOMAIN_VRAM|amdgpu.AMDGPU_GEM_DOMAIN_GTT)), nil)
	if obj, _ := drmOf(b).gem(y); obj.domains != amdgpu.AMDGPU_GEM_DOMAIN_VRAM|amdgpu.AMDGPU_GEM_DOMAIN_GTT || obj.memType != hostarch.MemoryTypeWriteCombine {
		t.Errorf("SET_PLACEMENT VRAM->VRAM|GTT on import: %+v", obj)
	}
}

func TestDRMErrorCopyOutFaultPrecedence(t *testing.T) {
	e := newDRMEnv(t, 0, true)
	_, f := e.openRender(minorA)
	ctxArgs := func(op, ctxID uint32) marshal.Marshallable {
		var a amdgpu.UnionDRMAmdgpuCtx
		a.In().Op = op
		a.In().CtxID = ctxID
		return &a
	}
	for _, tc := range []struct {
		name string
		cmd  uint32
		args func() marshal.Marshallable
		want *gerrors.Error
	}{
		{"GEM_MMAP unowned handle", amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, func() marshal.Marshallable {
			var a amdgpu.UnionDRMAmdgpuGemMmap
			a.In().Handle = 999
			return &a
		}, linuxerr.ENOENT},
		{"GEM_OP invalid op", amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, func() marshal.Marshallable {
			return &amdgpu.DRMAmdgpuGemOp{Handle: 999, Op: 0xff}
		}, linuxerr.EINVAL},
		{"CTX invalid op", amdgpu.DRM_IOCTL_AMDGPU_CTX, func() marshal.Marshallable { return ctxArgs(0xff, 0) }, linuxerr.EINVAL},
		{"CTX unowned context", amdgpu.DRM_IOCTL_AMDGPU_CTX, func() marshal.Marshallable { return ctxArgs(amdgpu.AMDGPU_CTX_OP_QUERY_STATE2, 999) }, linuxerr.EINVAL},
		{"GEM_CHANGE_HANDLE unowned", amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, func() marshal.Marshallable {
			return &amdgpu.DRMGEMChangeHandle{Handle: 999, NewHandle: 1000}
		}, linuxerr.ENOENT},
		{"USERQ FREE unowned", amdgpu.DRM_IOCTL_AMDGPU_USERQ, func() marshal.Marshallable {
			var a amdgpu.UnionDRMAmdgpuUserq
			a.In().Op = amdgpu.AMDGPU_USERQ_OP_FREE
			a.In().QueueID = 999
			return &a
		}, linuxerr.ENOENT},
	} {
		if dir := tc.cmd >> linux.IOC_DIRSHIFT; dir != linux.IOC_READ|linux.IOC_WRITE {
			t.Fatalf("%s: %#x is not _IOWR", tc.name, tc.cmd)
		}
		// With a readable but unwritable argument (the copyin succeeds and
		// the copyout faults), EFAULT takes precedence, like Linux's
		// drm_ioctl().
		e.failNextCopyOut = true
		e.expectDenied(tc.name+" unwritable", f, tc.cmd, tc.args(), linuxerr.EFAULT)
		if e.failNextCopyOut {
			e.failNextCopyOut = false
			t.Errorf("%s: no copyout was attempted", tc.name)
		}
		// Otherwise, the guest's own argument is copied back unchanged.
		args := tc.args()
		want := marshalled(args)
		e.expectDenied(tc.name, f, tc.cmd, args, tc.want)
		if got := marshalled(args); !bytes.Equal(got, want) {
			t.Errorf("%s: argument changed: %x -> %x", tc.name, want, got)
		}
	}
	// _IOW requests copy nothing back, so the handler's error stands.
	e.failNextCopyOut = true
	e.expectDenied("GEM_CLOSE unowned", f, amdgpu.DRM_IOCTL_GEM_CLOSE, &amdgpu.DRMGEMClose{Handle: 999}, linuxerr.ENOENT)
	if !e.failNextCopyOut {
		t.Errorf("_IOW GEM_CLOSE attempted a copyout")
	}
	e.failNextCopyOut = false
}

func TestDRMUtilityIoctls(t *testing.T) {
	e := newDRMEnv(t, amdconf.CapUtility, true)
	guestFD, fd := e.openRender(minorA)
	for _, spec := range drmIoctls {
		switch spec.cmd {
		case amdgpu.DRM_IOCTL_VERSION, amdgpu.DRM_IOCTL_GET_UNIQUE, amdgpu.DRM_IOCTL_GET_CAP, amdgpu.DRM_IOCTL_AMDGPU_INFO:
			continue
		}
		want := spec.deny
		if want == nil {
			want = linuxerr.EPERM
		}
		rawArgs := make(primitive.ByteSlice, linux.IOC_SIZE(spec.cmd))
		var args marshal.Marshallable = &rawArgs
		if spec.cmd == amdgpu.DRM_IOCTL_AMDGPU_USERQ {
			// USERQ checks the operation before checking capabilities.
			userq := &amdgpu.UnionDRMAmdgpuUserq{}
			userq.In().Op = amdgpu.AMDGPU_USERQ_OP_CREATE
			args = userq
		}
		before := e.hostCalls()
		if err := e.ioctl(fd, spec.cmd, args); !errors.Is(err, want) {
			t.Errorf("ioctl %#x: got %v, want %v", spec.cmd, err, want)
		}
		if got := e.hostCalls() - before; got != 0 {
			t.Errorf("ioctl %#x issued %d host ioctls, want 0", spec.cmd, got)
		}
	}
	before := e.hostCalls()
	e.closeFD(guestFD)
	if got := e.hostCalls() - before; got != 0 {
		t.Errorf("Release issued %d host ioctls, want 0", got)
	}
}

type waitIdleCall struct {
	handle  uint32
	timeout uint64
}

type fakeWaitRule struct {
	idleAt          int64
	forever         bool
	eintrCount      int
	eintrStepNS     int64
	eintrAtDeadline bool
	fixedClock      bool
}

// releaseWaitFakeHostOps intercepts MonotonicNowNS and
// DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE with a deterministic clock while delegating
// all other HostOps interactions to the embedded mockHost.
type releaseWaitFakeHostOps struct {
	*mockHost
	mu        sync.Mutex
	clock     int64
	waitCalls []waitIdleCall
	rules     map[uint32]*fakeWaitRule
}

func newReleaseWaitFakeHostOps(base *mockHost, clock int64) *releaseWaitFakeHostOps {
	return &releaseWaitFakeHostOps{
		mockHost: base,
		clock:    clock,
		rules:    make(map[uint32]*fakeWaitRule),
	}
}

func (f *releaseWaitFakeHostOps) MonotonicNowNS() int64 {
	_ = f.mockHost.MonotonicNowNS()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *releaseWaitFakeHostOps) calls() []waitIdleCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]waitIdleCall, len(f.waitCalls))
	copy(out, f.waitCalls)
	return out
}

func (f *releaseWaitFakeHostOps) Ioctl(hostFD int32, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	if cmd != amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE {
		return f.mockHost.Ioctl(hostFD, cmd, arg)
	}
	if !seccompPermitsIoctl(cmd) {
		f.t.Errorf("fake host ioctl %#x is not permitted by Filters()", cmd)
	}
	a := ptrAt[amdgpu.UnionDRMAmdgpuGemWaitIdle](arg)
	in := *a.In()

	f.mockHost.mu.Lock()
	f.mockHost.checkSyscallLocked("ioctl", unix.SYS_IOCTL, uintptr(hostFD), uintptr(cmd))
	f.mockHost.log.add("ioctl:%#x", cmd)
	hostFile := f.mockHost.files[hostFD]
	if hostFile == nil || hostFile.drm == nil {
		f.mockHost.mu.Unlock()
		return 0, unix.EBADF
	}

	if hostFile.drm.gems[in.Handle] == nil {
		f.mockHost.mu.Unlock()
		return 0, unix.ENOENT
	}
	f.mockHost.mu.Unlock()

	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitCalls = append(f.waitCalls, waitIdleCall{handle: in.Handle, timeout: in.Timeout})
	rule := f.rules[in.Handle]
	if rule != nil && rule.eintrCount > 0 {
		rule.eintrCount--
		if rule.eintrAtDeadline {
			if int64(in.Timeout) > f.clock {
				f.clock = int64(in.Timeout)
			}
		} else if rule.eintrStepNS > 0 {
			f.clock += rule.eintrStepNS
		}
		return 0, unix.EINTR
	}
	*a = amdgpu.UnionDRMAmdgpuGemWaitIdle{}
	a.Out().Domain = amdgpu.AMDGPU_GEM_DOMAIN_CPU
	if rule == nil {
		return 0, 0
	}
	if !rule.forever {
		if f.clock >= rule.idleAt {
			return 0, 0
		}
		if int64(in.Timeout) < 0 || uint64(rule.idleAt) <= in.Timeout {
			f.clock = rule.idleAt
			return 0, 0
		}
	}
	if !rule.fixedClock && int64(in.Timeout) > f.clock {
		f.clock = int64(in.Timeout)
	}
	a.Out().Status = 1
	return 0, 0
}

func TestDRMReleaseUserptrWaitBudget(t *testing.T) {
	t.Run("shared_budget_and_busy_timeout_quarantine", func(t *testing.T) {
		e := newDRMEnv(t, 0, false)
		start := mockClockStart
		fake := newReleaseWaitFakeHostOps(e.host, start)
		e.amdp.hostOps = fake

		guestFD, f := e.openRender(minorA)
		d := e.host.drm(drmOf(f).hostFD)

		h1, mp1 := e.userptr(f, 0)
		h2, mp2 := e.userptr(f, 1)
		h3, mp3 := e.userptr(f, 2)
		h4, mp4 := e.userptr(f, 3)

		fake.mu.Lock()
		fake.rules[h1] = &fakeWaitRule{idleAt: start + int64(2*time.Second)}
		fake.rules[h2] = &fakeWaitRule{forever: true}
		// h3 has no rule => already idle.
		fake.rules[h4] = &fakeWaitRule{forever: true}
		fake.mu.Unlock()

		e.closeFD(guestFD)

		deadline := uint64(start + int64(drmUserptrWaitBudget))
		want := []waitIdleCall{
			{handle: h1, timeout: deadline},
			{handle: h2, timeout: deadline},
			{handle: h3, timeout: 0},
			{handle: h4, timeout: 0},
		}
		calls := fake.calls()
		if len(calls) != len(want) {
			t.Fatalf("WAIT_IDLE calls = %+v, want %+v", calls, want)
		}
		for i := range calls {
			if int64(calls[i].timeout) < 0 {
				t.Errorf("call %d used infinite timeout %#x", i, calls[i].timeout)
			}
			if calls[i] != want[i] {
				t.Errorf("call %d = %+v, want %+v", i, calls[i], want[i])
			}
		}
		if elapsed := fake.MonotonicNowNS() - start; elapsed != int64(drmUserptrWaitBudget) {
			t.Errorf("elapsed = %v, want %v", time.Duration(elapsed), drmUserptrWaitBudget)
		}
		if !mp1.Released() || !mp3.Released() {
			t.Errorf("idle mirrors not released: h1=%v h3=%v", mp1.Released(), mp3.Released())
		}
		if mp2.Released() || mp4.Released() {
			t.Errorf("busy mirrors released prematurely: h2=%v h4=%v", mp2.Released(), mp4.Released())
		}
		if _, _, pinned, _, _ := e.mops.stats(); pinned != 2 {
			t.Errorf("pinned pages = %d, want 2 (busy h2+h4 quarantined)", pinned)
		}
		e.host.mu.Lock()
		remainingGems := len(d.gems)
		e.host.mu.Unlock()
		if remainingGems != 0 {
			t.Errorf("host GEM handles remaining = %d, want 0", remainingGems)
		}
		e.checkUserptrStats(2*uint64(hostarch.PageSize), 2*uint64(hostarch.PageSize), 2)
		mp2.Release(e.ctx)
		mp4.Release(e.ctx)
	})

	t.Run("eintr_retries_within_shared_budget", func(t *testing.T) {
		e := newDRMEnv(t, 0, false)
		start := mockClockStart
		fake := newReleaseWaitFakeHostOps(e.host, start)
		e.amdp.hostOps = fake

		guestFD, f := e.openRender(minorA)
		d := e.host.drm(drmOf(f).hostFD)

		h1, mp1 := e.userptr(f, 0)
		h2, mp2 := e.userptr(f, 1)

		fake.mu.Lock()
		fake.rules[h1] = &fakeWaitRule{
			idleAt:      start + int64(2*time.Second),
			eintrCount:  1,
			eintrStepNS: int64(time.Second),
		}
		fake.rules[h2] = &fakeWaitRule{
			forever:         true,
			eintrCount:      1,
			eintrAtDeadline: true,
		}
		fake.mu.Unlock()

		e.closeFD(guestFD)

		deadline := uint64(start + int64(drmUserptrWaitBudget))
		want := []waitIdleCall{
			{handle: h1, timeout: deadline},
			{handle: h1, timeout: deadline},
			{handle: h2, timeout: deadline},
		}
		calls := fake.calls()
		if len(calls) != len(want) {
			t.Fatalf("WAIT_IDLE calls = %+v, want %+v", calls, want)
		}
		for i := range calls {
			if calls[i] != want[i] {
				t.Errorf("call %d = %+v, want %+v", i, calls[i], want[i])
			}
		}
		if !mp1.Released() {
			t.Errorf("h1 mirror not released after EINTR retry succeeded")
		}
		if mp2.Released() {
			t.Errorf("h2 mirror released after EINTR at exhausted deadline")
		}
		e.host.mu.Lock()
		remainingGems := len(d.gems)
		e.host.mu.Unlock()
		if remainingGems != 0 {
			t.Errorf("host GEM handles remaining = %d, want 0", remainingGems)
		}
		mp2.Release(e.ctx)
	})

	t.Run("clock_near_max_int64_clamps_finite", func(t *testing.T) {
		e := newDRMEnv(t, 0, false)
		start := math.MaxInt64 - int64(time.Second)
		fake := newReleaseWaitFakeHostOps(e.host, start)
		e.amdp.hostOps = fake

		guestFD, f := e.openRender(minorA)
		d := e.host.drm(drmOf(f).hostFD)

		h, mp := e.userptr(f, 0)
		fake.mu.Lock()
		fake.rules[h] = &fakeWaitRule{forever: true}
		fake.mu.Unlock()

		e.closeFD(guestFD)

		calls := fake.calls()
		if len(calls) != 1 || calls[0].handle != h || calls[0].timeout != uint64(math.MaxInt64) {
			t.Fatalf("WAIT_IDLE calls = %+v, want [{handle:%d timeout:%#x}]", calls, h, uint64(math.MaxInt64))
		}
		if int64(calls[0].timeout) < 0 {
			t.Errorf("clamped timeout overflowed to negative int64: %#x", calls[0].timeout)
		}
		if mp.Released() {
			t.Errorf("busy mirror released on clamped deadline timeout")
		}
		e.host.mu.Lock()
		remainingGems := len(d.gems)
		e.host.mu.Unlock()
		if remainingGems != 0 {
			t.Errorf("host GEM handles remaining = %d, want 0", remainingGems)
		}
		mp.Release(e.ctx)
	})

	t.Run("userq_free_failure_skips_wait_and_quarantines", func(t *testing.T) {
		e := newDRMEnv(t, 0, true)
		fake := newReleaseWaitFakeHostOps(e.host, mockClockStart)
		e.amdp.hostOps = fake

		guestFD, f := e.openRender(minorA)
		d := e.host.drm(drmOf(f).hostFD)

		e.createUserq(f, amdgpu.AMDGPU_HW_IP_COMPUTE)
		h, mp := e.userptr(f, 0)
		e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_USERQ] = unix.EIO

		e.closeFD(guestFD)

		if calls := fake.calls(); len(calls) != 0 {
			t.Errorf("WAIT_IDLE calls = %+v, want 0 when USERQ free failed", calls)
		}
		if mp.Released() {
			t.Errorf("userptr mirror released although user queue could not be stopped")
		}
		e.host.mu.Lock()
		gemOpen := d.gems[h] != nil
		e.host.mu.Unlock()
		if gemOpen {
			t.Errorf("host GEM handle %d still open after Release", h)
		}
		e.checkUserptrStats(uint64(hostarch.PageSize), uint64(hostarch.PageSize), 1)
		mp.Release(e.ctx)
	})
}

func TestDRMUserptrWaitEdgeCases(t *testing.T) {
	if got := clampMonotonicDeadline(-100, drmUserptrWaitBudget); got != uint64(drmUserptrWaitBudget) {
		t.Errorf("deadline with negative clock = %d, want %d", got, drmUserptrWaitBudget)
	}
	for _, tc := range []struct {
		name      string
		release   bool
		rule      fakeWaitRule
		wantCalls int
	}{
		{"release EINTR", true, fakeWaitRule{eintrCount: maxUserptrWaitEINTRs + 1}, maxUserptrWaitEINTRs},
		{"close EINTR", false, fakeWaitRule{eintrCount: maxUserptrWaitEINTRs + 2}, 1 + maxUserptrWaitEINTRs},
		{"close busy", false, fakeWaitRule{forever: true, fixedClock: true}, 1 + maxUserptrWaitSlices},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDRMEnv(t, 0, false)
			fake := newReleaseWaitFakeHostOps(e.host, mockClockStart)
			e.amdp.hostOps = fake
			guestFD, f := e.openRender(minorA)
			d := e.host.drm(drmOf(f).hostFD)
			h, mp := e.userptr(f, 0)
			fake.rules[h] = &tc.rule
			if tc.release {
				e.closeFD(guestFD)
				if mp.Released() || e.mockGEMOpen(d, h) {
					t.Error("release did not quarantine the mirror")
				}
				e.checkUserptrStats(uint64(hostarch.PageSize), uint64(hostarch.PageSize), 1)
				defer mp.Release(e.ctx)
			} else {
				expectErr(t, "GEM_CLOSE", e.gemClose(f, h), nil)
				e.checkDeferredUserptr(f, h, mp)
			}
			if got := len(fake.calls()); got != tc.wantCalls || fake.MonotonicNowNS() != mockClockStart {
				t.Errorf("stalled clock wait used %d calls, want %d at the original time", got, tc.wantCalls)
			}
			if !tc.release {
				delete(fake.rules, h)
				e.closeFD(guestFD)
				e.checkReapedUserptr(f, d, h, mp)
			}
		})
	}
}

func (e *testEnv) checkUserptrStats(wantPinned, wantQuarantined uint64, wantMirrors int) {
	e.t.Helper()
	pinned, quarantined, mirrors := e.amdp.userptrStats()
	if pinned != wantPinned || quarantined != wantQuarantined || mirrors != wantMirrors {
		e.t.Errorf("USERPTR accounting: pinned %d, quarantined %d, mirrors %d; want %d, %d, %d", pinned, quarantined, mirrors, wantPinned, wantQuarantined, wantMirrors)
	}
}

func TestUserptrPinnedBudget(t *testing.T) {
	ps := uint64(hostarch.PageSize)
	for _, name := range []string{"oversized and unaligned", "cumulative live allocations", "rollback", "partial quarantine"} {
		t.Run(name, func(t *testing.T) {
			e := newDRMEnv(t, 0, false)
			e.amdp.maxUserptrPinnedBytes = 2 * ps
			if name == "oversized and unaligned" {
				e.amdp.maxUserptrPinnedBytes = ps
			}
			fake := newReleaseWaitFakeHostOps(e.host, mockClockStart)
			e.amdp.hostOps = fake
			guestFD, render := e.openRender(minorA)
			_, kfd := e.openKFD()
			addr := uint64(e.guest.base)

			drmAlloc := func(size uint64) error {
				return e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(addr), Size: size})
			}
			kfdAlloc := func(addr, size uint64) error {
				_, err := e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR, size, addr)
				return err
			}
			newKFD := func() uint64 {
				return e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR, ps, addr+2*ps).Handle
			}
			freeKFD := func(handle uint64) {
				t.Helper()
				expectErr(t, "FREE_MEMORY_OF_GPU", e.ioctl(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: handle}), nil)
			}
			expectNoPin := func(check func()) {
				t.Helper()
				before, _, _, _, _ := e.mops.stats()
				check()
				if after, _, _, _, _ := e.mops.stats(); after != before {
					t.Errorf("rejected allocations made %d pin calls", after-before)
				}
			}
			expectFull := func() {
				t.Helper()
				expectNoPin(func() {
					expectErr(t, "DRM USERPTR at limit", drmAlloc(ps), linuxerr.ENOMEM)
					expectErr(t, "KFD USERPTR at limit", kfdAlloc(addr, ps), linuxerr.ENOMEM)
				})
			}

			switch name {
			case "oversized and unaligned":
				expectNoPin(func() {
					expectErr(t, "oversized DRM USERPTR", drmAlloc(2*ps), linuxerr.ENOMEM)
					expectErr(t, "oversized KFD USERPTR", kfdAlloc(addr, 2*ps), linuxerr.ENOMEM)
					expectErr(t, "unaligned KFD USERPTR spanning two pages", kfdAlloc(addr+ps-2, 4), linuxerr.ENOMEM)
					expectErr(t, "invalid DRM USERPTR length", drmAlloc(maxMirrorLen+ps), linuxerr.EINVAL)
					expectErr(t, "invalid KFD USERPTR length", kfdAlloc(addr, maxMirrorLen+1), linuxerr.EINVAL)
				})
				e.checkUserptrStats(0, 0, 0)
			case "cumulative live allocations":
				drmHandle, _ := e.userptr(render, 0)
				kfdHandle := newKFD()
				e.checkUserptrStats(2*ps, 0, 0)
				expectFull()
				expectErr(t, "GEM_CLOSE", e.gemClose(render, drmHandle), nil)
				e.checkUserptrStats(ps, 0, 0)
				drmHandle, _ = e.userptr(render, 0)
				freeKFD(kfdHandle)
				e.checkUserptrStats(ps, 0, 0)
				kfdHandle = newKFD()
				e.checkUserptrStats(2*ps, 0, 0)
				freeKFD(kfdHandle)
				expectErr(t, "GEM_CLOSE", e.gemClose(render, drmHandle), nil)
				e.checkUserptrStats(0, 0, 0)
			case "rollback":
				e.userptr(render, 1)
				e.guest.readOnly = true
				expectErr(t, "DRM mirror failure", drmAlloc(ps), linuxerr.EFAULT)
				e.checkUserptrStats(ps, 0, 0)
				expectErr(t, "KFD mirror failure", kfdAlloc(addr, ps), linuxerr.EFAULT)
				e.checkUserptrStats(ps, 0, 0)
				e.guest.readOnly = false
				e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR] = unix.ENOMEM
				expectErr(t, "DRM host failure", drmAlloc(ps), linuxerr.ENOMEM)
				e.checkUserptrStats(ps, 0, 0)
				e.host.failNext[amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU] = unix.ENOMEM
				expectErr(t, "KFD host failure", kfdAlloc(addr, ps), linuxerr.ENOMEM)
				e.checkUserptrStats(ps, 0, 0)
				if _, _, pinned, _, _ := e.mops.stats(); pinned != 1 {
					t.Errorf("pinned pages after rollback = %d, want 1", pinned)
				}
			case "partial quarantine":
				h, busy := e.userptr(render, 0)
				_, idle := e.userptr(render, 1)
				fake.rules[h] = &fakeWaitRule{forever: true}
				e.closeFD(guestFD)
				defer busy.Release(e.ctx)
				delete(fake.rules, h)
				if busy.Released() || !idle.Released() {
					t.Errorf("mirror release: busy = %t, idle = %t", busy.Released(), idle.Released())
				}
				e.checkUserptrStats(ps, ps, 1)
				_, render = e.openRender(minorA)
				drmHandle, _ := e.userptr(render, 1)
				expectFull()
				expectErr(t, "GEM_CLOSE", e.gemClose(render, drmHandle), nil)
				e.checkUserptrStats(ps, ps, 1)
				kfdHandle := newKFD()
				expectFull()
				freeKFD(kfdHandle)
				e.checkUserptrStats(ps, ps, 1)
			}
		})
	}
}
