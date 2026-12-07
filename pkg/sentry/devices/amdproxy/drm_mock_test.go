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
	"runtime"
	"sort"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
)

// This file implements the amdgpu DRM render node part of mockHost.

// mockGEM is a buffer object in the mock amdgpu driver. It may be shared by
// several DRM files (through dma-bufs).
type mockGEM struct {
	size    uint64
	domains uint64
	flags   uint64
	// userptr is the (sentry) address registered by GEM_USERPTR.
	userptr     uint64
	userptrSize uint64
	// userptrByte is the first byte read through userptr at registration.
	userptrByte byte
	metadata    amdgpu.DRMAmdgpuGemMetadataData
	// vaMappings maps GPU VAs to mapping sizes.
	vaMappings map[uint64]uint64
	// busy is the number of WAIT_IDLE calls that report the BO as busy.
	busy int
	// busyUntil, if > 0, is the CLOCK_MONOTONIC timestamp (in ns) when
	// the BO becomes idle.
	busyUntil int64
	// closed is true once every handle to the BO is closed. The BO may
	// still be referenced by BO lists.
	closed bool
}

// mockSyncobj is a DRM syncobj in the mock driver.
type mockSyncobj struct {
	signaled bool
	point    uint64
	// signalAfterWaits, if > 0, is the number of waits after which the
	// syncobj becomes signaled.
	signalAfterWaits int
}

// mockCS records one AMDGPU_CS submission as seen by the mock host.
type mockCS struct {
	ctxID      uint32
	listHandle uint32
	// listBOs are the members of the BO list.
	listBOs       []*mockGEM
	chunkIDs      []uint32
	ibIPs         []uint32
	boHandles     []uint32
	inputSyncobjs []uint32
	syncOut       []uint32
	tlWait        []amdgpu.DRMAmdgpuCsChunkSyncobj
	tlSignal      []amdgpu.DRMAmdgpuCsChunkSyncobj
	deps          []amdgpu.DRMAmdgpuCsChunkDep
	shadow        *amdgpu.DRMAmdgpuCsChunkCpGfxShadow
	fence         *amdgpu.DRMAmdgpuCsChunkFence
}

// mockUserq is a user queue in the mock driver.
type mockUserq struct {
	in  amdgpu.DRMAmdgpuUserqIn
	mqd []uint64
}

// mockDRM is the state of a mock host render node FD (a drm_file).
type mockDRM struct {
	nextHandle uint32
	gems       map[uint32]*mockGEM
	nextCtx    uint32
	ctxs       map[uint32]bool
	nextList   uint32
	// boLists hold references to their members (which, like Linux's
	// amdgpu_bo_list, outlive the members' handles).
	boLists     map[uint32][]*mockGEM
	nextSyncobj uint32
	syncobjs    map[uint32]*mockSyncobj
	nextQueue   uint32
	userqs      map[uint32]*mockUserq
	seq         uint64
	clientName  string
	// csBusy and fencesBusy are the number of WAIT_CS and WAIT_FENCES calls
	// that time out.
	csBusy     int
	fencesBusy int
	// userqFences is the number of fences returned by USERQ_WAIT.
	userqFences int

	// vaHook, if not nil, is called (without the mock host's mu) by every
	// GEM_VA, e.g. to block like a wait for input fences.
	vaHook func()
	// csHook, if not nil, is called (without the mock host's mu) by every
	// CS before it resolves any handle, e.g. to block like a wait for
	// dependencies. The submission then resolves its handles and BO list
	// against the state at that time.
	csHook func()
	// waitIdleHook runs without the mock host mutex during GEM_WAIT_IDLE.
	waitIdleHook func()

	lastCS          *mockCS
	lastVA          amdgpu.DRMAmdgpuGemVA
	lastVAFences    []uint32
	lastVASize      uint32
	lastPrimeFlags  uint32
	lastWaitTimeout []int64
	lastIdleTimeout []uint64
	lastSignal      *amdgpu.DRMAmdgpuUserqSignal
	lastWait        *amdgpu.DRMAmdgpuUserqWait
}

// mockDRMCall is one render node ioctl received by the mock host.
type mockDRMCall struct {
	nr   uint32
	size uint32
}

func newMockDRM() *mockDRM {
	return &mockDRM{
		nextHandle:  1,
		gems:        make(map[uint32]*mockGEM),
		nextCtx:     1,
		ctxs:        make(map[uint32]bool),
		nextList:    1,
		boLists:     make(map[uint32][]*mockGEM),
		nextSyncobj: 1,
		syncobjs:    make(map[uint32]*mockSyncobj),
		nextQueue:   1,
		userqs:      make(map[uint32]*mockUserq),
		userqFences: 2,
	}
}

func (d *mockDRM) addGEM(g *mockGEM) uint32 {
	h := d.nextHandle
	d.nextHandle++
	if g.vaMappings == nil {
		g.vaMappings = make(map[uint64]uint64)
	}
	d.gems[h] = g
	return h
}

func (d *mockDRM) addSyncobj(s *mockSyncobj) uint32 {
	h := d.nextSyncobj
	d.nextSyncobj++
	d.syncobjs[h] = s
	return h
}

// mockMmapOffset is the DRM fake offset of a mock GEM handle.
func mockMmapOffset(handle uint32) uint64 {
	return 0x10000000000 + uint64(handle)<<24
}

// kfdDomains returns the amdgpu domains of a KFD allocation with flags.
func kfdDomains(flags uint32) uint64 {
	switch {
	case flags&amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM != 0:
		return amdgpu.AMDGPU_GEM_DOMAIN_VRAM
	case flags&amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT != 0:
		return amdgpu.AMDGPU_GEM_DOMAIN_GTT
	default:
		return amdgpu.AMDGPU_GEM_DOMAIN_CPU
	}
}

// mockDevInfo is the AMDGPU_INFO_DEV_INFO reported by the mock host.
var mockDevInfo = amdgpu.DRMAmdgpuInfoDevice{
	DeviceID:          0x1586,
	Family:            amdgpu.AMDGPU_FAMILY_GC_11_5_0,
	NumShaderEngines:  2,
	VirtualAddressMax: 1 << 47,
	UserqIPMask:       1<<amdgpu.AMDGPU_HW_IP_GFX | 1<<amdgpu.AMDGPU_HW_IP_COMPUTE | 1<<amdgpu.AMDGPU_HW_IP_DMA,
}

// mockHWIPInfo is the AMDGPU_INFO_HW_IP_INFO reported by the mock host.
var mockHWIPInfo = amdgpu.DRMAmdgpuInfoHWIP{
	HWIPVersionMajor: 11,
	HWIPVersionMinor: 5,
	AvailableRings:   1,
	UserqNumSlots:    8,
}

// marshalled returns the marshalled bytes of m.
func marshalled(m interface {
	SizeBytes() int
	MarshalUnsafe([]byte) []byte
}) []byte {
	buf := make([]byte, m.SizeBytes())
	m.MarshalUnsafe(buf)
	return buf
}

// copyDRMField emulates Linux's drm_copy_field().
func (h *mockHost) copyDRMField(ptr amdgpu.P64, l *uint64, value string) {
	n := min(uint64(len(value)), *l)
	*l = uint64(len(value))
	if n != 0 && ptr != 0 {
		h.checkPtr("drm field", uint64(ptr))
		copy(sliceAt[byte](uintptr(ptr), int(n)), value)
	}
}

// drmKernelIoctlLocked emulates Linux's drm_ioctl(), which copies the
// IOC_SIZE(cmd)-byte prefix of the argument into a zeroed kernel struct of
// the driver's (canonical) size, and copies the same prefix back for
// _IOR requests. A host command that encodes a smaller size than the struct
// that amdproxy filled in thus truncates it.
func (h *mockHost) drmKernelIoctlLocked(f *mockFile, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	if arg < minGuestPtr {
		return h.drmIoctlLocked(f, cmd, arg)
	}
	size := int(linux.IOC_SIZE(cmd))
	ksize := size
	if spec, ok := drmIoctls[linux.IOC_NR(cmd)]; ok {
		ksize = max(ksize, int(linux.IOC_SIZE(spec.cmd)))
	}
	kdata := newStaging[uint64]((ksize + 7) / 8)
	kbuf := sliceAt[byte](uintptr(stagingAddr(kdata)), len(kdata)*8)
	dir := cmd >> linux.IOC_DIRSHIFT
	if dir&linux.IOC_WRITE != 0 {
		copy(kbuf, sliceAt[byte](arg, size))
	}
	n, errno := h.drmIoctlLocked(f, cmd, uintptr(stagingAddr(kdata)))
	if dir&linux.IOC_READ != 0 {
		copy(sliceAt[byte](arg, size), kbuf[:size])
	}
	runtime.KeepAlive(kdata)
	return n, errno
}

func (h *mockHost) drmIoctlLocked(f *mockFile, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	d := f.drm
	nr := linux.IOC_NR(cmd)
	size := linux.IOC_SIZE(cmd)
	h.drmCalls = append(h.drmCalls, mockDRMCall{nr: nr, size: size})
	if arg < minGuestPtr {
		h.t.Errorf("mock host: DRM ioctl %#x argument %#x is a guest pointer", cmd, arg)
		return 0, unix.EFAULT
	}
	switch nr {
	case linux.IOC_NR(amdgpu.DRM_IOCTL_VERSION):
		a := ptrAt[amdgpu.DRMVersion](arg)
		a.VersionMajor, a.VersionMinor, a.VersionPatchlevel = 3, 64, 0
		h.copyDRMField(a.Name, &a.NameLen, "amdgpu")
		h.copyDRMField(a.Date, &a.DateLen, "20150101")
		h.copyDRMField(a.Desc, &a.DescLen, "AMD GPU")
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_GET_UNIQUE):
		a := ptrAt[amdgpu.DRMUnique](arg)
		const unique = "pci:0000:c3:00.0"
		if a.UniqueLen >= uint64(len(unique)) {
			h.checkPtr("unique", uint64(a.Unique))
			copy(sliceAt[byte](uintptr(a.Unique), len(unique)), unique)
		}
		a.UniqueLen = uint64(len(unique))
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_GET_CAP):
		ptrAt[amdgpu.DRMGetCap](arg).Value = 1
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SET_CLIENT_NAME):
		a := ptrAt[amdgpu.DRMSetClientName](arg)
		if a.NameLen == 0 {
			d.clientName = ""
			return 0, 0
		}
		h.checkPtr("client name", uint64(a.Name))
		name := sliceAt[byte](uintptr(a.Name), int(a.NameLen)+1)
		i := bytes.IndexByte(name, 0)
		if i < 0 {
			return 0, unix.EINVAL
		}
		d.clientName = string(name[:i])
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_GEM_CLOSE):
		a := ptrAt[amdgpu.DRMGEMClose](arg)
		g := d.gems[a.Handle]
		if g == nil {
			return 0, unix.EINVAL
		}
		delete(d.gems, a.Handle)
		g.closed = true
		for _, other := range d.gems {
			if other == g {
				g.closed = false
			}
		}
		h.log.add("drm:gem_close:%d", a.Handle)
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE):
		a := ptrAt[amdgpu.DRMGEMChangeHandle](arg)
		g := d.gems[a.Handle]
		if g == nil {
			return 0, unix.ENOENT
		}
		if d.gems[a.NewHandle] != nil {
			return 0, unix.EBUSY
		}
		delete(d.gems, a.Handle)
		d.gems[a.NewHandle] = g
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD):
		a := ptrAt[amdgpu.DRMPrimeHandle](arg)
		g := d.gems[a.Handle]
		if g == nil {
			return 0, unix.ENOENT
		}
		d.lastPrimeFlags = a.Flags
		a.FD = h.newFDLocked(&mockFile{kind: "dmabuf", gem: g, gemOwner: d})
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE):
		a := ptrAt[amdgpu.DRMPrimeHandle](arg)
		df := h.files[a.FD]
		if df == nil || df.kind != "dmabuf" || df.gem == nil {
			return 0, unix.EINVAL
		}
		for handle, g := range d.gems {
			if g == df.gem {
				a.Handle = handle
				return 0, 0
			}
		}
		a.Handle = d.addGEM(df.gem)
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_CREATE):
		a := ptrAt[amdgpu.DRMSyncobjCreate](arg)
		a.Handle = d.addSyncobj(&mockSyncobj{signaled: a.Flags&amdgpu.DRM_SYNCOBJ_CREATE_SIGNALED != 0})
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY):
		a := ptrAt[amdgpu.DRMSyncobjDestroy](arg)
		if d.syncobjs[a.Handle] == nil {
			return 0, unix.EINVAL
		}
		delete(d.syncobjs, a.Handle)
		h.log.add("drm:syncobj_destroy:%d", a.Handle)
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD):
		a := ptrAt[amdgpu.DRMSyncobjHandle](arg)
		s := d.syncobjs[a.Handle]
		if s == nil {
			return 0, unix.ENOENT
		}
		if a.Flags&amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE != 0 {
			a.FD = h.newFDLocked(&mockFile{kind: "sync", name: "syncobj"})
		} else {
			a.FD = h.newFDLocked(&mockFile{kind: "syncobj", syncobj: s})
		}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE):
		a := ptrAt[amdgpu.DRMSyncobjHandle](arg)
		sf := h.files[a.FD]
		if a.Flags&amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE != 0 {
			if sf == nil || sf.kind != "sync" {
				return 0, unix.EINVAL
			}
			s := d.syncobjs[a.Handle]
			if s == nil {
				return 0, unix.ENOENT
			}
			s.signaled = true
			return 0, 0
		}
		if sf == nil || sf.kind != "syncobj" {
			return 0, unix.EINVAL
		}
		a.Handle = d.addSyncobj(sf.syncobj)
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_RESET), linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL):
		a := ptrAt[amdgpu.DRMSyncobjArray](arg)
		h.checkPtr("syncobj handles", uint64(a.Handles))
		for _, handle := range sliceAt[uint32](uintptr(a.Handles), int(a.CountHandles)) {
			s := d.syncobjs[handle]
			if s == nil {
				return 0, unix.ENOENT
			}
			s.signaled = nr == linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL)
		}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_QUERY), linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL):
		a := ptrAt[amdgpu.DRMSyncobjTimelineArray](arg)
		h.checkPtr("syncobj handles", uint64(a.Handles))
		h.checkPtr("syncobj points", uint64(a.Points))
		handles := sliceAt[uint32](uintptr(a.Handles), int(a.CountHandles))
		points := sliceAt[uint64](uintptr(a.Points), int(a.CountHandles))
		for i, handle := range handles {
			s := d.syncobjs[handle]
			if s == nil {
				return 0, unix.ENOENT
			}
			if nr == linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_QUERY) {
				points[i] = s.point
			} else {
				s.point = points[i]
				s.signaled = true
			}
		}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_TRANSFER):
		a := ptrAt[amdgpu.DRMSyncobjTransfer](arg)
		src, dst := d.syncobjs[a.SrcHandle], d.syncobjs[a.DstHandle]
		if src == nil || dst == nil {
			return 0, unix.ENOENT
		}
		dst.signaled = src.signaled
		dst.point = a.DstPoint
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_WAIT), linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT):
		var handles []uint32
		var points []uint64
		var timeout int64
		var flags uint32
		var first *uint32
		if nr == linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_WAIT) {
			a := ptrAt[amdgpu.DRMSyncobjWait](arg)
			h.checkPtr("wait handles", uint64(a.Handles))
			handles = sliceAt[uint32](uintptr(a.Handles), int(a.CountHandles))
			timeout, flags, first = a.TimeoutNsec, a.Flags, &a.FirstSignaled
		} else {
			a := ptrAt[amdgpu.DRMSyncobjTimelineWait](arg)
			h.checkPtr("wait handles", uint64(a.Handles))
			h.checkPtr("wait points", uint64(a.Points))
			handles = sliceAt[uint32](uintptr(a.Handles), int(a.CountHandles))
			points = sliceAt[uint64](uintptr(a.Points), int(a.CountHandles))
			timeout, flags, first = a.TimeoutNsec, a.Flags, &a.FirstSignaled
		}
		d.lastWaitTimeout = append(d.lastWaitTimeout, timeout)
		all := flags&amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_ALL != 0
		signaled := 0
		*first = ^uint32(0)
		for i, handle := range handles {
			s := d.syncobjs[handle]
			if s == nil {
				return 0, unix.EINVAL
			}
			if s.signalAfterWaits > 0 {
				s.signalAfterWaits--
				if s.signalAfterWaits == 0 {
					s.signaled = true
				}
			}
			ok := s.signaled
			if points != nil {
				ok = ok && s.point >= points[i]
			}
			if ok {
				signaled++
				if *first == ^uint32(0) {
					*first = uint32(i)
				}
			}
		}
		if (all && signaled == len(handles)) || (!all && signaled != 0) {
			return 0, 0
		}
		if timeout > h.clock {
			h.clock = timeout
		}
		return 0, unix.ETIME

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE):
		a := ptrAt[amdgpu.UnionDRMAmdgpuGemCreate](arg)
		in := *a.In()
		if in.Domains&^amdgpu.AMDGPU_GEM_DOMAIN_MASK != 0 {
			return 0, unix.EINVAL
		}
		*a = amdgpu.UnionDRMAmdgpuGemCreate{}
		a.Out().Handle = d.addGEM(&mockGEM{size: in.BOSize, domains: in.Domains, flags: in.DomainFlags})
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP):
		a := ptrAt[amdgpu.UnionDRMAmdgpuGemMmap](arg)
		handle := a.In().Handle
		if d.gems[handle] == nil {
			return 0, unix.ENOENT
		}
		a.Out().AddrPtr = mockMmapOffset(handle)
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR):
		a := ptrAt[amdgpu.DRMAmdgpuGemUserptr](arg)
		g := &mockGEM{size: a.Size, domains: amdgpu.AMDGPU_GEM_DOMAIN_CPU, userptr: uint64(a.Addr), userptrSize: a.Size}
		// Access the memory like the GPU would: read the first byte, and
		// write the second if writable.
		g.userptrByte = *ptrAt[byte](uintptr(a.Addr))
		if a.Flags&amdgpu.AMDGPU_GEM_USERPTR_READONLY == 0 {
			*ptrAt[byte](uintptr(a.Addr) + 1) = 0xa5
		}
		a.Handle = d.addGEM(g)
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE):
		a := ptrAt[amdgpu.UnionDRMAmdgpuGemWaitIdle](arg)
		in := *a.In()
		if hook := d.waitIdleHook; hook != nil {
			h.mu.Unlock()
			hook()
			h.mu.Lock()
		}
		g := d.gems[in.Handle]
		if g == nil {
			return 0, unix.ENOENT
		}
		d.lastIdleTimeout = append(d.lastIdleTimeout, in.Timeout)
		h.log.add("drm:wait_idle:%d", in.Handle)
		*a = amdgpu.UnionDRMAmdgpuGemWaitIdle{}
		if g.busyUntil > 0 {
			if int64(in.Timeout) < 0 || h.clock >= g.busyUntil || uint64(g.busyUntil) <= in.Timeout {
				if g.busyUntil > h.clock {
					h.clock = g.busyUntil
				}
				g.busyUntil = 0
			} else {
				if int64(in.Timeout) > h.clock {
					h.clock = int64(in.Timeout)
				}
				a.Out().Status = 1
			}
		} else {
			if int64(in.Timeout) < 0 {
				// An infinite wait blocks until the BO is idle.
				g.busy = 0
			}
			if g.busy > 0 {
				g.busy--
				if int64(in.Timeout) > h.clock {
					h.clock = int64(in.Timeout)
				}
				a.Out().Status = 1
			}
		}
		a.Out().Domain = uint32(g.domains)
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS):
		a := ptrAt[amdgpu.UnionDRMAmdgpuWaitCS](arg)
		in := *a.In()
		if !d.ctxs[in.CtxID] {
			return 0, unix.EINVAL
		}
		d.lastIdleTimeout = append(d.lastIdleTimeout, in.Timeout)
		*a = amdgpu.UnionDRMAmdgpuWaitCS{}
		if d.csBusy > 0 {
			d.csBusy--
			if int64(in.Timeout) > h.clock {
				h.clock = int64(in.Timeout)
			}
			a.Out().Status = 1
		}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES):
		a := ptrAt[amdgpu.UnionDRMAmdgpuWaitFences](arg)
		in := *a.In()
		h.checkPtr("fences", uint64(in.Fences))
		for _, fence := range sliceAt[amdgpu.DRMAmdgpuFence](uintptr(in.Fences), int(in.FenceCount)) {
			if !d.ctxs[fence.CtxID] {
				return 0, unix.EINVAL
			}
		}
		d.lastIdleTimeout = append(d.lastIdleTimeout, in.TimeoutNS)
		*a = amdgpu.UnionDRMAmdgpuWaitFences{}
		if d.fencesBusy > 0 {
			d.fencesBusy--
			if int64(in.TimeoutNS) > h.clock {
				h.clock = int64(in.TimeoutNS)
			}
			return 0, 0
		}
		a.Out().Status = 1
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_VA):
		a := ptrAt[amdgpu.DRMAmdgpuGemVA](arg)
		d.lastVA = *a
		d.lastVASize = size
		d.lastVAFences = nil
		// GEM_VA is _IOW: anything the host writes must not reach the guest.
		defer func() { a.Pad = 0xdead }()
		if d.vaHook != nil {
			hook := d.vaHook
			h.mu.Unlock()
			hook()
			h.mu.Lock()
		}
		if a.NumSyncobjHandles != 0 {
			h.checkPtr("input_fence_syncobj_handles", uint64(a.InputFenceSyncobjHandles))
			d.lastVAFences = append([]uint32(nil), sliceAt[uint32](uintptr(a.InputFenceSyncobjHandles), int(a.NumSyncobjHandles))...)
		}
		if a.Operation == amdgpu.AMDGPU_VA_OP_CLEAR || a.Flags&amdgpu.AMDGPU_VM_PAGE_PRT != 0 {
			return 0, 0
		}
		g := d.gems[a.Handle]
		if g == nil {
			return 0, unix.ENOENT
		}
		switch a.Operation {
		case amdgpu.AMDGPU_VA_OP_MAP, amdgpu.AMDGPU_VA_OP_REPLACE:
			g.vaMappings[a.VAAddress] = a.MapSize
		case amdgpu.AMDGPU_VA_OP_UNMAP:
			delete(g.vaMappings, a.VAAddress)
		}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA):
		a := ptrAt[amdgpu.DRMAmdgpuGemMetadata](arg)
		g := d.gems[a.Handle]
		if g == nil {
			return 0, unix.ENOENT
		}
		if a.Op == amdgpu.AMDGPU_GEM_METADATA_OP_SET_METADATA {
			g.metadata = a.Data
		} else {
			a.Data = g.metadata
		}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_OP):
		a := ptrAt[amdgpu.DRMAmdgpuGemOp](arg)
		g := d.gems[a.Handle]
		if g == nil {
			return 0, unix.ENOENT
		}
		switch a.Op {
		case amdgpu.AMDGPU_GEM_OP_GET_GEM_CREATE_INFO:
			h.checkPtr("gem create info", a.Value)
			*ptrAt[amdgpu.DRMAmdgpuGemCreateIn](uintptr(a.Value)) = amdgpu.DRMAmdgpuGemCreateIn{BOSize: g.size, Alignment: 4096, Domains: g.domains, DomainFlags: g.flags}
		case amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT:
			g.domains = a.Value
		case amdgpu.AMDGPU_GEM_OP_GET_MAPPING_INFO:
			mappedAddrs := sortedKeys(g.vaMappings)
			if len(mappedAddrs) != 0 && uint32(len(mappedAddrs)) <= a.NumEntries {
				h.checkPtr("gem vm entries", a.Value)
				entries := sliceAt[amdgpu.DRMAmdgpuGemVMEntry](uintptr(a.Value), len(mappedAddrs))
				for i, va := range mappedAddrs {
					entries[i] = amdgpu.DRMAmdgpuGemVMEntry{Addr: va, Size: g.vaMappings[va]}
				}
			}
			a.NumEntries = uint32(len(mappedAddrs))
		default:
			return 0, unix.EINVAL
		}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES):
		a := ptrAt[amdgpu.DRMAmdgpuGemListHandles](arg)
		handles := sortedKeys(d.gems)
		if a.NumEntries < uint32(len(handles)) {
			a.NumEntries = uint32(len(handles))
			return 0, 0
		}
		h.checkPtr("list handles entries", uint64(a.Entries))
		entries := sliceAt[amdgpu.DRMAmdgpuGemListHandlesEntry](uintptr(a.Entries), len(handles))
		for i, handle := range handles {
			g := d.gems[handle]
			entries[i] = amdgpu.DRMAmdgpuGemListHandlesEntry{GemHandle: handle, Size: g.size, PreferredDomains: g.domains, AllocFlags: g.flags}
		}
		a.NumEntries = uint32(len(handles))
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_CTX):
		a := ptrAt[amdgpu.UnionDRMAmdgpuCtx](arg)
		in := *a.In()
		switch in.Op {
		case amdgpu.AMDGPU_CTX_OP_ALLOC_CTX:
			id := d.nextCtx
			d.nextCtx++
			d.ctxs[id] = true
			*a = amdgpu.UnionDRMAmdgpuCtx{}
			a.Out().Alloc().CtxID = id
			return 0, 0
		case amdgpu.AMDGPU_CTX_OP_FREE_CTX:
			if !d.ctxs[in.CtxID] {
				return 0, unix.EINVAL
			}
			delete(d.ctxs, in.CtxID)
			h.log.add("drm:ctx_free:%d", in.CtxID)
			return 0, 0
		default:
			if !d.ctxs[in.CtxID] {
				return 0, unix.EINVAL
			}
			*a = amdgpu.UnionDRMAmdgpuCtx{}
			a.Out().State().Hangs = 0
			return 0, 0
		}

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_BO_LIST):
		a := ptrAt[amdgpu.UnionDRMAmdgpuBoList](arg)
		in := *a.In()
		switch in.Operation {
		case amdgpu.AMDGPU_BO_LIST_OP_CREATE, amdgpu.AMDGPU_BO_LIST_OP_UPDATE:
			var bos []*mockGEM
			if in.BONumber != 0 {
				h.checkPtr("bo_info_ptr", uint64(in.BOInfoPtr))
				for _, e := range sliceAt[amdgpu.DRMAmdgpuBoListEntry](uintptr(in.BOInfoPtr), int(in.BONumber)) {
					g := d.gems[e.BOHandle]
					if g == nil {
						return 0, unix.ENOENT
					}
					bos = append(bos, g)
				}
			}
			id := in.ListHandle
			if in.Operation == amdgpu.AMDGPU_BO_LIST_OP_CREATE {
				id = d.nextList
				d.nextList++
			} else if _, ok := d.boLists[id]; !ok {
				return 0, unix.ENOENT
			}
			d.boLists[id] = bos
			a.Out().ListHandle = id
			return 0, 0
		case amdgpu.AMDGPU_BO_LIST_OP_DESTROY:
			if _, ok := d.boLists[in.ListHandle]; !ok {
				return 0, unix.ENOENT
			}
			delete(d.boLists, in.ListHandle)
			h.log.add("drm:bo_list_destroy:%d", in.ListHandle)
			return 0, 0
		}
		return 0, unix.EINVAL

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_CS):
		return h.drmCSLocked(d, ptrAt[amdgpu.UnionDRMAmdgpuCs](arg))

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_INFO):
		return h.drmInfoLocked(d, ptrAt[amdgpu.DRMAmdgpuInfo](arg))

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_VM):
		a := ptrAt[amdgpu.UnionDRMAmdgpuVM](arg)
		*a = amdgpu.UnionDRMAmdgpuVM{}
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE):
		a := ptrAt[amdgpu.UnionDRMAmdgpuFenceToHandle](arg)
		in := *a.In()
		if !d.ctxs[in.Fence.CtxID] {
			return 0, unix.EINVAL
		}
		var out uint32
		switch in.What {
		case amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ:
			out = d.addSyncobj(&mockSyncobj{signaled: true})
		case amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ_FD:
			out = uint32(h.newFDLocked(&mockFile{kind: "syncobj", syncobj: &mockSyncobj{signaled: true}}))
		case amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD:
			out = uint32(h.newFDLocked(&mockFile{kind: "sync", name: "fence"}))
		default:
			return 0, unix.EINVAL
		}
		*a = amdgpu.UnionDRMAmdgpuFenceToHandle{}
		a.Out().Handle = out
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_USERQ):
		a := ptrAt[amdgpu.UnionDRMAmdgpuUserq](arg)
		in := *a.In()
		switch in.Op {
		case amdgpu.AMDGPU_USERQ_OP_CREATE:
			db := d.gems[in.DoorbellHandle]
			if db == nil || db.domains&amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL == 0 {
				return 0, unix.EINVAL
			}
			h.checkPtr("mqd", uint64(in.MQD))
			q := &mockUserq{in: in, mqd: append([]uint64(nil), sliceAt[uint64](uintptr(in.MQD), int(in.MQDSize/8))...)}
			id := d.nextQueue
			d.nextQueue++
			d.userqs[id] = q
			a.Out().QueueID = id
			return 0, 0
		case amdgpu.AMDGPU_USERQ_OP_FREE:
			if d.userqs[in.QueueID] == nil {
				return 0, unix.ENOENT
			}
			delete(d.userqs, in.QueueID)
			h.log.add("drm:userq_free:%d", in.QueueID)
			return 0, 0
		}
		return 0, unix.EINVAL

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL):
		a := ptrAt[amdgpu.DRMAmdgpuUserqSignal](arg)
		if d.userqs[a.QueueID] == nil {
			return 0, unix.ENOENT
		}
		for _, p := range []amdgpu.P64{a.SyncobjHandles, a.SyncobjPoints, a.BOReadHandles, a.BOWriteHandles} {
			h.checkPtr("userq signal array", uint64(p))
		}
		for _, handle := range sliceAt[uint32](uintptr(a.SyncobjHandles), int(a.NumSyncobjHandles)) {
			s := d.syncobjs[handle]
			if s == nil {
				return 0, unix.ENOENT
			}
			s.signaled = true
		}
		sig := *a
		d.lastSignal = &sig
		return 0, 0

	case linux.IOC_NR(amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT):
		a := ptrAt[amdgpu.DRMAmdgpuUserqWait](arg)
		if d.userqs[a.WaitqID] == nil {
			return 0, unix.ENOENT
		}
		for _, p := range []amdgpu.P64{a.SyncobjHandles, a.SyncobjTimelineHandles, a.SyncobjTimelinePoints, a.BOReadHandles, a.BOWriteHandles, a.OutFences} {
			h.checkPtr("userq wait array", uint64(p))
		}
		w := *a
		d.lastWait = &w
		if a.NumFences == 0 {
			a.NumFences = uint16(d.userqFences)
			return 0, 0
		}
		if int(a.NumFences) < d.userqFences {
			return 0, unix.EINVAL
		}
		fences := sliceAt[amdgpu.DRMAmdgpuUserqFenceInfo](uintptr(a.OutFences), d.userqFences)
		for i := range fences {
			fences[i] = amdgpu.DRMAmdgpuUserqFenceInfo{VA: 0x800000001000 + uint64(i)*8, Value: uint64(i) + 10}
		}
		a.NumFences = uint16(d.userqFences)
		return 0, 0
	}
	h.t.Errorf("mock host: unexpected render node ioctl %#x", cmd)
	return 0, unix.ENOTTY
}

func (h *mockHost) drmCSLocked(d *mockDRM, a *amdgpu.UnionDRMAmdgpuCs) (uintptr, unix.Errno) {
	if d.csHook != nil {
		hook := d.csHook
		h.mu.Unlock()
		hook()
		h.mu.Lock()
	}
	in := *a.In()
	if !d.ctxs[in.CtxID] {
		return 0, unix.EINVAL
	}
	h.checkPtr("cs chunks", uint64(in.Chunks))
	cs := &mockCS{ctxID: in.CtxID, listHandle: in.BOListHandle}
	if in.BOListHandle != 0 {
		bos, ok := d.boLists[in.BOListHandle]
		if !ok {
			return 0, unix.ENOENT
		}
		for _, g := range bos {
			// Linux would (re)validate the userptr's pages at its sentry
			// address. That is only safe while amdproxy still holds them,
			// which it ensures by keeping the handle open.
			if g.userptr != 0 && g.closed {
				h.t.Errorf("mock host: CS uses BO list %d with a userptr BO whose handles were all closed", in.BOListHandle)
			}
		}
		cs.listBOs = bos
	}
	for _, p := range sliceAt[uint64](uintptr(in.Chunks), int(in.NumChunks)) {
		h.checkPtr("cs chunk", p)
		chunk := ptrAt[amdgpu.DRMAmdgpuCsChunk](uintptr(p))
		h.checkPtr("cs chunk data", uint64(chunk.ChunkData))
		data := uintptr(chunk.ChunkData)
		nbytes := int(chunk.LengthDW) * 4
		cs.chunkIDs = append(cs.chunkIDs, chunk.ChunkID)
		switch chunk.ChunkID {
		case amdgpu.AMDGPU_CHUNK_ID_IB:
			cs.ibIPs = append(cs.ibIPs, ptrAt[amdgpu.DRMAmdgpuCsChunkIB](data).IPType)
		case amdgpu.AMDGPU_CHUNK_ID_FENCE:
			f := *ptrAt[amdgpu.DRMAmdgpuCsChunkFence](data)
			cs.fence = &f
		case amdgpu.AMDGPU_CHUNK_ID_DEPENDENCIES, amdgpu.AMDGPU_CHUNK_ID_SCHEDULED_DEPENDENCIES:
			cs.deps = append(cs.deps, sliceAt[amdgpu.DRMAmdgpuCsChunkDep](data, nbytes/24)...)
		case amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_IN, amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_OUT:
			for _, sem := range sliceAt[amdgpu.DRMAmdgpuCsChunkSem](data, nbytes/4) {
				s := d.syncobjs[sem.Handle]
				if s == nil {
					return 0, unix.EINVAL
				}
				if chunk.ChunkID == amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_OUT {
					s.signaled = true
					cs.syncOut = append(cs.syncOut, sem.Handle)
				} else {
					cs.inputSyncobjs = append(cs.inputSyncobjs, sem.Handle)
				}
			}
		case amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_WAIT, amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL:
			for _, so := range sliceAt[amdgpu.DRMAmdgpuCsChunkSyncobj](data, nbytes/16) {
				s := d.syncobjs[so.Handle]
				if s == nil {
					return 0, unix.EINVAL
				}
				if chunk.ChunkID == amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL {
					s.signaled = true
					s.point = so.Point
					cs.tlSignal = append(cs.tlSignal, so)
				} else {
					cs.tlWait = append(cs.tlWait, so)
				}
			}
		case amdgpu.AMDGPU_CHUNK_ID_BO_HANDLES:
			list := ptrAt[amdgpu.DRMAmdgpuBoListIn](data)
			h.checkPtr("cs bo_info_ptr", uint64(list.BOInfoPtr))
			for _, e := range sliceAt[amdgpu.DRMAmdgpuBoListEntry](uintptr(list.BOInfoPtr), int(list.BONumber)) {
				if d.gems[e.BOHandle] == nil {
					return 0, unix.ENOENT
				}
				cs.boHandles = append(cs.boHandles, e.BOHandle)
			}
		case amdgpu.AMDGPU_CHUNK_ID_CP_GFX_SHADOW:
			sh := *ptrAt[amdgpu.DRMAmdgpuCsChunkCpGfxShadow](data)
			cs.shadow = &sh
		default:
			return 0, unix.EINVAL
		}
	}
	d.lastCS = cs
	d.seq++
	// Like amdgpu_cs_submit(), only write out.handle.
	a.Out().Handle = d.seq
	return 0, 0
}

func (h *mockHost) drmInfoLocked(d *mockDRM, a *amdgpu.DRMAmdgpuInfo) (uintptr, unix.Errno) {
	var result []byte
	switch a.Query {
	case amdgpu.AMDGPU_INFO_DEV_INFO:
		result = marshalled(&mockDevInfo)
	case amdgpu.AMDGPU_INFO_HW_IP_INFO:
		result = marshalled(&mockHWIPInfo)
	case amdgpu.AMDGPU_INFO_MEMORY:
		mem := amdgpu.DRMAmdgpuInfoMemory{}
		mem.VRAM.TotalHeapSize = 512 << 20
		mem.GTT.TotalHeapSize = 96 << 30
		result = marshalled(&mem)
	case amdgpu.AMDGPU_INFO_UQ_FW_AREAS:
		var md amdgpu.DRMAmdgpuInfoUQMetadata
		md.GFX().ShadowSize, md.GFX().CSASize = 0x1000, 0x2000
		result = marshalled(&md)
	case amdgpu.AMDGPU_INFO_VIDEO_CAPS:
		var caps amdgpu.DRMAmdgpuInfoVideoCaps
		caps.CodecInfo[amdgpu.AMDGPU_INFO_VIDEO_CAPS_CODEC_IDX_AV1].Valid = 1
		result = marshalled(&caps)
	default:
		// A 32-bit value (e.g. ACCEL_WORKING, SENSOR).
		result = []byte{1, 0, 0, 0}
	}
	n := min(int(a.ReturnSize), len(result))
	if n != 0 {
		h.checkPtr("return_pointer", uint64(a.ReturnPointer))
		copy(sliceAt[byte](uintptr(a.ReturnPointer), n), result)
	}
	return 0, 0
}

// gemHandles returns the sorted GEM handles of the mock render FD hostFD.
func (h *mockHost) gemHandles(hostFD int32) []uint32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	keys := sortedKeys(h.files[hostFD].drm.gems)
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

// drm returns the mock DRM state of render FD hostFD.
func (h *mockHost) drm(hostFD int32) *mockDRM {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.files[hostFD].drm
}

// drmCallCount returns the number of render node ioctls with number nr.
func (h *mockHost) drmCallCount(nr uint32) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.drmCalls {
		if c.nr == nr {
			n++
		}
	}
	return n
}
