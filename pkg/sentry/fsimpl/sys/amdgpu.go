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
	"fmt"
	"strings"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/rdma"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
)

// This file builds the AMD GPU sysfs surface from an amdconf.HostSettings
// snapshot.
//
// ROCm's libhsakmt discovers GPUs by reading the KFD topology under
// /sys/devices/virtual/kfd/kfd/topology (or its /sys/class/kfd/kfd alias),
// and then locates each GPU's render node through
// /sys/class/drm/renderD<N>; libdrm and Mesa resolve
// /sys/dev/char/226:<N>/device to the PCI function to read its identity
// (vendor, device, subsystem_*, revision, uevent). As with the RDMA surface
// (rdma.go), the layout is path-identical to the host: one canonical
// subtree per PCI function holds every attribute, and the class, dev/char
// and bus/pci entries are symlinks with kernel-identical relative targets.
//
// Every file is static: the snapshot was taken on the host before the
// sandbox started, and nothing is read from host sysfs at access time.

// isSafeSysName returns true if name may be used as a single sysfs path
// component: it is non-empty, is not "." or "..", and contains no path
// separator or NUL byte.
func isSafeSysName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\x00")
}

// amdPCIFunction is the validated PCI identity of one GPU in the snapshot.
type amdPCIFunction struct {
	// pciPath is the PCI function's directory, relative to /sys
	// ("devices/<root>/.../<bdf>").
	pciPath string
	// bdf is the PCI function's address, the base name of pciPath.
	bdf string
	// driver is the name of the kernel driver bound to the function.
	driver string
}

// checkAMDGPU validates the snapshot-provided names of gpu that are used as
// sysfs path components or symlink targets.
func checkAMDGPU(gpu *amdconf.GPUInfo) (amdPCIFunction, error) {
	var f amdPCIFunction
	parts := strings.Split(gpu.PCIPath, "/")
	// devices/<root complex>/.../<bdf>; a function directly in
	// /sys/devices is not a PCI function.
	if len(parts) < 3 || parts[0] != "devices" {
		return f, fmt.Errorf("AMD GPU PCI path %q is not of the form devices/<root>/.../<bdf>", gpu.PCIPath)
	}
	for _, part := range parts {
		if !isSafeSysName(part) {
			return f, fmt.Errorf("AMD GPU PCI path %q contains unsafe component %q", gpu.PCIPath, part)
		}
	}
	// /sys/devices/virtual and /sys/devices/system are not PCI root
	// complexes, and are populated separately.
	if root := parts[1]; root == "virtual" || root == "system" {
		return f, fmt.Errorf("AMD GPU PCI path %q is not below a PCI root complex", gpu.PCIPath)
	}
	f.pciPath = gpu.PCIPath
	f.bdf = parts[len(parts)-1]
	if !rdma.IsBDF(f.bdf) {
		return f, fmt.Errorf("AMD GPU PCI path %q does not name a PCI function", gpu.PCIPath)
	}
	if gpu.PCISlot != "" && gpu.PCISlot != f.bdf {
		return f, fmt.Errorf("AMD GPU PCI slot %q does not match PCI path %q", gpu.PCISlot, gpu.PCIPath)
	}
	f.driver = gpu.PCIDriver
	if f.driver == "" {
		f.driver = amdconf.DRMDriverName
	}
	if !isSafeSysName(f.driver) {
		return f, fmt.Errorf("AMD GPU %s has unsafe PCI driver name %q", f.bdf, f.driver)
	}
	if !amdgpu.IsDRMRenderMinorInRange(int64(gpu.RenderMinor)) {
		return f, fmt.Errorf("AMD GPU %s has invalid render minor %d", f.bdf, gpu.RenderMinor)
	}
	return f, nil
}

// kfdDevicePath is the canonical location of the KFD virtual device,
// relative to /sys.
const kfdDevicePath = "devices/virtual/kfd/kfd"

// buildAMDSysfsTree builds the AMD GPU sysfs hierarchy described by hs as a
// sysDirTree rooted at /sys. kfdMajor is the char-device major of the
// sandbox's /dev/kfd, or 0 if it is unknown; cores is the number of
// application CPUs.
func buildAMDSysfsTree(hs *amdconf.HostSettings, kfdMajor uint32, cores uint) (*sysDirTree, error) {
	root := newSysDirTree()
	if err := populateAMDSysfs(root, hs, kfdMajor, cores); err != nil {
		return nil, err
	}
	return root, nil
}

// populateAMDSysfs adds the AMD GPU sysfs hierarchy described by hs to root,
// which is rooted at /sys and may be shared with other snapshot-based sources
// (see sysDirTree). kfdMajor is the char-device major of the sandbox's
// /dev/kfd, or 0 if it is unknown; cores is the number of application CPUs.
//
// Entries that describe a GPU's PCI function (its attributes, its subsystem
// and driver links, and its /sys/bus/pci entries) may also be described
// identically by another source, e.g. the RDMA sysfs, which includes GPU PCI
// functions so that NCCL can locate them; every other entry is exclusive to
// the AMD GPU sysfs. Any other collision, including a snapshot path that
// passes through a file or symlink, is an error.
func populateAMDSysfs(root *sysDirTree, hs *amdconf.HostSettings, kfdMajor uint32, cores uint) error {
	// Entries exclusive to the AMD GPU sysfs; the shared ones are added by
	// addAMDGPU.
	const exclusive = false

	// 1. The KFD virtual device and its topology.
	kfd, err := root.getDir(kfdDevicePath)
	if err != nil {
		return err
	}
	// kfdDevicePath is 4 levels below /sys.
	if err := kfd.addSymlink("subsystem", "../../../../class/kfd", exclusive); err != nil {
		return err
	}
	if kfdMajor > 0 {
		if err := kfd.addFile("dev", fmt.Sprintf("%d:0\n", kfdMajor), exclusive); err != nil {
			return err
		}
		if err := kfd.addFile("uevent", fmt.Sprintf("MAJOR=%d\nMINOR=0\nDEVNAME=%s\n", kfdMajor, amdgpu.KFDDeviceName), exclusive); err != nil {
			return err
		}
		devChar, err := root.getDir("dev/char")
		if err != nil {
			return err
		}
		if err := devChar.addSymlink(fmt.Sprintf("%d:0", kfdMajor), "../../"+kfdDevicePath, exclusive); err != nil {
			return err
		}
	}
	classKFD, err := root.getDir("class/kfd")
	if err != nil {
		return err
	}
	if err := classKFD.addSymlink(amdgpu.KFDDeviceName, "../../"+kfdDevicePath, exclusive); err != nil {
		return err
	}

	topo, err := kfd.getDir("topology")
	if err != nil {
		return err
	}
	if err := topo.addFile("generation_id", hs.Topology.GenerationID, exclusive); err != nil {
		return err
	}
	if err := topo.addFile("system_properties", hs.Topology.SystemProperties, exclusive); err != nil {
		return err
	}
	nodes, err := topo.getDir("nodes")
	if err != nil {
		return err
	}
	for i := range hs.Topology.Nodes {
		node := &hs.Topology.Nodes[i]
		if err := addKFDNode(nodes, node); err != nil {
			return fmt.Errorf("KFD topology node %d: %w", node.Index, err)
		}
	}

	// 2. Each GPU's PCI function and its DRM render node.
	hasUserQ := false
	pciPaths := make(map[string]struct{}, len(hs.GPUs))
	for i := range hs.GPUs {
		gpu := &hs.GPUs[i]
		f, err := checkAMDGPU(gpu)
		if err != nil {
			return err
		}
		if _, ok := pciPaths[f.pciPath]; ok {
			return fmt.Errorf("duplicate AMD GPU PCI path %q", f.pciPath)
		}
		pciPaths[f.pciPath] = struct{}{}
		hasUserQ = hasUserQ || gpu.HasUserQ
		if err := addAMDGPU(root, gpu, &f, cores); err != nil {
			return fmt.Errorf("AMD GPU %s: %w", f.pciPath, err)
		}
	}

	// 3. The amdgpu.user_queue module parameter, which Mesa and ROCr read
	// to decide whether to use DRM user queues. Report them as disabled
	// unless they are usable on some exposed GPU.
	userQueue := "0\n"
	if hasUserQ {
		userQueue = fmt.Sprintf("%d\n", hs.UserQueueParam)
	}
	params, err := root.getDir("module/amdgpu/parameters")
	if err != nil {
		return err
	}
	return params.addFile("user_queue", userQueue, exclusive)
}

// addKFDNode adds the KFD topology node directory nodes/<node.Index>/.
func addKFDNode(nodes *sysDirTree, node *amdconf.KFDNodeSnapshot) error {
	const exclusive = false
	name := fmt.Sprintf("%d", node.Index)
	if nodes.entryKind(name) != "" {
		return fmt.Errorf("duplicate KFD topology node %d", node.Index)
	}
	n, err := nodes.getDir(name)
	if err != nil {
		return err
	}
	for _, f := range []struct{ name, val string }{
		{"gpu_id", fmt.Sprintf("%d\n", node.GPUID)},
		{"name", node.Name},
		{"properties", node.Properties},
	} {
		if err := n.addFile(f.name, f.val, exclusive); err != nil {
			return err
		}
	}
	// The kernel creates every per-node collection directory, even if it is
	// empty.
	type indexed struct {
		index uint32
		props string
	}
	collections := []struct {
		dir     string
		entries []indexed
	}{
		{dir: "mem_banks"},
		{dir: "caches"},
		{dir: "io_links"},
		{dir: "p2p_links"},
	}
	for _, mb := range node.MemBanks {
		collections[0].entries = append(collections[0].entries, indexed{mb.Index, mb.Properties})
	}
	for _, c := range node.Caches {
		collections[1].entries = append(collections[1].entries, indexed{c.Index, c.Properties})
	}
	for _, l := range node.IOLinks {
		collections[2].entries = append(collections[2].entries, indexed{l.Index, l.Properties})
	}
	for _, l := range node.P2PLinks {
		collections[3].entries = append(collections[3].entries, indexed{l.Index, l.Properties})
	}
	for _, c := range collections {
		d, err := n.getDir(c.dir)
		if err != nil {
			return err
		}
		for _, e := range c.entries {
			if err := d.addProperties(e.index, e.props); err != nil {
				return fmt.Errorf("%s: %w", c.dir, err)
			}
		}
	}
	return nil
}

// addAMDGPU adds the PCI function f of gpu, its DRM render node, and their
// /sys/class, /sys/dev/char and /sys/bus/pci entries to root.
func addAMDGPU(root *sysDirTree, gpu *amdconf.GPUInfo, f *amdPCIFunction, cores uint) error {
	const shared, exclusive = true, false

	// getDir fails if any component of the PCI path, including the
	// function's own directory, is already a file or symlink.
	fn, err := root.getDir(f.pciPath)
	if err != nil {
		return err
	}
	for _, name := range amdconf.MemoryTotalAttributes() {
		if total, ok := gpu.MemoryTotals[name]; ok {
			if err := fn.addFile(name, fmt.Sprintf("%d\n", total), exclusive); err != nil {
				return err
			}
		}
	}
	uevent := gpu.Uevent
	if uevent == "" {
		uevent = fmt.Sprintf("DRIVER=%s\nPCI_SLOT_NAME=%s\n", f.driver, f.bdf)
	}
	// Hardware identity attributes must agree with any existing entry.
	attrs := []struct{ name, val string }{
		{"vendor", fmt.Sprintf("0x%04x\n", gpu.VendorID)},
		{"device", fmt.Sprintf("0x%04x\n", gpu.DeviceID)},
		{"subsystem_vendor", fmt.Sprintf("0x%04x\n", gpu.SubsystemVendorID)},
		{"subsystem_device", fmt.Sprintf("0x%04x\n", gpu.SubsystemDeviceID)},
		{"revision", fmt.Sprintf("0x%02x\n", gpu.Revision)},
		{"uevent", uevent},
	}
	for _, a := range attrs {
		if err := fn.addFile(a.name, a.val, shared); err != nil {
			return err
		}
	}
	// gVisor presents a single NUMA node over CPUs 0..cores-1 to the
	// application (see buildNUMATopology).
	affinity := []struct{ name, val string }{
		{"numa_node", "0\n"},
	}
	if cores > 0 {
		affinity = append(affinity,
			struct{ name, val string }{"local_cpus", fullCPUMask(cores) + "\n"},
			struct{ name, val string }{"local_cpulist", cpuListString(0, cores)})
	}
	for _, a := range affinity {
		// The RDMA view of the same function (populateRDMASysfs) derives
		// its affinity attributes from the host NUMA topology, so that
		// GPU-to-NIC locality stays coherent for NCCL/RCCL. Keep its values
		// rather than failing on a mismatch. Entries of another kind still
		// collide in addFile.
		if _, ok := fn.files[a.name]; ok {
			continue
		}
		if err := fn.addFile(a.name, a.val, shared); err != nil {
			return err
		}
	}
	// depth of f.pciPath below /sys == number of "../" to reach /sys.
	depth := strings.Count(f.pciPath, "/") + 1
	if err := fn.addSymlink("subsystem", strings.Repeat("../", depth)+"bus/pci", shared); err != nil {
		return err
	}
	if err := fn.addSymlink("driver", strings.Repeat("../", depth)+"bus/pci/drivers/"+f.driver, shared); err != nil {
		return err
	}

	renderName := fmt.Sprintf("renderD%d", gpu.RenderMinor)
	renderRel := f.pciPath + "/drm/" + renderName
	if root.lookup(renderRel) != nil {
		return fmt.Errorf("duplicate DRM render node %q", renderRel)
	}
	render, err := root.getDir(renderRel)
	if err != nil {
		return err
	}
	if err := render.addFile("dev", fmt.Sprintf("%d:%d\n", amdgpu.DRMMajor, gpu.RenderMinor), exclusive); err != nil {
		return err
	}
	if err := render.addFile("uevent", fmt.Sprintf("MAJOR=%d\nMINOR=%d\nDEVNAME=dri/%s\nDEVTYPE=drm_minor\n", amdgpu.DRMMajor, gpu.RenderMinor, renderName), exclusive); err != nil {
		return err
	}
	// From <pciPath>/drm/renderD<N>, the PCI function directory is three
	// levels up plus its own name.
	if err := render.addSymlink("device", "../../../"+f.bdf, exclusive); err != nil {
		return err
	}
	// <pciPath>/drm/renderD<N> is two levels below <pciPath>.
	if err := render.addSymlink("subsystem", strings.Repeat("../", depth+2)+"class/drm", exclusive); err != nil {
		return err
	}

	for _, l := range []struct {
		dir, name, target string
		allowIdentical    bool
	}{
		{"class/drm", renderName, "../../" + renderRel, exclusive},
		{"dev/char", fmt.Sprintf("%d:%d", amdgpu.DRMMajor, gpu.RenderMinor), "../../" + renderRel, exclusive},
		{"bus/pci/devices", f.bdf, "../../../" + f.pciPath, shared},
		{"bus/pci/drivers/" + f.driver, f.bdf, "../../../../" + f.pciPath, shared},
	} {
		d, err := root.getDir(l.dir)
		if err != nil {
			return err
		}
		if err := d.addSymlink(l.name, l.target, l.allowIdentical); err != nil {
			return fmt.Errorf("/sys/%s: %w", l.dir, err)
		}
	}
	return nil
}

// addProperties adds the directory <index>/ containing a "properties" file
// with contents props to t.
func (t *sysDirTree) addProperties(index uint32, props string) error {
	name := fmt.Sprintf("%d", index)
	if t.entryKind(name) != "" {
		return fmt.Errorf("duplicate index %d", index)
	}
	d, err := t.getDir(name)
	if err != nil {
		return err
	}
	return d.addFile("properties", props, false /* allowIdentical */)
}
