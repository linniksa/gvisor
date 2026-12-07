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
	"fmt"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// These tests replay the ioctl sequences of real userspace stacks against
// the mock host, driving the full VFS file implementations.

// TestWorkloadROCrCompute replays ROCr/HIP (libhsakmt) initialization and a
// compute dispatch on Strix Halo (gfx1151).
func TestWorkloadROCrCompute(t *testing.T) {
	e := newDRMEnv(t, amdconf.CapCompute, false)
	ps := uint64(hostarch.PageSize)
	kfdGuest, kfd := e.openKFD()
	renderGuest, render := e.openRender(minorA)

	var ver amdgpu.KFDGetVersionArgs
	expectErr(t, "GET_VERSION", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_VERSION, &ver), nil)
	expectErr(t, "ACQUIRE_VM", e.ioctl(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(renderGuest), GPUID: gpuA}), nil)
	apPtr := e.alloc(4 * (&amdgpu.KFDProcessDeviceApertures{}).SizeBytes())
	ap := amdgpu.KFDGetProcessAperturesNewArgs{KFDProcessDeviceAperturesPtr: amdgpu.P64(apPtr), NumOfNodes: 4}
	expectErr(t, "GET_PROCESS_APERTURES_NEW", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW, &ap), nil)
	if ap.NumOfNodes != 2 {
		t.Errorf("apertures: %d nodes", ap.NumOfNodes)
	}

	// VRAM and GTT buffers, CPU-mapped through the render node with their
	// caching modes.
	vram := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_PUBLIC, 4*ps, 0)
	gtt := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, 2*ps, 0)
	if mt, err := e.mmapType(render, vram.MmapOffset, 4*ps); err != nil || mt != hostarch.MemoryTypeWriteCombine {
		t.Errorf("VRAM mmap: %v %v", mt, err)
	}
	if mt, err := e.mmapType(render, gtt.MmapOffset, 2*ps); err != nil || mt != hostarch.MemoryTypeWriteBack {
		t.Errorf("GTT mmap: %v %v", mt, err)
	}
	for _, h := range []uint64{vram.Handle, gtt.Handle} {
		expectErr(t, "MAP_MEMORY_TO_GPU", e.mapBO(kfd, h, gpuA), nil)
	}

	// Register guest memory as a userptr: the "GPU" reads and writes it
	// through the sentry mirror.
	const off = 0x40
	guestAddr := uint64(e.guest.base) + 3*ps + off
	e.guest.page(3)[off] = 0x5c
	up := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, ps, guestAddr)
	if up.MmapOffset != guestAddr || e.host.primary.bos[up.Handle].userptrByte != 0x5c {
		t.Errorf("USERPTR: %+v", up)
	}
	*ptrAt[byte](uintptr(e.host.lastUserptrVA) + 1) = 0xd7
	if e.guest.page(3)[off+1] != 0xd7 {
		t.Errorf("GPU write through the mirror not visible to the guest")
	}
	expectErr(t, "MAP userptr", e.mapBO(kfd, up.Handle, gpuA), nil)

	// AQL queue with its doorbell, and a signal event.
	q := e.createQueue(kfd, gpuA)
	dbOpts := &memmap.MMapOpts{Length: ps, Offset: q.DoorbellOffset &^ (ps - 1), Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess}
	expectErr(t, "doorbell mmap", kfd.ConfigureMMap(e.ctx, dbOpts), nil)
	r := memmap.MappableRange{Start: dbOpts.Offset, End: dbOpts.Offset + ps}
	if ts, err := dbOpts.Mappable.Translate(e.ctx, r, r, hostarch.Write); err != nil || ts[0].File.MemoryType() != hostarch.MemoryTypeUncached {
		t.Errorf("doorbell Translate: %+v %v", ts, err)
	}
	dbOpts.MappingIdentity.DecRef(e.ctx)
	evPage := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, ps, 0)
	expectErr(t, "MAP event page", e.mapBO(kfd, evPage.Handle, gpuA), nil)
	ev := e.createEvent(kfd, evPage.Handle)

	// The dispatch completes.
	evPtr := e.alloc(4 * 32)
	amdgpu.CopyKFDEventDataSliceOut(e.cc(), evPtr, []amdgpu.KFDEventData{{EventID: ev}})
	wait := amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 1, Timeout: 1000}
	expectErr(t, "WAIT_EVENTS", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &wait), nil)
	if wait.WaitResult != amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE {
		t.Errorf("WAIT_EVENTS: %+v", wait)
	}
	// A long wait is interrupted by a signal.
	e.host.waitResults = []uint32{amdgpu.KFD_IOC_WAIT_RESULT_TIMEOUT}
	e.interrupted = true
	expectErr(t, "WAIT_EVENTS interrupted", e.ioctl(kfd, amdgpu.AMDKFD_IOC_WAIT_EVENTS, &amdgpu.KFDWaitEventsArgs{EventsPtr: amdgpu.P64(evPtr), NumEvents: 1, Timeout: kfdEventTimeoutInfinite}), linuxerr.ERESTARTSYS)
	e.interrupted = false

	// Clean teardown.
	expectErr(t, "DESTROY_QUEUE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &amdgpu.KFDDestroyQueueArgs{QueueID: q.QueueID}), nil)
	expectErr(t, "DESTROY_EVENT", e.ioctl(kfd, amdgpu.AMDKFD_IOC_DESTROY_EVENT, &amdgpu.KFDDestroyEventArgs{EventID: ev}), nil)
	for _, h := range []uint64{vram.Handle, gtt.Handle, up.Handle} {
		unmap := amdgpu.KFDUnmapMemoryFromGPUArgs{Handle: h, DeviceIDsArrayPtr: amdgpu.P64(e.putU32s(gpuA)), NDevices: 1}
		expectErr(t, "UNMAP", e.ioctl(kfd, amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, &unmap), nil)
		expectErr(t, "FREE", e.ioctl(kfd, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &amdgpu.KFDFreeMemoryOfGPUArgs{Handle: h}), nil)
	}
	e.closeFD(kfdGuest)
	e.closeFD(renderGuest)
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 || e.amdp.numMMapTokens() != 0 {
		t.Errorf("after teardown: %d pinned pages, %d tokens", pinned, e.amdp.numMMapTokens())
	}
}

// TestWorkloadRADV replays Mesa RADV device initialization, a graphics and
// compute submission, and teardown on gfx1151 and RDNA 4 (gfx1201).
func TestWorkloadRADV(t *testing.T) {
	for _, minor := range []uint32{minorA, minorB} {
		t.Run(fmt.Sprintf("renderD%d", minor), func(t *testing.T) {
			e := newDRMEnv(t, 0, false)
			ps := uint64(hostarch.PageSize)
			guestFD, f := e.openRender(minor)
			fd := drmOf(f)
			d := e.host.drm(fd.hostFD)

			name := e.alloc(32)
			ver := amdgpu.DRMVersion{NameLen: 32, Name: amdgpu.P64(name)}
			expectErr(t, "VERSION", e.ioctl(f, amdgpu.DRM_IOCTL_VERSION, &ver), nil)
			if string(e.getBytes(name, int(ver.NameLen))) != "amdgpu" {
				t.Errorf("VERSION: driver %q", e.getBytes(name, int(ver.NameLen)))
			}
			for _, c := range []uint64{amdgpu.DRM_CAP_SYNCOBJ_TIMELINE, amdgpu.DRM_CAP_PRIME} {
				expectErr(t, "GET_CAP", e.ioctl(f, amdgpu.DRM_IOCTL_GET_CAP, &amdgpu.DRMGetCap{Capability: c}), nil)
			}
			if _, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_DEV_INFO, (&amdgpu.DRMAmdgpuInfoDevice{}).SizeBytes(), 0); err != nil {
				t.Errorf("DEV_INFO: %v", err)
			}
			for _, ip := range []uint32{amdgpu.AMDGPU_HW_IP_GFX, amdgpu.AMDGPU_HW_IP_COMPUTE, amdgpu.AMDGPU_HW_IP_DMA} {
				if _, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_HW_IP_INFO, (&amdgpu.DRMAmdgpuInfoHWIP{}).SizeBytes(), 0, ip); err != nil {
					t.Errorf("HW_IP_INFO %d: %v", ip, err)
				}
			}
			if _, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_MEMORY, (&amdgpu.DRMAmdgpuInfoMemory{}).SizeBytes(), 0); err != nil {
				t.Errorf("MEMORY: %v", err)
			}

			ctx := e.ctxAlloc(f)
			vramFlags := uint64(amdgpu.AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED)
			if minor == minorB {
				vramFlags |= amdgpu.AMDGPU_GEM_CREATE_GFX12_DCC
			}
			vram := e.gemCreate(f, 16*ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, vramFlags)
			gtt := e.gemCreate(f, 4*ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, amdgpu.AMDGPU_GEM_CREATE_CPU_GTT_USWC)
			cmd := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
			for h, want := range map[uint32]hostarch.MemoryType{vram: hostarch.MemoryTypeWriteCombine, gtt: hostarch.MemoryTypeWriteCombine, cmd: hostarch.MemoryTypeWriteBack} {
				obj, _ := fd.gem(h)
				off := e.mustGemMmap(f, h)
				if mt, err := e.mmapType(f, off, obj.size); err != nil || mt != want {
					t.Errorf("mmap %d: %v %v, want %v", h, mt, err, want)
				}
				va := amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, Flags: amdgpu.AMDGPU_VM_PAGE_READABLE | amdgpu.AMDGPU_VM_PAGE_WRITEABLE | amdgpu.AMDGPU_VM_PAGE_EXECUTABLE, VAAddress: 0x100000000 + uint64(h)<<24, MapSize: obj.size}
				expectErr(t, "GEM_VA", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &va), nil)
			}
			done := e.syncobjCreate(f, 0)
			timeline := e.syncobjCreate(f, 0)
			list := e.boListCreate(f, vram, gtt, cmd)

			args := e.csArgs(ctx, 0,
				chunkOf(amdgpu.AMDGPU_CHUNK_ID_CP_GFX_SHADOW, &amdgpu.DRMAmdgpuCsChunkCpGfxShadow{ShadowVA: 0x200000, CSAVA: 0x210000, Flags: amdgpu.AMDGPU_CS_CHUNK_CP_GFX_SHADOW_FLAGS_INIT_SHADOW}),
				ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0),
				e.boHandlesChunk(vram, gtt, cmd),
				chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_OUT, &amdgpu.DRMAmdgpuCsChunkSem{Handle: done}),
				chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL, &amdgpu.DRMAmdgpuCsChunkSyncobj{Handle: timeline, Point: 1}),
			)
			expectErr(t, "CS gfx", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, args), nil)
			seq := args.Out().Handle
			expectErr(t, "CS compute", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CS, e.csArgs(ctx, list, ibChunk(amdgpu.AMDGPU_HW_IP_COMPUTE, 0), chunkOf(amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL, &amdgpu.DRMAmdgpuCsChunkSyncobj{Handle: timeline, Point: 2}))), nil)

			tw := amdgpu.DRMSyncobjTimelineWait{Handles: amdgpu.P64(e.putU32s(timeline)), Points: amdgpu.P64(e.putU64s(2)), CountHandles: 1, TimeoutNsec: e.host.MonotonicNowNS() + 1e9, Flags: amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_ALL}
			expectErr(t, "TIMELINE_WAIT", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT, &tw), nil)

			var f2h amdgpu.UnionDRMAmdgpuFenceToHandle
			*f2h.In() = amdgpu.DRMAmdgpuFenceToHandleIn{Fence: amdgpu.DRMAmdgpuFence{CtxID: ctx, IPType: amdgpu.AMDGPU_HW_IP_GFX, SeqNo: seq}, What: amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD}
			expectErr(t, "FENCE_TO_HANDLE", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, &f2h), nil)
			sync := e.fileAt(int32(f2h.Out().Handle))
			var info amdgpu.SyncFileInfo
			expectErr(t, "SYNC_IOC_FILE_INFO", e.ioctl(sync, amdgpu.SYNC_IOC_FILE_INFO, &info), nil)
			if info.NumFences == 0 {
				t.Errorf("SYNC_IOC_FILE_INFO: %+v", info)
			}

			// Ordered close, as by radv_DestroyDevice().
			expectErr(t, "BO_LIST DESTROY", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, e.boListArgs(amdgpu.AMDGPU_BO_LIST_OP_DESTROY, list)), nil)
			for _, s := range []uint32{done, timeline} {
				expectErr(t, "SYNCOBJ_DESTROY", e.ioctl(f, amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, &amdgpu.DRMSyncobjDestroy{Handle: s}), nil)
			}
			for _, h := range []uint32{vram, gtt, cmd} {
				expectErr(t, "GEM_CLOSE", e.gemClose(f, h), nil)
			}
			var free amdgpu.UnionDRMAmdgpuCtx
			*free.In() = amdgpu.DRMAmdgpuCtxIn{Op: amdgpu.AMDGPU_CTX_OP_FREE_CTX, CtxID: ctx}
			expectErr(t, "FREE_CTX", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_CTX, &free), nil)
			if g, c, l, s, u, tok := fd.counts(); g+c+l+s+u+tok != 0 {
				t.Errorf("objects left: %d %d %d %d %d %d", g, c, l, s, u, tok)
			}
			e.log.reset()
			e.closeFD(guestFD)
			if len(d.gems)+len(d.ctxs)+len(d.syncobjs)+len(d.boLists) != 0 || e.log.count("drm:") != 0 {
				t.Errorf("release after clean teardown: %v", e.log.snapshot())
			}
		})
	}
}

// TestWorkloadUserQ replays the ROCm 7 / Linux 6.18+ DRM user queue
// lifecycle.
func TestWorkloadUserQ(t *testing.T) {
	devSize := (&amdgpu.DRMAmdgpuInfoDevice{}).SizeBytes()
	hwSize := (&amdgpu.DRMAmdgpuInfoHWIP{}).SizeBytes()

	t.Run("unsupported", func(t *testing.T) {
		e := newDRMEnv(t, 0, false)
		_, f := e.openRender(minorA)
		buf, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_DEV_INFO, devSize, 0xff)
		expectErr(t, "DEV_INFO", err, nil)
		var dev amdgpu.DRMAmdgpuInfoDevice
		dev.UnmarshalUnsafe(buf)
		buf, err = e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_HW_IP_INFO, hwSize, 0xff, amdgpu.AMDGPU_HW_IP_COMPUTE)
		expectErr(t, "HW_IP_INFO", err, nil)
		var hw amdgpu.DRMAmdgpuInfoHWIP
		hw.UnmarshalUnsafe(buf)
		if dev.UserqIPMask != 0 || hw.UserqNumSlots != 0 {
			t.Errorf("user queues advertised: mask %#x slots %d", dev.UserqIPMask, hw.UserqNumSlots)
		}
		e.expectDenied("USERQ", f, amdgpu.DRM_IOCTL_AMDGPU_USERQ, e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, 1, 0), linuxerr.EOPNOTSUPP)
		e.expectDenied("doorbell BO", f, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(uint64(hostarch.PageSize), amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL, 0), linuxerr.EOPNOTSUPP)
	})

	t.Run("supported", func(t *testing.T) {
		e := newDRMEnv(t, 0, true)
		ps := uint64(hostarch.PageSize)
		guestFD, f := e.openRender(minorA)
		fd := drmOf(f)
		d := e.host.drm(fd.hostFD)
		buf, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_DEV_INFO, devSize, 0)
		expectErr(t, "DEV_INFO", err, nil)
		var dev amdgpu.DRMAmdgpuInfoDevice
		dev.UnmarshalUnsafe(buf)
		if dev.UserqIPMask&(1<<amdgpu.AMDGPU_HW_IP_COMPUTE) == 0 {
			t.Fatalf("user queues not advertised")
		}
		if _, err := e.amdgpuInfo(f, amdgpu.AMDGPU_INFO_UQ_FW_AREAS, 16, 0, amdgpu.AMDGPU_HW_IP_COMPUTE); err != nil {
			t.Errorf("UQ_FW_AREAS: %v", err)
		}
		ctx := e.ctxAlloc(f)
		_ = ctx

		db := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL, 0)
		dbOff := e.mustGemMmap(f, db)
		if mt, err := e.mmapType(f, dbOff, ps); err != nil || mt != hostarch.MemoryTypeUncached {
			t.Errorf("doorbell mmap: %v %v", mt, err)
		}
		ring := e.gemCreate(f, 16*ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
		rwptr := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
		eop := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
		for i, h := range []uint32{ring, rwptr, eop} {
			va := amdgpu.DRMAmdgpuGemVA{Handle: h, Operation: amdgpu.AMDGPU_VA_OP_MAP, Flags: amdgpu.AMDGPU_VM_PAGE_READABLE | amdgpu.AMDGPU_VM_PAGE_WRITEABLE, VAAddress: 0x600000 + uint64(i)<<20, MapSize: ps}
			expectErr(t, "GEM_VA", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, &va), nil)
		}
		create := e.userqArgs(amdgpu.AMDGPU_HW_IP_COMPUTE, db, 0)
		expectErr(t, "USERQ CREATE", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ, create), nil)
		q := create.Out().QueueID
		if d.userqs[q] == nil || d.userqs[q].mqd[0] != 0x720000 {
			t.Fatalf("user queue not created: %+v", d.userqs[q])
		}

		s := e.syncobjCreate(f, 0)
		sig := amdgpu.DRMAmdgpuUserqSignal{QueueID: q, SyncobjHandles: amdgpu.P64(e.putU32s(s)), NumSyncobjHandles: 1, BOWriteHandles: amdgpu.P64(e.putU32s(ring)), NumBOWriteHandles: 1}
		expectErr(t, "USERQ_SIGNAL", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, &sig), nil)
		wait := amdgpu.DRMAmdgpuUserqWait{WaitqID: q, SyncobjHandles: amdgpu.P64(e.putU32s(s)), NumSyncobjHandles: 1}
		expectErr(t, "USERQ_WAIT count", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, &wait), nil)
		out := e.alloc(int(wait.NumFences) * 16)
		wait.OutFences = amdgpu.P64(out)
		expectErr(t, "USERQ_WAIT", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, &wait), nil)
		fences := make([]amdgpu.DRMAmdgpuUserqFenceInfo, wait.NumFences)
		amdgpu.CopyDRMAmdgpuUserqFenceInfoSliceIn(e.cc(), out, fences)
		if len(fences) != 2 || fences[0].VA != 0x800000001000 || wait.OutFences != amdgpu.P64(out) {
			t.Errorf("USERQ_WAIT: %+v %+v", wait, fences)
		}
		expectErr(t, "USERQ FREE", e.freeUserq(f, q), nil)
		e.log.reset()
		e.closeFD(guestFD)
		if e.log.count("drm:userq_free") != 0 || len(d.gems) != 0 {
			t.Errorf("release after USERQ FREE: %v", e.log.snapshot())
		}
	})
}

// TestWorkloadInterop exercises buffer and fence sharing between KFD and
// render node FDs, and isolation between FDs and sandboxes.
func TestWorkloadInterop(t *testing.T) {
	e := newDRMEnv(t, 0, false)
	ps := uint64(hostarch.PageSize)
	_, kfd := e.openKFD()
	rGuest, r1 := e.openRender(minorA)
	_, r2 := e.openRender(minorA)
	expectErr(t, "ACQUIRE_VM", e.ioctl(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(rGuest), GPUID: gpuA}), nil)

	// KFD BO -> dma-buf -> render node GEM handle.
	kbo := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM, 3*ps, 0)
	exp := amdgpu.KFDExportDMABufArgs{Handle: kbo.Handle, Flags: linux.O_RDWR | linux.O_CLOEXEC}
	expectErr(t, "EXPORT_DMABUF", e.ioctl(kfd, amdgpu.AMDKFD_IOC_EXPORT_DMABUF, &exp), nil)
	imp := amdgpu.DRMPrimeHandle{FD: int32(exp.DMABufFD)}
	expectErr(t, "PRIME_FD_TO_HANDLE", e.ioctl(r2, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &imp), nil)
	if obj, ok := drmOf(r2).gem(imp.Handle); !ok || obj.size != 3*ps || obj.memType != hostarch.MemoryTypeWriteCombine {
		t.Errorf("KFD BO imported into DRM: %+v", obj)
	}
	off := e.mustGemMmap(r2, imp.Handle)
	if mt, err := e.mmapType(r2, off, 3*ps); err != nil || mt != hostarch.MemoryTypeWriteCombine {
		t.Errorf("imported KFD BO mmap: %v %v", mt, err)
	}
	// The dma-buf itself is mapped write-combined too.
	if mt := e.fileAt(int32(exp.DMABufFD)).Impl().(*dmabufFD).memmapFile.MemoryType(); mt != hostarch.MemoryTypeWriteCombine {
		t.Errorf("KFD dma-buf memory type %v", mt)
	}

	// DRM BO -> dma-buf -> KFD.
	gtt := e.gemCreate(r1, 2*ps, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)
	pexp := amdgpu.DRMPrimeHandle{Handle: gtt, Flags: amdgpu.DRM_CLOEXEC | amdgpu.DRM_RDWR}
	expectErr(t, "PRIME_HANDLE_TO_FD", e.ioctl(r1, amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, &pexp), nil)
	kimp := amdgpu.KFDImportDMABufArgs{VAAddr: 0x700000000, GPUID: gpuA, DMABufFD: uint32(pexp.FD)}
	expectErr(t, "IMPORT_DMABUF", e.ioctl(kfd, amdgpu.AMDKFD_IOC_IMPORT_DMABUF, &kimp), nil)
	if obj := kfdOf(kfd).memObj(kimp.Handle); obj == nil || obj.size != 2*ps || obj.memType != hostarch.MemoryTypeWriteBack {
		t.Errorf("DRM BO imported into KFD: %+v", obj)
	}

	// syncobj -> sync_file, merged with an amdgpu fence's sync_file.
	ctx := e.ctxAlloc(r1)
	s := e.syncobjCreate(r1, amdgpu.DRM_SYNCOBJ_CREATE_SIGNALED)
	h2f := amdgpu.DRMSyncobjHandle{Handle: s, Flags: amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE}
	expectErr(t, "HANDLE_TO_FD sync_file", e.ioctl(r1, amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, &h2f), nil)
	var f2h amdgpu.UnionDRMAmdgpuFenceToHandle
	*f2h.In() = amdgpu.DRMAmdgpuFenceToHandleIn{Fence: amdgpu.DRMAmdgpuFence{CtxID: ctx, SeqNo: 1}, What: amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD}
	expectErr(t, "FENCE_TO_HANDLE", e.ioctl(r1, amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, &f2h), nil)
	merge := amdgpu.SyncMergeData{FD2: int32(f2h.Out().Handle), Fence: -1}
	copy(merge.Name[:], "radv-merge")
	expectErr(t, "SYNC_IOC_MERGE", e.ioctl(e.fileAt(h2f.FD), amdgpu.SYNC_IOC_MERGE, &merge), nil)
	// The merged sync_file is imported into another FD's syncobj.
	s2 := e.syncobjCreate(r2, 0)
	expectErr(t, "IMPORT_SYNC_FILE", e.ioctl(r2, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{Handle: s2, FD: merge.Fence, Flags: amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE}), nil)

	// Two FDs of the same render node are isolated, both for handles and
	// mmap tokens.
	h1 := e.gemCreate(r1, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
	off1 := e.mustGemMmap(r1, h1)
	if _, err := e.mmapRender(r2, off1, ps); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("r2 mapping r1's BO: %v", err)
	}
	var mm amdgpu.UnionDRMAmdgpuGemMmap
	mm.In().Handle = h1 + 100
	e.expectDenied("r2 GEM_MMAP of unknown handle", r2, amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, &mm, linuxerr.ENOENT)
	e.expectDenied("r2 using r1's context", r2, amdgpu.DRM_IOCTL_AMDGPU_CS, e.csArgs(ctx, 0, ibChunk(amdgpu.AMDGPU_HW_IP_GFX, 0)), linuxerr.EINVAL)

	// Another sandbox (a different amdproxy) can not use this sandbox's
	// dma-bufs or syncobj FDs, even if it somehow obtains them.
	other := newDRMEnv(t, 0, false)
	_, of := other.openRender(minorA)
	foreignDB := other.install(e.fileAt(pexp.FD))
	other.expectDenied("foreign dma-buf", of, amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, &amdgpu.DRMPrimeHandle{FD: foreignDB}, linuxerr.EINVAL)
	foreignSync := other.install(e.fileAt(merge.Fence))
	os2 := other.syncobjCreate(of, 0)
	other.expectDenied("foreign sync_file", of, amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, &amdgpu.DRMSyncobjHandle{Handle: os2, FD: foreignSync, Flags: amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE}, linuxerr.EINVAL)
}

// TestWorkloadAbruptTeardown checks that a process that exits without
// freeing anything leaves no host state behind, and that GPU execution is
// stopped before any memory is released.
func TestWorkloadAbruptTeardown(t *testing.T) {
	e := newDRMEnv(t, 0, true)
	ps := uint64(hostarch.PageSize)
	kfdGuest, kfd := e.openKFD()
	kfdRenderGuest, _ := e.openRender(minorA)
	r1Guest, r1 := e.openRender(minorA)
	r2Guest, r2 := e.openRender(minorB)
	expectErr(t, "ACQUIRE_VM", e.ioctl(kfd, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &amdgpu.KFDAcquireVMArgs{DRMFD: uint32(kfdRenderGuest), GPUID: gpuA}), nil)

	// KFD state.
	kq := e.createQueue(kfd, gpuA)
	kup := e.mustAllocBO(kfd, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE, ps, uint64(e.guest.base))
	expectErr(t, "MAP userptr", e.mapBO(kfd, kup.Handle, gpuA), nil)
	kev := e.createEvent(kfd, 0)

	// DRM state on two render nodes.
	type drmState struct {
		f       *vfs.FileDescription
		q, list uint32
		ctx     uint32
		up      uint32
		s       uint32
		mirror  *MirroredPages
		d       *mockDRM
	}
	var states []*drmState
	for i, f := range []*vfs.FileDescription{r1, r2} {
		st := &drmState{f: f, d: e.host.drm(drmOf(f).hostFD)}
		st.q, _ = e.createUserq(f, amdgpu.AMDGPU_HW_IP_GFX)
		vram := e.gemCreate(f, ps, amdgpu.AMDGPU_GEM_DOMAIN_VRAM, 0)
		e.mustGemMmap(f, vram)
		st.list = e.boListCreate(f, vram)
		st.ctx = e.ctxAlloc(f)
		up := amdgpu.DRMAmdgpuGemUserptr{Addr: amdgpu.P64(uint64(e.guest.base) + uint64(2+i)*ps), Size: ps}
		expectErr(t, "GEM_USERPTR", e.ioctl(f, amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, &up), nil)
		st.up = up.Handle
		obj, _ := drmOf(f).gem(up.Handle)
		st.mirror = obj.mirror
		st.s = e.syncobjCreate(f, 0)
		states = append(states, st)
	}

	e.log.reset()
	e.closeFD(kfdGuest)
	e.closeFD(kfdRenderGuest)
	e.closeFD(r1Guest)
	e.closeFD(r2Guest)

	idx := func(prefix string, from int) int {
		for i, ev := range e.log.snapshot()[from:] {
			if len(ev) >= len(prefix) && ev[:len(prefix)] == prefix {
				return from + i
			}
		}
		t.Errorf("no %q after %d in %v", prefix, from, e.log.snapshot())
		return -1
	}
	// KFD: queues before memory before events.
	if dq, fu, de := idx(fmt.Sprintf("destroy_queue:%d", kq.QueueID), 0), idx(fmt.Sprintf("free:%#x", kup.Handle), 0), idx(fmt.Sprintf("destroy_event:%d", kev), 0); !(dq < fu && fu < de) {
		t.Errorf("KFD teardown order: %v", e.log.snapshot())
	}
	// DRM: per FD, user queues, BO lists, contexts, idle wait, GEM close,
	// syncobjs, then unpinning.
	start := 0
	for _, st := range states {
		uq := idx(fmt.Sprintf("drm:userq_free:%d", st.q), start)
		bl := idx(fmt.Sprintf("drm:bo_list_destroy:%d", st.list), start)
		cf := idx(fmt.Sprintf("drm:ctx_free:%d", st.ctx), start)
		wi := idx(fmt.Sprintf("drm:wait_idle:%d", st.up), start)
		gc := idx(fmt.Sprintf("drm:gem_close:%d", st.up), start)
		sd := idx(fmt.Sprintf("drm:syncobj_destroy:%d", st.s), start)
		un := idx("mirror:unpin", sd)
		if !(uq < bl && bl < cf && cf < wi && wi < gc && gc < sd && sd < un) {
			t.Errorf("DRM teardown order: %v", e.log.snapshot())
		}
		start = un + 1
		if !st.mirror.Released() {
			t.Errorf("DRM userptr mirror not released")
		}
		if n := len(st.d.gems) + len(st.d.ctxs) + len(st.d.boLists) + len(st.d.syncobjs) + len(st.d.userqs); n != 0 {
			t.Errorf("host DRM objects leaked: %d", n)
		}
	}
	p := e.host.primary
	if len(p.queues) != 0 || len(p.events) != 0 || p.bos[kup.Handle] != nil {
		t.Errorf("host KFD state leaked: %v %v %v", p.queues, p.events, p.bos)
	}
	if _, _, pinned, _, _ := e.mops.stats(); pinned != 0 || e.amdp.numMMapTokens() != 0 {
		t.Errorf("leaked: %d pinned pages, %d tokens", pinned, e.amdp.numMMapTokens())
	}
}
