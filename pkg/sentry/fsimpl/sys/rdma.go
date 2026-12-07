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
	"path"
	"slices"
	"strconv"
	"strings"

	"gvisor.dev/gvisor/pkg/bitmap"
	"gvisor.dev/gvisor/pkg/rdma"
)

// This file builds the RDMA sysfs surface from a rdma.Snapshot.
//
// The layout is path-identical to the host: one canonical subtree under
// /sys/devices/pci... holds every attribute, with the device-class
// directories (infiniband, infiniband_verbs, net) as real directories under
// their PCI leaf, exactly as the kernel lays them out. /sys/class/* and
// /sys/bus/pci/devices contain only symlinks into the canonical subtree,
// with kernel-identical relative targets. Fidelity matters because
// consumers resolve these links with realpath() and then navigate the
// resolved paths: libibverbs discovers devices via
// /sys/class/infiniband_verbs, and NCCL's topology discovery realpath()s
// /sys/class/infiniband/<dev>/device, walks the PCI hierarchy upward
// reading bridge attributes, and locates GPUs via
// "/sys/class/pci_bus/<bus>/../../<bdf>".
//
// Most attributes are static snapshots. Per-port dynamic state (link state,
// rate, and above all the RoCE GID table, which repopulates whenever the
// paired netdev's netns or addresses change) is served by reading host sysfs
// at access time; those host paths are bind-mounted into the sandbox's chroot.

// populateRDMASysfs adds the RDMA sysfs hierarchy described by snap to root,
// which is rooted at /sys and may be shared with other snapshot-based sources
// (see sysDirTree). cores is the number of application CPUs.
//
// Entries that describe a PCI function or bridge (its attributes, its
// subsystem and driver links, and its /sys/bus/pci entries) may also be
// described identically by another source, e.g. the AMD GPU sysfs for a GPU
// that NCCL needs to locate; every other entry is exclusive to RDMA.
func populateRDMASysfs(root *sysDirTree, snap *rdma.Snapshot, cores uint) error {
	// Entries shared with other PCI sources, and entries exclusive to RDMA.
	const shared, exclusive = true, false

	if len(snap.PCINodes) == 0 && len(snap.Devices) == 0 {
		return fmt.Errorf("RDMA snapshot contains no devices/ paths")
	}

	// driverByLeaf maps a leaf PCI function path to its kernel driver name
	// (from the DRIVER= line of the leaf's uevent). Used to synthesize the
	// device/driver symlink and /sys/bus/pci/drivers tree that libfabric's
	// EFA provider resolves during device discovery.
	driverByLeaf := map[string]string{}
	for i := range snap.Devices {
		leaf := snap.Devices[i].LeafPCI
		for _, n := range snap.PCINodes {
			if n.Path != leaf {
				continue
			}
			for _, line := range strings.Split(n.Attrs["uevent"], "\n") {
				if drv, ok := strings.CutPrefix(line, "DRIVER="); ok && rdma.SafeName(drv) {
					driverByLeaf[leaf] = drv
				}
			}
		}
	}

	// 1. The canonical PCI hierarchy with per-level static attributes, plus
	// the "subsystem" symlink every PCI device carries. NCCL and other
	// consumers classify a directory as a PCI device by following
	// subsystem to /sys/bus/pci; without it a device reads as "not a PCI
	// device" and topology discovery aborts. The link points into our own
	// synthesized /sys/bus/pci, so it is not a host escape hatch. The
	// bus/<bus> entry each device sits on is created for pci_bus below.
	hostNodes := hostCPUNodes(snap.NUMA)
	for _, n := range snap.PCINodes {
		if err := checkRelPath(n.Path); err != nil {
			return err
		}
		d, err := root.getDir(n.Path)
		if err != nil {
			return err
		}
		attrs := map[string]string{}
		for name, val := range n.Attrs {
			if rdma.SafeName(name) {
				attrs[name] = val
			}
		}
		// CPU-affinity attributes (from pciAttrNames) need to be rewritten.
		// gVisor presents just 1 NUMA node (over CPUs 0..cores-1) to the
		// application. A "-1" numa_node (device on no node) is preserved.
		// Devices keep their relative host locality: a device on the i-th of
		// the n host nodes with CPUs is local to the i-th of n shares of the
		// CPUs, so topology tools such as hwloc still group devices by host
		// node.
		first, end := uint(0), cores
		if v, ok := attrs["numa_node"]; ok && strings.TrimSpace(v) != "-1" {
			first, end = localCPUs(v, hostNodes, cores)
			attrs["numa_node"] = "0\n"
		}
		if _, ok := attrs["local_cpus"]; ok {
			attrs["local_cpus"] = cpuMask(first, end, cores) + "\n"
		}
		if _, ok := attrs["local_cpulist"]; ok {
			attrs["local_cpulist"] = cpuListString(first, end)
		}
		// Raw PCI config space (binary). hwloc reads it to rebuild the PCI
		// bridge hierarchy; without it aws-ofi-nccl's NCCL topology write fails.
		if n.Config != nil {
			attrs["config"] = string(n.Config)
		}
		for name, val := range attrs {
			if err := d.addFile(name, val, shared); err != nil {
				return fmt.Errorf("RDMA PCI node %q: %w", n.Path, err)
			}
		}
		// Root complexes (pciXXXX:YY) carry no subsystem link and sit on
		// no parent bus; only function directories (BDFs) do.
		if !rdma.IsBDF(path.Base(n.Path)) {
			continue
		}
		// depth of n.Path below /sys == number of "../" to reach /sys.
		depth := strings.Count(n.Path, "/") + 1
		if err := d.addSymlink("subsystem", strings.Repeat("../", depth)+"bus/pci", shared); err != nil {
			return fmt.Errorf("RDMA PCI node %q: %w", n.Path, err)
		}
		if drv, ok := driverByLeaf[n.Path]; ok {
			if err := d.addSymlink("driver", strings.Repeat("../", depth)+"bus/pci/drivers/"+drv, shared); err != nil {
				return fmt.Errorf("RDMA PCI node %q: %w", n.Path, err)
			}
			// /sys/bus/pci/drivers/<driver>/<bdf> back-symlinks (the
			// inverse of the device/driver link). libfabric's EFA provider
			// realpath's the driver dir to confirm the bound driver during
			// discovery.
			drvDir, err := root.getDir("bus/pci/drivers/" + drv)
			if err != nil {
				return err
			}
			if err := drvDir.addSymlink(path.Base(n.Path), "../../../../"+n.Path, shared); err != nil {
				return err
			}
		}
		if err := addPCIBus(root, n.Path); err != nil {
			return err
		}
		busDevices, err := root.getDir("bus/pci/devices")
		if err != nil {
			return err
		}
		if err := busDevices.addSymlink(path.Base(n.Path), "../../../"+n.Path, shared); err != nil {
			return err
		}
	}

	// 2. Per-device class subtrees under their PCI leaves.
	classIB, err := root.getDir("class/infiniband")
	if err != nil {
		return err
	}
	classUverbs, err := root.getDir("class/infiniband_verbs")
	if err != nil {
		return err
	}
	if snap.VerbsABIVersion != "" {
		if err := classUverbs.addFile("abi_version", snap.VerbsABIVersion, exclusive); err != nil {
			return err
		}
	}
	for i := range snap.Devices {
		dev := &snap.Devices[i]
		if err := checkRelPath(dev.LeafPCI); err != nil {
			return err
		}
		if !rdma.SafeName(dev.IBDev) || !rdma.SafeName(dev.Uverbs) {
			return fmt.Errorf("unsafe RDMA device names %q/%q", dev.IBDev, dev.Uverbs)
		}
		// From <leaf>/<classdir>/<name>, the PCI function directory is
		// three levels up plus its own name.
		deviceLink := "../../../" + path.Base(dev.LeafPCI)

		// infiniband/<ibdev>/
		ibRel := dev.LeafPCI + "/infiniband/" + dev.IBDev
		if root.lookup(ibRel) != nil {
			return fmt.Errorf("duplicate RDMA device %q", ibRel)
		}
		ib, err := root.getDir(ibRel)
		if err != nil {
			return err
		}
		for name, val := range dev.IBAttrs {
			if rdma.SafeName(name) {
				if err := ib.addFile(name, val, exclusive); err != nil {
					return fmt.Errorf("RDMA device %q: %w", dev.IBDev, err)
				}
			}
		}
		if err := ib.addSymlink("device", deviceLink, exclusive); err != nil {
			return fmt.Errorf("RDMA device %q: %w", dev.IBDev, err)
		}
		if err := addPorts(ib, dev); err != nil {
			return fmt.Errorf("RDMA device %q: %w", dev.IBDev, err)
		}
		if err := classIB.addSymlink(dev.IBDev, "../../"+ibRel, exclusive); err != nil {
			return err
		}

		// infiniband_verbs/<uverbsN>/
		uvRel := dev.LeafPCI + "/infiniband_verbs/" + dev.Uverbs
		if root.lookup(uvRel) != nil {
			return fmt.Errorf("duplicate RDMA uverbs device %q", uvRel)
		}
		uv, err := root.getDir(uvRel)
		if err != nil {
			return err
		}
		// IBDev is the trimmed device name (it is also a path component); the
		// sysfs "ibdev" file holds that name followed by a newline. dev and
		// abi_version were snapshotted verbatim, so they already carry the
		// host's trailing newline.
		//
		// The RDMA proxy registers the uverbs device at the host's fixed
		// IB uverbs major (IB_UVERBS_MAJOR), so the host "major:minor" in
		// dev already matches the guest /dev/infiniband node and needs no
		// rewrite.
		for _, f := range []struct{ name, val string }{
			{"ibdev", dev.IBDev + "\n"},
			{"abi_version", dev.ABIVersion},
			{"dev", dev.Dev},
		} {
			if err := uv.addFile(f.name, f.val, exclusive); err != nil {
				return fmt.Errorf("RDMA uverbs device %q: %w", dev.Uverbs, err)
			}
		}
		if err := uv.addSymlink("device", deviceLink, exclusive); err != nil {
			return fmt.Errorf("RDMA uverbs device %q: %w", dev.Uverbs, err)
		}
		if err := classUverbs.addSymlink(dev.Uverbs, "../../"+uvRel, exclusive); err != nil {
			return err
		}

		// net/<name>/. A netdev belongs to the PCI function rather than to
		// the IB device, so several IB devices of the same function (e.g.
		// the ports of a multi-port HCA) may list it identically.
		for _, nd := range dev.NetDevs {
			if !rdma.SafeName(nd.Name) {
				continue
			}
			netRel := dev.LeafPCI + "/net/" + nd.Name
			nt, err := root.getDir(netRel)
			if err != nil {
				return err
			}
			for name, val := range nd.Attrs {
				if rdma.SafeName(name) {
					if err := nt.addFile(name, val, shared); err != nil {
						return fmt.Errorf("RDMA netdev %q: %w", nd.Name, err)
					}
				}
			}
			for name, errno := range nd.ErrAttrs {
				if rdma.SafeName(name) && errno > 0 {
					if err := nt.addErrFile(name, errno, shared); err != nil {
						return fmt.Errorf("RDMA netdev %q: %w", nd.Name, err)
					}
				}
			}
			if err := nt.addSymlink("device", deviceLink, shared); err != nil {
				return fmt.Errorf("RDMA netdev %q: %w", nd.Name, err)
			}
			classNet, err := root.getDir("class/net")
			if err != nil {
				return err
			}
			if err := classNet.addSymlink(nd.Name, "../../"+netRel, shared); err != nil {
				return err
			}
		}
	}
	// pci_bus and subsystem entries are created for every BDF node in the
	// loop above; GPU leaves are already in snap.PCINodes, so they are
	// covered without special handling here.
	return nil
}

// addPorts populates <ibdev>/ports/<n>/ with static attributes and
// live host-backed files (GIDs, GID attributes, P_Keys, state, counters).
func addPorts(ib *sysDirTree, dev *rdma.Device) error {
	const exclusive = false
	for num, port := range dev.Ports {
		if !rdma.SafeName(num) {
			continue
		}
		hostBase := path.Join("/sys/class/infiniband", dev.IBDev, "ports", num)
		p, err := ib.getDir("ports/" + num)
		if err != nil {
			return err
		}
		for name, val := range port.StaticAttrs {
			if rdma.SafeName(name) {
				if err := p.addFile(name, val, exclusive); err != nil {
					return fmt.Errorf("port %s: %w", num, err)
				}
			}
		}
		for _, name := range port.LiveAttrs {
			if rdma.SafeName(name) {
				if err := p.addHostFile(name, path.Join(hostBase, name), exclusive); err != nil {
					return fmt.Errorf("port %s: %w", num, err)
				}
			}
		}
		// Every port has these directories, even if they are empty.
		for _, dir := range []string{"gids", "gid_attrs/types", "gid_attrs/ndevs"} {
			if _, err := p.getDir(dir); err != nil {
				return fmt.Errorf("port %s: %w", num, err)
			}
		}
		for _, c := range []struct {
			dirs  []string
			names []string
		}{
			{[]string{"gids", "gid_attrs/types", "gid_attrs/ndevs"}, port.GIDNames},
			{[]string{"pkeys"}, port.PKeyNames},
			{[]string{"counters"}, port.CounterNames},
			{[]string{"hw_counters"}, port.HWCounterNames},
		} {
			for _, name := range c.names {
				if !rdma.SafeName(name) {
					continue
				}
				for _, dir := range c.dirs {
					d, err := p.getDir(dir)
					if err != nil {
						return fmt.Errorf("port %s: %w", num, err)
					}
					if err := d.addHostFile(name, path.Join(hostBase, dir, name), exclusive); err != nil {
						return fmt.Errorf("port %s: %w", num, err)
					}
				}
			}
		}
	}
	return nil
}

// addPCIBus creates <parent-of-leaf>/pci_bus/<bus> (the kernel places a
// bus directory inside the bridge that creates the bus) and the
// /sys/class/pci_bus/<bus> symlink. NCCL resolves GPU and NIC positions via
// "/sys/class/pci_bus/<bus>/../../<bdf>". Every function on a bus describes
// the same entries.
//
// Precondition: rdma.IsBDF(path.Base(leaf)) == true
func addPCIBus(root *sysDirTree, leaf string) error {
	base := path.Base(leaf)
	i := strings.LastIndex(base, ":")
	if i < 0 {
		panic(fmt.Sprintf("RDMA leaf %q is not a PCI BDF", leaf))
	}
	bus := base[:i] // "0000:0c" of "0000:0c:00.0"
	parent := path.Dir(leaf)
	if _, err := root.getDir(parent + "/pci_bus/" + bus); err != nil {
		return err
	}
	classPCIBus, err := root.getDir("class/pci_bus")
	if err != nil {
		return err
	}
	return classPCIBus.addSymlink(bus, "../../"+parent+"/pci_bus/"+bus, true /* allowIdentical */)
}

// hostCPUNodes returns the host's NUMA nodes with CPUs in ascending order.
// Memory-only nodes (e.g. CXL or HBM) have no CPUs to share.
func hostCPUNodes(numa *rdma.NUMA) []uint32 {
	if numa == nil {
		return nil
	}
	// 1024 is Linux's largest MAX_NUMNODES.
	nodes, err := bitmap.ParseList(numa.Aggregate["has_cpu"], 1024)
	if err != nil {
		return nil
	}
	return nodes.ToSlice()
}

// localCPUs returns the share [first, end) of CPUs 0..cores-1 that is local
// to a device on host NUMA node numaNode. hostNodes are the host nodes with
// CPUs, one share each. All CPUs are local if the device's node is not one of
// them, there is a single one, or there are too few CPUs to share.
func localCPUs(numaNode string, hostNodes []uint32, cores uint) (first, end uint) {
	n := uint(len(hostNodes))
	node, err := strconv.ParseUint(strings.TrimSpace(numaNode), 10, 32)
	i := slices.Index(hostNodes, uint32(node))
	if err != nil || i < 0 || n < 2 || cores < n {
		return 0, cores
	}
	return uint(i) * cores / n, (uint(i) + 1) * cores / n
}

// checkRelPath validates a snapshot-provided sysfs-relative path: rooted
// under devices/, with every component a safe name (see SafeName).
func checkRelPath(relPath string) error {
	if !strings.HasPrefix(relPath, "devices/") {
		return fmt.Errorf("RDMA sysfs path %q is not under devices/", relPath)
	}
	for _, part := range strings.Split(relPath, "/") {
		if !rdma.SafeName(part) {
			return fmt.Errorf("RDMA sysfs path %q contains unsafe component %q", relPath, part)
		}
	}
	return nil
}
