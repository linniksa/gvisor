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
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	gerrors "gvisor.dev/gvisor/pkg/errors"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
)

// GPUs known to the mock host. gpuHidden exists on the host but is not
// exposed to the sandbox.
const (
	gpuA        = 0x1111
	gpuB        = 0x3333
	gpuHidden   = 0x2222
	minorA      = 128
	minorB      = 129
	minorHidden = 130
)

var hostGPUMinors = map[uint32]uint32{gpuA: minorA, gpuHidden: minorHidden, gpuB: minorB}

// hostGPUOrder is the order in which the mock host reports process devices,
// interleaving the hidden GPU.
var hostGPUOrder = []uint32{gpuA, gpuHidden, gpuB}

// minGuestPtr is the bound below which the mock host considers an address
// to be a (BytesIO) guest pointer rather than a sentry staging buffer.
const minGuestPtr = 1 << 32

// mockBO is a buffer object in the mock host KFD.
type mockBO struct {
	gpuID       uint32
	flags       uint32
	size        uint64
	userptr     uint64
	userptrByte byte
	mapped      map[uint32]bool
}

// mockProc is a mock host kfd_process.
type mockProc struct {
	id           int
	secondary    bool
	nextHandle   uint32
	nextQueue    uint32
	nextEvent    uint32
	bos          map[uint64]*mockBO
	queues       map[uint32]bool
	events       map[uint32]bool
	vms          map[uint32]int32
	signalHandle uint64
}

// mockFile is a host FD in the mock driver.
type mockFile struct {
	kind    string // "kfd", "render", "dmabuf", "sync", "smi", "syncobj"
	minor   uint32
	proc    *mockProc
	gpuID   uint32 // dmabuf
	handle  uint64 // dmabuf
	smiData []byte
	written [][]byte
	name    string // sync
	// drm is the DRM state of a "render" FD.
	drm *mockDRM
	// gem is the DRM buffer object of a "dmabuf" FD exported by a render
	// FD (or imported into one), and gemOwner the render FD's DRM state.
	gem      *mockGEM
	gemOwner *mockDRM
	// syncobj is the syncobj of a "syncobj" FD.
	syncobj *mockSyncobj
}

// mockHost implements HostOps as a stateful mock KFD + amdgpu DRM +
// dma-buf + sync_file driver. Host FDs are real memfds, so that
// fsutil.MmapPreciseFile can close them.
type mockHost struct {
	t   *testing.T
	log *eventLog

	mu       sync.Mutex
	files    map[int32]*mockFile
	primary  *mockProc
	nextProc int
	// failNext makes the next ioctl with the given request fail.
	failNext map[uint32]unix.Errno
	// failAfter makes the next render node ioctl with the given request
	// fail after it has otherwise completed (and written its outputs).
	failAfter map[uint32]unix.Errno
	// mapFailAt, if >= 0, makes the next MAP_MEMORY_TO_GPU fail at that
	// device index (after mapping the preceding ones).
	mapFailAt int
	// waitResults are returned by successive WAIT_EVENTS calls.
	waitResults  []uint32
	waitTimeouts []uint32

	lastUserptrVA   uint64
	lastCUMask      []uint32
	lastCUMaskBits  uint32
	lastExportFlags uint32
	lastSyncFlags   uint64
	lastAcquireFD   int32
	// acquireVMHook runs without mu before ACQUIRE_VM completes.
	acquireVMHook func()

	// clock is the mock CLOCK_MONOTONIC time in nanoseconds. Wait ioctls
	// that time out advance it to their deadline.
	clock int64
	// waitNumEvents and waitForAll record num_events and wait_for_all of
	// successive WAIT_EVENTS calls.
	waitNumEvents []uint32
	waitForAll    []uint32
	// drmCalls records every render node ioctl (see drm_test.go).
	drmCalls []mockDRMCall
	// containerName is returned by Open as the name of the container on
	// whose behalf devices are opened.
	containerName string
	// syscallAllowed, if not nil, reports whether the sentry's complete
	// seccomp program permits a host syscall (see sentryFilterForTest).
	syscallAllowed syscallChecker
}

func newMockHost(t *testing.T, log *eventLog) *mockHost {
	return &mockHost{
		t:         t,
		log:       log,
		files:     make(map[int32]*mockFile),
		failNext:  make(map[uint32]unix.Errno),
		failAfter: make(map[uint32]unix.Errno),
		mapFailAt: -1,
	}
}

func (h *mockHost) newProcLocked(secondary bool) *mockProc {
	h.nextProc++
	return &mockProc{
		id:         h.nextProc,
		secondary:  secondary,
		nextHandle: 1,
		nextQueue:  1,
		nextEvent:  1,
		bos:        make(map[uint64]*mockBO),
		queues:     make(map[uint32]bool),
		events:     make(map[uint32]bool),
		vms:        make(map[uint32]int32),
	}
}

func (h *mockHost) newFDLocked(f *mockFile) int32 {
	memfd, err := unix.MemfdCreate("amdproxy-mock-"+f.kind, unix.MFD_CLOEXEC)
	if err != nil {
		h.t.Fatalf("memfd_create: %v", err)
	}
	h.files[int32(memfd)] = f
	return int32(memfd)
}

// newFile creates a host FD of the given kind outside of any ioctl.
func (h *mockHost) newFile(f *mockFile) int32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.newFDLocked(f)
}

func (h *mockHost) file(fd int32) *mockFile {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.files[fd]
}

func (h *mockHost) checkPtr(name string, p uint64) {
	if p != 0 && p < minGuestPtr {
		h.t.Errorf("mock host: %s = %#x is a guest pointer", name, p)
	}
}

// Open implements HostOps.Open.
func (h *mockHost) Open(ctx context.Context, relpath string, useDevGofer bool, flags uint32) (int32, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var f *mockFile
	switch {
	case relpath == "kfd":
		// Like Linux, every open of /dev/kfd binds the opener's primary
		// (per-mm) kfd_process, which outlives the file.
		if h.primary == nil {
			h.primary = h.newProcLocked(false)
		}
		f = &mockFile{kind: "kfd", proc: h.primary}
	case strings.HasPrefix(relpath, "dri/renderD"):
		var minor uint32
		if _, err := fmt.Sscanf(relpath, "dri/renderD%d", &minor); err != nil {
			return -1, "", unix.ENOENT
		}
		f = &mockFile{kind: "render", minor: minor, drm: newMockDRM()}
	default:
		return -1, "", unix.ENOENT
	}
	h.log.add("open:%s", relpath)
	return h.newFDLocked(f), h.containerName, nil
}

// Close implements HostOps.Close.
func (h *mockHost) Close(fd int32) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checkSyscallLocked("close", unix.SYS_CLOSE, uintptr(fd))
	if f, ok := h.files[fd]; ok {
		h.log.add("close:%s", f.kind)
		delete(h.files, fd)
	} else {
		h.t.Errorf("mock host: closing unknown FD %d", fd)
	}
	return unix.Close(int(fd))
}

// Read implements HostOps.Read.
func (h *mockHost) Read(fd int32, buf []byte) (int, unix.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// read(fd, buf, count); the buffer address is irrelevant to the filter.
	h.checkSyscallLocked("read", unix.SYS_READ, uintptr(fd), 0, uintptr(len(buf)))
	f := h.files[fd]
	if f == nil || f.kind != "smi" {
		return 0, unix.EINVAL
	}
	if len(f.smiData) == 0 {
		return 0, unix.EAGAIN
	}
	n := copy(buf, f.smiData)
	f.smiData = f.smiData[n:]
	return n, 0
}

// Write implements HostOps.Write.
func (h *mockHost) Write(fd int32, buf []byte) (int, unix.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// write(fd, buf, count); the buffer address is irrelevant to the filter.
	h.checkSyscallLocked("write", unix.SYS_WRITE, uintptr(fd), 0, uintptr(len(buf)))
	f := h.files[fd]
	if f == nil || f.kind != "smi" {
		return 0, unix.EINVAL
	}
	f.written = append(f.written, append([]byte(nil), buf...))
	return len(buf), 0
}

// NotifierAdd implements HostOps.NotifierAdd.
func (h *mockHost) NotifierAdd(fd int32, queue *waiter.Queue) error {
	h.log.add("notifier:add")
	return nil
}

// NotifierUpdate implements HostOps.NotifierUpdate.
func (h *mockHost) NotifierUpdate(fd int32) error { return nil }

// NotifierRemove implements HostOps.NotifierRemove.
func (h *mockHost) NotifierRemove(fd int32) {
	h.log.add("notifier:remove")
}

// NonBlockingPoll implements HostOps.NonBlockingPoll.
func (h *mockHost) NonBlockingPoll(fd int32, mask waiter.EventMask) waiter.EventMask {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.files[fd]
	if f != nil && f.kind == "smi" {
		if len(f.smiData) == 0 {
			return mask & waiter.WritableEvents
		}
	}
	return mask
}

// MonotonicNowNS implements HostOps.MonotonicNowNS.
func (h *mockHost) MonotonicNowNS() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	// clock_gettime(CLOCK_MONOTONIC, &ts), as osHostOps.MonotonicNowNS.
	h.checkSyscallLocked("clock_gettime", unix.SYS_CLOCK_GETTIME, unix.CLOCK_MONOTONIC, 0)
	return h.clock
}

// checkSyscallLocked fails the test if syscallAllowed is set and the sentry's
// complete seccomp program would reject host syscall sysno with args, which
// the osHostOps equivalent of the calling mock operation issues.
//
// +checklocks:h.mu
func (h *mockHost) checkSyscallLocked(name string, sysno uintptr, args ...uintptr) {
	if h.syscallAllowed != nil && !h.syscallAllowed(sysno, args...) {
		h.t.Errorf("host %s%v is not permitted by the sentry's seccomp program", name, args)
	}
}

// Ioctl implements HostOps.Ioctl.
func (h *mockHost) Ioctl(fd int32, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log.add("ioctl:%#x", cmd)
	if !seccompPermitsIoctl(cmd) {
		// The real sentry would be killed by its seccomp filter.
		h.t.Errorf("host ioctl %#x is not permitted by Filters()", cmd)
	}
	if h.syscallAllowed != nil && !h.syscallAllowed(unix.SYS_IOCTL, uintptr(fd), uintptr(cmd)) {
		h.t.Errorf("host ioctl %#x on FD %d is not permitted by the sentry's seccomp program", cmd, fd)
	}
	f := h.files[fd]
	if f == nil {
		return 0, unix.EBADF
	}
	if cmd == amdgpu.AMDKFD_IOC_ACQUIRE_VM && h.acquireVMHook != nil {
		hook := h.acquireVMHook
		h.mu.Unlock()
		hook()
		h.mu.Lock()
	}
	if errno, ok := h.failNext[cmd]; ok {
		delete(h.failNext, cmd)
		return 0, errno
	}
	switch f.kind {
	case "kfd":
		return h.kfdIoctlLocked(f, cmd, arg)
	case "dmabuf":
		if cmd == amdgpu.DMA_BUF_IOCTL_SYNC {
			h.lastSyncFlags = ptrAt[amdgpu.DMABufSync](arg).Flags
			return 0, 0
		}
	case "sync":
		return h.syncIoctlLocked(f, cmd, arg)
	case "render":
		n, errno := h.drmKernelIoctlLocked(f, cmd, arg)
		if errno, ok := h.failAfter[cmd]; ok {
			delete(h.failAfter, cmd)
			return n, errno
		}
		return n, errno
	}
	h.t.Errorf("mock host: unexpected ioctl %#x on %s FD", cmd, f.kind)
	return 0, unix.ENOTTY
}

func (h *mockHost) syncIoctlLocked(f *mockFile, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	switch cmd {
	case amdgpu.SYNC_IOC_MERGE:
		a := ptrAt[amdgpu.SyncMergeData](arg)
		other := h.files[a.FD2]
		if other == nil || other.kind != "sync" {
			return 0, unix.EINVAL
		}
		name := string(bytes.TrimRight(a.Name[:], "\x00"))
		a.Fence = h.newFDLocked(&mockFile{kind: "sync", name: name})
		h.log.add("sync:merge:%s", name)
		return 0, 0
	case amdgpu.SYNC_IOC_FILE_INFO:
		a := ptrAt[amdgpu.SyncFileInfo](arg)
		const numFences = 2
		if a.NumFences == 0 {
			a.NumFences = numFences
			return 0, 0
		}
		if a.NumFences < numFences {
			return 0, unix.EINVAL
		}
		h.checkPtr("sync_fence_info", uint64(a.SyncFenceInfo))
		fences := sliceAt[amdgpu.SyncFenceInfo](uintptr(a.SyncFenceInfo), numFences)
		for i := range fences {
			copy(fences[i].ObjName[:], fmt.Sprintf("fence%d", i))
			fences[i].Status = 1
		}
		a.NumFences = numFences
		a.Status = 1
		return 0, 0
	}
	h.t.Errorf("mock host: unexpected sync_file ioctl %#x", cmd)
	return 0, unix.ENOTTY
}

func (h *mockHost) kfdIoctlLocked(f *mockFile, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	p := f.proc
	if cmd != amdgpu.AMDKFD_IOC_CREATE_PROCESS && arg < minGuestPtr {
		h.t.Errorf("mock host: KFD ioctl %#x argument %#x is a guest pointer", cmd, arg)
		return 0, unix.EFAULT
	}
	switch cmd {
	case amdgpu.AMDKFD_IOC_CREATE_PROCESS:
		if p.secondary {
			return 0, unix.EINVAL
		}
		f.proc = h.newProcLocked(true)
		h.log.add("create_process:%d", f.proc.id)
		return 0, 0

	case amdgpu.AMDKFD_IOC_GET_VERSION:
		a := ptrAt[amdgpu.KFDGetVersionArgs](arg)
		a.MajorVersion, a.MinorVersion = 1, 23
		return 0, 0

	case amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY, amdgpu.AMDKFD_IOC_SET_SCRATCH_BACKING_VA,
		amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER, amdgpu.AMDKFD_IOC_SET_XNACK_MODE,
		amdgpu.AMDKFD_IOC_RUNTIME_ENABLE, amdgpu.AMDKFD_IOC_PROFILER,
		amdgpu.AMDKFD_IOC_UPDATE_QUEUE:
		return 0, 0

	case amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS:
		a := ptrAt[amdgpu.KFDGetClockCountersArgs](arg)
		a.GPUClockCounter = 5
		a.CPUClockCounter = 6
		a.SystemClockCounter = mockHostRawClock
		a.SystemClockFreq = mockHostRawClockFreq
		return 0, 0

	case amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY:
		ptrAt[amdgpu.KFDGetAvailableMemoryArgs](arg).Available = 1 << 30
		return 0, 0

	case amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES:
		a := ptrAt[amdgpu.KFDGetProcessAperturesArgs](arg)
		for i, gpu := range hostGPUOrder {
			a.ProcessApertures[i] = amdgpu.KFDProcessDeviceApertures{GPUID: gpu, GPUVMBase: uint64(gpu) << 16}
		}
		a.NumOfNodes = uint32(len(hostGPUOrder))
		return 0, 0

	case amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW:
		a := ptrAt[amdgpu.KFDGetProcessAperturesNewArgs](arg)
		if a.NumOfNodes == 0 {
			a.NumOfNodes = uint32(len(hostGPUOrder))
			return 0, 0
		}
		h.checkPtr("kfd_process_device_apertures_ptr", uint64(a.KFDProcessDeviceAperturesPtr))
		n := min(int(a.NumOfNodes), len(hostGPUOrder))
		aps := sliceAt[amdgpu.KFDProcessDeviceApertures](uintptr(a.KFDProcessDeviceAperturesPtr), n)
		for i := range aps {
			aps[i] = amdgpu.KFDProcessDeviceApertures{GPUID: hostGPUOrder[i], GPUVMBase: uint64(hostGPUOrder[i]) << 16}
		}
		a.NumOfNodes = uint32(n)
		return 0, 0

	case amdgpu.AMDKFD_IOC_GET_TILE_CONFIG:
		a := ptrAt[amdgpu.KFDGetTileConfigArgs](arg)
		a.NumTileConfigs = min(a.NumTileConfigs, 4)
		a.NumMacroTileConfigs = min(a.NumMacroTileConfigs, 2)
		for _, c := range []struct {
			ptr  amdgpu.P64
			n    uint32
			base uint32
		}{{a.TileConfigPtr, a.NumTileConfigs, 0x100}, {a.MacroTileConfigPtr, a.NumMacroTileConfigs, 0x200}} {
			if c.n == 0 {
				continue
			}
			if c.ptr == 0 {
				return 0, unix.EFAULT
			}
			h.checkPtr("tile config", uint64(c.ptr))
			for i, v := range sliceAt[uint32](uintptr(c.ptr), int(c.n)) {
				_ = v
				sliceAt[uint32](uintptr(c.ptr), int(c.n))[i] = c.base + uint32(i)
			}
		}
		a.GbAddrConfig, a.NumBanks, a.NumRanks = 7, 8, 9
		return 0, 0

	case amdgpu.AMDKFD_IOC_CREATE_QUEUE:
		a := ptrAt[amdgpu.KFDCreateQueueArgs](arg)
		if _, ok := hostGPUMinors[a.GPUID]; !ok {
			return 0, unix.EINVAL
		}
		a.QueueID = p.nextQueue
		p.nextQueue++
		p.queues[a.QueueID] = true
		a.DoorbellOffset = uint64(amdgpu.KFD_MMAP_TYPE_DOORBELL) | amdgpu.KFD_MMAP_GPU_ID(a.GPUID) | uint64(a.QueueID)*8
		h.log.add("create_queue:%d", a.QueueID)
		return 0, 0

	case amdgpu.AMDKFD_IOC_DESTROY_QUEUE:
		a := ptrAt[amdgpu.KFDDestroyQueueArgs](arg)
		if !p.queues[a.QueueID] {
			return 0, unix.EINVAL
		}
		delete(p.queues, a.QueueID)
		h.log.add("destroy_queue:%d", a.QueueID)
		return 0, 0

	case amdgpu.AMDKFD_IOC_ALLOC_QUEUE_GWS:
		a := ptrAt[amdgpu.KFDAllocQueueGWSArgs](arg)
		if !p.queues[a.QueueID] {
			return 0, unix.EINVAL
		}
		a.FirstGWS = 3
		return 0, 0

	case amdgpu.AMDKFD_IOC_SET_CU_MASK:
		a := ptrAt[amdgpu.KFDSetCUMaskArgs](arg)
		if !p.queues[a.QueueID] {
			return 0, unix.EINVAL
		}
		h.checkPtr("cu_mask_ptr", uint64(a.CUMaskPtr))
		h.lastCUMaskBits = a.NumCUMask
		h.lastCUMask = append([]uint32(nil), sliceAt[uint32](uintptr(a.CUMaskPtr), int(a.NumCUMask/32))...)
		return 0, 0

	case amdgpu.AMDKFD_IOC_CREATE_EVENT:
		a := ptrAt[amdgpu.KFDCreateEventArgs](arg)
		if a.EventPageOffset != 0 {
			if p.bos[a.EventPageOffset] == nil {
				return 0, unix.EINVAL
			}
			p.signalHandle = a.EventPageOffset
		}
		a.EventID = p.nextEvent
		p.nextEvent++
		p.events[a.EventID] = true
		a.EventPageOffset = uint64(amdgpu.KFD_MMAP_TYPE_EVENTS)
		h.log.add("create_event:%d", a.EventID)
		return 0, 0

	case amdgpu.AMDKFD_IOC_DESTROY_EVENT:
		a := ptrAt[amdgpu.KFDDestroyEventArgs](arg)
		if !p.events[a.EventID] {
			return 0, unix.EINVAL
		}
		delete(p.events, a.EventID)
		h.log.add("destroy_event:%d", a.EventID)
		return 0, 0

	case amdgpu.AMDKFD_IOC_SET_EVENT, amdgpu.AMDKFD_IOC_RESET_EVENT:
		if !p.events[ptrAt[amdgpu.KFDSetEventArgs](arg).EventID] {
			return 0, unix.EINVAL
		}
		return 0, 0

	case amdgpu.AMDKFD_IOC_WAIT_EVENTS:
		a := ptrAt[amdgpu.KFDWaitEventsArgs](arg)
		h.checkPtr("events_ptr", uint64(a.EventsPtr))
		events := sliceAt[amdgpu.KFDEventData](uintptr(a.EventsPtr), int(a.NumEvents))
		for i := range events {
			if events[i].KFDEventDataExt != 0 {
				h.t.Errorf("mock host: kfd_event_data_ext %#x reached the host", events[i].KFDEventDataExt)
			}
			if !p.events[events[i].EventID] {
				return 0, unix.EINVAL
			}
		}
		h.waitTimeouts = append(h.waitTimeouts, a.Timeout)
		h.waitNumEvents = append(h.waitNumEvents, a.NumEvents)
		h.waitForAll = append(h.waitForAll, a.WaitForAll)
		result := uint32(amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE)
		if len(h.waitResults) != 0 {
			result, h.waitResults = h.waitResults[0], h.waitResults[1:]
		}
		a.WaitResult = result
		if result == amdgpu.KFD_IOC_WAIT_RESULT_TIMEOUT && a.Timeout != 0xffffffff {
			// The wait took its whole timeout.
			h.clock += int64(a.Timeout) * int64(time.Millisecond)
		}
		if result == amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE && len(events) != 0 {
			events[0].SignalEventData().LastEventAge = 77
		}
		return 0, 0

	case amdgpu.AMDKFD_IOC_ACQUIRE_VM:
		a := ptrAt[amdgpu.KFDAcquireVMArgs](arg)
		rf := h.files[int32(a.DRMFD)]
		if rf == nil || rf.kind != "render" || rf.minor != hostGPUMinors[a.GPUID] {
			return 0, unix.EINVAL
		}
		if old, ok := p.vms[a.GPUID]; ok && old != int32(a.DRMFD) {
			return 0, unix.EBUSY
		}
		p.vms[a.GPUID] = int32(a.DRMFD)
		h.lastAcquireFD = int32(a.DRMFD)
		h.log.add("acquire_vm:%#x", a.GPUID)
		return 0, 0

	case amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU:
		a := ptrAt[amdgpu.KFDAllocMemoryOfGPUArgs](arg)
		if _, ok := hostGPUMinors[a.GPUID]; !ok {
			return 0, unix.EINVAL
		}
		bo := &mockBO{gpuID: a.GPUID, flags: a.Flags, size: a.Size, mapped: make(map[uint32]bool)}
		idx := p.nextHandle
		p.nextHandle++
		switch {
		case a.Flags&amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR != 0:
			if p.secondary {
				return 0, unix.EOPNOTSUPP
			}
			h.checkPtr("userptr", a.MmapOffset)
			bo.userptr = a.MmapOffset
			// Access the memory like the GPU would.
			bo.userptrByte = *ptrAt[byte](uintptr(a.MmapOffset))
			h.lastUserptrVA = a.MmapOffset
		case a.Flags&amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_MMIO_REMAP != 0:
			a.MmapOffset = uint64(amdgpu.KFD_MMAP_TYPE_MMIO) | amdgpu.KFD_MMAP_GPU_ID(a.GPUID)
		default:
			// A DRM fake offset.
			a.MmapOffset = 0x100000000 + uint64(idx)<<20
		}
		a.Handle = uint64(a.GPUID)<<32 | uint64(idx)
		p.bos[a.Handle] = bo
		h.log.add("alloc:%#x", a.Handle)
		return 0, 0

	case amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU:
		a := ptrAt[amdgpu.KFDFreeMemoryOfGPUArgs](arg)
		bo := p.bos[a.Handle]
		if bo == nil {
			return 0, unix.EINVAL
		}
		if a.Handle == p.signalHandle {
			// Linux: "Free signal BO is not allowed".
			return 0, unix.EPERM
		}
		if len(bo.mapped) != 0 {
			// Linux: "BO VA ... is still mapped".
			return 0, unix.EBUSY
		}
		delete(p.bos, a.Handle)
		h.log.add("free:%#x", a.Handle)
		return 0, 0

	case amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU, amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU:
		a := ptrAt[amdgpu.KFDMapMemoryToGPUArgs](arg)
		bo := p.bos[a.Handle]
		if bo == nil || a.NDevices == 0 || a.NSuccess > a.NDevices {
			return 0, unix.EINVAL
		}
		h.checkPtr("device_ids_array_ptr", uint64(a.DeviceIDsArrayPtr))
		ids := sliceAt[uint32](uintptr(a.DeviceIDsArrayPtr), int(a.NDevices))
		unmap := cmd == amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU
		for i := a.NSuccess; i < a.NDevices; i++ {
			if _, ok := hostGPUMinors[ids[i]]; !ok {
				return 0, unix.EINVAL
			}
			if !unmap && h.mapFailAt == int(i) {
				h.mapFailAt = -1
				return 0, unix.EIO
			}
			if unmap {
				delete(bo.mapped, ids[i])
			} else {
				bo.mapped[ids[i]] = true
			}
			a.NSuccess = i + 1
		}
		if unmap {
			h.log.add("unmap:%#x", a.Handle)
		} else {
			h.log.add("map:%#x", a.Handle)
		}
		return 0, 0

	case amdgpu.AMDKFD_IOC_EXPORT_DMABUF:
		a := ptrAt[amdgpu.KFDExportDMABufArgs](arg)
		bo := p.bos[a.Handle]
		if bo == nil {
			return 0, unix.EINVAL
		}
		h.lastExportFlags = a.Flags
		a.DMABufFD = uint32(h.newFDLocked(&mockFile{kind: "dmabuf", gpuID: bo.gpuID, handle: a.Handle, gem: &mockGEM{size: bo.size, domains: kfdDomains(bo.flags)}}))
		h.log.add("export:%#x", a.Handle)
		return 0, 0

	case amdgpu.AMDKFD_IOC_IMPORT_DMABUF:
		a := ptrAt[amdgpu.KFDImportDMABufArgs](arg)
		df := h.files[int32(a.DMABufFD)]
		if df == nil || df.kind != "dmabuf" {
			return 0, unix.EINVAL
		}
		a.Handle = uint64(a.GPUID)<<32 | uint64(p.nextHandle)
		p.nextHandle++
		p.bos[a.Handle] = &mockBO{gpuID: a.GPUID, mapped: make(map[uint32]bool)}
		h.log.add("import:%#x", a.Handle)
		return 0, 0

	case amdgpu.AMDKFD_IOC_GET_DMABUF_INFO:
		a := ptrAt[amdgpu.KFDGetDMABufInfoArgs](arg)
		df := h.files[int32(a.DMABufFD)]
		if df == nil || df.kind != "dmabuf" {
			return 0, unix.EINVAL
		}
		const meta = "meta"
		a.Size = 1 << 20
		a.GPUID = df.gpuID
		a.Flags = amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT
		if a.MetadataPtr != 0 {
			h.checkPtr("metadata_ptr", uint64(a.MetadataPtr))
			if a.MetadataSize < uint32(len(meta)) {
				return 0, unix.EINVAL
			}
			copy(sliceAt[byte](uintptr(a.MetadataPtr), len(meta)), meta)
		}
		a.MetadataSize = uint32(len(meta))
		return 0, 0

	case amdgpu.AMDKFD_IOC_SMI_EVENTS:
		a := ptrAt[amdgpu.KFDSMIEventsArgs](arg)
		a.AnonFD = uint32(h.newFDLocked(&mockFile{kind: "smi", gpuID: a.GPUID}))
		return 0, 0
	}
	h.t.Errorf("mock host: unexpected KFD ioctl %#x", cmd)
	return 0, unix.ENOTTY
}

// testEnv is a sandbox with amdproxy registered against a mock host. It
// implements taskEnv, playing the role of the calling task.
type testEnv struct {
	t      *testing.T
	ctx    context.Context
	vfsObj *vfs.VirtualFilesystem
	amdp   *amdproxy
	info   *DeviceInfo
	host   *mockHost
	log    *eventLog

	// mem is the guest memory used for ioctl arguments.
	mem  *usermem.BytesIO
	next hostarch.Addr

	// guest and mops back USERPTR memory.
	guest *fakeGuestMemory
	mops  *recordingMirrorOps

	mu          sync.Mutex
	fds         map[int32]*vfs.FileDescription
	cloexec     map[int32]bool
	nextFD      int32
	interrupted bool
	// onInterruptCheck, if not nil, is called by Interrupted.
	onInterruptCheck func()
	// failNewFD makes the next NewFDFrom fail with EMFILE.
	failNewFD bool
	// failNextCopyOut makes the next copy to guest memory by an ioctl fail
	// with EFAULT.
	failNextCopyOut bool
	// onCopyOut, if not nil, is called before every copy to guest memory by
	// an ioctl (without mu).
	onCopyOut func(addr hostarch.Addr)
	// guestClock is the sandbox's CLOCK_MONOTONIC time in nanoseconds
	// returned by MonotonicNowNS.
	guestClock int64
}

// testIO is the guest memory seen by ioctls, which may inject copyout
// failures and delays.
type testIO struct {
	*usermem.BytesIO
	e *testEnv
}

// CopyOut implements usermem.IO.CopyOut.
func (io *testIO) CopyOut(ctx context.Context, addr hostarch.Addr, src []byte, opts usermem.IOOpts) (int, error) {
	io.e.mu.Lock()
	fail := io.e.failNextCopyOut
	io.e.failNextCopyOut = false
	hook := io.e.onCopyOut
	io.e.mu.Unlock()
	if hook != nil {
		hook(addr)
	}
	if fail {
		return 0, linuxerr.EFAULT
	}
	return io.BytesIO.CopyOut(ctx, addr, src, opts)
}

// mockHostRawClock and mockHostRawClockFreq are the host's
// CLOCK_MONOTONIC_RAW counter and frequency reported by the mock
// AMDKFD_IOC_GET_CLOCK_COUNTERS.
const (
	mockHostRawClock     = 0x123456789
	mockHostRawClockFreq = 100_000_000
)

type envOpts struct {
	caps                amdconf.DriverCaps
	noCreateProcess     bool
	settingsTransformer func(*amdconf.HostSettings)
}

func testSettings() *amdconf.HostSettings {
	return &amdconf.HostSettings{
		KFDVersion:       amdconf.KFDABIVersion{Major: 1, Minor: 23},
		HasCreateProcess: true,
		UserQueueParam:   amdconf.UserQueueParamAuto,
		GPUs: []amdconf.GPUInfo{
			{GPUID: gpuA, NodeIndex: 1, RenderMinor: minorA, GfxTargetVersion: 110501, GfxTarget: "gfx1151", Supported: true},
			{GPUID: gpuB, NodeIndex: 2, RenderMinor: minorB, GfxTargetVersion: 120001, GfxTarget: "gfx1201", Supported: true},
		},
	}
}

func newTestEnv(t *testing.T, o envOpts) *testEnv {
	t.Helper()
	ctx := context.Background()
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	log := &eventLog{}
	host := newMockHost(t, log)
	hs := testSettings()
	hs.HasCreateProcess = !o.noCreateProcess
	if o.settingsTransformer != nil {
		o.settingsTransformer(hs)
	}
	if o.caps == 0 {
		o.caps = amdconf.CapCompute | amdconf.CapUtility
	}
	info, err := Register(vfsObj, &Options{HostSettings: hs, DriverCaps: o.caps, HostOps: host})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	e := &testEnv{
		t:       t,
		ctx:     ctx,
		vfsObj:  vfsObj,
		amdp:    amdproxyFromVFS(vfsObj),
		info:    info,
		host:    host,
		log:     log,
		mem:     &usermem.BytesIO{Bytes: make([]byte, 4<<20)},
		next:    0x1000,
		fds:     make(map[int32]*vfs.FileDescription),
		cloexec: make(map[int32]bool),
		nextFD:  3,
	}
	e.guest = newFakeGuestMemory(t, 16)
	e.mops = newRecordingMirrorOps(e.guest, log)
	if sentryFilterForTest != nil {
		// Check every host ioctl and mremap against the sentry's complete
		// seccomp program for this sandbox's configuration, as
		// runsc/boot/loader.go installs it.
		userQ := false
		for _, gpu := range hs.GPUs {
			userQ = userQ || gpu.HasUserQ
		}
		allowed := sentryFilterForTest(t, o.caps, userQ)
		host.syscallAllowed = allowed
		e.mops.t = t
		e.mops.syscallAllowed = allowed
	}
	e.amdp.envFn = func(context.Context) (taskEnv, error) { return e, nil }
	t.Cleanup(func() {
		e.mu.Lock()
		fds := e.fds
		e.fds = nil
		e.mu.Unlock()
		for _, f := range fds {
			f.DecRef(ctx)
		}
	})
	return e
}

// GetFile implements taskEnv.GetFile.
func (e *testEnv) GetFile(fd int32) *vfs.FileDescription {
	e.mu.Lock()
	defer e.mu.Unlock()
	f := e.fds[fd]
	if f != nil {
		f.IncRef()
	}
	return f
}

// NewFDFrom implements taskEnv.NewFDFrom.
func (e *testEnv) NewFDFrom(minFD int32, file *vfs.FileDescription, flags kernel.FDFlags) (int32, error) {
	e.mu.Lock()
	fail := e.failNewFD
	e.failNewFD = false
	e.mu.Unlock()
	if fail {
		return -1, linuxerr.EMFILE
	}
	fd := e.install(file)
	e.mu.Lock()
	e.cloexec[fd] = flags.CloseOnExec
	e.mu.Unlock()
	return fd, nil
}

// RemoveFile implements taskEnv.RemoveFile.
func (e *testEnv) RemoveFile(ctx context.Context, file *vfs.FileDescription) {
	var removed []*vfs.FileDescription
	e.mu.Lock()
	for fd, f := range e.fds {
		if f == file {
			delete(e.fds, fd)
			removed = append(removed, f)
		}
	}
	e.mu.Unlock()
	for _, f := range removed {
		f.DecRef(ctx)
	}
}

// numFDs returns the number of guest FDs.
func (e *testEnv) numFDs() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.fds)
}

// isCloexec returns true if guest FD fd was installed with O_CLOEXEC.
func (e *testEnv) isCloexec(fd int32) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	cloexec, ok := e.cloexec[fd]
	if !ok {
		e.t.Fatalf("guest FD %d was not installed by amdproxy", fd)
	}
	return cloexec
}

// Interrupted implements taskEnv.Interrupted.
func (e *testEnv) Interrupted() bool {
	e.mu.Lock()
	f := e.onInterruptCheck
	e.mu.Unlock()
	if f != nil {
		f()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.interrupted
}

// MirrorGuestPages implements taskEnv.MirrorGuestPages.
func (e *testEnv) MirrorGuestPages(addr, length uint64, writable bool) (*MirroredPages, uintptr, error) {
	return mirrorGuestPages(e.mops, addr, length, writable)
}

// MonotonicNowNS implements taskEnv.MonotonicNowNS.
func (e *testEnv) MonotonicNowNS() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.guestClock
}

// install installs file in the guest FD table, taking a new reference.
func (e *testEnv) install(file *vfs.FileDescription) int32 {
	file.IncRef()
	e.mu.Lock()
	defer e.mu.Unlock()
	fd := e.nextFD
	e.nextFD++
	e.fds[fd] = file
	return fd
}

// closeFD removes fd from the guest FD table.
func (e *testEnv) closeFD(fd int32) {
	e.mu.Lock()
	f := e.fds[fd]
	delete(e.fds, fd)
	e.mu.Unlock()
	if f == nil {
		e.t.Fatalf("closing unknown guest FD %d", fd)
	}
	f.DecRef(e.ctx)
}

// fileAt returns the guest file at fd (without a new reference).
func (e *testEnv) fileAt(fd int32) *vfs.FileDescription {
	e.mu.Lock()
	defer e.mu.Unlock()
	f := e.fds[fd]
	if f == nil {
		e.t.Fatalf("no guest FD %d", fd)
	}
	return f
}

func (e *testEnv) cc() marshal.CopyContext {
	return &ioCopyContext{ctx: e.ctx, io: e.mem}
}

// alloc allocates n bytes of guest memory.
func (e *testEnv) alloc(n int) hostarch.Addr {
	e.mu.Lock()
	defer e.mu.Unlock()
	addr := e.next
	e.next += hostarch.Addr((n + 15) &^ 15)
	if int(e.next) > len(e.mem.Bytes) {
		e.t.Fatalf("out of guest memory")
	}
	return addr
}

func (e *testEnv) putU32s(vals ...uint32) hostarch.Addr {
	addr := e.alloc(4 * len(vals))
	if _, err := primitive.CopyUint32SliceOut(e.cc(), addr, vals); err != nil {
		e.t.Fatalf("CopyUint32SliceOut: %v", err)
	}
	return addr
}

func (e *testEnv) getU32s(addr hostarch.Addr, n int) []uint32 {
	vals := make([]uint32, n)
	if _, err := primitive.CopyUint32SliceIn(e.cc(), addr, vals); err != nil {
		e.t.Fatalf("CopyUint32SliceIn: %v", err)
	}
	return vals
}

func (e *testEnv) open(major, minor uint32) (*vfs.FileDescription, error) {
	vd := e.vfsObj.NewAnonVirtualDentry("dev")
	defer vd.DecRef(e.ctx)
	return e.vfsObj.OpenDeviceSpecialFile(e.ctx, vd.Mount(), vd.Dentry(), vfs.CharDevice, major, minor, &vfs.OpenOptions{Flags: linux.O_RDWR})
}

// openKFD opens /dev/kfd and installs it in the guest FD table.
func (e *testEnv) openKFD() (int32, *vfs.FileDescription) {
	e.t.Helper()
	f, err := e.open(e.info.KFDMajor, 0)
	if err != nil {
		e.t.Fatalf("open /dev/kfd: %v", err)
	}
	fd := e.install(f)
	f.DecRef(e.ctx)
	return fd, f
}

// openRender opens a render node and installs it in the guest FD table.
func (e *testEnv) openRender(minor uint32) (int32, *vfs.FileDescription) {
	e.t.Helper()
	f, err := e.open(amdgpu.DRMMajor, minor)
	if err != nil {
		e.t.Fatalf("open renderD%d: %v", minor, err)
	}
	fd := e.install(f)
	f.DecRef(e.ctx)
	return fd, f
}

// ioctl copies args to guest memory, invokes ioctl cmd on f, and copies
// args back from guest memory (so for _IOW requests, args reflects the
// unmodified guest memory).
func (e *testEnv) ioctl(f *vfs.FileDescription, cmd uint32, args marshal.Marshallable) error {
	e.t.Helper()
	addr := e.alloc(args.SizeBytes())
	if _, err := args.CopyOut(e.cc(), addr); err != nil {
		e.t.Fatalf("CopyOut: %v", err)
	}
	_, err := f.Ioctl(e.ctx, &testIO{BytesIO: e.mem, e: e}, 0, arch.SyscallArguments{{}, {Value: uintptr(cmd)}, {Value: uintptr(addr)}})
	if _, cerr := args.CopyIn(e.cc(), addr); cerr != nil {
		e.t.Fatalf("CopyIn: %v", cerr)
	}
	return err
}

// hostCalls returns the number of ioctls the mock host has received.
func (e *testEnv) hostCalls() int {
	return e.log.count("ioctl:")
}

func expectErr(t *testing.T, what string, got error, want *gerrors.Error) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("%s: got error %v, want success", what, got)
		}
		return
	}
	if !linuxerr.Equals(want, got) {
		t.Errorf("%s: got error %v, want %v", what, got, want)
	}
}

// expectDenied checks that an ioctl fails with want without reaching the
// host.
func (e *testEnv) expectDenied(what string, f *vfs.FileDescription, cmd uint32, args marshal.Marshallable, want *gerrors.Error) {
	e.t.Helper()
	before := e.hostCalls()
	expectErr(e.t, what, e.ioctl(f, cmd, args), want)
	if after := e.hostCalls(); after != before {
		e.t.Errorf("%s: %d host ioctls were issued", what, after-before)
	}
}

// acquireVM opens render node minor and binds it to gpuID's VM in kfd,
// returning the render node file (through which kfd's buffer objects on
// gpuID may be mmapped).
func (e *testEnv) acquireVM(kfd *vfs.FileDescription, gpuID, minor uint32) *vfs.FileDescription {
	e.t.Helper()
	rfd, f := e.openRender(minor)
	if err := e.ioctl(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(rfd), GPUID: gpuID}); err != nil {
		e.t.Fatalf("ACQUIRE_VM: %v", err)
	}
	return f
}

func (e *testEnv) allocBO(kfd *vfs.FileDescription, gpuID, flags uint32, size, mmapOffset uint64) (amdgpu.KFDAllocMemoryOfGPUArgs, error) {
	e.t.Helper()
	args := amdgpu.KFDAllocMemoryOfGPUArgs{VAAddr: 0x100000000, Size: size, GPUID: gpuID, Flags: flags, MmapOffset: mmapOffset}
	err := e.ioctl(kfd, amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &args)
	return args, err
}

func (e *testEnv) mustAllocBO(kfd *vfs.FileDescription, gpuID, flags uint32, size, mmapOffset uint64) amdgpu.KFDAllocMemoryOfGPUArgs {
	e.t.Helper()
	args, err := e.allocBO(kfd, gpuID, flags, size, mmapOffset)
	if err != nil {
		e.t.Fatalf("ALLOC_MEMORY_OF_GPU(flags=%#x): %v", flags, err)
	}
	return args
}

func (e *testEnv) mapBO(kfd *vfs.FileDescription, handle uint64, gpus ...uint32) error {
	return e.ioctl(kfd, amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU, &amdgpu.KFDMapMemoryToGPUArgs{
		Handle:            handle,
		DeviceIDsArrayPtr: amdgpu.P64(e.putU32s(gpus...)),
		NDevices:          uint32(len(gpus)),
	})
}

func (e *testEnv) createQueue(kfd *vfs.FileDescription, gpuID uint32) amdgpu.KFDCreateQueueArgs {
	e.t.Helper()
	args := amdgpu.KFDCreateQueueArgs{
		RingBaseAddress:     0x200000000,
		WritePointerAddress: 0x200001000,
		ReadPointerAddress:  0x200002000,
		RingSize:            4096,
		GPUID:               gpuID,
		QueueType:           amdgpu.KFD_IOC_QUEUE_TYPE_COMPUTE_AQL,
		QueuePercentage:     100,
	}
	if err := e.ioctl(kfd, amdgpu.AMDKFD_IOC_CREATE_QUEUE, &args); err != nil {
		e.t.Fatalf("CREATE_QUEUE: %v", err)
	}
	return args
}

func (e *testEnv) createEvent(kfd *vfs.FileDescription, eventPage uint64) uint32 {
	e.t.Helper()
	args := amdgpu.KFDCreateEventArgs{EventType: amdgpu.KFD_IOC_EVENT_SIGNAL, EventPageOffset: eventPage}
	if err := e.ioctl(kfd, amdgpu.AMDKFD_IOC_CREATE_EVENT, &args); err != nil {
		e.t.Fatalf("CREATE_EVENT: %v", err)
	}
	return args.EventID
}

func kfdOf(f *vfs.FileDescription) *kfdFD {
	return f.Impl().(*kfdFD)
}

func (fd *kfdFD) memObj(handle uint64) *kfdMemObj {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return fd.memHandles[handle]
}

func (fd *kfdFD) mapped(handle uint64) []uint32 {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	obj := fd.memHandles[handle]
	if obj == nil {
		return nil
	}
	return sortedKeys(obj.mappedGPUs)
}

func (amdp *amdproxy) primary() *kfdFD {
	amdp.kfdMu.Lock()
	defer amdp.kfdMu.Unlock()
	return amdp.primaryKFDFD
}

// dummyFD is a non-amdproxy file.
type dummyFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD
}

func (*dummyFD) Release(context.Context) {}

func (e *testEnv) installDummyFD() int32 {
	vd := e.vfsObj.NewAnonVirtualDentry("dummy")
	defer vd.DecRef(e.ctx)
	fd := &dummyFD{}
	if err := fd.vfsfd.Init(fd, linux.O_RDWR, nil, vd.Mount(), vd.Dentry(), &vfs.FileDescriptionOptions{UseDentryMetadata: true}); err != nil {
		e.t.Fatalf("Init: %v", err)
	}
	guestFD := e.install(&fd.vfsfd)
	fd.vfsfd.DecRef(e.ctx)
	return guestFD
}

func TestRegister(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	if e.info.DRMMajor != amdgpu.DRMMajor || len(e.info.RenderMinors) != 2 || e.info.HostSettings == nil {
		t.Errorf("DeviceInfo: %+v", e.info)
	}
	if got := DeviceInfoFromVFS(e.vfsObj); got != e.info {
		t.Errorf("DeviceInfoFromVFS: got %p, want %p", got, e.info)
	}
	paths := make(map[string][3]uint32)
	e.vfsObj.ForEachDevice(func(pathname string, kind vfs.DeviceKind, major, minor uint32, perms uint16) error {
		paths[pathname] = [3]uint32{major, minor, uint32(perms)}
		return nil
	})
	for path, want := range map[string][3]uint32{
		"kfd":            {e.info.KFDMajor, 0, 0666},
		"dri/renderD128": {amdgpu.DRMMajor, minorA, 0666},
		"dri/renderD129": {amdgpu.DRMMajor, minorB, 0666},
	} {
		if got, ok := paths[path]; !ok || got != want {
			t.Errorf("device %s: got %v (registered=%v), want %v", path, got, ok, want)
		}
	}
	if _, ok := paths["dri/renderD130"]; ok {
		t.Errorf("hidden GPU's render node is registered")
	}

	empty := &vfs.VirtualFilesystem{}
	empty.Init(context.Background())
	if DeviceInfoFromVFS(empty) != nil {
		t.Errorf("DeviceInfoFromVFS on a VFS without amdproxy returned non-nil")
	}

	for _, tc := range []struct {
		name string
		opts func() *Options
	}{
		{"nil options", func() *Options { return nil }},
		{"nil settings", func() *Options { return &Options{} }},
		{"no GPUs", func() *Options {
			hs := testSettings()
			hs.GPUs = nil
			return &Options{HostSettings: hs}
		}},
		{"gpu_id 0", func() *Options {
			hs := testSettings()
			hs.GPUs[0].GPUID = 0
			return &Options{HostSettings: hs}
		}},
		{"duplicate gpu_id", func() *Options {
			hs := testSettings()
			hs.GPUs[1].GPUID = hs.GPUs[0].GPUID
			return &Options{HostSettings: hs}
		}},
		{"duplicate minor", func() *Options {
			hs := testSettings()
			hs.GPUs[1].RenderMinor = hs.GPUs[0].RenderMinor
			return &Options{HostSettings: hs}
		}},
		{"bad minor", func() *Options {
			hs := testSettings()
			hs.GPUs[0].RenderMinor = 5
			return &Options{HostSettings: hs}
		}},
		{"unsupported KFD", func() *Options {
			hs := testSettings()
			hs.KFDVersion = amdconf.KFDABIVersion{Major: 1, Minor: 2}
			return &Options{HostSettings: hs}
		}},
		{"unknown caps", func() *Options {
			return &Options{HostSettings: testSettings(), DriverCaps: 1 << 12}
		}},
	} {
		vfsObj := &vfs.VirtualFilesystem{}
		vfsObj.Init(context.Background())
		opts := tc.opts()
		if opts != nil && opts.DriverCaps == 0 {
			// Only test the intended failure, not the empty capability
			// set (see TestRegisterRejectsEmptyCaps).
			opts.DriverCaps = amdconf.DefaultDriverCaps
		}
		if _, err := Register(vfsObj, opts); err == nil {
			t.Errorf("%s: Register succeeded", tc.name)
		}
	}
}

func TestKFDScalarIoctls(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()

	var ver amdgpu.KFDGetVersionArgs
	expectErr(t, "GET_VERSION", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_VERSION, &ver), nil)
	if ver.MajorVersion != 1 || ver.MinorVersion != 23 {
		t.Errorf("GET_VERSION: got %d.%d", ver.MajorVersion, ver.MinorVersion)
	}

	clk := amdgpu.KFDGetClockCountersArgs{GPUID: gpuA}
	expectErr(t, "GET_CLOCK_COUNTERS", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS, &clk), nil)
	if clk.GPUClockCounter != 5 {
		t.Errorf("GET_CLOCK_COUNTERS: got %d", clk.GPUClockCounter)
	}
	mem := amdgpu.KFDGetAvailableMemoryArgs{GPUID: gpuB}
	expectErr(t, "AVAILABLE_MEMORY", e.ioctl(kfd, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &mem), nil)
	if mem.Available != 1<<30 {
		t.Errorf("AVAILABLE_MEMORY: got %d", mem.Available)
	}
	expectErr(t, "SET_MEMORY_POLICY", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY, &amdgpu.KFDSetMemoryPolicyArgs{GPUID: gpuA}), nil)
	expectErr(t, "SET_SCRATCH_BACKING_VA", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SET_SCRATCH_BACKING_VA, &amdgpu.KFDSetScratchBackingVAArgs{GPUID: gpuA, VAAddr: 0x1000}), nil)
	expectErr(t, "SET_TRAP_HANDLER", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER, &amdgpu.KFDSetTrapHandlerArgs{GPUID: gpuB}), nil)
	expectErr(t, "SET_XNACK_MODE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SET_XNACK_MODE, &amdgpu.KFDSetXnackModeArgs{XnackEnabled: -1}), nil)
	rt := amdgpu.KFDRuntimeEnableArgs{RDebug: 0xabc0, ModeMask: amdgpu.KFD_RUNTIME_ENABLE_MODE_ENABLE_MASK}
	expectErr(t, "RUNTIME_ENABLE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_RUNTIME_ENABLE, &rt), nil)
	if rt.RDebug != 0xabc0 {
		t.Errorf("RUNTIME_ENABLE: r_debug changed to %#x", rt.RDebug)
	}

	for _, gpu := range []uint32{0, gpuHidden, 0xdead} {
		e.expectDenied("SET_MEMORY_POLICY", kfd, amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY, &amdgpu.KFDSetMemoryPolicyArgs{GPUID: gpu}, linuxerr.EINVAL)
		e.expectDenied("GET_CLOCK_COUNTERS", kfd, amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS, &amdgpu.KFDGetClockCountersArgs{GPUID: gpu}, linuxerr.EINVAL)
		e.expectDenied("SET_SCRATCH_BACKING_VA", kfd, amdgpu.AMDKFD_IOC_SET_SCRATCH_BACKING_VA, &amdgpu.KFDSetScratchBackingVAArgs{GPUID: gpu}, linuxerr.EINVAL)
		e.expectDenied("SET_TRAP_HANDLER", kfd, amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER, &amdgpu.KFDSetTrapHandlerArgs{GPUID: gpu}, linuxerr.EINVAL)
		e.expectDenied("AVAILABLE_MEMORY", kfd, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &amdgpu.KFDGetAvailableMemoryArgs{GPUID: gpu}, linuxerr.EINVAL)
	}

	// Host errors are propagated.
	e.host.failNext[amdgpu.AMDKFD_IOC_SET_XNACK_MODE] = unix.EPERM
	expectErr(t, "SET_XNACK_MODE host failure", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SET_XNACK_MODE, &amdgpu.KFDSetXnackModeArgs{}), linuxerr.EPERM)
}

func TestKFDGetProcessApertures(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	var args amdgpu.KFDGetProcessAperturesArgs
	expectErr(t, "GET_PROCESS_APERTURES", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES, &args), nil)
	if args.NumOfNodes != 2 || args.ProcessApertures[0].GPUID != gpuA || args.ProcessApertures[1].GPUID != gpuB {
		t.Errorf("GET_PROCESS_APERTURES: got %d nodes: %+v", args.NumOfNodes, args.ProcessApertures[:2])
	}
	for i := range args.ProcessApertures {
		if args.ProcessApertures[i].GPUID == gpuHidden {
			t.Errorf("hidden GPU aperture revealed at index %d", i)
		}
	}
	if args.ProcessApertures[2] != (amdgpu.KFDProcessDeviceApertures{}) {
		t.Errorf("unused aperture slot not cleared: %+v", args.ProcessApertures[2])
	}
}

func TestKFDGetProcessAperturesNew(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()

	query := amdgpu.KFDGetProcessAperturesNewArgs{}
	expectErr(t, "query", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW, &query), nil)
	if query.NumOfNodes != 2 {
		t.Errorf("query: got %d nodes, want 2", query.NumOfNodes)
	}

	size := (&amdgpu.KFDProcessDeviceApertures{}).SizeBytes()
	for _, tc := range []struct {
		num  uint32
		want []uint32
	}{
		{4, []uint32{gpuA, gpuB}},
		{2, []uint32{gpuA, gpuB}},
		{1, []uint32{gpuA}},
	} {
		ptr := e.alloc(4 * size)
		args := amdgpu.KFDGetProcessAperturesNewArgs{KFDProcessDeviceAperturesPtr: amdgpu.P64(ptr), NumOfNodes: tc.num}
		expectErr(t, "fetch", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW, &args), nil)
		if args.KFDProcessDeviceAperturesPtr != amdgpu.P64(ptr) {
			t.Errorf("num=%d: guest pointer not restored: got %#x, want %#x", tc.num, args.KFDProcessDeviceAperturesPtr, ptr)
		}
		if args.NumOfNodes != uint32(len(tc.want)) {
			t.Errorf("num=%d: got %d nodes, want %d", tc.num, args.NumOfNodes, len(tc.want))
		}
		aps := make([]amdgpu.KFDProcessDeviceApertures, 4)
		amdgpu.CopyKFDProcessDeviceAperturesSliceIn(e.cc(), ptr, aps)
		for i, gpu := range tc.want {
			if aps[i].GPUID != gpu || aps[i].GPUVMBase != uint64(gpu)<<16 {
				t.Errorf("num=%d: aperture %d: %+v, want GPU %#x", tc.num, i, aps[i], gpu)
			}
		}
		for i := len(tc.want); i < 4; i++ {
			if aps[i] != (amdgpu.KFDProcessDeviceApertures{}) {
				t.Errorf("num=%d: aperture %d written: %+v", tc.num, i, aps[i])
			}
		}
	}
	e.expectDenied("too many nodes", kfd, amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW, &amdgpu.KFDGetProcessAperturesNewArgs{KFDProcessDeviceAperturesPtr: 0x1000, NumOfNodes: maxKFDNodes + 1}, linuxerr.EINVAL)
}

func TestKFDTileConfig(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	tile, macro := e.putU32s(make([]uint32, 8)...), e.putU32s(make([]uint32, 8)...)
	args := amdgpu.KFDGetTileConfigArgs{TileConfigPtr: amdgpu.P64(tile), MacroTileConfigPtr: amdgpu.P64(macro), NumTileConfigs: 8, NumMacroTileConfigs: 8, GPUID: gpuA}
	expectErr(t, "GET_TILE_CONFIG", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_TILE_CONFIG, &args), nil)
	if args.TileConfigPtr != amdgpu.P64(tile) || args.MacroTileConfigPtr != amdgpu.P64(macro) {
		t.Errorf("guest pointers not restored: %#x %#x", args.TileConfigPtr, args.MacroTileConfigPtr)
	}
	if args.NumTileConfigs != 4 || args.NumMacroTileConfigs != 2 || args.NumBanks != 8 {
		t.Errorf("counts: got %d, %d, banks %d", args.NumTileConfigs, args.NumMacroTileConfigs, args.NumBanks)
	}
	if got, want := e.getU32s(tile, 8), []uint32{0x100, 0x101, 0x102, 0x103, 0, 0, 0, 0}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("tile configs: got %#x, want %#x", got, want)
	}
	if got, want := e.getU32s(macro, 4), []uint32{0x200, 0x201, 0, 0}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("macro tile configs: got %#x, want %#x", got, want)
	}
	e.expectDenied("hidden GPU", kfd, amdgpu.AMDKFD_IOC_GET_TILE_CONFIG, &amdgpu.KFDGetTileConfigArgs{GPUID: gpuHidden}, linuxerr.EINVAL)
	e.expectDenied("too many tile configs", kfd, amdgpu.AMDKFD_IOC_GET_TILE_CONFIG, &amdgpu.KFDGetTileConfigArgs{GPUID: gpuA, TileConfigPtr: amdgpu.P64(tile), NumTileConfigs: maxTileConfigs + 1}, linuxerr.EINVAL)
	e.expectDenied("too many macro tile configs", kfd, amdgpu.AMDKFD_IOC_GET_TILE_CONFIG, &amdgpu.KFDGetTileConfigArgs{GPUID: gpuA, MacroTileConfigPtr: amdgpu.P64(macro), NumMacroTileConfigs: maxTileConfigs + 1}, linuxerr.EINVAL)
}

func TestKFDQueues(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()

	hidden := amdgpu.KFDCreateQueueArgs{GPUID: gpuHidden, RingSize: 4096}
	e.expectDenied("CREATE_QUEUE hidden GPU", kfd, amdgpu.AMDKFD_IOC_CREATE_QUEUE, &hidden, linuxerr.EINVAL)

	q := e.createQueue(kfd, gpuA)
	if q.QueueID == 0 || amdgpu.KFD_MMAP_GET_TYPE(q.DoorbellOffset) != amdgpu.KFD_MMAP_TYPE_DOORBELL || amdgpu.KFD_MMAP_GET_GPU_ID(q.DoorbellOffset) != gpuA {
		t.Errorf("CREATE_QUEUE: %+v", q)
	}
	if q.RingBaseAddress != 0x200000000 {
		t.Errorf("CREATE_QUEUE: GPU VA ring_base_address changed to %#x", q.RingBaseAddress)
	}
	if !kfdOf(kfd).ownsQueue(q.QueueID) {
		t.Errorf("queue %d not tracked", q.QueueID)
	}
	bogus := q.QueueID + 100

	expectErr(t, "UPDATE_QUEUE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_UPDATE_QUEUE, &amdgpu.KFDUpdateQueueArgs{QueueID: q.QueueID, RingSize: 8192}), nil)
	e.expectDenied("UPDATE_QUEUE unowned", kfd, amdgpu.AMDKFD_IOC_UPDATE_QUEUE, &amdgpu.KFDUpdateQueueArgs{QueueID: bogus}, linuxerr.EINVAL)
	gws := amdgpu.KFDAllocQueueGWSArgs{QueueID: q.QueueID, NumGWS: 1}
	expectErr(t, "ALLOC_QUEUE_GWS", e.ioctl(kfd, amdgpu.AMDKFD_IOC_ALLOC_QUEUE_GWS, &gws), nil)
	if gws.FirstGWS != 3 {
		t.Errorf("ALLOC_QUEUE_GWS: first_gws %d", gws.FirstGWS)
	}
	e.expectDenied("ALLOC_QUEUE_GWS unowned", kfd, amdgpu.AMDKFD_IOC_ALLOC_QUEUE_GWS, &amdgpu.KFDAllocQueueGWSArgs{QueueID: bogus}, linuxerr.EINVAL)

	// SET_CU_MASK stages the mask and restores the guest pointer.
	maskPtr := e.putU32s(0xffff0000, 0x0000ffff)
	cu := amdgpu.KFDSetCUMaskArgs{QueueID: q.QueueID, NumCUMask: 64, CUMaskPtr: amdgpu.P64(maskPtr)}
	expectErr(t, "SET_CU_MASK", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SET_CU_MASK, &cu), nil)
	if cu.CUMaskPtr != amdgpu.P64(maskPtr) || cu.NumCUMask != 64 {
		t.Errorf("SET_CU_MASK: guest args modified: %+v", cu)
	}
	if e.host.lastCUMaskBits != 64 || fmt.Sprint(e.host.lastCUMask) != fmt.Sprint([]uint32{0xffff0000, 0x0000ffff}) {
		t.Errorf("SET_CU_MASK: host saw %d bits %#x", e.host.lastCUMaskBits, e.host.lastCUMask)
	}
	big := make([]uint32, 64)
	for i := range big {
		big[i] = uint32(i)
	}
	bigPtr := e.putU32s(big...)
	expectErr(t, "SET_CU_MASK truncated", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SET_CU_MASK, &amdgpu.KFDSetCUMaskArgs{QueueID: q.QueueID, NumCUMask: 2048, CUMaskPtr: amdgpu.P64(bigPtr)}), nil)
	if e.host.lastCUMaskBits != maxCUMaskBits || len(e.host.lastCUMask) != 32 || e.host.lastCUMask[31] != 31 {
		t.Errorf("SET_CU_MASK truncated: host saw %d bits, %d dwords", e.host.lastCUMaskBits, len(e.host.lastCUMask))
	}
	for _, bits := range []uint32{0, 33} {
		e.expectDenied(fmt.Sprintf("SET_CU_MASK %d bits", bits), kfd, amdgpu.AMDKFD_IOC_SET_CU_MASK, &amdgpu.KFDSetCUMaskArgs{QueueID: q.QueueID, NumCUMask: bits, CUMaskPtr: amdgpu.P64(maskPtr)}, linuxerr.EINVAL)
	}
	e.expectDenied("SET_CU_MASK unowned", kfd, amdgpu.AMDKFD_IOC_SET_CU_MASK, &amdgpu.KFDSetCUMaskArgs{QueueID: bogus, NumCUMask: 32, CUMaskPtr: amdgpu.P64(maskPtr)}, linuxerr.EINVAL)

	e.expectDenied("GET_QUEUE_WAVE_STATE", kfd, amdgpu.AMDKFD_IOC_GET_QUEUE_WAVE_STATE, &amdgpu.KFDGetQueueWaveStateArgs{QueueID: q.QueueID, CtlStackAddress: 0x1000}, linuxerr.EOPNOTSUPP)

	e.expectDenied("DESTROY_QUEUE unowned", kfd, amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &amdgpu.KFDDestroyQueueArgs{QueueID: bogus}, linuxerr.EINVAL)
	expectErr(t, "DESTROY_QUEUE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &amdgpu.KFDDestroyQueueArgs{QueueID: q.QueueID}), nil)
	e.expectDenied("DESTROY_QUEUE twice", kfd, amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &amdgpu.KFDDestroyQueueArgs{QueueID: q.QueueID}, linuxerr.EINVAL)

	// Without the compute capability, queues can not be created.
	e2 := newTestEnv(t, envOpts{caps: amdconf.CapUtility})
	_, kfd2 := e2.openKFD()
	e2.expectDenied("CREATE_QUEUE without compute", kfd2, amdgpu.AMDKFD_IOC_CREATE_QUEUE, &amdgpu.KFDCreateQueueArgs{GPUID: gpuA}, linuxerr.EPERM)
	e2.expectDenied("ALLOC without compute", kfd2, amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &amdgpu.KFDAllocMemoryOfGPUArgs{GPUID: gpuA, Size: 4096, Flags: amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT}, linuxerr.EPERM)
}

func TestKFDEvents(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	e.acquireVM(kfd, gpuA, minorA)

	e.expectDenied("CREATE_EVENT hidden node", kfd, amdgpu.AMDKFD_IOC_CREATE_EVENT, &amdgpu.KFDCreateEventArgs{NodeID: gpuHidden}, linuxerr.EINVAL)
	e.expectDenied("CREATE_EVENT unowned event page", kfd, amdgpu.AMDKFD_IOC_CREATE_EVENT, &amdgpu.KFDCreateEventArgs{EventPageOffset: uint64(gpuA)<<32 | 99}, linuxerr.EINVAL)
	page := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, uint64(2*hostarch.PageSize), 0)
	ev1 := e.createEvent(kfd, page.Handle)
	ev2 := e.createEvent(kfd, 0)
	nodeEv := amdgpu.KFDCreateEventArgs{EventType: amdgpu.KFD_IOC_EVENT_HW_EXCEPTION, NodeID: gpuB}
	expectErr(t, "CREATE_EVENT node", e.ioctl(kfd, amdgpu.AMDKFD_IOC_CREATE_EVENT, &nodeEv), nil)
	bogus := uint32(1000)

	for _, cmd := range []uint32{amdgpu.AMDKFD_IOC_SET_EVENT, amdgpu.AMDKFD_IOC_RESET_EVENT} {
		expectErr(t, "SET/RESET_EVENT", e.ioctl(kfd, cmd, &amdgpu.KFDSetEventArgs{EventID: ev1}), nil)
		e.expectDenied("SET/RESET_EVENT unowned", kfd, cmd, &amdgpu.KFDSetEventArgs{EventID: bogus}, linuxerr.EINVAL)
	}

	putEvents := func(evs ...amdgpu.KFDEventData) hostarch.Addr {
		addr := e.alloc(len(evs) * (&amdgpu.KFDEventData{}).SizeBytes())
		amdgpu.CopyKFDEventDataSliceOut(e.cc(), addr, evs)
		return addr
	}
	getEvents := func(addr hostarch.Addr, n int) []amdgpu.KFDEventData {
		evs := make([]amdgpu.KFDEventData, n)
		amdgpu.CopyKFDEventDataSliceIn(e.cc(), addr, evs)
		return evs
	}

	// Successful wait: event data is copied back and the guest pointer is
	// restored.
	evPtr := putEvents(amdgpu.KFDEventData{EventID: ev1}, amdgpu.KFDEventData{EventID: ev2})
	wait := amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 2, Timeout: 10}
	expectErr(t, "WAIT_EVENTS", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &wait), nil)
	if wait.EventsPtr != amdgpu.P64(evPtr) {
		t.Errorf("WAIT_EVENTS: events_ptr not restored: %#x, want %#x", wait.EventsPtr, evPtr)
	}
	if wait.WaitResult != amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE || wait.Timeout != 10 {
		t.Errorf("WAIT_EVENTS: %+v", wait)
	}
	if evs := getEvents(evPtr, 2); evs[0].SignalEventData().LastEventAge != 77 || evs[0].EventID != ev1 || evs[1].EventID != ev2 {
		t.Errorf("WAIT_EVENTS: event data not copied back: %+v", evs)
	}

	// kfd_event_data_ext must be NULL.
	extPtr := putEvents(amdgpu.KFDEventData{EventID: ev1}, amdgpu.KFDEventData{EventID: ev2, KFDEventDataExt: 0x4000})
	e.expectDenied("WAIT_EVENTS non-NULL ext", kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(extPtr), NumEvents: 2}, linuxerr.EINVAL)
	if evs := getEvents(extPtr, 2); evs[1].KFDEventDataExt != 0x4000 {
		t.Errorf("WAIT_EVENTS: guest kfd_event_data_ext modified: %#x", evs[1].KFDEventDataExt)
	}
	badPtr := putEvents(amdgpu.KFDEventData{EventID: ev1}, amdgpu.KFDEventData{EventID: bogus})
	e.expectDenied("WAIT_EVENTS unowned", kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(badPtr), NumEvents: 2}, linuxerr.EINVAL)
	e.expectDenied("WAIT_EVENTS too many", kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: maxWaitEvents + 1}, linuxerr.EINVAL)

	// Long waits for any event are sliced so that interrupts are observed.
	e.host.waitTimeouts = nil
	e.host.waitResults = []uint32{amdgpu.KFD_IOC_WAIT_RESULT_TIMEOUT, amdgpu.KFD_IOC_WAIT_RESULT_TIMEOUT, amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE}
	infinite := amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 1, Timeout: kfdEventTimeoutInfinite}
	expectErr(t, "WAIT_EVENTS infinite", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &infinite), nil)
	if len(e.host.waitTimeouts) != 3 || infinite.WaitResult != amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE || infinite.Timeout != kfdEventTimeoutInfinite {
		t.Errorf("WAIT_EVENTS infinite: host timeouts %v, args %+v", e.host.waitTimeouts, infinite)
	}
	for _, to := range e.host.waitTimeouts {
		if to > waitEventsSliceMS {
			t.Errorf("WAIT_EVENTS slice of %d ms", to)
		}
	}
	e.host.waitTimeouts = nil
	e.host.waitResults = []uint32{amdgpu.KFD_IOC_WAIT_RESULT_TIMEOUT}
	e.interrupted = true
	expectErr(t, "WAIT_EVENTS interrupted", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 1, Timeout: kfdEventTimeoutInfinite}), linuxerr.ERESTARTSYS)
	e.interrupted = false

	// resetWaits clears the mock's wait history and queues results.
	resetWaits := func(results ...uint32) {
		e.host.waitTimeouts, e.host.waitNumEvents, e.host.waitForAll = nil, nil, nil
		e.host.waitResults = results
	}
	const (
		complete = amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE
		timedOut = amdgpu.KFD_IOC_WAIT_RESULT_TIMEOUT
	)

	// A finite wait for any event reports the remaining time (here, two
	// 100 ms slices elapsed before an event fired), like Linux's
	// kfd_wait_on_events().
	resetWaits(timedOut, timedOut, complete)
	anyWait := amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 2, Timeout: 1000}
	expectErr(t, "WAIT_EVENTS any finite", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &anyWait), nil)
	if fmt.Sprint(e.host.waitTimeouts) != "[100 100 100]" || anyWait.Timeout != 800 || anyWait.WaitResult != complete || anyWait.EventsPtr != amdgpu.P64(evPtr) {
		t.Errorf("WAIT_EVENTS any finite: host timeouts %v, args %+v", e.host.waitTimeouts, anyWait)
	}
	// ... or 0 if it timed out (after a final poll).
	resetWaits(timedOut, timedOut, timedOut, timedOut)
	anyWait = amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 2, Timeout: 250}
	expectErr(t, "WAIT_EVENTS any timeout", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &anyWait), nil)
	if fmt.Sprint(e.host.waitTimeouts) != "[100 100 50 0]" || anyWait.Timeout != 0 || anyWait.WaitResult != timedOut {
		t.Errorf("WAIT_EVENTS any timeout: host timeouts %v, args %+v", e.host.waitTimeouts, anyWait)
	}

	// Long waits for all events wait for each event in turn, in slices.
	resetWaits()
	all := amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 2, WaitForAll: 1, Timeout: 5000}
	expectErr(t, "WAIT_EVENTS all", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &all), nil)
	if fmt.Sprint(e.host.waitTimeouts) != "[100 100]" || fmt.Sprint(e.host.waitNumEvents) != "[1 1]" || fmt.Sprint(e.host.waitForAll) != "[0 0]" {
		t.Errorf("WAIT_EVENTS all: host timeouts %v, num_events %v, wait_for_all %v", e.host.waitTimeouts, e.host.waitNumEvents, e.host.waitForAll)
	}
	if all.WaitResult != complete || all.Timeout != 5000 || all.EventsPtr != amdgpu.P64(evPtr) || all.NumEvents != 2 || all.WaitForAll != 1 {
		t.Errorf("WAIT_EVENTS all: %+v", all)
	}
	// Short waits for all events are a single host wait.
	resetWaits()
	expectErr(t, "WAIT_EVENTS all short", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 2, WaitForAll: 1, Timeout: 50}), nil)
	if fmt.Sprint(e.host.waitTimeouts) != "[50]" || fmt.Sprint(e.host.waitNumEvents) != "[2]" || fmt.Sprint(e.host.waitForAll) != "[1]" {
		t.Errorf("WAIT_EVENTS all short: host timeouts %v, num_events %v", e.host.waitTimeouts, e.host.waitNumEvents)
	}
	// An infinite wait for all events observes interrupts after a subset of
	// the events fired, without waiting for the consumed events again.
	resetWaits(complete, timedOut, timedOut)
	checks := 0
	e.onInterruptCheck = func() {
		checks++
		if checks == 2 {
			e.mu.Lock()
			e.interrupted = true
			e.mu.Unlock()
		}
	}
	expectErr(t, "WAIT_EVENTS all interrupted", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 2, WaitForAll: 1, Timeout: kfdEventTimeoutInfinite}), linuxerr.ERESTARTSYS)
	e.onInterruptCheck = nil
	e.interrupted = false
	if fmt.Sprint(e.host.waitTimeouts) != "[100 100 100]" || fmt.Sprint(e.host.waitNumEvents) != "[1 1 1]" {
		t.Errorf("WAIT_EVENTS all interrupted: host timeouts %v, num_events %v", e.host.waitTimeouts, e.host.waitNumEvents)
	}
	// A finite wait for all events times out on a later event.
	resetWaits(complete, timedOut, timedOut, timedOut, timedOut)
	all = amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 2, WaitForAll: 1, Timeout: 300}
	expectErr(t, "WAIT_EVENTS all timeout", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &all), nil)
	if fmt.Sprint(e.host.waitTimeouts) != "[100 100 100 100 0]" || all.WaitResult != timedOut || all.Timeout != 0 {
		t.Errorf("WAIT_EVENTS all timeout: host timeouts %v, args %+v", e.host.waitTimeouts, all)
	}
	resetWaits()

	e.expectDenied("DESTROY_EVENT unowned", kfd, amdgpu.AMDKFD_IOC_DESTROY_EVENT, &amdgpu.KFDDestroyEventArgs{EventID: bogus}, linuxerr.EINVAL)
	expectErr(t, "DESTROY_EVENT", e.ioctl(kfd, amdgpu.AMDKFD_IOC_DESTROY_EVENT, &amdgpu.KFDDestroyEventArgs{EventID: ev2}), nil)
	e.expectDenied("SET_EVENT destroyed", kfd, amdgpu.AMDKFD_IOC_SET_EVENT, &amdgpu.KFDSetEventArgs{EventID: ev2}, linuxerr.EINVAL)
}

func TestKFDAllocFree(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	// Buffer objects on gpuA may only be mmapped through the render node
	// file bound by ACQUIRE_VM (rA), including through dup(2)s of it (which
	// share the file description), but not through another open(2) of the
	// same render node (rA2), as in Linux, which grants the mmap offset to
	// the bound drm_file only.
	rA := e.acquireVM(kfd, gpuA, minorA)
	rADup := e.fileAt(e.install(rA))
	_, rA2 := e.openRender(minorA)
	_, rB := e.openRender(minorB)
	renderA := drmOf(rA).id

	ps := uint64(hostarch.PageSize)
	mmapRender := func(f *vfs.FileDescription, off uint64) error {
		opts := &memmap.MMapOpts{Length: ps, Offset: off, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
		err := f.ConfigureMMap(e.ctx, opts)
		if err == nil {
			opts.MappingIdentity.DecRef(e.ctx)
		}
		return err
	}

	gtt := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, 3*ps, 0)
	if gtt.Handle == 0 || gtt.MmapOffset == 0 || kfdOf(kfd).memObj(gtt.Handle) == nil {
		t.Fatalf("GTT alloc: %+v", gtt)
	}
	tok, ok := e.amdp.LookupMMapOffset(renderA, minorA, gtt.MmapOffset, 3*ps)
	if !ok || tok.memType != hostarch.MemoryTypeWriteBack {
		t.Errorf("GTT mmap token: %+v, %v", tok, ok)
	}
	expectErr(t, "mmap GTT on renderD128", mmapRender(rA, gtt.MmapOffset), nil)
	expectErr(t, "mmap GTT subrange on renderD128", mmapRender(rA, gtt.MmapOffset+2*ps), nil)
	expectErr(t, "mmap past GTT on renderD128", mmapRender(rA, gtt.MmapOffset+3*ps), linuxerr.EACCES)
	expectErr(t, "mmap GTT on dup of bound renderD128", mmapRender(rADup, gtt.MmapOffset), nil)
	expectErr(t, "mmap GTT on separate open of renderD128", mmapRender(rA2, gtt.MmapOffset), linuxerr.EACCES)
	if _, ok := e.amdp.LookupMMapOffset(drmOf(rA2).id, minorA, gtt.MmapOffset, ps); ok {
		t.Errorf("GTT mmap token authorized for a separate open of renderD128")
	}
	expectErr(t, "mmap GTT on renderD129", mmapRender(rB, gtt.MmapOffset), linuxerr.EACCES)

	vram := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM, ps, 0)
	if tok, ok := e.amdp.LookupMMapOffset(renderA, minorA, vram.MmapOffset, ps); !ok || tok.memType != hostarch.MemoryTypeWriteCombine {
		t.Errorf("VRAM mmap token: %+v, %v", tok, ok)
	}
	doorbell := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_DOORBELL, ps, 0)
	mmio := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_MMIO_REMAP, ps, 0)
	if _, ok := e.amdp.LookupMMapOffset(renderA, minorA, doorbell.MmapOffset, ps); ok {
		t.Errorf("doorbell BO authorized on render node")
	}
	if amdgpu.KFD_MMAP_GET_TYPE(mmio.MmapOffset) != amdgpu.KFD_MMAP_TYPE_MMIO {
		t.Errorf("MMIO offset %#x", mmio.MmapOffset)
	}
	if n := e.amdp.numMMapTokens(); n != 2 {
		t.Errorf("mmap tokens: got %d, want 2", n)
	}

	e.expectDenied("zero size", kfd, amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &amdgpu.KFDAllocMemoryOfGPUArgs{GPUID: gpuA, Flags: amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT}, linuxerr.EINVAL)
	e.expectDenied("no domain", kfd, amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &amdgpu.KFDAllocMemoryOfGPUArgs{GPUID: gpuA, Size: 4096, Flags: amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE}, linuxerr.EINVAL)
	e.expectDenied("two domains", kfd, amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &amdgpu.KFDAllocMemoryOfGPUArgs{GPUID: gpuA, Size: 4096, Flags: amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT | amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR}, linuxerr.EINVAL)
	e.expectDenied("hidden GPU", kfd, amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &amdgpu.KFDAllocMemoryOfGPUArgs{GPUID: gpuHidden, Size: 4096, Flags: amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT}, linuxerr.EINVAL)

	e.expectDenied("FREE unowned", kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: gtt.Handle + 100}, linuxerr.EINVAL)
	expectErr(t, "FREE GTT", e.ioctl(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: gtt.Handle}), nil)
	if kfdOf(kfd).memObj(gtt.Handle) != nil {
		t.Errorf("freed handle still tracked")
	}
	expectErr(t, "mmap freed GTT", mmapRender(rA, gtt.MmapOffset), linuxerr.EACCES)
	e.expectDenied("FREE twice", kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: gtt.Handle}, linuxerr.EINVAL)

	// A host failure keeps the object (and its token).
	e.host.failNext[amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU] = unix.EIO
	expectErr(t, "FREE host failure", e.ioctl(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: vram.Handle}), linuxerr.EIO)
	if kfdOf(kfd).memObj(vram.Handle) == nil {
		t.Errorf("handle dropped after failed FREE")
	}
	if _, ok := e.amdp.LookupMMapOffset(renderA, minorA, vram.MmapOffset, ps); !ok {
		t.Errorf("token dropped after failed FREE")
	}
}

func TestKFDMapUnmapPartialSuccess(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	bo := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM, uint64(hostarch.PageSize), 0)

	ids := e.putU32s(gpuA, gpuB)
	e.host.mapFailAt = 1
	args := amdgpu.KFDMapMemoryToGPUArgs{Handle: bo.Handle, DeviceIDsArrayPtr: amdgpu.P64(ids), NDevices: 2}
	expectErr(t, "MAP partial", e.ioctl(kfd, amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU, &args), linuxerr.EIO)
	if args.NSuccess != 1 || args.DeviceIDsArrayPtr != amdgpu.P64(ids) || args.NDevices != 2 {
		t.Errorf("MAP partial: %+v", args)
	}
	if got := kfdOf(kfd).mapped(bo.Handle); fmt.Sprint(got) != fmt.Sprint([]uint32{gpuA}) {
		t.Errorf("MAP partial: mapped on %v", got)
	}
	// Retrying resumes at n_success.
	expectErr(t, "MAP retry", e.ioctl(kfd, amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU, &args), nil)
	if args.NSuccess != 2 || args.DeviceIDsArrayPtr != amdgpu.P64(ids) {
		t.Errorf("MAP retry: %+v", args)
	}
	if got := kfdOf(kfd).mapped(bo.Handle); fmt.Sprint(got) != fmt.Sprint([]uint32{gpuA, gpuB}) {
		t.Errorf("MAP retry: mapped on %v", got)
	}
	if got := e.getU32s(ids, 2); got[0] != gpuA || got[1] != gpuB {
		t.Errorf("guest device array modified: %#x", got)
	}

	unmapArgs := amdgpu.KFDUnmapMemoryFromGPUArgs{Handle: bo.Handle, DeviceIDsArrayPtr: amdgpu.P64(e.putU32s(gpuB)), NDevices: 1}
	expectErr(t, "UNMAP", e.ioctl(kfd, amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, &unmapArgs), nil)
	if unmapArgs.NSuccess != 1 {
		t.Errorf("UNMAP: %+v", unmapArgs)
	}
	if got := kfdOf(kfd).mapped(bo.Handle); fmt.Sprint(got) != fmt.Sprint([]uint32{gpuA}) {
		t.Errorf("UNMAP: mapped on %v", got)
	}

	for _, tc := range []struct {
		name string
		args amdgpu.KFDMapMemoryToGPUArgs
	}{
		{"hidden GPU", amdgpu.KFDMapMemoryToGPUArgs{Handle: bo.Handle, DeviceIDsArrayPtr: amdgpu.P64(e.putU32s(gpuA, gpuHidden)), NDevices: 2}},
		{"no devices", amdgpu.KFDMapMemoryToGPUArgs{Handle: bo.Handle, DeviceIDsArrayPtr: amdgpu.P64(ids), NDevices: 0}},
		{"too many devices", amdgpu.KFDMapMemoryToGPUArgs{Handle: bo.Handle, DeviceIDsArrayPtr: amdgpu.P64(ids), NDevices: maxKFDNodes + 1}},
		{"n_success > n_devices", amdgpu.KFDMapMemoryToGPUArgs{Handle: bo.Handle, DeviceIDsArrayPtr: amdgpu.P64(ids), NDevices: 2, NSuccess: 3}},
		{"unowned handle", amdgpu.KFDMapMemoryToGPUArgs{Handle: bo.Handle + 1, DeviceIDsArrayPtr: amdgpu.P64(ids), NDevices: 2}},
	} {
		a := tc.args
		e.expectDenied("MAP "+tc.name, kfd, amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU, &a, linuxerr.EINVAL)
		u := amdgpu.KFDUnmapMemoryFromGPUArgs(tc.args)
		e.expectDenied("UNMAP "+tc.name, kfd, amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, &u, linuxerr.EINVAL)
	}
}

func TestKFDUserptrLifecycle(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	render := e.acquireVM(kfd, gpuA, minorA)
	ps := uint64(hostarch.PageSize)
	const off = 0x80
	guestAddr := uint64(e.guest.base) + 2*ps + off
	e.guest.page(2)[off] = 0x42

	bo := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, 2*ps, guestAddr)
	if bo.MmapOffset != guestAddr {
		t.Errorf("USERPTR: sentry address leaked to guest: mmap_offset %#x, want %#x", bo.MmapOffset, guestAddr)
	}
	if e.host.lastUserptrVA == guestAddr || e.host.lastUserptrVA%ps != off {
		t.Errorf("USERPTR: host saw %#x", e.host.lastUserptrVA)
	}
	if b := e.host.primary.bos[bo.Handle].userptrByte; b != 0x42 {
		t.Errorf("USERPTR: host read %#x through the mirror, want 0x42", b)
	}
	if _, ok := e.amdp.LookupMMapOffset(drmOf(render).id, minorA, guestAddr, ps); ok || e.amdp.numMMapTokens() != 0 {
		t.Errorf("USERPTR registered a render node mmap token")
	}
	obj := kfdOf(kfd).memObj(bo.Handle)
	if obj == nil || obj.mirror == nil || obj.mirror.Released() {
		t.Fatalf("USERPTR mirror not tracked: %+v", obj)
	}
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 3 {
		t.Errorf("pinned pages: got %d, want 3", pinned)
	}
	if !e.mops.lastPinAt.Write {
		t.Errorf("WRITABLE USERPTR not pinned for writing")
	}

	// The pages stay pinned while the BO is mapped, including when the host
	// refuses to free it.
	expectErr(t, "MAP", e.mapBO(kfd, bo.Handle, gpuA), nil)
	expectErr(t, "FREE while mapped", e.ioctl(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: bo.Handle}), linuxerr.EBUSY)
	if obj.mirror.Released() || e.log.count("mirror:unpin") != 0 {
		t.Errorf("mirror released while the host still references it")
	}
	unmap := amdgpu.KFDUnmapMemoryFromGPUArgs{Handle: bo.Handle, DeviceIDsArrayPtr: amdgpu.P64(e.putU32s(gpuA)), NDevices: 1}
	expectErr(t, "UNMAP", e.ioctl(kfd, amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, &unmap), nil)
	e.log.reset()
	expectErr(t, "FREE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: bo.Handle}), nil)
	if !obj.mirror.Released() {
		t.Errorf("mirror not released after FREE")
	}
	if free, unpin := e.log.index(fmt.Sprintf("free:%#x", bo.Handle)), e.log.index("mirror:unpin"); free < 0 || unpin < 0 || free > unpin {
		t.Errorf("FREE order: %v", e.log.snapshot())
	}
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 {
		t.Errorf("pinned pages after FREE: %d", pinned)
	}

	// Without KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, writable guest memory is
	// still pinned for writing, since the host faults userptrs for writing.
	ro := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR, ps, uint64(e.guest.base))
	if !e.mops.lastPinAt.Write {
		t.Errorf("!WRITABLE USERPTR of writable memory not pinned for writing")
	}
	expectErr(t, "FREE !WRITABLE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: ro.Handle}), nil)
	// ... and read-only guest memory (here backed by memory that the sentry
	// maps writable) is rejected without reaching the host, rather than
	// mirrored read-only: the host would fault the sentry's writable
	// mapping for writing, bypassing the guest's permissions.
	e.guest.readOnly = true
	pinsBefore, _, _, _, _ := e.mops.stats()
	before := e.hostCalls()
	_, err := e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR, ps, uint64(e.guest.base))
	expectErr(t, "!WRITABLE USERPTR of read-only memory", err, linuxerr.EFAULT)
	if pins, _, pinned, _, _ := e.mops.stats(); pins != pinsBefore+1 || !e.mops.lastPinAt.Write || pinned != 0 {
		t.Errorf("!WRITABLE USERPTR of read-only memory: pins %d->%d (last %v), %d pinned", pinsBefore, pins, e.mops.lastPinAt, pinned)
	}
	if e.hostCalls() != before {
		t.Errorf("!WRITABLE USERPTR of read-only memory reached the host")
	}
	// WRITABLE USERPTR of read-only memory fails without reaching the host.
	_, err = e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, ps, uint64(e.guest.base))
	expectErr(t, "WRITABLE USERPTR of read-only memory", err, linuxerr.EFAULT)
	if e.hostCalls() != before {
		t.Errorf("WRITABLE USERPTR of read-only memory reached the host")
	}
	e.guest.readOnly = false

	// A host failure releases the mirror immediately and restores the guest
	// address.
	e.host.failNext[amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU] = unix.ENOMEM
	failed, err := e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, ps, guestAddr)
	expectErr(t, "USERPTR host failure", err, linuxerr.ENOMEM)
	if failed.MmapOffset != guestAddr {
		t.Errorf("USERPTR host failure: mmap_offset %#x, want %#x", failed.MmapOffset, guestAddr)
	}
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 {
		t.Errorf("pinned pages after failed USERPTR: %d", pinned)
	}
	_, err = e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR, maxMirrorLen+1, guestAddr)
	expectErr(t, "USERPTR too large", err, linuxerr.EINVAL)
}

func TestKFDReleaseTeardownOrder(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	guestFD, kfd := e.openKFD()
	impl := kfdOf(kfd)
	e.acquireVM(kfd, gpuA, minorA)

	q := e.createQueue(kfd, gpuA)
	page := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, uint64(hostarch.PageSize), 0)
	expectErr(t, "MAP event page", e.mapBO(kfd, page.Handle, gpuA), nil)
	ev := e.createEvent(kfd, page.Handle)
	userptr := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, uint64(4*hostarch.PageSize), uint64(e.guest.base))
	expectErr(t, "MAP userptr", e.mapBO(kfd, userptr.Handle, gpuA, gpuB), nil)
	mirror := impl.memObj(userptr.Handle).mirror
	if e.amdp.numMMapTokens() != 1 || e.amdp.primary() != impl {
		t.Fatalf("setup: tokens %d, primary %p", e.amdp.numMMapTokens(), e.amdp.primary())
	}

	// The guest exits without freeing anything.
	e.log.reset()
	e.closeFD(guestFD)

	idx := func(prefix string) int {
		i := e.log.index(prefix)
		if i < 0 {
			t.Errorf("no %q in %v", prefix, e.log.snapshot())
		}
		return i
	}
	destroyQ := idx(fmt.Sprintf("destroy_queue:%d", q.QueueID))
	unmapU := idx(fmt.Sprintf("unmap:%#x", userptr.Handle))
	freeU := idx(fmt.Sprintf("free:%#x", userptr.Handle))
	unmapP := idx(fmt.Sprintf("unmap:%#x", page.Handle))
	destroyE := idx(fmt.Sprintf("destroy_event:%d", ev))
	unpin := idx("mirror:unpin")
	for _, step := range []int{unmapU, unmapP, freeU} {
		if destroyQ > step {
			t.Errorf("queues must be destroyed before memory is unmapped or freed: %v", e.log.snapshot())
		}
	}
	if unmapU > freeU || freeU > destroyE || destroyE > unpin {
		t.Errorf("teardown order: %v", e.log.snapshot())
	}
	if !mirror.Released() {
		t.Errorf("mirror not released")
	}
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 {
		t.Errorf("pinned pages after release: %d", pinned)
	}
	if e.amdp.numMMapTokens() != 0 {
		t.Errorf("mmap tokens after release: %d", e.amdp.numMMapTokens())
	}
	if e.amdp.primary() != nil {
		t.Errorf("primary KFD FD not cleared")
	}
	if impl.memmapFile.FD() != -1 {
		t.Errorf("host FD not closed")
	}
	p := e.host.primary
	if len(p.queues) != 0 || len(p.events) != 0 {
		t.Errorf("host state leaked: queues %v events %v", p.queues, p.events)
	}
	// Linux refuses to free the signal event page, which Release tolerates.
	if len(p.bos) != 1 || p.bos[page.Handle] == nil {
		t.Errorf("host BOs after release: %v", p.bos)
	}
	if e.log.index("notifier:remove") < 0 {
		t.Errorf("FD not removed from fdnotifier")
	}
}

func TestKFDMultiProcess(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	fd1, kfd1 := e.openKFD()
	if kfdOf(kfd1).isSecondary || e.amdp.primary() != kfdOf(kfd1) || e.log.count("create_process") != 0 {
		t.Fatalf("first FD is not primary")
	}
	_, kfd2 := e.openKFD()
	if !kfdOf(kfd2).isSecondary || e.log.count("create_process") != 1 || e.amdp.primary() != kfdOf(kfd1) {
		t.Fatalf("second FD is not secondary: %v", e.log.snapshot())
	}

	ps := uint64(hostarch.PageSize)
	// USERPTR is unsupported in secondary contexts.
	pinsBefore, _, _, _, _ := e.mops.stats()
	e.expectDenied("secondary USERPTR", kfd2, amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &amdgpu.KFDAllocMemoryOfGPUArgs{GPUID: gpuA, Size: ps, MmapOffset: uint64(e.guest.base), Flags: amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR}, linuxerr.EOPNOTSUPP)
	if pins, _, _, _, _ := e.mops.stats(); pins != pinsBefore {
		t.Errorf("secondary USERPTR pinned guest memory")
	}

	// Objects are isolated between FDs.
	q1 := e.createQueue(kfd1, gpuA)
	ev1 := e.createEvent(kfd1, 0)
	bo1 := e.mustAllocBO(kfd1, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, ps, 0)
	e.expectDenied("FD2 DESTROY_QUEUE of FD1", kfd2, amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &amdgpu.KFDDestroyQueueArgs{QueueID: q1.QueueID}, linuxerr.EINVAL)
	e.expectDenied("FD2 SET_EVENT of FD1", kfd2, amdgpu.AMDKFD_IOC_SET_EVENT, &amdgpu.KFDSetEventArgs{EventID: ev1}, linuxerr.EINVAL)
	e.expectDenied("FD2 FREE of FD1", kfd2, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: bo1.Handle}, linuxerr.EINVAL)
	e.expectDenied("FD2 EXPORT of FD1", kfd2, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &amdgpu.KFDExportDMABufArgs{Handle: bo1.Handle}, linuxerr.EINVAL)
	q2 := e.createQueue(kfd2, gpuB)
	e.expectDenied("FD1 UPDATE_QUEUE of FD2", kfd1, amdgpu.AMDKFD_IOC_UPDATE_QUEUE, &amdgpu.KFDUpdateQueueArgs{QueueID: q2.QueueID + 10}, linuxerr.EINVAL)
	if !kfdOf(kfd2).ownsQueue(q2.QueueID) {
		t.Errorf("FD2 does not own its queue")
	}

	// Closing the primary FD lets a new FD take over the primary context.
	e.closeFD(fd1)
	if e.amdp.primary() != nil {
		t.Fatalf("primary not cleared on close")
	}
	_, kfd3 := e.openKFD()
	if kfdOf(kfd3).isSecondary || e.amdp.primary() != kfdOf(kfd3) || e.log.count("create_process") != 1 {
		t.Errorf("third FD did not become primary: %v", e.log.snapshot())
	}
	_ = e.mustAllocBO(kfd3, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR, ps, uint64(e.guest.base))

	// CREATE_PROCESS failure fails the open and closes the host FD.
	e.log.reset()
	e.host.failNext[amdgpu.AMDKFD_IOC_CREATE_PROCESS] = unix.ENOMEM
	if f, err := e.open(e.info.KFDMajor, 0); err == nil {
		f.DecRef(e.ctx)
		t.Errorf("open succeeded despite CREATE_PROCESS failure")
	}
	if e.log.count("close:kfd") != 1 {
		t.Errorf("host FD not closed after CREATE_PROCESS failure: %v", e.log.snapshot())
	}

	// The guest may not create processes itself.
	e.expectDenied("guest CREATE_PROCESS", kfd2, amdgpu.AMDKFD_IOC_CREATE_PROCESS, &amdgpu.KFDGetVersionArgs{}, linuxerr.EPERM)
}

func TestKFDNoCreateProcess(t *testing.T) {
	e := newTestEnv(t, envOpts{noCreateProcess: true})
	fd1, _ := e.openKFD()
	if f, err := e.open(e.info.KFDMajor, 0); !linuxerr.Equals(linuxerr.EBUSY, err) {
		if err == nil {
			f.DecRef(e.ctx)
		}
		t.Errorf("second open: got %v, want EBUSY", err)
	}
	if e.log.count("close:kfd") != 1 || e.log.count("create_process") != 0 {
		t.Errorf("second open: %v", e.log.snapshot())
	}
	e.closeFD(fd1)
	_, kfd := e.openKFD()
	if e.amdp.primary() != kfdOf(kfd) {
		t.Errorf("reopen did not become primary")
	}
}

func TestKFDAcquireVM(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	rA, rAFile := e.openRender(minorA)
	rB, _ := e.openRender(minorB)
	kfdGuest, _ := e.openKFD()
	dummy := e.installDummyFD()

	other := newTestEnv(t, envOpts{})
	_, otherRender := other.openRender(minorA)
	wrongProxy := e.install(otherRender)

	for _, tc := range []struct {
		name  string
		drmFD int32
		gpuID uint32
		want  *gerrors.Error
	}{
		{"bad FD", 999, gpuA, linuxerr.EBADF},
		{"non-proxy FD", dummy, gpuA, linuxerr.EINVAL},
		{"KFD FD", kfdGuest, gpuA, linuxerr.EINVAL},
		{"other amdproxy's render FD", wrongProxy, gpuA, linuxerr.EINVAL},
		{"other GPU's render FD", rB, gpuA, linuxerr.EINVAL},
		{"hidden GPU", rA, gpuHidden, linuxerr.EINVAL},
	} {
		e.expectDenied("ACQUIRE_VM "+tc.name, kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(tc.drmFD), GPUID: tc.gpuID}, tc.want)
	}

	args := amdgpu.KFDAcquireVMArgs{DRMFD: uint32(rA), GPUID: gpuA}
	expectErr(t, "ACQUIRE_VM", e.ioctl(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &args), nil)
	if e.host.lastAcquireFD != rAFile.Impl().(*drmRenderFD).hostFD {
		t.Errorf("host saw DRM FD %d, want host FD %d", e.host.lastAcquireFD, rAFile.Impl().(*drmRenderFD).hostFD)
	}
	if args.DRMFD != uint32(rA) {
		t.Errorf("guest drm_fd modified: %d", args.DRMFD)
	}
	impl := kfdOf(kfd)
	impl.mu.Lock()
	_, ok := impl.acquiredVMs[gpuA]
	impl.mu.Unlock()
	if !ok {
		t.Errorf("acquired VM not recorded")
	}
	expectErr(t, "ACQUIRE_VM B", e.ioctl(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(rB), GPUID: gpuB}), nil)

	// The render node bound by ACQUIRE_VM remains usable for DRM ioctls.
	var gc amdgpu.DRMGetCap
	gc.Capability = amdgpu.DRM_CAP_SYNCOBJ
	expectErr(t, "render GET_CAP", e.ioctl(rAFile, amdgpu.DRM_IOCTL_GET_CAP, &gc), nil)
	if gc.Value != 1 {
		t.Errorf("render GET_CAP: value %d", gc.Value)
	}
	// Non-DRM ioctls fail with ENOTTY, and malformed DRM ioctls with EINVAL.
	_, err := rAFile.Ioctl(e.ctx, e.mem, 0, arch.SyscallArguments{{}, {Value: uintptr(amdgpu.AMDKFD_IOC_GET_VERSION)}, {Value: 0x1000}})
	expectErr(t, "render KFD ioctl", err, linuxerr.ENOTTY)
	_, err = rAFile.Ioctl(e.ctx, e.mem, 0, arch.SyscallArguments{{}, {Value: uintptr(amdgpu.DRM_IOWR(0x40, 8))}, {Value: 0x1000}})
	expectErr(t, "render GEM_CREATE with wrong size", err, linuxerr.EINVAL)
}

func TestKFDDMABuf(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	bo := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM, uint64(hostarch.PageSize), 0)

	// EXPORT_DMABUF wraps the host dma-buf.
	exp := amdgpu.KFDExportDMABufArgs{Handle: bo.Handle, Flags: linux.O_RDWR}
	expectErr(t, "EXPORT_DMABUF", e.ioctl(kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &exp), nil)
	if exp.Flags != linux.O_RDWR {
		t.Errorf("EXPORT_DMABUF: guest flags modified: %#x", exp.Flags)
	}
	if e.host.lastExportFlags != linux.O_RDWR|linux.O_CLOEXEC {
		t.Errorf("EXPORT_DMABUF: host flags %#x", e.host.lastExportFlags)
	}
	dmabufGuest := int32(exp.DMABufFD)
	dfd, ok := e.fileAt(dmabufGuest).Impl().(*dmabufFD)
	if !ok || dfd.amdp != e.amdp || e.host.file(dfd.hostFD).kind != "dmabuf" {
		t.Fatalf("EXPORT_DMABUF: guest FD %d is %T", dmabufGuest, e.fileAt(dmabufGuest).Impl())
	}
	// The dma-buf is mapped with the exporter's caching mode (VRAM is
	// write-combined), and O_CLOEXEC is only set on the guest FD if
	// requested.
	if dfd.memType != hostarch.MemoryTypeWriteCombine || dfd.memmapFile.MemoryType() != hostarch.MemoryTypeWriteCombine || dfd.size != uint64(hostarch.PageSize) {
		t.Errorf("EXPORT_DMABUF VRAM: size %d, memType %v, file memType %v", dfd.size, dfd.memType, dfd.memmapFile.MemoryType())
	}
	stat, err := dfd.vfsfd.Stat(e.ctx, vfs.StatOptions{})
	if err != nil || stat.Size != uint64(hostarch.PageSize) || stat.Blocks != stat.Size/512 {
		t.Fatalf("exported VRAM stat size=%d blocks=%d err=%v", stat.Size, stat.Blocks, err)
	}
	if e.isCloexec(dmabufGuest) {
		t.Errorf("EXPORT_DMABUF without O_CLOEXEC: guest FD is close-on-exec")
	}
	gttBO := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, 2*uint64(hostarch.PageSize), 0)
	gttExp := amdgpu.KFDExportDMABufArgs{Handle: gttBO.Handle, Flags: linux.O_RDWR | linux.O_CLOEXEC}
	expectErr(t, "EXPORT_DMABUF GTT", e.ioctl(kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &gttExp), nil)
	gttDFD := e.fileAt(int32(gttExp.DMABufFD)).Impl().(*dmabufFD)
	if gttDFD.memType != hostarch.MemoryTypeWriteBack || gttDFD.memmapFile.MemoryType() != hostarch.MemoryTypeWriteBack || gttDFD.size != 2*uint64(hostarch.PageSize) {
		t.Errorf("EXPORT_DMABUF GTT: size %d, memType %v", gttDFD.size, gttDFD.memType)
	}
	if !e.isCloexec(int32(gttExp.DMABufFD)) {
		t.Errorf("EXPORT_DMABUF with O_CLOEXEC: guest FD is not close-on-exec")
	}
	if dfd.hostFD == dmabufGuest {
		t.Logf("note: guest and host dma-buf FD numbers coincide")
	}
	e.expectDenied("EXPORT bad flags", kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &amdgpu.KFDExportDMABufArgs{Handle: bo.Handle, Flags: linux.O_NONBLOCK}, linuxerr.EINVAL)
	e.expectDenied("EXPORT unowned", kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &amdgpu.KFDExportDMABufArgs{Handle: bo.Handle + 100}, linuxerr.EINVAL)
	e.host.failNext[amdgpu.AMDKFD_IOC_EXPORT_DMABUF] = unix.ENOMEM
	failed := amdgpu.KFDExportDMABufArgs{Handle: bo.Handle, DMABufFD: 12345}
	expectErr(t, "EXPORT host failure", e.ioctl(kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &failed), linuxerr.ENOMEM)
	if failed.DMABufFD != 12345 {
		t.Errorf("EXPORT host failure: dmabuf_fd %d", failed.DMABufFD)
	}

	// IMPORT_DMABUF unwraps it.
	imp := amdgpu.KFDImportDMABufArgs{VAAddr: 0x300000000, GPUID: gpuB, DMABufFD: uint32(dmabufGuest)}
	expectErr(t, "IMPORT_DMABUF", e.ioctl(kfd, amdgpu.AMDKFD_IOC_IMPORT_DMABUF, &imp), nil)
	if imp.DMABufFD != uint32(dmabufGuest) || imp.Handle == 0 {
		t.Errorf("IMPORT_DMABUF: %+v", imp)
	}
	if obj := kfdOf(kfd).memObj(imp.Handle); obj == nil || !obj.imported || obj.gpuID != gpuB || obj.size != uint64(hostarch.PageSize) || obj.memType != hostarch.MemoryTypeWriteCombine {
		t.Errorf("imported handle not tracked: %+v", obj)
	}
	expectErr(t, "MAP imported", e.mapBO(kfd, imp.Handle, gpuB), nil)
	kfdGuest, _ := e.openKFD()
	dummy := e.installDummyFD()
	for _, tc := range []struct {
		name string
		fd   int32
		gpu  uint32
		want *gerrors.Error
	}{
		{"bad FD", 999, gpuA, linuxerr.EBADF},
		{"non-proxy FD", dummy, gpuA, linuxerr.EINVAL},
		{"KFD FD", kfdGuest, gpuA, linuxerr.EINVAL},
		{"hidden GPU", dmabufGuest, gpuHidden, linuxerr.EINVAL},
	} {
		e.expectDenied("IMPORT "+tc.name, kfd, amdgpu.AMDKFD_IOC_IMPORT_DMABUF, &amdgpu.KFDImportDMABufArgs{GPUID: tc.gpu, DMABufFD: uint32(tc.fd)}, tc.want)
		if tc.name != "hidden GPU" {
			e.expectDenied("GET_DMABUF_INFO "+tc.name, kfd, amdgpu.AMDKFD_IOC_GET_DMABUF_INFO, &amdgpu.KFDGetDMABufInfoArgs{DMABufFD: uint32(tc.fd)}, tc.want)
		}
	}

	// GET_DMABUF_INFO stages metadata.
	metaPtr := e.alloc(64)
	info := amdgpu.KFDGetDMABufInfoArgs{MetadataPtr: amdgpu.P64(metaPtr), MetadataSize: 64, DMABufFD: uint32(dmabufGuest)}
	expectErr(t, "GET_DMABUF_INFO", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_DMABUF_INFO, &info), nil)
	if info.MetadataPtr != amdgpu.P64(metaPtr) || info.DMABufFD != uint32(dmabufGuest) {
		t.Errorf("GET_DMABUF_INFO: guest pointer/FD not restored: %+v", info)
	}
	if info.GPUID != gpuA || info.Size != 1<<20 || info.MetadataSize != 4 {
		t.Errorf("GET_DMABUF_INFO: %+v", info)
	}
	meta := make([]byte, 8)
	e.cc().CopyInBytes(metaPtr, meta)
	if string(meta) != "meta\x00\x00\x00\x00" {
		t.Errorf("GET_DMABUF_INFO: metadata %q", meta)
	}
	noMeta := amdgpu.KFDGetDMABufInfoArgs{DMABufFD: uint32(dmabufGuest)}
	expectErr(t, "GET_DMABUF_INFO without metadata", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_DMABUF_INFO, &noMeta), nil)
	if noMeta.MetadataPtr != 0 || noMeta.GPUID != gpuA {
		t.Errorf("GET_DMABUF_INFO without metadata: %+v", noMeta)
	}
	e.expectDenied("GET_DMABUF_INFO metadata too large", kfd, amdgpu.AMDKFD_IOC_GET_DMABUF_INFO, &amdgpu.KFDGetDMABufInfoArgs{MetadataPtr: amdgpu.P64(metaPtr), MetadataSize: maxDMABufMetadataSize + 1, DMABufFD: uint32(dmabufGuest)}, linuxerr.EINVAL)

	// Buffers of hidden GPUs are never described.
	hiddenHost := e.host.newFile(&mockFile{kind: "dmabuf", gpuID: gpuHidden})
	hiddenGuest, _, err := newDMABufFD(e.ctx, e, e.amdp, hiddenHost, linux.O_RDWR, 0, hostarch.MemoryTypeUncached, true)
	if err != nil {
		t.Fatalf("newDMABufFD: %v", err)
	}
	hiddenMeta := e.alloc(16)
	hidden := amdgpu.KFDGetDMABufInfoArgs{MetadataPtr: amdgpu.P64(hiddenMeta), MetadataSize: 16, DMABufFD: uint32(hiddenGuest)}
	expectErr(t, "GET_DMABUF_INFO hidden GPU", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_DMABUF_INFO, &hidden), linuxerr.EPERM)
	if hidden.GPUID != 0 || hidden.Size != 0 || hidden.MetadataSize != 16 {
		t.Errorf("GET_DMABUF_INFO hidden GPU: revealed %+v", hidden)
	}
	e.cc().CopyInBytes(hiddenMeta, meta)
	if !bytes.Equal(meta, make([]byte, 8)) {
		t.Errorf("GET_DMABUF_INFO hidden GPU: metadata %q revealed", meta)
	}

	// dma-bufs of another amdproxy are rejected.
	other := newTestEnv(t, envOpts{})
	otherHost := other.host.newFile(&mockFile{kind: "dmabuf", gpuID: gpuA})
	otherGuest, _, err := newDMABufFD(other.ctx, other, other.amdp, otherHost, linux.O_RDWR, 0, hostarch.MemoryTypeUncached, true)
	if err != nil {
		t.Fatalf("newDMABufFD: %v", err)
	}
	foreign := e.install(other.fileAt(otherGuest))
	e.expectDenied("IMPORT other amdproxy's dma-buf", kfd, amdgpu.AMDKFD_IOC_IMPORT_DMABUF, &amdgpu.KFDImportDMABufArgs{GPUID: gpuA, DMABufFD: uint32(foreign)}, linuxerr.EINVAL)
}

func TestDMABufFD(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	hostFD := e.host.newFile(&mockFile{kind: "dmabuf", gpuID: gpuA})
	guestFD, _, err := newDMABufFD(e.ctx, e, e.amdp, hostFD, linux.O_RDWR, 0, hostarch.MemoryTypeUncached, true)
	if err != nil {
		t.Fatalf("newDMABufFD: %v", err)
	}
	f := e.fileAt(guestFD)
	impl := f.Impl().(*dmabufFD)

	expectErr(t, "DMA_BUF_IOCTL_SYNC", e.ioctl(f, amdgpu.DMA_BUF_IOCTL_SYNC, &amdgpu.DMABufSync{Flags: amdgpu.DMA_BUF_SYNC_START | amdgpu.DMA_BUF_SYNC_RW}), nil)
	if e.host.lastSyncFlags != amdgpu.DMA_BUF_SYNC_RW {
		t.Errorf("DMA_BUF_IOCTL_SYNC: host flags %#x", e.host.lastSyncFlags)
	}
	e.expectDenied("DMA_BUF_IOCTL_SYNC bad flags", f, amdgpu.DMA_BUF_IOCTL_SYNC, &amdgpu.DMABufSync{Flags: 1 << 5}, linuxerr.EINVAL)
	e.expectDenied("DMA_BUF_SET_NAME", f, amdgpu.DMA_BUF_SET_NAME_B, &amdgpu.DMABufSync{}, linuxerr.ENOTTY)
	e.expectDenied("DMA_BUF_IOCTL_EXPORT_SYNC_FILE", f, amdgpu.DMA_BUF_IOCTL_EXPORT_SYNC_FILE, &amdgpu.DMABufExportSyncFile{}, linuxerr.ENOTTY)

	ps := uint64(hostarch.PageSize)
	opts := &memmap.MMapOpts{Length: ps, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
	expectErr(t, "dma-buf mmap", f.ConfigureMMap(e.ctx, opts), nil)
	if opts.Mappable != memmap.Mappable(impl) || !opts.RequirePlatformEffect {
		t.Errorf("dma-buf mmap: %+v", opts)
	}
	ts, err := opts.Mappable.Translate(e.ctx, memmap.MappableRange{Start: 0, End: ps}, memmap.MappableRange{Start: 0, End: ps}, hostarch.Read)
	if err != nil || len(ts) != 1 || ts[0].File.MemoryType() != hostarch.MemoryTypeUncached || ts[0].File.FD() != int(hostFD) {
		t.Errorf("dma-buf Translate: %+v, %v", ts, err)
	}
	opts.MappingIdentity.DecRef(e.ctx)
	if !f.Impl().(*dmabufFD).Epollable() {
		t.Errorf("dma-buf is not epollable")
	}

	// A dma-buf of known size can only be mapped within its size rounded up
	// to a page.
	sizedFD, _, err := newDMABufFD(e.ctx, e, e.amdp, e.host.newFile(&mockFile{kind: "dmabuf", gpuID: gpuA}), linux.O_RDWR, 2*ps+100, hostarch.MemoryTypeWriteBack, true)
	if err != nil {
		t.Fatalf("newDMABufFD: %v", err)
	}
	sized := e.fileAt(sizedFD)
	for _, tc := range []struct {
		name        string
		off, length uint64
		want        *gerrors.Error
	}{
		{"whole", 0, 3 * ps, nil},
		{"last partial page", 2 * ps, ps, nil},
		{"zero length", 0, 0, linuxerr.EINVAL},
		{"past end", 2 * ps, 2 * ps, linuxerr.EINVAL},
		{"beyond end", 3 * ps, ps, linuxerr.EINVAL},
		{"overflow", ^uint64(0) &^ (ps - 1), 2 * ps, linuxerr.EOVERFLOW},
	} {
		o := &memmap.MMapOpts{Offset: tc.off, Length: tc.length, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
		err := sized.ConfigureMMap(e.ctx, o)
		expectErr(t, "sized dma-buf mmap "+tc.name, err, tc.want)
		if err == nil {
			o.MappingIdentity.DecRef(e.ctx)
		}
	}
	sizedImpl := sized.Impl().(*dmabufFD)
	// The optional range is clipped to the buffer (e.g. after mremap(2)
	// grew the mapping)...
	ts, err = sizedImpl.Translate(e.ctx, memmap.MappableRange{Start: 2 * ps, End: 3 * ps}, memmap.MappableRange{Start: 0, End: 5 * ps}, hostarch.Read)
	if err != nil || len(ts) != 1 || ts[0].Source != (memmap.MappableRange{Start: 0, End: 3 * ps}) || ts[0].Offset != 0 {
		t.Errorf("sized dma-buf Translate: %+v, %v", ts, err)
	}
	// ... and required ranges beyond it fault.
	for _, r := range []memmap.MappableRange{{Start: 3 * ps, End: 4 * ps}, {Start: 2 * ps, End: 4 * ps}} {
		var busErr *memmap.BusError
		if _, err := sizedImpl.Translate(e.ctx, r, r, hostarch.Read); !errors.As(err, &busErr) || !linuxerr.Equals(linuxerr.EFAULT, busErr.Err) {
			t.Errorf("sized dma-buf Translate(%v): %v", r, err)
		}
	}
	e.closeFD(sizedFD)

	e.log.reset()
	e.closeFD(guestFD)
	if impl.memmapFile.FD() != -1 || e.log.index("notifier:remove") < 0 {
		t.Errorf("dma-buf release: fd %d, log %v", impl.memmapFile.FD(), e.log.snapshot())
	}
}

func TestSyncFileFD(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	newSync := func() int32 {
		guestFD, _, err := newSyncFileFD(e.ctx, e, e.amdp, e.host.newFile(&mockFile{kind: "sync"}))
		if err != nil {
			t.Fatalf("newSyncFileFD: %v", err)
		}
		return guestFD
	}
	s1, s2 := newSync(), newSync()
	f1 := e.fileAt(s1)

	merge := amdgpu.SyncMergeData{FD2: s2, Fence: -1}
	copy(merge.Name[:], "merged")
	expectErr(t, "SYNC_IOC_MERGE", e.ioctl(f1, amdgpu.SYNC_IOC_MERGE, &merge), nil)
	if merge.FD2 != s2 {
		t.Errorf("SYNC_IOC_MERGE: fd2 not restored: %d", merge.FD2)
	}
	merged, ok := e.fileAt(merge.Fence).Impl().(*syncFileFD)
	if !ok || e.host.file(merged.hostFD).name != "merged" {
		t.Errorf("SYNC_IOC_MERGE: fence %d is %T", merge.Fence, e.fileAt(merge.Fence).Impl())
	}
	dummy := e.installDummyFD()
	kfdGuest, _ := e.openKFD()
	e.expectDenied("SYNC_IOC_MERGE non-sync", f1, amdgpu.SYNC_IOC_MERGE, &amdgpu.SyncMergeData{FD2: dummy}, linuxerr.EINVAL)
	e.expectDenied("SYNC_IOC_MERGE KFD", f1, amdgpu.SYNC_IOC_MERGE, &amdgpu.SyncMergeData{FD2: kfdGuest}, linuxerr.EINVAL)
	e.expectDenied("SYNC_IOC_MERGE bad FD", f1, amdgpu.SYNC_IOC_MERGE, &amdgpu.SyncMergeData{FD2: 999}, linuxerr.EBADF)

	query := amdgpu.SyncFileInfo{}
	expectErr(t, "SYNC_IOC_FILE_INFO query", e.ioctl(f1, amdgpu.SYNC_IOC_FILE_INFO, &query), nil)
	if query.NumFences != 2 || query.SyncFenceInfo != 0 {
		t.Errorf("SYNC_IOC_FILE_INFO query: %+v", query)
	}
	ptr := e.alloc(4 * (&amdgpu.SyncFenceInfo{}).SizeBytes())
	info := amdgpu.SyncFileInfo{NumFences: 4, SyncFenceInfo: amdgpu.P64(ptr)}
	expectErr(t, "SYNC_IOC_FILE_INFO", e.ioctl(f1, amdgpu.SYNC_IOC_FILE_INFO, &info), nil)
	if info.SyncFenceInfo != amdgpu.P64(ptr) || info.NumFences != 2 || info.Status != 1 {
		t.Errorf("SYNC_IOC_FILE_INFO: %+v", info)
	}
	fences := make([]amdgpu.SyncFenceInfo, 4)
	amdgpu.CopySyncFenceInfoSliceIn(e.cc(), ptr, fences)
	if string(bytes.TrimRight(fences[1].ObjName[:], "\x00")) != "fence1" || fences[2] != (amdgpu.SyncFenceInfo{}) {
		t.Errorf("SYNC_IOC_FILE_INFO: fences %+v", fences[:3])
	}
	e.expectDenied("SYNC_IOC_FILE_INFO too many", f1, amdgpu.SYNC_IOC_FILE_INFO, &amdgpu.SyncFileInfo{NumFences: maxSyncFileFences + 1, SyncFenceInfo: amdgpu.P64(ptr)}, linuxerr.EINVAL)
	e.expectDenied("SYNC_IOC_SET_DEADLINE", f1, amdgpu.SYNC_IOC_SET_DEADLINE, &amdgpu.SyncSetDeadline{}, linuxerr.ENOTTY)

	e.log.reset()
	e.closeFD(s1)
	if e.log.count("close:sync") != 1 || e.log.index("notifier:remove") < 0 {
		t.Errorf("sync_file release: %v", e.log.snapshot())
	}
}

func TestSMIEvents(t *testing.T) {
	noCaps := newTestEnv(t, envOpts{caps: amdconf.CapCompute})
	_, kfdNoCaps := noCaps.openKFD()
	noCaps.expectDenied("SMI_EVENTS without utility", kfdNoCaps, amdgpu.AMDKFD_IOC_SMI_EVENTS, &amdgpu.KFDSMIEventsArgs{GPUID: gpuA}, linuxerr.EPERM)

	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	e.expectDenied("SMI_EVENTS hidden GPU", kfd, amdgpu.AMDKFD_IOC_SMI_EVENTS, &amdgpu.KFDSMIEventsArgs{GPUID: gpuHidden}, linuxerr.EINVAL)
	args := amdgpu.KFDSMIEventsArgs{GPUID: gpuA}
	expectErr(t, "SMI_EVENTS", e.ioctl(kfd, amdgpu.AMDKFD_IOC_SMI_EVENTS, &args), nil)
	guestFD := int32(args.AnonFD)
	f := e.fileAt(guestFD)
	smi, ok := f.Impl().(*smiEventFD)
	if !ok {
		t.Fatalf("SMI_EVENTS: guest FD is %T", f.Impl())
	}

	buf := make([]byte, 64)
	_, err := f.Read(e.ctx, usermem.BytesIOSequence(buf), vfs.ReadOptions{})
	expectErr(t, "read without events", err, linuxerr.ErrWouldBlock)
	if f.Readiness(waiter.ReadableEvents) != 0 {
		t.Errorf("readable without events")
	}
	const msg = "1 3c00:something happened\n"
	e.host.mu.Lock()
	e.host.files[smi.hostFD].smiData = []byte(msg)
	e.host.mu.Unlock()
	n, err := f.Read(e.ctx, usermem.BytesIOSequence(buf), vfs.ReadOptions{})
	if err != nil || string(buf[:n]) != msg {
		t.Errorf("read: %q, %v", buf[:n], err)
	}

	mask := make([]byte, 8)
	hostarch.ByteOrder.PutUint64(mask, amdgpu.KFD_SMI_EVENT_MASK_FROM_INDEX(amdgpu.KFD_SMI_EVENT_VMFAULT))
	if n, err := f.Write(e.ctx, usermem.BytesIOSequence(mask), vfs.WriteOptions{}); err != nil || n != 8 {
		t.Errorf("write mask: %d, %v", n, err)
	}
	if w := e.host.file(smi.hostFD).written; len(w) != 1 || !bytes.Equal(w[0], mask) {
		t.Errorf("host saw writes %v", w)
	}
	hostarch.ByteOrder.PutUint64(mask, amdgpu.KFD_SMI_EVENT_MASK_FROM_INDEX(amdgpu.KFD_SMI_EVENT_ALL_PROCESS))
	_, err = f.Write(e.ctx, usermem.BytesIOSequence(mask), vfs.WriteOptions{})
	expectErr(t, "write ALL_PROCESS", err, linuxerr.EPERM)
	_, err = f.Write(e.ctx, usermem.BytesIOSequence(mask[:4]), vfs.WriteOptions{})
	expectErr(t, "short write", err, linuxerr.EINVAL)
	_, err = f.Ioctl(e.ctx, e.mem, 0, arch.SyscallArguments{{}, {Value: uintptr(amdgpu.AMDKFD_IOC_GET_VERSION)}, {Value: 0x1000}})
	expectErr(t, "SMI ioctl", err, linuxerr.ENOTTY)
	if !smi.Epollable() {
		t.Errorf("SMI FD is not epollable")
	}

	e.log.reset()
	e.closeFD(guestFD)
	if e.log.count("close:smi") != 1 {
		t.Errorf("SMI release: %v", e.log.snapshot())
	}

	// With profiling, all-process events may be requested.
	p := newTestEnv(t, envOpts{caps: amdconf.CapProfiling})
	_, pkfd := p.openKFD()
	pargs := amdgpu.KFDSMIEventsArgs{GPUID: gpuB}
	expectErr(t, "SMI_EVENTS with profiling", p.ioctl(pkfd, amdgpu.AMDKFD_IOC_SMI_EVENTS, &pargs), nil)
	_, err = p.fileAt(int32(pargs.AnonFD)).Write(p.ctx, usermem.BytesIOSequence(mask), vfs.WriteOptions{})
	expectErr(t, "write ALL_PROCESS with profiling", err, nil)
}

func TestKFDDeniedIoctls(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	for _, tc := range []struct {
		name string
		cmd  uint32
		args marshal.Marshallable
		want *gerrors.Error
	}{
		{"SVM", amdgpu.AMDKFD_IOC_SVM, &amdgpu.KFDSVMArgs{}, linuxerr.EOPNOTSUPP},
		{"CRIU_OP", amdgpu.AMDKFD_IOC_CRIU_OP, &amdgpu.KFDCriuArgs{}, linuxerr.EPERM},
		{"DBG_REGISTER", amdgpu.AMDKFD_IOC_DBG_REGISTER_DEPRECATED, &amdgpu.KFDDbgRegisterArgs{GPUID: gpuA}, linuxerr.EPERM},
		{"DBG_UNREGISTER", amdgpu.AMDKFD_IOC_DBG_UNREGISTER_DEPRECATED, &amdgpu.KFDDbgUnregisterArgs{GPUID: gpuA}, linuxerr.EPERM},
		{"DBG_ADDRESS_WATCH", amdgpu.AMDKFD_IOC_DBG_ADDRESS_WATCH_DEPRECATED, &amdgpu.KFDDbgAddressWatchArgs{GPUID: gpuA}, linuxerr.EPERM},
		{"DBG_WAVE_CONTROL", amdgpu.AMDKFD_IOC_DBG_WAVE_CONTROL_DEPRECATED, &amdgpu.KFDDbgWaveControlArgs{GPUID: gpuA}, linuxerr.EPERM},
		{"DBG_TRAP", amdgpu.AMDKFD_IOC_DBG_TRAP, &amdgpu.KFDDbgTrapArgs{}, linuxerr.EPERM},
		{"CREATE_PROCESS", amdgpu.AMDKFD_IOC_CREATE_PROCESS, &amdgpu.KFDGetVersionArgs{}, linuxerr.EPERM},
		{"GET_QUEUE_WAVE_STATE", amdgpu.AMDKFD_IOC_GET_QUEUE_WAVE_STATE, &amdgpu.KFDGetQueueWaveStateArgs{}, linuxerr.EOPNOTSUPP},
		{"PROFILER without profiling", amdgpu.AMDKFD_IOC_PROFILER, &amdgpu.KFDProfilerArgs{Op: amdgpu.KFD_IOC_PROFILER_VERSION}, linuxerr.EPERM},
		{"unknown", amdgpu.AMDKFD_IOWR(0x7f, 8), &amdgpu.KFDGetVersionArgs{}, linuxerr.EINVAL},
		{"wrong size", amdgpu.AMDKFD_IOWR(0x02, 8), &amdgpu.KFDGetVersionArgs{}, linuxerr.EINVAL},
	} {
		e.expectDenied(tc.name, kfd, tc.cmd, tc.args, tc.want)
	}

	p := newTestEnv(t, envOpts{caps: amdconf.CapCompute | amdconf.CapProfiling})
	_, pkfd := p.openKFD()
	version := amdgpu.KFDProfilerArgs{Op: amdgpu.KFD_IOC_PROFILER_VERSION}
	expectErr(t, "PROFILER version", p.ioctl(pkfd, amdgpu.AMDKFD_IOC_PROFILER, &version), nil)
	pmc := amdgpu.KFDProfilerArgs{Op: amdgpu.KFD_IOC_PROFILER_PMC}
	pmc.Pmc().GPUID = gpuA
	expectErr(t, "PROFILER PMC", p.ioctl(pkfd, amdgpu.AMDKFD_IOC_PROFILER, &pmc), nil)
	pmc.Pmc().GPUID = gpuHidden
	p.expectDenied("PROFILER PMC hidden GPU", pkfd, amdgpu.AMDKFD_IOC_PROFILER, &pmc, linuxerr.EINVAL)
	ptl := amdgpu.KFDProfilerArgs{Op: amdgpu.KFD_IOC_PROFILER_PTL_CONTROL}
	ptl.Ptl().GPUID = gpuHidden
	p.expectDenied("PROFILER PTL hidden GPU", pkfd, amdgpu.AMDKFD_IOC_PROFILER, &ptl, linuxerr.EINVAL)
	ptl.Ptl().GPUID = gpuB
	expectErr(t, "PROFILER PTL", p.ioctl(pkfd, amdgpu.AMDKFD_IOC_PROFILER, &ptl), nil)
	p.expectDenied("PROFILER bad op", pkfd, amdgpu.AMDKFD_IOC_PROFILER, &amdgpu.KFDProfilerArgs{Op: 99}, linuxerr.EINVAL)
	// The other debug interfaces stay denied even with profiling.
	p.expectDenied("DBG_TRAP with profiling", pkfd, amdgpu.AMDKFD_IOC_DBG_TRAP, &amdgpu.KFDDbgTrapArgs{}, linuxerr.EPERM)
}

func TestKFDConfigureMMap(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	impl := kfdOf(kfd)
	doorbell := uint64(amdgpu.KFD_MMAP_TYPE_DOORBELL)
	mmio := uint64(amdgpu.KFD_MMAP_TYPE_MMIO)

	ps := uint64(hostarch.PageSize)
	for _, tc := range []struct {
		name   string
		offset uint64
		length uint64
		want   *gerrors.Error
	}{
		{"doorbell", doorbell | amdgpu.KFD_MMAP_GPU_ID(gpuA), 2 * ps, nil},
		{"doorbell with offset", doorbell | amdgpu.KFD_MMAP_GPU_ID(gpuB) | 0x2000, ps, nil},
		{"MMIO", mmio | amdgpu.KFD_MMAP_GPU_ID(gpuB), ps, nil},
		{"doorbell hidden GPU", doorbell | amdgpu.KFD_MMAP_GPU_ID(gpuHidden), ps, linuxerr.ENODEV},
		{"MMIO hidden GPU", mmio | amdgpu.KFD_MMAP_GPU_ID(gpuHidden), ps, linuxerr.ENODEV},
		{"MMIO GPU 0", mmio, ps, linuxerr.ENODEV},
		{"events", uint64(amdgpu.KFD_MMAP_TYPE_EVENTS) | amdgpu.KFD_MMAP_GPU_ID(gpuA), ps, linuxerr.EINVAL},
		{"reserved mem", uint64(amdgpu.KFD_MMAP_TYPE_RESERVED_MEM) | amdgpu.KFD_MMAP_GPU_ID(gpuA), ps, linuxerr.EINVAL},
		{"crosses GPU ID", mmio | amdgpu.KFD_MMAP_GPU_ID(gpuA) | amdgpu.KFD_MMAP_OFFSET_VALUE_MASK&^(ps-1), 2 * ps, linuxerr.EINVAL},
		{"overflow", doorbell | amdgpu.KFD_MMAP_GPU_ID(0xffff) | amdgpu.KFD_MMAP_OFFSET_VALUE_MASK&^(ps-1), 2 * ps, linuxerr.EOVERFLOW},
	} {
		opts := &memmap.MMapOpts{Length: tc.length, Offset: tc.offset, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess, PlatformEffect: memmap.PlatformEffectCommit}
		err := kfd.ConfigureMMap(e.ctx, opts)
		expectErr(t, tc.name, err, tc.want)
		if err != nil {
			if opts.Mappable != nil {
				t.Errorf("%s: Mappable set on failure", tc.name)
			}
			continue
		}
		if opts.Mappable != memmap.Mappable(impl) || opts.MappingIdentity != &impl.vfsfd || !opts.RequirePlatformEffect || opts.PlatformEffect != memmap.PlatformEffectPopulate {
			t.Errorf("%s: opts %+v", tc.name, opts)
		}
		r := memmap.MappableRange{Start: tc.offset, End: tc.offset + tc.length}
		ts, err := opts.Mappable.Translate(e.ctx, r, r, hostarch.ReadWrite)
		if err != nil || len(ts) != 1 || ts[0].Source != r || ts[0].Offset != tc.offset {
			t.Errorf("%s: Translate: %+v, %v", tc.name, ts, err)
		} else if mt := ts[0].File.MemoryType(); mt != hostarch.MemoryTypeUncached {
			t.Errorf("%s: memory type %v, want uncached", tc.name, mt)
		}
		opts.MappingIdentity.DecRef(e.ctx)
	}

	// Translate refuses ranges that ConfigureMMap would have refused (e.g.
	// after mremap(2) growth).
	ev := uint64(amdgpu.KFD_MMAP_TYPE_EVENTS) | amdgpu.KFD_MMAP_GPU_ID(gpuA)
	r := memmap.MappableRange{Start: ev, End: ev + ps}
	_, err := impl.Translate(e.ctx, r, r, hostarch.Read)
	var busErr *memmap.BusError
	if !errors.As(err, &busErr) {
		t.Errorf("Translate of events page: got %v, want BusError", err)
	}
	// An over-long optional range is clipped to the valid required range.
	db := uint64(amdgpu.KFD_MMAP_TYPE_DOORBELL) | amdgpu.KFD_MMAP_GPU_ID(gpuA) | amdgpu.KFD_MMAP_OFFSET_VALUE_MASK&^(ps-1)
	req := memmap.MappableRange{Start: db, End: db + ps}
	ts, err := impl.Translate(e.ctx, req, memmap.MappableRange{Start: db, End: db + 2*ps}, hostarch.Read)
	if err != nil || len(ts) != 1 || ts[0].Source != req {
		t.Errorf("Translate clipping: %+v, %v", ts, err)
	}
	if impl.memmapFile.MemoryType() != hostarch.MemoryTypeUncached {
		t.Errorf("KFD memmap file is not uncached")
	}
	if impl.Epollable() {
		t.Errorf("/dev/kfd is epollable")
	}
}

// numFiles returns the number of open mock host FDs. Some host FDs (e.g. of
// dma-bufs) are owned by fsutil.MmapPreciseFile, which closes them directly
// rather than through HostOps.Close, so check which are still open.
func (h *mockHost) numFiles() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for fd := range h.files {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil {
			n++
		}
	}
	return n
}

// fdLeakCheck records the guest FDs, host FDs and fdnotifier registrations
// of e, and returns a function that reports changes to them.
func (e *testEnv) fdLeakCheck() func(what string) {
	notifiers := func() int { return e.log.count("notifier:add") - e.log.count("notifier:remove") }
	guest, host, notif := e.numFDs(), e.host.numFiles(), notifiers()
	return func(what string) {
		e.t.Helper()
		if g, h, n := e.numFDs(), e.host.numFiles(), notifiers(); g != guest || h != host || n != notif {
			e.t.Errorf("%s: leaked %d guest FDs, %d host FDs, %d fdnotifier registrations", what, g-guest, h-host, n-notif)
		}
	}
}

func TestKFDInstallFDRollback(t *testing.T) {
	e := newTestEnv(t, envOpts{caps: amdconf.CapCompute | amdconf.CapUtility})
	_, kfd := e.openKFD()
	e.acquireVM(kfd, gpuA, minorA)
	bo := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, uint64(hostarch.PageSize), 0)
	s1, _, err := newSyncFileFD(e.ctx, e, e.amdp, e.host.newFile(&mockFile{kind: "sync"}))
	if err != nil {
		t.Fatalf("newSyncFileFD: %v", err)
	}
	s2, _, err := newSyncFileFD(e.ctx, e, e.amdp, e.host.newFile(&mockFile{kind: "sync"}))
	if err != nil {
		t.Fatalf("newSyncFileFD: %v", err)
	}

	for _, tc := range []struct {
		name string
		f    *vfs.FileDescription
		cmd  uint32
		args func() marshal.Marshallable
	}{
		{"EXPORT_DMABUF", kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, func() marshal.Marshallable {
			return &amdgpu.KFDExportDMABufArgs{Handle: bo.Handle, Flags: linux.O_RDWR}
		}},
		{"SMI_EVENTS", kfd, amdgpu.AMDKFD_IOC_SMI_EVENTS, func() marshal.Marshallable {
			return &amdgpu.KFDSMIEventsArgs{GPUID: gpuA}
		}},
		{"SYNC_IOC_MERGE", e.fileAt(s1), amdgpu.SYNC_IOC_MERGE, func() marshal.Marshallable {
			return &amdgpu.SyncMergeData{FD2: s2, Fence: -1}
		}},
	} {
		// Installation failure.
		check := e.fdLeakCheck()
		e.failNewFD = true
		expectErr(t, tc.name+" NewFDFrom failure", e.ioctl(tc.f, tc.cmd, tc.args()), linuxerr.EMFILE)
		check(tc.name + " NewFDFrom failure")
		// Failure to report the installed FD to the guest.
		check = e.fdLeakCheck()
		e.failNextCopyOut = true
		expectErr(t, tc.name+" copyout failure", e.ioctl(tc.f, tc.cmd, tc.args()), linuxerr.EFAULT)
		check(tc.name + " copyout failure")
		// Success.
		check = e.fdLeakCheck()
		expectErr(t, tc.name, e.ioctl(tc.f, tc.cmd, tc.args()), nil)
		if e.numFDs() == 0 {
			t.Errorf("%s: no guest FD", tc.name)
		}
	}
}

func TestKFDExportDMABufUserptr(t *testing.T) {
	e := newTestEnv(t, envOpts{})
	_, kfd := e.openKFD()
	e.acquireVM(kfd, gpuA, minorA)
	bo := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, uint64(hostarch.PageSize), uint64(e.guest.base))
	fds := e.numFDs()
	e.expectDenied("EXPORT_DMABUF userptr", kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &amdgpu.KFDExportDMABufArgs{Handle: bo.Handle, Flags: linux.O_RDWR | linux.O_CLOEXEC}, linuxerr.EPERM)
	if e.numFDs() != fds {
		t.Errorf("EXPORT_DMABUF userptr installed a guest FD")
	}
}

func TestKFDReleaseIncompleteTeardown(t *testing.T) {
	ps := uint64(hostarch.PageSize)
	for _, tc := range []struct {
		name              string
		failCmd           uint32
		noCreateProc      bool
		mirrorQuarantined bool
	}{
		{"queue destroy failure", amdgpu.AMDKFD_IOC_DESTROY_QUEUE, false, true},
		{"queue destroy failure without CREATE_PROCESS", amdgpu.AMDKFD_IOC_DESTROY_QUEUE, true, true},
		{"event destroy failure", amdgpu.AMDKFD_IOC_DESTROY_EVENT, false, false},
		{"memory free failure", amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, envOpts{noCreateProcess: tc.noCreateProc})
			guestFD, kfd := e.openKFD()
			e.acquireVM(kfd, gpuA, minorA)
			e.createQueue(kfd, gpuA)
			e.createEvent(kfd, 0)
			userptr := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, 2*ps, uint64(e.guest.base))
			expectErr(t, "MAP userptr", e.mapBO(kfd, userptr.Handle, gpuA), nil)
			mirror := kfdOf(kfd).memObj(userptr.Handle).mirror

			e.host.failNext[tc.failCmd] = unix.EIO
			e.closeFD(guestFD)
			_, _, pinned, _, _ := e.mops.stats()
			if tc.mirrorQuarantined {
				if mirror.Released() || pinned != 2 {
					t.Errorf("userptr mirror released (%d pages pinned) after incomplete queue or memory teardown", pinned)
				}
				e.checkUserptrStats(2*ps, 2*ps, 1)
				defer mirror.Release(e.ctx)
			} else if !mirror.Released() || pinned != 0 {
				t.Errorf("userptr mirror not released (%d pages pinned)", pinned)
			}
			e.amdp.kfdMu.Lock()
			quarantined, primary := e.amdp.primaryQuarantined, e.amdp.primaryKFDFD
			e.amdp.kfdMu.Unlock()
			if !quarantined || primary != nil {
				t.Errorf("primary KFD process not quarantined: quarantined %v, primary %p", quarantined, primary)
			}

			// The primary context is never reused.
			e.log.reset()
			if tc.noCreateProc {
				if f, err := e.open(e.info.KFDMajor, 0); !linuxerr.Equals(linuxerr.EBUSY, err) {
					if err == nil {
						f.DecRef(e.ctx)
					}
					t.Errorf("reopen: got %v, want EBUSY", err)
				}
				return
			}
			_, kfd2 := e.openKFD()
			if !kfdOf(kfd2).isSecondary || e.log.count("create_process") != 1 || e.amdp.primary() != nil {
				t.Errorf("reopen used the quarantined primary process: secondary %v, log %v", kfdOf(kfd2).isSecondary, e.log.snapshot())
			}
		})
	}
}

func TestKFDUtilityDeniesMMap(t *testing.T) {
	e := newTestEnv(t, envOpts{caps: amdconf.CapUtility})
	_, kfd := e.openKFD()
	for _, tc := range []struct {
		name     string
		mmapType uint64
	}{
		{"doorbell", amdgpu.KFD_MMAP_TYPE_DOORBELL},
		{"MMIO", amdgpu.KFD_MMAP_TYPE_MMIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset := tc.mmapType | amdgpu.KFD_MMAP_GPU_ID(gpuA)
			length := uint64(hostarch.PageSize)
			opts := &memmap.MMapOpts{Offset: offset, Length: length}
			err := kfd.ConfigureMMap(e.ctx, opts)
			expectErr(t, "ConfigureMMap", err, linuxerr.EPERM)
			if opts.MappingIdentity != nil {
				opts.MappingIdentity.DecRef(e.ctx)
			}
			r := memmap.MappableRange{Start: offset, End: offset + length}
			ts, err := kfdOf(kfd).Translate(e.ctx, r, r, hostarch.Read)
			var busErr *memmap.BusError
			if len(ts) != 0 || !errors.As(err, &busErr) || !linuxerr.Equals(linuxerr.EPERM, busErr.Err) {
				t.Errorf("Translate: got %v, %v, want no translations and BusError with EPERM", ts, err)
			}
		})
	}
}

func TestKFDUtilityIoctls(t *testing.T) {
	e := newTestEnv(t, envOpts{caps: amdconf.CapUtility})
	guestFD, fd := e.openKFD()
	for _, test := range []struct {
		name string
		cmd  uint32
		args marshal.Marshallable
	}{
		{"AMDKFD_IOC_SET_MEMORY_POLICY", amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY, &amdgpu.KFDSetMemoryPolicyArgs{}},
		{"AMDKFD_IOC_SET_SCRATCH_BACKING_VA", amdgpu.AMDKFD_IOC_SET_SCRATCH_BACKING_VA, &amdgpu.KFDSetScratchBackingVAArgs{}},
		{"AMDKFD_IOC_SET_TRAP_HANDLER", amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER, &amdgpu.KFDSetTrapHandlerArgs{}},
		{"AMDKFD_IOC_SET_XNACK_MODE", amdgpu.AMDKFD_IOC_SET_XNACK_MODE, &amdgpu.KFDSetXnackModeArgs{}},
		{"AMDKFD_IOC_RUNTIME_ENABLE", amdgpu.AMDKFD_IOC_RUNTIME_ENABLE, &amdgpu.KFDRuntimeEnableArgs{}},
		{"AMDKFD_IOC_ACQUIRE_VM", amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{}},
		{"AMDKFD_IOC_DESTROY_QUEUE", amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &amdgpu.KFDDestroyQueueArgs{}},
		{"AMDKFD_IOC_UPDATE_QUEUE", amdgpu.AMDKFD_IOC_UPDATE_QUEUE, &amdgpu.KFDUpdateQueueArgs{}},
		{"AMDKFD_IOC_ALLOC_QUEUE_GWS", amdgpu.AMDKFD_IOC_ALLOC_QUEUE_GWS, &amdgpu.KFDAllocQueueGWSArgs{}},
		{"AMDKFD_IOC_SET_CU_MASK", amdgpu.AMDKFD_IOC_SET_CU_MASK, &amdgpu.KFDSetCUMaskArgs{}},
		{"AMDKFD_IOC_CREATE_EVENT", amdgpu.AMDKFD_IOC_CREATE_EVENT, &amdgpu.KFDCreateEventArgs{}},
		{"AMDKFD_IOC_DESTROY_EVENT", amdgpu.AMDKFD_IOC_DESTROY_EVENT, &amdgpu.KFDDestroyEventArgs{}},
		{"AMDKFD_IOC_SET_EVENT", amdgpu.AMDKFD_IOC_SET_EVENT, &amdgpu.KFDSetEventArgs{}},
		{"AMDKFD_IOC_RESET_EVENT", amdgpu.AMDKFD_IOC_RESET_EVENT, &amdgpu.KFDResetEventArgs{}},
		{"AMDKFD_IOC_WAIT_EVENTS", amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{}},
		{"AMDKFD_IOC_FREE_MEMORY_OF_GPU", amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{}},
		{"AMDKFD_IOC_MAP_MEMORY_TO_GPU", amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU, &amdgpu.KFDMapMemoryToGPUArgs{}},
		{"AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU", amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, &amdgpu.KFDUnmapMemoryFromGPUArgs{}},
		{"AMDKFD_IOC_EXPORT_DMABUF", amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &amdgpu.KFDExportDMABufArgs{}},
		{"AMDKFD_IOC_CREATE_QUEUE", amdgpu.AMDKFD_IOC_CREATE_QUEUE, &amdgpu.KFDCreateQueueArgs{}},
		{"AMDKFD_IOC_ALLOC_MEMORY_OF_GPU", amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, &amdgpu.KFDAllocMemoryOfGPUArgs{}},
		{"AMDKFD_IOC_IMPORT_DMABUF", amdgpu.AMDKFD_IOC_IMPORT_DMABUF, &amdgpu.KFDImportDMABufArgs{}},
	} {
		e.expectDenied(test.name, fd, test.cmd, test.args, linuxerr.EPERM)
	}
	before := e.hostCalls()
	e.closeFD(guestFD)
	if got := e.hostCalls() - before; got != 0 {
		t.Errorf("Release issued %d host ioctls, want 0", got)
	}
}

func TestKFDAcquireVMUserptrInterlock(t *testing.T) {
	for _, order := range []string{"acquire first", "userptr first", "acquire during pin rollback", "acquire reaps deferred userptr", "acquire in flight fails", "acquire in flight succeeds", "failed KFD teardown"} {
		t.Run(order, func(t *testing.T) {
			e := newDRMEnv(t, 0, false)
			kfdGuest, kfd := e.openKFD()
			renderGuest, render := e.openRender(minorA)
			acquire := func() error {
				return e.ioctl(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(renderGuest), GPUID: gpuA})
			}
			expectUserptrBusy := func() {
				t.Helper()
				before, _, _, _, _ := e.mops.stats()
				args := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(e.guest.base), Size: uint64(hostarch.PageSize)}
				e.expectDenied("GEM_USERPTR", render, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &args, linuxerr.EBUSY)
				if pins, _, pinned, _, _ := e.mops.stats(); pins != before || pinned != 0 {
					t.Errorf("rejected GEM_USERPTR pinned pages: %d new pin calls, %d pinned", pins-before, pinned)
				}
			}
			switch order {
			case "acquire first":
				expectErr(t, "ACQUIRE_VM", acquire(), nil)
				expectUserptrBusy()
				_, other := e.openRender(minorA)
				e.userptr(other, 0)
			case "userptr first":
				h, mp := e.userptr(render, 0)
				list := e.boListCreate(render, h)
				expectErr(t, "ACQUIRE_VM with visible userptr", acquire(), linuxerr.EBUSY)
				expectErr(t, "GEM_CLOSE", e.gemClose(render, h), nil)
				if _, ok := drmOf(render).detachedObj(h); !ok || mp.Released() {
					t.Fatal("BO list did not retain the userptr")
				}
				expectErr(t, "ACQUIRE_VM with detached userptr", acquire(), linuxerr.EBUSY)
				expectErr(t, "BO_LIST DESTROY", e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list)), nil)
				if !mp.Released() {
					t.Error("idle userptr was not released")
				}
				expectErr(t, "ACQUIRE_VM after reap", acquire(), nil)
			case "acquire during pin rollback":
				ps := uint64(hostarch.PageSize)
				var callsAfterAcquire int
				var acquired bool
				e.mops.pinHook = func() {
					e.mops.pinHook = nil
					e.checkUserptrStats(ps, 0, 0)
					expectErr(t, "ACQUIRE_VM during pin", acquire(), nil)
					acquired = true
					callsAfterAcquire = e.hostCalls()
				}
				args := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(e.guest.base), Size: ps}
				expectErr(t, "GEM_USERPTR after ACQUIRE_VM", e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &args), linuxerr.EBUSY)
				if !acquired {
					t.Fatal("pin hook did not run")
				}
				if calls := e.hostCalls() - callsAfterAcquire; calls != 0 {
					t.Errorf("GEM_USERPTR issued %d host ioctls after ACQUIRE_VM", calls)
				}
				if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 {
					t.Errorf("GEM_USERPTR left %d pages pinned", pinned)
				}
				e.checkUserptrStats(0, 0, 0)
			case "acquire reaps deferred userptr":
				fake := newReleaseWaitFakeHostOps(e.host, mockClockStart)
				e.amdp.hostOps = fake
				h, mp := e.userptr(render, 0)
				fake.rules[h] = &fakeWaitRule{forever: true}
				expectErr(t, "GEM_CLOSE while busy", e.gemClose(render, h), nil)
				e.checkDeferredUserptr(render, h, mp)
				expectErr(t, "ACQUIRE_VM while busy", acquire(), linuxerr.EBUSY)
				delete(fake.rules, h)
				expectErr(t, "ACQUIRE_VM after userptr becomes idle", acquire(), nil)
				e.checkReapedUserptr(render, e.host.drm(drmOf(render).hostFD), h, mp)
				e.checkUserptrStats(0, 0, 0)
				expectUserptrBusy()
			case "acquire in flight fails", "acquire in flight succeeds":
				started, resume := make(chan struct{}), make(chan struct{})
				e.host.acquireVMHook = func() {
					close(started)
					<-resume
				}
				var wantErr *gerrors.Error
				if order == "acquire in flight fails" {
					wantErr = linuxerr.EIO
					e.host.failNext[amdgpu.AMDKFD_IOC_ACQUIRE_VM] = unix.EIO
				}
				done := make(chan error, 1)
				go func() { done <- acquire() }()
				select {
				case <-started:
					expectUserptrBusy()
					close(resume)
					expectErr(t, "in-flight ACQUIRE_VM", <-done, wantErr)
				case err := <-done:
					t.Fatalf("ACQUIRE_VM returned before reaching the host: %v", err)
				}
				fd := drmOf(render)
				fd.mu.Lock()
				acquired, acquiring := fd.kfdVMAcquired, fd.kfdVMAcquiring
				fd.mu.Unlock()
				if acquired != (wantErr == nil) || acquiring != 0 {
					t.Errorf("after ACQUIRE_VM: acquired %t, in flight %d", acquired, acquiring)
				}
				if wantErr == nil {
					expectUserptrBusy()
				} else {
					e.userptr(render, 0)
				}
			case "failed KFD teardown":
				expectErr(t, "ACQUIRE_VM", acquire(), nil)
				e.createQueue(kfd, gpuA)
				e.host.failNext[amdgpu.AMDKFD_IOC_DESTROY_QUEUE] = unix.EIO
				e.closeFD(kfdGuest)
				if !e.amdp.isPrimaryQuarantined() {
					t.Error("primary KFD process was not quarantined")
				}
				expectUserptrBusy()
			}
		})
	}
}
