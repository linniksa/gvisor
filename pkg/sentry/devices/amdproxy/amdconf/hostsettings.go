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

package amdconf

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/log"
)

// SnapshotPath is the location inside the sandbox chroot where the serialized
// HostSettings are stored. Needed to communicate this information across the
// boot process re-exec boundary.
const SnapshotPath = "/var/lib/gvisor/amdproxy_host_settings.json"

// Sysfs paths, relative to the sysfs root (normally "/sys").
const (
	// KFDTopologyPath is the canonical location of the KFD topology.
	// /sys/class/kfd/kfd is a symlink to /sys/devices/virtual/kfd/kfd.
	KFDTopologyPath = "devices/virtual/kfd/kfd/topology"

	// kfdClassTopologyPath is the fallback location of the KFD topology,
	// used if KFDTopologyPath does not exist.
	kfdClassTopologyPath = "class/kfd/kfd/topology"

	// amdgpuUserQueueParamPath is the amdgpu.user_queue module parameter:
	// -1 = auto (default), 0 = disabled, 1 = enabled, 2 = user queues only.
	amdgpuUserQueueParamPath = "module/amdgpu/parameters/user_queue"
)

// PCIVendorAMD is the PCI vendor ID of AMD/ATI GPUs.
const PCIVendorAMD = 0x1002

// UserQueueParamAuto is the default (auto) value of the amdgpu.user_queue
// module parameter, also used when the parameter is absent.
const UserQueueParamAuto int32 = -1

// KFDABIVersion is a KFD ioctl ABI version, as returned by
// AMDKFD_IOC_GET_VERSION.
//
// +stateify savable
type KFDABIVersion struct {
	Major uint32 `json:"major"`
	Minor uint32 `json:"minor"`
}

// GPUInfo describes one host AMD GPU (KFD GPU node) that is exposed to the
// sandbox.
//
// +stateify savable
type GPUInfo struct {
	// GPUID is the KFD gpu_id of the GPU. It is the handle used by KFD
	// ioctls and is not renumbered.
	GPUID uint32 `json:"gpu_id"`

	// NodeIndex is the index of the GPU's node in the sandbox's (filtered)
	// KFD topology.
	NodeIndex uint32 `json:"node_index"`

	// HostNodeIndex is the index of the GPU's node in the host's KFD
	// topology.
	HostNodeIndex uint32 `json:"host_node_index"`

	// RenderMinor is the DRM render node minor (/dev/dri/renderD<N>).
	RenderMinor uint32 `json:"render_minor"`

	// GfxTargetVersion is the KFD gfx_target_version, e.g. 110501.
	GfxTargetVersion uint32 `json:"gfx_target_version"`

	// GfxTarget is GfxTargetVersion as a processor name, e.g. "gfx1151".
	GfxTarget string `json:"gfx_target"`

	// Supported is IsSupportedGfxTarget(GfxTargetVersion). It can only be
	// false if unsupported hardware was explicitly allowed.
	Supported bool `json:"supported"`

	// DRMDriverName and DRMVersion* are the results of DRM_IOCTL_VERSION on
	// the render node.
	DRMDriverName        string `json:"drm_driver_name"`
	DRMVersionMajor      int32  `json:"drm_version_major"`
	DRMVersionMinor      int32  `json:"drm_version_minor"`
	DRMVersionPatchlevel int32  `json:"drm_version_patchlevel"`

	// HasUserQ is true if DRM user queues (DRM_AMDGPU_USERQ*) are usable on
	// this GPU: the DRM driver is at least 3.MinDRMUserQDriverMinor, the
	// amdgpu.user_queue module parameter does not disable them, and the
	// device reports user queue support.
	HasUserQ bool `json:"has_userq"`

	// PCISlot is the PCI address (BDF) of the GPU, e.g. "0000:c3:00.0".
	PCISlot string `json:"pci_slot"`

	// PCIPath is the resolved sysfs path of the GPU's PCI function,
	// relative to the sysfs root, e.g.
	// "devices/pci0000:00/0000:00:08.1/0000:c3:00.0".
	PCIPath string `json:"pci_path"`

	// PCI identity, parsed from the corresponding sysfs attributes.
	VendorID          uint32 `json:"vendor_id"`
	DeviceID          uint32 `json:"device_id"`
	SubsystemVendorID uint32 `json:"subsystem_vendor_id"`
	SubsystemDeviceID uint32 `json:"subsystem_device_id"`
	Revision          uint32 `json:"revision"`

	// PCIDriver is the DRIVER= field of the PCI function's uevent.
	PCIDriver string `json:"pci_driver"`

	// Uevent is the verbatim contents of the PCI function's uevent file.
	Uevent string `json:"uevent"`

	// GBAddrConfig is the KFD tile layout of a selected compute GPU.
	GBAddrConfig uint32            `json:"gb_addr_config,omitempty"`
	MemoryTotals map[string]uint64 `json:"memory_totals,omitempty"`
}

// MemoryTotalAttributes names the static heap capacity files for a selected GPU.
func MemoryTotalAttributes() [3]string {
	return [3]string{"mem_info_vram_total", "mem_info_vis_vram_total", "mem_info_gtt_total"}
}

// KFDMemBankSnapshot is one KFD topology memory bank
// (nodes/<n>/mem_banks/<m>).
//
// +stateify savable
type KFDMemBankSnapshot struct {
	// Index is the bank's directory index.
	Index uint32 `json:"index"`
	// Properties is the verbatim contents of the properties file.
	Properties string `json:"properties"`
	// Parsed from Properties.
	HeapType    uint32 `json:"heap_type"`
	SizeInBytes uint64 `json:"size_in_bytes"`
	Flags       uint32 `json:"flags"`
}

// KFDCacheSnapshot is one KFD topology cache (nodes/<n>/caches/<m>).
//
// +stateify savable
type KFDCacheSnapshot struct {
	// Index is the cache's directory index.
	Index uint32 `json:"index"`
	// Properties is the verbatim contents of the properties file.
	Properties string `json:"properties"`
	// Parsed from Properties.
	Level uint32 `json:"level"`
	Size  uint32 `json:"size"`
	Type  uint32 `json:"type"`
}

// KFDIOLinkSnapshot is one KFD topology IO link or P2P link
// (nodes/<n>/io_links/<m> or nodes/<n>/p2p_links/<m>).
//
// +stateify savable
type KFDIOLinkSnapshot struct {
	// Index is the link's (renumbered) directory index.
	Index uint32 `json:"index"`
	// HostIndex is the link's directory index on the host.
	HostIndex uint32 `json:"host_index"`
	// Properties is the contents of the properties file, with node_from
	// and node_to rewritten to sandbox node indices.
	Properties string `json:"properties"`
	// Parsed from Properties; NodeFrom and NodeTo are sandbox node indices.
	Type     uint32 `json:"type"`
	NodeFrom uint32 `json:"node_from"`
	NodeTo   uint32 `json:"node_to"`
	Weight   uint32 `json:"weight"`
	Flags    uint32 `json:"flags"`
}

// KFDNodeSnapshot is one KFD topology node (nodes/<n>).
//
// +stateify savable
type KFDNodeSnapshot struct {
	// Index is the node's index in the sandbox's (filtered) topology.
	Index uint32 `json:"index"`
	// HostIndex is the node's index in the host topology.
	HostIndex uint32 `json:"host_index"`
	// GPUID is the contents of the gpu_id file; 0 for CPU nodes.
	GPUID uint32 `json:"gpu_id"`
	// Name is the verbatim contents of the name file.
	Name string `json:"name"`
	// Properties is the contents of the properties file. All bytes are
	// preserved verbatim (including whitespace and line endings) except the
	// values of every occurrence of: io_links_count and p2p_links_count,
	// which are updated to the number of surviving links, and, for GPU
	// nodes, capability, from which HSA_CAP_SVMAPI_SUPPORTED is cleared.
	Properties string `json:"properties"`

	// Capability is the (masked) capability property.
	Capability uint64 `json:"capability"`
	// HostCapability is the host's unmasked capability property.
	HostCapability uint64 `json:"host_capability"`

	// Selected properties, parsed from Properties.
	GfxTargetVersion uint32 `json:"gfx_target_version"`
	DRMRenderMinor   int32  `json:"drm_render_minor"`
	VendorID         uint32 `json:"vendor_id"`
	DeviceID         uint32 `json:"device_id"`
	LocationID       uint32 `json:"location_id"`
	Domain           uint32 `json:"domain"`
	LocalMemSize     uint64 `json:"local_mem_size"`
	CWSRSize         uint32 `json:"cwsr_size"`
	CtlStackSize     uint32 `json:"ctl_stack_size"`
	EOPBufferSize    uint32 `json:"eop_buffer_size"`
	DebugMemorySize  uint32 `json:"debug_memory_size"`

	MemBanks []KFDMemBankSnapshot `json:"mem_banks"`
	Caches   []KFDCacheSnapshot   `json:"caches"`
	IOLinks  []KFDIOLinkSnapshot  `json:"io_links"`
	P2PLinks []KFDIOLinkSnapshot  `json:"p2p_links"`
}

// IsGPU returns true if n is a GPU node.
func (n *KFDNodeSnapshot) IsGPU() bool {
	return n.GPUID != 0
}

// KFDTopologySnapshot is the sandbox's view of the host KFD topology
// (/sys/devices/virtual/kfd/kfd/topology), restricted to CPU nodes and the
// GPU nodes exposed to the sandbox.
//
// +stateify savable
type KFDTopologySnapshot struct {
	// GenerationID is the verbatim contents of generation_id.
	GenerationID string `json:"generation_id"`
	// SystemProperties is the contents of system_properties, with num_nodes
	// (if present) updated to len(Nodes).
	SystemProperties string `json:"system_properties"`
	// NumNodes is len(Nodes).
	NumNodes uint32 `json:"num_nodes"`
	// HostNumNodes is the number of nodes in the host topology.
	HostNumNodes uint32 `json:"host_num_nodes"`
	// Nodes is indexed by KFDNodeSnapshot.Index.
	Nodes []KFDNodeSnapshot `json:"nodes"`
}

// HostSettings contains properties of the host AMD GPU driver stack that
// must be observed before filter installation, or entering a chroot or
// pivot_root.
//
// +stateify savable
type HostSettings struct {
	// KFDVersion is the host KFD ioctl ABI version.
	KFDVersion KFDABIVersion `json:"kfd_version"`

	// HasCreateProcess is true if the host KFD supports
	// AMDKFD_IOC_CREATE_PROCESS (KFD ABI >= 1.CreateProcessMinKFDMinor).
	HasCreateProcess bool `json:"has_create_process"`

	// AllowUnsupported is true if unsupported hardware or driver versions
	// were explicitly allowed during collection.
	AllowUnsupported bool `json:"allow_unsupported"`

	// UserQueueParam is the value of the amdgpu.user_queue module
	// parameter, or UserQueueParamAuto if it is absent.
	UserQueueParam int32 `json:"user_queue_param"`

	// Topology is the filtered KFD topology.
	Topology KFDTopologySnapshot `json:"topology"`

	// GPUs are the GPUs exposed to the sandbox, ordered by NodeIndex.
	GPUs []GPUInfo `json:"gpus"`
}

// AllowedGPUIDs returns the KFD gpu_ids of the GPUs exposed to the sandbox.
func (h *HostSettings) AllowedGPUIDs() []uint32 {
	ids := make([]uint32, 0, len(h.GPUs))
	for i := range h.GPUs {
		ids = append(ids, h.GPUs[i].GPUID)
	}
	return ids
}

// AllowedRenderMinors returns the DRM render node minors of the GPUs exposed
// to the sandbox.
func (h *HostSettings) AllowedRenderMinors() []uint32 {
	minors := make([]uint32, 0, len(h.GPUs))
	for i := range h.GPUs {
		minors = append(minors, h.GPUs[i].RenderMinor)
	}
	return minors
}

// HasGPUID returns true if the GPU with the given KFD gpu_id is exposed to
// the sandbox.
func (h *HostSettings) HasGPUID(gpuID uint32) bool {
	_, ok := h.GPUByID(gpuID)
	return ok
}

// GPUByRenderMinor returns the exposed GPU with the given DRM render minor.
func (h *HostSettings) GPUByRenderMinor(minor uint32) (GPUInfo, bool) {
	for i := range h.GPUs {
		if h.GPUs[i].RenderMinor == minor {
			return h.GPUs[i], true
		}
	}
	return GPUInfo{}, false
}

// GPUByID returns the exposed GPU with the given KFD gpu_id.
func (h *HostSettings) GPUByID(gpuID uint32) (GPUInfo, bool) {
	if gpuID == 0 {
		return GPUInfo{}, false
	}
	for i := range h.GPUs {
		if h.GPUs[i].GPUID == gpuID {
			return h.GPUs[i], true
		}
	}
	return GPUInfo{}, false
}

// SupportsDRMUserQ returns true if DRM user queues are usable on every GPU
// exposed to the sandbox.
func (h *HostSettings) SupportsDRMUserQ() bool {
	if len(h.GPUs) == 0 {
		return false
	}
	for i := range h.GPUs {
		if !h.GPUs[i].HasUserQ {
			return false
		}
	}
	return true
}

// FilterByRenderMinors returns a copy of h that only exposes the GPUs with the
// given DRM render node minors, each of which must be exposed by h. CPU nodes
// are kept. As during collection (see buildTopology), surviving topology
// nodes are re-indexed 0..N-1, links to dropped nodes are removed, surviving
// links are re-indexed 0..M-1 per node, and the affected properties
// (num_nodes, io_links_count, p2p_links_count, node_from and node_to) are
// rewritten. h is not modified.
func (h *HostSettings) FilterByRenderMinors(renderMinors []uint32) (*HostSettings, error) {
	if h == nil {
		return nil, fmt.Errorf("no AMD GPU host settings")
	}
	if len(renderMinors) == 0 {
		return nil, fmt.Errorf("no render minors requested")
	}
	// keepNodes maps the topology node indices of the requested GPUs to
	// their render minors.
	keepNodes := make(map[uint32]uint32, len(renderMinors))
	wantMinors := make(map[uint32]bool, len(renderMinors))
	for _, minor := range renderMinors {
		if wantMinors[minor] {
			continue
		}
		gpu, ok := h.GPUByRenderMinor(minor)
		if !ok {
			return nil, fmt.Errorf("render minor %d is not exposed (exposed render minors: %v)", minor, h.AllowedRenderMinors())
		}
		wantMinors[minor] = true
		keepNodes[gpu.NodeIndex] = minor
	}

	out := *h
	out.Topology.Nodes = nil
	out.GPUs = nil
	// remap maps old to new node indices of surviving nodes.
	remap := make(map[uint32]uint32, len(h.Topology.Nodes))
	var kept []*KFDNodeSnapshot
	for i := range h.Topology.Nodes {
		n := &h.Topology.Nodes[i]
		if n.IsGPU() {
			minor, ok := keepNodes[n.Index]
			if !ok {
				continue
			}
			if n.DRMRenderMinor < 0 || uint32(n.DRMRenderMinor) != minor {
				return nil, fmt.Errorf("KFD topology node %d has render minor %d, but GPU with render minor %d claims it", n.Index, n.DRMRenderMinor, minor)
			}
			delete(keepNodes, n.Index)
		}
		remap[n.Index] = uint32(len(kept))
		kept = append(kept, n)
	}
	for nodeIndex, minor := range keepNodes {
		return nil, fmt.Errorf("GPU with render minor %d has no GPU node %d in the KFD topology", minor, nodeIndex)
	}

	out.Topology.Nodes = make([]KFDNodeSnapshot, 0, len(kept))
	for i, old := range kept {
		n := *old
		n.Index = uint32(i)
		n.MemBanks = slices.Clone(old.MemBanks)
		n.Caches = slices.Clone(old.Caches)
		var err error
		if n.IOLinks, err = filterLinks(old.IOLinks, remap); err != nil {
			return nil, fmt.Errorf("KFD topology node %d io_links: %w", old.Index, err)
		}
		if n.P2PLinks, err = filterLinks(old.P2PLinks, remap); err != nil {
			return nil, fmt.Errorf("KFD topology node %d p2p_links: %w", old.Index, err)
		}
		if n.Properties, err = rewriteKFDProperty(old.Properties, map[string]uint64{
			"io_links_count":  uint64(len(n.IOLinks)),
			"p2p_links_count": uint64(len(n.P2PLinks)),
		}); err != nil {
			return nil, fmt.Errorf("KFD topology node %d: %w", old.Index, err)
		}
		out.Topology.Nodes = append(out.Topology.Nodes, n)
	}
	out.Topology.NumNodes = uint32(len(out.Topology.Nodes))
	var err error
	if out.Topology.SystemProperties, err = rewriteKFDProperty(h.Topology.SystemProperties, map[string]uint64{
		"num_nodes": uint64(out.Topology.NumNodes),
	}); err != nil {
		return nil, fmt.Errorf("system_properties: %w", err)
	}

	for _, gpu := range h.GPUs {
		if !wantMinors[gpu.RenderMinor] {
			continue
		}
		gpu.NodeIndex = remap[gpu.NodeIndex]
		out.GPUs = append(out.GPUs, gpu)
	}
	return &out, nil
}

// filterLinks returns copies of the links whose endpoints both survive in
// remap (which maps old to new node indices), re-indexed from 0, with
// node_from and node_to rewritten to the new node indices.
func filterLinks(links []KFDIOLinkSnapshot, remap map[uint32]uint32) ([]KFDIOLinkSnapshot, error) {
	var out []KFDIOLinkSnapshot
	for _, l := range links {
		from, okFrom := remap[l.NodeFrom]
		to, okTo := remap[l.NodeTo]
		if !okFrom || !okTo {
			continue
		}
		text, err := rewriteKFDProperty(l.Properties, map[string]uint64{"node_from": uint64(from), "node_to": uint64(to)})
		if err != nil {
			return nil, fmt.Errorf("link %d: %w", l.Index, err)
		}
		l.Index = uint32(len(out))
		l.NodeFrom = from
		l.NodeTo = to
		l.Properties = text
		out = append(out, l)
	}
	return out, nil
}

// rewriteKFDProperty returns the KFD sysfs properties text with the values of
// the present properties in updates replaced (see kfdProperties.rewrite).
func rewriteKFDProperty(text string, updates map[string]uint64) (string, error) {
	props, err := parseProperties(text)
	if err != nil {
		return "", err
	}
	return props.rewrite(updates)
}

// Save serializes h to dst, creating parent directories.
func (h *HostSettings) Save(dst string) error {
	if h == nil {
		return fmt.Errorf("saving AMD GPU host settings to %q: nil host settings", dst)
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("creating %q: %w", dir, err)
	}
	b, err := json.Marshal(h)
	if err != nil {
		return fmt.Errorf("marshaling AMD GPU host settings: %w", err)
	}
	return os.WriteFile(dst, b, 0644)
}

// LoadHostSettings deserializes HostSettings from src. Returns (nil, nil) if
// the file does not exist.
func LoadHostSettings(src string) (*HostSettings, error) {
	b, err := os.ReadFile(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h HostSettings
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("unmarshaling AMD GPU host settings %q: %w", src, err)
	}
	return &h, nil
}

// DRMVersionInfo is the result of DRM_IOCTL_VERSION.
type DRMVersionInfo struct {
	Name       string
	Major      int32
	Minor      int32
	Patchlevel int32
}

// HostDeviceProber queries host AMD GPU device files. It is an interface so
// that host collection can be tested without AMD hardware.
type HostDeviceProber interface {
	// KFDVersion returns the result of AMDKFD_IOC_GET_VERSION on /dev/kfd.
	KFDVersion() (KFDABIVersion, error)
	GBAddrConfig(gpuID uint32) (uint32, error)

	// DRMVersion returns the result of DRM_IOCTL_VERSION on
	// /dev/dri/renderD<renderMinor>.
	DRMVersion(renderMinor uint32) (DRMVersionInfo, error)

	// DRMUserQSupported returns true if the amdgpu device behind
	// /dev/dri/renderD<renderMinor> reports DRM user queue support
	// (AMDGPU_INFO_DEV_INFO userq_ip_mask != 0). It is only called if the
	// DRM driver version is at least 3.MinDRMUserQDriverMinor.
	DRMUserQSupported(renderMinor uint32) (bool, error)
}

// CollectOptions controls GPU selection, ABI validation, and user queue probing.
type CollectOptions struct {
	AllowedRenderMinors []uint32
	AllowUnsupported    bool
	ProbeUserQ          bool
	ProbeTileConfig     bool
}

// CollectHostSettings collects HostSettings from the host's /sys and /dev.
// See CollectHostSettingsFromSysfs.
func CollectHostSettings(allowedRenderMinors []uint32, allowUnsupported bool) (*HostSettings, error) {
	return CollectHostSettingsWithOptions(CollectOptions{AllowedRenderMinors: allowedRenderMinors, AllowUnsupported: allowUnsupported, ProbeUserQ: true})
}

// CollectHostSettingsWithOptions collects host settings from /sys and /dev.
func CollectHostSettingsWithOptions(opts CollectOptions) (*HostSettings, error) {
	return CollectHostSettingsFromSysfsWithOptions("/sys", NewHostDeviceProber(), opts)
}

// maxCollectAttempts bounds the number of collection attempts when the KFD
// topology changes (e.g. a GPU is hot-added or removed) during collection.
const maxCollectAttempts = 3

// collectAttemptHook, if non-nil, is called by each collection attempt right
// after it has read the host topology, whether or not that succeeded. Tests
// use it to simulate topology changes during collection.
var collectAttemptHook func(attempt int)

// CollectHostSettingsFromSysfs collects HostSettings by reading the KFD
// topology and DRM/PCI attributes from sysfs rooted at sysRoot and querying
// device files through probe.
//
// If allowedRenderMinors is non-empty, only the GPU nodes whose
// drm_render_minor is in allowedRenderMinors are exposed, and every
// requested minor must be positively identified in the topology. Only the
// identity (gpu_id and properties) of other GPU nodes is read, and GPU nodes
// whose identity cannot be read at all (for example because KFD denies
// access to GPUs outside the collector's device cgroup) are skipped.
// Otherwise, all host AMD GPU nodes are exposed, every one must be fully
// readable, and there must be at least one. CPU nodes are always kept (with
// their memory banks, caches and the links that survive filtering), since
// libhsakmt requires CPU node connectivity.
//
// Every exposed render node must be a DRM render node (/sys/class/drm/
// renderD<N> with device number DRMMajor:N) driven by the amdgpu DRM
// driver, whose PCI identity matches its KFD node. Unless allowUnsupported is
// true, the KFD ABI version, every exposed GPU's gfx_target_version and every
// exposed render node's amdgpu DRM driver version must also be supported;
// allowUnsupported relaxes only these version gates.
//
// The topology's generation_id is read before and after collection. If it
// changed, the result could mix two topologies, so it is discarded and
// collection is retried, up to maxCollectAttempts times in total.
//
// HSA_CAP_SVMAPI_SUPPORTED is always masked out of exposed GPU nodes'
// capability, so that libhsakmt uses explicit BO and USERPTR allocations
// rather than HMM-based SVM.
func CollectHostSettingsFromSysfs(sysRoot string, probe HostDeviceProber, allowedRenderMinors []uint32, allowUnsupported bool) (*HostSettings, error) {
	return CollectHostSettingsFromSysfsWithOptions(sysRoot, probe, CollectOptions{AllowedRenderMinors: allowedRenderMinors, AllowUnsupported: allowUnsupported, ProbeUserQ: true})
}

// CollectHostSettingsFromSysfsWithOptions collects host settings using opts.
func CollectHostSettingsFromSysfsWithOptions(sysRoot string, probe HostDeviceProber, opts CollectOptions) (*HostSettings, error) {
	if probe == nil {
		return nil, errors.New("no host device prober")
	}
	if r, err := filepath.EvalSymlinks(sysRoot); err == nil {
		sysRoot = r
	}
	want, err := normalizeRenderMinors(opts.AllowedRenderMinors)
	if err != nil {
		return nil, err
	}

	// KFD ABI version.
	kfdVer, err := probe.KFDVersion()
	if err != nil {
		return nil, fmt.Errorf("querying KFD ABI version: %w", err)
	}
	if !IsSupportedKFDVersion(kfdVer) {
		if !opts.AllowUnsupported {
			return nil, fmt.Errorf("unsupported KFD ABI version %s: need %d.%d or later", kfdVer, SupportedKFDMajorVersion, MinKFDMinorVersion)
		}
		log.Warningf("SECURITY: amdproxy is using unsupported KFD ABI version %s", kfdVer)
	}

	topoDir, err := findTopologyDir(sysRoot)
	if err != nil {
		return nil, err
	}
	userQueueParam, err := readUserQueueParam(sysRoot)
	if err != nil {
		return nil, err
	}

	generationPath := path.Join(topoDir, "generation_id")
	var changes []string
	for attempt := 1; attempt <= maxCollectAttempts; attempt++ {
		before, err := mustReadAttr(generationPath)
		if err != nil {
			return nil, err
		}
		settings, collectErr := collectAttempt(sysRoot, topoDir, before, probe, want, kfdVer, userQueueParam, opts, attempt)
		// Re-read the generation after the final node read and device
		// probe. Only if it is unchanged did the whole attempt observe one
		// topology; a failure is then genuine rather than a symptom of the
		// topology changing underneath it.
		after, err := mustReadAttr(generationPath)
		if err != nil {
			return nil, fmt.Errorf("re-reading KFD topology generation: %w", errors.Join(err, collectErr))
		}
		if after == before {
			if collectErr != nil {
				return nil, collectErr
			}
			return settings, nil
		}
		change := fmt.Sprintf("generation %s changed to %s", strings.TrimSpace(before), strings.TrimSpace(after))
		if collectErr != nil {
			change += fmt.Sprintf(" (attempt failed: %v)", collectErr)
		}
		changes = append(changes, change)
		log.Infof("amdproxy: KFD topology changed during collection attempt %d/%d: %s", attempt, maxCollectAttempts, change)
	}
	return nil, fmt.Errorf("KFD topology did not stabilize in %d collection attempts: %s", maxCollectAttempts, strings.Join(changes, "; "))
}

// collectAttempt collects HostSettings once from the topology in topoDir,
// whose generation_id read generationID.
func collectAttempt(sysRoot, topoDir, generationID string, probe HostDeviceProber, want []uint32, kfdVer KFDABIVersion, userQueueParam int32, opts CollectOptions, attempt int) (*HostSettings, error) {
	topo, kept, err := readHostTopology(topoDir, generationID, want)
	if collectAttemptHook != nil {
		collectAttemptHook(attempt)
	}
	if err != nil {
		return nil, err
	}

	// Validate exposed GPUs.
	for _, n := range kept {
		if !n.isGPU() {
			continue
		}
		if !IsSupportedGfxTarget(n.gfxTargetVersion) {
			if !opts.AllowUnsupported {
				return nil, fmt.Errorf("KFD node %d (gpu_id %d, renderD%d): unsupported GPU %s (gfx_target_version %d); amdproxy requires %s or later",
					n.hostIndex, n.gpuID, n.renderMinor, FormatGfxTarget(n.gfxTargetVersion), n.gfxTargetVersion, FormatGfxTarget(MinSupportedGfxTargetVersion))
			}
			log.Warningf("SECURITY: amdproxy is using unsupported GPU %s on renderD%d", FormatGfxTarget(n.gfxTargetVersion), n.renderMinor)
		}
	}

	// Build the filtered topology.
	settings := &HostSettings{
		KFDVersion:       kfdVer,
		HasCreateProcess: kfdVer.HasCreateProcess(),
		AllowUnsupported: opts.AllowUnsupported,
		UserQueueParam:   userQueueParam,
	}
	if settings.Topology, err = buildTopology(topo, kept); err != nil {
		return nil, err
	}

	// Collect per-GPU DRM and PCI information. Topology.Nodes[i] is built
	// from kept[i].
	for i := range settings.Topology.Nodes {
		node := &settings.Topology.Nodes[i]
		if !node.IsGPU() {
			continue
		}
		gpu, err := collectGPUInfo(sysRoot, probe, node, kept[i].props, userQueueParam, opts)
		if err != nil {
			return nil, err
		}
		settings.GPUs = append(settings.GPUs, gpu)
	}
	return settings, nil
}

// normalizeRenderMinors validates, sorts and deduplicates render minors.
func normalizeRenderMinors(minors []uint32) ([]uint32, error) {
	out := make([]uint32, 0, len(minors))
	for _, m := range minors {
		if !amdgpu.IsDRMRenderMinorInRange(int64(m)) {
			return nil, fmt.Errorf("invalid DRM render minor %d: must be in [%d, %d]", m, amdgpu.DRMRenderMinorMin, amdgpu.DRMMinorMax)
		}
		out = append(out, m)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// findTopologyDir returns the host KFD topology directory under sysRoot.
func findTopologyDir(sysRoot string) (string, error) {
	var errs []error
	for _, rel := range []string{KFDTopologyPath, kfdClassTopologyPath} {
		p := path.Join(sysRoot, rel)
		fi, err := os.Stat(p)
		if err == nil && fi.IsDir() {
			return p, nil
		}
		if err == nil {
			err = fmt.Errorf("%q is not a directory", p)
		}
		errs = append(errs, err)
	}
	return "", fmt.Errorf("KFD topology not found (is the amdgpu driver loaded with KFD support?): %w", errors.Join(errs...))
}

// hostLink is one host KFD topology IO link or P2P link.
type hostLink struct {
	index    uint32
	props    *kfdProperties
	nodeFrom uint32
	nodeTo   uint32
}

// hostNode is one host KFD topology node.
type hostNode struct {
	hostIndex uint32
	// dir is the node's sysfs directory.
	dir   string
	gpuID uint32
	props *kfdProperties

	// renderMinor is valid for GPU nodes.
	renderMinor int32

	// The following are only read for nodes that are exposed (see
	// readNodeDetails).
	name             string
	gfxTargetVersion uint32
	memBanks         []KFDMemBankSnapshot
	caches           []KFDCacheSnapshot
	ioLinks          []hostLink
	p2pLinks         []hostLink
}

func (n *hostNode) isGPU() bool {
	return n.gpuID != 0
}

// hostTopology is the host KFD topology.
type hostTopology struct {
	generationID     string
	systemProperties *kfdProperties
	// numHostNodes is the number of nodes in the host topology.
	numHostNodes uint32
	// nodes are the identified host nodes, in host index order.
	nodes []*hostNode
	// unidentified describes the GPU nodes that were skipped because their
	// identity could not be read.
	unidentified []string
}

// readHostTopology reads the KFD topology rooted at topoDir, whose
// generation_id read generationID, and returns it with the nodes to expose
// (see selectNodes), whose details have been read.
//
// The identity of every node (gpu_id, and properties including
// drm_render_minor) is read first. If wantMinors is non-empty, GPU nodes
// whose identity cannot be read are skipped (they cannot be positively
// identified as one of the requested GPUs, which selectNodes requires), and
// only the exposed nodes' details (name, memory banks, caches and links) are
// read, so that an excluded GPU can never prevent exposing others.
func readHostTopology(topoDir, generationID string, wantMinors []uint32) (*hostTopology, []*hostNode, error) {
	t := &hostTopology{generationID: generationID}
	sysPropsPath := path.Join(topoDir, "system_properties")
	text, err := mustReadAttr(sysPropsPath)
	if err != nil {
		return nil, nil, err
	}
	if t.systemProperties, err = parseProperties(text); err != nil {
		return nil, nil, fmt.Errorf("%q: %w", sysPropsPath, err)
	}
	nodesDir := path.Join(topoDir, "nodes")
	indices, err := listIndexedDirs(nodesDir)
	if err != nil {
		return nil, nil, err
	}
	if len(indices) == 0 {
		return nil, nil, fmt.Errorf("no KFD topology nodes in %q", nodesDir)
	}
	t.numHostNodes = uint32(len(indices))
	subset := len(wantMinors) != 0
	seenGPUIDs := make(map[uint32]uint32)
	for _, idx := range indices {
		n, err := identifyNode(path.Join(nodesDir, strconv.FormatUint(uint64(idx), 10)), idx)
		if err != nil {
			// KFD's sysfs permission checks only apply to GPU nodes, so a
			// CPU node read failure is always an error, as is any failure
			// if every GPU is to be exposed. Otherwise, the node may be a
			// GPU the collector may not access; it is not exposed.
			if subset && (n == nil || n.isGPU()) {
				log.Infof("amdproxy: skipping unidentifiable KFD topology node %d: %v", idx, err)
				t.unidentified = append(t.unidentified, fmt.Sprintf("node %d: %v", idx, err))
				continue
			}
			return nil, nil, fmt.Errorf("KFD topology node %d: %w", idx, err)
		}
		if n.isGPU() {
			if other, ok := seenGPUIDs[n.gpuID]; ok {
				return nil, nil, fmt.Errorf("KFD topology nodes %d and %d have the same gpu_id %d", other, idx, n.gpuID)
			}
			seenGPUIDs[n.gpuID] = idx
		}
		t.nodes = append(t.nodes, n)
	}
	kept, err := selectNodes(t, wantMinors)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range kept {
		if err := readNodeDetails(n); err != nil {
			return nil, nil, fmt.Errorf("KFD topology node %d: %w", n.hostIndex, err)
		}
	}
	return t, kept, nil
}

// identifyNode reads the identity of the KFD topology node in dir: its
// gpu_id and properties, including drm_render_minor for GPU nodes. The
// returned node is nil if gpu_id could not be read, and non-nil otherwise,
// even on error.
func identifyNode(dir string, idx uint32) (*hostNode, error) {
	gpuIDStr, err := mustReadAttr(path.Join(dir, "gpu_id"))
	if err != nil {
		return nil, err
	}
	gpuID, err := parseUint(strings.TrimSpace(gpuIDStr), 32)
	if err != nil {
		return nil, fmt.Errorf("parsing gpu_id %q: %w", gpuIDStr, err)
	}
	n := &hostNode{hostIndex: idx, dir: dir, gpuID: uint32(gpuID)}
	propsPath := path.Join(dir, "properties")
	text, err := mustReadAttr(propsPath)
	if err != nil {
		return n, err
	}
	if n.props, err = parseProperties(text); err != nil {
		return n, fmt.Errorf("%q: %w", propsPath, err)
	}
	if n.isGPU() {
		if n.renderMinor, err = n.props.requiredInt32("drm_render_minor"); err != nil {
			return n, err
		}
	}
	return n, nil
}

// readNodeDetails reads the rest of an exposed node: its name,
// gfx_target_version (for GPU nodes), memory banks, caches and links.
func readNodeDetails(n *hostNode) error {
	var err error
	if n.name, err = mustReadAttr(path.Join(n.dir, "name")); err != nil {
		return err
	}
	if n.isGPU() {
		if n.gfxTargetVersion, err = n.props.requiredUint32("gfx_target_version"); err != nil {
			return err
		}
	}

	// Memory banks.
	err = forEachIndexedProperties(path.Join(n.dir, "mem_banks"), func(i uint32, text string, props *kfdProperties) error {
		b := KFDMemBankSnapshot{Index: i, Properties: text}
		var err error
		if b.HeapType, err = props.optionalUint32("heap_type"); err != nil {
			return err
		}
		if b.SizeInBytes, err = props.optionalUint64("size_in_bytes"); err != nil {
			return err
		}
		if b.Flags, err = props.optionalUint32("flags"); err != nil {
			return err
		}
		n.memBanks = append(n.memBanks, b)
		return nil
	})
	if err != nil {
		return err
	}

	// Caches.
	err = forEachIndexedProperties(path.Join(n.dir, "caches"), func(i uint32, text string, props *kfdProperties) error {
		c := KFDCacheSnapshot{Index: i, Properties: text}
		var err error
		if c.Level, err = props.optionalUint32("level"); err != nil {
			return err
		}
		if c.Size, err = props.optionalUint32("size"); err != nil {
			return err
		}
		if c.Type, err = props.optionalUint32("type"); err != nil {
			return err
		}
		n.caches = append(n.caches, c)
		return nil
	})
	if err != nil {
		return err
	}

	// IO links and P2P links.
	for _, l := range []struct {
		dir   string
		links *[]hostLink
	}{
		{"io_links", &n.ioLinks},
		{"p2p_links", &n.p2pLinks},
	} {
		err = forEachIndexedProperties(path.Join(n.dir, l.dir), func(i uint32, text string, props *kfdProperties) error {
			from, err := props.requiredUint32("node_from")
			if err != nil {
				return fmt.Errorf("%s/%d: %w", l.dir, i, err)
			}
			to, err := props.requiredUint32("node_to")
			if err != nil {
				return fmt.Errorf("%s/%d: %w", l.dir, i, err)
			}
			*l.links = append(*l.links, hostLink{index: i, props: props, nodeFrom: from, nodeTo: to})
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// forEachIndexedProperties calls fn for each numbered subdirectory of dir,
// in index order, with the contents of its properties file. A missing dir
// is treated as empty.
func forEachIndexedProperties(dir string, fn func(idx uint32, text string, props *kfdProperties) error) error {
	indices, err := listIndexedDirs(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, idx := range indices {
		p := path.Join(dir, strconv.FormatUint(uint64(idx), 10), "properties")
		text, err := mustReadAttr(p)
		if err != nil {
			return err
		}
		props, err := parseProperties(text)
		if err == nil {
			err = fn(idx, text, props)
		}
		if err != nil {
			return fmt.Errorf("%q: %w", p, err)
		}
	}
	return nil
}

// selectNodes returns the identified host nodes to expose, in host index
// order.
func selectNodes(topo *hostTopology, wantMinors []uint32) ([]*hostNode, error) {
	var kept []*hostNode
	found := make(map[uint32]uint32) // render minor -> host node index
	numGPUs := 0
	for _, n := range topo.nodes {
		if !n.isGPU() {
			kept = append(kept, n)
			continue
		}
		numGPUs++
		valid := amdgpu.IsDRMRenderMinorInRange(int64(n.renderMinor))
		if valid {
			minor := uint32(n.renderMinor)
			if other, ok := found[minor]; ok {
				return nil, fmt.Errorf("KFD topology nodes %d and %d have the same drm_render_minor %d", other, n.hostIndex, minor)
			}
			found[minor] = n.hostIndex
		}
		if len(wantMinors) != 0 {
			if valid && slices.Contains(wantMinors, uint32(n.renderMinor)) {
				kept = append(kept, n)
			}
			continue
		}
		if !valid {
			return nil, fmt.Errorf("KFD GPU node %d (gpu_id %d) has no valid DRM render node (drm_render_minor %d)", n.hostIndex, n.gpuID, n.renderMinor)
		}
		kept = append(kept, n)
	}
	if len(wantMinors) == 0 {
		if numGPUs == 0 {
			return nil, errors.New("no AMD GPU nodes found in the KFD topology")
		}
		return kept, nil
	}
	var missing []string
	for _, m := range wantMinors {
		if _, ok := found[m]; !ok {
			missing = append(missing, fmt.Sprintf("renderD%d", m))
		}
	}
	if len(missing) != 0 {
		msg := fmt.Sprintf("requested AMD GPU render node(s) %s not found in the KFD topology", strings.Join(missing, ", "))
		if len(topo.unidentified) != 0 {
			msg += fmt.Sprintf(" (%d GPU node(s) could not be identified: %s)", len(topo.unidentified), strings.Join(topo.unidentified, "; "))
		}
		return nil, errors.New(msg)
	}
	return kept, nil
}

// buildTopology builds the sandbox topology from the kept host nodes:
// nodes are re-indexed 0..K-1, links referencing dropped nodes are removed,
// surviving links are remapped and re-indexed 0..M-1 per node, and
// properties are rewritten accordingly.
func buildTopology(topo *hostTopology, kept []*hostNode) (KFDTopologySnapshot, error) {
	remap := make(map[uint32]uint32, len(kept))
	for i, n := range kept {
		remap[n.hostIndex] = uint32(i)
	}
	numNodes := uint32(len(kept))
	sysProps, err := topo.systemProperties.rewrite(map[string]uint64{"num_nodes": uint64(numNodes)})
	if err != nil {
		return KFDTopologySnapshot{}, fmt.Errorf("system_properties: %w", err)
	}
	out := KFDTopologySnapshot{
		GenerationID:     topo.generationID,
		SystemProperties: sysProps,
		NumNodes:         numNodes,
		HostNumNodes:     topo.numHostNodes,
		Nodes:            make([]KFDNodeSnapshot, 0, len(kept)),
	}
	for i, hn := range kept {
		node, err := buildNode(hn, uint32(i), remap)
		if err != nil {
			return KFDTopologySnapshot{}, fmt.Errorf("KFD topology node %d: %w", hn.hostIndex, err)
		}
		out.Nodes = append(out.Nodes, node)
	}
	return out, nil
}

// buildNode builds the sandbox snapshot of a kept host node.
func buildNode(hn *hostNode, index uint32, remap map[uint32]uint32) (KFDNodeSnapshot, error) {
	n := KFDNodeSnapshot{
		Index:            index,
		HostIndex:        hn.hostIndex,
		GPUID:            hn.gpuID,
		Name:             hn.name,
		MemBanks:         hn.memBanks,
		Caches:           hn.caches,
		GfxTargetVersion: hn.gfxTargetVersion,
		DRMRenderMinor:   hn.renderMinor,
	}
	var err error
	if n.IOLinks, err = remapLinks(hn.ioLinks, remap); err != nil {
		return n, fmt.Errorf("io_links: %w", err)
	}
	if n.P2PLinks, err = remapLinks(hn.p2pLinks, remap); err != nil {
		return n, fmt.Errorf("p2p_links: %w", err)
	}

	if n.HostCapability, err = hn.props.optionalUint64("capability"); err != nil {
		return n, err
	}
	n.Capability = n.HostCapability
	if n.IsGPU() {
		n.Capability &^= amdgpu.HSA_CAP_SVMAPI_SUPPORTED
	}
	// rewrite only replaces properties that are present (in every
	// occurrence), and verifies the result.
	if n.Properties, err = hn.props.rewrite(map[string]uint64{
		"io_links_count":  uint64(len(n.IOLinks)),
		"p2p_links_count": uint64(len(n.P2PLinks)),
		"capability":      n.Capability,
	}); err != nil {
		return n, err
	}

	for _, f := range []struct {
		name string
		dst  *uint32
	}{
		{"vendor_id", &n.VendorID},
		{"device_id", &n.DeviceID},
		{"location_id", &n.LocationID},
		{"domain", &n.Domain},
		{"cwsr_size", &n.CWSRSize},
		{"ctl_stack_size", &n.CtlStackSize},
		{"eop_buffer_size", &n.EOPBufferSize},
		{"debug_memory_size", &n.DebugMemorySize},
	} {
		if *f.dst, err = hn.props.optionalUint32(f.name); err != nil {
			return n, err
		}
	}
	if n.LocalMemSize, err = hn.props.optionalUint64("local_mem_size"); err != nil {
		return n, err
	}
	return n, nil
}

// remapLinks drops links that reference nodes absent from remap, rewrites
// node_from and node_to of the remaining links to sandbox node indices, and
// re-indexes them from 0.
func remapLinks(links []hostLink, remap map[uint32]uint32) ([]KFDIOLinkSnapshot, error) {
	var out []KFDIOLinkSnapshot
	for _, l := range links {
		from, okFrom := remap[l.nodeFrom]
		to, okTo := remap[l.nodeTo]
		if !okFrom || !okTo {
			continue
		}
		text, err := l.props.rewrite(map[string]uint64{"node_from": uint64(from), "node_to": uint64(to)})
		if err != nil {
			return nil, fmt.Errorf("link %d: %w", l.index, err)
		}
		s := KFDIOLinkSnapshot{
			Index:      uint32(len(out)),
			HostIndex:  l.index,
			Properties: text,
			NodeFrom:   from,
			NodeTo:     to,
		}
		if s.Type, err = l.props.optionalUint32("type"); err != nil {
			return nil, err
		}
		if s.Weight, err = l.props.optionalUint32("weight"); err != nil {
			return nil, err
		}
		if s.Flags, err = l.props.optionalUint32("flags"); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// readUserQueueParam reads the amdgpu.user_queue module parameter.
func readUserQueueParam(sysRoot string) (int32, error) {
	p := path.Join(sysRoot, amdgpuUserQueueParamPath)
	content, present, err := readAttr(p)
	if err != nil {
		return 0, err
	}
	if !present {
		return UserQueueParamAuto, nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(content), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("parsing %q: %w", p, err)
	}
	return int32(v), nil
}

// pciSlotRE matches a PCI function address ("0000:c3:00.0") and captures its
// domain, bus, device and function.
var pciSlotRE = regexp.MustCompile(`^([0-9a-f]{4,8}):([0-9a-f]{2}):([0-9a-f]{2})\.([0-7])$`)

// collectGPUInfo collects DRM and PCI information for an exposed GPU node,
// whose host properties are props.
func collectGPUInfo(sysRoot string, probe HostDeviceProber, node *KFDNodeSnapshot, props *kfdProperties, userQueueParam int32, opts CollectOptions) (GPUInfo, error) {
	minor := uint32(node.DRMRenderMinor)
	gpu := GPUInfo{
		GPUID:            node.GPUID,
		NodeIndex:        node.Index,
		HostNodeIndex:    node.HostIndex,
		RenderMinor:      minor,
		GfxTargetVersion: node.GfxTargetVersion,
		GfxTarget:        FormatGfxTarget(node.GfxTargetVersion),
		Supported:        IsSupportedGfxTarget(node.GfxTargetVersion),
	}
	wrap := func(err error) error {
		return fmt.Errorf("GPU renderD%d (gpu_id %d, %s): %w", minor, gpu.GPUID, gpu.GfxTarget, err)
	}

	// Render node identity. Extended minors (>= DRMExtendedMinorMin) are
	// shared with primary nodes, so the minor alone does not identify a
	// render node: require /sys/class/drm/renderD<N> to be the character
	// device DRMMajor:N.
	renderDir := path.Join(sysRoot, "class/drm", fmt.Sprintf("renderD%d", minor))
	devPath := path.Join(renderDir, "dev")
	devNum, err := mustReadAttr(devPath)
	if err != nil {
		return gpu, wrap(fmt.Errorf("DRM render node: %w", err))
	}
	if got, want := strings.TrimSpace(devNum), fmt.Sprintf("%d:%d", amdgpu.DRMMajor, minor); got != want {
		return gpu, wrap(fmt.Errorf("%q is %q, want %q: not DRM render node renderD%d", devPath, got, want, minor))
	}

	// DRM driver identity and version. allowUnsupported relaxes only the
	// version: a render node driven by another DRM driver is never
	// accepted, since amdproxy forwards amdgpu ioctls to it.
	ver, err := probe.DRMVersion(minor)
	if err != nil {
		return gpu, wrap(fmt.Errorf("querying DRM version: %w", err))
	}
	gpu.DRMDriverName = ver.Name
	gpu.DRMVersionMajor = ver.Major
	gpu.DRMVersionMinor = ver.Minor
	gpu.DRMVersionPatchlevel = ver.Patchlevel
	if ver.Name != DRMDriverName {
		return gpu, wrap(fmt.Errorf("DRM driver %q is not %q", ver.Name, DRMDriverName))
	}
	if !IsSupportedDRMVersion(ver.Name, ver.Major, ver.Minor) {
		if !opts.AllowUnsupported {
			return gpu, wrap(fmt.Errorf("unsupported DRM driver %q %d.%d.%d: need %q %d.%d or later",
				ver.Name, ver.Major, ver.Minor, ver.Patchlevel, DRMDriverName, MinDRMDriverMajor, MinDRMDriverMinor))
		}
		log.Warningf("SECURITY: amdproxy is using unsupported DRM driver %q %d.%d.%d on renderD%d", ver.Name, ver.Major, ver.Minor, ver.Patchlevel, minor)
	}

	if opts.ProbeTileConfig && gpu.Supported {
		gpu.GBAddrConfig, err = probe.GBAddrConfig(gpu.GPUID)
		if err != nil {
			return gpu, wrap(fmt.Errorf("querying KFD tile configuration: %w", err))
		}
	}

	// DRM user queues.
	if opts.ProbeUserQ && drmVersionSupportsUserQ(ver.Major, ver.Minor) && userQueueParam != 0 {
		ok, err := probe.DRMUserQSupported(minor)
		if err != nil {
			log.Warningf("amdproxy: probing DRM user queue support on renderD%d failed, disabling: %v", minor, err)
		}
		gpu.HasUserQ = ok && err == nil
	}

	// PCI device.
	devDir := path.Join(renderDir, "device")
	resolved, err := filepath.EvalSymlinks(devDir)
	if err != nil {
		return gpu, wrap(fmt.Errorf("resolving PCI device: %w", err))
	}
	rel, err := filepath.Rel(sysRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return gpu, wrap(fmt.Errorf("PCI device %q resolves outside %q", devDir, sysRoot))
	}
	gpu.PCIPath = filepath.ToSlash(rel)

	for _, a := range []struct {
		name     string
		dst      *uint32
		required bool
	}{
		{"vendor", &gpu.VendorID, true},
		{"device", &gpu.DeviceID, true},
		{"subsystem_vendor", &gpu.SubsystemVendorID, false},
		{"subsystem_device", &gpu.SubsystemDeviceID, false},
		{"revision", &gpu.Revision, false},
	} {
		p := path.Join(resolved, a.name)
		content, present, err := readAttr(p)
		if err != nil {
			return gpu, wrap(err)
		}
		if !present {
			if a.required {
				return gpu, wrap(fmt.Errorf("required sysfs file %q is missing", p))
			}
			continue
		}
		v, err := parseUint(strings.TrimSpace(content), 32)
		if err != nil {
			return gpu, wrap(fmt.Errorf("parsing %q: %w", p, err))
		}
		*a.dst = uint32(v)
	}
	for _, name := range MemoryTotalAttributes() {
		p := path.Join(resolved, name)
		content, present, err := readAttr(p)
		if err != nil {
			return gpu, wrap(err)
		}
		if !present {
			continue
		}
		total, err := strconv.ParseUint(strings.TrimSpace(content), 10, 64)
		if err != nil {
			return gpu, wrap(fmt.Errorf("parsing %q: %w", p, err))
		}
		if gpu.MemoryTotals == nil {
			gpu.MemoryTotals = make(map[string]uint64)
		}
		gpu.MemoryTotals[name] = total
	}
	if gpu.Uevent, err = mustReadAttr(path.Join(resolved, "uevent")); err != nil {
		return gpu, wrap(err)
	}
	for _, line := range strings.Split(gpu.Uevent, "\n") {
		if v, ok := strings.CutPrefix(line, "DRIVER="); ok {
			gpu.PCIDriver = v
		} else if v, ok := strings.CutPrefix(line, "PCI_SLOT_NAME="); ok {
			gpu.PCISlot = v
		}
	}
	if gpu.PCISlot == "" {
		gpu.PCISlot = path.Base(gpu.PCIPath)
	}
	if !pciSlotRE.MatchString(gpu.PCISlot) {
		return gpu, wrap(fmt.Errorf("invalid PCI slot name %q", gpu.PCISlot))
	}

	// Cross-check PCI identity against the KFD node, which guards against
	// associating a KFD node with the wrong render node.
	if gpu.VendorID != PCIVendorAMD {
		return gpu, wrap(fmt.Errorf("PCI vendor %#04x is not AMD (%#04x)", gpu.VendorID, PCIVendorAMD))
	}
	if gpu.PCIDriver != "" && gpu.PCIDriver != DRMDriverName {
		return gpu, wrap(fmt.Errorf("PCI device %s is bound to driver %q, not %q", gpu.PCISlot, gpu.PCIDriver, DRMDriverName))
	}
	if err := checkKFDPCIIdentity(&gpu, props); err != nil {
		return gpu, wrap(err)
	}
	return gpu, nil
}

// maxKFDNodesPerDevice is MAX_KFD_NODES in kfd_priv.h: the maximum number of
// KFD nodes (partitions) of one GPU.
const maxKFDNodesPerDevice = 8

// checkKFDPCIIdentity checks that the vendor_id, device_id, domain and
// location_id properties of a KFD GPU node, where present, match the PCI
// function of its render node.
//
// KFD sets location_id to pci_dev_id() (bus << 8 | device << 3 | function).
// For GPUs partitioned into several KFD nodes, it ORs the node's partition
// ID (< maxKFDNodesPerDevice) into the low bits, so the function bits are
// only required to be a subset of location_id's; domain, bus and device must
// always match exactly. A zero location_id is a valid address (0000:00:00.0)
// and is checked like any other.
func checkKFDPCIIdentity(gpu *GPUInfo, props *kfdProperties) error {
	for _, id := range []struct {
		prop string
		pci  uint32
		what string
	}{
		{"vendor_id", gpu.VendorID, "vendor"},
		{"device_id", gpu.DeviceID, "device"},
	} {
		v, present, err := props.uint(id.prop, 32)
		if err != nil {
			return err
		}
		// Older kernels report 0 for unknown IDs.
		if present && v != 0 && uint32(v) != id.pci {
			return fmt.Errorf("KFD %s %#04x does not match PCI %s %#04x of %s", id.prop, v, id.what, id.pci, gpu.PCISlot)
		}
	}

	m := pciSlotRE.FindStringSubmatch(gpu.PCISlot)
	if m == nil {
		return fmt.Errorf("invalid PCI slot name %q", gpu.PCISlot)
	}
	var f [4]uint64
	for i := range f {
		var err error
		if f[i], err = strconv.ParseUint(m[i+1], 16, 32); err != nil {
			return fmt.Errorf("invalid PCI slot name %q: %w", gpu.PCISlot, err)
		}
	}
	domain, bus, dev, fn := uint32(f[0]), uint32(f[1]), uint32(f[2]), uint32(f[3])

	if d, present, err := props.uint("domain", 32); err != nil {
		return err
	} else if present && uint32(d) != domain {
		return fmt.Errorf("KFD domain %#x does not match PCI domain %#x of %s", d, domain, gpu.PCISlot)
	}
	loc, present, err := props.uint("location_id", 32)
	if err != nil || !present {
		return err
	}
	pciID := bus<<8 | dev<<3 | fn
	l := uint32(loc)
	partitioned := l&^(maxKFDNodesPerDevice-1) == pciID&^(maxKFDNodesPerDevice-1) && l&pciID == pciID
	if l != pciID && !partitioned {
		return fmt.Errorf("KFD location_id %#x (%02x:%02x.%x) does not match PCI slot %s",
			l, l>>8&0xff, l>>3&0x1f, l&0x7, gpu.PCISlot)
	}
	return nil
}

// kfdProperties is a parsed KFD sysfs properties file: lines of
// "<name> <value>", as printed by the kernel and parsed by libhsakmt with
// sscanf("%s %llu").
//
// Reading values and rewriting them (see rewrite) use the same tokenization,
// so the value that is parsed is always exactly the byte span that is
// rewritten, regardless of leading whitespace, tab separators, CRLF line
// endings or repeated names. Lines are separated by '\n', and tokens by
// ASCII whitespace (' ', '\t', '\r', '\v', '\f'). A line has no tokens
// (blank), one (a name without a value, e.g. an empty cache sibling_map) or
// two; anything else is an error. A name may appear more than once only
// with identical values, since consumers disagree on which occurrence wins
// (libhsakmt uses the last).
type kfdProperties struct {
	text   string
	lines  []propLine
	values map[string]kfdPropValue
}

// propLine is one non-blank line of a kfdProperties.
type propLine struct {
	name string
	// hasValue is true if the line has a value, which is
	// text[valueStart:valueEnd].
	hasValue   bool
	valueStart int
	valueEnd   int
}

// kfdPropValue is the value of a property.
type kfdPropValue struct {
	value    string
	hasValue bool
}

func (v kfdPropValue) String() string {
	if !v.hasValue {
		return "(no value)"
	}
	return strconv.Quote(v.value)
}

func isPropSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\v', '\f':
		return true
	}
	return false
}

// parseProperties parses a KFD sysfs properties file.
func parseProperties(text string) (*kfdProperties, error) {
	p := &kfdProperties{text: text, values: make(map[string]kfdPropValue)}
	lineNo := 0
	for start := 0; start < len(text); {
		end := strings.IndexByte(text[start:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += start
		}
		lineNo++
		var toks [][2]int
		for i := start; i < end; {
			for i < end && isPropSpace(text[i]) {
				i++
			}
			if i == end {
				break
			}
			j := i
			for j < end && !isPropSpace(text[j]) {
				j++
			}
			toks = append(toks, [2]int{i, j})
			i = j
		}
		switch len(toks) {
		case 0:
		case 1, 2:
			l := propLine{name: text[toks[0][0]:toks[0][1]]}
			var v kfdPropValue
			if len(toks) == 2 {
				l.hasValue, l.valueStart, l.valueEnd = true, toks[1][0], toks[1][1]
				v = kfdPropValue{value: text[l.valueStart:l.valueEnd], hasValue: true}
			}
			if old, ok := p.values[l.name]; ok && old != v {
				return nil, fmt.Errorf("line %d: conflicting values %v and %v for property %s", lineNo, old, v, l.name)
			}
			p.values[l.name] = v
			p.lines = append(p.lines, l)
		default:
			return nil, fmt.Errorf("line %d: malformed property line %q: want \"<name> <value>\"", lineNo, text[start:end])
		}
		start = end + 1
	}
	return p, nil
}

// has returns true if property name is present.
func (p *kfdProperties) has(name string) bool {
	_, ok := p.values[name]
	return ok
}

// uint returns the value of property name, a decimal or "0x"-prefixed
// hexadecimal unsigned integer of at most bitSize bits. present is false if
// the property is absent.
func (p *kfdProperties) uint(name string, bitSize int) (v uint64, present bool, err error) {
	pv, ok := p.values[name]
	if !ok {
		return 0, false, nil
	}
	if !pv.hasValue {
		return 0, true, fmt.Errorf("property %s has no value", name)
	}
	if v, err = parseUint(pv.value, bitSize); err != nil {
		return 0, true, fmt.Errorf("parsing property %s %q: %w", name, pv.value, err)
	}
	return v, true, nil
}

// optionalUint64 returns the value of property name, or 0 if it is absent.
func (p *kfdProperties) optionalUint64(name string) (uint64, error) {
	v, _, err := p.uint(name, 64)
	return v, err
}

// optionalUint32 returns the value of property name, or 0 if it is absent.
func (p *kfdProperties) optionalUint32(name string) (uint32, error) {
	v, _, err := p.uint(name, 32)
	return uint32(v), err
}

// requiredUint32 returns the value of property name, which must be present.
func (p *kfdProperties) requiredUint32(name string) (uint32, error) {
	v, present, err := p.uint(name, 32)
	if err == nil && !present {
		err = fmt.Errorf("missing property %s", name)
	}
	return uint32(v), err
}

// requiredInt32 returns the value of signed 32-bit property name, which must
// be present. The kernel prints all 32-bit properties with %u, so e.g. -1
// appears as 4294967295; both forms are accepted.
func (p *kfdProperties) requiredInt32(name string) (int32, error) {
	pv, ok := p.values[name]
	if !ok {
		return 0, fmt.Errorf("missing property %s", name)
	}
	if !pv.hasValue {
		return 0, fmt.Errorf("property %s has no value", name)
	}
	if strings.HasPrefix(pv.value, "-") {
		v, err := strconv.ParseInt(pv.value, 10, 32)
		if err != nil {
			return 0, fmt.Errorf("parsing property %s %q: %w", name, pv.value, err)
		}
		return int32(v), nil
	}
	v, err := parseUint(pv.value, 32)
	if err != nil {
		return 0, fmt.Errorf("parsing property %s %q: %w", name, pv.value, err)
	}
	return int32(uint32(v)), nil
}

// rewrite returns the properties text with the value of every occurrence of
// each present property in updates replaced by the new value, formatted like
// the old one (see formatUintLike). Properties in updates that are absent are
// not added. All other bytes are preserved. The result is re-parsed to verify
// that every updated property reads back as its new value.
func (p *kfdProperties) rewrite(updates map[string]uint64) (string, error) {
	var b strings.Builder
	last := 0
	for _, l := range p.lines {
		v, ok := updates[l.name]
		if !ok {
			continue
		}
		if !l.hasValue {
			return "", fmt.Errorf("property %s has no value to rewrite", l.name)
		}
		b.WriteString(p.text[last:l.valueStart])
		b.WriteString(formatUintLike(p.text[l.valueStart:l.valueEnd], v))
		last = l.valueEnd
	}
	b.WriteString(p.text[last:])
	out := b.String()

	q, err := parseProperties(out)
	if err != nil {
		return "", fmt.Errorf("rewritten properties are malformed: %w", err)
	}
	for name, want := range updates {
		if !p.has(name) {
			continue
		}
		if got, _, err := q.uint(name, 64); err != nil || got != want {
			return "", fmt.Errorf("rewritten property %s reads back as %d (%v), want %d", name, got, err, want)
		}
	}
	return out, nil
}

// formatUintLike formats v in the same base as old ("0x"-prefixed hex or
// decimal).
func formatUintLike(old string, v uint64) string {
	if strings.HasPrefix(old, "0x") || strings.HasPrefix(old, "0X") {
		return "0x" + strconv.FormatUint(v, 16)
	}
	return strconv.FormatUint(v, 10)
}

// parseUint parses a decimal or "0x"-prefixed hexadecimal unsigned integer.
// Unlike strconv.ParseUint with base 0, a leading zero does not denote
// octal.
func parseUint(s string, bitSize int) (uint64, error) {
	if h, ok := strings.CutPrefix(s, "0x"); ok {
		return strconv.ParseUint(h, 16, bitSize)
	}
	if h, ok := strings.CutPrefix(s, "0X"); ok {
		return strconv.ParseUint(h, 16, bitSize)
	}
	return strconv.ParseUint(s, 10, bitSize)
}

// listIndexedDirs returns the numeric entry names of dir, sorted
// numerically. Non-numeric entries are ignored.
func listIndexedDirs(dir string) ([]uint32, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", dir, err)
	}
	var indices []uint32
	for _, e := range ents {
		idx, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil || strconv.FormatUint(idx, 10) != e.Name() {
			continue
		}
		indices = append(indices, uint32(idx))
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	return indices, nil
}

// readAttr reads the sysfs attribute file at p. present is false only if the
// file does not exist.
func readAttr(p string) (content string, present bool, err error) {
	b, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("reading %q: %w", p, err)
	}
	return string(b), true, nil
}

// mustReadAttr is readAttr for a file that must exist.
func mustReadAttr(p string) (string, error) {
	content, present, err := readAttr(p)
	if err != nil {
		return "", err
	}
	if !present {
		return "", fmt.Errorf("required sysfs file %q is missing", p)
	}
	return content, nil
}
