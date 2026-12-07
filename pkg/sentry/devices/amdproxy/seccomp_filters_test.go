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
	"sync"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/bpf"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
)

// filterProgram is a compiled amdproxy seccomp program.
type filterProgram struct {
	t    *testing.T
	prog bpf.Program
}

// compileFilters compiles Filters(caps, allowUserQ) into a BPF program that
// allows matching syscalls and returns errno for everything else.
func compileFilters(t *testing.T, caps amdconf.DriverCaps, allowUserQ bool) *filterProgram {
	t.Helper()
	p := &seccomp.Program{
		RuleSets: []seccomp.RuleSet{{
			Rules:  Filters(caps, allowUserQ),
			Action: seccomp.Allow,
		}},
		Options: seccomp.ProgramOptions{
			DefaultAction: seccomp.ReturnError.Code(uint16(unix.EPERM)),
			BadArchAction: seccomp.KillProcess,
		},
	}
	insns, _, err := p.Build()
	if err != nil {
		t.Fatalf("building seccomp program for caps %v, allowUserQ %v: %v", caps, allowUserQ, err)
	}
	prog, err := bpf.Compile(insns, true /* optimize */)
	if err != nil {
		t.Fatalf("compiling seccomp program: %v", err)
	}
	return &filterProgram{t: t, prog: prog}
}

// allowed returns true if the program allows syscall sysno with args.
func (p *filterProgram) allowed(sysno uintptr, args ...uintptr) bool {
	p.t.Helper()
	data := linux.SeccompData{
		Nr:   int32(sysno),
		Arch: seccomp.LINUX_AUDIT_ARCH,
	}
	for i, a := range args {
		data.Args[i] = uint64(a)
	}
	buf := make([]byte, data.SizeBytes())
	ret, err := bpf.Exec[bpf.NativeEndian](p.prog, seccomp.DataAsBPFInput(&data, buf))
	if err != nil {
		p.t.Fatalf("executing seccomp program: %v", err)
	}
	switch action := linux.BPFAction(ret); action {
	case linux.SECCOMP_RET_ALLOW:
		return true
	case linux.SECCOMP_RET_ERRNO | linux.BPFAction(unix.EPERM):
		return false
	default:
		p.t.Fatalf("seccomp program returned unexpected action %v", action)
		return false
	}
}

// ioctlAllowed returns true if the program allows ioctl(fd, cmd).
func (p *filterProgram) ioctlAllowed(fd int, cmd uint32) bool {
	p.t.Helper()
	return p.allowed(unix.SYS_IOCTL, uintptr(fd), uintptr(cmd), 0)
}

// namedCmd is an ioctl request and its name, for error messages.
type namedCmd struct {
	name string
	cmd  uint32
}

func (c namedCmd) String() string {
	return fmt.Sprintf("%s (%#x)", c.name, c.cmd)
}

// allowedKFDIoctls are the KFD ioctls that kfdFD can forward to the host.
func allowedKFDIoctls() []namedCmd {
	return []namedCmd{
		{"AMDKFD_IOC_CREATE_PROCESS", amdgpu.AMDKFD_IOC_CREATE_PROCESS},
		{"AMDKFD_IOC_GET_VERSION", amdgpu.AMDKFD_IOC_GET_VERSION},
		{"AMDKFD_IOC_SET_MEMORY_POLICY", amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY},
		{"AMDKFD_IOC_GET_CLOCK_COUNTERS", amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS},
		{"AMDKFD_IOC_GET_PROCESS_APERTURES", amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES},
		{"AMDKFD_IOC_GET_PROCESS_APERTURES_NEW", amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW},
		{"AMDKFD_IOC_GET_TILE_CONFIG", amdgpu.AMDKFD_IOC_GET_TILE_CONFIG},
		{"AMDKFD_IOC_SET_SCRATCH_BACKING_VA", amdgpu.AMDKFD_IOC_SET_SCRATCH_BACKING_VA},
		{"AMDKFD_IOC_SET_TRAP_HANDLER", amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER},
		{"AMDKFD_IOC_AVAILABLE_MEMORY", amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY},
		{"AMDKFD_IOC_SET_XNACK_MODE", amdgpu.AMDKFD_IOC_SET_XNACK_MODE},
		{"AMDKFD_IOC_RUNTIME_ENABLE", amdgpu.AMDKFD_IOC_RUNTIME_ENABLE},
		{"AMDKFD_IOC_ACQUIRE_VM", amdgpu.AMDKFD_IOC_ACQUIRE_VM},
		{"AMDKFD_IOC_GET_DMABUF_INFO", amdgpu.AMDKFD_IOC_GET_DMABUF_INFO},
		{"AMDKFD_IOC_CREATE_QUEUE", amdgpu.AMDKFD_IOC_CREATE_QUEUE},
		{"AMDKFD_IOC_DESTROY_QUEUE", amdgpu.AMDKFD_IOC_DESTROY_QUEUE},
		{"AMDKFD_IOC_UPDATE_QUEUE", amdgpu.AMDKFD_IOC_UPDATE_QUEUE},
		{"AMDKFD_IOC_ALLOC_QUEUE_GWS", amdgpu.AMDKFD_IOC_ALLOC_QUEUE_GWS},
		{"AMDKFD_IOC_SET_CU_MASK", amdgpu.AMDKFD_IOC_SET_CU_MASK},
		{"AMDKFD_IOC_CREATE_EVENT", amdgpu.AMDKFD_IOC_CREATE_EVENT},
		{"AMDKFD_IOC_DESTROY_EVENT", amdgpu.AMDKFD_IOC_DESTROY_EVENT},
		{"AMDKFD_IOC_SET_EVENT", amdgpu.AMDKFD_IOC_SET_EVENT},
		{"AMDKFD_IOC_RESET_EVENT", amdgpu.AMDKFD_IOC_RESET_EVENT},
		{"AMDKFD_IOC_WAIT_EVENTS", amdgpu.AMDKFD_IOC_WAIT_EVENTS},
		{"AMDKFD_IOC_ALLOC_MEMORY_OF_GPU", amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU},
		{"AMDKFD_IOC_FREE_MEMORY_OF_GPU", amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU},
		{"AMDKFD_IOC_MAP_MEMORY_TO_GPU", amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU},
		{"AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU", amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU},
		{"AMDKFD_IOC_EXPORT_DMABUF", amdgpu.AMDKFD_IOC_EXPORT_DMABUF},
		{"AMDKFD_IOC_IMPORT_DMABUF", amdgpu.AMDKFD_IOC_IMPORT_DMABUF},
		{"AMDKFD_IOC_SMI_EVENTS", amdgpu.AMDKFD_IOC_SMI_EVENTS},
		{"AMDKFD_IOC_PROFILER", amdgpu.AMDKFD_IOC_PROFILER},
	}
}

// deniedKFDIoctls are the KFD ioctls that kfdFD never forwards.
func deniedKFDIoctls() []namedCmd {
	return []namedCmd{
		{"AMDKFD_IOC_SVM", amdgpu.AMDKFD_IOC_SVM},
		{"AMDKFD_IOC_CRIU_OP", amdgpu.AMDKFD_IOC_CRIU_OP},
		{"AMDKFD_IOC_DBG_REGISTER_DEPRECATED", amdgpu.AMDKFD_IOC_DBG_REGISTER_DEPRECATED},
		{"AMDKFD_IOC_DBG_UNREGISTER_DEPRECATED", amdgpu.AMDKFD_IOC_DBG_UNREGISTER_DEPRECATED},
		{"AMDKFD_IOC_DBG_ADDRESS_WATCH_DEPRECATED", amdgpu.AMDKFD_IOC_DBG_ADDRESS_WATCH_DEPRECATED},
		{"AMDKFD_IOC_DBG_WAVE_CONTROL_DEPRECATED", amdgpu.AMDKFD_IOC_DBG_WAVE_CONTROL_DEPRECATED},
		{"AMDKFD_IOC_DBG_TRAP", amdgpu.AMDKFD_IOC_DBG_TRAP},
		{"AMDKFD_IOC_GET_QUEUE_WAVE_STATE", amdgpu.AMDKFD_IOC_GET_QUEUE_WAVE_STATE},
	}
}

// allowedFenceIoctls are the dma-buf and sync_file ioctls that dmabufFD and
// syncFileFD can forward to the host.
func allowedFenceIoctls() []namedCmd {
	return []namedCmd{
		{"DMA_BUF_IOCTL_SYNC", amdgpu.DMA_BUF_IOCTL_SYNC},
		{"SYNC_IOC_MERGE", amdgpu.SYNC_IOC_MERGE},
		{"SYNC_IOC_FILE_INFO", amdgpu.SYNC_IOC_FILE_INFO},
	}
}

// deniedFenceIoctls are the dma-buf and sync_file ioctls that are never
// forwarded.
func deniedFenceIoctls() []namedCmd {
	return []namedCmd{
		{"DMA_BUF_SET_NAME", amdgpu.DMA_BUF_SET_NAME},
		{"DMA_BUF_SET_NAME_A", amdgpu.DMA_BUF_SET_NAME_A},
		{"DMA_BUF_SET_NAME_B", amdgpu.DMA_BUF_SET_NAME_B},
		{"DMA_BUF_IOCTL_EXPORT_SYNC_FILE", amdgpu.DMA_BUF_IOCTL_EXPORT_SYNC_FILE},
		{"DMA_BUF_IOCTL_IMPORT_SYNC_FILE", amdgpu.DMA_BUF_IOCTL_IMPORT_SYNC_FILE},
		{"SYNC_IOC_SET_DEADLINE", amdgpu.SYNC_IOC_SET_DEADLINE},
	}
}

// userqIoctls are the DRM user queue ioctls.
func userqIoctls() []namedCmd {
	return []namedCmd{
		{"DRM_IOCTL_AMDGPU_USERQ", amdgpu.DRM_IOCTL_AMDGPU_USERQ},
		{"DRM_IOCTL_AMDGPU_USERQ_SIGNAL", amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL},
		{"DRM_IOCTL_AMDGPU_USERQ_WAIT", amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT},
	}
}

func TestFiltersDRMIoctlTable(t *testing.T) {
	p := compileFilters(t, amdconf.SupportedDriverCaps, true)
	for nr, spec := range drmIoctls {
		if got := linux.IOC_NR(spec.cmd); got != nr {
			t.Errorf("drmIoctls[%#x] has cmd %#x with NR %#x", nr, spec.cmd, got)
		}
		allowed := p.ioctlAllowed(3, spec.cmd)
		if spec.deny == nil && !allowed {
			t.Errorf("forwarded DRM ioctl %#x (NR %#x) is not allowed by seccomp", spec.cmd, nr)
		}
		if spec.deny != nil && allowed {
			t.Errorf("denied DRM ioctl %#x (NR %#x) is allowed by seccomp", spec.cmd, nr)
		}
	}
	// Every permitted DRM ioctl corresponds to a forwarded drmIoctls entry.
	for _, f := range drmIoctlFilters(true) {
		spec, ok := drmIoctls[linux.IOC_NR(f.cmd)]
		if !ok || spec.deny != nil || spec.cmd != f.cmd {
			t.Errorf("seccomp permits DRM ioctl %#x, which is not a forwarded drmIoctls entry", f.cmd)
		}
	}
}

func TestFiltersKFDAndFenceIoctls(t *testing.T) {
	p := compileFilters(t, amdconf.SupportedDriverCaps, true)
	for _, c := range append(allowedKFDIoctls(), allowedFenceIoctls()...) {
		if !p.ioctlAllowed(3, c.cmd) {
			t.Errorf("%v is not allowed", c)
		}
	}
	for _, c := range append(deniedKFDIoctls(), deniedFenceIoctls()...) {
		if p.ioctlAllowed(3, c.cmd) {
			t.Errorf("%v is allowed", c)
		}
	}
	// The filter tables contain exactly the expected KFD and fence ioctls.
	want := make(map[uint32]bool)
	for _, c := range append(allowedKFDIoctls(), allowedFenceIoctls()...) {
		want[c.cmd] = true
	}
	got := make(map[uint32]bool)
	for _, f := range append(kfdIoctlFilters(), fenceIoctlFilters()...) {
		if got[f.cmd] {
			t.Errorf("ioctl %#x is listed twice", f.cmd)
		}
		got[f.cmd] = true
		if !want[f.cmd] {
			t.Errorf("unexpected KFD or fence ioctl %#x is permitted", f.cmd)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d KFD and fence ioctls are permitted, want %d", len(got), len(want))
	}
}

func TestFiltersIoctlFD(t *testing.T) {
	p := compileFilters(t, amdconf.SupportedDriverCaps, true)
	if !p.allowed(unix.SYS_IOCTL, 0, uintptr(amdgpu.AMDKFD_IOC_GET_VERSION)) {
		t.Errorf("ioctl on FD 0 is not allowed")
	}
	if p.allowed(unix.SYS_IOCTL, ^uintptr(0), uintptr(amdgpu.AMDKFD_IOC_GET_VERSION)) {
		t.Errorf("ioctl on FD -1 is allowed")
	}
	if p.allowed(unix.SYS_IOCTL, 3, 0) {
		t.Errorf("ioctl request 0 is allowed")
	}
}

func TestFiltersNoCaps(t *testing.T) {
	p := compileFilters(t, 0, true)
	for _, c := range append(append(allowedKFDIoctls(), allowedFenceIoctls()...), userqIoctls()...) {
		if p.ioctlAllowed(3, c.cmd) {
			t.Errorf("%v is allowed with no capabilities", c)
		}
	}
	for _, spec := range drmIoctls {
		if p.ioctlAllowed(3, spec.cmd) {
			t.Errorf("DRM ioctl %#x is allowed with no capabilities", spec.cmd)
		}
	}
	rules := Filters(0, true)
	for _, sysno := range []uintptr{unix.SYS_IOCTL, unix.SYS_MREMAP} {
		if rules.Has(sysno) {
			t.Errorf("Filters(0) has a rule for syscall %d", sysno)
		}
	}
}

func TestFiltersCapabilityGates(t *testing.T) {
	type gate struct {
		cmd  namedCmd
		caps amdconf.DriverCaps
	}
	gates := []gate{
		{namedCmd{"AMDKFD_IOC_PROFILER", amdgpu.AMDKFD_IOC_PROFILER}, amdconf.CapProfiling},
		{namedCmd{"AMDKFD_IOC_SMI_EVENTS", amdgpu.AMDKFD_IOC_SMI_EVENTS}, amdconf.CapUtility | amdconf.CapProfiling},
		{namedCmd{"AMDKFD_IOC_CREATE_QUEUE", amdgpu.AMDKFD_IOC_CREATE_QUEUE}, amdconf.CapCompute},
		{namedCmd{"AMDKFD_IOC_ALLOC_MEMORY_OF_GPU", amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU}, amdconf.CapCompute},
		{namedCmd{"AMDKFD_IOC_IMPORT_DMABUF", amdgpu.AMDKFD_IOC_IMPORT_DMABUF}, amdconf.CapCompute},
		{namedCmd{"AMDKFD_IOC_GET_VERSION", amdgpu.AMDKFD_IOC_GET_VERSION}, amdconf.ValidCapabilities},
		{namedCmd{"DRM_IOCTL_VERSION", amdgpu.DRM_IOCTL_VERSION}, amdconf.ValidCapabilities},
		{namedCmd{"DRM_IOCTL_AMDGPU_INFO", amdgpu.DRM_IOCTL_AMDGPU_INFO}, amdconf.ValidCapabilities},
		{namedCmd{"DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES", amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES}, capsSubmit},
		{namedCmd{"DRM_IOCTL_AMDGPU_GEM_CREATE", amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE}, capsSubmit},
		{namedCmd{"DRM_IOCTL_AMDGPU_CS", amdgpu.DRM_IOCTL_AMDGPU_CS}, capsSubmit},
		{namedCmd{"DRM_IOCTL_SYNCOBJ_CREATE", amdgpu.DRM_IOCTL_SYNCOBJ_CREATE}, capsSubmit},
		{namedCmd{"DMA_BUF_IOCTL_SYNC", amdgpu.DMA_BUF_IOCTL_SYNC}, capsSubmit},
	}
	for _, uq := range userqIoctls() {
		gates = append(gates, gate{uq, amdconf.CapCompute | amdconf.CapGraphics})
	}
	// Check every individual capability, which (since gates are "any of")
	// determines the result for every capability set.
	for i := 0; i < 5; i++ {
		caps := amdconf.DriverCaps(1 << i)
		p := compileFilters(t, caps, true)
		for _, g := range gates {
			if got, want := p.ioctlAllowed(3, g.cmd.cmd), g.caps&caps != 0; got != want {
				t.Errorf("caps %v: %v allowed = %v, want %v", caps, g.cmd, got, want)
			}
		}
	}

	// Compute-only (ROCm) rejects profiling and SMI events.
	p := compileFilters(t, amdconf.CapCompute, true)
	for _, c := range []namedCmd{
		{"AMDKFD_IOC_PROFILER", amdgpu.AMDKFD_IOC_PROFILER},
		{"AMDKFD_IOC_SMI_EVENTS", amdgpu.AMDKFD_IOC_SMI_EVENTS},
	} {
		if p.ioctlAllowed(3, c.cmd) {
			t.Errorf("compute: %v is allowed", c)
		}
	}
}

func TestFiltersUtilityIoctls(t *testing.T) {
	allowed := map[uint32]bool{
		amdgpu.AMDKFD_IOC_GET_VERSION:               true,
		amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS:        true,
		amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES:     true,
		amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW: true,
		amdgpu.AMDKFD_IOC_GET_TILE_CONFIG:           true,
		amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY:          true,
		amdgpu.AMDKFD_IOC_GET_DMABUF_INFO:           true,
		amdgpu.AMDKFD_IOC_SMI_EVENTS:                true,
		amdgpu.DRM_IOCTL_VERSION:                    true,
		amdgpu.DRM_IOCTL_GET_UNIQUE:                 true,
		amdgpu.DRM_IOCTL_GET_CAP:                    true,
		amdgpu.DRM_IOCTL_AMDGPU_INFO:                true,
	}
	for _, userQ := range []bool{false, true} {
		p := compileFilters(t, amdconf.CapUtility, userQ)
		check := func(cmd uint32) {
			if got, want := p.ioctlAllowed(3, cmd), allowed[cmd]; got != want {
				t.Errorf("utility (userQ %v): ioctl %#x allowed = %v, want %v", userQ, cmd, got, want)
			}
		}
		for cmd := range allowed {
			check(cmd)
		}
		for _, commands := range [][]namedCmd{allowedKFDIoctls(), deniedKFDIoctls(), allowedFenceIoctls(), deniedFenceIoctls()} {
			for _, command := range commands {
				check(command.cmd)
			}
		}
		for _, spec := range drmIoctls {
			check(spec.cmd)
		}
	}
}

func TestFiltersUserQGate(t *testing.T) {
	for _, test := range []struct {
		caps       amdconf.DriverCaps
		allowUserQ bool
		want       bool
	}{
		{amdconf.SupportedDriverCaps, true, true},
		{amdconf.SupportedDriverCaps, false, false},
		{amdconf.CapCompute, true, true},
		{amdconf.CapGraphics, true, true},
		{amdconf.CapCompute | amdconf.CapGraphics, false, false},
		{amdconf.CapVideo, true, false},
		{amdconf.CapUtility | amdconf.CapProfiling, true, false},
	} {
		p := compileFilters(t, test.caps, test.allowUserQ)
		for _, c := range userqIoctls() {
			if got := p.ioctlAllowed(3, c.cmd); got != test.want {
				t.Errorf("caps %v, allowUserQ %v: %v allowed = %v, want %v", test.caps, test.allowUserQ, c, got, test.want)
			}
		}
		// Other ioctls do not depend on allowUserQ.
		if !p.ioctlAllowed(3, amdgpu.DRM_IOCTL_VERSION) {
			t.Errorf("caps %v, allowUserQ %v: DRM_IOCTL_VERSION is not allowed", test.caps, test.allowUserQ)
		}
	}
}

// TestFiltersCanonicalDRMSizesOnly checks that only canonical DRM requests
// are allowed: drmRenderFD zero-extends older argument struct versions and
// forwards the canonical request to the host.
func TestFiltersCanonicalDRMSizesOnly(t *testing.T) {
	p := compileFilters(t, amdconf.SupportedDriverCaps, true)
	n := 0
	for _, spec := range drmIoctls {
		for _, size := range spec.validSizes {
			if size == linux.IOC_SIZE(spec.cmd) {
				continue
			}
			legacy := spec.cmd&^(((1<<linux.IOC_SIZEBITS)-1)<<linux.IOC_SIZESHIFT) | size<<linux.IOC_SIZESHIFT
			if p.ioctlAllowed(3, legacy) {
				t.Errorf("legacy DRM request %#x (size %d, canonical %#x) is allowed", legacy, size, spec.cmd)
			}
			n++
		}
	}
	if n == 0 {
		t.Fatalf("no legacy DRM request sizes were checked")
	}
	// In particular, the 40-byte (pre-vm_timeline) DRM_IOCTL_AMDGPU_GEM_VA.
	gemVA40 := amdgpu.DRM_IOW(amdgpu.DRM_COMMAND_BASE+amdgpu.DRM_AMDGPU_GEM_VA, 40)
	if linux.IOC_SIZE(amdgpu.DRM_IOCTL_AMDGPU_GEM_VA) == 40 {
		t.Fatalf("canonical DRM_IOCTL_AMDGPU_GEM_VA is 40 bytes")
	}
	if p.ioctlAllowed(3, gemVA40) {
		t.Errorf("40-byte DRM_IOCTL_AMDGPU_GEM_VA %#x is allowed", gemVA40)
	}
	if !p.ioctlAllowed(3, amdgpu.DRM_IOCTL_AMDGPU_GEM_VA) {
		t.Errorf("canonical DRM_IOCTL_AMDGPU_GEM_VA %#x is not allowed", amdgpu.DRM_IOCTL_AMDGPU_GEM_VA)
	}
}

func TestFiltersMremap(t *testing.T) {
	p := compileFilters(t, amdconf.SupportedDriverCaps, false)
	const (
		src = 0x7f0000000000
		dst = 0x7f1000000000
	)
	for _, test := range []struct {
		name string
		args []uintptr
		want bool
	}{
		{"duplicate fixed", []uintptr{src, 0, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED, dst, 0}, true},
		{"nonzero old size", []uintptr{src, 0x1000, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED, dst, 0}, false},
		{"maymove only", []uintptr{src, 0, 0x1000, linux.MREMAP_MAYMOVE, dst, 0}, false},
		{"no flags", []uintptr{src, 0, 0x1000, 0, 0, 0}, false},
		{"dontunmap", []uintptr{src, 0, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED | unix.MREMAP_DONTUNMAP, dst, 0}, false},
		{"nonzero arg 5", []uintptr{src, 0, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED, dst, 1}, false},
	} {
		if got := p.allowed(unix.SYS_MREMAP, test.args...); got != test.want {
			t.Errorf("mremap %s: allowed = %v, want %v", test.name, got, test.want)
		}
	}
}

// TestFiltersMremapCapabilityGate checks that mremap(2), which only mirrors
// guest memory backing userptr buffer objects, is only permitted with a
// capability that can create such buffer objects.
func TestFiltersMremapCapabilityGate(t *testing.T) {
	const (
		src = 0x7f0000000000
		dst = 0x7f1000000000
	)
	exact := []uintptr{src, 0, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED, dst, 0}
	for _, test := range []struct {
		name string
		caps amdconf.DriverCaps
		want bool
	}{
		{"none", 0, false},
		{"utility", amdconf.CapUtility, false},
		{"profiling", amdconf.CapProfiling, false},
		{"utility,profiling", amdconf.CapUtility | amdconf.CapProfiling, false},
		{"compute", amdconf.CapCompute, true},
		{"graphics", amdconf.CapGraphics, true},
		{"video", amdconf.CapVideo, true},
		{"default", amdconf.DefaultDriverCaps, true},
		{"supported", amdconf.SupportedDriverCaps, true},
	} {
		for _, userQ := range []bool{false, true} {
			if got := Filters(test.caps, userQ).Has(unix.SYS_MREMAP); got != test.want {
				t.Errorf("%s (userQ %v): Filters() has mremap rule = %v, want %v", test.name, userQ, got, test.want)
			}
			p := compileFilters(t, test.caps, userQ)
			if got := p.allowed(unix.SYS_MREMAP, exact...); got != test.want {
				t.Errorf("%s (userQ %v): mremap(src, 0, len, MREMAP_MAYMOVE|MREMAP_FIXED, dst) allowed = %v, want %v", test.name, userQ, got, test.want)
			}
			if !test.want {
				continue
			}
			// Only the exact (0, MREMAP_MAYMOVE|MREMAP_FIXED, 0) shape is
			// permitted.
			for _, bad := range [][]uintptr{
				{src, 0x1000, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED, dst, 0},
				{src, 0, 0x1000, linux.MREMAP_MAYMOVE, dst, 0},
				{src, 0, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED, dst, 1},
			} {
				if p.allowed(unix.SYS_MREMAP, bad...) {
					t.Errorf("%s (userQ %v): mremap%v is allowed", test.name, userQ, bad)
				}
			}
		}
	}
}

func TestFiltersSyscalls(t *testing.T) {
	rules := Filters(amdconf.SupportedDriverCaps, true)
	for _, sysno := range []uintptr{unix.SYS_IOCTL, unix.SYS_MREMAP} {
		if !rules.Has(sysno) {
			t.Errorf("Filters() has no rule for syscall %d", sysno)
		}
	}
	// amdproxy opens devices through the device gofer, and its sysfs is
	// static, so it needs neither openat nor mmap beyond the base filters.
	for _, sysno := range []uintptr{unix.SYS_OPENAT, unix.SYS_MMAP} {
		if rules.Has(sysno) {
			t.Errorf("Filters() has a rule for syscall %d", sysno)
		}
	}
	p := compileFilters(t, amdconf.SupportedDriverCaps, true)
	if p.allowed(unix.SYS_OPENAT, ^uintptr(0), 0, unix.O_RDONLY|unix.O_NOFOLLOW, 0) {
		t.Errorf("openat is allowed")
	}
}

// permittedIoctls is the set of ioctl requests permitted by
// Filters(amdconf.SupportedDriverCaps, true).
var permittedIoctls = sync.OnceValue(func() map[uint32]struct{} {
	m := make(map[uint32]struct{})
	for _, f := range append(append(kfdIoctlFilters(), drmIoctlFilters(true)...), fenceIoctlFilters()...) {
		if f.caps&amdconf.SupportedDriverCaps != 0 {
			m[f.cmd] = struct{}{}
		}
	}
	return m
})

// seccompPermitsIoctl returns true if Filters() permits host ioctl request
// cmd with every supported capability enabled. mockHost uses it to check
// that every ioctl amdproxy forwards in tests would pass the sentry's
// seccomp filter.
func seccompPermitsIoctl(cmd uint32) bool {
	_, ok := permittedIoctls()[cmd]
	return ok
}
