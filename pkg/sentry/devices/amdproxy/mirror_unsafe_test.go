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
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/mm"
)

// ptrAt reinterprets a sentry address received as an integer (e.g. an ioctl
// argument) as a pointer. It is only used by tests to play the role of the
// host kernel.
func ptrAt[T any](addr uintptr) *T {
	return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&addr)))
}

// sliceAt returns the n elements at sentry address addr.
func sliceAt[T any](addr uintptr, n int) []T {
	if n == 0 {
		return nil
	}
	return unsafe.Slice(ptrAt[T](addr), n)
}

// eventLog is an ordered, concurrency-safe log of mock driver and mirror
// operations, used to verify teardown ordering.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, fmt.Sprintf(format, args...))
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *eventLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = nil
}

// index returns the index of the first event with the given prefix, or -1.
func (l *eventLog) index(prefix string) int {
	for i, e := range l.snapshot() {
		if strings.HasPrefix(e, prefix) {
			return i
		}
	}
	return -1
}

func (l *eventLog) count(prefix string) int {
	n := 0
	for _, e := range l.snapshot() {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

// fakeFile is a memmap.File backed by a shared memfd mapping in the test
// process, standing in for the sentry's MemoryFile.
type fakeFile struct {
	data []byte
	// splitBlocks causes MapInternal to return one block per page.
	splitBlocks bool

	mu   sync.Mutex
	refs int
}

func (f *fakeFile) IncRef(fr memmap.FileRange, memCgID uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs++
}

func (f *fakeFile) DecRef(fr memmap.FileRange) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs--
}

func (f *fakeFile) MapInternal(fr memmap.FileRange, at hostarch.AccessType) (safemem.BlockSeq, error) {
	if fr.End > uint64(len(f.data)) || fr.Start > fr.End {
		return safemem.BlockSeq{}, linuxerr.EFAULT
	}
	if !f.splitBlocks {
		return safemem.BlockSeqOf(safemem.BlockFromSafeSlice(f.data[fr.Start:fr.End])), nil
	}
	var blocks []safemem.Block
	ps := uint64(hostarch.PageSize)
	for off := fr.Start; off < fr.End; off += ps {
		blocks = append(blocks, safemem.BlockFromSafeSlice(f.data[off:min(off+ps, fr.End)]))
	}
	return safemem.BlockSeqFromSlice(blocks), nil
}

func (f *fakeFile) MemoryType() hostarch.MemoryType { return hostarch.MemoryTypeWriteBack }

func (f *fakeFile) BufferReadAt(off uint64, dst []byte) (uint64, error) {
	return uint64(copy(dst, f.data[off:])), nil
}

func (f *fakeFile) BufferWriteAt(off uint64, src []byte) (uint64, error) {
	return uint64(copy(f.data[off:], src)), nil
}

func (f *fakeFile) DataFD(fr memmap.FileRange) (int, error) { return -1, linuxerr.ENODEV }

func (f *fakeFile) FD() int { return -1 }

// fakeGuestMemory models a guest address space region [base, base+len) whose
// pages are backed by a fakeFile. Guest page i is backed by file page
// perm[i], so that the backing is discontiguous unless perm is the identity.
type fakeGuestMemory struct {
	t    *testing.T
	base hostarch.Addr
	file *fakeFile
	perm []int
	// readOnly causes pins for writing to fail with EPERM, as
	// mm.MemoryManager.Pin does for a guest mapping without PROT_WRITE.
	readOnly bool
}

const fakeGuestBase = hostarch.Addr(0x7f0000000000)

func newFakeGuestMemory(t *testing.T, pages int) *fakeGuestMemory {
	t.Helper()
	memfd, err := unix.MemfdCreate("amdproxy-test-guest", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("memfd_create: %v", err)
	}
	defer unix.Close(memfd)
	size := pages * int(hostarch.PageSize)
	if err := unix.Ftruncate(memfd, int64(size)); err != nil {
		t.Fatalf("ftruncate: %v", err)
	}
	data, err := unix.Mmap(memfd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatalf("mmap: %v", err)
	}
	t.Cleanup(func() { unix.Munmap(data) })
	g := &fakeGuestMemory{
		t:    t,
		base: fakeGuestBase,
		file: &fakeFile{data: data},
		perm: make([]int, pages),
	}
	for i := range g.perm {
		g.perm[i] = i
	}
	return g
}

// guestBytes returns the bytes of guest page i.
func (g *fakeGuestMemory) page(i int) []byte {
	off := g.perm[i] * int(hostarch.PageSize)
	return g.file.data[off : off+int(hostarch.PageSize)]
}

// recordingMirrorOps implements mirrorOps for a fakeGuestMemory, delegating
// sentry address space operations to the real host and recording every
// call.
type recordingMirrorOps struct {
	g   *fakeGuestMemory
	log *eventLog

	// syscallAllowed, if not nil, reports whether the sentry's complete
	// seccomp program permits a host syscall; denied remaps fail t.
	t              *testing.T
	syscallAllowed syscallChecker

	// pinHook runs after a successful pin with mu unlocked.
	pinHook func()

	// Fault injection.
	failPinAfterPages int // if > 0, pin fails after pinning this many pages
	failRemapAt       int // if > 0, the failRemapAt'th remap fails
	// populateErrs, if not empty, are returned by successive populateWrite
	// calls instead of calling the host.
	populateErrs []unix.Errno
	// probeResult, if probeFake is set, is returned by probePopulateWrite
	// instead of probing the host.
	probeFake   bool
	probeResult populateProbeResult

	mu          sync.Mutex
	pinned      int // pages currently pinned
	pins        int
	unpins      int
	remaps      int
	reserves    int
	unmaps      int
	populates   int
	probes      int
	lastPinAt   hostarch.AccessType
	lastMapAt   hostarch.AccessType
	reservedLen map[uintptr]uintptr
}

func newRecordingMirrorOps(g *fakeGuestMemory, log *eventLog) *recordingMirrorOps {
	return &recordingMirrorOps{g: g, log: log, reservedLen: make(map[uintptr]uintptr)}
}

func (o *recordingMirrorOps) pin(ar hostarch.AddrRange, at hostarch.AccessType) ([]mm.PinnedRange, error) {
	o.mu.Lock()
	o.pins++
	o.lastPinAt = at
	o.log.add("mirror:pin:%#x-%#x", ar.Start, ar.End)
	g := o.g
	psAddr := hostarch.Addr(hostarch.PageSize)
	psU64 := uint64(hostarch.PageSize)
	end := g.base + hostarch.Addr(len(g.perm))*psAddr
	if ar.Start < g.base || ar.End > end {
		o.mu.Unlock()
		return nil, linuxerr.EFAULT
	}
	if at.Write && g.readOnly {
		o.mu.Unlock()
		return nil, linuxerr.EPERM
	}
	// One PinnedRange per maximal run of file-contiguous pages.
	var prs []mm.PinnedRange
	for addr := ar.Start; addr < ar.End; addr += psAddr {
		if o.failPinAfterPages > 0 && o.pinned >= o.failPinAfterPages {
			o.mu.Unlock()
			return prs, linuxerr.EFAULT
		}
		i := int((addr - g.base) / psAddr)
		off := uint64(g.perm[i]) * psU64
		if n := len(prs); n > 0 && prs[n-1].Source.End == addr && prs[n-1].Offset+uint64(prs[n-1].Source.Length()) == off {
			prs[n-1].Source.End += psAddr
		} else {
			prs = append(prs, mm.PinnedRange{
				Source: hostarch.AddrRange{Start: addr, End: addr + psAddr},
				File:   g.file,
				Offset: off,
			})
		}
		g.file.IncRef(memmap.FileRange{Start: off, End: off + psU64}, 0)
		o.pinned++
	}
	hook := o.pinHook
	o.mu.Unlock()
	if hook != nil {
		hook()
	}
	return prs, nil
}

func (o *recordingMirrorOps) unpin(prs []mm.PinnedRange) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.unpins++
	o.log.add("mirror:unpin:%d", len(prs))
	for _, pr := range prs {
		pages := int(uint64(pr.Source.Length()) / uint64(hostarch.PageSize))
		for i := 0; i < pages; i++ {
			o.g.file.DecRef(memmap.FileRange{})
		}
		o.pinned -= pages
	}
}

func (o *recordingMirrorOps) mapInternal(pr mm.PinnedRange, at hostarch.AccessType) (safemem.BlockSeq, error) {
	o.mu.Lock()
	o.lastMapAt = at
	o.mu.Unlock()
	return pr.File.MapInternal(pr.FileRange(), at)
}

func (o *recordingMirrorOps) reserve(length uintptr) (uintptr, unix.Errno) {
	m, errno := hostReserve(length)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reserves++
	if errno == 0 {
		o.reservedLen[m] = length
	}
	o.log.add("mirror:reserve")
	return m, errno
}

func (o *recordingMirrorOps) remapFixed(src, length, dst uintptr) unix.Errno {
	o.mu.Lock()
	o.remaps++
	fail := o.failRemapAt > 0 && o.remaps == o.failRemapAt
	o.mu.Unlock()
	if fail {
		return unix.ENOMEM
	}
	// Exactly the arguments of hostRemapFixed's mremap(2).
	if o.syscallAllowed != nil && !o.syscallAllowed(unix.SYS_MREMAP, src, 0, length, linux.MREMAP_MAYMOVE|linux.MREMAP_FIXED, dst, 0) {
		o.t.Errorf("mirror mremap(%#x, 0, %#x, MREMAP_MAYMOVE|MREMAP_FIXED, %#x) is not permitted by the sentry's seccomp program", src, length, dst)
	}
	return hostRemapFixed(src, length, dst)
}

func (o *recordingMirrorOps) unmap(addr, length uintptr) unix.Errno {
	o.mu.Lock()
	o.unmaps++
	delete(o.reservedLen, addr)
	o.mu.Unlock()
	o.log.add("mirror:unmap")
	return hostUnmap(addr, length)
}

func (o *recordingMirrorOps) populateWrite(addr, length uintptr) unix.Errno {
	o.mu.Lock()
	o.populates++
	if len(o.populateErrs) != 0 {
		errno := o.populateErrs[0]
		o.populateErrs = o.populateErrs[1:]
		o.mu.Unlock()
		return errno
	}
	o.mu.Unlock()
	return hostPopulateWrite(addr, length)
}

func (o *recordingMirrorOps) probePopulateWrite() populateProbeResult {
	o.mu.Lock()
	o.probes++
	fake, result := o.probeFake, o.probeResult
	o.mu.Unlock()
	if fake {
		return result
	}
	return hostProbePopulateWrite()
}

func (o *recordingMirrorOps) stats() (pins, unpins, pinned, reserves, unmaps int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pins, o.unpins, o.pinned, o.reserves, o.unmaps
}

// readSentry returns n bytes at sentry address addr.
func readSentry(addr uintptr, n int) []byte {
	return append([]byte(nil), sliceAt[byte](addr, n)...)
}

func TestMirrorSinglePageFastPath(t *testing.T) {
	ctx := context.Background()
	g := newFakeGuestMemory(t, 4)
	ops := newRecordingMirrorOps(g, &eventLog{})
	copy(g.page(1), "hello")

	mp, va, err := mirrorGuestPages(ops, uint64(g.base)+uint64(hostarch.PageSize), 5, true)
	if err != nil {
		t.Fatalf("mirrorGuestPages: %v", err)
	}
	if got := string(readSentry(va, 5)); got != "hello" {
		t.Errorf("sentry mirror contents: got %q, want %q", got, "hello")
	}
	// A single contiguous block is used directly, without a new mapping.
	if want := g.file.data[hostarch.PageSize:]; va != safemem.BlockFromSafeSlice(want).Addr() {
		t.Errorf("sentry VA %#x is not the internal mapping", va)
	}
	if _, _, _, reserves, _ := ops.stats(); reserves != 0 {
		t.Errorf("reserves: got %d, want 0", reserves)
	}
	mp.mu.Lock()
	owned := mp.m != 0
	mp.mu.Unlock()
	if owned {
		t.Errorf("fast path mirror owns a mapping")
	}
	if pins, unpins, pinned, _, _ := ops.stats(); pins != 1 || unpins != 0 || pinned != 1 {
		t.Errorf("before release: pins=%d unpins=%d pinned=%d, want 1, 0, 1", pins, unpins, pinned)
	}
	mp.Release(ctx)
	mp.Release(ctx)
	if pins, unpins, pinned, _, unmaps := ops.stats(); pins != 1 || unpins != 1 || pinned != 0 || unmaps != 0 {
		t.Errorf("after release: pins=%d unpins=%d pinned=%d unmaps=%d, want 1, 1, 0, 0", pins, unpins, pinned, unmaps)
	}
	if !mp.Released() {
		t.Errorf("Released() = false after Release")
	}
}

func TestMirrorMultiPageStitched(t *testing.T) {
	for _, tc := range []struct {
		name  string
		perm  []int
		split bool
	}{
		{name: "discontiguous", perm: []int{3, 0, 2, 1}},
		{name: "split blocks", perm: []int{0, 1, 2, 3}, split: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newFakeGuestMemory(t, 4)
			copy(g.perm, tc.perm)
			g.file.splitBlocks = tc.split
			log := &eventLog{}
			ops := newRecordingMirrorOps(g, log)
			for i := 0; i < 4; i++ {
				g.page(i)[0] = byte(0xa0 + i)
				g.page(i)[hostarch.PageSize-1] = byte(0xb0 + i)
			}

			mp, va, err := mirrorGuestPages(ops, uint64(g.base), uint64(4*hostarch.PageSize), true)
			if err != nil {
				t.Fatalf("mirrorGuestPages: %v", err)
			}
			for i := 0; i < 4; i++ {
				p := readSentry(va+uintptr(i)*uintptr(hostarch.PageSize), int(hostarch.PageSize))
				if p[0] != byte(0xa0+i) || p[hostarch.PageSize-1] != byte(0xb0+i) {
					t.Errorf("page %d: got %#x..%#x", i, p[0], p[hostarch.PageSize-1])
				}
			}
			// Writes through the mirror are visible to the guest.
			sliceAt[byte](va+2*hostarch.PageSize+7, 1)[0] = 0x5a
			if got := g.page(2)[7]; got != 0x5a {
				t.Errorf("write through mirror: guest sees %#x, want 0x5a", got)
			}
			if _, _, _, reserves, _ := ops.stats(); reserves != 1 {
				t.Errorf("reserves: got %d, want 1", reserves)
			}
			mp.Release(ctx)
			mp.Release(ctx)
			pins, unpins, pinned, _, unmaps := ops.stats()
			if pins != 1 || unpins != 1 || pinned != 0 || unmaps != 1 {
				t.Errorf("after release: pins=%d unpins=%d pinned=%d unmaps=%d, want 1, 1, 0, 1", pins, unpins, pinned, unmaps)
			}
			// The sentry mapping is removed before the pages are unpinned.
			if u, p := log.index("mirror:unmap"), log.index("mirror:unpin"); u < 0 || p < 0 || u > p {
				t.Errorf("release order: %v", log.snapshot())
			}
		})
	}
}

func TestMirrorUnalignedRange(t *testing.T) {
	ctx := context.Background()
	g := newFakeGuestMemory(t, 4)
	copy(g.perm, []int{1, 0, 3, 2})
	ops := newRecordingMirrorOps(g, &eventLog{})
	const off = 100
	copy(g.page(0)[off:], "start")
	copy(g.page(1)[off+5000-hostarch.PageSize-3:], "end")

	mp, va, err := mirrorGuestPages(ops, uint64(g.base)+off, 5000, false)
	if err != nil {
		t.Fatalf("mirrorGuestPages: %v", err)
	}
	defer mp.Release(ctx)
	if got := string(readSentry(va, 5)); got != "start" {
		t.Errorf("start: got %q", got)
	}
	if got := string(readSentry(va+5000-3, 3)); got != "end" {
		t.Errorf("end: got %q", got)
	}
	if pinned := func() int { _, _, p, _, _ := ops.stats(); return p }(); pinned != 2 {
		t.Errorf("pinned pages: got %d, want 2", pinned)
	}
	ops.mu.Lock()
	pinAt, populates := ops.lastPinAt, ops.populates
	ops.mu.Unlock()
	if pinAt.Write {
		t.Errorf("read-only mirror pinned for writing")
	}
	if populates != 0 {
		t.Errorf("read-only mirror was prefaulted for writing")
	}
}

func TestMirrorBounds(t *testing.T) {
	g := newFakeGuestMemory(t, 1)
	ops := newRecordingMirrorOps(g, &eventLog{})
	for _, tc := range []struct {
		name         string
		addr, length uint64
	}{
		{"zero length", uint64(g.base), 0},
		{"too long", uint64(g.base), maxMirrorLen + 1},
		{"overflow", ^uint64(0) - 10, 100},
		{"round up overflow", ^uint64(0) - 10, 5},
	} {
		if _, _, err := mirrorGuestPages(ops, tc.addr, tc.length, true); !linuxerr.Equals(linuxerr.EINVAL, err) {
			t.Errorf("%s: got %v, want EINVAL", tc.name, err)
		}
	}
	if pins, _, _, _, _ := ops.stats(); pins != 0 {
		t.Errorf("invalid ranges were pinned (%d pins)", pins)
	}
	// maxMirrorLen itself is accepted by validation (and then fails to pin
	// since the fake guest is small).
	if _, _, err := mirrorGuestPages(ops, uint64(g.base), maxMirrorLen, true); !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("maxMirrorLen: got %v, want EFAULT from pin", err)
	}
}

func TestMirrorFailureCleanup(t *testing.T) {
	t.Run("partial pin", func(t *testing.T) {
		g := newFakeGuestMemory(t, 4)
		ops := newRecordingMirrorOps(g, &eventLog{})
		ops.failPinAfterPages = 2
		if _, _, err := mirrorGuestPages(ops, uint64(g.base), uint64(4*hostarch.PageSize), true); !linuxerr.Equals(linuxerr.EFAULT, err) {
			t.Fatalf("got %v, want EFAULT", err)
		}
		if _, unpins, pinned, reserves, _ := ops.stats(); unpins != 1 || pinned != 0 || reserves != 0 {
			t.Errorf("unpins=%d pinned=%d reserves=%d, want 1, 0, 0", unpins, pinned, reserves)
		}
	})
	t.Run("remap failure", func(t *testing.T) {
		g := newFakeGuestMemory(t, 4)
		copy(g.perm, []int{3, 2, 1, 0})
		ops := newRecordingMirrorOps(g, &eventLog{})
		ops.failRemapAt = 3
		if _, _, err := mirrorGuestPages(ops, uint64(g.base), uint64(4*hostarch.PageSize), true); err == nil || !errors.Is(err, unix.ENOMEM) {
			t.Fatalf("got %v, want ENOMEM", err)
		}
		_, unpins, pinned, reserves, unmaps := ops.stats()
		if unpins != 1 || pinned != 0 || reserves != 1 || unmaps != 1 {
			t.Errorf("unpins=%d pinned=%d reserves=%d unmaps=%d, want 1, 0, 1, 1", unpins, pinned, reserves, unmaps)
		}
		if len(ops.reservedLen) != 0 {
			t.Errorf("reservation leaked")
		}
	})
}

func TestMirrorPopulateWriteDisable(t *testing.T) {
	ctx := context.Background()
	defer madvPopulateWriteDisabled.Store(madvPopulateWriteDisabled.Load())
	madvPopulateWriteDisabled.Store(false)
	g := newFakeGuestMemory(t, 2)
	ops := newRecordingMirrorOps(g, &eventLog{})
	for i := 0; i < 3; i++ {
		mp, _, err := mirrorGuestPages(ops, uint64(g.base), uint64(2*hostarch.PageSize), true)
		if err != nil {
			t.Fatalf("mirrorGuestPages: %v", err)
		}
		mp.Release(ctx)
	}
	ops.mu.Lock()
	populates := ops.populates
	ops.mu.Unlock()
	probe := hostPopulateWrite(safemem.BlockFromSafeSlice(g.file.data).Addr(), hostarch.PageSize)
	if probe != 0 {
		// The host lacks MADV_POPULATE_WRITE: it must only be tried once.
		if populates != 1 || !madvPopulateWriteDisabled.Load() {
			t.Errorf("populates=%d disabled=%v, want 1, true", populates, madvPopulateWriteDisabled.Load())
		}
	} else if populates != 3 {
		t.Errorf("populates=%d, want 3", populates)
	}
}

func TestMirrorPopulateWriteTransientError(t *testing.T) {
	ctx := context.Background()
	defer madvPopulateWriteDisabled.Store(madvPopulateWriteDisabled.Load())
	g := newFakeGuestMemory(t, 2)
	length := uint64(2 * hostarch.PageSize)
	// mirror creates a writable mirror whose populateWrite (if attempted)
	// returns errno without reaching the host, and returns the total numbers
	// of populateWrite and probe calls.
	mirror := func(ops *recordingMirrorOps, errno unix.Errno) (int, int) {
		t.Helper()
		ops.mu.Lock()
		ops.populateErrs = []unix.Errno{errno}
		ops.mu.Unlock()
		mp, _, err := mirrorGuestPages(ops, uint64(g.base), length, true)
		if err != nil {
			t.Fatalf("mirrorGuestPages: %v", err)
		}
		mp.Release(ctx)
		ops.mu.Lock()
		defer ops.mu.Unlock()
		return ops.populates, ops.probes
	}

	// Transient errors on one mirror never disable prefaulting for later
	// mirrors, and do not even need a probe.
	for _, errno := range []unix.Errno{unix.ENOMEM, unix.EFAULT, unix.EAGAIN} {
		madvPopulateWriteDisabled.Store(false)
		ops := newRecordingMirrorOps(g, &eventLog{})
		ops.probeFake, ops.probeResult = true, populateProbeUnsupported
		mirror(ops, errno)
		if populates, probes := mirror(ops, 0); populates != 2 || probes != 0 || madvPopulateWriteDisabled.Load() {
			t.Errorf("%v: populates=%d probes=%d disabled=%v, want 2, 0, false", errno, populates, probes, madvPopulateWriteDisabled.Load())
		}
	}

	// EINVAL local to one mapping (the probe succeeds) is not permanent.
	madvPopulateWriteDisabled.Store(false)
	ops := newRecordingMirrorOps(g, &eventLog{})
	ops.probeFake, ops.probeResult = true, populateProbeSupported
	mirror(ops, unix.EINVAL)
	if populates, probes := mirror(ops, 0); populates != 2 || probes != 1 || madvPopulateWriteDisabled.Load() {
		t.Errorf("local EINVAL: populates=%d probes=%d disabled=%v, want 2, 1, false", populates, probes, madvPopulateWriteDisabled.Load())
	}

	// EINVAL confirmed by the probe (no kernel support) disables it.
	madvPopulateWriteDisabled.Store(false)
	ops = newRecordingMirrorOps(g, &eventLog{})
	ops.probeFake, ops.probeResult = true, populateProbeUnsupported
	mirror(ops, unix.EINVAL)
	if !madvPopulateWriteDisabled.Load() {
		t.Errorf("confirmed EINVAL did not disable MADV_POPULATE_WRITE")
	}
	if populates, probes := mirror(ops, 0); populates != 1 || probes != 1 {
		t.Errorf("after confirmed EINVAL: populates=%d probes=%d, want 1, 1", populates, probes)
	}

	// EINVAL with an inconclusive probe (e.g. the probe's own mmap failed)
	// is not evidence of missing kernel support.
	madvPopulateWriteDisabled.Store(false)
	ops = newRecordingMirrorOps(g, &eventLog{})
	ops.probeFake, ops.probeResult = true, populateProbeInconclusive
	mirror(ops, unix.EINVAL)
	if madvPopulateWriteDisabled.Load() {
		t.Errorf("inconclusive probe disabled MADV_POPULATE_WRITE")
	}
	if populates, probes := mirror(ops, 0); populates != 2 || probes != 1 || madvPopulateWriteDisabled.Load() {
		t.Errorf("after inconclusive probe: populates=%d probes=%d disabled=%v, want 2, 1, false", populates, probes, madvPopulateWriteDisabled.Load())
	}
}

func TestClassifyPopulateProbe(t *testing.T) {
	for _, tc := range []struct {
		name             string
		mmapErr, madvErr unix.Errno
		want             populateProbeResult
	}{
		{"supported", 0, 0, populateProbeSupported},
		{"advice EINVAL", 0, unix.EINVAL, populateProbeUnsupported},
		{"advice ENOMEM", 0, unix.ENOMEM, populateProbeInconclusive},
		// A probe mapping that could not be created says nothing about the
		// advice, even if mmap(2) itself returned EINVAL.
		{"mmap EINVAL", unix.EINVAL, 0, populateProbeInconclusive},
		{"mmap ENOMEM", unix.ENOMEM, 0, populateProbeInconclusive},
	} {
		if got := classifyPopulateProbe(tc.mmapErr, tc.madvErr); got != tc.want {
			t.Errorf("%s: classifyPopulateProbe(%v, %v) = %v, want %v", tc.name, tc.mmapErr, tc.madvErr, got, tc.want)
		}
	}
}

func TestMirrorReadOnlyPinIsEFAULT(t *testing.T) {
	g := newFakeGuestMemory(t, 2)
	g.readOnly = true
	ops := newRecordingMirrorOps(g, &eventLog{})
	// mm.MemoryManager.Pin's EPERM for a VMA without write permission is
	// reported as EFAULT, like Linux's pin_user_pages().
	if _, _, err := mirrorGuestPages(ops, uint64(g.base), uint64(2*hostarch.PageSize), true); !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("writable mirror of read-only guest memory: got %v, want EFAULT", err)
	}
	if pins, unpins, pinned, reserves, _ := ops.stats(); pins != 1 || unpins != 1 || pinned != 0 || reserves != 0 {
		t.Errorf("pins=%d unpins=%d pinned=%d reserves=%d, want 1, 1, 0, 0", pins, unpins, pinned, reserves)
	}
	// Read-only mirrors of read-only memory still work.
	mp, _, err := mirrorGuestPages(ops, uint64(g.base), uint64(2*hostarch.PageSize), false)
	if err != nil {
		t.Fatalf("read-only mirror of read-only guest memory: %v", err)
	}
	mp.Release(context.Background())
}

func TestMirrorConcurrentRelease(t *testing.T) {
	ctx := context.Background()
	g := newFakeGuestMemory(t, 4)
	copy(g.perm, []int{2, 3, 0, 1})
	ops := newRecordingMirrorOps(g, &eventLog{})
	mp, _, err := mirrorGuestPages(ops, uint64(g.base), uint64(4*hostarch.PageSize), true)
	if err != nil {
		t.Fatalf("mirrorGuestPages: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mp.Release(ctx)
		}()
	}
	wg.Wait()
	if _, unpins, pinned, _, unmaps := ops.stats(); unpins != 1 || unmaps != 1 || pinned != 0 {
		t.Errorf("unpins=%d unmaps=%d pinned=%d, want 1, 1, 0", unpins, unmaps, pinned)
	}
	if g.file.refs != 0 {
		t.Errorf("file refs: got %d, want 0", g.file.refs)
	}
}
