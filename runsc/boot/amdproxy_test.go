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

package boot

import (
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	gerrors "gvisor.dev/gvisor/pkg/errors"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/rdma"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/sys"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
	"gvisor.dev/gvisor/runsc/cmd/sandboxsetup"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/specutils"
)

const (
	amdTestGPU0   = 0x1001 // gpu_id of renderD128
	amdTestGPU1   = 0x1002 // gpu_id of renderD129
	amdTestMinor0 = 128
	amdTestMinor1 = 129
)

// amdTestHostSettings returns a synthetic snapshot of a host with a CPU
// node and two GPUs (renderD128 and renderD129), linked to the CPU by IO
// links and to each other by P2P links.
func amdTestHostSettings() *amdconf.HostSettings {
	link := func(index, from, to uint32, typ uint32) amdconf.KFDIOLinkSnapshot {
		return amdconf.KFDIOLinkSnapshot{
			Index:      index,
			HostIndex:  index,
			Type:       typ,
			NodeFrom:   from,
			NodeTo:     to,
			Properties: fmt.Sprintf("type %d\nnode_from %d\nnode_to %d\nweight 20\n", typ, from, to),
		}
	}
	gpuNode := func(index, gpuID uint32, minor int32) amdconf.KFDNodeSnapshot {
		return amdconf.KFDNodeSnapshot{
			Index:          index,
			HostIndex:      index,
			GPUID:          gpuID,
			Name:           "gfx1151\n",
			Properties:     fmt.Sprintf("cpu_cores_count 0\nsimd_count 80\nio_links_count 1\np2p_links_count 1\ndrm_render_minor %d\n", minor),
			DRMRenderMinor: minor,
			MemBanks:       []amdconf.KFDMemBankSnapshot{{Index: 0, Properties: "heap_type 1\nsize_in_bytes 536870912\n"}},
			IOLinks:        []amdconf.KFDIOLinkSnapshot{link(0, index, 0, 2)},
			P2PLinks:       []amdconf.KFDIOLinkSnapshot{link(0, index, 3-index, 11)},
		}
	}
	gpu := func(gpuID, node, minor uint32, slot, path string) amdconf.GPUInfo {
		return amdconf.GPUInfo{
			GPUID:            gpuID,
			NodeIndex:        node,
			HostNodeIndex:    node,
			RenderMinor:      minor,
			GfxTargetVersion: 110501,
			GfxTarget:        "gfx1151",
			Supported:        true,
			PCISlot:          slot,
			PCIPath:          path,
			VendorID:         0x1002,
			DeviceID:         0x1586,
		}
	}
	return &amdconf.HostSettings{
		KFDVersion:       amdconf.KFDABIVersion{Major: 1, Minor: 23},
		HasCreateProcess: true,
		UserQueueParam:   amdconf.UserQueueParamAuto,
		Topology: amdconf.KFDTopologySnapshot{
			GenerationID:     "1\n",
			SystemProperties: "platform_oem 0\nnum_nodes 3\n",
			NumNodes:         3,
			HostNumNodes:     3,
			Nodes: []amdconf.KFDNodeSnapshot{
				{
					Index:      0,
					Name:       "\n",
					Properties: "cpu_cores_count 16\nsimd_count 0\nio_links_count 2\np2p_links_count 0\n",
					IOLinks:    []amdconf.KFDIOLinkSnapshot{link(0, 0, 1, 2), link(1, 0, 2, 2)},
				},
				gpuNode(1, amdTestGPU0, amdTestMinor0),
				gpuNode(2, amdTestGPU1, amdTestMinor1),
			},
		},
		GPUs: []amdconf.GPUInfo{
			gpu(amdTestGPU0, 1, amdTestMinor0, "0000:c3:00.0", "devices/pci0000:00/0000:00:08.1/0000:c3:00.0"),
			gpu(amdTestGPU1, 2, amdTestMinor1, "0000:c4:00.0", "devices/pci0000:00/0000:00:08.2/0000:c4:00.0"),
		},
	}
}

// amdTestSpec returns the spec of a container requesting AMD GPU driver
// capabilities caps (if not empty) and listing the given devices.
func amdTestSpec(caps string, devices ...string) *specs.Spec {
	spec := &specs.Spec{Process: &specs.Process{}, Linux: &specs.Linux{}}
	if caps != "" {
		spec.Process.Env = []string{"AMD_DRIVER_CAPABILITIES=" + caps}
	}
	for _, d := range devices {
		spec.Linux.Devices = append(spec.Linux.Devices, specs.LinuxDevice{Path: d, Type: "c"})
	}
	return spec
}

// fakeAMDHost implements amdproxy.HostOps as a host whose every device open
// and ioctl succeeds. Opens are attributed to container, as the device gofer
// would attribute them.
type fakeAMDHost struct {
	t *testing.T

	mu        sync.Mutex
	container string
	fds       map[int32]string
	ioctls    []uint32
}

func newFakeAMDHost(t *testing.T) *fakeAMDHost {
	return &fakeAMDHost{t: t, fds: make(map[int32]string)}
}

// as sets the container on whose behalf subsequent devices are opened.
func (h *fakeAMDHost) as(container string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.container = container
}

// Open implements amdproxy.HostOps.Open. Host FDs are real memfds, which
// amdproxy may map and close.
func (h *fakeAMDHost) Open(ctx context.Context, relpath string, useDevGofer bool, flags uint32) (int32, string, error) {
	if !useDevGofer {
		h.t.Errorf("amdproxy opened %s without the device gofer", relpath)
	}
	memfd, err := unix.MemfdCreate("fake-amd-"+strings.ReplaceAll(relpath, "/", "-"), unix.MFD_CLOEXEC)
	if err != nil {
		h.t.Fatalf("memfd_create: %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fds[int32(memfd)] = relpath
	return int32(memfd), h.container, nil
}

// Close implements amdproxy.HostOps.Close.
func (h *fakeAMDHost) Close(fd int32) error {
	h.mu.Lock()
	delete(h.fds, fd)
	h.mu.Unlock()
	return unix.Close(int(fd))
}

// Ioctl implements amdproxy.HostOps.Ioctl.
func (h *fakeAMDHost) Ioctl(fd int32, cmd uint32, arg uintptr) (uintptr, unix.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.fds[fd]; !ok {
		h.t.Errorf("ioctl %#x on unknown host FD %d", cmd, fd)
		return 0, unix.EBADF
	}
	h.ioctls = append(h.ioctls, cmd)
	return 0, 0
}

// called returns the number of host ioctls with request cmd.
func (h *fakeAMDHost) called(cmd uint32) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.ioctls {
		if c == cmd {
			n++
		}
	}
	return n
}

// Read implements amdproxy.HostOps.Read.
func (h *fakeAMDHost) Read(fd int32, buf []byte) (int, unix.Errno) { return 0, unix.EINVAL }

// Write implements amdproxy.HostOps.Write.
func (h *fakeAMDHost) Write(fd int32, buf []byte) (int, unix.Errno) { return 0, unix.EINVAL }

// NotifierAdd implements amdproxy.HostOps.NotifierAdd.
func (h *fakeAMDHost) NotifierAdd(fd int32, queue *waiter.Queue) error { return nil }

// NotifierUpdate implements amdproxy.HostOps.NotifierUpdate.
func (h *fakeAMDHost) NotifierUpdate(fd int32) error { return nil }

// NotifierRemove implements amdproxy.HostOps.NotifierRemove.
func (h *fakeAMDHost) NotifierRemove(fd int32) {}

// NonBlockingPoll implements amdproxy.HostOps.NonBlockingPoll.
func (h *fakeAMDHost) NonBlockingPoll(fd int32, mask waiter.EventMask) waiter.EventMask { return 0 }

// MonotonicNowNS implements amdproxy.HostOps.MonotonicNowNS.
func (h *fakeAMDHost) MonotonicNowNS() int64 { return 0 }

// amdTestContext is a context.Context carrying a kernel, credentials and a
// clock (all that sysfs and VFS need), and optionally a task.
type amdTestContext struct {
	context.Context
	k     *kernel.Kernel
	creds *auth.Credentials
	clock ktime.SyntheticClock
	// task, if not nil, is the task invoking ioctls. amdproxy requires
	// one, but does not use it on the paths exercised here (those that
	// install FDs, mirror guest memory or wait do).
	task *kernel.Task
}

// Value implements context.Context.Value.
func (c *amdTestContext) Value(key any) any {
	switch key {
	case kernel.CtxKernel:
		return c.k
	case kernel.CtxTask:
		if c.task != nil {
			return c.task
		}
		return nil
	case auth.CtxCredentials:
		return c.creds
	case ktime.CtxRealtimeClock:
		return &c.clock
	}
	return c.Context.Value(key)
}

// amdTestSandbox is a sandbox VFS with sysfs and amdproxy (registered by the
// root container against a fakeAMDHost).
type amdTestSandbox struct {
	t      *testing.T
	ctx    *amdTestContext
	ioctx  *amdTestContext
	vfsObj *vfs.VirtualFilesystem
	host   *fakeAMDHost
	l      *Loader
	mem    *usermem.BytesIO
}

func newAMDTestSandbox(t *testing.T, conf *config.Config) *amdTestSandbox {
	t.Helper()
	creds := auth.NewRootCredentials(auth.NewRootUserNamespace())
	ctx := &amdTestContext{Context: context.Background(), k: &kernel.Kernel{}, creds: creds}
	ioctx := &amdTestContext{Context: context.Background(), k: ctx.k, creds: creds, task: &kernel.Task{}}
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vfsObj.MustRegisterFilesystemType(sys.Name, sys.FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
	l := &Loader{}
	l.root.conf = conf
	return &amdTestSandbox{
		t:      t,
		ctx:    ctx,
		ioctx:  ioctx,
		vfsObj: vfsObj,
		host:   newFakeAMDHost(t),
		l:      l,
		mem:    &usermem.BytesIO{Bytes: make([]byte, 64<<10)},
	}
}

// startRoot starts the root container with spec, whose AMD GPU host settings
// (collected for the render nodes that spec lists) are hs.
func (s *amdTestSandbox) startRoot(spec *specs.Spec, hs *amdconf.HostSettings) {
	s.t.Helper()
	root := &s.l.root
	root.cid = "root"
	root.containerName = "root"
	root.spec = spec
	if specutils.AMDProxyEnabled(spec, root.conf) {
		root.amdHostSettings = hs
	}
	if err := amdproxyRegisterDevicesWithHostOps(root, s.vfsObj, s.host); err != nil {
		s.t.Fatalf("amdproxyRegisterDevices: %v", err)
	}
}

// startChild admits a subcontainer as runsc/boot.Loader.startSubcontainer
// does, returning the containerInfo that its mounts are built from.
func (s *amdTestSandbox) startChild(name string, spec *specs.Spec) (*containerInfo, error) {
	childHS, childCaps, childMinors, err := s.l.prepareSubcontainerAMDProxy(spec, s.l.root.conf, name)
	if err != nil {
		return nil, err
	}
	info := &containerInfo{cid: name, containerName: name, conf: s.l.root.conf, spec: spec}
	if childHS != nil {
		if err := s.l.root.amdproxyDevInfo.SetContainerPolicy(name, amdproxy.ContainerPolicy{
			DriverCaps:   childCaps,
			RenderMinors: childMinors,
		}); err != nil {
			return nil, err
		}
		s.t.Cleanup(func() { s.l.root.amdproxyDevInfo.RemoveContainerPolicy(name) })
		info.amdHostSettings = childHS
		info.amdproxyDevInfo = s.l.root.amdproxyDevInfo
	}
	return info, nil
}

// mountSys mounts the sysfs of the container described by info, with the
// options that its containerMounter would use.
func (s *amdTestSandbox) mountSys(info *containerInfo) *amdTestSysfs {
	s.t.Helper()
	info.procArgs.ContainerID = info.cid
	c := s.l.newContainerMounter(info)
	hs, kfdMajor := c.amdSysfs()
	m := &mountInfo{mount: &specs.Mount{Type: sys.Name, Destination: "/sys"}}
	fsName, opts, err := getMountNameAndOptions(info.spec, info.conf, m, "", info.containerName, info.cid, nil, c.rdmaSysfs, hs, kfdMajor)
	if err != nil {
		s.t.Fatalf("getMountNameAndOptions: %v", err)
	}
	mntns, err := s.vfsObj.NewMountNamespace(s.ctx, s.ctx.creds, "", fsName, opts, nil)
	if err != nil {
		s.t.Fatalf("mounting sysfs of %s: %v", info.containerName, err)
	}
	fs := &amdTestSysfs{s: s, root: mntns.Root(s.ctx)}
	s.t.Cleanup(func() {
		fs.root.DecRef(s.ctx)
		mntns.DecRef(s.ctx)
	})
	return fs
}

// open opens the device major:minor on behalf of container.
func (s *amdTestSandbox) open(container string, major, minor uint32) (*vfs.FileDescription, error) {
	s.host.as(container)
	vd := s.vfsObj.NewAnonVirtualDentry("dev")
	defer vd.DecRef(s.ctx)
	f, err := s.vfsObj.OpenDeviceSpecialFile(s.ioctx, vd.Mount(), vd.Dentry(), vfs.CharDevice, major, minor, &vfs.OpenOptions{Flags: linux.O_RDWR})
	if err == nil {
		s.t.Cleanup(func() { f.DecRef(s.ctx) })
	}
	return f, err
}

func (s *amdTestSandbox) mustOpen(container string, major, minor uint32) *vfs.FileDescription {
	s.t.Helper()
	f, err := s.open(container, major, minor)
	if err != nil {
		s.t.Fatalf("container %s: opening %d:%d: %v", container, major, minor, err)
	}
	return f
}

// ioctl invokes ioctl cmd on f with args in guest memory.
func (s *amdTestSandbox) ioctl(f *vfs.FileDescription, cmd uint32, args marshal.Marshallable) error {
	const addr = hostarch.Addr(0x1000)
	buf := make([]byte, args.SizeBytes())
	args.MarshalUnsafe(buf)
	copy(s.mem.Bytes[addr:], buf)
	_, err := f.Ioctl(s.ioctx, s.mem, 0, arch.SyscallArguments{{}, {Value: uintptr(cmd)}, {Value: uintptr(addr)}})
	return err
}

// expectIoctl checks that ioctl cmd on f with args fails with want, or
// succeeds if want is nil.
func (s *amdTestSandbox) expectIoctl(what string, f *vfs.FileDescription, cmd uint32, args marshal.Marshallable, want *gerrors.Error) {
	s.t.Helper()
	err := s.ioctl(f, cmd, args)
	if want == nil {
		if err != nil {
			s.t.Errorf("%s: %v, want success", what, err)
		}
		return
	}
	if !linuxerr.Equals(want, err) {
		s.t.Errorf("%s: %v, want %v", what, err, want)
	}
}

func createQueueArgs(gpuID uint32) *amdgpu.KFDCreateQueueArgs {
	return &amdgpu.KFDCreateQueueArgs{
		RingBaseAddress:     0x200000000,
		WritePointerAddress: 0x200001000,
		ReadPointerAddress:  0x200002000,
		RingSize:            4096,
		GPUID:               gpuID,
		QueueType:           amdgpu.KFD_IOC_QUEUE_TYPE_COMPUTE_AQL,
		QueuePercentage:     100,
	}
}

func gemCreateArgs() *amdgpu.UnionDRMAmdgpuGemCreate {
	var a amdgpu.UnionDRMAmdgpuGemCreate
	*a.In() = amdgpu.DRMAmdgpuGemCreateIn{BOSize: uint64(hostarch.PageSize), Domains: amdgpu.AMDGPU_GEM_DOMAIN_GTT}
	return &a
}

// amdTestSysfs is a mounted sysfs.
type amdTestSysfs struct {
	s    *amdTestSandbox
	root vfs.VirtualDentry
}

func (fs *amdTestSysfs) pop(p string, follow bool) *vfs.PathOperation {
	return &vfs.PathOperation{Root: fs.root, Start: fs.root, Path: fspath.Parse(p), FollowFinalSymlink: follow}
}

func (fs *amdTestSysfs) exists(p string) bool {
	_, err := fs.s.vfsObj.StatAt(fs.s.ctx, fs.s.ctx.creds, fs.pop(p, true), &vfs.StatOptions{Mask: linux.STATX_TYPE})
	return err == nil
}

// list returns the sorted entries of the directory at p.
func (fs *amdTestSysfs) list(p string) []string {
	fs.s.t.Helper()
	fd, err := fs.s.vfsObj.OpenAt(fs.s.ctx, fs.s.ctx.creds, fs.pop(p, true), &vfs.OpenOptions{Flags: linux.O_RDONLY | linux.O_DIRECTORY})
	if err != nil {
		fs.s.t.Fatalf("opening sysfs directory %q: %v", p, err)
	}
	defer fd.DecRef(fs.s.ctx)
	var names []string
	if err := fd.IterDirents(fs.s.ctx, vfs.IterDirentsCallbackFunc(func(d vfs.Dirent) error {
		if d.Name != "." && d.Name != ".." {
			names = append(names, d.Name)
		}
		return nil
	})); err != nil {
		fs.s.t.Fatalf("listing sysfs directory %q: %v", p, err)
	}
	slices.Sort(names)
	return names
}

func (fs *amdTestSysfs) checkDir(p string, want ...string) {
	fs.s.t.Helper()
	slices.Sort(want)
	if got := fs.list(p); !slices.Equal(got, want) {
		fs.s.t.Errorf("sysfs %q contains %v, want %v", p, got, want)
	}
}

func TestValidateAMDProxyRuntime(t *testing.T) {
	kfd := amdTestSpec("", "/dev/kfd", "/dev/dri/renderD128")
	renderOnly := amdTestSpec("", "/dev/dri/renderD128")
	for _, tc := range []struct {
		name     string
		spec     *specs.Spec
		directFS bool
		platform string
		caps     amdconf.DriverCaps
		wantErr  string
	}{
		{"utility requires directfs", kfd, false, "kvm", amdconf.CapUtility, "--directfs=true"},
		{"compute requires directfs", kfd, false, "kvm", amdconf.CapCompute, "--directfs=true"},
		{"compute on systrap", kfd, true, "systrap", amdconf.CapCompute, "--platform=kvm"},
		{"compute on ptrace", kfd, true, "ptrace", amdconf.CapCompute, "--platform=kvm"},
		{"utility on systrap", kfd, true, "systrap", amdconf.CapUtility, ""},
		{"render over LISAFS on systrap", renderOnly, false, "systrap", amdconf.CapGraphics, ""},
		{"direct render on systrap", renderOnly, true, "systrap", amdconf.CapGraphics, ""},
		{"compute on kvm", kfd, true, "kvm", amdconf.CapCompute, ""},
		{"compute on slimvm", kfd, true, "slimvm", amdconf.CapCompute, "--platform=kvm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAMDProxyRuntime(tc.spec, tc.platform, tc.directFS, tc.caps)
			if (tc.wantErr == "" && err != nil) || (tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr))) {
				t.Errorf("validateAMDProxyRuntime = %v, want error substring %q (empty means success)", err, tc.wantErr)
			}
		})
	}
}

func TestAMDProxyRegisterRuntime(t *testing.T) {
	for _, tc := range []struct {
		name, platform, wantErr string
		directFS                bool
	}{
		{"KFD without DirectFS", "kvm", "--directfs=true", false},
		{"compute on systrap", "systrap", "--platform=kvm", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := &config.Config{AMDProxy: config.AMDProxyEnabled, DirectFS: tc.directFS, Platform: tc.platform, AMDProxyAllowedDriverCapabilities: "compute"}
			s := newAMDTestSandbox(t, conf)
			root := &s.l.root
			root.spec = amdTestSpec("compute", "/dev/kfd", "/dev/dri/renderD128")
			root.amdHostSettings = amdTestHostSettings()
			if err := amdproxyRegisterDevicesWithHostOps(root, s.vfsObj, s.host); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("amdproxyRegisterDevicesWithHostOps = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestAMDProxySubcontainerRuntime(t *testing.T) {
	conf := &config.Config{AMDProxy: config.AMDProxyEnabled, DirectFS: true, Platform: "systrap", AMDProxyAllowedDriverCapabilities: "utility,compute"}
	s := newAMDTestSandbox(t, conf)
	devs := []string{"/dev/kfd", "/dev/dri/renderD128"}
	s.startRoot(amdTestSpec("utility", devs...), amdTestHostSettings())
	child := amdTestSpec("compute", devs...)
	if _, err := s.startChild("child", child); err == nil || !strings.Contains(err.Error(), "--platform=kvm") {
		t.Errorf("startChild = %v, want KFD platform rejection", err)
	}

	childConf := &config.Config{AMDProxy: config.AMDProxyEnabled, DirectFS: true, Platform: "kvm", AMDProxyAllowedDriverCapabilities: "utility,compute"}
	if _, _, _, err := s.l.prepareSubcontainerAMDProxy(child, childConf, "child"); err == nil || !strings.Contains(err.Error(), "--platform=kvm") {
		t.Errorf("prepareSubcontainerAMDProxy with child platform kvm = %v, want sandbox platform rejection", err)
	}

	for _, tc := range []struct {
		name                              string
		rootDirect, childDirect, childKFD bool
	}{
		{"child DirectFS disabled", true, false, true},
		{"child render over LISAFS", true, false, false},
		{"sandbox DirectFS disabled", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootConf := &config.Config{AMDProxy: config.AMDProxyEnabled, DirectFS: tc.rootDirect, Platform: "kvm", AMDProxyAllowedDriverCapabilities: "utility"}
			s := newAMDTestSandbox(t, rootConf)
			render := "/dev/dri/renderD128"
			rootDevs := []string{render}
			if tc.rootDirect {
				rootDevs = append(rootDevs, "/dev/kfd")
			}
			s.startRoot(amdTestSpec("utility", rootDevs...), amdTestHostSettings())
			childConf := *rootConf
			childConf.DirectFS = tc.childDirect
			childDevs := []string{render}
			if tc.childKFD {
				childDevs = append(childDevs, "/dev/kfd")
			}
			hs, _, _, err := s.l.prepareSubcontainerAMDProxy(amdTestSpec("utility", childDevs...), &childConf, "child")
			if tc.childKFD {
				if err == nil || !strings.Contains(err.Error(), "--directfs=true") {
					t.Errorf("child admission = %v, want DirectFS rejection", err)
				}
			} else if err != nil || hs == nil {
				t.Errorf("render-only child admission = %v, %v", hs, err)
			}
		})
	}

}

// TestAMDProxyMultiContainer checks the admission of AMD GPU containers into
// a sandbox across runsc/boot, sandboxsetup, sysfs and amdproxy, without AMD
// GPU hardware.
func TestAMDProxyMultiContainer(t *testing.T) {
	conf := &config.Config{DirectFS: true, Platform: "kvm", AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute,graphics"}
	s := newAMDTestSandbox(t, conf)
	allDevs := []string{"/dev/kfd", "/dev/dri/renderD128", "/dev/dri/renderD129"}

	// Root container: utility only, both GPUs.
	rootSpec := amdTestSpec("utility", allDevs...)
	for _, d := range allDevs {
		if !sandboxsetup.ShouldExposeDevice(d, false, false, false, specutils.AMDProxyEnabled(rootSpec, conf)) {
			t.Errorf("root: %s is not exposed by the device gofer", d)
		}
	}
	s.startRoot(rootSpec, amdTestHostSettings())
	devInfo := s.l.root.amdproxyDevInfo
	if devInfo == nil {
		t.Fatalf("amdproxy was not registered")
	}
	kfdMajor := devInfo.KFDMajor
	if !slices.Equal(devInfo.RenderMinors, []uint32{amdTestMinor0, amdTestMinor1}) {
		t.Errorf("registered render minors %v", devInfo.RenderMinors)
	}

	rootSys := s.mountSys(&s.l.root)
	rootSys.checkDir("class/drm", "renderD128", "renderD129")
	rootSys.checkDir("dev/char", fmt.Sprintf("%d:0", kfdMajor), "226:128", "226:129")
	rootSys.checkDir("class/kfd/kfd/topology/nodes", "0", "1", "2")
	rootSys.checkDir("class/kfd/kfd/topology/nodes/1/p2p_links", "0")

	rootKFD := s.mustOpen("root", kfdMajor, 0)
	s.expectIoctl("root GET_VERSION", rootKFD, amdgpu.AMDKFD_IOC_GET_VERSION, &amdgpu.KFDGetVersionArgs{}, nil)
	s.expectIoctl("root AVAILABLE_MEMORY GPU 1", rootKFD, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &amdgpu.KFDGetAvailableMemoryArgs{GPUID: amdTestGPU1}, nil)
	// Capability denials are EPERM; only container policy denials of opens
	// are EACCES.
	s.expectIoctl("root CREATE_QUEUE", rootKFD, amdgpu.AMDKFD_IOC_CREATE_QUEUE, createQueueArgs(amdTestGPU0), linuxerr.EPERM)
	rootRender := s.mustOpen("root", amdgpu.DRMMajor, amdTestMinor0)
	s.expectIoctl("root GEM_CREATE", rootRender, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(), linuxerr.EPERM)
	if n := s.host.called(amdgpu.AMDKFD_IOC_CREATE_QUEUE) + s.host.called(amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE); n != 0 {
		t.Errorf("denied ioctls reached the host %d times", n)
	}

	// Child 1: compute and utility (wider than the root container, within
	// the sandbox's ceiling), renderD128 only.
	child1Spec := amdTestSpec("compute,utility", "/dev/kfd", "/dev/dri/renderD128")
	child1, err := s.startChild("child1", child1Spec)
	if err != nil {
		t.Fatalf("child1: %v", err)
	}
	if child1.amdHostSettings == nil {
		t.Fatalf("child1 has no AMD GPU host settings")
	}
	topo := &child1.amdHostSettings.Topology
	if topo.NumNodes != 2 || len(topo.Nodes) != 2 {
		t.Errorf("child1 topology has %d nodes (%d), want 2", topo.NumNodes, len(topo.Nodes))
	}
	for _, n := range topo.Nodes {
		if len(n.P2PLinks) != 0 {
			t.Errorf("child1 topology node %d keeps P2P links %+v", n.Index, n.P2PLinks)
		}
	}
	if len(child1.amdHostSettings.GPUs) != 1 || child1.amdHostSettings.GPUs[0].GPUID != amdTestGPU0 {
		t.Errorf("child1 GPUs = %+v", child1.amdHostSettings.GPUs)
	}
	child1Sys := s.mountSys(child1)
	child1Sys.checkDir("class/drm", "renderD128")
	child1Sys.checkDir("dev/char", fmt.Sprintf("%d:0", kfdMajor), "226:128")
	child1Sys.checkDir("class/kfd/kfd/topology/nodes", "0", "1")
	child1Sys.checkDir("class/kfd/kfd/topology/nodes/1/p2p_links")
	if child1Sys.exists("devices/pci0000:00/0000:00:08.2") {
		t.Errorf("child1 sysfs shows renderD129's PCI function")
	}
	// The root container's view is unaffected.
	rootSys.checkDir("class/drm", "renderD128", "renderD129")

	child1KFD := s.mustOpen("child1", kfdMajor, 0)
	s.expectIoctl("child1 GET_VERSION", child1KFD, amdgpu.AMDKFD_IOC_GET_VERSION, &amdgpu.KFDGetVersionArgs{}, nil)
	s.expectIoctl("child1 CREATE_QUEUE GPU 0", child1KFD, amdgpu.AMDKFD_IOC_CREATE_QUEUE, createQueueArgs(amdTestGPU0), nil)
	s.expectIoctl("child1 CREATE_QUEUE GPU 1", child1KFD, amdgpu.AMDKFD_IOC_CREATE_QUEUE, createQueueArgs(amdTestGPU1), linuxerr.EINVAL)
	s.expectIoctl("child1 AVAILABLE_MEMORY GPU 1", child1KFD, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &amdgpu.KFDGetAvailableMemoryArgs{GPUID: amdTestGPU1}, linuxerr.EINVAL)
	if n := s.host.called(amdgpu.AMDKFD_IOC_CREATE_QUEUE); n != 1 {
		t.Errorf("CREATE_QUEUE reached the host %d times, want 1", n)
	}
	child1Render := s.mustOpen("child1", amdgpu.DRMMajor, amdTestMinor0)
	s.expectIoctl("child1 GEM_CREATE", child1Render, amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, gemCreateArgs(), nil)
	if _, err := s.open("child1", amdgpu.DRMMajor, amdTestMinor1); !linuxerr.Equals(linuxerr.ENODEV, err) {
		t.Errorf("child1 opening renderD129: %v, want ENODEV", err)
	}

	// Child 2: a GPU-free sidecar.
	sidecar, err := s.startChild("sidecar", amdTestSpec(""))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	if sidecar.amdHostSettings != nil || sidecar.amdproxyDevInfo != nil {
		t.Errorf("sidecar has AMD GPU access")
	}
	sidecarSys := s.mountSys(sidecar)
	for _, p := range []string{"class/kfd", "class/drm", "devices/virtual/kfd", "module/amdgpu"} {
		if sidecarSys.exists(p) {
			t.Errorf("sidecar sysfs has %s", p)
		}
	}
	if _, err := s.open("sidecar", kfdMajor, 0); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("sidecar opening /dev/kfd: %v, want EACCES", err)
	}
	if _, err := s.open("sidecar", amdgpu.DRMMajor, amdTestMinor0); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("sidecar opening renderD128: %v, want EACCES", err)
	}

	// Child 3: invalid requests.
	for _, test := range []struct {
		name string
		spec *specs.Spec
	}{
		{"disallowed profiling", amdTestSpec("compute,profiling", "/dev/kfd", "/dev/dri/renderD128")},
		{"unexposed render node", amdTestSpec("compute", "/dev/kfd", "/dev/dri/renderD130")},
		{"KFD without a render node", amdTestSpec("compute", "/dev/kfd")},
	} {
		if info, err := s.startChild("child3", test.spec); err == nil {
			t.Errorf("child3 %s: admitted with %+v", test.name, info.amdHostSettings)
		}
	}
}

// TestAMDProxyGPUFreeSandbox checks that a container requesting AMD GPUs is
// rejected in a sandbox whose root container has none.
func TestAMDProxyGPUFreeSandbox(t *testing.T) {
	conf := &config.Config{DirectFS: true, Platform: "kvm", AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute,graphics"}
	s := newAMDTestSandbox(t, conf)
	s.startRoot(amdTestSpec(""), nil)
	if s.l.root.amdproxyDevInfo != nil {
		t.Fatalf("amdproxy registered for a GPU-free root container")
	}
	if _, err := s.startChild("child", amdTestSpec("compute", "/dev/kfd", "/dev/dri/renderD128")); err == nil {
		t.Errorf("GPU container admitted into a GPU-free sandbox")
	}
	// GPU-free containers are still admitted.
	if _, err := s.startChild("sidecar", amdTestSpec("")); err != nil {
		t.Errorf("GPU-free container: %v", err)
	}
}

// namedAMDTestSpec returns amdTestSpec with the container name name.
func namedAMDTestSpec(name, caps string, devices ...string) *specs.Spec {
	spec := amdTestSpec(caps, devices...)
	spec.Annotations = map[string]string{specutils.ContainerdContainerNameAnnotation: name}
	return spec
}

// TestAMDProxyContainerNameAliasingRejected checks that, since AMD GPU
// policies and device gofers are indexed by container name, two live
// containers can never share a name, and that destroying a container never
// removes the policy of another container with the same name.
func TestAMDProxyContainerNameAliasingRejected(t *testing.T) {
	conf := &config.Config{DirectFS: true, Platform: "kvm", AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute,graphics"}
	s := newAMDTestSandbox(t, conf)
	l := s.l
	l.k = s.ctx.k
	l.k.RestoreContainerMapping(map[string]string{}) // Initialize container names.
	l.containerIDs = make(map[string]string)
	l.containerSpecs = make(map[string]*specs.Spec)
	l.processes = make(map[execID]*execProcess)

	allDevs := []string{"/dev/kfd", "/dev/dri/renderD128", "/dev/dri/renderD129"}
	rootSpec := namedAMDTestSpec("root", "utility", allDevs...)
	s.startRoot(rootSpec, amdTestHostSettings())
	devInfo := l.root.amdproxyDevInfo
	if devInfo == nil {
		t.Fatalf("amdproxy was not registered")
	}
	kfdMajor := devInfo.KFDMajor
	l.mu.Lock()
	l.k.RegisterContainerName("root", l.registerContainerLocked(rootSpec, "root"))
	l.mu.Unlock()

	// admit admits subcontainer cid as startSubcontainer does.
	admit := func(cid string, spec *specs.Spec) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		if err := l.checkSubcontainerAMDContainerNameLocked(spec, cid); err != nil {
			return err
		}
		_, caps, minors, err := l.prepareSubcontainerAMDProxy(spec, conf, cid)
		if err != nil {
			return err
		}
		name := l.registerContainerLocked(spec, cid)
		l.k.RegisterContainerName(cid, name)
		if err := devInfo.SetContainerPolicy(name, amdproxy.ContainerPolicy{DriverCaps: caps, RenderMinors: minors}); err != nil {
			l.unregisterContainerLocked(cid)
			return err
		}
		l.processes[execID{cid: cid}] = &execProcess{}
		return nil
	}
	ownerOf := func(name string) string {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.containerIDs[name]
	}

	// Container A: "worker", compute on renderD128.
	if err := admit("a", namedAMDTestSpec("worker", "compute", "/dev/kfd", "/dev/dri/renderD128")); err != nil {
		t.Fatalf("admitting a: %v", err)
	}
	aKFD := s.mustOpen("worker", kfdMajor, 0)
	s.expectIoctl("a CREATE_QUEUE GPU 0", aKFD, amdgpu.AMDKFD_IOC_CREATE_QUEUE, createQueueArgs(amdTestGPU0), nil)

	// Container B: also "worker", with wider access, while A is live.
	bSpec := namedAMDTestSpec("worker", "compute,utility,graphics", allDevs...)
	if err := admit("b", bSpec); err == nil {
		t.Fatalf("b admitted while a, with the same container name, is live")
	} else if !strings.Contains(err.Error(), `already in use by live container "a"`) {
		t.Errorf("admitting b: %v", err)
	}
	// Renaming by annotation does not bypass the check.
	remapped := namedAMDTestSpec("b-orig", "compute", "/dev/kfd", "/dev/dri/renderD128")
	remapped.Annotations["dev.gvisor.container-name-remap.b"] = "b-orig=worker"
	if err := admit("b", remapped); err == nil {
		t.Errorf("b admitted with a name remapped to a live container's")
	}
	if owner := ownerOf("worker"); owner != "a" {
		t.Errorf("worker is owned by %q, want a", owner)
	}
	// The rejected container gained no access: "worker" still has A's policy.
	if _, err := s.open("worker", amdgpu.DRMMajor, amdTestMinor1); !linuxerr.Equals(linuxerr.ENODEV, err) {
		t.Errorf("worker opening renderD129: %v, want ENODEV", err)
	}
	// A fresh subcontainer has not registered its name yet, so even the
	// live owner's own CID collides.
	l.mu.Lock()
	if err := l.checkSubcontainerAMDContainerNameLocked(namedAMDTestSpec("worker", "compute"), "a"); err == nil {
		t.Errorf("checking a's own name while a holds it: got nil, want error")
	}
	l.mu.Unlock()

	// A repeated start RPC for live container A is rejected before touching
	// any FD, without marking A as failed to start or releasing its name,
	// policy or device opens.
	l.mu.Lock()
	l.failedToStart = make(map[string]struct{})
	l.processes[execID{cid: "a"}].tg = &kernel.ThreadGroup{}
	l.mu.Unlock()
	if err := l.startSubcontainer(bSpec, conf, "a", nil, nil, nil, nil, nil, nil); err == nil {
		t.Errorf("repeated start of live a succeeded")
	} else if !strings.Contains(err.Error(), "already been started") {
		t.Errorf("repeated start of a: %v, want already been started", err)
	}
	l.mu.Lock()
	if _, ok := l.failedToStart["a"]; ok {
		t.Errorf("repeated start marked live a as failed to start")
	}
	l.processes[execID{cid: "a"}].tg = nil
	l.mu.Unlock()
	if owner := ownerOf("worker"); owner != "a" {
		t.Errorf("after repeated start, worker is owned by %q, want a", owner)
	}
	s.expectIoctl("a CREATE_QUEUE GPU 0 after repeated start", aKFD, amdgpu.AMDKFD_IOC_CREATE_QUEUE, createQueueArgs(amdTestGPU0), nil)
	s.mustOpen("worker", kfdMajor, 0)
	if _, err := s.open("worker", amdgpu.DRMMajor, amdTestMinor1); !linuxerr.Equals(linuxerr.ENODEV, err) {
		t.Errorf("after repeated start, worker opening renderD129: %v, want ENODEV", err)
	}

	// A stale container whose name was taken over by A can not remove A's
	// policy or device gofer when destroyed.
	l.mu.Lock()
	l.k.RegisterContainerName("stale", "worker")
	l.processes[execID{cid: "stale"}] = &execProcess{}
	l.mu.Unlock()
	if err := l.destroySubcontainer("stale"); err != nil {
		t.Fatalf("destroying stale: %v", err)
	}
	if owner := ownerOf("worker"); owner != "a" {
		t.Errorf("after destroying stale, worker is owned by %q, want a", owner)
	}
	s.mustOpen("worker", kfdMajor, 0)

	// Destroying A releases the name and its policy.
	if err := l.destroySubcontainer("a"); err != nil {
		t.Fatalf("destroying a: %v", err)
	}
	if owner := ownerOf("worker"); owner != "" {
		t.Errorf("after destroying a, worker is owned by %q", owner)
	}
	if _, err := s.open("worker", kfdMajor, 0); !linuxerr.Equals(linuxerr.EACCES, err) {
		t.Errorf("opening /dev/kfd as worker after destroying a: %v, want EACCES", err)
	}
	// A's open FD keeps A's policy.
	s.expectIoctl("a CREATE_QUEUE GPU 1", aKFD, amdgpu.AMDKFD_IOC_CREATE_QUEUE, createQueueArgs(amdTestGPU1), linuxerr.EINVAL)

	// B is now admitted cleanly, with its own policy.
	if err := admit("b", bSpec); err != nil {
		t.Fatalf("admitting b after destroying a: %v", err)
	}
	if owner := ownerOf("worker"); owner != "b" {
		t.Errorf("worker is owned by %q, want b", owner)
	}
	bKFD := s.mustOpen("worker", kfdMajor, 0)
	s.expectIoctl("b AVAILABLE_MEMORY GPU 1", bKFD, amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, &amdgpu.KFDGetAvailableMemoryArgs{GPUID: amdTestGPU1}, nil)
	s.mustOpen("worker", amdgpu.DRMMajor, amdTestMinor1)
	// Destroying A again, e.g. after a failed start, leaves B alone.
	l.mu.Lock()
	l.processes[execID{cid: "a"}] = &execProcess{}
	l.mu.Unlock()
	if err := l.destroySubcontainer("a"); err != nil {
		t.Fatalf("destroying a again: %v", err)
	}
	if owner := ownerOf("worker"); owner != "b" {
		t.Errorf("after destroying a again, worker is owned by %q, want b", owner)
	}
	s.mustOpen("worker", kfdMajor, 0)

	// Without amdproxy, names are not checked.
	plain := &Loader{containerIDs: map[string]string{"worker": "b"}}
	plain.mu.Lock()
	if err := plain.checkSubcontainerAMDContainerNameLocked(bSpec, "c"); err != nil {
		t.Errorf("without amdproxy: %v", err)
	}
	plain.mu.Unlock()
}

const (
	amdTestGPU0Path = "devices/pci0000:00/0000:00:08.1/0000:c3:00.0"
	amdTestGPU1Path = "devices/pci0000:00/0000:00:08.2/0000:c4:00.0"
	amdTestNICPath  = "devices/pci0000:00/0000:00:01.0/0000:01:00.0"
	// amdTestGPU2Path is a host AMD GPU collected by rdma, but not requested
	// by the root container (and thus not in amdTestHostSettings).
	amdTestGPU2Path = "devices/pci0000:00/0000:00:08.3/0000:c5:00.0"
)

// amdTestRDMASnapshot returns an RDMA snapshot of a NIC that shares its PCI
// root complex with both GPUs of amdTestHostSettings, and with a third host
// AMD GPU absent from it, all of which it includes (as the RDMA snapshot does
// for NCCL/RCCL).
func amdTestRDMASnapshot() *rdma.Snapshot {
	gpu := func(slot string) map[string]string {
		return map[string]string{"vendor": "0x1002\n", "device": "0x1586\n", "class": "0x030000\n", "numa_node": "-1\n"}
	}
	return &rdma.Snapshot{
		VerbsABIVersion: "6\n",
		PCINodes: []rdma.PCINode{
			{Path: "devices/pci0000:00"},
			{Path: "devices/pci0000:00/0000:00:01.0", Attrs: map[string]string{"vendor": "0x1022\n", "class": "0x060400\n"}},
			{Path: amdTestNICPath, Attrs: map[string]string{
				"vendor": "0x15b3\n",
				"device": "0x101d\n",
				"uevent": "DRIVER=mlx5_core\nPCI_SLOT_NAME=0000:01:00.0\n",
			}},
			{Path: "devices/pci0000:00/0000:00:08.1", Attrs: map[string]string{"class": "0x060400\n"}},
			{Path: amdTestGPU0Path, Attrs: gpu("0000:c3:00.0")},
			{Path: "devices/pci0000:00/0000:00:08.2", Attrs: map[string]string{"class": "0x060400\n"}},
			{Path: amdTestGPU1Path, Attrs: gpu("0000:c4:00.0")},
			{Path: "devices/pci0000:00/0000:00:08.3", Attrs: map[string]string{"class": "0x060400\n"}},
			{Path: amdTestGPU2Path, Attrs: gpu("0000:c5:00.0")},
		},
		Devices: []rdma.Device{{
			Uverbs:     "uverbs0",
			IBDev:      "mlx5_0",
			LeafPCI:    amdTestNICPath,
			Dev:        "231:192\n",
			ABIVersion: "1\n",
			IBAttrs:    map[string]string{"node_type": "1: CA\n"},
		}},
	}
}

// TestAMDProxyMixedRDMAChildSysfs checks that, in a sandbox with an RDMA NIC
// and AMD GPUs, the RDMA view of each container's /sys only includes the PCI
// functions of the GPUs available to it.
func TestAMDProxyMixedRDMAChildSysfs(t *testing.T) {
	conf := &config.Config{DirectFS: true, Platform: "kvm", AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute,graphics"}
	s := newAMDTestSandbox(t, conf)
	hs := amdTestHostSettings()
	snap := amdTestRDMASnapshot()
	s.l.amdHostSettings = hs
	s.l.rdmaSysfs = snap
	allDevs := []string{"/dev/kfd", "/dev/dri/renderD128", "/dev/dri/renderD129"}
	s.startRoot(amdTestSpec("utility", allDevs...), hs)
	kfdMajor := s.l.root.amdproxyDevInfo.KFDMajor

	gpu0Bridge := path.Dir(amdTestGPU0Path)
	gpu1Bridge := path.Dir(amdTestGPU1Path)
	gpu2Bridge := path.Dir(amdTestGPU2Path)
	nicBridge := path.Dir(amdTestNICPath)
	// checkNoGPU2 checks that the AMD GPU that the root container did not
	// request is hidden from every container.
	checkNoGPU2 := func(name string, fs *amdTestSysfs) {
		t.Helper()
		for _, p := range []string{amdTestGPU2Path, gpu2Bridge, "bus/pci/devices/0000:c5:00.0"} {
			if fs.exists(p) {
				t.Errorf("%s sysfs has %s", name, p)
			}
		}
	}
	checkNIC := func(name string, fs *amdTestSysfs) {
		t.Helper()
		for _, p := range []string{
			amdTestNICPath + "/vendor",
			nicBridge + "/vendor",
			"bus/pci/devices/0000:01:00.0",
			"class/infiniband/mlx5_0",
			"class/infiniband_verbs/uverbs0",
		} {
			if !fs.exists(p) {
				t.Errorf("%s sysfs lacks %s", name, p)
			}
		}
	}

	// Root: NIC and both GPUs.
	rootSys := s.mountSys(&s.l.root)
	checkNIC("root", rootSys)
	checkNoGPU2("root", rootSys)
	rootSys.checkDir("devices/pci0000:00", "0000:00:01.0", "0000:00:08.1", "0000:00:08.2", "pci_bus")
	rootSys.checkDir("bus/pci/devices", "0000:00:01.0", "0000:00:08.1", "0000:00:08.2", "0000:01:00.0", "0000:c3:00.0", "0000:c4:00.0")
	rootSys.checkDir("class/drm", "renderD128", "renderD129")
	for _, p := range []string{amdTestGPU0Path + "/class", amdTestGPU1Path + "/class"} {
		if !rootSys.exists(p) {
			t.Errorf("root sysfs lacks RDMA GPU attribute %s", p)
		}
	}

	// Child 1: GPU 0 only.
	child1, err := s.startChild("child1", amdTestSpec("compute,utility", "/dev/kfd", "/dev/dri/renderD128"))
	if err != nil {
		t.Fatalf("child1: %v", err)
	}
	child1Sys := s.mountSys(child1)
	checkNIC("child1", child1Sys)
	checkNoGPU2("child1", child1Sys)
	child1Sys.checkDir("devices/pci0000:00", "0000:00:01.0", "0000:00:08.1", "pci_bus")
	child1Sys.checkDir("bus/pci/devices", "0000:00:01.0", "0000:00:08.1", "0000:01:00.0", "0000:c3:00.0")
	child1Sys.checkDir("class/drm", "renderD128")
	if !child1Sys.exists(amdTestGPU0Path + "/class") {
		t.Errorf("child1 sysfs lacks RDMA attributes of GPU 0")
	}
	for _, p := range []string{amdTestGPU1Path, gpu1Bridge, "bus/pci/devices/0000:c4:00.0", "class/drm/renderD129"} {
		if child1Sys.exists(p) {
			t.Errorf("child1 sysfs has %s", p)
		}
	}
	child1Sys.checkDir("dev/char", fmt.Sprintf("%d:0", kfdMajor), "226:128")

	// Child 2: a GPU-free sidecar.
	sidecar, err := s.startChild("sidecar", amdTestSpec(""))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	sidecarSys := s.mountSys(sidecar)
	checkNIC("sidecar", sidecarSys)
	checkNoGPU2("sidecar", sidecarSys)
	sidecarSys.checkDir("devices/pci0000:00", "0000:00:01.0", "pci_bus")
	sidecarSys.checkDir("bus/pci/devices", "0000:00:01.0", "0000:01:00.0")
	for _, p := range []string{
		amdTestGPU0Path, amdTestGPU1Path, gpu0Bridge, gpu1Bridge,
		"bus/pci/devices/0000:c3:00.0", "bus/pci/devices/0000:c4:00.0",
		"class/drm", "class/kfd", "devices/virtual/kfd", "bus/pci/drivers/amdgpu",
	} {
		if sidecarSys.exists(p) {
			t.Errorf("sidecar sysfs has %s", p)
		}
	}

	// The sandbox-wide snapshot is not modified.
	if got, want := len(snap.PCINodes), len(amdTestRDMASnapshot().PCINodes); got != want {
		t.Errorf("sandbox RDMA snapshot has %d PCI nodes, want %d", got, want)
	}
	// Containers with every GPU, and sandboxes without AMD GPUs, use the
	// sandbox-wide snapshot.
	// Without the unrequested GPU, containers with every GPU use the
	// sandbox-wide snapshot.
	snapWithoutGPU2 := amdTestRDMASnapshot()
	snapWithoutGPU2.PCINodes = slices.DeleteFunc(snapWithoutGPU2.PCINodes, func(n rdma.PCINode) bool {
		return n.Path == amdTestGPU2Path || n.Path == gpu2Bridge
	})
	if got := filterRDMASnapshotForAMDContainer(snapWithoutGPU2, hs, hs); got != snapWithoutGPU2 {
		t.Errorf("filtering for a container with every GPU copied the snapshot")
	}
	// The unrequested GPU is filtered even for a container with every GPU.
	if got := filterRDMASnapshotForAMDContainer(snap, hs, hs); got == snap || len(got.PCINodes) != len(snapWithoutGPU2.PCINodes) {
		t.Errorf("filtering for a container with every GPU kept the unrequested GPU: %+v", got)
	}
	// A snapshot with no RDMA device and only AMD GPUs unavailable to the
	// container is dropped entirely.
	gpuOnlySnap := amdTestRDMASnapshot()
	gpuOnlySnap.Devices = nil
	gpuOnlySnap.PCINodes = slices.DeleteFunc(gpuOnlySnap.PCINodes, func(n rdma.PCINode) bool {
		return n.Path == amdTestNICPath || n.Path == nicBridge
	})
	if got := filterRDMASnapshotForAMDContainer(gpuOnlySnap, hs, nil); got != nil {
		t.Errorf("filtering a GPU-only snapshot for a GPU-free container returned %+v", got)
	}
	if got := filterRDMASnapshotForAMDContainer(snap, nil, nil); got != snap {
		t.Errorf("filtering without AMD GPUs copied the snapshot")
	}
	if got := filterRDMASnapshotForAMDContainer(nil, hs, nil); got != nil {
		t.Errorf("filtering a nil snapshot returned %+v", got)
	}
}

func TestShouldEnableClockMonotonicRaw(t *testing.T) {
	spec := amdTestSpec("", "/dev/kfd", "/dev/dri/renderD128")
	for _, test := range []struct {
		name string
		conf *config.Config
		want bool
	}{
		{"AMD disabled", &config.Config{AMDProxyAllowedDriverCapabilities: "utility,compute,profiling"}, false},
		{"default allowed caps", &config.Config{AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: amdconf.DefaultDriverCaps.String()}, false},
		{"all container caps", &config.Config{AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "all"}, false},
		{"profiling allowed", &config.Config{AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute,profiling"}, true},
	} {
		if got := shouldEnableClockMonotonicRaw(spec, test.conf); got != test.want {
			t.Errorf("%s: shouldEnableClockMonotonicRaw() = %v, want %v", test.name, got, test.want)
		}
	}
	// Without AMD GPU devices in the spec, amdproxy is not enabled.
	if shouldEnableClockMonotonicRaw(amdTestSpec(""), &config.Config{AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute,profiling"}) {
		t.Errorf("shouldEnableClockMonotonicRaw() = true without AMD GPU devices")
	}
}

func TestNormalizeAMDProxyDevice(t *testing.T) {
	conf := &config.Config{DirectFS: true, Platform: "kvm", AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute"}
	s := newAMDTestSandbox(t, conf)
	hs := amdTestHostSettings()
	// Expose renderD128 and the extended minor renderD256 (rather than
	// renderD129).
	hs.GPUs[1].RenderMinor = 256
	hs.Topology.Nodes[2].DRMRenderMinor = 256
	s.startRoot(amdTestSpec("", "/dev/kfd", "/dev/dri/renderD128", "/dev/dri/renderD256"), hs)
	info := &s.l.root
	kfdMajor := info.amdproxyDevInfo.KFDMajor

	for _, test := range []struct {
		name      string
		dev       specs.LinuxDevice
		wantMajor uint32
		wantMinor uint32
		wantErr   bool
	}{
		{name: "kfd with stale host number", dev: specs.LinuxDevice{Path: "/dev/kfd", Type: "c", Major: 511, Minor: 7}, wantMajor: kfdMajor, wantMinor: 0},
		{name: "kfd unknown type", dev: specs.LinuxDevice{Path: "/dev/kfd", Type: "u", Major: 511}, wantMajor: kfdMajor, wantMinor: 0},
		{name: "render with stale host number", dev: specs.LinuxDevice{Path: "/dev/dri/renderD128", Type: "c", Major: 1, Minor: 2}, wantMajor: amdgpu.DRMMajor, wantMinor: 128},
		{name: "extended render minor", dev: specs.LinuxDevice{Path: "/dev/dri/renderD256", Type: "c", Major: 226, Minor: 0}, wantMajor: amdgpu.DRMMajor, wantMinor: 256},
		{name: "kfd block device", dev: specs.LinuxDevice{Path: "/dev/kfd", Type: "b"}, wantErr: true},
		{name: "render block device", dev: specs.LinuxDevice{Path: "/dev/dri/renderD128", Type: "b", Major: 226, Minor: 128}, wantErr: true},
		{name: "unexposed render node", dev: specs.LinuxDevice{Path: "/dev/dri/renderD129", Type: "c", Major: 226, Minor: 129}, wantErr: true},
	} {
		major, minor, handled, err := normalizeAMDProxyDevice(info, &test.dev)
		if test.wantErr {
			if err == nil {
				t.Errorf("%s: normalizeAMDProxyDevice() = %d:%d, %v, want error", test.name, major, minor, handled)
			}
			continue
		}
		if err != nil || !handled || major != test.wantMajor || minor != test.wantMinor {
			t.Errorf("%s: normalizeAMDProxyDevice() = %d:%d, %v, %v; want %d:%d, true, nil", test.name, major, minor, handled, err, test.wantMajor, test.wantMinor)
		}
	}

	// Other devices, and AMD GPU devices without amdproxy, are not handled.
	if _, _, handled, err := normalizeAMDProxyDevice(info, &specs.LinuxDevice{Path: "/dev/dri/card0", Type: "c", Major: 226}); handled || err != nil {
		t.Errorf("card0: handled = %v, err = %v", handled, err)
	}
	if _, _, handled, err := normalizeAMDProxyDevice(&containerInfo{}, &specs.LinuxDevice{Path: "/dev/kfd", Type: "c"}); handled || err != nil {
		t.Errorf("kfd without amdproxy: handled = %v, err = %v", handled, err)
	}
}

func TestAMDProxyCheckpointPreflightRejected(t *testing.T) {
	const want = "checkpointing a sandbox with amdproxy enabled is not supported"
	conf := &config.Config{DirectFS: true, Platform: "kvm", AMDProxy: config.AMDProxyEnabled, AMDProxyAllowedDriverCapabilities: "utility,compute"}
	s := newAMDTestSandbox(t, conf)
	s.startRoot(amdTestSpec("", "/dev/kfd", "/dev/dri/renderD128"), amdTestHostSettings())
	s.l.k = &kernel.Kernel{}
	s.l.amdHostSettings = s.l.root.amdHostSettings

	// No GPU FD is open: the preflight check alone rejects the save.
	if n := len(s.host.fds); n != 0 {
		t.Fatalf("%d host GPU FDs are open", n)
	}
	f, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	o := &controlapi.SaveOpts{}
	o.Files = []*os.File{f}
	if err := s.l.save(o); err == nil || err.Error() != want {
		t.Errorf("Loader.save() = %v, want %q", err, want)
	}

	// Either piece of amdproxy state suffices.
	for _, test := range []struct {
		name    string
		devInfo *amdproxy.DeviceInfo
		hs      *amdconf.HostSettings
	}{
		{"devices only", s.l.root.amdproxyDevInfo, nil},
		{"host settings only", nil, s.l.root.amdHostSettings},
	} {
		l := &Loader{k: &kernel.Kernel{}}
		l.root.amdproxyDevInfo = test.devInfo
		l.amdHostSettings = test.hs
		f, err := os.CreateTemp(t.TempDir(), "state")
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		o := &controlapi.SaveOpts{}
		o.Files = []*os.File{f}
		if err := l.save(o); err == nil || err.Error() != want {
			t.Errorf("%s: Loader.save() = %v, want %q", test.name, err, want)
		}
	}
}
