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
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// syscallChecker reports whether a host syscall with the given arguments is
// permitted.
type syscallChecker func(sysno uintptr, args ...uintptr) bool

// sentryFilterForTest, if not nil, returns a syscallChecker for the sentry's
// complete seccomp program (base, platform and amdproxy rules) with amdproxy
// enabled with caps and userQ. newTestEnv then checks every host ioctl and
// userptr mirror mremap of the mock host against it.
//
// It is set by TestMain in sentry_seccomp_test.go, which builds the program
// with runsc/boot/filter/config; that package imports this one, so the
// program can not be built here.
var sentryFilterForTest func(t *testing.T, caps amdconf.DriverCaps, userQ bool) syscallChecker

// runSentrySeccompScenario exercises the KFD and DRM handlers of a sandbox
// with amdproxy enabled with caps and userQ: device opens (including a
// secondary KFD open, which requires compute), queries,
// every capability-gated operation (attempted whether or not caps permits
// it), userptr mirrors, FD-installing ioctls with injected failures, host
// failures and rollback, and Release of FDs that still own host objects.
//
// It is run with sentryFilterForTest set, so that any host ioctl or mremap
// that the sentry's seccomp program would reject fails the test. The
// scenario also checks capability denials at the guest boundary.
func runSentrySeccompScenario(t *testing.T, caps amdconf.DriverCaps, userQ bool) {
	e := newDRMEnv(t, caps, userQ)
	ps := uint64(hostarch.PageSize)
	compute := caps&amdconf.CapCompute != 0
	submit := caps&capsSubmit != 0
	uq := userQ && caps&capsUserq != 0
	try := func(f *vfs.FileDescription, cmd uint32, args marshal.Marshallable) error {
		return e.ioctl(f, cmd, args)
	}
	// Back guest pages 8-11 discontiguously, so that the userptr mirrors
	// of pages 8-9 (KFD) and 10-11 (DRM) are stitched together with
	// mremap(2) rather than mapped directly.
	e.guest.perm[8], e.guest.perm[9] = e.guest.perm[9], e.guest.perm[8]
	e.guest.perm[10], e.guest.perm[11] = e.guest.perm[11], e.guest.perm[10]
	guestPage := func(i int) uint64 { return uint64(e.guest.base) + uint64(i)*ps }

	// KFD: the primary open, and a secondary one with its own host process.
	kfdGuest, kfd := e.openKFD()
	var kfd2Guest int32
	if compute {
		var kfd2 *vfs.FileDescription
		kfd2Guest, kfd2 = e.openKFD()
		expectErr(t, "secondary GET_VERSION", e.ioctl(kfd2, amdgpu.AMDKFD_IOC_GET_VERSION, &amdgpu.KFDGetVersionArgs{}), nil)
	} else {
		before := e.hostCalls()
		second, err := e.open(e.info.KFDMajor, 0)
		if second != nil {
			second.DecRef(e.ctx)
		}
		expectErr(t, "secondary KFD open", err, linuxerr.EBUSY)
		if got := e.hostCalls() - before; got != 0 {
			t.Errorf("secondary KFD open issued %d host ioctls, want 0", got)
		}
	}
	kfdRenderGuest, _ := e.openRender(minorA)
	renderGuest, render := e.openRender(minorA)
	render2Guest, render2 := e.openRender(minorB)

	// Queries.
	var ver amdgpu.KFDGetVersionArgs
	expectErr(t, "GET_VERSION", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_VERSION, &ver), nil)
	acquire := &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(kfdRenderGuest), GPUID: gpuA}
	if compute {
		expectErr(t, "ACQUIRE_VM", try(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, acquire), nil)
	} else {
		e.expectDenied("ACQUIRE_VM", kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, acquire, linuxerr.EPERM)
	}
	apPtr := e.alloc(4 * (&amdgpu.KFDProcessDeviceApertures{}).SizeBytes())
	try(kfd, amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW, &amdgpu.KFDGetProcessAperturesNewArgs{KFDProcessDeviceAperturesPtr: amdgpu.P64(apPtr), NumOfNodes: 4})
	try(kfd, amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS, &amdgpu.KFDGetClockCountersArgs{GPUID: gpuA})
	try(kfd, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &amdgpu.KFDGetAvailableMemoryArgs{GPUID: gpuA})

	// Monitoring and profiling.
	smi := amdgpu.KFDSMIEventsArgs{GPUID: gpuA}
	e.failNewFD = true
	try(kfd, amdgpu.AMDKFD_IOC_SMI_EVENTS, &smi)
	e.failNewFD = false
	if try(kfd, amdgpu.AMDKFD_IOC_SMI_EVENTS, &smi) == nil {
		// Subscribe to events with a host write(2), and read a pending
		// event with a host read(2).
		f := e.fileAt(int32(smi.AnonFD))
		mask := make([]byte, 8)
		hostarch.ByteOrder.PutUint64(mask, amdgpu.KFD_SMI_EVENT_MASK_FROM_INDEX(amdgpu.KFD_SMI_EVENT_VMFAULT))
		if _, err := f.Write(e.ctx, usermem.BytesIOSequence(mask), vfs.WriteOptions{}); err != nil {
			t.Errorf("SMI event FD write: %v", err)
		}
		const msg = "1 3c00:event\n"
		e.host.mu.Lock()
		e.host.files[f.Impl().(*smiEventFD).hostFD].smiData = []byte(msg)
		e.host.mu.Unlock()
		buf := make([]byte, 64)
		if n, err := f.Read(e.ctx, usermem.BytesIOSequence(buf), vfs.ReadOptions{}); err != nil || string(buf[:n]) != msg {
			t.Errorf("SMI event FD read: %q, %v", buf[:n], err)
		}
		e.closeFD(int32(smi.AnonFD))
	} else if caps&amdconf.CapUtility != 0 {
		t.Errorf("SMI_EVENTS with utility failed")
	}
	try(kfd, amdgpu.AMDKFD_IOC_PROFILER, &amdgpu.KFDProfilerArgs{Op: amdgpu.KFD_IOC_PROFILER_VERSION})
	pmc := amdgpu.KFDProfilerArgs{Op: amdgpu.KFD_IOC_PROFILER_PMC}
	pmc.Pmc().GPUID = gpuA
	try(kfd, amdgpu.AMDKFD_IOC_PROFILER, &pmc)

	// Never forwarded.
	try(kfd, amdgpu.AMDKFD_IOC_SVM, &amdgpu.KFDSVMArgs{})
	try(kfd, amdgpu.AMDKFD_IOC_DBG_TRAP, &amdgpu.KFDDbgTrapArgs{})

	// KFD queues, events and memory.
	queue := amdgpu.KFDCreateQueueArgs{RingBaseAddress: 0x200000000, WritePointerAddress: 0x200001000, ReadPointerAddress: 0x200002000, RingSize: 4096, GPUID: gpuA, QueueType: amdgpu.KFD_IOC_QUEUE_TYPE_COMPUTE_AQL, QueuePercentage: 100}
	queueErr := try(kfd, amdgpu.AMDKFD_IOC_CREATE_QUEUE, &queue)
	event := amdgpu.KFDCreateEventArgs{EventType: amdgpu.KFD_IOC_EVENT_SIGNAL}
	eventErr := try(kfd, amdgpu.AMDKFD_IOC_CREATE_EVENT, &event)
	if eventErr == nil {
		evPtr := e.alloc(4 * 32)
		amdgpu.CopyKFDEventDataSliceOut(e.cc(), evPtr, []amdgpu.KFDEventData{{EventID: event.EventID}})
		try(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 1, Timeout: 1000})
		try(kfd, amdgpu.AMDKFD_IOC_SET_EVENT, &amdgpu.KFDSetEventArgs{EventID: event.EventID})
	}
	gtt, gttErr := e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, 2*ps, 0)
	// A userptr BO mirrors guest memory with mremap(2).
	up, upErr := e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, 2*ps, guestPage(8))
	if compute {
		expectErr(t, "CREATE_QUEUE", queueErr, nil)
		expectErr(t, "CREATE_EVENT", eventErr, nil)
		expectErr(t, "ALLOC GTT", gttErr, nil)
		expectErr(t, "ALLOC USERPTR", upErr, nil)
		expectErr(t, "MAP GTT", e.mapBO(kfd, gtt.Handle, gpuA), nil)
		expectErr(t, "MAP USERPTR", e.mapBO(kfd, up.Handle, gpuA), nil)
		// Exporting a dma-buf, with installation failure and rollback.
		exp := amdgpu.KFDExportDMABufArgs{Handle: gtt.Handle, Flags: linux.O_RDWR | linux.O_CLOEXEC}
		e.failNewFD = true
		try(kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &exp)
		e.failNextCopyOut = true
		try(kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &exp)
		if try(kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &exp) == nil {
			try(e.fileAt(int32(exp.DMABufFD)), amdgpu.DMA_BUF_IOCTL_SYNC, &amdgpu.DMABufSync{Flags: amdgpu.DMA_BUF_SYNC_START | amdgpu.DMA_BUF_SYNC_RW})
		}
		// A host failure leaves nothing behind.
		e.host.mu.Lock()
		e.host.failNext[amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU] = unix.ENOMEM
		e.host.mu.Unlock()
		if _, err := e.allocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM, ps, 0); err == nil {
			t.Errorf("ALLOC_MEMORY_OF_GPU with injected host failure succeeded")
		}
		// Unmap and free one BO explicitly; Release frees the rest.
		unmap := amdgpu.KFDUnmapMemoryFromGPUArgs{Handle: gtt.Handle, DeviceIDsArrayPtr: amdgpu.P64(e.putU32s(gpuA)), NDevices: 1}
		try(kfd, amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, &unmap)
		try(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: gtt.Handle})
		try(kfd, amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &amdgpu.KFDDestroyQueueArgs{QueueID: queue.QueueID})
		queue = e.createQueue(kfd, gpuA)
	} else {
		expectErr(t, "CREATE_QUEUE", queueErr, linuxerr.EPERM)
		expectErr(t, "CREATE_EVENT", eventErr, linuxerr.EPERM)
		expectErr(t, "ALLOC GTT", gttErr, linuxerr.EPERM)
		expectErr(t, "ALLOC USERPTR", upErr, linuxerr.EPERM)
	}

	// DRM queries.
	name := e.alloc(32)
	expectErr(t, "VERSION", e.ioctl(render, amdgpu.DRM_IOCTL_VERSION, &amdgpu.DRMVersion{NameLen: 32, Name: amdgpu.P64(name)}), nil)
	expectErr(t, "GET_CAP", e.ioctl(render, amdgpu.DRM_IOCTL_GET_CAP, &amdgpu.DRMGetCap{Capability: amdgpu.DRM_CAP_SYNCOBJ_TIMELINE}), nil)
	if _, err := e.amdgpuInfo(render, amdgpu.AMDGPU_INFO_DEV_INFO, (&amdgpu.DRMAmdgpuInfoDevice{}).SizeBytes(), 0); err != nil {
		t.Errorf("DEV_INFO: %v", err)
	}
	if _, err := e.amdgpuInfo(render2, amdgpu.AMDGPU_INFO_MEMORY, (&amdgpu.DRMAmdgpuInfoMemory{}).SizeBytes(), 0); err != nil {
		t.Errorf("MEMORY: %v", err)
	}

	// DRM contexts, buffers, submission and synchronization.
	var ctxArgs amdgpu.UnionDRMAmdgpuCtx
	ctxArgs.In().Op = amdgpu.AMDGPU_CTX_OP_ALLOC_CTX
	ctxErr := try(render, amdgpu.DRM_IOCTL_AMDGPU_CTX, &ctxArgs)
	ctxID := ctxArgs.Out().Alloc().CtxID
	gemErr := try(render, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0))
	soErr := try(render, amdgpu.DRM_IOCTL_SYNCOBJ_CREATE, &amdgpu.DRMSyncobjCreate{})
	userptr := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(guestPage(10)), Size: 2 * ps}
	userptrErr := try(render, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &userptr)
	try(render, amdgpu.DRM_IOCTL_AMDGPU_USERQ, e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, 1, 0))
	if submit {
		expectErr(t, "CTX alloc", ctxErr, nil)
		expectErr(t, "GEM_CREATE", gemErr, nil)
		expectErr(t, "SYNCOBJ_CREATE", soErr, nil)
		expectErr(t, "GEM_USERPTR", userptrErr, nil)
		vram := e.gemCreate(render, 4*ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, amdgpu.AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED)
		e.mustGemMmap(render, vram)
		va := amdgpu.DRMAmdgpuGemVA{Handle: vram, Operation: amdgpu.AMDGPU_VA_OP_MAP, Flags: amdgpu.AMDGPU_VM_PAGE_READABLE | amdgpu.AMDGPU_VM_PAGE_WRITEABLE, VAAddress: 0x100000000, MapSize: 4 * ps}
		expectErr(t, "GEM_VA", e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &va), nil)
		done := e.syncobjCreate(render, 0)
		timeline := e.syncobjCreate(render, 0)
		list := e.boListCreate(render, vram, userptr.Handle)
		cs := e.csArgs(ctxID, list,
			ibChunk(amdgpu.AMDGPU_HW_IP_COMPUTE, 0),
			chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_OUT, &amdgpu.DRMAmdgpuCsChunkSem{Handle: done}),
			chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL, &amdgpu.DRMAmdgpuCsChunkSyncobj{Handle: timeline, Point: 1}))
		expectErr(t, "CS", e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_CS, cs), nil)
		seq := cs.Out().Handle
		var wait amdgpu.UnionDRMAmdgpuWaitCS
		*wait.In() = amdgpu.DRMAmdgpuWaitCSIn{Handle: seq, IPType: amdgpu.AMDGPU_HW_IP_COMPUTE, CtxID: ctxID, Timeout: 1000}
		try(render, amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS, &wait)
		tw := amdgpu.DRMSyncobjTimelineWait{Handles: amdgpu.P64(e.putU32s(timeline)), Points: amdgpu.P64(e.putU64s(1)), CountHandles: 1, TimeoutNsec: e.host.MonotonicNowNS() + 1e9, Flags: amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_ALL}
		expectErr(t, "TIMELINE_WAIT", e.ioctl(render, amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT, &tw), nil)

		// Fence to sync_file, with installation failure and rollback.
		var f2h amdgpu.UnionDRMAmdgpuFenceToHandle
		*f2h.In() = amdgpu.DRMAmdgpuFenceToHandleIn{Fence: amdgpu.DRMAmdgpuFence{CtxID: ctxID, IPType: amdgpu.AMDGPU_HW_IP_COMPUTE, SeqNo: seq}, What: amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD}
		e.failNewFD = true
		try(render, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, &f2h)
		expectErr(t, "FENCE_TO_HANDLE", e.ioctl(render, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, &f2h), nil)
		var info amdgpu.SyncFileInfo
		try(e.fileAt(int32(f2h.Out().Handle)), amdgpu.SYNC_IOC_FILE_INFO, &info)

		// PRIME export and import between render node FDs.
		prime := amdgpu.DRMPrimeHandle{Handle: vram, Flags: amdgpu.DRM_CLOEXEC | amdgpu.DRM_RDWR}
		e.failNewFD = true
		try(render, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &prime)
		expectErr(t, "PRIME_HANDLE_TO_FD", e.ioctl(render, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &prime), nil)
		try(e.fileAt(prime.FD), amdgpu.DMA_BUF_IOCTL_SYNC, &amdgpu.DMABufSync{Flags: amdgpu.DMA_BUF_SYNC_START | amdgpu.DMA_BUF_SYNC_READ})
		_, render3 := e.openRender(minorA)
		try(render3, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &amdgpu.DRMPrimeHandle{FD: prime.FD})
		if compute {
			try(kfd, amdgpu.AMDKFD_IOC_IMPORT_DMABUF, &amdgpu.KFDImportDMABufArgs{VAAddr: 0x700000000, GPUID: gpuA, DMABufFD: uint32(prime.FD)})
		}

		// VM operations.
		var vm amdgpu.UnionDRMAmdgpuVM
		vm.In().Op = amdgpu.AMDGPU_VM_OP_RESERVE_VMID
		try(render, amdgpu.DRM_IOCTL_AMDGPU_VM, &vm)

		// A host failure leaves nothing behind.
		e.host.mu.Lock()
		e.host.failNext[amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE] = unix.ENOMEM
		e.host.mu.Unlock()
		if try(render, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)) == nil {
			t.Errorf("GEM_CREATE with injected host failure succeeded")
		}
		expectErr(t, "GEM_CLOSE", e.gemClose(render, gemCreateHandle(e, render)), nil)
	} else {
		expectErr(t, "CTX alloc", ctxErr, linuxerr.EPERM)
		expectErr(t, "GEM_CREATE", gemErr, linuxerr.EPERM)
		expectErr(t, "SYNCOBJ_CREATE", soErr, linuxerr.EPERM)
		expectErr(t, "GEM_USERPTR", userptrErr, linuxerr.EPERM)
	}

	// DRM user queues.
	if uq {
		e.createUserq(render2, amdgpu.AMDGPU_HW_IP_COMPUTE)
		q, _ := e.createUserq(render2, amdgpu.AMDGPU_HW_IP_COMPUTE)
		s := e.syncobjCreate(render2, 0)
		sig := amdgpu.DRMAmdgpuUserqSignal{QueueID: q, SyncobjHandles: amdgpu.P64(e.putU32s(s)), NumSyncobjHandles: 1}
		try(render2, amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, &sig)
		expectErr(t, "USERQ FREE", e.freeUserq(render2, q), nil)
	}

	// Release every FD while it still owns host objects: queues, events,
	// BOs, mirrors, contexts, GEM objects, syncobjs, BO lists and user
	// queues are all torn down by host ioctls.
	if compute {
		e.closeFD(kfd2Guest)
	}
	e.closeFD(kfdGuest)
	e.closeFD(kfdRenderGuest)
	e.closeFD(renderGuest)
	e.closeFD(render2Guest)
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 {
		t.Errorf("after Release: %d pinned pages", pinned)
	}
}

// gemCreateHandle creates a GTT GEM object on f and returns its handle.
func gemCreateHandle(e *testEnv, f *vfs.FileDescription) uint32 {
	return e.gemCreate(f, uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
}
