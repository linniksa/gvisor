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

package config

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/bpf"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

const amdProxyWarning = "AMD GPU driver proxy enabled: syscall filters less restrictive!"

// testPlatforms returns the platforms for which seccomp filters are
// precompiled.
func testPlatforms(t *testing.T) []platform.SeccompInfo {
	t.Helper()
	platforms, err := allPrecompiledPlatforms()
	if err != nil {
		t.Fatalf("allPrecompiledPlatforms: %v", err)
	}
	if len(platforms) == 0 {
		t.Fatalf("no platforms are registered")
	}
	return platforms
}

// sentryProgram is a compiled sentry seccomp program.
type sentryProgram struct {
	t    *testing.T
	prog bpf.Program
}

// buildSentryProgram builds the sentry's seccomp program for opt as
// filter.Install does.
func buildSentryProgram(t *testing.T, opt Options) *sentryProgram {
	t.Helper()
	rules, denyRules := Rules(opt)
	p := &seccomp.Program{
		RuleSets: []seccomp.RuleSet{
			{Rules: denyRules.Copy()},
			{Rules: rules.Copy(), Action: seccomp.Allow},
		},
		Options: SeccompOptions(opt),
	}
	insns, _, err := p.Build()
	if err != nil {
		t.Fatalf("building seccomp program for %s: %v", opt.ConfigKey(), err)
	}
	prog, err := bpf.Compile(insns, true /* optimize */)
	if err != nil {
		t.Fatalf("compiling seccomp program for %s: %v", opt.ConfigKey(), err)
	}
	return &sentryProgram{t: t, prog: prog}
}

// allowed returns true if the program allows syscall sysno with args.
func (p *sentryProgram) allowed(sysno uintptr, args ...uintptr) bool {
	p.t.Helper()
	data := linux.SeccompData{Nr: int32(sysno), Arch: seccomp.LINUX_AUDIT_ARCH}
	for i, a := range args {
		data.Args[i] = uint64(a)
	}
	buf := make([]byte, data.SizeBytes())
	ret, err := bpf.Exec[bpf.NativeEndian](p.prog, seccomp.DataAsBPFInput(&data, buf))
	if err != nil {
		p.t.Fatalf("executing seccomp program: %v", err)
	}
	return linux.BPFAction(ret) == linux.SECCOMP_RET_ALLOW
}

func TestAMDProxyRules(t *testing.T) {
	plat := testPlatforms(t)[0]
	base := Options{Platform: plat}
	baseRules, _ := Rules(base)
	for _, caps := range amdconf.PopularCapabilitySets() {
		for _, userQ := range []bool{false, true} {
			opt := Options{Platform: plat, AMDProxy: true, AMDProxyCaps: caps, AMDProxyUserQ: userQ}
			rules, _ := Rules(opt)
			for _, sysno := range []uintptr{unix.SYS_IOCTL, unix.SYS_MREMAP} {
				if !rules.Has(sysno) {
					t.Errorf("caps %v, userQ %v: no rule for syscall %d", caps, userQ, sysno)
				}
			}
			if rules.Size() < baseRules.Size() {
				t.Errorf("caps %v, userQ %v: AMDProxy removed rules (%d < %d)", caps, userQ, rules.Size(), baseRules.Size())
			}
		}
	}
	// AMDProxyCaps and AMDProxyUserQ have no effect without AMDProxy.
	disabled, _ := Rules(Options{Platform: plat, AMDProxyCaps: amdconf.SupportedDriverCaps, AMDProxyUserQ: true})
	if got, want := disabled.String(), baseRules.String(); got != want {
		t.Errorf("rules with AMDProxy disabled differ from base rules:\ngot  %s\nwant %s", got, want)
	}
}

func TestAMDProxyWarnings(t *testing.T) {
	if slices.Contains(Warnings(Options{}), amdProxyWarning) {
		t.Errorf("Warnings() without AMDProxy contains %q", amdProxyWarning)
	}
	if !slices.Contains(Warnings(Options{AMDProxy: true}), amdProxyWarning) {
		t.Errorf("Warnings() with AMDProxy does not contain %q", amdProxyWarning)
	}
}

func TestAMDProxyConfigKey(t *testing.T) {
	plat := testPlatforms(t)[0]
	keys := make(map[string]Options)
	add := func(opt Options) {
		t.Helper()
		key := opt.ConfigKey()
		if prev, ok := keys[key]; ok {
			t.Errorf("options %+v and %+v have the same ConfigKey %q", prev, opt, key)
		}
		keys[key] = opt
	}
	add(Options{Platform: plat})
	for _, caps := range amdconf.PopularCapabilitySets() {
		for _, userQ := range []bool{false, true} {
			add(Options{Platform: plat, AMDProxy: true, AMDProxyCaps: caps, AMDProxyUserQ: userQ})
		}
	}
}

func TestAMDProxyPrecompiledOptions(t *testing.T) {
	opts, err := optionsToPrecompile()
	if err != nil {
		t.Fatalf("optionsToPrecompile: %v", err)
	}
	keys := make(map[string]struct{}, len(opts))
	type amdConfig struct {
		caps  amdconf.DriverCaps
		userQ bool
	}
	amdConfigs := make(map[amdConfig]struct{})
	for _, opt := range opts {
		key := opt.ConfigKey()
		if _, ok := keys[key]; ok {
			t.Errorf("duplicate precompiled ConfigKey %q", key)
		}
		keys[key] = struct{}{}
		if !opt.AMDProxy {
			if opt.AMDProxyCaps != 0 || opt.AMDProxyUserQ {
				t.Errorf("AMDProxy disabled with caps %v, userQ %v: %q", opt.AMDProxyCaps, opt.AMDProxyUserQ, key)
			}
			continue
		}
		if opt.NVProxy || opt.TPUProxy {
			t.Errorf("AMDProxy precompiled together with NVProxy or TPUProxy: %q", key)
		}
		if opt.HostFS != HostFSNone && opt.HostFS != HostFSReadWrite {
			t.Errorf("AMDProxy precompiled with HostFS %v: %q", opt.HostFS, key)
		}
		amdConfigs[amdConfig{opt.AMDProxyCaps, opt.AMDProxyUserQ}] = struct{}{}
	}
	for _, caps := range amdconf.PopularCapabilitySets() {
		for _, userQ := range []bool{false, true} {
			if _, ok := amdConfigs[amdConfig{caps, userQ}]; !ok {
				t.Errorf("AMDProxy with caps %v, userQ %v is not precompiled", caps, userQ)
			}
		}
	}
}

// platformAllowsAllIoctls returns true if plat's own seccomp rules allow
// every host ioctl(2), so that the amdproxy ioctl rules cannot narrow them.
// slimvm allows every ioctl for its VM monitor (see
// pkg/sentry/platform/slimvm/filters_amd64.go); the other platforms only
// allow the ioctls that they use.
func platformAllowsAllIoctls(plat platform.SeccompInfo) bool {
	return plat.ConfigKey() == "slimvm"
}

// mremapMirror is the mremap(2) issued by amdproxy's userptr mirror
// (mirror_unsafe.go:hostRemapFixed).
var mremapMirror = []uintptr{0x7f0000000000, 0, 0x1000, linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED, 0x7f1000000000, 0}

// amdIoctlExpectation is whether a sentry program permits an amdproxy ioctl.
type amdIoctlExpectation struct {
	name string
	cmd  uint32
	want bool
}

// amdIoctlExpectations returns the expected ioctl gating of a sentry program
// with AMDProxy enabled with caps and userQ, on a platform that restricts
// ioctls.
func amdIoctlExpectations(caps amdconf.DriverCaps, userQ bool) []amdIoctlExpectation {
	const (
		submit = amdconf.CapCompute | amdconf.CapGraphics | amdconf.CapVideo
		uq     = amdconf.CapCompute | amdconf.CapGraphics
		smi    = amdconf.CapUtility | amdconf.CapProfiling
	)
	return []amdIoctlExpectation{
		// Queries are permitted with any capability.
		{"AMDKFD_IOC_GET_VERSION", amdgpu.AMDKFD_IOC_GET_VERSION, true},
		{"DRM_IOCTL_AMDGPU_INFO", amdgpu.DRM_IOCTL_AMDGPU_INFO, true},
		{"DRM_IOCTL_VERSION", amdgpu.DRM_IOCTL_VERSION, true},
		// Capability-gated ioctls.
		{"AMDKFD_IOC_CREATE_PROCESS", amdgpu.AMDKFD_IOC_CREATE_PROCESS, caps&amdconf.CapCompute != 0},
		{"AMDKFD_IOC_SET_MEMORY_POLICY", amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY, caps&amdconf.CapCompute != 0},
		{"AMDKFD_IOC_SET_TRAP_HANDLER", amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER, caps&amdconf.CapCompute != 0},
		{"AMDKFD_IOC_CREATE_EVENT", amdgpu.AMDKFD_IOC_CREATE_EVENT, caps&amdconf.CapCompute != 0},
		{"AMDKFD_IOC_ACQUIRE_VM", amdgpu.AMDKFD_IOC_ACQUIRE_VM, caps&amdconf.CapCompute != 0},
		{"DMA_BUF_IOCTL_SYNC", amdgpu.DMA_BUF_IOCTL_SYNC, caps&submit != 0},
		{"DRM_IOCTL_AMDGPU_CTX", amdgpu.DRM_IOCTL_AMDGPU_CTX, caps&submit != 0},
		{"DRM_IOCTL_AMDGPU_GEM_MMAP", amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, caps&submit != 0},
		{"AMDKFD_IOC_CREATE_QUEUE", amdgpu.AMDKFD_IOC_CREATE_QUEUE, caps&amdconf.CapCompute != 0},
		{"AMDKFD_IOC_ALLOC_MEMORY_OF_GPU", amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, caps&amdconf.CapCompute != 0},
		{"AMDKFD_IOC_SMI_EVENTS", amdgpu.AMDKFD_IOC_SMI_EVENTS, caps&smi != 0},
		{"AMDKFD_IOC_PROFILER", amdgpu.AMDKFD_IOC_PROFILER, caps&amdconf.CapProfiling != 0},
		{"DRM_IOCTL_AMDGPU_GEM_CREATE", amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, caps&submit != 0},
		{"DRM_IOCTL_AMDGPU_CS", amdgpu.DRM_IOCTL_AMDGPU_CS, caps&submit != 0},
		{"DRM_IOCTL_AMDGPU_GEM_USERPTR", amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, caps&submit != 0},
		{"DRM_IOCTL_SYNCOBJ_CREATE", amdgpu.DRM_IOCTL_SYNCOBJ_CREATE, caps&submit != 0},
		{"DRM_IOCTL_AMDGPU_USERQ", amdgpu.DRM_IOCTL_AMDGPU_USERQ, userQ && caps&uq != 0},
		{"DRM_IOCTL_AMDGPU_USERQ_SIGNAL", amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, userQ && caps&uq != 0},
		// Never permitted.
		{"AMDKFD_IOC_SVM", amdgpu.AMDKFD_IOC_SVM, false},
		{"AMDKFD_IOC_DBG_TRAP", amdgpu.AMDKFD_IOC_DBG_TRAP, false},
		{"AMDKFD_IOC_CRIU_OP", amdgpu.AMDKFD_IOC_CRIU_OP, false},
	}
}

// TestAMDProxySentryProgram builds the complete sentry seccomp program with
// AMDProxy enabled, alone and together with other options, for every
// precompiled platform, and checks that the amdproxy rules take effect
// without affecting the base filters.
//
// amdproxy's live handlers are checked against the complete program by
// TestAMDProxyHandlersAgainstSentryBPF (and every other amdproxy test) in
// pkg/sentry/devices/amdproxy/sentry_seccomp_test.go, which can drive
// amdproxy's unexported mock host.
func TestAMDProxySentryProgram(t *testing.T) {
	ioctlChecked := 0
	for _, plat := range testPlatforms(t) {
		key := plat.ConfigKey()
		base := buildSentryProgram(t, Options{Platform: plat})
		allowsAll := platformAllowsAllIoctls(plat)
		// Document each platform's base ioctl rule explicitly, so that a
		// platform that starts (or stops) allowing every ioctl is noticed.
		if got := base.allowed(unix.SYS_IOCTL, 3, uintptr(amdgpu.AMDKFD_IOC_GET_VERSION)); got != allowsAll {
			t.Errorf("%s: base program allows AMDKFD_IOC_GET_VERSION = %v, want %v", key, got, allowsAll)
		}
		if !allowsAll {
			ioctlChecked++
			for _, e := range amdIoctlExpectations(amdconf.SupportedDriverCaps, true) {
				if base.allowed(unix.SYS_IOCTL, 3, uintptr(e.cmd)) {
					t.Errorf("%s: base program allows %s", key, e.name)
				}
			}
		}
		// The base program never allows the userptr mirror's mremap.
		if base.allowed(unix.SYS_MREMAP, mremapMirror...) {
			t.Errorf("%s: base program allows mremap(old_size=0, MREMAP_MAYMOVE|MREMAP_FIXED)", key)
		}

		type config struct {
			caps  amdconf.DriverCaps
			userQ bool
			extra func(*Options)
		}
		for _, c := range []config{
			{caps: amdconf.CapUtility},
			{caps: amdconf.CapUtility, userQ: true},
			{caps: amdconf.DefaultDriverCaps},
			{caps: amdconf.DefaultDriverCaps, userQ: true},
			{caps: amdconf.SupportedDriverCaps},
			{caps: amdconf.SupportedDriverCaps, userQ: true},
			{caps: amdconf.AllContainerDriverCaps, extra: func(o *Options) {
				o.RDMAProxy = true
				o.HostFS = HostFSReadWrite
				o.HostNetwork = true
			}},
		} {
			opt := Options{Platform: plat, AMDProxy: true, AMDProxyCaps: c.caps, AMDProxyUserQ: c.userQ}
			if c.extra != nil {
				c.extra(&opt)
			}
			p := buildSentryProgram(t, opt)
			key := opt.ConfigKey()
			if allowsAll {
				// The platform's ioctl rule permits every ioctl, including
				// ones that amdproxy never forwards; amdproxy's in-sentry
				// dispatcher is the only ioctl enforcement.
				for _, cmd := range []uint32{amdgpu.AMDKFD_IOC_GET_VERSION, amdgpu.AMDKFD_IOC_SVM, amdgpu.AMDKFD_IOC_PROFILER} {
					if !p.allowed(unix.SYS_IOCTL, 3, uintptr(cmd)) {
						t.Errorf("%s: ioctl %#x is not allowed on a platform that allows every ioctl", key, cmd)
					}
				}
			} else {
				for _, e := range amdIoctlExpectations(c.caps, c.userQ) {
					if got := p.allowed(unix.SYS_IOCTL, 3, uintptr(e.cmd)); got != e.want {
						t.Errorf("%s: %s allowed = %v, want %v", key, e.name, got, e.want)
					}
				}
				// Host FDs are non-negative.
				if p.allowed(unix.SYS_IOCTL, ^uintptr(0), uintptr(amdgpu.AMDKFD_IOC_GET_VERSION)) {
					t.Errorf("%s: AMDKFD_IOC_GET_VERSION on FD -1 is allowed", key)
				}
			}
			const submit = amdconf.CapCompute | amdconf.CapGraphics | amdconf.CapVideo
			if got, want := p.allowed(unix.SYS_MREMAP, mremapMirror...), c.caps&submit != 0; got != want {
				t.Errorf("%s: mremap(old_size=0, MREMAP_MAYMOVE|MREMAP_FIXED) allowed = %v, want %v", key, got, want)
			}
			// Only the mirror's form of mremap is added.
			if p.allowed(unix.SYS_MREMAP, 0x7f0000000000, 0x1000, 0x1000, linux.MREMAP_MAYMOVE|linux.MREMAP_FIXED, 0x7f1000000000, 0) &&
				!base.allowed(unix.SYS_MREMAP, 0x7f0000000000, 0x1000, 0x1000, linux.MREMAP_MAYMOVE|linux.MREMAP_FIXED, 0x7f1000000000, 0) {
				t.Errorf("%s: mremap(old_size!=0, MREMAP_MAYMOVE|MREMAP_FIXED) is allowed", key)
			}
			// Base rules are unaffected.
			if !p.allowed(unix.SYS_FUTEX, 0, linux.FUTEX_WAKE|linux.FUTEX_PRIVATE_FLAG, 1, 0, 0, 0) {
				t.Errorf("%s: futex(FUTEX_WAKE_PRIVATE) is not allowed", key)
			}
			if p.allowed(unix.SYS_EXECVE) {
				t.Errorf("%s: execve is allowed", key)
			}
		}
	}
	if ioctlChecked == 0 {
		t.Errorf("no platform restricts ioctls; amdproxy ioctl gating was not checked")
	}
}
