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
	"testing"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/context"
	gerrors "gvisor.dev/gvisor/pkg/errors"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// TestRegisterRejectsEmptyCaps calls Register directly (rather than through
// newTestEnv, which defaults an empty capability set) to check that an empty
// capability set is rejected before any device is registered.
func TestRegisterRejectsEmptyCaps(t *testing.T) {
	ctx := context.Background()
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	host := newMockHost(t, &eventLog{})
	if _, err := Register(vfsObj, &Options{HostSettings: testSettings(), DriverCaps: 0, HostOps: host}); err == nil {
		t.Fatalf("Register with an empty capability set succeeded")
	}
	if DeviceInfoFromVFS(vfsObj) != nil {
		t.Errorf("Register with an empty capability set registered /dev/kfd")
	}
	vfsObj.ForEachDevice(func(pathname string, kind vfs.DeviceKind, major, minor uint32, perms uint16) error {
		t.Errorf("Register with an empty capability set registered device %q", pathname)
		return nil
	})
}

// TestGetClockCountersClockDomain checks that only FDs with CapProfiling
// observe the host's CLOCK_MONOTONIC_RAW through
// AMDKFD_IOC_GET_CLOCK_COUNTERS.
func TestGetClockCountersClockDomain(t *testing.T) {
	const guestNow = 42_000_000_123
	for _, test := range []struct {
		name       string
		caps       amdconf.DriverCaps
		guestClock int64
		wantSys    uint64
		wantFreq   uint64
	}{
		{"profiling", amdconf.DefaultDriverCaps | amdconf.CapProfiling, guestNow, mockHostRawClock, mockHostRawClockFreq},
		{"profiling only", amdconf.CapProfiling, guestNow, mockHostRawClock, mockHostRawClockFreq},
		{"default", amdconf.DefaultDriverCaps, guestNow, guestNow, 1_000_000_000},
		{"utility", amdconf.CapUtility, guestNow, guestNow, 1_000_000_000},
		{"negative guest clock", amdconf.CapCompute, -5, 0, 1_000_000_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := newTestEnv(t, envOpts{caps: test.caps})
			e.guestClock = test.guestClock
			_, kfd := e.openKFD()
			before := e.hostCalls()
			clk := amdgpu.KFDGetClockCountersArgs{GPUID: gpuA}
			expectErr(t, "GET_CLOCK_COUNTERS", e.ioctl(kfd, amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS, &clk), nil)
			if got := e.hostCalls() - before; got != 1 {
				t.Errorf("GET_CLOCK_COUNTERS issued %d host ioctls, want 1", got)
			}
			if clk.GPUClockCounter != 5 || clk.CPUClockCounter != 6 {
				t.Errorf("GET_CLOCK_COUNTERS: GPU/CPU counters = %d/%d, want 5/6", clk.GPUClockCounter, clk.CPUClockCounter)
			}
			if clk.SystemClockCounter != test.wantSys || clk.SystemClockFreq != test.wantFreq {
				t.Errorf("GET_CLOCK_COUNTERS: system clock = %d @ %d Hz, want %d @ %d Hz", clk.SystemClockCounter, clk.SystemClockFreq, test.wantSys, test.wantFreq)
			}
			if clk.GPUID != gpuA {
				t.Errorf("GET_CLOCK_COUNTERS: gpu_id = %#x, want %#x", clk.GPUID, gpuA)
			}
		})
	}
}

// newPolicyEnv returns a testEnv whose devices are opened via the (mock)
// device gofer with sandbox-wide capabilities caps.
func newPolicyEnv(t *testing.T, caps amdconf.DriverCaps) *testEnv {
	t.Helper()
	e := newTestEnv(t, envOpts{caps: caps})
	e.amdp.useDevGofer = true
	return e
}

// openAs opens device major:minor on behalf of container name.
func (e *testEnv) openAs(name string, major, minor uint32) (*vfs.FileDescription, error) {
	e.host.mu.Lock()
	e.host.containerName = name
	e.host.mu.Unlock()
	return e.open(major, minor)
}

// openAsInstalled is openAs, but installs the file in the guest FD table and
// fails the test on error.
func (e *testEnv) openAsInstalled(name string, major, minor uint32) *vfs.FileDescription {
	e.t.Helper()
	f, err := e.openAs(name, major, minor)
	if err != nil {
		e.t.Fatalf("open %d:%d as %q: %v", major, minor, name, err)
	}
	e.install(f)
	f.DecRef(e.ctx)
	return f
}

func TestSetContainerPolicyValidation(t *testing.T) {
	e := newPolicyEnv(t, amdconf.DefaultDriverCaps|amdconf.CapGraphics)
	for _, test := range []struct {
		name   string
		cname  string
		policy ContainerPolicy
		ok     bool
	}{
		{"valid", "c", ContainerPolicy{DriverCaps: amdconf.CapCompute, RenderMinors: []uint32{minorA}}, true},
		{"duplicate minors", "c", ContainerPolicy{DriverCaps: amdconf.CapCompute, RenderMinors: []uint32{minorB, minorA, minorB}}, true},
		{"ceiling", "c", ContainerPolicy{DriverCaps: amdconf.DefaultDriverCaps | amdconf.CapGraphics, RenderMinors: []uint32{minorA}}, true},
		{"no name", "", ContainerPolicy{DriverCaps: amdconf.CapCompute, RenderMinors: []uint32{minorA}}, false},
		{"no caps", "c", ContainerPolicy{RenderMinors: []uint32{minorA}}, false},
		{"caps above ceiling", "c", ContainerPolicy{DriverCaps: amdconf.CapCompute | amdconf.CapProfiling, RenderMinors: []uint32{minorA}}, false},
		{"no GPUs", "c", ContainerPolicy{DriverCaps: amdconf.CapCompute}, false},
		{"unregistered GPU", "c", ContainerPolicy{DriverCaps: amdconf.CapCompute, RenderMinors: []uint32{minorA, minorHidden}}, false},
	} {
		if err := e.info.SetContainerPolicy(test.cname, test.policy); (err == nil) != test.ok {
			t.Errorf("%s: SetContainerPolicy() = %v, want success %t", test.name, err, test.ok)
		}
		e.info.RemoveContainerPolicy(test.cname)
	}
	var nilInfo *DeviceInfo
	if err := nilInfo.SetContainerPolicy("c", ContainerPolicy{DriverCaps: amdconf.CapCompute, RenderMinors: []uint32{minorA}}); err == nil {
		t.Errorf("SetContainerPolicy on nil DeviceInfo succeeded")
	}
	if err := (&DeviceInfo{}).SetContainerPolicy("c", ContainerPolicy{DriverCaps: amdconf.CapCompute, RenderMinors: []uint32{minorA}}); err == nil {
		t.Errorf("SetContainerPolicy on unregistered DeviceInfo succeeded")
	}
	// RemoveContainerPolicy is a no-op in these cases.
	nilInfo.RemoveContainerPolicy("c")
	(&DeviceInfo{}).RemoveContainerPolicy("c")
	e.info.RemoveContainerPolicy("")
}

// TestSetContainerPolicyDuplicateName checks that a container name may have
// at most one active policy, so that two live containers can never share one.
func TestSetContainerPolicyDuplicateName(t *testing.T) {
	e := newPolicyEnv(t, amdconf.DefaultDriverCaps)
	first := ContainerPolicy{DriverCaps: amdconf.CapCompute, RenderMinors: []uint32{minorA}}
	second := ContainerPolicy{DriverCaps: amdconf.DefaultDriverCaps, RenderMinors: []uint32{minorA, minorB}}
	if err := e.info.SetContainerPolicy("worker", first); err != nil {
		t.Fatalf("SetContainerPolicy(worker): %v", err)
	}
	if err := e.info.SetContainerPolicy("worker", second); err == nil {
		t.Fatalf("duplicate SetContainerPolicy(worker) succeeded")
	}
	// The rejected policy did not replace the active one.
	kfd := e.openAsInstalled("worker", e.info.KFDMajor, 0)
	if fd := kfdOf(kfd); fd.caps != amdconf.CapCompute || len(fd.gpusByID) != 1 {
		t.Errorf("worker kfdFD: caps %v, %d GPUs; want %v, 1 GPU", fd.caps, len(fd.gpusByID), amdconf.CapCompute)
	}
	// Other names are unaffected.
	if err := e.info.SetContainerPolicy("other", second); err != nil {
		t.Errorf("SetContainerPolicy(other): %v", err)
	}
	e.info.RemoveContainerPolicy("worker")
	if err := e.info.SetContainerPolicy("worker", second); err != nil {
		t.Errorf("SetContainerPolicy(worker) after RemoveContainerPolicy: %v", err)
	}
}

// TestContainerPolicyFailsClosed checks that, with the device gofer, only
// containers with a policy can open devices, and that the policy check
// precedes every host ioctl.
func TestContainerPolicyFailsClosed(t *testing.T) {
	e := newPolicyEnv(t, amdconf.DefaultDriverCaps)
	// Make the primary context busy, so that a further open would issue
	// AMDKFD_IOC_CREATE_PROCESS if the policy were checked too late.
	if err := e.info.SetContainerPolicy("root", ContainerPolicy{DriverCaps: amdconf.DefaultDriverCaps, RenderMinors: []uint32{minorA}}); err != nil {
		t.Fatalf("SetContainerPolicy: %v", err)
	}
	e.openAsInstalled("root", e.info.KFDMajor, 0)

	for _, name := range []string{"", "sidecar"} {
		before := e.hostCalls()
		if _, err := e.openAs(name, e.info.KFDMajor, 0); !linuxerr.Equals(linuxerr.EACCES, err) {
			t.Errorf("open /dev/kfd as %q: got %v, want EACCES", name, err)
		}
		if _, err := e.openAs(name, amdgpu.DRMMajor, minorA); !linuxerr.Equals(linuxerr.EACCES, err) {
			t.Errorf("open renderD%d as %q: got %v, want EACCES", minorA, name, err)
		}
		if after := e.hostCalls(); after != before {
			t.Errorf("denied opens as %q issued %d host ioctls", name, after-before)
		}
	}
	// Denied opens close their host FDs.
	if got := e.host.numFiles(); got != 1 {
		t.Errorf("mock host has %d open files, want 1", got)
	}

	// Removing a policy denies later opens.
	e.info.RemoveContainerPolicy("root")
	if _, err := e.openAs("root", amdgpu.DRMMajor, minorA); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("open renderD%d after RemoveContainerPolicy: got %v, want EACCES", minorA, err)
	}
}

// TestContainerPolicyPerFD checks that each FD enforces the policy of the
// container on whose behalf it was opened, whether narrower or wider than
// that of other containers.
func TestContainerPolicyPerFD(t *testing.T) {
	e := newPolicyEnv(t, amdconf.DefaultDriverCaps|amdconf.CapGraphics)
	for name, policy := range map[string]ContainerPolicy{
		"root":  {DriverCaps: amdconf.CapUtility, RenderMinors: []uint32{minorA, minorB}},
		"child": {DriverCaps: amdconf.CapCompute | amdconf.CapUtility, RenderMinors: []uint32{minorA}},
	} {
		if err := e.info.SetContainerPolicy(name, policy); err != nil {
			t.Fatalf("SetContainerPolicy(%q): %v", name, err)
		}
	}

	// root: both GPUs, utility only.
	rootKFD := e.openAsInstalled("root", e.info.KFDMajor, 0)
	if fd := kfdOf(rootKFD); fd.caps != amdconf.CapUtility || len(fd.gpusByID) != 2 {
		t.Errorf("root kfdFD: caps %v, %d GPUs", fd.caps, len(fd.gpusByID))
	}
	for _, gpu := range []uint32{gpuA, gpuB} {
		mem := amdgpu.KFDGetAvailableMemoryArgs{GPUID: gpu}
		expectErr(t, "root AVAILABLE_MEMORY", e.ioctl(rootKFD, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &mem), nil)
	}
	e.expectDenied("root CREATE_QUEUE", rootKFD, amdgpu.AMDKFD_IOC_CREATE_QUEUE, &amdgpu.KFDCreateQueueArgs{GPUID: gpuA, RingSize: 4096}, linuxerr.EPERM)
	rootRender := e.openAsInstalled("root", amdgpu.DRMMajor, minorA)
	e.expectDenied("root GEM_CREATE", rootRender, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(4096, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0), linuxerr.EPERM)

	before := e.hostCalls()
	second, err := e.openAs("root", e.info.KFDMajor, 0)
	if second != nil {
		second.DecRef(e.ctx)
	}
	expectErr(t, "second root KFD open with a compute sandbox ceiling", err, linuxerr.EBUSY)
	if got := e.hostCalls() - before; got != 0 {
		t.Errorf("second root KFD open issued %d host ioctls, want 0", got)
	}

	// child: GPU A only, compute.
	childKFD := e.openAsInstalled("child", e.info.KFDMajor, 0)
	if !kfdOf(childKFD).isSecondary {
		t.Errorf("child kfdFD shares the primary KFD process with root")
	}
	e.createQueue(childKFD, gpuA)
	e.expectDenied("child AVAILABLE_MEMORY on GPU B", childKFD, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &amdgpu.KFDGetAvailableMemoryArgs{GPUID: gpuB}, linuxerr.EINVAL)
	if _, err := e.allocBO(childKFD, gpuB, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, 4096, 0); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Errorf("child ALLOC_MEMORY_OF_GPU on GPU B: got %v, want EINVAL", err)
	}
	if _, err := e.openAs("child", amdgpu.DRMMajor, minorB); !linuxerr.Equals(linuxerr.ENODEV, err) {
		t.Errorf("child open renderD%d: got %v, want ENODEV", minorB, err)
	}
	childRender := e.openAsInstalled("child", amdgpu.DRMMajor, minorA)
	e.gemCreate(childRender, 4096, amdgpu.AMDGPU_GEM_DOMAIN_GTT, 0)

	// A compute KFD can register a buffer offset on the utility render FD.
	render := drmOf(rootRender)
	if render.caps != amdconf.CapUtility {
		t.Fatalf("root render FD caps: got %v, want utility only", render.caps)
	}
	args := amdgpu.KFDAcquireVMArgs{DRMFD: uint32(e.install(rootRender)), GPUID: gpuA}
	if err := e.ioctl(childKFD, amdgpu.AMDKFD_IOC_ACQUIRE_VM, &args); err != nil {
		t.Fatalf("child ACQUIRE_VM with root render FD: %v", err)
	}
	length := uint64(hostarch.PageSize)
	bo := e.mustAllocBO(childKFD, gpuA, amdgpu.KFD_IOC_ALLOC_MEM_FLAGS_GTT, length, 0)
	if _, ok := e.amdp.LookupMMapOffset(render.id, minorA, bo.MmapOffset, length); !ok {
		t.Fatalf("missing KFD mmap token for root render FD at %#x", bo.MmapOffset)
	}
	opts := &memmap.MMapOpts{Offset: bo.MmapOffset, Length: length}
	expectErr(t, "root render ConfigureMMap", rootRender.ConfigureMMap(e.ctx, opts), linuxerr.EPERM)
	if opts.MappingIdentity != nil {
		opts.MappingIdentity.DecRef(e.ctx)
	}
	r := memmap.MappableRange{Start: bo.MmapOffset, End: bo.MmapOffset + length}
	ts, translateErr := render.Translate(e.ctx, r, r, hostarch.Read)
	var busErr *memmap.BusError
	if len(ts) != 0 || !errors.As(translateErr, &busErr) || !linuxerr.Equals(linuxerr.EPERM, busErr.Err) {
		t.Errorf("root render Translate: got %v, %v, want no translations and BusError with EPERM", ts, translateErr)
	}

	// Already open FDs keep their policy when policies change.
	e.info.RemoveContainerPolicy("child")
	e.createQueue(childKFD, gpuA)
	if _, err := e.openAs("child", e.info.KFDMajor, 0); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("open /dev/kfd after RemoveContainerPolicy: got %v, want EACCES", err)
	}
}

// TestSMIEventFDCaps checks that SMI event FDs enforce the capabilities of
// the kfdFD that created them.
func TestSMIEventFDCaps(t *testing.T) {
	e := newPolicyEnv(t, amdconf.CapUtility|amdconf.CapProfiling)
	for name, caps := range map[string]amdconf.DriverCaps{
		"utility":   amdconf.CapUtility,
		"profiling": amdconf.CapProfiling,
	} {
		if err := e.info.SetContainerPolicy(name, ContainerPolicy{DriverCaps: caps, RenderMinors: []uint32{minorA}}); err != nil {
			t.Fatalf("SetContainerPolicy(%q): %v", name, err)
		}
	}
	mask := make([]byte, 8)
	hostarch.ByteOrder.PutUint64(mask, amdgpu.KFD_SMI_EVENT_MASK_FROM_INDEX(amdgpu.KFD_SMI_EVENT_ALL_PROCESS))
	for name, want := range map[string]*gerrors.Error{"utility": linuxerr.EPERM, "profiling": nil} {
		kfd, err := e.openAs(name, e.info.KFDMajor, 0)
		if err != nil {
			t.Fatalf("%s: open KFD: %v", name, err)
		}
		args := amdgpu.KFDSMIEventsArgs{GPUID: gpuA}
		err = e.ioctl(kfd, amdgpu.AMDKFD_IOC_SMI_EVENTS, &args)
		kfd.DecRef(e.ctx)
		if err != nil {
			t.Fatalf("%s: SMI_EVENTS: %v", name, err)
		}
		_, err = e.fileAt(int32(args.AnonFD)).Write(e.ctx, usermem.BytesIOSequence(mask), vfs.WriteOptions{})
		expectErr(t, name+": write ALL_PROCESS", err, want)
	}
}
