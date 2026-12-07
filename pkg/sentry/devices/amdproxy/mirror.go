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
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/cleanup"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sync"
)

// maxMirrorLen caps a single guest page mirror, bounding the memory that a
// malicious guest can force the sentry to pin with one ioctl.
const maxMirrorLen = 64 << 30

// mirrorOps abstracts the operations used to mirror guest pages into the
// sentry's address space, so that tests can observe and fault-inject them.
// The production implementation is taskMirrorOps.
type mirrorOps interface {
	// pin pins the guest pages backing ar (see mm.MemoryManager.Pin).
	pin(ar hostarch.AddrRange, at hostarch.AccessType) ([]mm.PinnedRange, error)
	// unpin releases pinned ranges returned by pin (see mm.Unpin).
	unpin(prs []mm.PinnedRange)
	// mapInternal returns sentry mappings of pr.
	mapInternal(pr mm.PinnedRange, at hostarch.AccessType) (safemem.BlockSeq, error)
	// reserve reserves length bytes of PROT_NONE sentry address space.
	reserve(length uintptr) (uintptr, unix.Errno)
	// remapFixed duplicates the shared mapping [src, src+length) at dst.
	remapFixed(src, length, dst uintptr) unix.Errno
	// unmap unmaps [addr, addr+length) from the sentry.
	unmap(addr, length uintptr) unix.Errno
	// populateWrite prefaults [addr, addr+length) for writing.
	populateWrite(addr, length uintptr) unix.Errno
	// probePopulateWrite applies MADV_POPULATE_WRITE to a fresh private
	// anonymous read/write mapping, on which it can only fail with EINVAL if
	// the host kernel does not support it.
	probePopulateWrite() populateProbeResult
}

// populateProbeResult is the outcome of mirrorOps.probePopulateWrite.
type populateProbeResult int

const (
	// populateProbeSupported means that MADV_POPULATE_WRITE succeeded on
	// the probe mapping.
	populateProbeSupported populateProbeResult = iota
	// populateProbeUnsupported means that the probe mapping was created, and
	// MADV_POPULATE_WRITE on it failed with EINVAL: the host kernel does not
	// support the advice.
	populateProbeUnsupported
	// populateProbeInconclusive means that the probe could not establish
	// whether the advice is supported, e.g. because creating the probe
	// mapping failed (with any error, including EINVAL), or the advice failed
	// with an error other than EINVAL (e.g. transient ENOMEM).
	populateProbeInconclusive
)

// classifyPopulateProbe returns the result of a probe whose mmap(2) of the
// probe mapping returned mmapErrno and, if that succeeded, whose
// MADV_POPULATE_WRITE of it returned madvErrno.
func classifyPopulateProbe(mmapErrno, madvErrno unix.Errno) populateProbeResult {
	switch {
	case mmapErrno != 0:
		// The probe never reached madvise(2); this is not evidence that the
		// advice is unsupported.
		return populateProbeInconclusive
	case madvErrno == 0:
		return populateProbeSupported
	case madvErrno == unix.EINVAL:
		return populateProbeUnsupported
	default:
		return populateProbeInconclusive
	}
}

// MirroredPages tracks guest pages that are pinned and mapped into the
// sentry's address space so that the host kernel can access them (e.g. as a
// KFD USERPTR buffer object). The pages remain pinned, and the sentry mapping
// remains valid, until Release is called.
type MirroredPages struct {
	ops mirrorOps

	mu sync.Mutex
	// prs are the pinned guest pages.
	//
	// +checklocks:mu
	prs []mm.PinnedRange
	// If m != 0, it is a sentry mapping of length len that we own and must
	// unmap on release.
	//
	// +checklocks:mu
	m uintptr
	// +checklocks:mu
	len uintptr
	// +checklocks:mu
	released bool
}

// Release unmaps the sentry mapping (if owned) and unpins the guest pages.
// Release is idempotent and safe to call concurrently.
//
// Preconditions: The host kernel no longer accesses the mirrored pages, e.g.
// the host buffer object created from them has been freed.
func (mp *MirroredPages) Release(ctx context.Context) {
	mp.mu.Lock()
	defer mp.mu.Unlock()
	if mp.released {
		return
	}
	mp.released = true
	if mp.m != 0 {
		if errno := mp.ops.unmap(mp.m, mp.len); errno != 0 {
			log.Warningf("amdproxy: munmap %#x-%#x: %v", mp.m, mp.m+mp.len, errno)
		}
		mp.m = 0
		mp.len = 0
	}
	mp.ops.unpin(mp.prs)
	mp.prs = nil
}

// Released returns true if Release has been called.
func (mp *MirroredPages) Released() bool {
	mp.mu.Lock()
	defer mp.mu.Unlock()
	return mp.released
}

// madvPopulateWriteDisabled is set once the host kernel is known not to
// support MADV_POPULATE_WRITE (Linux < 5.14), after which it is not retried.
// Failures that are specific to one mirror (e.g. transient ENOMEM, or EINVAL
// for a mapping that does not support it) never set it.
var madvPopulateWriteDisabled atomicbitops.Bool

// MirrorGuestPages pins the guest pages backing [guestAddr,
// guestAddr+length) in t's address space and maps them contiguously into the
// sentry's address space. It returns the mirror and the sentry address
// corresponding to guestAddr. If writable is true, the pages are pinned and
// mapped for writing; otherwise they are pinned and mapped read-only.
func MirrorGuestPages(t *kernel.Task, guestAddr uint64, length uint64, writable bool) (*MirroredPages, uintptr, error) {
	return mirrorGuestPages(taskMirrorOps{t}, guestAddr, length, writable)
}

func mirrorAlignedRange(guestAddr, length uint64) (hostarch.AddrRange, error) {
	if length == 0 || length > maxMirrorLen {
		return hostarch.AddrRange{}, linuxerr.EINVAL
	}
	end := guestAddr + length
	if end < guestAddr {
		return hostarch.AddrRange{}, linuxerr.EINVAL
	}
	alignedStart := hostarch.Addr(guestAddr).RoundDown()
	alignedEnd, ok := hostarch.Addr(end).RoundUp()
	if !ok || uint64(alignedEnd) <= guestAddr {
		return hostarch.AddrRange{}, linuxerr.EINVAL
	}
	alignedLen := uint64(alignedEnd - alignedStart)
	appAR, ok := alignedStart.ToRange(alignedLen)
	if !ok {
		return hostarch.AddrRange{}, linuxerr.EINVAL
	}
	return appAR, nil
}

// mirrorGuestPages implements MirrorGuestPages using ops.
func mirrorGuestPages(ops mirrorOps, guestAddr uint64, length uint64, writable bool) (*MirroredPages, uintptr, error) {
	appAR, err := mirrorAlignedRange(guestAddr, length)
	if err != nil {
		return nil, 0, err
	}
	alignedLen := uint64(appAR.Length())

	at := hostarch.Read
	if writable {
		at = hostarch.ReadWrite
	}
	prs, pinErr := ops.pin(appAR, at)
	cu := cleanup.Make(func() { ops.unpin(prs) })
	defer cu.Clean()
	if pinErr != nil {
		// mm.MemoryManager.Pin returns EPERM if a guest VMA does not permit
		// the access (e.g. a read-only VMA pinned for writing), whereas
		// Linux's pin_user_pages() (and thus amdgpu and KFD USERPTR
		// registration) fails with EFAULT. Other errors (e.g. ENOMEM,
		// EINVAL) are preserved. Any partial pins are released by cu.
		if linuxerr.Equals(linuxerr.EPERM, pinErr) {
			pinErr = linuxerr.EFAULT
		}
		return nil, 0, pinErr
	}

	// Prefer a single existing internal mapping if the pinned range is backed
	// by one contiguous sentry mapping.
	var m uintptr
	mOwned := false
	if len(prs) == 1 {
		ims, err := ops.mapInternal(prs[0], at)
		if err != nil {
			return nil, 0, err
		}
		if ims.NumBlocks() == 1 {
			m = ims.Head().Addr()
		}
	}

	// Otherwise reserve a contiguous sentry range and remap each internal
	// mapping into it.
	if m == 0 {
		var errno unix.Errno
		m, errno = ops.reserve(uintptr(alignedLen))
		if errno != 0 {
			return nil, 0, errno
		}
		mOwned = true
		reserved := m
		cu.Add(func() {
			ops.unmap(reserved, uintptr(alignedLen))
		})
		sentryAddr := m
		for _, pr := range prs {
			ims, err := ops.mapInternal(pr, at)
			if err != nil {
				return nil, 0, err
			}
			for !ims.IsEmpty() {
				im := ims.Head()
				if sentryAddr+uintptr(im.Len()) > m+uintptr(alignedLen) {
					// MapInternal returned more than we pinned.
					return nil, 0, linuxerr.EFAULT
				}
				if errno := ops.remapFixed(im.Addr(), uintptr(im.Len()), sentryAddr); errno != 0 {
					return nil, 0, errno
				}
				sentryAddr += uintptr(im.Len())
				ims = ims.Tail()
			}
		}
		if sentryAddr != m+uintptr(alignedLen) {
			return nil, 0, linuxerr.EFAULT
		}
	}

	// Best-effort prefault to avoid mmap_lock contention when the host
	// driver first faults the pages.
	if writable && !madvPopulateWriteDisabled.Load() {
		populateWrite(ops, m, uintptr(alignedLen))
	}

	mp := &MirroredPages{ops: ops, prs: prs}
	if mOwned {
		mp.m = m
		mp.len = uintptr(alignedLen)
	}
	cu.Release()

	sentryVA := m + uintptr(guestAddr-uint64(appAR.Start))
	return mp, sentryVA, nil
}

// populateWrite prefaults [addr, addr+length) for writing with
// MADV_POPULATE_WRITE. That needs Linux 5.14, and older kernels reject the
// advice with EINVAL; since that failure is permanent, it is then no longer
// attempted. EINVAL is also returned for mappings that do not support it, so
// it only disables prefaulting if a probe of a known-suitable mapping fails
// in the same way (populateProbeUnsupported); an inconclusive probe (e.g. one
// whose own mmap(2) failed) never does. Other errors (e.g. ENOMEM, EFAULT,
// EAGAIN) only affect this mirror.
func populateWrite(ops mirrorOps, addr, length uintptr) {
	errno := ops.populateWrite(addr, length)
	if errno == 0 {
		return
	}
	if errno == unix.EINVAL {
		if ops.probePopulateWrite() == populateProbeUnsupported {
			if !madvPopulateWriteDisabled.Swap(true) {
				log.Infof("PERF: amdproxy: disabling MADV_POPULATE_WRITE prefault: %s", errno)
			}
			return
		}
	}
	log.Debugf("amdproxy: MADV_POPULATE_WRITE %#x-%#x: %s", addr, addr+length, errno)
}

// taskMirrorOps implements mirrorOps for a task's address space using real
// host system calls.
type taskMirrorOps struct {
	t *kernel.Task
}

// pin implements mirrorOps.pin.
func (o taskMirrorOps) pin(ar hostarch.AddrRange, at hostarch.AccessType) ([]mm.PinnedRange, error) {
	return o.t.MemoryManager().Pin(o.t, ar, at, false /* ignorePermissions */)
}

// unpin implements mirrorOps.unpin.
func (taskMirrorOps) unpin(prs []mm.PinnedRange) {
	mm.Unpin(prs)
}

// mapInternal implements mirrorOps.mapInternal.
func (taskMirrorOps) mapInternal(pr mm.PinnedRange, at hostarch.AccessType) (safemem.BlockSeq, error) {
	return pr.File.MapInternal(pr.FileRange(), at)
}

// reserve implements mirrorOps.reserve.
func (taskMirrorOps) reserve(length uintptr) (uintptr, unix.Errno) {
	return hostReserve(length)
}

// remapFixed implements mirrorOps.remapFixed.
func (taskMirrorOps) remapFixed(src, length, dst uintptr) unix.Errno {
	return hostRemapFixed(src, length, dst)
}

// unmap implements mirrorOps.unmap.
func (taskMirrorOps) unmap(addr, length uintptr) unix.Errno {
	return hostUnmap(addr, length)
}

// populateWrite implements mirrorOps.populateWrite.
func (taskMirrorOps) populateWrite(addr, length uintptr) unix.Errno {
	return hostPopulateWrite(addr, length)
}

// probePopulateWrite implements mirrorOps.probePopulateWrite.
func (taskMirrorOps) probePopulateWrite() populateProbeResult {
	return hostProbePopulateWrite()
}
