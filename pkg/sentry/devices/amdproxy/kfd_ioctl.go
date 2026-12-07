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
	"runtime"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/cleanup"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// Bounds on guest-controlled array lengths in KFD ioctls.
const (
	// maxKFDNodes bounds AMDKFD_IOC_GET_PROCESS_APERTURES_NEW and the device
	// arrays of AMDKFD_IOC_{MAP,UNMAP}_MEMORY_{TO,FROM}_GPU.
	maxKFDNodes = 256
	// maxWaitEvents bounds AMDKFD_IOC_WAIT_EVENTS (KFD_SIGNAL_EVENT_LIMIT).
	maxWaitEvents = amdgpu.KFD_SIGNAL_EVENT_LIMIT
	// maxTileConfigs bounds both arrays of AMDKFD_IOC_GET_TILE_CONFIG.
	maxTileConfigs = 256
	// maxCUMaskBits is the largest CU mask that Linux's
	// kfd_ioctl_set_cu_mask() accepts (max_num_cus); larger masks are
	// truncated.
	maxCUMaskBits = 1024
	// maxDMABufMetadataSize bounds AMDKFD_IOC_GET_DMABUF_INFO metadata.
	maxDMABufMetadataSize = 4096
)

// Constants for AMDKFD_IOC_WAIT_EVENTS timeouts, in milliseconds.
const (
	// kfdEventTimeoutInfinite is KFD_EVENT_TIMEOUT_INFINITE from libhsakmt.
	kfdEventTimeoutInfinite = 0xffffffff
	// waitEventsSliceMS bounds each host wait for waits on any event, so
	// that the waiting task can observe interrupts.
	waitEventsSliceMS = 100
)

// kfdAllocDomainFlags are the AMDKFD_IOC_ALLOC_MEMORY_OF_GPU flags that
// select the kind of buffer object; exactly one must be set.
const kfdAllocDomainFlags = amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM |
	amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT |
	amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR |
	amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_DOORBELL |
	amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_MMIO_REMAP

// kfdIoctl holds the state of one guest ioctl on a kfdFD.
type kfdIoctl struct {
	ctx  context.Context
	fd   *kfdFD
	amdp *amdproxy
	env  taskEnv
	cc   marshal.CopyContext
	cmd  uint32
	addr hostarch.Addr
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (fd *kfdFD) Ioctl(ctx context.Context, uio usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	env, err := fd.amdp.env(ctx)
	if err != nil {
		return 0, err
	}
	c := &kfdIoctl{
		ctx:  ctx,
		fd:   fd,
		amdp: fd.amdp,
		env:  env,
		cc:   &ioCopyContext{ctx: ctx, io: uio},
		cmd:  args[1].Uint(),
		addr: args[2].Pointer(),
	}
	return c.dispatch()
}

func (c *kfdIoctl) dispatch() (uintptr, error) {
	switch c.cmd {
	// Scalar ioctls.
	case amdgpu.AMDKFD_IOC_GET_VERSION:
		return kfdForward[amdgpu.KFDGetVersionArgs](c, nil)
	case amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY:
		return kfdForward(c, func(a *amdgpu.KFDSetMemoryPolicyArgs) error {
			if err := c.checkCompute(); err != nil {
				return err
			}
			return c.checkGPU(a.GPUID)
		})
	case amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS:
		return c.getClockCounters()
	case amdgpu.AMDKFD_IOC_SET_SCRATCH_BACKING_VA:
		return kfdForward(c, func(a *amdgpu.KFDSetScratchBackingVAArgs) error {
			if err := c.checkCompute(); err != nil {
				return err
			}
			return c.checkGPU(a.GPUID)
		})
	case amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER:
		return kfdForward(c, func(a *amdgpu.KFDSetTrapHandlerArgs) error {
			if err := c.checkCompute(); err != nil {
				return err
			}
			return c.checkGPU(a.GPUID)
		})
	case amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY:
		return kfdForward(c, func(a *amdgpu.KFDGetAvailableMemoryArgs) error { return c.checkGPU(a.GPUID) })
	case amdgpu.AMDKFD_IOC_SET_XNACK_MODE:
		return kfdForward(c, func(*amdgpu.KFDSetXnackModeArgs) error { return c.checkCompute() })
	case amdgpu.AMDKFD_IOC_RUNTIME_ENABLE:
		// KFDRuntimeEnableArgs.RDebug is recorded by KFD but never
		// dereferenced, so it does not need translation.
		return kfdForward(c, func(*amdgpu.KFDRuntimeEnableArgs) error { return c.checkCompute() })
	case amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES:
		return c.getProcessApertures()

	// Queues.
	case amdgpu.AMDKFD_IOC_CREATE_QUEUE:
		return c.createQueue()
	case amdgpu.AMDKFD_IOC_DESTROY_QUEUE:
		return c.destroyQueue()
	case amdgpu.AMDKFD_IOC_UPDATE_QUEUE:
		return kfdForward(c, func(a *amdgpu.KFDUpdateQueueArgs) error {
			if err := c.checkCompute(); err != nil {
				return err
			}
			return c.checkQueue(a.QueueID)
		})
	case amdgpu.AMDKFD_IOC_ALLOC_QUEUE_GWS:
		return kfdForward(c, func(a *amdgpu.KFDAllocQueueGWSArgs) error {
			if err := c.checkCompute(); err != nil {
				return err
			}
			return c.checkQueue(a.QueueID)
		})
	case amdgpu.AMDKFD_IOC_SET_CU_MASK:
		return c.setCUMask()
	case amdgpu.AMDKFD_IOC_GET_QUEUE_WAVE_STATE:
		// CRIU/debugger-only; the kernel writes the control stack to
		// ctl_stack_address without a caller-provided size bound.
		return 0, linuxerr.EOPNOTSUPP

	// Events.
	case amdgpu.AMDKFD_IOC_CREATE_EVENT:
		return c.createEvent()
	case amdgpu.AMDKFD_IOC_DESTROY_EVENT:
		return c.destroyEvent()
	case amdgpu.AMDKFD_IOC_SET_EVENT:
		return kfdForward(c, func(a *amdgpu.KFDSetEventArgs) error {
			if err := c.checkCompute(); err != nil {
				return err
			}
			return c.checkEvent(a.EventID)
		})
	case amdgpu.AMDKFD_IOC_RESET_EVENT:
		return kfdForward(c, func(a *amdgpu.KFDResetEventArgs) error {
			if err := c.checkCompute(); err != nil {
				return err
			}
			return c.checkEvent(a.EventID)
		})
	case amdgpu.AMDKFD_IOC_WAIT_EVENTS:
		return c.waitEvents()

	// Pointer-staging ioctls.
	case amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW:
		return c.getProcessAperturesNew()
	case amdgpu.AMDKFD_IOC_GET_TILE_CONFIG:
		return c.getTileConfig()

	// Memory.
	case amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU:
		return c.allocMemoryOfGPU()
	case amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU:
		return c.freeMemoryOfGPU()
	case amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU:
		return c.mapUnmapMemory(false /* unmap */)
	case amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU:
		return c.mapUnmapMemory(true /* unmap */)

	// FD-translating ioctls.
	case amdgpu.AMDKFD_IOC_ACQUIRE_VM:
		return c.acquireVM()
	case amdgpu.AMDKFD_IOC_EXPORT_DMABUF:
		return c.exportDMABuf()
	case amdgpu.AMDKFD_IOC_IMPORT_DMABUF:
		return c.importDMABuf()
	case amdgpu.AMDKFD_IOC_GET_DMABUF_INFO:
		return c.getDMABufInfo()
	case amdgpu.AMDKFD_IOC_SMI_EVENTS:
		return c.smiEvents()

	// Profiling.
	case amdgpu.AMDKFD_IOC_PROFILER:
		return c.profiler()

	// Denied ioctls.
	case amdgpu.AMDKFD_IOC_SVM:
		// HMM-based SVM would let the GPU fault on the sentry's address
		// space; HSA_CAP_SVMAPI_SUPPORTED is cleared from the topology.
		return 0, linuxerr.EOPNOTSUPP
	case amdgpu.AMDKFD_IOC_CRIU_OP,
		amdgpu.AMDKFD_IOC_DBG_REGISTER_DEPRECATED,
		amdgpu.AMDKFD_IOC_DBG_UNREGISTER_DEPRECATED,
		amdgpu.AMDKFD_IOC_DBG_ADDRESS_WATCH_DEPRECATED,
		amdgpu.AMDKFD_IOC_DBG_WAVE_CONTROL_DEPRECATED,
		amdgpu.AMDKFD_IOC_DBG_TRAP:
		return 0, linuxerr.EPERM
	case amdgpu.AMDKFD_IOC_CREATE_PROCESS:
		// amdproxy manages kfd_process contexts itself (see kfdDevice.Open).
		return 0, linuxerr.EPERM

	default:
		c.ctx.Warningf("amdproxy: unknown KFD ioctl %#x", c.cmd)
		return 0, linuxerr.EINVAL
	}
}

// copyIn copies the ioctl argument struct from the guest if the ioctl
// request has an input direction, matching Linux's kfd_ioctl().
func (c *kfdIoctl) copyIn(args marshal.Marshallable) error {
	if in, _ := ioctlDir(c.cmd); !in {
		return nil
	}
	_, err := args.CopyIn(c.cc, c.addr)
	return err
}

// finish completes an ioctl that was forwarded to the host. Like Linux's
// kfd_ioctl(), it copies args back to the guest if the ioctl request has an
// output direction, regardless of whether the host call succeeded. Callers
// must have restored all guest pointers and FDs in args.
func (c *kfdIoctl) finish(n uintptr, errno unix.Errno, args marshal.Marshallable) (uintptr, error) {
	if _, out := ioctlDir(c.cmd); out {
		if _, err := args.CopyOut(c.cc, c.addr); err != nil {
			return 0, err
		}
	}
	if errno != 0 {
		return 0, errno
	}
	return n, nil
}

// finishInstalled completes a successful ioctl whose args report a guest FD
// that was installed with rollback (see installFDWithRollback). If the guest
// can not be told about the FD, it is uninstalled again.
func (c *kfdIoctl) finishInstalled(n uintptr, args marshal.Marshallable, rollback func()) (uintptr, error) {
	n, err := c.finish(n, 0, args)
	if err != nil {
		rollback()
	}
	return n, err
}

// host forwards the ioctl to the host with args.
func (c *kfdIoctl) host(args marshal.Marshallable) (uintptr, unix.Errno) {
	return hostIoctlArgs(c.amdp.hostOps, c.fd.hostFD, c.cmd, args)
}

// kfdForward implements ioctls whose arguments contain no pointers or FDs:
// it copies in args, calls check (if not nil), forwards args to the host and
// copies them back out.
func kfdForward[T any, PT marshalPtr[T]](c *kfdIoctl, check func(PT) error) (uintptr, error) {
	var args T
	if err := c.copyIn(PT(&args)); err != nil {
		return 0, err
	}
	if check != nil {
		if err := check(&args); err != nil {
			return 0, err
		}
	}
	n, errno := c.host(PT(&args))
	return c.finish(n, errno, PT(&args))
}

// checkGPU returns EINVAL (as for a nonexistent GPU) unless gpuID is
// available to c.fd.
func (c *kfdIoctl) checkGPU(gpuID uint32) error {
	if !c.fd.isAllowedGPUID(gpuID) {
		return linuxerr.EINVAL
	}
	return nil
}

// checkQueue returns EINVAL unless queueID was created through c.fd.
func (c *kfdIoctl) checkQueue(queueID uint32) error {
	if !c.fd.ownsQueue(queueID) {
		return linuxerr.EINVAL
	}
	return nil
}

// checkEvent returns EINVAL unless eventID was created through c.fd.
func (c *kfdIoctl) checkEvent(eventID uint32) error {
	if !c.fd.ownsEvent(eventID) {
		return linuxerr.EINVAL
	}
	return nil
}

// checkCompute returns EPERM unless compute is enabled for c.fd.
func (c *kfdIoctl) checkCompute() error {
	if !c.fd.hasCaps(amdconf.CapCompute) {
		return linuxerr.EPERM
	}
	return nil
}

// getClockCounters implements AMDKFD_IOC_GET_CLOCK_COUNTERS.
//
// The host reports system_clock_counter in the host's CLOCK_MONOTONIC_RAW
// domain. The sandbox only serves a host-aligned CLOCK_MONOTONIC_RAW if the
// sandbox may grant CapProfiling (see runsc/boot's
// shouldEnableClockMonotonicRaw), so profilers can correlate GPU timestamps
// with CPU time. FDs without CapProfiling instead receive the sandbox's
// CLOCK_MONOTONIC (in nanoseconds), so that they stay in the guest's
// virtualized clock domain and can not observe the host's raw monotonic
// clock. The GPU and CPU (TSC) counters are unaffected; ROCr queries this
// ioctl under compute and utility as well.
func (c *kfdIoctl) getClockCounters() (uintptr, error) {
	var args amdgpu.KFDGetClockCountersArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkGPU(args.GPUID); err != nil {
		return 0, err
	}
	n, errno := c.host(&args)
	if errno == 0 && !c.fd.hasCaps(amdconf.CapProfiling) {
		args.SystemClockCounter = uint64(max(0, c.env.MonotonicNowNS()))
		args.SystemClockFreq = 1_000_000_000 // The counter is in nanoseconds.
	}
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) getProcessApertures() (uintptr, error) {
	var args amdgpu.KFDGetProcessAperturesArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	n, errno := c.host(&args)
	// Hide the apertures of GPUs that are not exposed to the sandbox.
	var filtered amdgpu.KFDGetProcessAperturesArgs
	num := min(int(args.NumOfNodes), len(args.ProcessApertures))
	for i := 0; i < num; i++ {
		if c.fd.isAllowedGPUID(args.ProcessApertures[i].GPUID) {
			filtered.ProcessApertures[filtered.NumOfNodes] = args.ProcessApertures[i]
			filtered.NumOfNodes++
		}
	}
	return c.finish(n, errno, &filtered)
}

// createQueue implements AMDKFD_IOC_CREATE_QUEUE.
//
// The queue's ring_base_address, read/write_pointer_address,
// eop_buffer_address and ctx_save_restore_address are GPU virtual addresses
// in the process' GPUVM, which the guest populated with
// AMDKFD_IOC_ALLOC_MEMORY_OF_GPU and AMDKFD_IOC_MAP_MEMORY_TO_GPU; the host
// kernel resolves them through amdgpu_vm (kfd_queue_acquire_buffers()), not
// through the caller's CPU address space. Linux's
// set_queue_properties_from_user() does apply access_ok() to the ring, read
// and write pointer, EOP and context save addresses, but on x86-64 access_ok()
// only checks that addr+size <= TASK_SIZE_MAX and never dereferences the
// address. The guest's address space layout is a subset of the sentry's
// TASK_SIZE_MAX range, so forwarding the guest's values unmodified preserves
// that check, and they are never interpreted as sentry addresses.
func (c *kfdIoctl) createQueue() (uintptr, error) {
	var args amdgpu.KFDCreateQueueArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	if err := c.checkGPU(args.GPUID); err != nil {
		return 0, err
	}
	c.fd.mu.Lock()
	n, errno := c.host(&args)
	if errno == 0 {
		c.fd.queues[args.QueueID] = struct{}{}
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) destroyQueue() (uintptr, error) {
	var args amdgpu.KFDDestroyQueueArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	c.fd.mu.Lock()
	if _, ok := c.fd.queues[args.QueueID]; !ok {
		c.fd.mu.Unlock()
		return 0, linuxerr.EINVAL
	}
	n, errno := c.host(&args)
	if errno == 0 {
		delete(c.fd.queues, args.QueueID)
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) setCUMask() (uintptr, error) {
	var args amdgpu.KFDSetCUMaskArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	if err := c.checkQueue(args.QueueID); err != nil {
		return 0, err
	}
	// NumCUMask is a number of bits, which Linux requires to be a non-zero
	// multiple of 32, and truncates to maxCUMaskBits.
	if args.NumCUMask == 0 || args.NumCUMask%32 != 0 {
		return 0, linuxerr.EINVAL
	}
	origNum, origPtr := args.NumCUMask, args.CUMaskPtr
	bits := min(args.NumCUMask, maxCUMaskBits)
	mask := newStaging[uint32](int(bits / 32))
	if _, err := primitive.CopyUint32SliceIn(c.cc, origPtr.Addr(), mask); err != nil {
		return 0, err
	}
	args.NumCUMask = bits
	args.CUMaskPtr = amdgpu.P64(stagingAddr(mask))
	n, errno := c.host(&args)
	runtime.KeepAlive(mask)
	args.NumCUMask, args.CUMaskPtr = origNum, origPtr
	return c.finish(n, errno, &args)
}

// createEvent implements AMDKFD_IOC_CREATE_EVENT.
//
// On dGPUs and on APUs with separate CPU and GPU topology nodes (including
// Strix Halo), libhsakmt backs the signal event page with a KFD buffer
// object and passes its handle in event_page_offset (see Linux's
// kfd_ioctl_create_event()), so a non-zero event_page_offset must be a
// buffer handle owned by this FD.
func (c *kfdIoctl) createEvent() (uintptr, error) {
	var args amdgpu.KFDCreateEventArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	if args.NodeID != 0 {
		if err := c.checkGPU(args.NodeID); err != nil {
			return 0, err
		}
	}
	c.fd.mu.Lock()
	if args.EventPageOffset != 0 {
		if _, ok := c.fd.memHandles[args.EventPageOffset]; !ok {
			c.fd.mu.Unlock()
			return 0, linuxerr.EINVAL
		}
	}
	n, errno := c.host(&args)
	if errno == 0 {
		c.fd.events[args.EventID] = struct{}{}
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) destroyEvent() (uintptr, error) {
	var args amdgpu.KFDDestroyEventArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	c.fd.mu.Lock()
	if _, ok := c.fd.events[args.EventID]; !ok {
		c.fd.mu.Unlock()
		return 0, linuxerr.EINVAL
	}
	n, errno := c.host(&args)
	if errno == 0 {
		delete(c.fd.events, args.EventID)
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) waitEvents() (uintptr, error) {
	var args amdgpu.KFDWaitEventsArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	if args.NumEvents > maxWaitEvents {
		return 0, linuxerr.EINVAL
	}
	guestPtr := args.EventsPtr
	events := newStaging[amdgpu.KFDEventData](int(args.NumEvents))
	if len(events) != 0 {
		if _, err := amdgpu.CopyKFDEventDataSliceIn(c.cc, guestPtr.Addr(), events); err != nil {
			return 0, err
		}
	}
	c.fd.mu.Lock()
	for i := range events {
		if _, ok := c.fd.events[events[i].EventID]; !ok {
			c.fd.mu.Unlock()
			return 0, linuxerr.EINVAL
		}
		// kfd_event_data_ext is a guest pointer to an extension structure
		// reserved for future exception types. amdproxy can not translate a
		// structure it does not know, so it must never reach the host.
		if events[i].KFDEventDataExt != 0 {
			c.fd.mu.Unlock()
			return 0, linuxerr.EINVAL
		}
	}
	c.fd.mu.Unlock()

	args.EventsPtr = amdgpu.P64(stagingAddr(events))
	n, errno, interrupted := c.waitEventsHost(&args, events)
	runtime.KeepAlive(events)
	args.EventsPtr = guestPtr
	if interrupted {
		// Like Linux's kfd_wait_on_events().
		return 0, linuxerr.ERESTARTSYS
	}
	if errno == 0 && len(events) != 0 {
		if _, err := amdgpu.CopyKFDEventDataSliceOut(c.cc, guestPtr.Addr(), events); err != nil {
			return 0, err
		}
	}
	return c.finish(n, errno, &args)
}

// waitEventsHost forwards AMDKFD_IOC_WAIT_EVENTS to the host. The host wait
// can not observe signals delivered to the guest, so waits with long (or
// infinite) timeouts are split into host waits of at most waitEventsSliceMS,
// checking for interrupts in between. interrupted is true if the wait was
// interrupted.
//
// wait_for_all trade-off: short waits (timeout <= waitEventsSliceMS) pass
// the full event set to the host in a single ioctl, with exactly Linux's
// semantics. Long and infinite waits (timeout > waitEventsSliceMS) must be
// sliced to remain interruptible, but slicing a host wait for all events
// would be wrong: a host wait_for_all that times out still consumes the
// auto-reset events that were signaled, so every timed-out slice would lose
// them. A sliced wait for all events instead waits for the events one
// element at a time, in array order, each in its own sequence of slices;
// an event consumed by an earlier element stays consumed (and counted) for
// the rest of the wait, so no consumed auto-reset event is lost across slice
// timeouts. The cost is that only the current element has a registered
// waiter at any time: an auto-reset event later in the array that fires
// meanwhile is not consumed until its turn (so a competing waiter may
// consume it first), and if the overall timeout expires on an earlier
// element, later signaled events remain unconsumed (which Linux would have
// consumed). An interrupted wait returns ERESTARTSYS, and a restarted wait
// starts over from the first element without remembering which auto-reset
// events the interrupted attempt already consumed.
//
// Like kfd_wait_on_events(), a finite timeout is updated to the remaining
// time (in milliseconds) when the wait returns.
func (c *kfdIoctl) waitEventsHost(args *amdgpu.KFDWaitEventsArgs, events []amdgpu.KFDEventData) (n uintptr, errno unix.Errno, interrupted bool) {
	timeout := args.Timeout
	if timeout <= waitEventsSliceMS || len(events) == 0 {
		// A single host wait, which updates the timeout itself.
		n, errno = c.host(args)
		return n, errno, false
	}
	start := c.amdp.hostOps.MonotonicNowNS()
	defer func() {
		args.Timeout = c.remainingWaitMS(timeout, start)
	}()
	if args.WaitForAll == 0 {
		return c.waitEventsSliced(args, timeout, start)
	}
	guestEventsPtr := args.EventsPtr
	defer func() { args.EventsPtr = guestEventsPtr }()
	for i := range events {
		one := *args
		one.EventsPtr = amdgpu.P64(stagingAddr(events[i : i+1]))
		one.NumEvents = 1
		one.WaitForAll = 0
		n, errno, interrupted = c.waitEventsSliced(&one, timeout, start)
		args.WaitResult = one.WaitResult
		if interrupted || errno != 0 || one.WaitResult != amdgpu.KFD_IOC_WAIT_RESULT_COMPLETE {
			return n, errno, interrupted
		}
	}
	return n, errno, false
}

// remainingWaitMS returns the time left of a wait with timeout timeoutMS
// (which may be kfdEventTimeoutInfinite) that started at start (in host
// CLOCK_MONOTONIC nanoseconds).
func (c *kfdIoctl) remainingWaitMS(timeoutMS uint32, start int64) uint32 {
	if timeoutMS == kfdEventTimeoutInfinite {
		return timeoutMS
	}
	elapsedMS := (c.amdp.hostOps.MonotonicNowNS() - start) / int64(time.Millisecond)
	return uint32(max(0, int64(timeoutMS)-max(0, elapsedMS)))
}

// waitEventsSliced waits for args (which must not wait for all of several
// events) with a timeout of timeoutMS from start, in host waits of at most
// waitEventsSliceMS, checking for interrupts in between.
func (c *kfdIoctl) waitEventsSliced(args *amdgpu.KFDWaitEventsArgs, timeoutMS uint32, start int64) (n uintptr, errno unix.Errno, interrupted bool) {
	for {
		slice := min(uint32(waitEventsSliceMS), c.remainingWaitMS(timeoutMS, start))
		args.Timeout = slice
		n, errno = c.host(args)
		if errno != 0 || args.WaitResult != amdgpu.KFD_IOC_WAIT_RESULT_TIMEOUT || slice == 0 {
			return n, errno, false
		}
		if c.env.Interrupted() {
			return 0, 0, true
		}
	}
}

func (c *kfdIoctl) getProcessAperturesNew() (uintptr, error) {
	var args amdgpu.KFDGetProcessAperturesNewArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if args.NumOfNodes > maxKFDNodes {
		return 0, linuxerr.EINVAL
	}
	guestPtr, guestNum := args.KFDProcessDeviceAperturesPtr, args.NumOfNodes

	// The host fills in the first min(num_of_nodes, n_pdds) of the process'
	// devices, in an order that may interleave hidden GPUs, so first query
	// n_pdds and fetch every device.
	query := amdgpu.KFDGetProcessAperturesNewArgs{}
	if _, errno := c.host(&query); errno != 0 {
		return 0, errno
	}
	if query.NumOfNodes > maxKFDNodes {
		c.ctx.Warningf("amdproxy: host KFD reports %d process devices", query.NumOfNodes)
		return 0, linuxerr.EINVAL
	}
	apertures := newStaging[amdgpu.KFDProcessDeviceApertures](int(query.NumOfNodes))
	hostArgs := amdgpu.KFDGetProcessAperturesNewArgs{
		KFDProcessDeviceAperturesPtr: amdgpu.P64(stagingAddr(apertures)),
		NumOfNodes:                   query.NumOfNodes,
	}
	var errno unix.Errno
	if len(apertures) != 0 {
		_, errno = c.host(&hostArgs)
		runtime.KeepAlive(apertures)
	}
	if errno != 0 {
		return c.finish(0, errno, &args)
	}
	filtered := make([]amdgpu.KFDProcessDeviceApertures, 0, len(apertures))
	for _, ap := range apertures[:min(int(hostArgs.NumOfNodes), len(apertures))] {
		if c.fd.isAllowedGPUID(ap.GPUID) {
			filtered = append(filtered, ap)
		}
	}
	if guestNum == 0 {
		// Query for the number of devices.
		args.NumOfNodes = uint32(len(filtered))
		return c.finish(0, 0, &args)
	}
	filtered = filtered[:min(len(filtered), int(guestNum))]
	if len(filtered) != 0 {
		if _, err := amdgpu.CopyKFDProcessDeviceAperturesSliceOut(c.cc, guestPtr.Addr(), filtered); err != nil {
			return 0, err
		}
	}
	args.KFDProcessDeviceAperturesPtr = guestPtr
	args.NumOfNodes = uint32(len(filtered))
	return c.finish(0, 0, &args)
}

func (c *kfdIoctl) getTileConfig() (uintptr, error) {
	var args amdgpu.KFDGetTileConfigArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkGPU(args.GPUID); err != nil {
		return 0, err
	}
	if args.NumTileConfigs > maxTileConfigs || args.NumMacroTileConfigs > maxTileConfigs {
		return 0, linuxerr.EINVAL
	}
	guestTile, guestMacro := args.TileConfigPtr, args.MacroTileConfigPtr
	guestNumTile, guestNumMacro := args.NumTileConfigs, args.NumMacroTileConfigs
	var tile, macro []uint32
	if guestTile != 0 {
		tile = newStaging[uint32](int(guestNumTile))
	}
	if guestMacro != 0 {
		macro = newStaging[uint32](int(guestNumMacro))
	}
	args.TileConfigPtr = amdgpu.P64(stagingAddr(tile))
	args.MacroTileConfigPtr = amdgpu.P64(stagingAddr(macro))
	n, errno := c.host(&args)
	runtime.KeepAlive(tile)
	runtime.KeepAlive(macro)
	args.TileConfigPtr, args.MacroTileConfigPtr = guestTile, guestMacro
	if errno == 0 {
		// The host may reduce the counts to the number of configs it has.
		if num := min(args.NumTileConfigs, uint32(len(tile))); num != 0 {
			if _, err := primitive.CopyUint32SliceOut(c.cc, guestTile.Addr(), tile[:num]); err != nil {
				return 0, err
			}
		}
		if num := min(args.NumMacroTileConfigs, uint32(len(macro))); num != 0 {
			if _, err := primitive.CopyUint32SliceOut(c.cc, guestMacro.Addr(), macro[:num]); err != nil {
				return 0, err
			}
		}
		args.NumTileConfigs = min(args.NumTileConfigs, guestNumTile)
		args.NumMacroTileConfigs = min(args.NumMacroTileConfigs, guestNumMacro)
	}
	return c.finish(n, errno, &args)
}

// renderMMapMemType returns the CPU caching mode with which amdgpu maps a
// KFD buffer object allocated with flags through a render node: VRAM is
// mapped write-combined (amdgpu_ttm_io_mem_reserve()); KFD never requests
// USWC for GTT, which is therefore mapped cached (ttm_cached).
func renderMMapMemType(flags uint32) hostarch.MemoryType {
	if flags&amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_VRAM != 0 {
		return hostarch.MemoryTypeWriteCombine
	}
	return hostarch.MemoryTypeWriteBack
}

func (c *kfdIoctl) allocMemoryOfGPU() (uintptr, error) {
	var args amdgpu.KFDAllocMemoryOfGPUArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	gpu, ok := c.fd.gpuByID(args.GPUID)
	if !ok {
		return 0, linuxerr.EINVAL
	}
	if args.Size == 0 {
		return 0, linuxerr.EINVAL
	}
	domain := args.Flags & kfdAllocDomainFlags
	if domain == 0 || domain&(domain-1) != 0 {
		return 0, linuxerr.EINVAL
	}
	if domain == amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_USERPTR {
		return c.allocUserptr(&args)
	}

	c.fd.mu.Lock()
	// The render node file through which the GPU's buffer objects are
	// mmapped (Linux requires AMDKFD_IOC_ACQUIRE_VM before allocating).
	renderID := c.fd.acquiredVMs[args.GPUID]
	n, errno := c.host(&args)
	if errno == 0 {
		obj := &kfdMemObj{
			handle:     args.Handle,
			gpuID:      args.GPUID,
			size:       args.Size,
			flags:      args.Flags,
			vaAddr:     args.VAAddr,
			mmapOffset: args.MmapOffset,
			memType:    renderMMapMemType(args.Flags),
			mappedGPUs: make(map[uint32]bool),
		}
		if args.Flags&(amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_DOORBELL|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_MMIO_REMAP) != 0 {
			obj.memType = hostarch.MemoryTypeUncached
		}
		// Doorbell and MMIO objects are CPU-mapped through /dev/kfd (see
		// kfdFD.ConfigureMMap); others only through the render node file
		// whose VM was acquired for the GPU (which Linux grants access to the
		// buffer object's mmap offset).
		if renderID != 0 && args.MmapOffset != 0 && args.Flags&(amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_DOORBELL|amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_MMIO_REMAP) == 0 {
			size, ok := hostarch.Addr(args.Size).RoundUp()
			if ok {
				if err := c.amdp.RecordMMapOffset(renderID, gpu.RenderMinor, args.MmapOffset, uint64(size), renderMMapMemType(args.Flags), obj); err != nil {
					c.ctx.Warningf("amdproxy: recording mmap offset of buffer %#x: %v", args.Handle, err)
				}
			}
		}
		c.fd.memHandles[args.Handle] = obj
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, &args)
}

// allocUserptr implements AMDKFD_IOC_ALLOC_MEMORY_OF_GPU for
// KFD_IOC_ALLOC_MEM_FLAGS_USERPTR, for which mmap_offset is an input holding
// the guest CPU address of the memory to register.
func (c *kfdIoctl) allocUserptr(args *amdgpu.KFDAllocMemoryOfGPUArgs) (uintptr, error) {
	if c.fd.isSecondary {
		// Linux rejects USERPTR in secondary kfd_process contexts.
		return 0, linuxerr.EOPNOTSUPP
	}
	guestAddr := args.MmapOffset
	appAR, err := mirrorAlignedRange(guestAddr, args.Size)
	if err != nil {
		return 0, err
	}
	pinnedBytes := uint64(appAR.Length())
	if err := c.amdp.reserveUserptrBytes(pinnedBytes); err != nil {
		return 0, err
	}
	cu := cleanup.Make(func() { c.amdp.releaseUserptrBytes(pinnedBytes) })
	defer cu.Clean()
	// amdgpu registers KFD userptrs without AMDGPU_GEM_USERPTR_READONLY
	// (init_user_pages()), so the host faults them in for writing even if
	// KFD_IOC_ALLOC_MEM_FLAGS_WRITABLE (which only controls the GPU mapping)
	// is not set, which fails for a read-only mapping. The guest mapping must
	// therefore always permit writing. (A read-only mirror would not do:
	// the sentry mapping that backs it may be writable even if the guest's
	// is not, so the host's write faults would bypass the guest's
	// permissions.)
	mp, sentryVA, err := c.env.MirrorGuestPages(guestAddr, args.Size, true /* writable */)
	if err != nil {
		return 0, err
	}

	c.fd.mu.Lock()
	args.MmapOffset = uint64(sentryVA)
	n, errno := c.host(args)
	// Never reveal the sentry address to the guest.
	args.MmapOffset = guestAddr
	if errno != 0 {
		c.fd.mu.Unlock()
		mp.Release(c.ctx)
		return c.finish(n, errno, args)
	}
	c.fd.memHandles[args.Handle] = &kfdMemObj{
		handle:      args.Handle,
		gpuID:       args.GPUID,
		size:        args.Size,
		flags:       args.Flags,
		vaAddr:      args.VAAddr,
		mmapOffset:  guestAddr,
		mirror:      mp,
		pinnedBytes: pinnedBytes,
		memType:     hostarch.MemoryTypeWriteBack,
		mappedGPUs:  make(map[uint32]bool),
	}
	cu.Release()
	c.fd.mu.Unlock()
	return c.finish(n, errno, args)
}

func (c *kfdIoctl) freeMemoryOfGPU() (uintptr, error) {
	var args amdgpu.KFDFreeMemoryOfGPUArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	c.fd.mu.Lock()
	obj, ok := c.fd.memHandles[args.Handle]
	if !ok {
		c.fd.mu.Unlock()
		return 0, linuxerr.EINVAL
	}
	// Free the host object first: the guest pages backing a USERPTR object
	// may only be released once the GPU can no longer access them.
	n, errno := c.host(&args)
	if errno == 0 {
		delete(c.fd.memHandles, args.Handle)
		c.amdp.RemoveMMapOffsetsByOwner(obj)
	}
	c.fd.mu.Unlock()
	if errno == 0 && obj.mirror != nil {
		obj.mirror.Release(c.ctx)
		c.amdp.releaseUserptrBytes(obj.pinnedBytes)
	}
	return c.finish(n, errno, &args)
}

// mapUnmapMemory implements AMDKFD_IOC_MAP_MEMORY_TO_GPU and
// AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, whose argument structs have identical
// layouts.
func (c *kfdIoctl) mapUnmapMemory(unmap bool) (uintptr, error) {
	var args amdgpu.KFDMapMemoryToGPUArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	if args.NDevices == 0 || args.NDevices > maxKFDNodes || args.NSuccess > args.NDevices {
		return 0, linuxerr.EINVAL
	}
	guestPtr := args.DeviceIDsArrayPtr
	ids := newStaging[uint32](int(args.NDevices))
	if _, err := primitive.CopyUint32SliceIn(c.cc, guestPtr.Addr(), ids); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := c.checkGPU(id); err != nil {
			return 0, err
		}
	}

	c.fd.mu.Lock()
	obj, ok := c.fd.memHandles[args.Handle]
	if !ok {
		c.fd.mu.Unlock()
		return 0, linuxerr.EINVAL
	}
	origSuccess := args.NSuccess
	args.DeviceIDsArrayPtr = amdgpu.P64(stagingAddr(ids))
	n, errno := c.host(&args)
	runtime.KeepAlive(ids)
	// The host updates n_success as it goes, even if a later device fails, so
	// account for (and report) partial success.
	args.NSuccess = max(origSuccess, min(args.NSuccess, args.NDevices))
	for _, id := range ids[origSuccess:args.NSuccess] {
		if unmap {
			delete(obj.mappedGPUs, id)
		} else {
			obj.mappedGPUs[id] = true
		}
	}
	c.fd.mu.Unlock()
	args.DeviceIDsArrayPtr = guestPtr
	if unmap {
		unmapArgs := amdgpu.KFDUnmapMemoryFromGPUArgs(args)
		return c.finish(n, errno, &unmapArgs)
	}
	return c.finish(n, errno, &args)
}

// hostMapUnmapLocked maps or unmaps obj on gpus on the host and updates
// obj.mappedGPUs. cmd is AMDKFD_IOC_MAP_MEMORY_TO_GPU or
// AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU.
//
// Preconditions: fd.mu is locked.
func (fd *kfdFD) hostMapUnmapLocked(cmd uint32, obj *kfdMemObj, gpus []uint32) (uint32, error) {
	ids := newStaging[uint32](len(gpus))
	copy(ids, gpus)
	args := amdgpu.KFDMapMemoryToGPUArgs{
		Handle:            obj.handle,
		DeviceIDsArrayPtr: amdgpu.P64(stagingAddr(ids)),
		NDevices:          uint32(len(ids)),
	}
	_, errno := hostIoctlArgs(fd.amdp.hostOps, fd.hostFD, cmd, &args)
	runtime.KeepAlive(ids)
	nSuccess := min(args.NSuccess, uint32(len(ids)))
	for _, id := range ids[:nSuccess] {
		if cmd == amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU {
			delete(obj.mappedGPUs, id)
		} else {
			obj.mappedGPUs[id] = true
		}
	}
	if errno != 0 {
		return nSuccess, errno
	}
	return nSuccess, nil
}

// lookupRenderFD returns the render node FD at guestFD in the calling task's
// FD table, with a reference held, if it belongs to this amdproxy.
func (c *kfdIoctl) lookupRenderFD(guestFD int32) (*vfs.FileDescription, *drmRenderFD, error) {
	file := c.env.GetFile(guestFD)
	if file == nil {
		return nil, nil, linuxerr.EBADF
	}
	rfd, ok := file.Impl().(*drmRenderFD)
	if !ok || rfd.amdp != c.amdp {
		file.DecRef(c.ctx)
		return nil, nil, linuxerr.EINVAL
	}
	return file, rfd, nil
}

// lookupDMABufFD returns the dma-buf FD at guestFD in the calling task's FD
// table, with a reference held, if it was created by this amdproxy.
func (c *kfdIoctl) lookupDMABufFD(guestFD int32) (*vfs.FileDescription, *dmabufFD, error) {
	file := c.env.GetFile(guestFD)
	if file == nil {
		return nil, nil, linuxerr.EBADF
	}
	dfd, ok := file.Impl().(*dmabufFD)
	if !ok || dfd.amdp != c.amdp {
		file.DecRef(c.ctx)
		return nil, nil, linuxerr.EINVAL
	}
	return file, dfd, nil
}

func (c *kfdIoctl) acquireVM() (uintptr, error) {
	var args amdgpu.KFDAcquireVMArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	gpu, ok := c.fd.gpuByID(args.GPUID)
	if !ok {
		return 0, linuxerr.EINVAL
	}
	file, rfd, err := c.lookupRenderFD(int32(args.DRMFD))
	if err != nil {
		return 0, err
	}
	defer file.DecRef(c.ctx)
	if rfd.minor != gpu.RenderMinor {
		return 0, linuxerr.EINVAL
	}
	rfd.mu.Lock()
	hasDetached := len(rfd.detachedHandles) != 0
	rfd.mu.Unlock()
	if hasDetached {
		rfd.reapDetachedHandles(c.ctx, c.env, true /* pollOnly */)
	}
	rfd.mu.Lock()
	if rfd.hasUserptrLocked() {
		rfd.mu.Unlock()
		return 0, linuxerr.EBUSY
	}
	rfd.kfdVMAcquiring++
	rfd.mu.Unlock()

	guestFD := args.DRMFD
	c.fd.mu.Lock()
	args.DRMFD = uint32(rfd.hostFD)
	n, errno := c.host(&args)
	args.DRMFD = guestFD
	if errno == 0 {
		c.fd.acquiredVMs[args.GPUID] = rfd.id
	}
	c.fd.mu.Unlock()

	rfd.mu.Lock()
	rfd.kfdVMAcquiring--
	if errno == 0 {
		rfd.kfdVMAcquired = true
	}
	rfd.mu.Unlock()
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) exportDMABuf() (uintptr, error) {
	var args amdgpu.KFDExportDMABufArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	if args.Flags&^(linux.O_ACCMODE|linux.O_CLOEXEC) != 0 {
		return 0, linuxerr.EINVAL
	}
	guestFlags, guestFD := args.Flags, args.DMABufFD
	c.fd.mu.Lock()
	obj, ok := c.fd.memHandles[args.Handle]
	if !ok {
		c.fd.mu.Unlock()
		return 0, linuxerr.EINVAL
	}
	if obj.mirror != nil {
		// Like DRM_IOCTL_PRIME_HANDLE_TO_FD of userptr objects: importers
		// could keep accessing the pinned guest pages after the buffer is
		// freed (and Linux's kfd_ioctl_export_dmabuf() rejects userptrs).
		c.fd.mu.Unlock()
		return 0, linuxerr.EPERM
	}
	size, memType := obj.size, obj.memType
	// The sentry never execs, but never leak host FDs regardless. O_CLOEXEC
	// is applied to the guest FD only if the guest requested it.
	args.Flags |= linux.O_CLOEXEC
	n, errno := c.host(&args)
	c.fd.mu.Unlock()
	args.Flags = guestFlags
	if errno != 0 {
		args.DMABufFD = guestFD
		return c.finish(n, errno, &args)
	}
	// newDMABufFD closes the host FD on failure.
	newFD, rollback, err := newDMABufFD(c.ctx, c.env, c.amdp, int32(args.DMABufFD), guestFlags&linux.O_ACCMODE, size, memType, guestFlags&linux.O_CLOEXEC != 0)
	if err != nil {
		return 0, err
	}
	args.DMABufFD = uint32(newFD)
	return c.finishInstalled(n, &args, rollback)
}

func (c *kfdIoctl) importDMABuf() (uintptr, error) {
	var args amdgpu.KFDImportDMABufArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkCompute(); err != nil {
		return 0, err
	}
	if err := c.checkGPU(args.GPUID); err != nil {
		return 0, err
	}
	file, dfd, err := c.lookupDMABufFD(int32(args.DMABufFD))
	if err != nil {
		return 0, err
	}
	defer file.DecRef(c.ctx)
	guestFD := args.DMABufFD
	c.fd.mu.Lock()
	args.DMABufFD = uint32(dfd.hostFD)
	n, errno := c.host(&args)
	args.DMABufFD = guestFD
	if errno == 0 {
		c.fd.memHandles[args.Handle] = &kfdMemObj{
			handle:     args.Handle,
			gpuID:      args.GPUID,
			vaAddr:     args.VAAddr,
			size:       dfd.size,
			memType:    dfd.memType,
			imported:   true,
			mappedGPUs: make(map[uint32]bool),
		}
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) getDMABufInfo() (uintptr, error) {
	var args amdgpu.KFDGetDMABufInfoArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	file, dfd, err := c.lookupDMABufFD(int32(args.DMABufFD))
	if err != nil {
		return 0, err
	}
	defer file.DecRef(c.ctx)
	guestFD, guestMeta := args.DMABufFD, args.MetadataPtr
	var meta []byte
	if guestMeta != 0 && args.MetadataSize != 0 {
		if args.MetadataSize > maxDMABufMetadataSize {
			return 0, linuxerr.EINVAL
		}
		meta = newStaging[byte](int(args.MetadataSize))
	}
	args.DMABufFD = uint32(dfd.hostFD)
	args.MetadataPtr = amdgpu.P64(stagingAddr(meta))
	n, errno := c.host(&args)
	runtime.KeepAlive(meta)
	args.DMABufFD, args.MetadataPtr = guestFD, guestMeta
	// Never reveal anything about buffers on hidden GPUs.
	if (errno == 0 || args.GPUID != 0) && !c.fd.isAllowedGPUID(args.GPUID) {
		c.ctx.Warningf("amdproxy: AMDKFD_IOC_GET_DMABUF_INFO returned hidden gpu_id %#x", args.GPUID)
		return 0, linuxerr.EPERM
	}
	if errno == 0 && len(meta) != 0 {
		if num := min(int(args.MetadataSize), len(meta)); num != 0 {
			if _, err := c.cc.CopyOutBytes(guestMeta.Addr(), meta[:num]); err != nil {
				return 0, err
			}
		}
	}
	return c.finish(n, errno, &args)
}

func (c *kfdIoctl) smiEvents() (uintptr, error) {
	if !c.fd.hasCaps(amdconf.CapUtility | amdconf.CapProfiling) {
		return 0, linuxerr.EPERM
	}
	var args amdgpu.KFDSMIEventsArgs
	if err := c.copyIn(&args); err != nil {
		return 0, err
	}
	if err := c.checkGPU(args.GPUID); err != nil {
		return 0, err
	}
	guestFD := args.AnonFD
	n, errno := c.host(&args)
	if errno != 0 {
		args.AnonFD = guestFD
		return c.finish(n, errno, &args)
	}
	newFD, rollback, err := newSMIEventFD(c.ctx, c.env, c.amdp, c.fd.caps, int32(args.AnonFD))
	if err != nil {
		return 0, err
	}
	args.AnonFD = uint32(newFD)
	return c.finishInstalled(n, &args, rollback)
}

func (c *kfdIoctl) profiler() (uintptr, error) {
	if !c.fd.hasCaps(amdconf.CapProfiling) {
		return 0, linuxerr.EPERM
	}
	return kfdForward(c, func(a *amdgpu.KFDProfilerArgs) error {
		switch a.Op {
		case amdgpu.KFD_IOC_PROFILER_PMC:
			return c.checkGPU(a.Pmc().GPUID)
		case amdgpu.KFD_IOC_PROFILER_PTL_CONTROL:
			return c.checkGPU(a.Ptl().GPUID)
		case amdgpu.KFD_IOC_PROFILER_VERSION:
			return nil
		default:
			return linuxerr.EINVAL
		}
	})
}
