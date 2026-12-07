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

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
)

// capsUserq are the capabilities that permit using amdgpu user queues.
const capsUserq = amdconf.CapCompute | amdconf.CapGraphics

// userqCreateFlags are the valid AMDGPU_USERQ_OP_CREATE flags.
const userqCreateFlags = amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_MASK |
	amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_SECURE

// userq implements DRM_IOCTL_AMDGPU_USERQ.
//
// User queues are rings in GPU memory that the GPU's firmware schedules
// directly: once created, work is submitted by writing the ring and the
// doorbell, without any ioctl. amdproxy therefore validates every buffer
// object that the queue references, and frees all queues before any memory
// that they may access when the FD is released.
func (c *drmIoctl) userq() (uintptr, error) {
	if !c.fd.gpu.HasUserQ {
		return 0, linuxerr.EOPNOTSUPP
	}
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuUserq](c)
	if err != nil {
		return 0, err
	}
	in := *args.In()
	switch in.Op {
	case amdgpu.AMDGPU_USERQ_OP_CREATE:
		return c.userqCreate(args, &in)
	case amdgpu.AMDGPU_USERQ_OP_FREE:
		return c.userqFree(args, &in)
	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
}

// userqCreate implements AMDGPU_USERQ_OP_CREATE.
func (c *drmIoctl) userqCreate(args *amdgpu.UnionDRMAmdgpuUserq, in *amdgpu.DRMAmdgpuUserqIn) (uintptr, error) {
	if err := c.requireCaps(capsUserq); err != nil {
		return c.finishErr(err, args)
	}
	// The MQD (memory queue descriptor) is IP-specific; every supported
	// variant contains only GPU virtual addresses.
	var caps amdconf.DriverCaps
	var mqdSize int
	switch in.IPType {
	case amdgpu.AMDGPU_HW_IP_GFX:
		caps, mqdSize = amdconf.CapGraphics, sizeOf[amdgpu.DRMAmdgpuUserqMqdGfx11]()
	case amdgpu.AMDGPU_HW_IP_COMPUTE:
		caps, mqdSize = capsUserq, sizeOf[amdgpu.DRMAmdgpuUserqMqdComputeGfx11]()
	case amdgpu.AMDGPU_HW_IP_DMA:
		caps, mqdSize = capsUserq, sizeOf[amdgpu.DRMAmdgpuUserqMqdSdmaGfx11]()
	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if err := c.requireCaps(caps); err != nil {
		return c.finishErr(err, args)
	}
	if in.MQDSize != uint64(mqdSize) || in.MQD == 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if in.Flags&^userqCreateFlags != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if in.Flags&amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_SECURE != 0 {
		// Trusted memory zone queues are for protected content.
		return c.finishErr(linuxerr.EPERM, args)
	}
	prio := (in.Flags & amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_MASK) >> amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_SHIFT
	if prio == amdgpu.AMDGPU_USERQ_CREATE_FLAGS_QUEUE_PRIORITY_HIGH {
		// Like high priority contexts, high priority queues require
		// CAP_SYS_NICE on Linux.
		return c.finishErr(linuxerr.EACCES, args)
	}
	if in.QueueVA == 0 || in.QueueSize == 0 || in.QueueSize%256 != 0 ||
		in.RptrVA == 0 || in.RptrVA%8 != 0 || in.WptrVA == 0 || in.WptrVA%8 != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	// All MQD sizes are multiples of 8 bytes; stage as uint64s for alignment.
	mqd, err := c.copyInU64s(in.MQD.Addr(), mqdSize/8)
	if err != nil {
		return 0, err
	}

	fd := c.fd
	fd.mu.Lock()
	db, ok := fd.gemLocked(in.DoorbellHandle)
	if !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	// doorbell_offset indexes (at least 32-bit) doorbells in the BO.
	if db.domains&amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL == 0 || db.size == 0 || uint64(in.DoorbellOffset)*4 >= db.size {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.EINVAL, args)
	}
	args.In().MQD = amdgpu.P64(stagingAddr(mqd))
	n, errno := c.host(args)
	runtime.KeepAlive(mqd)
	// out.queue_id does not overlap mqd; never return the staged pointer.
	args.In().MQD = in.MQD
	if errno == 0 {
		fd.userqs[args.Out().QueueID] = struct{}{}
	}
	fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// userqFree implements AMDGPU_USERQ_OP_FREE.
func (c *drmIoctl) userqFree(args *amdgpu.UnionDRMAmdgpuUserq, in *amdgpu.DRMAmdgpuUserqIn) (uintptr, error) {
	fd := c.fd
	fd.mu.Lock()
	if _, ok := fd.userqs[in.QueueID]; !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	n, errno := c.host(args)
	if errno == 0 {
		delete(fd.userqs, in.QueueID)
	}
	fd.mu.Unlock()
	if errno == 0 {
		// Once no user queues remain, userptr objects that were closed
		// while queues existed may be closed on the host.
		fd.reapDetachedHandles(c.ctx, c.env, false)
	}
	return c.finish(n, errno, args)
}

// userqSignal implements DRM_IOCTL_AMDGPU_USERQ_SIGNAL.
func (c *drmIoctl) userqSignal() (uintptr, error) {
	if !c.fd.gpu.HasUserQ {
		return 0, linuxerr.EOPNOTSUPP
	}
	args, err := drmCopyIn[amdgpu.DRMAmdgpuUserqSignal](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsUserq); err != nil {
		return c.finishErr(err, args)
	}
	if args.Pad != 0 || args.Pad0 != 0 || args.Pad1 != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if args.NumSyncobjHandles > maxSyncobjCount || args.NumBOReadHandles > maxBOListEntries || args.NumBOWriteHandles > maxBOListEntries {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guest := *args
	syncobjs, err := c.copyInU32s(guest.SyncobjHandles.Addr(), int(guest.NumSyncobjHandles))
	if err != nil {
		return 0, err
	}
	var points []uint64
	if guest.SyncobjPoints != 0 {
		if points, err = c.copyInU64s(guest.SyncobjPoints.Addr(), len(syncobjs)); err != nil {
			return 0, err
		}
	}
	readBOs, err := c.copyInU32s(guest.BOReadHandles.Addr(), int(guest.NumBOReadHandles))
	if err != nil {
		return 0, err
	}
	writeBOs, err := c.copyInU32s(guest.BOWriteHandles.Addr(), int(guest.NumBOWriteHandles))
	if err != nil {
		return 0, err
	}

	fd := c.fd
	fd.mu.Lock()
	if _, ok := fd.userqs[guest.QueueID]; !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	if err := fd.checkSyncobjsLocked(syncobjs); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	if err := fd.checkGEMsLocked(readBOs); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	if err := fd.checkGEMsLocked(writeBOs); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	args.SyncobjHandles = amdgpu.P64(stagingAddr(syncobjs))
	args.SyncobjPoints = amdgpu.P64(stagingAddr(points))
	args.BOReadHandles = amdgpu.P64(stagingAddr(readBOs))
	args.BOWriteHandles = amdgpu.P64(stagingAddr(writeBOs))
	n, errno := c.host(args)
	fd.mu.Unlock()
	runtime.KeepAlive(syncobjs)
	runtime.KeepAlive(points)
	runtime.KeepAlive(readBOs)
	runtime.KeepAlive(writeBOs)
	args.SyncobjHandles, args.SyncobjPoints = guest.SyncobjHandles, guest.SyncobjPoints
	args.BOReadHandles, args.BOWriteHandles = guest.BOReadHandles, guest.BOWriteHandles
	return c.finish(n, errno, args)
}

// userqWait implements DRM_IOCTL_AMDGPU_USERQ_WAIT, which returns the GPU
// addresses and values of the fences that a user queue must wait for (the
// queue then waits on the GPU). With num_fences == 0, the host only reports
// the number of fences.
func (c *drmIoctl) userqWait() (uintptr, error) {
	if !c.fd.gpu.HasUserQ {
		return 0, linuxerr.EOPNOTSUPP
	}
	args, err := drmCopyIn[amdgpu.DRMAmdgpuUserqWait](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsUserq); err != nil {
		return c.finishErr(err, args)
	}
	if args.Pad != 0 || args.Pad0 != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if args.NumSyncobjHandles > maxSyncobjCount || args.NumSyncobjTimelineHandles > maxSyncobjCount ||
		args.NumBOReadHandles > maxBOListEntries || args.NumBOWriteHandles > maxBOListEntries ||
		args.NumFences > maxUserqFences {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guest := *args
	syncobjs, err := c.copyInU32s(guest.SyncobjHandles.Addr(), int(guest.NumSyncobjHandles))
	if err != nil {
		return 0, err
	}
	timelines, err := c.copyInU32s(guest.SyncobjTimelineHandles.Addr(), int(guest.NumSyncobjTimelineHandles))
	if err != nil {
		return 0, err
	}
	points, err := c.copyInU64s(guest.SyncobjTimelinePoints.Addr(), len(timelines))
	if err != nil {
		return 0, err
	}
	readBOs, err := c.copyInU32s(guest.BOReadHandles.Addr(), int(guest.NumBOReadHandles))
	if err != nil {
		return 0, err
	}
	writeBOs, err := c.copyInU32s(guest.BOWriteHandles.Addr(), int(guest.NumBOWriteHandles))
	if err != nil {
		return 0, err
	}
	var fences []amdgpu.DRMAmdgpuUserqFenceInfo
	if guest.NumFences != 0 {
		if guest.OutFences == 0 {
			return c.finishErr(linuxerr.EFAULT, args)
		}
		fences = newStaging[amdgpu.DRMAmdgpuUserqFenceInfo](int(guest.NumFences))
	}

	fd := c.fd
	fd.mu.Lock()
	if _, ok := fd.userqs[guest.WaitqID]; !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	for _, handles := range [][]uint32{syncobjs, timelines} {
		if err := fd.checkSyncobjsLocked(handles); err != nil {
			fd.mu.Unlock()
			return c.finishErr(err, args)
		}
	}
	for _, handles := range [][]uint32{readBOs, writeBOs} {
		if err := fd.checkGEMsLocked(handles); err != nil {
			fd.mu.Unlock()
			return c.finishErr(err, args)
		}
	}
	args.SyncobjHandles = amdgpu.P64(stagingAddr(syncobjs))
	args.SyncobjTimelineHandles = amdgpu.P64(stagingAddr(timelines))
	args.SyncobjTimelinePoints = amdgpu.P64(stagingAddr(points))
	args.BOReadHandles = amdgpu.P64(stagingAddr(readBOs))
	args.BOWriteHandles = amdgpu.P64(stagingAddr(writeBOs))
	args.OutFences = amdgpu.P64(stagingAddr(fences))
	n, errno := c.host(args)
	fd.mu.Unlock()
	runtime.KeepAlive(syncobjs)
	runtime.KeepAlive(timelines)
	runtime.KeepAlive(points)
	runtime.KeepAlive(readBOs)
	runtime.KeepAlive(writeBOs)
	runtime.KeepAlive(fences)
	args.SyncobjHandles, args.SyncobjTimelineHandles = guest.SyncobjHandles, guest.SyncobjTimelineHandles
	args.SyncobjTimelinePoints = guest.SyncobjTimelinePoints
	args.BOReadHandles, args.BOWriteHandles = guest.BOReadHandles, guest.BOWriteHandles
	args.OutFences = guest.OutFences
	// The fence VAs are GPU virtual addresses, not sentry addresses.
	if errno == 0 && len(fences) != 0 {
		if num := min(int(args.NumFences), len(fences)); num != 0 {
			if _, err := amdgpu.CopyDRMAmdgpuUserqFenceInfoSliceOut(c.cc, guest.OutFences.Addr(), fences[:num]); err != nil {
				return 0, err
			}
		}
	}
	return c.finish(n, errno, args)
}
