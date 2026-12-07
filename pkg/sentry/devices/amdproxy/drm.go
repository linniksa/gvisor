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
	"math"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/fsutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/waiter"
)

// drmRenderDevice implements vfs.Device for /dev/dri/renderD<minor>.
type drmRenderDevice struct {
	amdp  *amdproxy
	minor uint32
}

// Open implements vfs.Device.Open.
func (dev *drmRenderDevice) Open(ctx context.Context, mnt *vfs.Mount, vfsd *vfs.Dentry, opts vfs.OpenOptions) (*vfs.FileDescription, error) {
	amdp := dev.amdp
	if _, ok := amdp.gpuByRenderMinor(dev.minor); !ok {
		return nil, linuxerr.ENODEV
	}
	hostFD, containerName, err := amdp.hostOps.Open(ctx, renderNodeRelPath(dev.minor), amdp.useDevGofer, opts.Flags)
	if err != nil {
		return nil, err
	}
	policy, ok := amdp.policyForContainer(containerName)
	if !ok {
		amdp.hostOps.Close(hostFD)
		ctx.Infof("amdproxy: container %q may not use AMD GPUs", containerName)
		return nil, linuxerr.EACCES
	}
	// The device gofer only exposes the container's own render nodes; check
	// again in depth.
	gpu, ok := policy.gpusByMinor[dev.minor]
	if !ok {
		amdp.hostOps.Close(hostFD)
		ctx.Infof("amdproxy: container %q may not use render minor %d", containerName, dev.minor)
		return nil, linuxerr.ENODEV
	}
	fd := &drmRenderFD{
		id:              amdp.nextRenderID.Add(1),
		gpu:             gpu,
		amdp:            amdp,
		minor:           dev.minor,
		hostFD:          hostFD,
		containerName:   containerName,
		caps:            policy.caps,
		gemHandles:      make(map[uint32]*drmGEMObj),
		detachedHandles: make(map[uint32]*drmGEMObj),
		ctxs:            make(map[uint32]struct{}),
		boLists:         make(map[uint32]*drmBOList),
		syncobjs:        make(map[uint32]struct{}),
		userqs:          make(map[uint32]struct{}),
		mmapTokens:      make(map[uint64]*drmMMapToken),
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
	// Buffer objects mapped through a render node have different CPU
	// caching modes, but a memmap.File has a single memory type. All of
	// them share fd.memmapFile (and thus its host FD, page references and
	// sentry mappings); Translate selects the view whose memory type matches
	// the buffer object being mapped.
	fd.memmapFile.SetFD(int(hostFD))
	fd.memmapFile.SetMemType(hostarch.MemoryTypeUncached)
	fd.memmapWB = renderMemmapFile{MmapPreciseFile: &fd.memmapFile, memType: hostarch.MemoryTypeWriteBack}
	fd.memmapWC = renderMemmapFile{MmapPreciseFile: &fd.memmapFile, memType: hostarch.MemoryTypeWriteCombine}
	fd.memmapUC = renderMemmapFile{MmapPreciseFile: &fd.memmapFile, memType: hostarch.MemoryTypeUncached}
	return &fd.vfsfd, nil
}

// renderMemmapFile is a view of a render node FD's fsutil.MmapPreciseFile
// with a specific memory type.
type renderMemmapFile struct {
	*fsutil.MmapPreciseFile
	memType hostarch.MemoryType
}

var _ memmap.File = (*renderMemmapFile)(nil)

// MemoryType implements memmap.File.MemoryType.
func (f *renderMemmapFile) MemoryType() hostarch.MemoryType {
	return f.memType
}

// drmGEMObj is a GEM handle owned by a drmRenderFD.
//
// Mutable fields are protected by drmRenderFD.mu. handle only changes (by
// DRM_IOCTL_GEM_CHANGE_HANDLE) while the object is in drmRenderFD.gemHandles
// and not in flight, so it may be read without the lock once the object is
// detached or closing.
type drmGEMObj struct {
	handle uint32
	// size is the size of the buffer object in bytes.
	size uint64
	// domains and flags are the buffer object's (preferred) placement
	// domains (AMDGPU_GEM_DOMAIN_*) and creation flags
	// (AMDGPU_GEM_CREATE_*), or AMDGPU_GEM_USERPTR_* flags if userptr.
	domains uint64
	flags   uint64
	// memType is the CPU caching mode with which the host maps the buffer
	// object.
	memType hostarch.MemoryType
	// userptr is true if the object was created by
	// DRM_IOCTL_AMDGPU_GEM_USERPTR, in which case mirror holds the guest pages
	// backing it.
	userptr     bool
	mirror      *MirroredPages
	pinnedBytes uint64
	// closing is true while a userptr object is waited for to become idle
	// without holding drmRenderFD.mu, before its host handle is closed (by
	// DRM_IOCTL_GEM_CLOSE or drmRenderFD.reapDetachedHandles).
	closing bool
	// waitDeferred makes subsequent detached reaps poll after an inconclusive wait.
	waitDeferred bool
	// listRefs is the number of BO lists (AMDGPU_BO_LIST) that contain the
	// object. The host's BO lists hold references to their buffer objects,
	// which survive the closing of the object's handle and may be used by
	// later submissions.
	listRefs int
	// inFlight is the number of host ioctls (DRM_IOCTL_AMDGPU_GEM_VA and
	// DRM_IOCTL_AMDGPU_CS) in progress that reference the object, and which
	// run without holding drmRenderFD.mu. Such ioctls pass numeric handles,
	// which the host resolves at an unknown time during the call; so while
	// inFlight > 0, the object's handle is stable: it can not be renamed
	// (DRM_IOCTL_GEM_CHANGE_HANDLE fails with EBUSY), and closing it only
	// detaches it from the guest (see drmRenderFD.detachedHandles), keeping
	// the host handle open so that the host can not reuse its number for
	// another object until the ioctls complete.
	inFlight int
	// mmapAuthorized is true if DRM_IOCTL_AMDGPU_GEM_MMAP succeeded for the
	// object. aliased is true if the object is shared through a dma-buf:
	// DRM_IOCTL_PRIME_HANDLE_TO_FD exported it, or the handle was created
	// (or returned) by DRM_IOCTL_PRIME_FD_TO_HANDLE. In either case, guest
	// mappings (through a render node or the dma-buf, possibly of another
	// file) may exist with the object's memType, which may then not change.
	mmapAuthorized bool
	aliased        bool
}

// drmBOList is an amdgpu BO list (AMDGPU_BO_LIST) owned by a drmRenderFD.
//
// Fields are protected by drmRenderFD.mu.
type drmBOList struct {
	// objs are the list's distinct members. They may include objects whose
	// handles were closed, since the host list keeps them alive.
	objs []*drmGEMObj
	// inFlight is the number of DRM_IOCTL_AMDGPU_CS calls in progress
	// (without drmRenderFD.mu) that use the list. The host resolves the list
	// handle at an unknown time during the call, so while inFlight > 0 the
	// list can be neither updated nor destroyed (EBUSY): the generation
	// whose members were counted in drmGEMObj.inFlight is the one the host
	// uses.
	inFlight int
}

// hasCaps returns true if any capability in caps is enabled for fd.
func (fd *drmRenderFD) hasCaps(caps amdconf.DriverCaps) bool {
	return fd.caps&caps != 0
}

// lifetimeRefsLocked returns true if a userptr object may still be accessed
// by the GPU through references other than its handle: BO lists, ioctls in
// progress, or user queues (which can access every buffer object mapped in
// the GPUVM without the host's knowledge).
//
// Regular objects only need their handle to be kept while ioctls in progress
// reference it (obj.inFlight > 0).
//
// +checklocks:fd.mu
func (fd *drmRenderFD) lifetimeRefsLocked(obj *drmGEMObj) bool {
	return obj.listRefs > 0 || obj.inFlight > 0 || len(fd.userqs) != 0
}

// hasUserptrLocked reports whether a guest-visible or detached GEM is a userptr.
// +checklocks:fd.mu
func (fd *drmRenderFD) hasUserptrLocked() bool {
	for _, handles := range [...]map[uint32]*drmGEMObj{fd.gemHandles, fd.detachedHandles} {
		for _, obj := range handles {
			if obj.userptr {
				return true
			}
		}
	}
	return false
}

// drmMMapToken authorizes guest mmap(2) of [offset, offset+size) on the
// drmRenderFD that returned offset from DRM_IOCTL_AMDGPU_GEM_MMAP.
type drmMMapToken struct {
	offset  uint64
	size    uint64
	memType hostarch.MemoryType
	// handle is the GEM handle of the mapped buffer object.
	handle uint32
}

// contains returns true if t covers [offset, offset+length).
func (t *drmMMapToken) contains(offset, length uint64) bool {
	end := offset + length
	if end < offset {
		return false
	}
	return offset >= t.offset && end <= t.offset+t.size
}

// drmGEMMemType returns the CPU caching mode with which amdgpu maps a buffer
// object with the given domains and creation flags (see Linux's
// amdgpu_ttm_tt_create() and amdgpu_ttm_io_mem_reserve()).
func drmGEMMemType(domains, flags uint64) hostarch.MemoryType {
	switch {
	case domains&(amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL|amdgpu.AMDGPU_GEM_DOMAIN_MMIO_REMAP) != 0,
		flags&amdgpu.AMDGPU_GEM_CREATE_UNCACHED != 0:
		return hostarch.MemoryTypeUncached
	case domains&amdgpu.AMDGPU_GEM_DOMAIN_VRAM != 0,
		flags&amdgpu.AMDGPU_GEM_CREATE_CPU_GTT_USWC != 0:
		return hostarch.MemoryTypeWriteCombine
	default:
		return hostarch.MemoryTypeWriteBack
	}
}

// drmRenderFD implements vfs.FileDescriptionImpl for /dev/dri/renderD*.
//
// Every host DRM object (GEM handle, context, BO list, syncobj and user
// queue) is tracked in per-FD ownership tables, so that a guest can only name
// objects that it created (or imported) through the same FD, as on Linux
// where these are per-drm_file IDs. Release destroys all of them.
//
// drmRenderFD is not savable.
type drmRenderFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD
	memmap.MappableNoTrackMappings
	memmap.MappableNoHugepages

	// id uniquely identifies the render node file among those of amdp (it
	// is shared by dup(2)s, which share the file description). It is never
	// 0. Immutable.
	id uint64
	// gpu is the GPU of the render node. Immutable.
	gpu           amdconf.GPUInfo
	amdp          *amdproxy
	minor         uint32
	hostFD        int32
	containerName string
	queue         waiter.Queue
	// caps are the driver capabilities available to the FD, from the policy
	// of the container on whose behalf it was opened. Immutable.
	caps amdconf.DriverCaps

	// memmapFile owns hostFD once the FD has been initialized. memmapWB,
	// memmapWC and memmapUC are views of it with each memory type.
	memmapFile fsutil.MmapPreciseFile
	memmapWB   renderMemmapFile
	memmapWC   renderMemmapFile
	memmapUC   renderMemmapFile

	// mu protects the ownership tables below. It is held across host ioctls
	// that create or destroy the objects they track, so that host IDs that
	// are reused immediately after destruction can not be confused. It is
	// never held across host ioctls that may block indefinitely (e.g. on
	// fences, which may need another ioctl on the same FD to be signaled),
	// nor while copying to or from guest memory (which may fault, and take
	// arbitrarily long).
	//
	// Lock order: mu, then mmapMu.
	mu sync.Mutex
	// +checklocks:mu
	released bool
	// kfdVMAcquiring counts host VM acquisitions in flight.
	// +checklocks:mu
	kfdVMAcquiring int
	// kfdVMAcquired records a successful acquisition for the lifetime of fd.
	// KFD queues can access that VM without DRM fences, so GEM_WAIT_IDLE
	// cannot establish that its userptr buffers are safe to unpin.
	// +checklocks:mu
	kfdVMAcquired bool
	// gemHandles maps GEM handles to their state.
	//
	// +checklocks:mu
	gemHandles map[uint32]*drmGEMObj
	// detachedHandles maps the handles of objects that the guest closed
	// with DRM_IOCTL_GEM_CLOSE while they were still referenced, to their
	// state: any object referenced by an ioctl in progress (inFlight > 0),
	// and userptr objects that the GPU could still access (see
	// lifetimeRefsLocked). Their host handles remain open, so that the host
	// can not reuse the handle numbers while ioctls in progress may still
	// resolve them, and amdproxy can still wait for userptr objects to
	// become idle, until reapDetachedHandles closes them. The guest can no
	// longer name them (and DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES hides them).
	//
	// +checklocks:mu
	detachedHandles map[uint32]*drmGEMObj
	// ctxs is the set of amdgpu context IDs.
	//
	// +checklocks:mu
	ctxs map[uint32]struct{}
	// boLists maps amdgpu BO list handles to their state.
	//
	// +checklocks:mu
	boLists map[uint32]*drmBOList
	// syncobjs is the set of DRM syncobj handles.
	//
	// +checklocks:mu
	syncobjs map[uint32]struct{}
	// userqs is the set of amdgpu user queue IDs.
	//
	// +checklocks:mu
	userqs map[uint32]struct{}
	// mmapMu protects mmapTokens. It is acquired by Translate, which may be
	// called while the faulting task holds memory manager locks (e.g. while
	// an ioctl handler holding mu copies to a guest buffer that is itself a
	// mapping of this FD), so it is never held while acquiring mu or
	// accessing guest memory.
	mmapMu sync.Mutex
	// mmapTokens maps mmap offsets returned by DRM_IOCTL_AMDGPU_GEM_MMAP to
	// the buffer objects they map.
	//
	// +checklocks:mmapMu
	mmapTokens map[uint64]*drmMMapToken
}

// hostIoctl invokes ioctl cmd on the host render node with a sentry copy of
// args (see hostIoctlArgs).
func (fd *drmRenderFD) hostIoctl(cmd uint32, args marshal.Marshallable) (uintptr, unix.Errno) {
	return hostIoctlArgs(fd.amdp.hostOps, fd.hostFD, cmd, args)
}

// hostWaitIdle invokes DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE on handle with
// absolute CLOCK_MONOTONIC timeout timeout, returning the host's status (0
// if idle).
func (fd *drmRenderFD) hostWaitIdle(handle uint32, timeout uint64) (uint32, unix.Errno) {
	var args amdgpu.UnionDRMAmdgpuGemWaitIdle
	in := args.In()
	in.Handle = handle
	in.Timeout = timeout
	_, errno := fd.hostIoctl(amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, &args)
	return args.Out().Status, errno
}

// drmUserptrWaitBudget bounds idle waits for GEM close, detached handle
// reaping, and FD release. Reaping and release share one deadline across
// handles. Busy or failed waits keep the mirror pinned to avoid GPU access
// to freed memory.
const drmUserptrWaitBudget = 5 * time.Second

const (
	maxUserptrWaitSlices = int(drmUserptrWaitBudget/time.Duration(waitSliceNS)) + 2
	maxUserptrWaitEINTRs = 1024
)

type userptrWaitOutcome uint8

const (
	userptrWaitIdle userptrWaitOutcome = iota
	userptrWaitInconclusive
	userptrWaitError
)

func classifyUserptrWait(status uint32, errno unix.Errno) userptrWaitOutcome {
	switch {
	case errno == 0 && status == 0:
		return userptrWaitIdle
	case errno == 0 || errno == unix.EINTR:
		return userptrWaitInconclusive
	default:
		return userptrWaitError
	}
}

func monotonicNowUint64(ops HostOps) uint64 {
	now := ops.MonotonicNowNS()
	if now < 0 {
		return 0
	}
	return uint64(now)
}

func clampMonotonicDeadline(now int64, budget time.Duration) uint64 {
	if now < 0 {
		now = 0
	}
	b := int64(budget)
	if b <= 0 {
		return uint64(now)
	}
	// amdgpu_gem_timeout() treats any negative int64 timeout as
	// AMDGPU_TIMEOUT_INFINITE (MAX_SCHEDULE_TIMEOUT), so clamp to MaxInt64.
	if now > math.MaxInt64-b {
		return math.MaxInt64
	}
	return uint64(now + b)
}

func (fd *drmRenderFD) waitUserptrIdleUntil(handle uint32, deadline uint64) (uint32, unix.Errno) {
	eintrs := 0
	for {
		now := monotonicNowUint64(fd.amdp.hostOps)
		timeout := uint64(0)
		if now < deadline {
			timeout = deadline
		}
		status, errno := fd.hostWaitIdle(handle, timeout)
		if errno == unix.EINTR {
			eintrs++
			if eintrs < maxUserptrWaitEINTRs && timeout != 0 && monotonicNowUint64(fd.amdp.hostOps) < deadline {
				continue
			}
		}
		return status, errno
	}
}

func (fd *drmRenderFD) waitUserptrIdleInterruptible(handle uint32, deadline uint64, env taskEnv) (uint32, unix.Errno) {
	slice := uint64(waitSliceNS)
	slices, eintrs := 0, 0
	for {
		if env != nil && env.Interrupted() {
			return 1, unix.EINTR
		}
		now := monotonicNowUint64(fd.amdp.hostOps)
		if now >= deadline {
			return fd.hostWaitIdle(handle, 0)
		}
		target, final := deadline, deadline-now <= slice
		if !final {
			target = now + slice
		}
		status, errno := fd.hostWaitIdle(handle, target)
		if errno == unix.EINTR {
			eintrs++
			if eintrs >= maxUserptrWaitEINTRs {
				return 1, unix.EINTR
			}
			continue
		}
		if errno != 0 || status == 0 || final {
			return status, errno
		}
		slices++
		if slices >= maxUserptrWaitSlices {
			return status, 0
		}
	}
}

// hostGEMCloseLocked closes GEM handle handle on the host.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) hostGEMCloseLocked(handle uint32) unix.Errno {
	args := amdgpu.DRMGEMClose{Handle: handle}
	_, errno := fd.hostIoctl(amdgpu.DRM_IOCTL_GEM_CLOSE, &args)
	return errno
}

// removeMMapTokens revokes the mmap authorizations of GEM handle handle.
// Existing mappings can no longer be faulted in.
func (fd *drmRenderFD) removeMMapTokens(handle uint32) {
	fd.mmapMu.Lock()
	defer fd.mmapMu.Unlock()
	for off, tok := range fd.mmapTokens {
		if tok.handle == handle {
			delete(fd.mmapTokens, off)
		}
	}
}

// updateMMapTokens applies update to the mmap authorizations of GEM handle
// handle.
func (fd *drmRenderFD) updateMMapTokens(handle uint32, update func(tok *drmMMapToken)) {
	fd.mmapMu.Lock()
	defer fd.mmapMu.Unlock()
	for _, tok := range fd.mmapTokens {
		if tok.handle == handle {
			update(tok)
		}
	}
}

// addMMapToken authorizes guest mmap(2) of tok's range.
func (fd *drmRenderFD) addMMapToken(tok *drmMMapToken) {
	fd.mmapMu.Lock()
	defer fd.mmapMu.Unlock()
	fd.mmapTokens[tok.offset] = tok
}

func (fd *drmRenderFD) detachedObj(handle uint32) (*drmGEMObj, bool) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	obj, ok := fd.detachedHandles[handle]
	return obj, ok
}

// reapDetachedHandles closes the host handles of detached objects (see
// drmRenderFD.detachedHandles) that are no longer referenced by ioctls in
// progress. Regular objects are closed immediately. Userptr objects are only
// closed once the GPU can no longer access them through anything but their
// handles; they are waited for to become idle first, and their guest pages
// are then released. It must be called whenever such a reference may have
// been dropped. env supplies interrupt checks for bounded waits. If pollOnly
// is true, all userptr idle checks are nonblocking. An inconclusive check sets
// waitDeferred so subsequent reaps poll that object even when pollOnly is false.
//
// Preconditions: fd.mu is unlocked.
func (fd *drmRenderFD) reapDetachedHandles(ctx context.Context, env taskEnv, pollOnly bool) {
	type reapItem struct {
		obj      *drmGEMObj
		pollOnly bool
		outcome  userptrWaitOutcome
		status   uint32
		errno    unix.Errno
	}
	fd.mu.Lock()
	if fd.released {
		fd.mu.Unlock()
		return
	}
	var items []reapItem
	for _, handle := range sortedKeys(fd.detachedHandles) {
		obj := fd.detachedHandles[handle]
		if obj.closing || obj.inFlight > 0 {
			continue
		}
		if !obj.userptr {
			// The host handle was only kept so that the host could not
			// reuse its number while ioctls in progress might resolve it.
			if errno := fd.hostGEMCloseLocked(handle); errno != 0 {
				log.Warningf("amdproxy: closing detached GEM handle %d: %v", handle, errno)
				continue
			}
			delete(fd.detachedHandles, handle)
			continue
		}
		if !fd.lifetimeRefsLocked(obj) {
			// Concurrent reaps skip obj, which remains in detachedHandles
			// (so that Release still finds it) until its handle is closed.
			obj.closing = true
			items = append(items, reapItem{obj: obj, pollOnly: pollOnly || obj.waitDeferred})
		}
	}
	fd.mu.Unlock()
	// User queues may acquire access while the wait runs without fd.mu.
	var hasWaitDeadline bool
	var waitDeadline uint64
	for i := range items {
		item := &items[i]
		if item.pollOnly {
			item.status, item.errno = fd.hostWaitIdle(item.obj.handle, 0)
		} else {
			if !hasWaitDeadline {
				waitDeadline = clampMonotonicDeadline(fd.amdp.hostOps.MonotonicNowNS(), drmUserptrWaitBudget)
				hasWaitDeadline = true
			}
			item.status, item.errno = fd.waitUserptrIdleInterruptible(item.obj.handle, waitDeadline, env)
		}
		item.outcome = classifyUserptrWait(item.status, item.errno)
	}

	var releases []mirrorAccounting
	var quarantined []mirrorAccounting
	fd.mu.Lock()
	if fd.released {
		// Release owns teardown (of everything in detachedHandles).
		fd.mu.Unlock()
		return
	}
	for _, item := range items {
		obj := item.obj
		if item.outcome == userptrWaitInconclusive {
			obj.waitDeferred = true
		}
		if fd.lifetimeRefsLocked(obj) || item.outcome == userptrWaitInconclusive {
			// Keep the handle and pages for a later reap.
			obj.closing = false
			continue
		}
		if errno := fd.hostGEMCloseLocked(obj.handle); errno != 0 {
			log.Warningf("amdproxy: closing detached userptr GEM handle %d: %v", obj.handle, errno)
			obj.closing = false
			continue
		}
		delete(fd.detachedHandles, obj.handle)
		if item.outcome == userptrWaitError {
			log.Warningf("amdproxy: detached userptr GEM handle %d closed without becoming idle (wait %v, status %d); quarantining %d pinned bytes", obj.handle, item.errno, item.status, obj.pinnedBytes)
			if obj.mirror != nil {
				quarantined = append(quarantined, mirrorAccounting{obj.mirror, obj.pinnedBytes})
			}
		} else {
			releases = append(releases, mirrorAccounting{obj.mirror, obj.pinnedBytes})
		}
	}
	fd.mu.Unlock()
	for _, q := range quarantined {
		fd.amdp.quarantineMirror(q.mirror, q.pinnedBytes)
	}
	for _, r := range releases {
		if r.mirror != nil {
			r.mirror.Release(ctx)
		}
		fd.amdp.releaseUserptrBytes(r.pinnedBytes)
	}
}

// Release implements vfs.FileDescriptionImpl.Release.
//
// Linux destroys all DRM objects of a drm_file when it is closed. The host
// file is only closed once all guest mappings of it are gone (and it may be
// kept alive by the host KFD after AMDKFD_IOC_ACQUIRE_VM), so Release
// explicitly destroys everything created through fd, in an order that
// guarantees that the GPU stops accessing memory before the memory is
// released:
//
//  1. Free user queues, which execute without kernel involvement.
//  2. Destroy BO lists and contexts, which reference buffer objects and
//     whose destruction waits for their submissions' entities.
//  3. Revoke mmap authorizations.
//  4. Close all GEM handles, both guest-visible and detached (see
//     detachedHandles), waiting for userptr objects to become idle within
//     the shared FD-close deadline.
//  5. Destroy syncobjs.
//  6. Unpin and unmap guest pages backing closed userptr objects that are
//     known to be idle.
//  7. Close the host FD (once no guest mappings of it remain).
func (fd *drmRenderFD) Release(ctx context.Context) {
	fd.amdp.hostOps.NotifierRemove(fd.hostFD)
	fd.queue.Notify(waiter.EventHUp)

	var releases []mirrorAccounting
	var quarantined []mirrorAccounting
	fd.mu.Lock()
	fd.released = true
	userqs, boLists, ctxs := fd.userqs, fd.boLists, fd.ctxs
	gems, detached, syncobjs := fd.gemHandles, fd.detachedHandles, fd.syncobjs
	fd.userqs, fd.boLists, fd.ctxs = make(map[uint32]struct{}), make(map[uint32]*drmBOList), make(map[uint32]struct{})
	fd.gemHandles, fd.detachedHandles, fd.syncobjs = make(map[uint32]*drmGEMObj), make(map[uint32]*drmGEMObj), make(map[uint32]struct{})

	// User queues access memory without the host's knowledge (the idle
	// waits below do not cover them), so if any can not be freed, no guest
	// pages may be released.
	userqsStopped := true
	for _, queueID := range sortedKeys(userqs) {
		var args amdgpu.UnionDRMAmdgpuUserq
		args.In().Op = amdgpu.AMDGPU_USERQ_OP_FREE
		args.In().QueueID = queueID
		if _, errno := fd.hostIoctl(amdgpu.DRM_IOCTL_AMDGPU_USERQ, &args); errno != 0 {
			log.Warningf("amdproxy: release: freeing user queue %d: %v", queueID, errno)
			userqsStopped = false
		}
	}
	for _, list := range sortedKeys(boLists) {
		var args amdgpu.UnionDRMAmdgpuBoList
		args.In().Operation = amdgpu.AMDGPU_BO_LIST_OP_DESTROY
		args.In().ListHandle = list
		if _, errno := fd.hostIoctl(amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, &args); errno != 0 {
			log.Warningf("amdproxy: release: destroying BO list %d: %v", list, errno)
		}
	}
	for _, ctxID := range sortedKeys(ctxs) {
		var args amdgpu.UnionDRMAmdgpuCtx
		args.In().Op = amdgpu.AMDGPU_CTX_OP_FREE_CTX
		args.In().CtxID = ctxID
		if _, errno := fd.hostIoctl(amdgpu.DRM_IOCTL_AMDGPU_CTX, &args); errno != 0 {
			log.Warningf("amdproxy: release: freeing context %d: %v", ctxID, errno)
		}
	}
	fd.mmapMu.Lock()
	fd.mmapTokens = make(map[uint64]*drmMMapToken)
	fd.mmapMu.Unlock()
	// Detached handles are still open on the host, so they are distinct
	// from guest-visible handles. (No ioctl can be in progress: each holds
	// a reference on the file.)
	for handle, obj := range detached {
		gems[handle] = obj
	}
	var hasWaitDeadline bool
	var waitDeadline uint64
	for _, handle := range sortedKeys(gems) {
		obj := gems[handle]
		if !obj.userptr {
			if errno := fd.hostGEMCloseLocked(handle); errno != 0 {
				log.Warningf("amdproxy: release: closing GEM handle %d: %v", handle, errno)
			}
			continue
		}
		if !userqsStopped {
			// User queues could not be stopped, so no userptr mirror can be
			// released safely; skip waiting and close the host handle directly.
			if closeErrno := fd.hostGEMCloseLocked(handle); closeErrno != 0 {
				log.Warningf("amdproxy: release: closing userptr GEM handle %d: %v", handle, closeErrno)
			}
			if obj.mirror != nil {
				quarantined = append(quarantined, mirrorAccounting{obj.mirror, obj.pinnedBytes})
			}
			continue
		}
		if !hasWaitDeadline {
			waitDeadline = clampMonotonicDeadline(fd.amdp.hostOps.MonotonicNowNS(), drmUserptrWaitBudget)
			hasWaitDeadline = true
		}
		// The GPU may still access the guest pages backing a userptr
		// object; wait for it to become idle within the shared FD-close
		// budget before closing it.
		status, waitErrno := fd.waitUserptrIdleUntil(handle, waitDeadline)
		closeErrno := fd.hostGEMCloseLocked(handle)
		if waitErrno != 0 || status != 0 || closeErrno != 0 {
			if obj.mirror != nil {
				quarantined = append(quarantined, mirrorAccounting{obj.mirror, obj.pinnedBytes})
			}
			log.Warningf("amdproxy: release: closing userptr GEM handle %d: wait %v (status %d), close %v; quarantining %d pinned bytes", handle, waitErrno, status, closeErrno, obj.pinnedBytes)
			continue
		}
		releases = append(releases, mirrorAccounting{obj.mirror, obj.pinnedBytes})
	}
	for _, handle := range sortedKeys(syncobjs) {
		args := amdgpu.DRMSyncobjDestroy{Handle: handle}
		if _, errno := fd.hostIoctl(amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, &args); errno != 0 {
			log.Warningf("amdproxy: release: destroying syncobj %d: %v", handle, errno)
		}
	}
	fd.mu.Unlock()

	for _, q := range quarantined {
		fd.amdp.quarantineMirror(q.mirror, q.pinnedBytes)
	}
	// Only now that the host no longer references them may the guest pages
	// be released.
	for _, r := range releases {
		if r.mirror != nil {
			r.mirror.Release(ctx)
		}
		fd.amdp.releaseUserptrBytes(r.pinnedBytes)
	}

	fd.memmapFile.MappableRelease()
}

// EventRegister implements waiter.Waitable.EventRegister.
func (fd *drmRenderFD) EventRegister(e *waiter.Entry) error {
	fd.queue.EventRegister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		fd.queue.EventUnregister(e)
		return err
	}
	return nil
}

// EventUnregister implements waiter.Waitable.EventUnregister.
func (fd *drmRenderFD) EventUnregister(e *waiter.Entry) {
	fd.queue.EventUnregister(e)
	if err := fd.amdp.hostOps.NotifierUpdate(fd.hostFD); err != nil {
		panic(fmt.Sprint("UpdateFD:", err))
	}
}

// Readiness implements waiter.Waitable.Readiness.
func (fd *drmRenderFD) Readiness(mask waiter.EventMask) waiter.EventMask {
	return fd.amdp.hostOps.NonBlockingPoll(fd.hostFD, mask)
}

// Epollable implements vfs.FileDescriptionImpl.Epollable.
func (fd *drmRenderFD) Epollable() bool {
	// Linux's drm_poll() supports DRM event delivery.
	return true
}
