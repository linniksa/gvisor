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

package amdproxy_test

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/bpf"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	_ "gvisor.dev/gvisor/pkg/sentry/platform/platforms" // Register platforms.
	"gvisor.dev/gvisor/runsc/boot/filter/config"
)

// These tests check amdproxy's live KFD and DRM handlers against the
// sentry's complete seccomp program (base, platform and amdproxy rules, as
// built by runsc/boot/filter/config and installed by runsc/boot/loader.go),
// on systrap, a platform whose own rules allow no ioctls that amdproxy
// forwards. They live in the amdproxy package rather than in
// runsc/boot/filter/config because they drive amdproxy's unexported mock host
// and test environment.

// sentryConfig is an amdproxy seccomp configuration.
type sentryConfig struct {
	caps  amdconf.DriverCaps
	userQ bool
}

// sentryChecks counts the host syscalls checked against a configuration's
// program.
type sentryChecks struct {
	ioctls, mremaps, reads, writes, closes, clockGettimes int
}

var (
	sentryMu       sync.Mutex
	sentryPrograms = map[sentryConfig]bpf.Program{}
	sentryCounts   = map[sentryConfig]*sentryChecks{}
)

// TestMain checks every host ioctl, mremap, read, write, close and
// clock_gettime issued by every test in this
// package (including the internal ones, which cover the handlers'
// semantics) against the complete sentry seccomp program.
func TestMain(m *testing.M) {
	amdproxy.SetSentryFilterForTest(sentryChecker)
	os.Exit(m.Run())
}

// strictPlatform returns systrap's seccomp information.
func strictPlatform(t *testing.T) platform.SeccompInfo {
	t.Helper()
	c, err := platform.Lookup("systrap")
	if err != nil {
		t.Fatalf("platform.Lookup(systrap): %v", err)
	}
	infos := c.PrecompiledSeccompInfo()
	if len(infos) == 0 {
		t.Fatalf("systrap has no precompiled seccomp information")
	}
	return infos[0]
}

// sentryProgram returns the sentry's complete seccomp program on systrap
// with amdproxy enabled with c.
func sentryProgram(t *testing.T, c sentryConfig) bpf.Program {
	t.Helper()
	sentryMu.Lock()
	defer sentryMu.Unlock()
	if prog, ok := sentryPrograms[c]; ok {
		return prog
	}
	opt := config.Options{Platform: strictPlatform(t), AMDProxy: true, AMDProxyCaps: c.caps, AMDProxyUserQ: c.userQ}
	rules, denyRules := config.Rules(opt)
	p := &seccomp.Program{
		RuleSets: []seccomp.RuleSet{
			{Rules: denyRules.Copy()},
			{Rules: rules.Copy(), Action: seccomp.Allow},
		},
		Options: config.SeccompOptions(opt),
	}
	insns, _, err := p.Build()
	if err != nil {
		t.Fatalf("building seccomp program for %s: %v", opt.ConfigKey(), err)
	}
	prog, err := bpf.Compile(insns, true /* optimize */)
	if err != nil {
		t.Fatalf("compiling seccomp program for %s: %v", opt.ConfigKey(), err)
	}
	sentryPrograms[c] = prog
	return prog
}

// sentryChecker returns a checker for the sentry's complete seccomp program
// with amdproxy enabled with caps and userQ, which counts the syscalls that
// it checks.
func sentryChecker(t *testing.T, caps amdconf.DriverCaps, userQ bool) func(sysno uintptr, args ...uintptr) bool {
	c := sentryConfig{caps, userQ}
	prog := sentryProgram(t, c)
	return func(sysno uintptr, args ...uintptr) bool {
		data := linux.SeccompData{Nr: int32(sysno), Arch: seccomp.LINUX_AUDIT_ARCH}
		for i, a := range args {
			data.Args[i] = uint64(a)
		}
		buf := make([]byte, data.SizeBytes())
		ret, err := bpf.Exec[bpf.NativeEndian](prog, seccomp.DataAsBPFInput(&data, buf))
		if err != nil {
			t.Errorf("executing seccomp program: %v", err)
			return false
		}
		sentryMu.Lock()
		n := sentryCounts[c]
		if n == nil {
			n = &sentryChecks{}
			sentryCounts[c] = n
		}
		switch sysno {
		case unix.SYS_IOCTL:
			n.ioctls++
		case unix.SYS_MREMAP:
			n.mremaps++
		case unix.SYS_READ:
			n.reads++
		case unix.SYS_WRITE:
			n.writes++
		case unix.SYS_CLOSE:
			n.closes++
		case unix.SYS_CLOCK_GETTIME:
			n.clockGettimes++
		}
		sentryMu.Unlock()
		return linux.BPFAction(ret) == linux.SECCOMP_RET_ALLOW
	}
}

func sentryCountsOf(c sentryConfig) sentryChecks {
	sentryMu.Lock()
	defer sentryMu.Unlock()
	if n := sentryCounts[c]; n != nil {
		return *n
	}
	return sentryChecks{}
}

func TestAMDProxyHandlersAgainstSentryBPF(t *testing.T) {
	// The platform must restrict ioctls; otherwise this test checks nothing.
	prog := sentryProgram(t, sentryConfig{caps: amdconf.CapUtility})
	data := linux.SeccompData{Nr: unix.SYS_IOCTL, Arch: seccomp.LINUX_AUDIT_ARCH, Args: [6]uint64{3, 0xdead}}
	buf := make([]byte, data.SizeBytes())
	if ret, err := bpf.Exec[bpf.NativeEndian](prog, seccomp.DataAsBPFInput(&data, buf)); err != nil || linux.BPFAction(ret) == linux.SECCOMP_RET_ALLOW {
		t.Fatalf("systrap sentry program allows arbitrary ioctls (%#x, %v)", ret, err)
	}

	const submit = amdconf.CapCompute | amdconf.CapGraphics | amdconf.CapVideo
	for _, c := range []sentryConfig{
		{amdconf.CapUtility, false},
		{amdconf.DefaultDriverCaps, false},
		{amdconf.SupportedDriverCaps, false},
		{amdconf.SupportedDriverCaps, true},
	} {
		t.Run(fmt.Sprintf("caps=%v,userQ=%t", c.caps, c.userQ), func(t *testing.T) {
			before := sentryCountsOf(c)
			amdproxy.RunSentrySeccompScenarioForTest(t, c.caps, c.userQ)
			after := sentryCountsOf(c)
			for _, c := range []struct {
				name          string
				before, after int
			}{
				{"ioctl", before.ioctls, after.ioctls},
				{"close", before.closes, after.closes},
				// SMI event FDs, which every configuration here can
				// create, read and write their host FDs.
				{"read", before.reads, after.reads},
				{"write", before.writes, after.writes},
			} {
				if c.after == c.before {
					t.Errorf("no host %s syscalls were checked", c.name)
				}
			}
			// Submit scenarios exercise host-clock deadlines through DRM waits.
			if got, want := after.clockGettimes > before.clockGettimes, c.caps&submit != 0; got != want {
				t.Errorf("host clock_gettime exercised = %v, want %v", got, want)
			}
			// Userptr BOs, whose guest memory is mirrored with mremap(2),
			// can only be created with a submit capability.
			if c.caps&submit != 0 && after.mremaps == before.mremaps {
				t.Errorf("no userptr mirror mremaps were checked")
			}
			if c.caps&submit == 0 && after.mremaps != before.mremaps {
				t.Errorf("%d userptr mirror mremaps without a submit capability", after.mremaps-before.mremaps)
			}
			t.Logf("checked %d host ioctls, %d mremaps, %d reads, %d writes, %d closes and %d clock_gettimes",
				after.ioctls-before.ioctls, after.mremaps-before.mremaps, after.reads-before.reads,
				after.writes-before.writes, after.closes-before.closes, after.clockGettimes-before.clockGettimes)
		})
	}
}
