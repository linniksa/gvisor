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

package sys

import (
	"bytes"
	"fmt"
	"io"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/rdma"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/state"
	"gvisor.dev/gvisor/pkg/usermem"
)

const (
	testKFDMajor = 239

	// testGPUCaps is a GPU node capability without HSA_CAP_SVMAPI_SUPPORTED.
	testGPUCaps = 0x0028a080

	gpu0Path = "devices/pci0000:00/0000:00:08.1/0000:c3:00.0"
	gpu1Path = "devices/pci0000:00/0000:00:01.1/0000:01:00.0/0000:02:00.0/0000:03:00.0"
)

// testContext is a context.Context carrying a kernel, credentials and a
// clock, which is all that sysfs construction and VFS traversal need.
type testContext struct {
	context.Context
	k     *kernel.Kernel
	creds *auth.Credentials
	clock ktime.SyntheticClock
}

// Value implements context.Context.Value.
func (c *testContext) Value(key any) any {
	switch key {
	case kernel.CtxKernel:
		return c.k
	case auth.CtxCredentials:
		return c.creds
	case ktime.CtxRealtimeClock:
		return &c.clock
	}
	return c.Context.Value(key)
}

// gpuProperties returns a KFD GPU node properties file whose capability has
// HSA_CAP_SVMAPI_SUPPORTED cleared, as amdconf produces.
func gpuProperties(gfx uint32, minor int32, links int) string {
	const hostCaps = testGPUCaps | amdgpu.HSA_CAP_SVMAPI_SUPPORTED
	return fmt.Sprintf("cpu_cores_count 0\nsimd_count 80\nio_links_count %d\np2p_links_count 0\ncapability %d\ngfx_target_version %d\ndrm_render_minor %d\n",
		links, hostCaps&^amdgpu.HSA_CAP_SVMAPI_SUPPORTED, gfx, minor)
}

// testHostSettings returns a snapshot of a CPU node and two GPUs below the
// same PCI root complex (pci0000:00), the second one behind a deeper bridge
// hierarchy and with an extended render minor.
func testHostSettings() *amdconf.HostSettings {
	return &amdconf.HostSettings{
		KFDVersion:       amdconf.KFDABIVersion{Major: 1, Minor: 19},
		HasCreateProcess: true,
		UserQueueParam:   1,
		Topology: amdconf.KFDTopologySnapshot{
			GenerationID:     "7\n",
			SystemProperties: "platform_oem 0\nplatform_id 0\nplatform_rev 0\nnum_nodes 3\n",
			NumNodes:         3,
			HostNumNodes:     4,
			Nodes: []amdconf.KFDNodeSnapshot{
				{
					Index:      0,
					Name:       "\n",
					Properties: "cpu_cores_count 16\nsimd_count 0\nio_links_count 2\np2p_links_count 0\ncapability 0\n",
					MemBanks:   []amdconf.KFDMemBankSnapshot{{Index: 0, Properties: "heap_type 0\nsize_in_bytes 68719476736\n"}},
					IOLinks: []amdconf.KFDIOLinkSnapshot{
						{Index: 0, Properties: "type 2\nnode_from 0\nnode_to 1\n"},
						{Index: 1, Properties: "type 2\nnode_from 0\nnode_to 2\n"},
					},
				},
				{
					Index:      1,
					GPUID:      48231,
					Name:       "gfx1151\n",
					Properties: gpuProperties(110501, 128, 1),
					Capability: testGPUCaps,
					MemBanks:   []amdconf.KFDMemBankSnapshot{{Index: 0, Properties: "heap_type 1\nsize_in_bytes 536870912\n"}},
					Caches: []amdconf.KFDCacheSnapshot{
						{Index: 0, Properties: "processor_id_low 4097\nlevel 1\nsize 32\n"},
						{Index: 1, Properties: "processor_id_low 4097\nlevel 2\nsize 2048\n"},
					},
					IOLinks: []amdconf.KFDIOLinkSnapshot{{Index: 0, Properties: "type 2\nnode_from 1\nnode_to 0\n"}},
				},
				{
					Index:      2,
					GPUID:      1234,
					Name:       "gfx1201\n",
					Properties: gpuProperties(120001, 192, 1),
					Capability: testGPUCaps,
					IOLinks:    []amdconf.KFDIOLinkSnapshot{{Index: 0, Properties: "type 2\nnode_from 2\nnode_to 0\n"}},
					P2PLinks:   []amdconf.KFDIOLinkSnapshot{{Index: 0, Properties: "type 11\nnode_from 2\nnode_to 1\n"}},
				},
			},
		},
		GPUs: []amdconf.GPUInfo{
			{
				GPUID:             48231,
				NodeIndex:         1,
				RenderMinor:       128,
				PCISlot:           "0000:c3:00.0",
				PCIPath:           gpu0Path,
				VendorID:          0x1002,
				DeviceID:          0x1586,
				SubsystemVendorID: 0x1043,
				SubsystemDeviceID: 0x1fb3,
				Revision:          0xc1,
				PCIDriver:         "amdgpu",
				Uevent:            "DRIVER=amdgpu\nPCI_CLASS=38000\nPCI_ID=1002:1586\nPCI_SLOT_NAME=0000:c3:00.0\n",
				HasUserQ:          true,
			},
			{
				GPUID:       1234,
				NodeIndex:   2,
				RenderMinor: 192,
				PCIPath:     gpu1Path,
				VendorID:    0x1002,
				DeviceID:    0x7550,
				Revision:    0xc0,
			},
		},
	}
}

// sysfsEnv is a mounted sysfs.
type sysfsEnv struct {
	t      *testing.T
	ctx    *testContext
	vfsObj *vfs.VirtualFilesystem
	mntns  *vfs.MountNamespace
	root   vfs.VirtualDentry
}

// newSysfs mounts a sysfs configured by idata.
func newSysfs(t *testing.T, idata *InternalData) (*sysfsEnv, error) {
	t.Helper()
	userns := auth.NewRootUserNamespace()
	creds := auth.NewRootCredentials(userns)
	ctx := &testContext{Context: context.Background(), k: &kernel.Kernel{}, creds: creds}
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vfsObj.MustRegisterFilesystemType(Name, FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{
		AllowUserMount: true,
	})
	var mopts vfs.MountOptions
	if idata != nil {
		mopts.GetFilesystemOptions.InternalData = idata
	}
	mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", Name, &mopts, nil)
	if err != nil {
		return nil, err
	}
	e := &sysfsEnv{t: t, ctx: ctx, vfsObj: vfsObj, mntns: mntns, root: mntns.Root(ctx)}
	t.Cleanup(func() {
		e.root.DecRef(ctx)
		e.mntns.DecRef(ctx)
	})
	return e, nil
}

func mustNewSysfs(t *testing.T, idata *InternalData) *sysfsEnv {
	t.Helper()
	e, err := newSysfs(t, idata)
	if err != nil {
		t.Fatalf("mounting sysfs: %v", err)
	}
	return e
}

func (e *sysfsEnv) pop(p string, follow bool) *vfs.PathOperation {
	return &vfs.PathOperation{
		Root:               e.root,
		Start:              e.root,
		Path:               fspath.Parse(p),
		FollowFinalSymlink: follow,
	}
}

// read returns the contents of the file at p, following all symlinks.
func (e *sysfsEnv) read(p string) (string, error) {
	fd, err := e.vfsObj.OpenAt(e.ctx, e.ctx.creds, e.pop(p, true), &vfs.OpenOptions{Flags: linux.O_RDONLY})
	if err != nil {
		return "", err
	}
	defer fd.DecRef(e.ctx)
	var out bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, err := fd.Read(e.ctx, usermem.BytesIOSequence(buf), vfs.ReadOptions{})
		out.Write(buf[:n])
		if err == io.EOF || (err == nil && n == 0) {
			return out.String(), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func (e *sysfsEnv) mustRead(p string) string {
	e.t.Helper()
	s, err := e.read(p)
	if err != nil {
		e.t.Fatalf("reading %q: %v", p, err)
	}
	return s
}

func (e *sysfsEnv) checkFile(p, want string) {
	e.t.Helper()
	got, err := e.read(p)
	if err != nil {
		e.t.Errorf("reading %q: %v", p, err)
		return
	}
	if got != want {
		e.t.Errorf("%q = %q, want %q", p, got, want)
	}
}

func (e *sysfsEnv) stat(p string, follow bool) (linux.Statx, error) {
	return e.vfsObj.StatAt(e.ctx, e.ctx.creds, e.pop(p, follow), &vfs.StatOptions{Mask: linux.STATX_TYPE | linux.STATX_INO})
}

func (e *sysfsEnv) exists(p string) bool {
	_, err := e.stat(p, false)
	return err == nil
}

// checkSymlink checks that p is a symlink with target target, and that
// following it (and any symlinks it resolves through) arrives at the
// directory canonical, which must itself be reachable without symlinks.
func (e *sysfsEnv) checkSymlink(p, target, canonical string) {
	e.t.Helper()
	got, err := e.vfsObj.ReadlinkAt(e.ctx, e.ctx.creds, e.pop(p, false))
	if err != nil {
		e.t.Errorf("readlink %q: %v", p, err)
		return
	}
	if got != target {
		e.t.Errorf("readlink %q = %q, want %q", p, got, target)
	}
	resolved, err := e.stat(p, true)
	if err != nil {
		e.t.Errorf("following %q: %v", p, err)
		return
	}
	want, err := e.stat(canonical, false)
	if err != nil {
		e.t.Errorf("stat %q: %v", canonical, err)
		return
	}
	if linux.FileMode(want.Mode).FileType() != linux.ModeDirectory {
		e.t.Errorf("%q is not a directory (mode %#o)", canonical, want.Mode)
	}
	if resolved.Ino != want.Ino || resolved.DevMinor != want.DevMinor {
		e.t.Errorf("%q resolves to inode %d, want %q (inode %d)", p, resolved.Ino, canonical, want.Ino)
	}
	// Resolving the link with VFS path semantics must agree with resolving
	// it lexically, which is what realpath(3)-based consumers see.
	if lexical := path.Join(path.Dir("/"+p), target); lexical != "/"+canonical {
		e.t.Errorf("%q -> %q lexically resolves to %q, want %q", p, target, lexical, "/"+canonical)
	}
}

// listDir returns the sorted entry names of the directory at p.
func (e *sysfsEnv) listDir(p string) []string {
	e.t.Helper()
	fd, err := e.vfsObj.OpenAt(e.ctx, e.ctx.creds, e.pop(p, true), &vfs.OpenOptions{Flags: linux.O_RDONLY | linux.O_DIRECTORY})
	if err != nil {
		e.t.Fatalf("opening directory %q: %v", p, err)
	}
	defer fd.DecRef(e.ctx)
	var names []string
	if err := fd.IterDirents(e.ctx, vfs.IterDirentsCallbackFunc(func(d vfs.Dirent) error {
		if d.Name != "." && d.Name != ".." {
			names = append(names, d.Name)
		}
		return nil
	})); err != nil {
		e.t.Fatalf("listing %q: %v", p, err)
	}
	slices.Sort(names)
	return names
}

func (e *sysfsEnv) checkDir(p string, want ...string) {
	e.t.Helper()
	slices.Sort(want)
	if got := e.listDir(p); !slices.Equal(got, want) {
		e.t.Errorf("%q contains %v, want %v", p, got, want)
	}
}

func TestAMDSysfsMount(t *testing.T) {
	hs := testHostSettings()
	e := mustNewSysfs(t, &InternalData{
		ProductName: "Google Compute Engine",
		AMDSysfs:    hs,
		AMDKFDMajor: testKFDMajor,
	})

	// DMI and KFD coexist under /sys/devices/virtual.
	e.checkDir("devices/virtual", "dmi", "kfd")
	e.checkFile("devices/virtual/dmi/id/product_name", "Google Compute Engine\n")
	e.checkFile("class/dmi/id/product_name", "Google Compute Engine\n")
	e.checkDir("devices", "pci0000:00", "system", "virtual")

	// KFD virtual device.
	const kfd = "devices/virtual/kfd/kfd"
	e.checkFile(kfd+"/dev", fmt.Sprintf("%d:0\n", testKFDMajor))
	e.checkFile(kfd+"/uevent", fmt.Sprintf("MAJOR=%d\nMINOR=0\nDEVNAME=kfd\n", testKFDMajor))
	e.checkSymlink("class/kfd/kfd", "../../"+kfd, kfd)
	e.checkSymlink(kfd+"/subsystem", "../../../../class/kfd", "class/kfd")
	kfdChar := fmt.Sprintf("dev/char/%d:0", testKFDMajor)
	e.checkSymlink(kfdChar, "../../"+kfd, kfd)
	e.checkFile(kfdChar+"/dev", fmt.Sprintf("%d:0\n", testKFDMajor))

	// KFD topology, through the canonical path and both aliases.
	for _, topo := range []string{kfd + "/topology", "class/kfd/kfd/topology", kfdChar + "/topology"} {
		e.checkFile(topo+"/generation_id", hs.Topology.GenerationID)
		e.checkFile(topo+"/system_properties", hs.Topology.SystemProperties)
		e.checkDir(topo+"/nodes", "0", "1", "2")
		for _, node := range hs.Topology.Nodes {
			n := fmt.Sprintf("%s/nodes/%d", topo, node.Index)
			e.checkDir(n, "caches", "gpu_id", "io_links", "mem_banks", "name", "p2p_links", "properties")
			e.checkFile(n+"/gpu_id", fmt.Sprintf("%d\n", node.GPUID))
			e.checkFile(n+"/name", node.Name)
			e.checkFile(n+"/properties", node.Properties)
			for _, c := range []struct {
				dir   string
				props map[uint32]string
			}{
				{"mem_banks", indexedProps(node.MemBanks, func(m amdconf.KFDMemBankSnapshot) (uint32, string) { return m.Index, m.Properties })},
				{"caches", indexedProps(node.Caches, func(c amdconf.KFDCacheSnapshot) (uint32, string) { return c.Index, c.Properties })},
				{"io_links", indexedProps(node.IOLinks, func(l amdconf.KFDIOLinkSnapshot) (uint32, string) { return l.Index, l.Properties })},
				{"p2p_links", indexedProps(node.P2PLinks, func(l amdconf.KFDIOLinkSnapshot) (uint32, string) { return l.Index, l.Properties })},
			} {
				var names []string
				for idx, props := range c.props {
					names = append(names, strconv.FormatUint(uint64(idx), 10))
					e.checkFile(fmt.Sprintf("%s/%s/%d/properties", n, c.dir, idx), props)
				}
				// Empty collections (e.g. p2p_links) are still present.
				e.checkDir(n+"/"+c.dir, names...)
			}
			if node.IsGPU() {
				caps := propUint(t, e.mustRead(n+"/properties"), "capability")
				if caps&amdgpu.HSA_CAP_SVMAPI_SUPPORTED != 0 {
					t.Errorf("%s/properties capability %#x has HSA_CAP_SVMAPI_SUPPORTED", n, caps)
				}
				if caps != node.Capability {
					t.Errorf("%s/properties capability = %#x, want %#x", n, caps, node.Capability)
				}
			}
		}
	}

	// GPUs: PCI functions, DRM render nodes and their aliases.
	e.checkDir("class", "dmi", "drm", "kfd", "power_supply")
	e.checkDir("class/drm", "renderD128", "renderD192")
	e.checkDir("dev/char", fmt.Sprintf("%d:0", testKFDMajor), "226:128", "226:192")
	e.checkDir("bus/pci/devices", "0000:03:00.0", "0000:c3:00.0")
	e.checkDir("bus/pci/drivers", "amdgpu")
	e.checkDir("bus/pci/drivers/amdgpu", "0000:03:00.0", "0000:c3:00.0")
	// Both GPUs are merged below the shared root complex.
	e.checkDir("devices/pci0000:00", "0000:00:01.1", "0000:00:08.1")
	for _, gpu := range hs.GPUs {
		pciPath := gpu.PCIPath
		bdf := path.Base(pciPath)
		depth := strings.Count(pciPath, "/") + 1
		up := strings.Repeat("../", depth)
		renderName := fmt.Sprintf("renderD%d", gpu.RenderMinor)
		render := pciPath + "/drm/" + renderName

		e.checkDir(pciPath, "device", "driver", "drm", "numa_node", "revision", "subsystem", "subsystem_device", "subsystem_vendor", "uevent", "vendor")
		e.checkFile(pciPath+"/vendor", fmt.Sprintf("0x%04x\n", gpu.VendorID))
		e.checkFile(pciPath+"/device", fmt.Sprintf("0x%04x\n", gpu.DeviceID))
		e.checkFile(pciPath+"/subsystem_vendor", fmt.Sprintf("0x%04x\n", gpu.SubsystemVendorID))
		e.checkFile(pciPath+"/subsystem_device", fmt.Sprintf("0x%04x\n", gpu.SubsystemDeviceID))
		e.checkFile(pciPath+"/revision", fmt.Sprintf("0x%02x\n", gpu.Revision))
		e.checkFile(pciPath+"/numa_node", "0\n")
		wantUevent := gpu.Uevent
		if wantUevent == "" {
			wantUevent = fmt.Sprintf("DRIVER=amdgpu\nPCI_SLOT_NAME=%s\n", bdf)
		}
		e.checkFile(pciPath+"/uevent", wantUevent)
		e.checkSymlink(pciPath+"/subsystem", up+"bus/pci", "bus/pci")
		e.checkSymlink(pciPath+"/driver", up+"bus/pci/drivers/amdgpu", "bus/pci/drivers/amdgpu")

		e.checkDir(render, "dev", "device", "subsystem", "uevent")
		e.checkFile(render+"/dev", fmt.Sprintf("226:%d\n", gpu.RenderMinor))
		e.checkFile(render+"/uevent", fmt.Sprintf("MAJOR=226\nMINOR=%d\nDEVNAME=dri/%s\nDEVTYPE=drm_minor\n", gpu.RenderMinor, renderName))
		e.checkSymlink(render+"/device", "../../../"+bdf, pciPath)
		e.checkSymlink(render+"/subsystem", up+"../../class/drm", "class/drm")

		e.checkSymlink("class/drm/"+renderName, "../../"+render, render)
		charName := fmt.Sprintf("dev/char/226:%d", gpu.RenderMinor)
		e.checkSymlink(charName, "../../"+render, render)
		e.checkSymlink("bus/pci/devices/"+bdf, "../../../"+pciPath, pciPath)
		e.checkSymlink("bus/pci/drivers/amdgpu/"+bdf, "../../../../"+pciPath, pciPath)

		// libdrm's drmGetDevice2(): /sys/dev/char/226:N/device/{vendor,...},
		// resolved through two levels of symlinks.
		e.checkFile(charName+"/device/vendor", fmt.Sprintf("0x%04x\n", gpu.VendorID))
		e.checkFile(charName+"/device/device", fmt.Sprintf("0x%04x\n", gpu.DeviceID))
		e.checkFile("class/drm/"+renderName+"/device/revision", fmt.Sprintf("0x%02x\n", gpu.Revision))
		e.checkFile("class/drm/"+renderName+"/device/drm/"+renderName+"/dev", fmt.Sprintf("226:%d\n", gpu.RenderMinor))
		e.checkFile("bus/pci/drivers/amdgpu/"+bdf+"/driver/"+bdf+"/subsystem/devices/"+bdf+"/vendor", fmt.Sprintf("0x%04x\n", gpu.VendorID))
	}

	// One GPU has user queues.
	e.checkDir("module", "amdgpu")
	e.checkFile("module/amdgpu/parameters/user_queue", "1\n")
}

// TestAMDSysfsWithoutKFDMajor checks that the KFD device number entries are
// omitted if the /dev/kfd major is unknown.
func TestAMDSysfsWithoutKFDMajor(t *testing.T) {
	e := mustNewSysfs(t, &InternalData{AMDSysfs: testHostSettings()})
	if e.exists("devices/virtual/kfd/kfd/dev") || e.exists("devices/virtual/kfd/kfd/uevent") {
		t.Errorf("KFD dev/uevent present without a KFD major")
	}
	e.checkDir("dev/char", "226:128", "226:192")
	e.checkDir("devices/virtual", "kfd")
	e.checkFile("class/kfd/kfd/topology/generation_id", "7\n")
}

// TestNoAMDSysfs checks that sysfs is unchanged if AMDSysfs is nil.
func TestNoAMDSysfs(t *testing.T) {
	e := mustNewSysfs(t, &InternalData{ProductName: "p", AMDKFDMajor: testKFDMajor})
	e.checkDir("devices", "system", "virtual")
	e.checkDir("devices/virtual", "dmi")
	e.checkDir("dev/char")
	e.checkDir("module")
	e.checkDir("class", "dmi", "power_supply")
	if e.exists("bus/pci") {
		t.Errorf("/sys/bus/pci exists without AMD GPUs")
	}

	e = mustNewSysfs(t, nil)
	e.checkDir("devices", "system")
}

func TestAMDSysfsLocalCPUs(t *testing.T) {
	for _, test := range []struct {
		cores    uint
		wantMask string
		wantList string
	}{
		{cores: 1, wantMask: "1\n", wantList: "0\n"},
		{cores: 4, wantMask: "f\n", wantList: "0-3\n"},
		{cores: 40, wantMask: "ff,ffffffff\n", wantList: "0-39\n"},
	} {
		root, err := buildAMDSysfsTree(testHostSettings(), testKFDMajor, test.cores)
		if err != nil {
			t.Fatalf("buildAMDSysfsTree: %v", err)
		}
		fn := root.lookup(gpu0Path)
		if got := fn.files["local_cpus"]; got != test.wantMask {
			t.Errorf("cores=%d: local_cpus = %q, want %q", test.cores, got, test.wantMask)
		}
		if got := fn.files["local_cpulist"]; got != test.wantList {
			t.Errorf("cores=%d: local_cpulist = %q, want %q", test.cores, got, test.wantList)
		}
	}
	// No CPU attributes are made up if the number of cores is unknown.
	root, err := buildAMDSysfsTree(testHostSettings(), testKFDMajor, 0)
	if err != nil {
		t.Fatalf("buildAMDSysfsTree: %v", err)
	}
	fn := root.lookup(gpu0Path)
	for _, name := range []string{"local_cpus", "local_cpulist"} {
		if _, ok := fn.files[name]; ok {
			t.Errorf("%s present with 0 cores", name)
		}
	}
}

func TestAMDSysfsUserQueueParam(t *testing.T) {
	for _, test := range []struct {
		name     string
		param    int32
		hasUserQ []bool
		want     string
	}{
		{name: "none", param: 1, hasUserQ: []bool{false, false}, want: "0\n"},
		{name: "one", param: 1, hasUserQ: []bool{false, true}, want: "1\n"},
		{name: "all", param: 2, hasUserQ: []bool{true, true}, want: "2\n"},
		{name: "auto", param: amdconf.UserQueueParamAuto, hasUserQ: []bool{true, false}, want: "-1\n"},
		{name: "auto-disabled", param: amdconf.UserQueueParamAuto, hasUserQ: []bool{false, false}, want: "0\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			hs := testHostSettings()
			hs.UserQueueParam = test.param
			for i, v := range test.hasUserQ {
				hs.GPUs[i].HasUserQ = v
			}
			e := mustNewSysfs(t, &InternalData{AMDSysfs: hs, AMDKFDMajor: testKFDMajor})
			e.checkFile("module/amdgpu/parameters/user_queue", test.want)
		})
	}
}

func TestAMDSysfsCustomDriver(t *testing.T) {
	hs := testHostSettings()
	hs.GPUs[1].PCIDriver = "amdgpu-dkms"
	e := mustNewSysfs(t, &InternalData{AMDSysfs: hs})
	e.checkDir("bus/pci/drivers", "amdgpu", "amdgpu-dkms")
	e.checkDir("bus/pci/drivers/amdgpu", "0000:c3:00.0")
	e.checkDir("bus/pci/drivers/amdgpu-dkms", "0000:03:00.0")
	up := strings.Repeat("../", strings.Count(gpu1Path, "/")+1)
	e.checkSymlink(gpu1Path+"/driver", up+"bus/pci/drivers/amdgpu-dkms", "bus/pci/drivers/amdgpu-dkms")
	e.checkFile(gpu1Path+"/uevent", "DRIVER=amdgpu-dkms\nPCI_SLOT_NAME=0000:03:00.0\n")
}

func TestAMDSysfsRejectsUnsafeSnapshots(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(hs *amdconf.HostSettings)
	}{
		{"empty path", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "" }},
		{"no root complex", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/0000:c3:00.0" }},
		{"absolute", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "/" + gpu0Path }},
		{"not devices", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "class/drm/0000:c3:00.0" }},
		{"dot-dot", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/pci0000:00/../../0000:c3:00.0" }},
		{"dot", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/pci0000:00/./0000:c3:00.0" }},
		{"empty component", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/pci0000:00//0000:c3:00.0" }},
		{"trailing slash", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = gpu0Path + "/" }},
		{"nul", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/pci0000:00\x00/0000:c3:00.0" }},
		{"virtual", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/virtual/kfd/0000:c3:00.0" }},
		{"system", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/system/cpu/0000:c3:00.0" }},
		{"not a BDF", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIPath = "devices/pci0000:00/0000:00:08.1/drm" }},
		{"slot mismatch", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCISlot = "0000:c4:00.0" }},
		{"driver dot-dot", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIDriver = ".." }},
		{"driver slash", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIDriver = "../../../etc" }},
		{"driver nul", func(hs *amdconf.HostSettings) { hs.GPUs[0].PCIDriver = "amd\x00gpu" }},
		{"bad render minor", func(hs *amdconf.HostSettings) { hs.GPUs[0].RenderMinor = 0 }},
		{"duplicate render minor", func(hs *amdconf.HostSettings) { hs.GPUs[1].RenderMinor = hs.GPUs[0].RenderMinor }},
		{"duplicate PCI path", func(hs *amdconf.HostSettings) { hs.GPUs[1].PCIPath = gpu0Path }},
		{"duplicate BDF", func(hs *amdconf.HostSettings) {
			hs.GPUs[1].PCIPath = "devices/pci0000:01/0000:c3:00.0"
		}},
		{"duplicate node", func(hs *amdconf.HostSettings) { hs.Topology.Nodes[2].Index = 1 }},
		{"duplicate cache", func(hs *amdconf.HostSettings) { hs.Topology.Nodes[1].Caches[1].Index = 0 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			hs := testHostSettings()
			test.mutate(hs)
			if _, err := buildAMDSysfsTree(hs, testKFDMajor, 4); err == nil {
				t.Errorf("buildAMDSysfsTree succeeded")
			}
			if _, err := newSysfs(t, &InternalData{AMDSysfs: hs, AMDKFDMajor: testKFDMajor}); err == nil {
				t.Errorf("mounting sysfs succeeded")
			}
		})
	}
}

func TestIsSafeSysName(t *testing.T) {
	for _, name := range []string{"pci0000:00", "0000:c3:00.0", "amdgpu", "...", "a.b", "-x"} {
		if !isSafeSysName(name) {
			t.Errorf("isSafeSysName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", ".", "..", "a/b", "/", "a\x00"} {
		if isSafeSysName(name) {
			t.Errorf("isSafeSysName(%q) = true, want false", name)
		}
	}
}

const (
	nicBridgePath = "devices/pci0000:00/0000:00:01.0"
	nicPath       = nicBridgePath + "/0000:01:00.0"
)

// testRDMASnapshot returns an RDMA snapshot of a NIC below the PCI root
// complex (pci0000:00) shared with the AMD GPU gpu0Path.
func testRDMASnapshot() *rdma.Snapshot {
	return &rdma.Snapshot{
		VerbsABIVersion: "6\n",
		PCINodes: []rdma.PCINode{
			{Path: "devices/pci0000:00"},
			{Path: nicBridgePath, Attrs: map[string]string{"vendor": "0x1022\n", "class": "0x060400\n"}},
			{Path: nicPath, Attrs: map[string]string{
				"vendor": "0x15b3\n",
				"device": "0x101d\n",
				"uevent": "DRIVER=mlx5_core\nPCI_SLOT_NAME=0000:01:00.0\n",
			}},
		},
		Devices: []rdma.Device{{
			Uverbs:     "uverbs0",
			IBDev:      "mlx5_0",
			LeafPCI:    nicPath,
			Dev:        "231:192\n",
			ABIVersion: "1\n",
			IBAttrs:    map[string]string{"node_type": "1: CA\n"},
			Ports: map[string]rdma.Port{"1": {
				StaticAttrs: map[string]string{"link_layer": "Ethernet\n"},
				LiveAttrs:   []string{"state"},
				GIDNames:    []string{"0"},
			}},
			NetDevs: []rdma.NetDev{{Name: "eth1", Attrs: map[string]string{"mtu": "9000\n"}}},
		}},
	}
}

// singleGPUHostSettings returns testHostSettings with only the GPU at
// gpu0Path, whose bus does not collide with the NIC of testRDMASnapshot.
func singleGPUHostSettings() *amdconf.HostSettings {
	hs := testHostSettings()
	hs.GPUs = hs.GPUs[:1]
	return hs
}

// TestAMDSysfsRDMASharedRootComplex checks that an RDMA NIC and an AMD GPU
// below the same PCI root complex are merged into a single /sys/devices
// subtree.
func TestAMDSysfsRDMASharedRootComplex(t *testing.T) {
	e := mustNewSysfs(t, &InternalData{
		ProductName: "p",
		RDMASysfs:   testRDMASnapshot(),
		AMDSysfs:    singleGPUHostSettings(),
		AMDKFDMajor: testKFDMajor,
	})
	e.checkDir("devices", "pci0000:00", "system", "virtual")
	e.checkDir("devices/virtual", "dmi", "kfd")
	// The root complex holds the bridges of both devices, and the bus
	// (0000:00) of the NIC's bridge.
	e.checkDir("devices/pci0000:00", "0000:00:01.0", "0000:00:08.1", "pci_bus")
	e.checkDir("class", "dmi", "drm", "infiniband", "infiniband_verbs", "kfd", "net", "pci_bus", "power_supply")
	e.checkDir("bus/pci/devices", "0000:00:01.0", "0000:01:00.0", "0000:c3:00.0")
	e.checkDir("bus/pci/drivers", "amdgpu", "mlx5_core")

	// RDMA.
	e.checkFile(nicBridgePath+"/vendor", "0x1022\n")
	e.checkFile(nicPath+"/vendor", "0x15b3\n")
	ib := nicPath + "/infiniband/mlx5_0"
	e.checkSymlink("class/infiniband/mlx5_0", "../../"+ib, ib)
	e.checkFile("class/infiniband/mlx5_0/node_type", "1: CA\n")
	e.checkFile("class/infiniband/mlx5_0/ports/1/link_layer", "Ethernet\n")
	if !e.exists("class/infiniband/mlx5_0/ports/1/gid_attrs/types/0") {
		t.Errorf("RDMA GID attribute missing")
	}
	e.checkSymlink(ib+"/device", "../../../0000:01:00.0", nicPath)
	uv := nicPath + "/infiniband_verbs/uverbs0"
	e.checkSymlink("class/infiniband_verbs/uverbs0", "../../"+uv, uv)
	e.checkFile("class/infiniband_verbs/abi_version", "6\n")
	e.checkFile("class/infiniband_verbs/uverbs0/ibdev", "mlx5_0\n")
	e.checkFile("class/net/eth1/mtu", "9000\n")
	e.checkSymlink("class/pci_bus/0000:01", "../../"+nicBridgePath+"/pci_bus/0000:01", nicBridgePath+"/pci_bus/0000:01")
	e.checkSymlink("bus/pci/devices/0000:01:00.0", "../../../"+nicPath, nicPath)
	e.checkSymlink("bus/pci/drivers/mlx5_core/0000:01:00.0", "../../../../"+nicPath, nicPath)
	e.checkSymlink(nicPath+"/subsystem", "../../../../bus/pci", "bus/pci")

	// AMD GPU.
	render := gpu0Path + "/drm/renderD128"
	e.checkSymlink("class/drm/renderD128", "../../"+render, render)
	e.checkSymlink("dev/char/226:128", "../../"+render, render)
	e.checkSymlink("bus/pci/devices/0000:c3:00.0", "../../../"+gpu0Path, gpu0Path)
	e.checkFile("bus/pci/devices/0000:c3:00.0/vendor", "0x1002\n")
	e.checkFile("class/drm/renderD128/device/device", "0x1586\n")
	e.checkSymlink("class/kfd/kfd", "../../devices/virtual/kfd/kfd", "devices/virtual/kfd/kfd")
	e.checkDir("class/kfd/kfd/topology/nodes", "0", "1", "2")
}

// TestAMDSysfsRDMASharedGPU checks that a GPU PCI function described by both
// the RDMA snapshot (which includes GPUs for NCCL) and the AMD GPU snapshot is
// merged, keeping the RDMA view's NUMA affinity attributes.
func TestAMDSysfsRDMASharedGPU(t *testing.T) {
	snap := testRDMASnapshot()
	snap.PCINodes = append(snap.PCINodes,
		rdma.PCINode{Path: "devices/pci0000:00/0000:00:08.1"},
		rdma.PCINode{Path: gpu0Path, Attrs: map[string]string{
			"vendor":     "0x1002\n",
			"device":     "0x1586\n",
			"class":      "0x030000\n",
			"uevent":     testHostSettings().GPUs[0].Uevent,
			"numa_node":  "-1\n",
			"local_cpus": "ff\n",
		}},
	)
	e := mustNewSysfs(t, &InternalData{RDMASysfs: snap, AMDSysfs: singleGPUHostSettings()})
	e.checkFile(gpu0Path+"/class", "0x030000\n")
	e.checkFile(gpu0Path+"/vendor", "0x1002\n")
	// RDMA preserves a "-1" numa_node, which the AMD GPU sysfs would report
	// as node 0.
	e.checkFile(gpu0Path+"/numa_node", "-1\n")
	e.checkDir("bus/pci/devices", "0000:00:01.0", "0000:00:08.1", "0000:01:00.0", "0000:c3:00.0")
	e.checkSymlink("class/pci_bus/0000:c3", "../../devices/pci0000:00/0000:00:08.1/pci_bus/0000:c3", "devices/pci0000:00/0000:00:08.1/pci_bus/0000:c3")
	e.checkSymlink("class/drm/renderD128", "../../"+gpu0Path+"/drm/renderD128", gpu0Path+"/drm/renderD128")
}

// multiNUMARDMASnapshot returns testRDMASnapshot on a host with two NUMA
// nodes with CPUs, with its NIC and the GPU at gpu0Path both on host node 1.
func multiNUMARDMASnapshot() *rdma.Snapshot {
	snap := testRDMASnapshot()
	snap.NUMA = &rdma.NUMA{Aggregate: map[string]string{"has_cpu": "0-1"}}
	affinity := map[string]string{"numa_node": "1\n", "local_cpus": "ffff0000\n", "local_cpulist": "16-31\n"}
	for k, v := range affinity {
		snap.PCINodes[len(snap.PCINodes)-1].Attrs[k] = v
	}
	gpu := map[string]string{
		"vendor": "0x1002\n",
		"device": "0x1586\n",
		"class":  "0x030000\n",
		"uevent": testHostSettings().GPUs[0].Uevent,
	}
	for k, v := range affinity {
		gpu[k] = v
	}
	snap.PCINodes = append(snap.PCINodes,
		rdma.PCINode{Path: "devices/pci0000:00/0000:00:08.1"},
		rdma.PCINode{Path: gpu0Path, Attrs: gpu},
	)
	return snap
}

// TestAMDSysfsRDMAMultiNUMASharedGPU checks that, on a multi-NUMA host, a GPU
// described by both the RDMA and AMD GPU snapshots keeps the RDMA view's
// host-relative affinity (the second half of the CPUs, like its NIC), which
// differs from the AMD GPU sysfs's all-CPUs affinity.
func TestAMDSysfsRDMAMultiNUMASharedGPU(t *testing.T) {
	const cores = 8
	// AMD alone reports all CPUs as local.
	amdOnly, err := buildAMDSysfsTree(singleGPUHostSettings(), testKFDMajor, cores)
	if err != nil {
		t.Fatalf("buildAMDSysfsTree: %v", err)
	}
	if fn := amdOnly.lookup(gpu0Path); fn.files["local_cpus"] != "ff\n" || fn.files["local_cpulist"] != "0-7\n" {
		t.Fatalf("AMD-only local_cpus %q, local_cpulist %q; want \"ff\\n\", \"0-7\\n\"", fn.files["local_cpus"], fn.files["local_cpulist"])
	}

	// Same order as addSnapshotSysfs.
	tree := newSysDirTree()
	if err := populateRDMASysfs(tree, multiNUMARDMASnapshot(), cores); err != nil {
		t.Fatalf("populateRDMASysfs: %v", err)
	}
	if err := populateAMDSysfs(tree, singleGPUHostSettings(), testKFDMajor, cores); err != nil {
		t.Fatalf("populateAMDSysfs: %v", err)
	}
	for _, p := range []string{gpu0Path, nicPath} {
		fn := tree.lookup(p)
		for name, want := range map[string]string{"numa_node": "0\n", "local_cpus": "f0\n", "local_cpulist": "4-7\n"} {
			if got := fn.files[name]; got != want {
				t.Errorf("%s/%s = %q, want %q", p, name, got, want)
			}
		}
	}
	// Hardware identity attributes are still checked.
	if fn := tree.lookup(gpu0Path); fn.files["vendor"] != "0x1002\n" || fn.files["class"] != "0x030000\n" {
		t.Errorf("GPU vendor %q, class %q", fn.files["vendor"], fn.files["class"])
	}
	if tree.lookup(gpu0Path+"/drm/renderD128") == nil {
		t.Errorf("GPU render node missing")
	}

	// The combined mount succeeds too.
	e := mustNewSysfs(t, &InternalData{RDMASysfs: multiNUMARDMASnapshot(), AMDSysfs: singleGPUHostSettings(), AMDKFDMajor: testKFDMajor})
	e.checkFile(gpu0Path+"/numa_node", "0\n")
	e.checkFile(gpu0Path+"/vendor", "0x1002\n")
	e.checkSymlink("class/drm/renderD128", "../../"+gpu0Path+"/drm/renderD128", gpu0Path+"/drm/renderD128")

	// Affinity attributes of another kind still collide.
	for _, name := range []string{"numa_node", "local_cpus", "local_cpulist"} {
		snap := multiNUMARDMASnapshot()
		gpu := &snap.PCINodes[len(snap.PCINodes)-1]
		delete(gpu.Attrs, name)
		snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: gpu0Path + "/" + name})
		tree := newSysDirTree()
		if err := populateRDMASysfs(tree, snap, cores); err != nil {
			t.Fatalf("%s directory: populateRDMASysfs: %v", name, err)
		}
		if err := populateAMDSysfs(tree, singleGPUHostSettings(), testKFDMajor, cores); err == nil {
			t.Errorf("populateAMDSysfs over RDMA %s directory succeeded", name)
		}
	}
}

// TestAMDSysfsRDMAConflict checks that RDMA and AMD GPU snapshots that
// describe the same sysfs entries incompatibly are rejected.
func TestAMDSysfsRDMAConflict(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(snap *rdma.Snapshot)
	}{
		{"conflicting GPU attribute", func(snap *rdma.Snapshot) {
			snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: gpu0Path, Attrs: map[string]string{"vendor": "0x15b3\n"}})
		}},
		{"GPU attribute is a directory", func(snap *rdma.Snapshot) {
			snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: gpu0Path + "/vendor"})
		}},
		{"GPU numa_node is a directory", func(snap *rdma.Snapshot) {
			snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: gpu0Path + "/numa_node"})
		}},
		{"GPU drm is a file", func(snap *rdma.Snapshot) {
			snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: gpu0Path, Attrs: map[string]string{"drm": "x\n"}})
		}},
		{"same BDF at another path", func(snap *rdma.Snapshot) {
			snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: "devices/pci0000:00/0000:00:02.0/0000:c3:00.0"})
		}},
		{"conflicting GPU driver", func(snap *rdma.Snapshot) {
			snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: gpu0Path, Attrs: map[string]string{"uevent": "DRIVER=vfio-pci\n"}})
			snap.Devices = append(snap.Devices, rdma.Device{Uverbs: "uverbs1", IBDev: "mlx5_1", LeafPCI: gpu0Path})
		}},
		{"GPU bridge is a file", func(snap *rdma.Snapshot) {
			snap.PCINodes[0].Attrs = map[string]string{"0000:00:08.1": "x\n"}
		}},
		{"RDMA class drm", func(snap *rdma.Snapshot) {
			snap.Devices[0].NetDevs = nil
			snap.PCINodes = append(snap.PCINodes, rdma.PCINode{Path: "devices/pci0000:00/0000:00:08.1/0000:c3:00.0/drm/renderD128", Attrs: map[string]string{"dev": "1:1\n"}})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap := testRDMASnapshot()
			test.mutate(snap)
			// Each snapshot is valid on its own.
			if _, err := newSysfs(t, &InternalData{RDMASysfs: snap}); err != nil {
				t.Fatalf("mounting sysfs with only RDMA: %v", err)
			}
			if _, err := newSysfs(t, &InternalData{RDMASysfs: snap, AMDSysfs: singleGPUHostSettings(), AMDKFDMajor: testKFDMajor}); err == nil {
				t.Errorf("mounting sysfs with conflicting RDMA and AMD GPU snapshots succeeded")
			}
			// The conflict is detected regardless of insertion order.
			tree := newSysDirTree()
			if err := populateAMDSysfs(tree, singleGPUHostSettings(), testKFDMajor, 4); err != nil {
				t.Fatalf("populateAMDSysfs: %v", err)
			}
			if err := populateRDMASysfs(tree, snap, 4); err == nil {
				t.Errorf("populateRDMASysfs after populateAMDSysfs succeeded")
			}
		})
	}

	// Disjoint root complexes coexist.
	snap := &rdma.Snapshot{PCINodes: []rdma.PCINode{
		{Path: "devices/pci0000:80"},
		{Path: "devices/pci0000:80/0000:80:01.0", Attrs: map[string]string{"vendor": "0x15b3\n"}},
	}}
	e := mustNewSysfs(t, &InternalData{RDMASysfs: snap, AMDSysfs: testHostSettings(), AMDKFDMajor: testKFDMajor})
	e.checkDir("devices", "pci0000:00", "pci0000:80", "system", "virtual")
	e.checkDir("bus/pci/devices", "0000:03:00.0", "0000:80:01.0", "0000:c3:00.0")
	e.checkFile("bus/pci/devices/0000:80:01.0/vendor", "0x15b3\n")
	e.checkFile("bus/pci/devices/0000:c3:00.0/vendor", "0x1002\n")
}

// TestAMDSysfsRejectsUnsupportedRDMAPaths checks that snapshot entries that
// would be dropped or would replace other sysfs entries are rejected.
func TestAMDSysfsRejectsUnsupportedRDMAPaths(t *testing.T) {
	for _, p := range []string{
		"devices/system/cpu/0000:00:01.0",
		"devices/virtual/dmi/0000:00:01.0",
	} {
		snap := &rdma.Snapshot{PCINodes: []rdma.PCINode{{Path: p}}}
		if _, err := newSysfs(t, &InternalData{ProductName: "p", RDMASysfs: snap, AMDSysfs: testHostSettings()}); err == nil {
			t.Errorf("mounting sysfs with RDMA PCI node %q succeeded", p)
		}
	}
}

// TestAMDSysfsRejectsCrossKindCollisions checks that malformed two-GPU
// snapshots whose sysfs entries collide with entries of another kind are
// rejected, in either insertion order.
func TestAMDSysfsRejectsCrossKindCollisions(t *testing.T) {
	render0 := gpu0Path + "/drm/renderD128"
	for _, test := range []struct {
		name string
		// pciPath is the PCI path of a second GPU, which collides with an
		// entry of the GPU at gpu0Path.
		pciPath string
	}{
		{"through vendor file", gpu0Path + "/vendor/0000:04:00.0"},
		{"through uevent file", gpu0Path + "/uevent/0000:04:00.0"},
		{"through subsystem symlink", gpu0Path + "/subsystem/0000:04:00.0"},
		{"through driver symlink", gpu0Path + "/driver/0000:04:00.0"},
		{"through render dev file", render0 + "/dev/0000:04:00.0"},
		{"through render device symlink", render0 + "/device/0000:04:00.0"},
	} {
		for _, reversed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reversed=%t", test.name, reversed), func(t *testing.T) {
				hs := testHostSettings()
				hs.GPUs[1].PCIPath = test.pciPath
				if reversed {
					hs.GPUs[0], hs.GPUs[1] = hs.GPUs[1], hs.GPUs[0]
				}
				if _, err := buildAMDSysfsTree(hs, testKFDMajor, 4); err == nil {
					t.Errorf("buildAMDSysfsTree succeeded")
				}
				if _, err := newSysfs(t, &InternalData{AMDSysfs: hs, AMDKFDMajor: testKFDMajor}); err == nil {
					t.Errorf("mounting sysfs succeeded")
				}
			})
		}
	}
}

func TestSysDirTreeCollisions(t *testing.T) {
	add := map[string]func(t *sysDirTree, name string) error{
		"dir": func(t *sysDirTree, name string) error {
			_, err := t.getDir(name + "/x")
			return err
		},
		"file":       func(t *sysDirTree, name string) error { return t.addFile(name, "a", true) },
		"host file":  func(t *sysDirTree, name string) error { return t.addHostFile(name, "/a", true) },
		"error file": func(t *sysDirTree, name string) error { return t.addErrFile(name, 5, true) },
		"symlink":    func(t *sysDirTree, name string) error { return t.addSymlink(name, "a", true) },
	}
	for first, addFirst := range add {
		for second, addSecond := range add {
			tree := newSysDirTree()
			if err := addFirst(tree, "e"); err != nil {
				t.Fatalf("adding %s: %v", first, err)
			}
			err := addSecond(tree, "e")
			// Identical entries of the same kind may be added twice with
			// allowIdentical.
			if wantErr := first != second; (err != nil) != wantErr {
				t.Errorf("adding %s after %s: got error %v, want error %t", second, first, err, wantErr)
			}
		}
	}

	tree := newSysDirTree()
	if err := tree.addFile("f", "a", false); err != nil {
		t.Fatalf("addFile: %v", err)
	}
	if err := tree.addFile("f", "a", false); err == nil {
		t.Errorf("adding an identical exclusive file succeeded")
	}
	if err := tree.addFile("f", "b", true); err == nil {
		t.Errorf("adding a conflicting shared file succeeded")
	}
}

// TestAMDSysfsCheckpoint checks that a sysfs with an AMD GPU topology
// refuses to be checkpointed, and to be restored with TPU proxy paths.
func TestAMDSysfsCheckpoint(t *testing.T) {
	e := mustNewSysfs(t, &InternalData{AMDSysfs: testHostSettings(), AMDKFDMajor: testKFDMajor})
	fs := e.root.Mount().Filesystem().Impl().(*filesystem)
	if !fs.hasAMDSysfs {
		t.Fatalf("hasAMDSysfs = false with AMDSysfs set")
	}
	err := fs.PrepareSave(e.ctx, vfs.PrepareSaveOptions{})
	if err == nil || !strings.Contains(err.Error(), "checkpointing sysfs with AMD GPU topology is not supported") {
		t.Errorf("PrepareSave = %v, want AMD GPU checkpoint error", err)
	}
	fs.enableTPUProxyPaths = true
	err = fs.CompleteRestore(e.ctx, vfs.CompleteRestoreOptions{})
	if err == nil || !strings.Contains(err.Error(), "restoring combined TPU proxy and AMD GPU sysfs topology is not supported") {
		t.Errorf("CompleteRestore = %v, want TPU proxy and AMD GPU restore error", err)
	}
	fs.enableTPUProxyPaths = false

	// Without an AMD GPU topology, sysfs may be checkpointed.
	e = mustNewSysfs(t, &InternalData{ProductName: "p"})
	fs = e.root.Mount().Filesystem().Impl().(*filesystem)
	if fs.hasAMDSysfs {
		t.Errorf("hasAMDSysfs = true without AMDSysfs")
	}
	if err := fs.PrepareSave(e.ctx, vfs.PrepareSaveOptions{}); err != nil {
		t.Errorf("PrepareSave without AMD GPUs: %v", err)
	}
}

// TestFilesystemStateFields checks the stateify field order for filesystem.
func TestFilesystemStateFields(t *testing.T) {
	typ := reflect.TypeOf(filesystem{})
	var fields []string
	for i := 0; i < typ.NumField(); i++ {
		fields = append(fields, typ.Field(i).Name)
	}
	if got := (&filesystem{}).StateFields(); !slices.Equal(got, fields) {
		t.Errorf("filesystem.StateFields() = %v, want %v", got, fields)
	}
}

func TestInternalDataStateRoundTrip(t *testing.T) {
	want := &InternalData{
		ProductName: "Google Compute Engine",
		AMDSysfs:    testHostSettings(),
		AMDKFDMajor: testKFDMajor,
	}
	ctx := context.Background()
	var buf bytes.Buffer
	if _, err := state.Save(ctx, &buf, want); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	var got InternalData
	if _, err := state.Load(ctx, &buf, &got); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if !reflect.DeepEqual(&got, want) {
		t.Errorf("state round trip mismatch:\ngot  %+v\nwant %+v", got, *want)
	}

	// The hand-maintained sys_state_autogen.go must list every field.
	typ := reflect.TypeOf(InternalData{})
	var fields []string
	for i := 0; i < typ.NumField(); i++ {
		fields = append(fields, typ.Field(i).Name)
	}
	if got := (&InternalData{}).StateFields(); !slices.Equal(got, fields) {
		t.Errorf("InternalData.StateFields() = %v, want %v", got, fields)
	}
}

// indexedProps returns the properties of each element of s by index.
func indexedProps[T any](s []T, f func(T) (uint32, string)) map[uint32]string {
	m := make(map[uint32]string, len(s))
	for _, v := range s {
		idx, props := f(v)
		m[idx] = props
	}
	return m
}

// propUint returns the value of property name in a KFD properties file.
func propUint(t *testing.T, text, name string) uint64 {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == name {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				t.Fatalf("parsing %s %q: %v", name, v, err)
			}
			return n
		}
	}
	t.Fatalf("property %q not found in %q", name, text)
	return 0
}

func TestMemoryTotalAttributes(t *testing.T) {
	hs := testHostSettings()
	hs.GPUs[0].MemoryTotals = map[string]uint64{"mem_info_gtt_total": 128849018880, "mem_info_vram_total": 0, "unrelated": 1}
	e := mustNewSysfs(t, &InternalData{AMDSysfs: hs})
	e.checkFile(gpu0Path+"/mem_info_gtt_total", "128849018880\n")
	e.checkFile(gpu0Path+"/mem_info_vram_total", "0\n")
	for _, path := range []string{gpu0Path + "/unrelated", gpu0Path + "/mem_info_vis_vram_total", gpu1Path + "/mem_info_gtt_total"} {
		if e.exists(path) {
			t.Errorf("unexpected attribute %s", path)
		}
	}
}
