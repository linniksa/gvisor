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

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/fsutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/waiter"
)

// kfdDevice implements vfs.Device for /dev/kfd.
type kfdDevice struct {
	amdp *amdproxy
}

// Open implements vfs.Device.Open.
func (dev *kfdDevice) Open(ctx context.Context, mnt *vfs.Mount, vfsd *vfs.Dentry, opts vfs.OpenOptions) (*vfs.FileDescription, error) {
	amdp := dev.amdp
	hostFD, containerName, err := amdp.hostOps.Open(ctx, amdgpu.KFDDeviceName, amdp.useDevGofer, opts.Flags)
	if err != nil {
		return nil, err
	}
	// Check the container's policy before issuing any host ioctl (such as
	// AMDKFD_IOC_CREATE_PROCESS below).
	policy, ok := amdp.policyForContainer(containerName)
	if !ok {
		amdp.hostOps.Close(hostFD)
		ctx.Infof("amdproxy: container %q may not use AMD GPUs", containerName)
		return nil, linuxerr.EACCES
	}
	fd := &kfdFD{
		amdp:          amdp,
		hostFD:        hostFD,
		containerName: containerName,
		caps:          policy.caps,
		gpusByID:      policy.gpusByID,
		queues:        make(map[uint32]struct{}),
		events:        make(map[uint32]struct{}),
		memHandles:    make(map[uint64]*kfdMemObj),
		acquiredVMs:   make(map[uint32]uint64),
	}

	amdp.kfdMu.Lock()
	defer amdp.kfdMu.Unlock()
	if amdp.primaryKFDFD != nil || amdp.primaryQuarantined {
		// The host has bound hostFD to the sentry's primary kfd_process, which
		// is in use by another guest FD, or may still contain state (e.g.
		// running queues) of a released guest FD that amdproxy failed to
		// destroy. Sharing it would let guest FDs name, or be affected by,
		// each other's queues, events and buffers.
		if amdp.caps&policy.caps&amdconf.CapCompute == 0 {
			amdp.hostOps.Close(hostFD)
			return nil, linuxerr.EBUSY
		}
		if !amdp.settings.HasCreateProcess {
			amdp.hostOps.Close(hostFD)
			if amdp.primaryQuarantined {
				ctx.Infof("amdproxy: the primary KFD process is quarantined and the host KFD lacks AMDKFD_IOC_CREATE_PROCESS")
			} else {
				ctx.Infof("amdproxy: /dev/kfd is already open and the host KFD lacks AMDKFD_IOC_CREATE_PROCESS")
			}
			return nil, linuxerr.EBUSY
		}
		if _, errno := amdp.hostOps.Ioctl(hostFD, amdgpu.AMDKFD_IOC_CREATE_PROCESS, 0); errno != 0 {
			amdp.hostOps.Close(hostFD)
			ctx.Warningf("amdproxy: AMDKFD_IOC_CREATE_PROCESS failed: %v", errno)
			return nil, errno
		}
		fd.isSecondary = true
	}
	if err := amdp.hostOps.NotifierAdd(hostFD, &fd.queue); err != nil {
		amdp.hostOps.Close(hostFD)
		return nil, err
	}
	if err := fd.vfsfd.Init(fd, opts.Flags, auth.CredentialsFromContext(ctx), mnt, vfsd, &vfs.FileDescriptionOptions{
		UseDentryMetadata: true,
		SpecialFile:       true,
	}); err != nil {
		amdp.hostOps.NotifierRemove(hostFD)
		amdp.hostOps.Close(hostFD)
		return nil, err
	}
	// Linux's kfd_mmap() maps doorbells and MMIO with pgprot_noncached().
	fd.memmapFile.SetFD(int(hostFD))
	fd.memmapFile.SetMemType(hostarch.MemoryTypeUncached)
	if !fd.isSecondary {
		amdp.primaryKFDFD = fd
	}
	return &fd.vfsfd, nil
}

// kfdMemObj is a KFD buffer object created through a kfdFD.
type kfdMemObj struct {
	handle     uint64
	gpuID      uint32
	size       uint64
	flags      uint32
	vaAddr     uint64
	mmapOffset uint64
	// imported is true if the object was created by AMDKFD_IOC_IMPORT_DMABUF.
	imported bool
	// mirror holds the guest pages backing a USERPTR object.
	mirror      *MirroredPages
	pinnedBytes uint64
	// memType is the CPU caching mode with which the object is mapped
	// through render nodes and dma-bufs.
	memType hostarch.MemoryType
	// mappedGPUs is the set of GPUs on which the object is mapped.
	mappedGPUs map[uint32]bool
}

// kfdFD implements vfs.FileDescriptionImpl for /dev/kfd.
//
// kfdFD is not savable; KFD state is not checkpoint/restored.
type kfdFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD
	memmap.MappableNoTrackMappings
	memmap.MappableNoHugepages

	amdp          *amdproxy
	hostFD        int32
	containerName string
	queue         waiter.Queue
	memmapFile    fsutil.MmapPreciseFile

	// caps and gpusByID are the driver capabilities and GPUs (indexed by KFD
	// gpu_id) available to the FD, from the policy of the container on whose
	// behalf it was opened. Immutable.
	caps     amdconf.DriverCaps
	gpusByID map[uint32]amdconf.GPUInfo

	// isSecondary is true if hostFD was moved to a secondary kfd_process by
	// AMDKFD_IOC_CREATE_PROCESS. Immutable.
	isSecondary bool

	// mu protects the ownership tables below. It is held across host ioctls
	// that create or destroy the objects they track, so that host IDs that
	// are reused immediately after destruction can not be confused.
	mu sync.Mutex
	// +checklocks:mu
	released bool
	// queues is the set of queue IDs created through this FD.
	//
	// +checklocks:mu
	queues map[uint32]struct{}
	// events is the set of event IDs created through this FD.
	//
	// +checklocks:mu
	events map[uint32]struct{}
	// memHandles maps buffer object handles created through this FD to their
	// state.
	//
	// +checklocks:mu
	memHandles map[uint64]*kfdMemObj
	// acquiredVMs maps the GPU IDs for which AMDKFD_IOC_ACQUIRE_VM succeeded
	// to the drmRenderFD.id of the render node file that was bound, through
	// which (only) the GPU's buffer objects may be mmapped.
	//
	// +checklocks:mu
	acquiredVMs map[uint32]uint64
}

// hasCaps returns true if any capability in caps is enabled for fd.
func (fd *kfdFD) hasCaps(caps amdconf.DriverCaps) bool {
	return fd.caps&caps != 0
}

// isAllowedGPUID returns true if the GPU with KFD gpu_id gpuID is available
// to fd.
func (fd *kfdFD) isAllowedGPUID(gpuID uint32) bool {
	_, ok := fd.gpuByID(gpuID)
	return ok
}

// gpuByID returns the GPU with KFD gpu_id gpuID if it is available to fd.
func (fd *kfdFD) gpuByID(gpuID uint32) (amdconf.GPUInfo, bool) {
	return gpuByID(fd.gpusByID, gpuID)
}

// Release implements vfs.FileDescriptionImpl.Release.
//
// The host's primary kfd_process is not destroyed when its file is closed
// (see package comment), and guests may exit without freeing anything, so
// Release explicitly destroys everything created through fd, in an order
// that guarantees that the GPU stops accessing memory before the memory is
// released:
//
//  1. Destroy queues, stopping GPU execution.
//  2. Unmap and free buffer objects, and revoke their render node mmap
//     authorizations.
//  3. Destroy events.
//  4. Unpin and unmap guest pages backing freed USERPTR objects, unless a
//     queue could not be destroyed (and may thus still access them).
//  5. Close the host FD (once no guest mappings of it remain).
//
// If any step fails for the primary kfd_process, it is quarantined (see
// amdproxy.primaryQuarantined).
func (fd *kfdFD) Release(ctx context.Context) {
	amdp := fd.amdp
	amdp.hostOps.NotifierRemove(fd.hostFD)
	fd.queue.Notify(waiter.EventHUp)

	var releases []mirrorAccounting
	var quarantined []mirrorAccounting
	// queueDestroyFailed is true if a queue may still be running. If
	// teardownIncomplete is true, the host process may still contain objects
	// created through fd.
	queueDestroyFailed, teardownIncomplete := false, false
	fd.mu.Lock()
	fd.released = true
	queues, mems, events := fd.queues, fd.memHandles, fd.events
	fd.queues, fd.memHandles, fd.events, fd.acquiredVMs = nil, nil, nil, nil

	for _, queueID := range sortedKeys(queues) {
		args := amdgpu.KFDDestroyQueueArgs{QueueID: queueID}
		if _, errno := hostIoctlArgs(amdp.hostOps, fd.hostFD, amdgpu.AMDKFD_IOC_DESTROY_QUEUE, &args); errno != 0 {
			log.Warningf("amdproxy: release: destroying queue %d: %v", queueID, errno)
			queueDestroyFailed, teardownIncomplete = true, true
		}
	}
	for _, handle := range sortedKeys(mems) {
		obj := mems[handle]
		if len(obj.mappedGPUs) != 0 {
			gpus := sortedKeys(obj.mappedGPUs)
			if _, err := fd.hostMapUnmapLocked(amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, obj, gpus); err != nil {
				log.Warningf("amdproxy: release: unmapping buffer %#x from GPUs %v: %v", handle, gpus, err)
				teardownIncomplete = true
			}
		}
		// Render node mmap authorizations are revoked even if the host
		// refuses to free the object, since the guest FD that owns it is
		// gone.
		amdp.RemoveMMapOffsetsByOwner(obj)
		args := amdgpu.KFDFreeMemoryOfGPUArgs{Handle: handle}
		if _, errno := hostIoctlArgs(amdp.hostOps, fd.hostFD, amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, &args); errno != 0 {
			teardownIncomplete = true
			if obj.mirror != nil {
				quarantined = append(quarantined, mirrorAccounting{obj.mirror, obj.pinnedBytes})
				log.Warningf("amdproxy: release: freeing USERPTR buffer %#x: %v; quarantining %d pinned bytes", handle, errno, obj.pinnedBytes)
			} else {
				log.Warningf("amdproxy: release: freeing buffer %#x: %v", handle, errno)
			}
			continue
		}
		if obj.mirror != nil {
			// A queue that could not be destroyed may still access the GPUVM.
			if queueDestroyFailed {
				quarantined = append(quarantined, mirrorAccounting{obj.mirror, obj.pinnedBytes})
			} else {
				releases = append(releases, mirrorAccounting{obj.mirror, obj.pinnedBytes})
			}
		}
	}
	for _, eventID := range sortedKeys(events) {
		args := amdgpu.KFDDestroyEventArgs{EventID: eventID}
		if _, errno := hostIoctlArgs(amdp.hostOps, fd.hostFD, amdgpu.AMDKFD_IOC_DESTROY_EVENT, &args); errno != 0 {
			log.Warningf("amdproxy: release: destroying event %d: %v", eventID, errno)
			teardownIncomplete = true
		}
	}
	fd.mu.Unlock()

	for _, q := range quarantined {
		amdp.quarantineMirror(q.mirror, q.pinnedBytes)
	}
	// Only now that the host no longer references them may the guest pages
	// be released.
	for _, r := range releases {
		if r.mirror != nil {
			r.mirror.Release(ctx)
		}
		amdp.releaseUserptrBytes(r.pinnedBytes)
	}

	fd.memmapFile.MappableRelease()

	amdp.kfdMu.Lock()
	if amdp.primaryKFDFD == fd {
		if teardownIncomplete {
			log.Warningf("amdproxy: release: quarantining the primary KFD process after incomplete teardown")
			amdp.primaryQuarantined = true
		}
		amdp.primaryKFDFD = nil
	}
	amdp.kfdMu.Unlock()
}

// EventRegister implements waiter.Waitable.EventRegister.
func (fd *kfdFD) EventRegister(e *waiter.Entry) error {
	fd.queue.EventRegister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		fd.queue.EventUnregister(e)
		return err
	}
	return nil
}

// EventUnregister implements waiter.Waitable.EventUnregister.
func (fd *kfdFD) EventUnregister(e *waiter.Entry) {
	fd.queue.EventUnregister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		panic(fmt.Sprint("UpdateFD:", err))
	}
}

// Readiness implements waiter.Waitable.Readiness.
func (fd *kfdFD) Readiness(mask waiter.EventMask) waiter.EventMask {
	return fd.amdp.hostOps.NonBlockingPoll(fd.hostFD, mask)
}

// kfdFD deliberately does not implement Epollable: Linux's kfd_fops has no
// poll operation, so EPOLL_CTL_ADD on /dev/kfd fails with EPERM; the vfs
// default reproduces that.

// ownsQueue returns true if queueID was created through fd.
func (fd *kfdFD) ownsQueue(queueID uint32) bool {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	_, ok := fd.queues[queueID]
	return ok
}

// ownsEvent returns true if eventID was created through fd.
func (fd *kfdFD) ownsEvent(eventID uint32) bool {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	_, ok := fd.events[eventID]
	return ok
}

// ownsMem returns true if the buffer object handle was created through fd.
func (fd *kfdFD) ownsMem(handle uint64) bool {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	_, ok := fd.memHandles[handle]
	return ok
}
