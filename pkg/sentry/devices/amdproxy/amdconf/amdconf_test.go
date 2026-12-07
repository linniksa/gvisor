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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/state"
)

// ---------------------------------------------------------------------------
// DriverCaps
// ---------------------------------------------------------------------------

func TestDriverCapsFromString(t *testing.T) {
	for _, test := range []struct {
		in      string
		want    DriverCaps
		wantAll bool
		wantErr bool
	}{
		{in: "", want: 0},
		{in: "all", want: 0, wantAll: true},
		{in: "compute", want: CapCompute},
		{in: "compute,utility,graphics", want: CapCompute | CapUtility | CapGraphics},
		{in: " graphics , compute ,, utility ", want: CapCompute | CapUtility | CapGraphics},
		{in: "profiling", want: CapProfiling},
		{in: "video,all", want: CapVideo, wantAll: true},
		{in: "compute,compute", want: CapCompute},
		{in: "display", wantErr: true},
		{in: "compute,bogus", wantErr: true},
		{in: "ALL", wantErr: true},
		{in: "Compute", wantErr: true},
	} {
		t.Run(test.in, func(t *testing.T) {
			got, gotAll, err := DriverCapsFromString(test.in)
			if test.wantErr {
				if err == nil {
					t.Fatalf("DriverCapsFromString(%q) = %v, %v, nil; want error", test.in, got, gotAll)
				}
				return
			}
			if err != nil {
				t.Fatalf("DriverCapsFromString(%q) failed: %v", test.in, err)
			}
			if got != test.want || gotAll != test.wantAll {
				t.Errorf("DriverCapsFromString(%q) = %v (%#x), %v; want %v (%#x), %v", test.in, got, uint16(got), gotAll, test.want, uint16(test.want), test.wantAll)
			}
		})
	}
}

func TestDriverCapsString(t *testing.T) {
	for _, test := range []struct {
		caps  DriverCaps
		want  string
		slice []string
	}{
		{caps: 0, want: "", slice: nil},
		{caps: CapCompute, want: "compute", slice: []string{"compute"}},
		{caps: DefaultDriverCaps, want: "compute,utility", slice: []string{"compute", "utility"}},
		{caps: AllContainerDriverCaps, want: "compute,utility,graphics,video", slice: []string{"compute", "utility", "graphics", "video"}},
		{caps: SupportedDriverCaps, want: "compute,utility,graphics,video,profiling", slice: []string{"compute", "utility", "graphics", "video", "profiling"}},
		{caps: CapProfiling | 0x8000, want: "profiling,0x8000", slice: []string{"profiling", "0x8000"}},
	} {
		if got := test.caps.String(); got != test.want {
			t.Errorf("DriverCaps(%#x).String() = %q, want %q", uint16(test.caps), got, test.want)
		}
		if got := test.caps.Slice(); !slices.Equal(got, test.slice) {
			t.Errorf("DriverCaps(%#x).Slice() = %q, want %q", uint16(test.caps), got, test.slice)
		}
	}
}

func TestDriverCapsRoundTrip(t *testing.T) {
	for c := DriverCaps(0); c <= ValidCapabilities; c++ {
		got, hasAll, err := DriverCapsFromString(c.String())
		if err != nil || hasAll || got != c {
			t.Errorf("DriverCapsFromString(%q) = %v, %v, %v; want %v, false, nil", c.String(), got, hasAll, err, c)
		}
	}
}

func TestDriverCapsConstants(t *testing.T) {
	if AllCapabilitiesName != "all" {
		t.Errorf("AllCapabilitiesName = %q, want \"all\"", AllCapabilitiesName)
	}
	if want := CapCompute | CapUtility | CapGraphics | CapVideo; AllContainerDriverCaps != want {
		t.Errorf("AllContainerDriverCaps = %v, want %v", AllContainerDriverCaps, want)
	}
	if AllContainerDriverCaps&CapProfiling != 0 {
		t.Errorf("AllContainerDriverCaps includes privileged CapProfiling")
	}
	if SupportedDriverCaps != AllContainerDriverCaps|CapProfiling {
		t.Errorf("SupportedDriverCaps = %v", SupportedDriverCaps)
	}
	if SupportedDriverCaps != ValidCapabilities {
		t.Errorf("SupportedDriverCaps = %v, ValidCapabilities = %v; want equal", SupportedDriverCaps, ValidCapabilities)
	}
	if DefaultDriverCaps != CapCompute|CapUtility {
		t.Errorf("DefaultDriverCaps = %v", DefaultDriverCaps)
	}
}

// ---------------------------------------------------------------------------
// Version gates
// ---------------------------------------------------------------------------

func TestFormatGfxTarget(t *testing.T) {
	for _, test := range []struct {
		v    uint32
		want string
	}{
		{110501, "gfx1151"},
		{110500, "gfx1150"},
		{120001, "gfx1201"},
		{120000, "gfx1200"},
		{110000, "gfx1100"},
		{100300, "gfx1030"},
		{90010, "gfx90a"},
		{90402, "gfx942"},
		{110599, "gfx_target_version=110599"},
	} {
		if got := FormatGfxTarget(test.v); got != test.want {
			t.Errorf("FormatGfxTarget(%d) = %q, want %q", test.v, got, test.want)
		}
	}
}

func TestIsSupportedGfxTarget(t *testing.T) {
	if MinSupportedGfxTargetVersion != 110501 {
		t.Fatalf("MinSupportedGfxTargetVersion = %d, want 110501", MinSupportedGfxTargetVersion)
	}
	for _, test := range []struct {
		v    uint32
		want bool
	}{
		{110501, true},  // gfx1151 Strix Halo
		{110502, true},  // gfx1152 Krackan
		{120000, true},  // gfx1200 RDNA 4
		{120001, true},  // gfx1201 RDNA 4
		{110500, false}, // gfx1150 Strix Point
		{110000, false}, // gfx1100 RDNA 3
		{100300, false}, // gfx1030 RDNA 2
		{90402, false},  // gfx942 MI300
		{0, false},
	} {
		if got := IsSupportedGfxTarget(test.v); got != test.want {
			t.Errorf("IsSupportedGfxTarget(%d [%s]) = %v, want %v", test.v, FormatGfxTarget(test.v), got, test.want)
		}
	}
}

func TestVersionGates(t *testing.T) {
	for _, test := range []struct {
		v             KFDABIVersion
		supported     bool
		createProcess bool
	}{
		{KFDABIVersion{1, 15}, false, false},
		{KFDABIVersion{1, 16}, true, false},
		{KFDABIVersion{1, 18}, true, false},
		{KFDABIVersion{1, 19}, true, true},
		{KFDABIVersion{1, amdgpu.KFD_IOCTL_MINOR_VERSION}, true, true},
		{KFDABIVersion{2, 19}, false, false},
		{KFDABIVersion{0, 99}, false, false},
	} {
		if got := IsSupportedKFDVersion(test.v); got != test.supported {
			t.Errorf("IsSupportedKFDVersion(%s) = %v, want %v", test.v, got, test.supported)
		}
		if got := test.v.HasCreateProcess(); got != test.createProcess {
			t.Errorf("KFDABIVersion(%s).HasCreateProcess() = %v, want %v", test.v, got, test.createProcess)
		}
	}
	for _, test := range []struct {
		name         string
		major, minor int32
		want         bool
	}{
		{"amdgpu", 3, 59, true},
		{"amdgpu", 3, 64, true},
		{"amdgpu", 4, 0, true},
		{"amdgpu", 3, 58, false},
		{"amdgpu", 2, 99, false},
		{"radeon", 3, 64, false},
		{"", 3, 64, false},
	} {
		if got := IsSupportedDRMVersion(test.name, test.major, test.minor); got != test.want {
			t.Errorf("IsSupportedDRMVersion(%q, %d, %d) = %v, want %v", test.name, test.major, test.minor, got, test.want)
		}
	}
	if !drmVersionSupportsUserQ(3, 63) || drmVersionSupportsUserQ(3, 62) || !drmVersionSupportsUserQ(4, 0) {
		t.Errorf("drmVersionSupportsUserQ gate is not at 3.%d", MinDRMUserQDriverMinor)
	}
}

// ---------------------------------------------------------------------------
// Properties helpers
// ---------------------------------------------------------------------------

func mustParseProperties(t *testing.T, text string) *kfdProperties {
	t.Helper()
	p, err := parseProperties(text)
	if err != nil {
		t.Fatalf("parseProperties(%q) failed: %v", text, err)
	}
	return p
}

func TestPropertiesRewrite(t *testing.T) {
	in := "io_links_count 2\ncapability 134250496\nhive_id 0x1f\nio_links_count_x 7\n"
	p := mustParseProperties(t, in)
	for _, tc := range []struct {
		updates map[string]uint64
		want    string
	}{
		{map[string]uint64{"io_links_count": 1}, "io_links_count 1\ncapability 134250496\nhive_id 0x1f\nio_links_count_x 7\n"},
		{map[string]uint64{"hive_id": 0x2a}, "io_links_count 2\ncapability 134250496\nhive_id 0x2a\nio_links_count_x 7\n"},
		{map[string]uint64{"absent": 1}, in},
		{nil, in},
	} {
		got, err := p.rewrite(tc.updates)
		if err != nil || got != tc.want {
			t.Errorf("rewrite(%v) = %q, %v; want %q", tc.updates, got, err, tc.want)
		}
	}
	// No trailing newline, tab separator.
	if got, err := mustParseProperties(t, "a\t5").rewrite(map[string]uint64{"a": 6}); err != nil || got != "a\t6" {
		t.Errorf("rewrite(tab) = %q, %v", got, err)
	}
}

// TestPropertiesTokenizer checks that parsing and rewriting agree on leading
// whitespace, tabs, CRLF line endings and repeated names.
func TestPropertiesTokenizer(t *testing.T) {
	svm := uint64(amdgpu.HSA_CAP_SVMAPI_SUPPORTED)
	host := uint64(hostGPUCapability)
	in := fmt.Sprintf("  capability %d\r\n\tio_links_count\t2\r\n\r\n sibling_map\r\nnode_to 0x3\r\n\t capability \t%d \r\ntail 9", host, host)
	p := mustParseProperties(t, in)
	if v, err := p.optionalUint64("capability"); err != nil || v != host {
		t.Errorf("capability = %#x, %v; want %#x", v, err, host)
	}
	if v, err := p.requiredUint32("io_links_count"); err != nil || v != 2 {
		t.Errorf("io_links_count = %d, %v; want 2", v, err)
	}
	if v, err := p.requiredUint32("node_to"); err != nil || v != 3 {
		t.Errorf("node_to = %d, %v; want 3", v, err)
	}
	if v, err := p.requiredUint32("tail"); err != nil || v != 9 {
		t.Errorf("tail = %d, %v; want 9", v, err)
	}
	if !p.has("sibling_map") {
		t.Errorf("valueless sibling_map not recorded")
	}
	if _, err := p.requiredUint32("sibling_map"); err == nil {
		t.Errorf("valueless sibling_map parsed as a number")
	}
	got, err := p.rewrite(map[string]uint64{"capability": host &^ svm, "io_links_count": 1, "node_to": 1, "absent": 4})
	if err != nil {
		t.Fatalf("rewrite failed: %v", err)
	}
	want := fmt.Sprintf("  capability %d\r\n\tio_links_count\t1\r\n\r\n sibling_map\r\nnode_to 0x1\r\n\t capability \t%d \r\ntail 9", host&^svm, host&^svm)
	if got != want {
		t.Errorf("rewrite =\n%q\nwant\n%q", got, want)
	}
	// Every occurrence is rewritten: as libhsakmt reads it, no line
	// advertises SVM.
	if v := hsakmtScan(got)["capability"]; v&svm != 0 || v != host&^svm {
		t.Errorf("libhsakmt would read capability %#x", v)
	}
	if strings.Contains(got, fmt.Sprint(host)) {
		t.Errorf("rewritten text retains the host capability:\n%q", got)
	}
	if _, err := p.rewrite(map[string]uint64{"sibling_map": 1}); err == nil {
		t.Errorf("rewriting a valueless property succeeded")
	}

	for _, bad := range []string{
		"capability 1\ncapability 2\n",         // conflicting duplicates
		"capability 1\r\n  capability\t0x1\n",  // same number, different text
		"capability 1\ncapability\n",           // value and no value
		"capability 134217728 extra\n",         // three tokens
		"num_nodes 2\nnum_nodes 3 # comment\n", // trailing junk
	} {
		if _, err := parseProperties(bad); err == nil {
			t.Errorf("parseProperties(%q) succeeded", bad)
		}
	}
	for _, ok := range []string{"", "\n\n", "a 1\r\n\ta\t1\r\n"} {
		if _, err := parseProperties(ok); err != nil {
			t.Errorf("parseProperties(%q) failed: %v", ok, err)
		}
	}
}

func TestParseUintNoOctal(t *testing.T) {
	if v, err := parseUint("010", 32); err != nil || v != 10 {
		t.Errorf("parseUint(\"010\") = %d, %v; want 10", v, err)
	}
	if v, err := parseUint("0x1002", 32); err != nil || v != 0x1002 {
		t.Errorf("parseUint(\"0x1002\") = %d, %v", v, err)
	}
	if v, err := mustParseProperties(t, "m 4294967295\n").requiredInt32("m"); err != nil || v != -1 {
		t.Errorf("requiredInt32(4294967295) = %d, %v; want -1", v, err)
	}
}

// hsakmtScan parses properties text the way libhsakmt does: each line with
// sscanf("%s %llu"), the last occurrence of a name winning.
func hsakmtScan(text string) map[string]uint64 {
	out := make(map[string]uint64)
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		digits := f[1]
		for i, c := range digits {
			if c < '0' || c > '9' {
				digits = digits[:i]
				break
			}
		}
		if v, err := strconv.ParseUint(digits, 10, 64); err == nil {
			out[f[0]] = v
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Fake sysfs and prober
// ---------------------------------------------------------------------------

const (
	strixHaloGfx  = 110501 // gfx1151
	strixHaloDev  = 0x1586
	rdna4Gfx      = 120001 // gfx1201
	rdna4Dev      = 0x7550
	strixPointGfx = 110500 // gfx1150
	rdna3Gfx      = 110000 // gfx1100
	rdna2Gfx      = 100300 // gfx1030

	// Realistic Strix Halo context-save/restore sizes (verbatim checks).
	shCWSRSize        = 6823936
	shCtlStackSize    = 20480
	shEOPBufferSize   = 4096
	shDebugMemorySize = 409600

	// 128 GiB of unified system memory.
	unifiedMem = 128 << 30
	// 512 MiB VRAM carve-out reported by the APU's GPU node.
	carveOut = 512 << 20
)

// hostGPUCapability is a realistic Strix Halo host capability with
// HSA_CAP_SVMAPI_SUPPORTED set.
const hostGPUCapability = amdgpu.HSA_CAP_SVMAPI_SUPPORTED |
	amdgpu.HSA_CAP_FLAGS_COHERENTHOSTACCESS |
	amdgpu.HSA_CAP_TRAP_DEBUG_SUPPORT |
	amdgpu.HSA_CAP_TRAP_DEBUG_FIRMWARE_SUPPORTED |
	amdgpu.HSA_CAP_TRAP_DEBUG_WAVE_LAUNCH_TRAP_OVERRIDE_SUPPORTED |
	amdgpu.HSA_CAP_TRAP_DEBUG_WAVE_LAUNCH_MODE_SUPPORTED |
	amdgpu.HSA_CAP_TRAP_DEBUG_PRECISE_MEMORY_OPERATIONS_SUPPORTED |
	amdgpu.HSA_CAP_DOORBELL_TYPE_2_0<<amdgpu.HSA_CAP_DOORBELL_TYPE_TOTALBITS_SHIFT |
	amdgpu.HSA_CAP_AQL_QUEUE_DOUBLE_MAP |
	amdgpu.HSA_CAP_ATS_PRESENT

type fakeLink struct{ from, to, typ uint32 }

type fakeGPU struct {
	gpuID       uint32
	gfx         uint32
	renderMinor uint32
	deviceID    uint32
	bus         uint32 // PCI bus; device 0 function 0, domain 0.
	vendorID    uint32 // PCI vendor in sysfs; defaults to AMD.
	kfdDeviceID uint32 // KFD device_id; defaults to deviceID.
	capability  uint64
	simdCount   uint32

	// locationID, if non-nil, overrides the KFD location_id (by default
	// bus << 8, i.e. device 0 function 0).
	locationID *uint32
	// kfdVendorID overrides the KFD vendor_id (by default AMD).
	kfdVendorID uint32
	// kfdDomain is the KFD domain; the PCI domain is always 0.
	kfdDomain uint32
	// renderDev, if non-empty, overrides the contents of
	// /sys/class/drm/renderD<N>/dev (by default "226:<N>\n"); "-" omits it.
	renderDev string
}

type fakeNode struct {
	// gpu is nil for CPU nodes.
	gpu      *fakeGPU
	ioLinks  []fakeLink
	p2pLinks []fakeLink
}

type fakeSysfs struct {
	nodes []fakeNode
	// useClassPath places the topology only at class/kfd/kfd/topology.
	useClassPath bool
	// userQueueParam is the amdgpu.user_queue parameter; "" = absent.
	userQueueParam string
	// omitNumNodes omits num_nodes from system_properties.
	omitNumNodes bool
	// propStyle, if non-nil, transforms every properties file (system,
	// node and link) before it is written.
	propStyle func(string) string
	// extraGPUProps is appended to every GPU node's properties.
	extraGPUProps string
}

// style applies f.propStyle.
func (f *fakeSysfs) style(text string) string {
	if f.propStyle == nil {
		return text
	}
	return f.propStyle(text)
}

// crlfIndent is a propStyle with leading whitespace, tab separators and CRLF
// line endings.
func crlfIndent(text string) string {
	var b strings.Builder
	for i, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		indent := []string{"  ", "\t", " \t "}[i%3]
		b.WriteString(indent + strings.Replace(line, " ", "\t", 1) + "\r\n")
	}
	return b.String()
}

func (g *fakeGPU) slot() string {
	return fmt.Sprintf("0000:%02x:00.0", g.bus)
}

func cpuNodeProperties(f fakeNode) string {
	var b strings.Builder
	for _, kv := range [][2]any{
		{"cpu_cores_count", 32},
		{"simd_count", 0},
		{"mem_banks_count", 1},
		{"caches_count", 0},
		{"io_links_count", len(f.ioLinks)},
		{"p2p_links_count", len(f.p2pLinks)},
		{"cpu_core_id_base", 0},
		{"simd_id_base", 0},
		{"max_waves_per_simd", 0},
		{"lds_size_in_kb", 0},
		{"gds_size_in_kb", 0},
		{"num_gws", 0},
		{"wave_front_size", 0},
		{"array_count", 0},
		{"simd_arrays_per_engine", 0},
		{"cu_per_simd_array", 0},
		{"simd_per_cu", 0},
		{"max_slots_scratch_cu", 0},
		{"gfx_target_version", 0},
		{"vendor_id", 0},
		{"device_id", 0},
		{"location_id", 0},
		{"domain", 0},
		{"drm_render_minor", 0},
		{"hive_id", 0},
		{"num_sdma_engines", 0},
		{"num_sdma_xgmi_engines", 0},
		{"num_sdma_queues_per_engine", 0},
		{"num_cp_queues", 0},
		{"max_engine_clk_ccompute", 5187},
	} {
		fmt.Fprintf(&b, "%s %v\n", kv[0], kv[1])
	}
	return b.String()
}

func gpuNodeProperties(f fakeNode) string {
	g := f.gpu
	kfdDev := g.kfdDeviceID
	if kfdDev == 0 {
		kfdDev = g.deviceID
	}
	simd := g.simdCount
	if simd == 0 {
		simd = 80
	}
	kfdVendor := g.kfdVendorID
	if kfdVendor == 0 {
		kfdVendor = PCIVendorAMD
	}
	location := g.bus << 8
	if g.locationID != nil {
		location = *g.locationID
	}
	var b strings.Builder
	for _, kv := range [][2]any{
		{"cpu_cores_count", 0},
		{"simd_count", simd},
		{"mem_banks_count", 1},
		{"caches_count", 2},
		{"io_links_count", len(f.ioLinks)},
		{"p2p_links_count", len(f.p2pLinks)},
		{"cpu_core_id_base", 0},
		{"simd_id_base", 2147487744},
		{"max_waves_per_simd", 16},
		{"lds_size_in_kb", 64},
		{"gds_size_in_kb", 0},
		{"num_gws", 64},
		{"wave_front_size", 32},
		{"array_count", 4},
		{"simd_arrays_per_engine", 2},
		{"cu_per_simd_array", 10},
		{"simd_per_cu", 2},
		{"max_slots_scratch_cu", 32},
		{"gfx_target_version", g.gfx},
		{"vendor_id", kfdVendor},
		{"device_id", kfdDev},
		{"location_id", location},
		{"domain", g.kfdDomain},
		{"drm_render_minor", g.renderMinor},
		{"hive_id", 0},
		{"num_sdma_engines", 2},
		{"num_sdma_xgmi_engines", 0},
		{"num_sdma_queues_per_engine", 6},
		{"num_cp_queues", 8},
		{"max_engine_clk_fcompute", 2900},
		{"local_mem_size", 0},
		{"fw_version", 2390},
		{"capability", g.capability},
		{"capability2", 0},
		{"debug_prop", 1495},
		{"sdma_fw_version", 14},
		{"unique_id", uint64(12345678901234567890)},
		{"num_xcc", 1},
		{"max_engine_clk_ccompute", 5187},
		{"cwsr_size", shCWSRSize},
		{"ctl_stack_size", shCtlStackSize},
		{"eop_buffer_size", shEOPBufferSize},
		{"debug_memory_size", shDebugMemorySize},
	} {
		fmt.Fprintf(&b, "%s %v\n", kv[0], kv[1])
	}
	return b.String()
}

func linkProperties(l fakeLink) string {
	return fmt.Sprintf("type %d\nversion_major 0\nversion_minor 0\nnode_from %d\nnode_to %d\nweight 20\nmin_latency 0\nmax_latency 0\nmin_bandwidth 312\nmax_bandwidth 64000\nrecommended_transfer_size 0\nrecommended_sdma_engine_id_mask 0\nflags 1\n",
		l.typ, l.from, l.to)
}

func memBankProperties(heapType uint32, size uint64) string {
	return fmt.Sprintf("heap_type %d\nsize_in_bytes %d\nflags 0\nwidth 64\nmem_clk_max 8000\n", heapType, size)
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// build writes the fake sysfs tree to a new temporary directory and returns
// its path.
func (f *fakeSysfs) build(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	topoRel := KFDTopologyPath
	if f.useClassPath {
		topoRel = kfdClassTopologyPath
	}
	topo := filepath.Join(root, topoRel)
	writeFile(t, filepath.Join(topo, "generation_id"), "7\n")
	sysProps := "platform_oem 0\nplatform_id 0\nplatform_rev 0\n"
	if !f.omitNumNodes {
		sysProps = fmt.Sprintf("platform_oem 0\nplatform_id 0\nplatform_rev 0\nnum_nodes %d\n", len(f.nodes))
	}
	writeFile(t, filepath.Join(topo, "system_properties"), f.style(sysProps))
	for i, n := range f.nodes {
		dir := filepath.Join(topo, "nodes", fmt.Sprint(i))
		if n.gpu == nil {
			writeFile(t, filepath.Join(dir, "gpu_id"), "0\n")
			writeFile(t, filepath.Join(dir, "name"), "\n")
			writeFile(t, filepath.Join(dir, "properties"), f.style(cpuNodeProperties(n)))
			writeFile(t, filepath.Join(dir, "mem_banks/0/properties"), memBankProperties(amdgpu.HSA_MEM_HEAP_TYPE_SYSTEM, unifiedMem))
		} else {
			writeFile(t, filepath.Join(dir, "gpu_id"), fmt.Sprintf("%d\n", n.gpu.gpuID))
			writeFile(t, filepath.Join(dir, "name"), FormatGfxTarget(n.gpu.gfx)+"\n")
			writeFile(t, filepath.Join(dir, "properties"), f.style(gpuNodeProperties(n)+f.extraGPUProps))
			writeFile(t, filepath.Join(dir, "mem_banks/0/properties"), memBankProperties(amdgpu.HSA_MEM_HEAP_TYPE_FB_PUBLIC, carveOut))
			writeFile(t, filepath.Join(dir, "caches/0/properties"), "processor_id_low 4096\nlevel 1\nsize 32\ncache_line_size 128\ncache_lines_per_tag 1\nassociation 1\nlatency 1\ntype 1\nsibling_map 1,1,0,0\n")
			writeFile(t, filepath.Join(dir, "caches/1/properties"), "processor_id_low 4096\nlevel 2\nsize 2048\ncache_line_size 128\ncache_lines_per_tag 1\nassociation 16\nlatency 1\ntype 1\nsibling_map 1\n")
			f.writePCI(t, root, n.gpu)
		}
		for j, l := range n.ioLinks {
			writeFile(t, filepath.Join(dir, "io_links", fmt.Sprint(j), "properties"), f.style(linkProperties(l)))
		}
		if n.ioLinks == nil {
			if err := os.MkdirAll(filepath.Join(dir, "io_links"), 0755); err != nil {
				t.Fatal(err)
			}
		}
		for j, l := range n.p2pLinks {
			writeFile(t, filepath.Join(dir, "p2p_links", fmt.Sprint(j), "properties"), f.style(linkProperties(l)))
		}
	}
	if f.userQueueParam != "" {
		writeFile(t, filepath.Join(root, amdgpuUserQueueParamPath), f.userQueueParam+"\n")
	}
	return root
}

// writePCI writes the GPU's PCI function and DRM render node, mirroring the
// real layout where /sys/class/drm/renderD<N> is a symlink into the PCI
// device's drm/ directory and drm/renderD<N>/device points back up.
func (f *fakeSysfs) writePCI(t *testing.T, root string, g *fakeGPU) {
	pciRel := filepath.Join("devices/pci0000:00/0000:00:08.1", g.slot())
	pci := filepath.Join(root, pciRel)
	vendor := g.vendorID
	if vendor == 0 {
		vendor = PCIVendorAMD
	}
	writeFile(t, filepath.Join(pci, "vendor"), fmt.Sprintf("0x%04x\n", vendor))
	writeFile(t, filepath.Join(pci, "device"), fmt.Sprintf("0x%04x\n", g.deviceID))
	writeFile(t, filepath.Join(pci, "subsystem_vendor"), "0x1f66\n")
	writeFile(t, filepath.Join(pci, "subsystem_device"), "0x0031\n")
	writeFile(t, filepath.Join(pci, "revision"), "0xc1\n")
	writeFile(t, filepath.Join(pci, "uevent"), fmt.Sprintf(
		"DRIVER=amdgpu\nPCI_CLASS=38000\nPCI_ID=%04X:%04X\nPCI_SUBSYS_ID=1F66:0031\nPCI_SLOT_NAME=%s\nMODALIAS=pci:v0000%04Xd0000%04Xsv00001F66sd00000031bc03sc80i00\n",
		vendor, g.deviceID, g.slot(), vendor, g.deviceID))
	render := fmt.Sprintf("renderD%d", g.renderMinor)
	symlink(t, "../..", filepath.Join(pci, "drm", render, "device"))
	switch g.renderDev {
	case "":
		writeFile(t, filepath.Join(pci, "drm", render, "dev"), fmt.Sprintf("%d:%d\n", amdgpu.DRMMajor, g.renderMinor))
	case "-":
	default:
		writeFile(t, filepath.Join(pci, "drm", render, "dev"), g.renderDev)
	}
	symlink(t, filepath.Join("../..", pciRel, "drm", render), filepath.Join(root, "class/drm", render))
}

type fakeProber struct {
	kfd      KFDABIVersion
	kfdErr   error
	drm      map[uint32]DRMVersionInfo
	userq    map[uint32]bool
	userqErr error

	userqCalls []uint32
	drmCalls   int
	// onDRMVersion, if non-nil, is called by DRMVersion.
	onDRMVersion func(minor uint32)
}

func newFakeProber(kfdMinor uint32, drmMinor int32, minors ...uint32) *fakeProber {
	p := &fakeProber{
		kfd:   KFDABIVersion{Major: 1, Minor: kfdMinor},
		drm:   make(map[uint32]DRMVersionInfo),
		userq: make(map[uint32]bool),
	}
	for _, m := range minors {
		p.drm[m] = DRMVersionInfo{Name: "amdgpu", Major: 3, Minor: drmMinor, Patchlevel: 0}
	}
	return p
}

func (p *fakeProber) KFDVersion() (KFDABIVersion, error) {
	return p.kfd, p.kfdErr
}

func (p *fakeProber) GBAddrConfig(id uint32) (uint32, error) { return id, nil }

func (p *fakeProber) DRMVersion(minor uint32) (DRMVersionInfo, error) {
	p.drmCalls++
	if p.onDRMVersion != nil {
		p.onDRMVersion(minor)
	}
	v, ok := p.drm[minor]
	if !ok {
		return DRMVersionInfo{}, fmt.Errorf("no such device renderD%d", minor)
	}
	return v, nil
}

func (p *fakeProber) DRMUserQSupported(minor uint32) (bool, error) {
	p.userqCalls = append(p.userqCalls, minor)
	return p.userq[minor], p.userqErr
}

// strixHaloSysfs is a Strix Halo APU: CPU node 0 and GPU node 1, linked
// both ways.
func strixHaloSysfs() *fakeSysfs {
	return &fakeSysfs{nodes: []fakeNode{
		{ioLinks: []fakeLink{{from: 0, to: 1, typ: 2}}},
		{
			gpu:     &fakeGPU{gpuID: 52141, gfx: strixHaloGfx, renderMinor: 128, deviceID: strixHaloDev, bus: 0xc5, capability: hostGPUCapability},
			ioLinks: []fakeLink{{from: 1, to: 0, typ: 2}},
		},
	}}
}

// singleGPUSysfs is a CPU node plus one GPU with the given gfx target.
func singleGPUSysfs(gfx, deviceID uint32) *fakeSysfs {
	return &fakeSysfs{nodes: []fakeNode{
		{ioLinks: []fakeLink{{from: 0, to: 1, typ: 2}}},
		{
			gpu:     &fakeGPU{gpuID: 4242, gfx: gfx, renderMinor: 128, deviceID: deviceID, bus: 0x03, capability: hostGPUCapability},
			ioLinks: []fakeLink{{from: 1, to: 0, typ: 2}},
		},
	}}
}

func propValue(t *testing.T, text, name string) string {
	t.Helper()
	p := mustParseProperties(t, text)
	v, ok := p.values[name]
	if !ok || !v.hasValue {
		t.Fatalf("property %s missing from:\n%s", name, text)
	}
	return v.value
}

func countLines(text string) int {
	return strings.Count(text, "\n")
}

// ---------------------------------------------------------------------------
// Host collection
// ---------------------------------------------------------------------------

func TestStrixHalo(t *testing.T) {
	fs := strixHaloSysfs()
	root := fs.build(t)
	probe := newFakeProber(amdgpu.KFD_IOCTL_MINOR_VERSION, 64, 128)
	hs, err := CollectHostSettingsFromSysfs(root, probe, []uint32{128}, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}

	if hs.KFDVersion != (KFDABIVersion{1, amdgpu.KFD_IOCTL_MINOR_VERSION}) {
		t.Errorf("KFDVersion = %s", hs.KFDVersion)
	}
	if !hs.HasCreateProcess {
		t.Errorf("HasCreateProcess = false with KFD %s", hs.KFDVersion)
	}
	if hs.AllowUnsupported {
		t.Errorf("AllowUnsupported = true")
	}

	topo := &hs.Topology
	if topo.NumNodes != 2 || topo.HostNumNodes != 2 || len(topo.Nodes) != 2 {
		t.Fatalf("NumNodes = %d, HostNumNodes = %d, len(Nodes) = %d; want 2, 2, 2", topo.NumNodes, topo.HostNumNodes, len(topo.Nodes))
	}
	if topo.GenerationID != "7\n" {
		t.Errorf("GenerationID = %q", topo.GenerationID)
	}
	if got := propValue(t, topo.SystemProperties, "num_nodes"); got != "2" {
		t.Errorf("system_properties num_nodes = %s, want 2", got)
	}

	// CPU node: preserved with its unified memory bank and its link to the
	// GPU.
	cpu := &topo.Nodes[0]
	if cpu.IsGPU() || cpu.Index != 0 || cpu.HostIndex != 0 {
		t.Errorf("node 0 = %+v, want CPU node", cpu)
	}
	if len(cpu.MemBanks) != 1 || cpu.MemBanks[0].HeapType != amdgpu.HSA_MEM_HEAP_TYPE_SYSTEM || cpu.MemBanks[0].SizeInBytes != unifiedMem {
		t.Errorf("CPU mem banks = %+v, want one %d-byte system heap", cpu.MemBanks, uint64(unifiedMem))
	}
	if len(cpu.IOLinks) != 1 || cpu.IOLinks[0].NodeFrom != 0 || cpu.IOLinks[0].NodeTo != 1 {
		t.Errorf("CPU io_links = %+v, want 0->1", cpu.IOLinks)
	}
	if cpu.Properties != cpuNodeProperties(fs.nodes[0]) {
		t.Errorf("CPU properties modified:\n%s", cpu.Properties)
	}

	// GPU node.
	gpuNode := &topo.Nodes[1]
	if !gpuNode.IsGPU() || gpuNode.GPUID != 52141 || gpuNode.Index != 1 {
		t.Fatalf("node 1 = %+v, want GPU 52141", gpuNode)
	}
	if gpuNode.Name != "gfx1151\n" {
		t.Errorf("GPU name = %q", gpuNode.Name)
	}
	if gpuNode.HostCapability != hostGPUCapability {
		t.Errorf("HostCapability = %#x, want %#x", gpuNode.HostCapability, uint64(hostGPUCapability))
	}
	wantCap := uint64(hostGPUCapability &^ amdgpu.HSA_CAP_SVMAPI_SUPPORTED)
	if gpuNode.Capability != wantCap || gpuNode.Capability&amdgpu.HSA_CAP_SVMAPI_SUPPORTED != 0 {
		t.Errorf("Capability = %#x, want %#x (SVMAPI masked)", gpuNode.Capability, wantCap)
	}
	if got, want := propValue(t, gpuNode.Properties, "capability"), fmt.Sprint(wantCap); got != want {
		t.Errorf("properties capability = %s, want %s", got, want)
	}
	// Every other GPU property must be preserved verbatim, line for line.
	hostProps := gpuNodeProperties(fs.nodes[1])
	hostLines := strings.Split(hostProps, "\n")
	gotLines := strings.Split(gpuNode.Properties, "\n")
	if len(hostLines) != len(gotLines) {
		t.Fatalf("GPU properties has %d lines, want %d", len(gotLines), len(hostLines))
	}
	for i := range hostLines {
		if strings.HasPrefix(hostLines[i], "capability ") {
			continue
		}
		if hostLines[i] != gotLines[i] {
			t.Errorf("GPU properties line %d = %q, want %q", i, gotLines[i], hostLines[i])
		}
	}
	for name, want := range map[string]string{
		"gfx_target_version": "110501",
		"drm_render_minor":   "128",
		"cwsr_size":          fmt.Sprint(shCWSRSize),
		"ctl_stack_size":     fmt.Sprint(shCtlStackSize),
		"eop_buffer_size":    fmt.Sprint(shEOPBufferSize),
		"debug_memory_size":  fmt.Sprint(shDebugMemorySize),
		"local_mem_size":     "0",
		"io_links_count":     "1",
		"p2p_links_count":    "0",
		"capability2":        "0",
		"unique_id":          "12345678901234567890",
	} {
		if got := propValue(t, gpuNode.Properties, name); got != want {
			t.Errorf("GPU property %s = %s, want %s", name, got, want)
		}
	}
	if gpuNode.GfxTargetVersion != strixHaloGfx || gpuNode.DRMRenderMinor != 128 ||
		gpuNode.CWSRSize != shCWSRSize || gpuNode.CtlStackSize != shCtlStackSize ||
		gpuNode.EOPBufferSize != shEOPBufferSize || gpuNode.DebugMemorySize != shDebugMemorySize ||
		gpuNode.VendorID != PCIVendorAMD || gpuNode.DeviceID != strixHaloDev || gpuNode.LocationID != 0xc500 {
		t.Errorf("parsed GPU node fields = %+v", gpuNode)
	}
	if len(gpuNode.MemBanks) != 1 || gpuNode.MemBanks[0].HeapType != amdgpu.HSA_MEM_HEAP_TYPE_FB_PUBLIC || gpuNode.MemBanks[0].SizeInBytes != carveOut {
		t.Errorf("GPU mem banks = %+v", gpuNode.MemBanks)
	}
	if len(gpuNode.Caches) != 2 || gpuNode.Caches[1].Level != 2 || gpuNode.Caches[1].Size != 2048 {
		t.Errorf("GPU caches = %+v", gpuNode.Caches)
	}
	if len(gpuNode.IOLinks) != 1 || gpuNode.IOLinks[0].NodeFrom != 1 || gpuNode.IOLinks[0].NodeTo != 0 || gpuNode.IOLinks[0].Type != 2 {
		t.Errorf("GPU io_links = %+v", gpuNode.IOLinks)
	}

	// GPU info.
	if len(hs.GPUs) != 1 {
		t.Fatalf("GPUs = %+v, want 1", hs.GPUs)
	}
	want := GPUInfo{
		GPUID:             52141,
		NodeIndex:         1,
		HostNodeIndex:     1,
		RenderMinor:       128,
		GfxTargetVersion:  strixHaloGfx,
		GfxTarget:         "gfx1151",
		Supported:         true,
		DRMDriverName:     "amdgpu",
		DRMVersionMajor:   3,
		DRMVersionMinor:   64,
		HasUserQ:          false,
		PCISlot:           "0000:c5:00.0",
		PCIPath:           "devices/pci0000:00/0000:00:08.1/0000:c5:00.0",
		VendorID:          PCIVendorAMD,
		DeviceID:          strixHaloDev,
		SubsystemVendorID: 0x1f66,
		SubsystemDeviceID: 0x0031,
		Revision:          0xc1,
		PCIDriver:         "amdgpu",
		Uevent:            hs.GPUs[0].Uevent,
	}
	if !reflect.DeepEqual(hs.GPUs[0], want) {
		t.Errorf("GPUs[0] =\n%+v\nwant\n%+v", hs.GPUs[0], want)
	}
	if !strings.Contains(hs.GPUs[0].Uevent, "PCI_ID=1002:1586\n") {
		t.Errorf("Uevent = %q", hs.GPUs[0].Uevent)
	}

	// Helpers.
	if got := hs.AllowedGPUIDs(); !slices.Equal(got, []uint32{52141}) {
		t.Errorf("AllowedGPUIDs() = %v", got)
	}
	if got := hs.AllowedRenderMinors(); !slices.Equal(got, []uint32{128}) {
		t.Errorf("AllowedRenderMinors() = %v", got)
	}
	if !hs.HasGPUID(52141) || hs.HasGPUID(0) || hs.HasGPUID(1) {
		t.Errorf("HasGPUID gives wrong results")
	}
	if g, ok := hs.GPUByRenderMinor(128); !ok || g.GPUID != 52141 {
		t.Errorf("GPUByRenderMinor(128) = %+v, %v", g, ok)
	}
	if _, ok := hs.GPUByRenderMinor(129); ok {
		t.Errorf("GPUByRenderMinor(129) found a GPU")
	}
	if g, ok := hs.GPUByID(52141); !ok || g.RenderMinor != 128 {
		t.Errorf("GPUByID(52141) = %+v, %v", g, ok)
	}
	if _, ok := hs.GPUByID(0); ok {
		t.Errorf("GPUByID(0) found a GPU")
	}
}

func TestStrixHaloAllGPUs(t *testing.T) {
	root := strixHaloSysfs().build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(19, 59, 128), nil, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if got := hs.AllowedRenderMinors(); !slices.Equal(got, []uint32{128}) {
		t.Errorf("AllowedRenderMinors() = %v", got)
	}
	if !hs.HasCreateProcess {
		t.Errorf("HasCreateProcess = false with KFD 1.19")
	}
}

func TestCreateProcessGate(t *testing.T) {
	for _, test := range []struct {
		minor uint32
		want  bool
	}{
		{16, false},
		{18, false},
		{19, true},
		{23, true},
	} {
		root := strixHaloSysfs().build(t)
		hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(test.minor, 64, 128), nil, false)
		if err != nil {
			t.Fatalf("KFD 1.%d: CollectHostSettingsFromSysfs failed: %v", test.minor, err)
		}
		if hs.HasCreateProcess != test.want {
			t.Errorf("KFD 1.%d: HasCreateProcess = %v, want %v", test.minor, hs.HasCreateProcess, test.want)
		}
	}
}

func TestRDNA4(t *testing.T) {
	fs := singleGPUSysfs(rdna4Gfx, rdna4Dev)
	fs.useClassPath = true // Also exercise the class/kfd fallback.
	root := fs.build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(18, 61, 128), []uint32{128}, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if len(hs.GPUs) != 1 || hs.GPUs[0].GfxTarget != "gfx1201" || !hs.GPUs[0].Supported {
		t.Errorf("GPUs = %+v, want one supported gfx1201", hs.GPUs)
	}
	if hs.HasCreateProcess {
		t.Errorf("HasCreateProcess = true with KFD 1.18")
	}
	if hs.Topology.Nodes[1].Capability&amdgpu.HSA_CAP_SVMAPI_SUPPORTED != 0 {
		t.Errorf("SVMAPI not masked on RDNA 4")
	}
}

func TestTopologyPathPrefersCanonical(t *testing.T) {
	root := strixHaloSysfs().build(t)
	// Add a conflicting topology at the class path; it must be ignored.
	writeFile(t, filepath.Join(root, kfdClassTopologyPath, "generation_id"), "999\n")
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128), nil, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if hs.Topology.GenerationID != "7\n" {
		t.Errorf("GenerationID = %q, want canonical topology's \"7\\n\"", hs.Topology.GenerationID)
	}
}

func TestNoTopology(t *testing.T) {
	_, err := CollectHostSettingsFromSysfs(t.TempDir(), newFakeProber(23, 64, 128), nil, false)
	if err == nil || !strings.Contains(err.Error(), "KFD topology not found") {
		t.Errorf("CollectHostSettingsFromSysfs on empty sysfs = %v, want topology not found error", err)
	}
}

// multiGPUSysfs is CPU node 0, GPU node 1 (renderD128) and GPU node 2
// (renderD129), fully connected, with a P2P link between the GPUs.
func multiGPUSysfs() *fakeSysfs {
	return &fakeSysfs{nodes: []fakeNode{
		{ioLinks: []fakeLink{{0, 1, 2}, {0, 2, 2}}},
		{
			gpu:      &fakeGPU{gpuID: 1111, gfx: rdna4Gfx, renderMinor: 128, deviceID: rdna4Dev, bus: 0x03, capability: hostGPUCapability},
			ioLinks:  []fakeLink{{1, 0, 2}},
			p2pLinks: []fakeLink{{1, 2, 2}},
		},
		{
			gpu:      &fakeGPU{gpuID: 2222, gfx: rdna4Gfx, renderMinor: 129, deviceID: rdna4Dev, bus: 0x83, capability: hostGPUCapability},
			ioLinks:  []fakeLink{{2, 0, 2}, {2, 1, 11}},
			p2pLinks: []fakeLink{{2, 1, 2}},
		},
	}}
}

func TestMultiGPUSubset(t *testing.T) {
	root := multiGPUSysfs().build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{129}, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	topo := &hs.Topology
	if topo.HostNumNodes != 3 || topo.NumNodes != 2 || len(topo.Nodes) != 2 {
		t.Fatalf("HostNumNodes = %d, NumNodes = %d, len(Nodes) = %d; want 3, 2, 2", topo.HostNumNodes, topo.NumNodes, len(topo.Nodes))
	}
	if got := propValue(t, topo.SystemProperties, "num_nodes"); got != "2" {
		t.Errorf("system_properties num_nodes = %s, want 2 (was 3)", got)
	}
	if hs.HasGPUID(1111) {
		t.Errorf("excluded GPU 1111 is exposed")
	}
	for _, n := range topo.Nodes {
		if n.GPUID == 1111 || n.HostIndex == 1 {
			t.Errorf("excluded GPU node present: %+v", n)
		}
	}

	// CPU node: the link to excluded node 1 is dropped; the link to host
	// node 2 is remapped to node 1 and re-indexed to 0.
	cpu := &topo.Nodes[0]
	if len(cpu.IOLinks) != 1 {
		t.Fatalf("CPU io_links = %+v, want 1", cpu.IOLinks)
	}
	l := cpu.IOLinks[0]
	if l.Index != 0 || l.HostIndex != 1 || l.NodeFrom != 0 || l.NodeTo != 1 {
		t.Errorf("CPU io_link = %+v, want index 0 (host 1), 0->1", l)
	}
	if propValue(t, l.Properties, "node_from") != "0" || propValue(t, l.Properties, "node_to") != "1" {
		t.Errorf("CPU io_link properties not remapped:\n%s", l.Properties)
	}
	if countLines(l.Properties) != countLines(linkProperties(fakeLink{})) || propValue(t, l.Properties, "max_bandwidth") != "64000" {
		t.Errorf("CPU io_link properties not otherwise preserved:\n%s", l.Properties)
	}
	if got := propValue(t, cpu.Properties, "io_links_count"); got != "1" {
		t.Errorf("CPU io_links_count = %s, want 1", got)
	}
	if got := propValue(t, cpu.Properties, "p2p_links_count"); got != "0" {
		t.Errorf("CPU p2p_links_count = %s, want 0", got)
	}

	// Surviving GPU: host node 2 -> sandbox node 1.
	g := &topo.Nodes[1]
	if g.GPUID != 2222 || g.Index != 1 || g.HostIndex != 2 {
		t.Fatalf("node 1 = %+v, want GPU 2222 re-indexed from host node 2", g)
	}
	if len(g.IOLinks) != 1 {
		t.Fatalf("GPU io_links = %+v, want only the CPU link", g.IOLinks)
	}
	if l := g.IOLinks[0]; l.Index != 0 || l.NodeFrom != 1 || l.NodeTo != 0 ||
		propValue(t, l.Properties, "node_from") != "1" || propValue(t, l.Properties, "node_to") != "0" {
		t.Errorf("GPU io_link = %+v, want 1->0", l)
	}
	if len(g.P2PLinks) != 0 {
		t.Errorf("GPU p2p_links = %+v, want none (peer excluded)", g.P2PLinks)
	}
	if got := propValue(t, g.Properties, "io_links_count"); got != "1" {
		t.Errorf("GPU io_links_count = %s, want 1 (was 2)", got)
	}
	if got := propValue(t, g.Properties, "p2p_links_count"); got != "0" {
		t.Errorf("GPU p2p_links_count = %s, want 0 (was 1)", got)
	}
	if got := propValue(t, g.Properties, "drm_render_minor"); got != "129" {
		t.Errorf("GPU drm_render_minor = %s, want 129", got)
	}
	if g.Capability&amdgpu.HSA_CAP_SVMAPI_SUPPORTED != 0 {
		t.Errorf("SVMAPI not masked")
	}

	if len(hs.GPUs) != 1 {
		t.Fatalf("GPUs = %+v", hs.GPUs)
	}
	if gi := hs.GPUs[0]; gi.GPUID != 2222 || gi.NodeIndex != 1 || gi.HostNodeIndex != 2 || gi.RenderMinor != 129 || gi.PCISlot != "0000:83:00.0" {
		t.Errorf("GPUs[0] = %+v", gi)
	}
	if got := hs.AllowedRenderMinors(); !slices.Equal(got, []uint32{129}) {
		t.Errorf("AllowedRenderMinors() = %v", got)
	}
}

func TestMultiGPUAll(t *testing.T) {
	root := multiGPUSysfs().build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), nil, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if hs.Topology.NumNodes != 3 || propValue(t, hs.Topology.SystemProperties, "num_nodes") != "3" {
		t.Errorf("NumNodes = %d", hs.Topology.NumNodes)
	}
	if got := hs.AllowedGPUIDs(); !slices.Equal(got, []uint32{1111, 2222}) {
		t.Errorf("AllowedGPUIDs() = %v", got)
	}
	// Nothing is filtered, so link counts and links are unchanged.
	n2 := &hs.Topology.Nodes[2]
	if len(n2.IOLinks) != 2 || len(n2.P2PLinks) != 1 || n2.P2PLinks[0].NodeTo != 1 {
		t.Errorf("node 2 links = %+v / %+v", n2.IOLinks, n2.P2PLinks)
	}
	if propValue(t, n2.Properties, "io_links_count") != "2" || propValue(t, n2.Properties, "p2p_links_count") != "1" {
		t.Errorf("node 2 properties counts changed:\n%s", n2.Properties)
	}
}

func TestMultiGPUP2PRemap(t *testing.T) {
	// CPU node 0 + GPUs on host nodes 1, 2, 3; expose host nodes 2 and 3.
	fs := &fakeSysfs{nodes: []fakeNode{
		{ioLinks: []fakeLink{{0, 1, 2}, {0, 2, 2}, {0, 3, 2}}},
		{
			gpu:      &fakeGPU{gpuID: 1111, gfx: rdna4Gfx, renderMinor: 128, deviceID: rdna4Dev, bus: 0x03, capability: hostGPUCapability},
			ioLinks:  []fakeLink{{1, 0, 2}},
			p2pLinks: []fakeLink{{1, 2, 2}, {1, 3, 2}},
		},
		{
			gpu:      &fakeGPU{gpuID: 2222, gfx: rdna4Gfx, renderMinor: 129, deviceID: rdna4Dev, bus: 0x43, capability: hostGPUCapability},
			ioLinks:  []fakeLink{{2, 0, 2}},
			p2pLinks: []fakeLink{{2, 1, 2}, {2, 3, 2}},
		},
		{
			gpu:      &fakeGPU{gpuID: 3333, gfx: strixHaloGfx, renderMinor: 130, deviceID: strixHaloDev, bus: 0x83, capability: hostGPUCapability},
			ioLinks:  []fakeLink{{3, 0, 2}},
			p2pLinks: []fakeLink{{3, 1, 2}, {3, 2, 2}},
		},
	}}
	root := fs.build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129, 130), []uint32{130, 129, 130}, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	topo := &hs.Topology
	if topo.NumNodes != 3 || propValue(t, topo.SystemProperties, "num_nodes") != "3" {
		t.Fatalf("NumNodes = %d", topo.NumNodes)
	}
	cpu := &topo.Nodes[0]
	if len(cpu.IOLinks) != 2 || cpu.IOLinks[0].NodeTo != 1 || cpu.IOLinks[1].NodeTo != 2 || cpu.IOLinks[1].Index != 1 || cpu.IOLinks[1].HostIndex != 2 {
		t.Errorf("CPU io_links = %+v", cpu.IOLinks)
	}
	for i, want := range []struct {
		gpuID, peer uint32
	}{{2222, 2}, {3333, 1}} {
		n := &topo.Nodes[i+1]
		if n.GPUID != want.gpuID || n.Index != uint32(i+1) {
			t.Fatalf("node %d = %+v", i+1, n)
		}
		if len(n.P2PLinks) != 1 {
			t.Fatalf("node %d p2p_links = %+v, want 1", n.Index, n.P2PLinks)
		}
		l := n.P2PLinks[0]
		if l.Index != 0 || l.NodeFrom != n.Index || l.NodeTo != want.peer ||
			propValue(t, l.Properties, "node_from") != fmt.Sprint(n.Index) || propValue(t, l.Properties, "node_to") != fmt.Sprint(want.peer) {
			t.Errorf("node %d p2p link = %+v, want %d->%d", n.Index, l, n.Index, want.peer)
		}
		if propValue(t, n.Properties, "p2p_links_count") != "1" || propValue(t, n.Properties, "io_links_count") != "1" {
			t.Errorf("node %d counts wrong:\n%s", n.Index, n.Properties)
		}
	}
}

func TestNumNodesAbsent(t *testing.T) {
	fs := multiGPUSysfs()
	fs.omitNumNodes = true
	root := fs.build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{128}, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if want := "platform_oem 0\nplatform_id 0\nplatform_rev 0\n"; hs.Topology.SystemProperties != want {
		t.Errorf("SystemProperties = %q, want %q", hs.Topology.SystemProperties, want)
	}
	if hs.Topology.NumNodes != 2 {
		t.Errorf("NumNodes = %d, want 2", hs.Topology.NumNodes)
	}
}

func TestRejections(t *testing.T) {
	for _, test := range []struct {
		name    string
		fs      *fakeSysfs
		probe   *fakeProber
		minors  []uint32
		wantErr string
	}{
		{
			name:    "gfx1150 Strix Point",
			fs:      singleGPUSysfs(strixPointGfx, 0x150e),
			probe:   newFakeProber(23, 64, 128),
			wantErr: "unsupported GPU gfx1150",
		},
		{
			name:    "gfx1100 RDNA 3",
			fs:      singleGPUSysfs(rdna3Gfx, 0x744c),
			probe:   newFakeProber(23, 64, 128),
			wantErr: "unsupported GPU gfx1100",
		},
		{
			name:    "gfx1030 RDNA 2",
			fs:      singleGPUSysfs(rdna2Gfx, 0x73bf),
			probe:   newFakeProber(23, 64, 128),
			minors:  []uint32{128},
			wantErr: "unsupported GPU gfx1030",
		},
		{
			name:    "KFD 1.15",
			fs:      strixHaloSysfs(),
			probe:   newFakeProber(15, 64, 128),
			wantErr: "unsupported KFD ABI version 1.15",
		},
		{
			name:    "KFD major 2",
			fs:      strixHaloSysfs(),
			probe:   &fakeProber{kfd: KFDABIVersion{2, 0}, drm: map[uint32]DRMVersionInfo{128: {Name: "amdgpu", Major: 3, Minor: 64}}},
			wantErr: "unsupported KFD ABI version 2.0",
		},
		{
			name:    "KFD probe failure",
			fs:      strixHaloSysfs(),
			probe:   &fakeProber{kfdErr: errors.New("ENOENT")},
			wantErr: "querying KFD ABI version",
		},
		{
			name:    "DRM 3.58",
			fs:      strixHaloSysfs(),
			probe:   newFakeProber(23, 58, 128),
			wantErr: "unsupported DRM driver \"amdgpu\" 3.58.0",
		},
		{
			name:    "DRM driver radeon",
			fs:      strixHaloSysfs(),
			probe:   &fakeProber{kfd: KFDABIVersion{1, 23}, drm: map[uint32]DRMVersionInfo{128: {Name: "radeon", Major: 3, Minor: 64}}},
			wantErr: "DRM driver \"radeon\" is not \"amdgpu\"",
		},
		{
			name:    "missing requested render minor",
			fs:      strixHaloSysfs(),
			probe:   newFakeProber(23, 64, 128),
			minors:  []uint32{128, 130},
			wantErr: "renderD130 not found",
		},
		{
			name:    "invalid render minor",
			fs:      strixHaloSysfs(),
			probe:   newFakeProber(23, 64, 128),
			minors:  []uint32{0},
			wantErr: "invalid DRM render minor 0",
		},
		{
			name:    "no GPUs",
			fs:      &fakeSysfs{nodes: []fakeNode{{}}},
			probe:   newFakeProber(23, 64),
			wantErr: "no AMD GPU nodes",
		},
		{
			name: "non-AMD PCI vendor",
			fs: &fakeSysfs{nodes: []fakeNode{{}, {
				gpu: &fakeGPU{gpuID: 1, gfx: strixHaloGfx, renderMinor: 128, deviceID: strixHaloDev, bus: 0xc5, vendorID: 0x10de},
			}}},
			probe:   newFakeProber(23, 64, 128),
			wantErr: "is not AMD",
		},
		{
			name: "KFD/PCI device mismatch",
			fs: &fakeSysfs{nodes: []fakeNode{{}, {
				gpu: &fakeGPU{gpuID: 1, gfx: strixHaloGfx, renderMinor: 128, deviceID: strixHaloDev, kfdDeviceID: 0x1234, bus: 0xc5},
			}}},
			probe:   newFakeProber(23, 64, 128),
			wantErr: "does not match PCI device",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := test.fs.build(t)
			hs, err := CollectHostSettingsFromSysfs(root, test.probe, test.minors, false)
			if err == nil {
				t.Fatalf("CollectHostSettingsFromSysfs succeeded with GPUs %+v; want error containing %q", hs.GPUs, test.wantErr)
			}
			if !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("CollectHostSettingsFromSysfs error = %q, want it to contain %q", err, test.wantErr)
			}
		})
	}
}

func TestAllowUnsupported(t *testing.T) {
	// Legacy RDNA 3 GPU on an old KFD and DRM driver.
	root := singleGPUSysfs(rdna3Gfx, 0x744c).build(t)
	probe := newFakeProber(14, 50, 128)
	hs, err := CollectHostSettingsFromSysfs(root, probe, []uint32{128}, true)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs(allowUnsupported) failed: %v", err)
	}
	if !hs.AllowUnsupported {
		t.Errorf("AllowUnsupported = false")
	}
	if len(hs.GPUs) != 1 {
		t.Fatalf("GPUs = %+v", hs.GPUs)
	}
	g := hs.GPUs[0]
	if g.GfxTarget != "gfx1100" || g.Supported || g.DRMVersionMinor != 50 {
		t.Errorf("GPUs[0] = %+v, want unsupported gfx1100 with DRM 3.50", g)
	}
	n := &hs.Topology.Nodes[1]
	if n.Capability&amdgpu.HSA_CAP_SVMAPI_SUPPORTED != 0 || n.HostCapability&amdgpu.HSA_CAP_SVMAPI_SUPPORTED == 0 {
		t.Errorf("SVMAPI not masked with allowUnsupported: cap %#x host %#x", n.Capability, n.HostCapability)
	}
	if got := propValue(t, n.Properties, "capability"); got != fmt.Sprint(uint64(hostGPUCapability&^amdgpu.HSA_CAP_SVMAPI_SUPPORTED)) {
		t.Errorf("properties capability = %s", got)
	}
	if hs.HasCreateProcess {
		t.Errorf("HasCreateProcess = true with KFD 1.14")
	}

	// Isolation still applies with allowUnsupported: a missing render node
	// is still an error.
	if _, err := CollectHostSettingsFromSysfs(root, probe, []uint32{129}, true); err == nil {
		t.Errorf("missing render minor accepted with allowUnsupported")
	}
}

func TestAllowUnsupportedIsolatesMultiGPU(t *testing.T) {
	fs := multiGPUSysfs()
	fs.nodes[1].gpu.gfx = rdna3Gfx
	fs.nodes[2].gpu.gfx = rdna3Gfx
	root := fs.build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{128}, true)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if got := hs.AllowedGPUIDs(); !slices.Equal(got, []uint32{1111}) {
		t.Errorf("AllowedGPUIDs() = %v, want [1111]", got)
	}
	g := &hs.Topology.Nodes[1]
	if len(g.P2PLinks) != 0 || propValue(t, g.Properties, "p2p_links_count") != "0" {
		t.Errorf("P2P link to excluded GPU survived: %+v", g.P2PLinks)
	}
	if g.Capability&amdgpu.HSA_CAP_SVMAPI_SUPPORTED != 0 {
		t.Errorf("SVMAPI not masked")
	}
}

func TestDRMUserQ(t *testing.T) {
	for _, test := range []struct {
		name       string
		drmMinor   int32
		param      string
		probeOK    bool
		probeErr   error
		want       bool
		wantProbed bool
	}{
		{name: "old driver", drmMinor: 62, param: "1", probeOK: true, want: false, wantProbed: false},
		{name: "param disabled", drmMinor: 64, param: "0", probeOK: true, want: false, wantProbed: false},
		{name: "param enabled", drmMinor: 64, param: "1", probeOK: true, want: true, wantProbed: true},
		{name: "param enabled but device lacks support", drmMinor: 64, param: "1", probeOK: false, want: false, wantProbed: true},
		{name: "param userq only", drmMinor: 63, param: "2", probeOK: true, want: true, wantProbed: true},
		{name: "param auto", drmMinor: 63, param: "-1", probeOK: true, want: true, wantProbed: true},
		{name: "param absent", drmMinor: 63, param: "", probeOK: true, want: true, wantProbed: true},
		{name: "probe error", drmMinor: 64, param: "1", probeOK: true, probeErr: errors.New("EINVAL"), want: false, wantProbed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fs := strixHaloSysfs()
			fs.userQueueParam = test.param
			root := fs.build(t)
			probe := newFakeProber(23, test.drmMinor, 128)
			probe.userq[128] = test.probeOK
			probe.userqErr = test.probeErr
			hs, err := CollectHostSettingsFromSysfs(root, probe, nil, false)
			if err != nil {
				t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
			}
			if hs.GPUs[0].HasUserQ != test.want || hs.SupportsDRMUserQ() != test.want {
				t.Errorf("HasUserQ = %v, SupportsDRMUserQ() = %v; want %v", hs.GPUs[0].HasUserQ, hs.SupportsDRMUserQ(), test.want)
			}
			if probed := len(probe.userqCalls) != 0; probed != test.wantProbed {
				t.Errorf("probed = %v, want %v", probed, test.wantProbed)
			}
			wantParam := UserQueueParamAuto
			if test.param != "" {
				fmt.Sscan(test.param, &wantParam)
			}
			if hs.UserQueueParam != wantParam {
				t.Errorf("UserQueueParam = %d, want %d", hs.UserQueueParam, wantParam)
			}
		})
	}
	if (&HostSettings{}).SupportsDRMUserQ() {
		t.Errorf("SupportsDRMUserQ() = true with no GPUs")
	}
}

// ---------------------------------------------------------------------------
// Serialization
// ---------------------------------------------------------------------------

func collectMultiGPU(t *testing.T) *HostSettings {
	t.Helper()
	root := multiGPUSysfs().build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), nil, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	return hs
}

func TestJSONRoundTrip(t *testing.T) {
	hs := collectMultiGPU(t)
	b, err := json.Marshal(hs)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	for _, key := range []string{`"kfd_version"`, `"has_create_process"`, `"topology"`, `"gpus"`, `"gfx_target":"gfx1201"`, `"p2p_links"`, `io_links_count 2\n`, `"pci_slot":"0000:83:00.0"`} {
		if !bytes.Contains(b, []byte(key)) {
			t.Errorf("JSON does not contain %s:\n%s", key, b)
		}
	}
	var got HostSettings
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if !reflect.DeepEqual(&got, hs) {
		t.Errorf("JSON round trip mismatch:\ngot  %+v\nwant %+v", got, *hs)
	}
}

func TestStateRoundTrip(t *testing.T) {
	hs := collectMultiGPU(t)
	var buf bytes.Buffer
	ctx := context.Background()
	if _, err := state.Save(ctx, &buf, hs); err != nil {
		t.Fatalf("state.Save failed: %v", err)
	}
	var got HostSettings
	if _, err := state.Load(ctx, &buf, &got); err != nil {
		t.Fatalf("state.Load failed: %v", err)
	}
	if !reflect.DeepEqual(&got, hs) {
		t.Errorf("state round trip mismatch:\ngot  %+v\nwant %+v", got, *hs)
	}

	caps := SupportedDriverCaps
	buf.Reset()
	if _, err := state.Save(ctx, &buf, &caps); err != nil {
		t.Fatalf("state.Save(DriverCaps) failed: %v", err)
	}
	var gotCaps DriverCaps
	if _, err := state.Load(ctx, &buf, &gotCaps); err != nil {
		t.Fatalf("state.Load(DriverCaps) failed: %v", err)
	}
	if gotCaps != caps {
		t.Errorf("DriverCaps state round trip = %v, want %v", gotCaps, caps)
	}
}

// TestStateFieldsMatchStruct guards the hand-maintained
// amdconf_state_autogen.go against drifting from the struct definitions.
func TestStateFieldsMatchStruct(t *testing.T) {
	for _, obj := range []state.Type{
		&GPUInfo{},
		&HostSettings{},
		&KFDABIVersion{},
		&KFDCacheSnapshot{},
		&KFDIOLinkSnapshot{},
		&KFDMemBankSnapshot{},
		&KFDNodeSnapshot{},
		&KFDTopologySnapshot{},
	} {
		typ := reflect.TypeOf(obj).Elem()
		var want []string
		for i := 0; i < typ.NumField(); i++ {
			if f := typ.Field(i); f.Name != "_" {
				want = append(want, f.Name)
			}
		}
		if got := obj.StateFields(); !slices.Equal(got, want) {
			t.Errorf("%s.StateFields() = %v, want %v", typ.Name(), got, want)
		}
		if got, want := obj.StateTypeName(), "pkg/sentry/devices/amdproxy/amdconf."+typ.Name(); got != want {
			t.Errorf("StateTypeName() = %q, want %q", got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Property formatting (whitespace, tabs, CRLF, duplicates)
// ---------------------------------------------------------------------------

// checkSerializedTopology checks that the serialized properties of every
// node, link and the system agree with the parsed fields, as libhsakmt would
// read them.
func checkSerializedTopology(t *testing.T, topo *KFDTopologySnapshot) {
	t.Helper()
	if got := hsakmtScan(topo.SystemProperties)["num_nodes"]; got != uint64(topo.NumNodes) {
		t.Errorf("system_properties num_nodes reads as %d, NumNodes = %d:\n%q", got, topo.NumNodes, topo.SystemProperties)
	}
	for i := range topo.Nodes {
		n := &topo.Nodes[i]
		props := hsakmtScan(n.Properties)
		if props["capability"] != n.Capability {
			t.Errorf("node %d: capability reads as %#x, Capability = %#x", n.Index, props["capability"], n.Capability)
		}
		if n.IsGPU() {
			for _, line := range strings.Split(n.Properties, "\n") {
				if f := strings.Fields(line); len(f) == 2 && f[0] == "capability" {
					if v, _ := strconv.ParseUint(f[1], 10, 64); v&amdgpu.HSA_CAP_SVMAPI_SUPPORTED != 0 {
						t.Errorf("node %d: line %q advertises SVM", n.Index, line)
					}
				}
			}
		}
		if props["io_links_count"] != uint64(len(n.IOLinks)) || props["p2p_links_count"] != uint64(len(n.P2PLinks)) {
			t.Errorf("node %d: link counts read as %d/%d, have %d/%d links", n.Index, props["io_links_count"], props["p2p_links_count"], len(n.IOLinks), len(n.P2PLinks))
		}
		for _, l := range append(append([]KFDIOLinkSnapshot(nil), n.IOLinks...), n.P2PLinks...) {
			lp := hsakmtScan(l.Properties)
			if lp["node_from"] != uint64(l.NodeFrom) || lp["node_to"] != uint64(l.NodeTo) || l.NodeFrom != n.Index || l.NodeTo >= topo.NumNodes {
				t.Errorf("node %d link %d: reads as %d->%d, fields %d->%d:\n%q", n.Index, l.Index, lp["node_from"], lp["node_to"], l.NodeFrom, l.NodeTo, l.Properties)
			}
		}
	}
}

func TestPropertyFormatting(t *testing.T) {
	host := uint64(hostGPUCapability)
	for _, tc := range []struct {
		name  string
		style func(string) string
		extra string
	}{
		{name: "canonical"},
		{name: "indented CRLF", style: crlfIndent},
		{name: "duplicate capability", extra: fmt.Sprintf("capability %d\n", host)},
		// These duplicates agree with the counts of the exposed host node 2
		// (and conflict with those of the excluded node 1, which is
		// therefore skipped as unidentifiable).
		{name: "duplicate counts, indented CRLF", style: crlfIndent, extra: "io_links_count 2\np2p_links_count 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := multiGPUSysfs()
			fs.propStyle = tc.style
			fs.extraGPUProps = tc.extra
			root := fs.build(t)
			hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{129}, false)
			if err != nil {
				t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
			}
			topo := &hs.Topology
			if topo.NumNodes != 2 || len(topo.Nodes) != 2 {
				t.Fatalf("NumNodes = %d", topo.NumNodes)
			}
			g := &topo.Nodes[1]
			if g.HostCapability != host || g.Capability != host&^amdgpu.HSA_CAP_SVMAPI_SUPPORTED {
				t.Errorf("HostCapability = %#x, Capability = %#x", g.HostCapability, g.Capability)
			}
			if strings.Contains(g.Properties, fmt.Sprint(host)) {
				t.Errorf("GPU properties retain the host capability:\n%q", g.Properties)
			}
			if g.DRMRenderMinor != 129 || g.GfxTargetVersion != rdna4Gfx || g.CWSRSize != shCWSRSize {
				t.Errorf("parsed GPU fields = %+v", g)
			}
			checkSerializedTopology(t, topo)
			if tc.style != nil {
				// Formatting other than rewritten values is preserved.
				if !strings.Contains(g.Properties, "\r\n") || !strings.Contains(topo.SystemProperties, "\r\n") || !strings.Contains(g.Properties, "\t") {
					t.Errorf("formatting not preserved:\n%q", g.Properties)
				}
			}
		})
	}
}

func TestPropertyConflicts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra string
	}{
		// libhsakmt would use the last capability, which still has SVM.
		{"conflicting capability", "  capability 0\r\n"},
		{"conflicting link count", "io_links_count 7\n"},
		{"malformed line", "capability 1 2\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := strixHaloSysfs()
			fs.extraGPUProps = tc.extra
			root := fs.build(t)
			if hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128), nil, false); err == nil {
				t.Errorf("CollectHostSettingsFromSysfs succeeded: %+v", hs.Topology.Nodes[1].Properties)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Excluded GPU isolation
// ---------------------------------------------------------------------------

// replaceWithDir replaces the file p with an empty directory, which makes
// reading it fail (EISDIR) regardless of privileges.
func replaceWithDir(t *testing.T, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0755); err != nil {
		t.Fatal(err)
	}
}

func TestExcludedGPUDoesNotBlockSubset(t *testing.T) {
	// Host node 1 is renderD128 (excluded); host node 2 is renderD129.
	node1 := func(root string) string { return filepath.Join(root, KFDTopologyPath, "nodes/1") }
	for _, tc := range []struct {
		name   string
		root   bool // requires privileges to be dropped
		break_ func(t *testing.T, dir string)
	}{
		{name: "gpu_id unreadable", break_: func(t *testing.T, dir string) { replaceWithDir(t, filepath.Join(dir, "gpu_id")) }},
		{name: "gpu_id EACCES", root: true, break_: func(t *testing.T, dir string) { os.Chmod(filepath.Join(dir, "gpu_id"), 0) }},
		{name: "properties EACCES", root: true, break_: func(t *testing.T, dir string) { os.Chmod(filepath.Join(dir, "properties"), 0) }},
		{name: "properties missing", break_: func(t *testing.T, dir string) { os.Remove(filepath.Join(dir, "properties")) }},
		{name: "gpu_id garbage", break_: func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, "gpu_id"), "bogus\n") }},
		{name: "drm_render_minor missing", break_: func(t *testing.T, dir string) {
			p := filepath.Join(dir, "properties")
			b, _ := os.ReadFile(p)
			writeFile(t, p, strings.Replace(string(b), "drm_render_minor 128\n", "", 1))
		}},
		{name: "properties malformed", break_: func(t *testing.T, dir string) {
			p := filepath.Join(dir, "properties")
			b, _ := os.ReadFile(p)
			writeFile(t, p, string(b)+"drm_render_minor 130\n")
		}},
		{name: "name unreadable", break_: func(t *testing.T, dir string) { replaceWithDir(t, filepath.Join(dir, "name")) }},
		{name: "gfx_target_version missing", break_: func(t *testing.T, dir string) {
			p := filepath.Join(dir, "properties")
			b, _ := os.ReadFile(p)
			writeFile(t, p, strings.Replace(string(b), fmt.Sprintf("gfx_target_version %d\n", rdna4Gfx), "", 1))
		}},
		{name: "mem_bank unreadable", break_: func(t *testing.T, dir string) { replaceWithDir(t, filepath.Join(dir, "mem_banks/0/properties")) }},
		{name: "cache malformed", break_: func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, "caches/0/properties"), "level 1 2\n") }},
		{name: "io_link missing node_to", break_: func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "io_links/0/properties"), "type 2\nnode_from 1\n")
		}},
		{name: "p2p_links unreadable", break_: func(t *testing.T, dir string) { os.Chmod(filepath.Join(dir, "p2p_links"), 0) }, root: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.root && os.Getuid() == 0 {
				t.Skip("permission checks do not apply to root")
			}
			root := multiGPUSysfs().build(t)
			tc.break_(t, node1(root))
			t.Cleanup(func() {
				filepath.Walk(root, func(p string, _ os.FileInfo, _ error) error { os.Chmod(p, 0755); return nil })
			})

			hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{129}, false)
			if err != nil {
				t.Fatalf("collecting renderD129 failed because of excluded renderD128: %v", err)
			}
			if got := hs.AllowedGPUIDs(); !slices.Equal(got, []uint32{2222}) {
				t.Errorf("AllowedGPUIDs() = %v, want [2222]", got)
			}
			topo := &hs.Topology
			if topo.HostNumNodes != 3 || topo.NumNodes != 2 || topo.Nodes[1].HostIndex != 2 {
				t.Errorf("HostNumNodes = %d, NumNodes = %d, nodes %+v", topo.HostNumNodes, topo.NumNodes, topo.Nodes)
			}
			checkSerializedTopology(t, topo)

			// Exposing all GPUs, or the broken GPU itself, still fails.
			if _, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), nil, false); err == nil {
				t.Errorf("collecting all GPUs succeeded with a broken GPU node")
			}
			if _, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{128, 129}, false); err == nil {
				t.Errorf("collecting the broken GPU succeeded")
			}
		})
	}
}

func TestRequestedGPUMustBeIdentified(t *testing.T) {
	root := multiGPUSysfs().build(t)
	replaceWithDir(t, filepath.Join(root, KFDTopologyPath, "nodes/2/gpu_id"))
	_, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{129}, false)
	if err == nil || !strings.Contains(err.Error(), "renderD129 not found") || !strings.Contains(err.Error(), "1 GPU node(s) could not be identified") {
		t.Errorf("CollectHostSettingsFromSysfs = %v, want renderD129 not found with an unidentified node", err)
	}
}

func TestUnreadableCPUNodeIsFatal(t *testing.T) {
	root := multiGPUSysfs().build(t)
	os.Remove(filepath.Join(root, KFDTopologyPath, "nodes/0/properties"))
	if _, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{129}, false); err == nil {
		t.Errorf("CollectHostSettingsFromSysfs succeeded without CPU node properties")
	}
}

// ---------------------------------------------------------------------------
// DRM driver identity
// ---------------------------------------------------------------------------

func TestAllowUnsupportedRequiresAMDGPUDriver(t *testing.T) {
	root := strixHaloSysfs().build(t)
	for _, name := range []string{"radeon", "", "amdgpu2", "i915"} {
		probe := &fakeProber{kfd: KFDABIVersion{1, 23}, drm: map[uint32]DRMVersionInfo{128: {Name: name, Major: 3, Minor: 64}}}
		_, err := CollectHostSettingsFromSysfs(root, probe, []uint32{128}, true)
		if want := fmt.Sprintf("DRM driver %q is not \"amdgpu\"", name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DRM driver %q with allowUnsupported: err = %v, want %q", name, err, want)
		}
	}
	// allowUnsupported does relax an old amdgpu version.
	if _, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 40, 128), []uint32{128}, true); err != nil {
		t.Errorf("old amdgpu DRM with allowUnsupported failed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Topology generation changes
// ---------------------------------------------------------------------------

func TestGenerationChangeRetries(t *testing.T) {
	root := multiGPUSysfs().build(t)
	genPath := filepath.Join(root, KFDTopologyPath, "generation_id")
	probe := newFakeProber(23, 64, 128, 129)
	probe.onDRMVersion = func(uint32) {
		if probe.drmCalls == 1 {
			// Hot-plug during the first attempt's device probes.
			writeFile(t, genPath, "8\n")
		}
	}
	hs, err := CollectHostSettingsFromSysfs(root, probe, []uint32{129}, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if hs.Topology.GenerationID != "8\n" {
		t.Errorf("GenerationID = %q, want the stable generation \"8\\n\"", hs.Topology.GenerationID)
	}
	if probe.drmCalls != 2 {
		t.Errorf("DRMVersion called %d times, want 2 (one per attempt)", probe.drmCalls)
	}
}

func TestGenerationNeverStabilizes(t *testing.T) {
	root := strixHaloSysfs().build(t)
	genPath := filepath.Join(root, KFDTopologyPath, "generation_id")
	probe := newFakeProber(23, 64, 128)
	probe.onDRMVersion = func(uint32) { writeFile(t, genPath, fmt.Sprintf("%d\n", 100+probe.drmCalls)) }
	_, err := CollectHostSettingsFromSysfs(root, probe, nil, false)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("did not stabilize in %d collection attempts", maxCollectAttempts)) {
		t.Errorf("CollectHostSettingsFromSysfs = %v, want topology did not stabilize", err)
	}
	if probe.drmCalls != maxCollectAttempts {
		t.Errorf("DRMVersion called %d times, want %d", probe.drmCalls, maxCollectAttempts)
	}
}

func setCollectAttemptHook(t *testing.T, hook func(attempt int)) {
	collectAttemptHook = hook
	t.Cleanup(func() { collectAttemptHook = nil })
}

func TestGenerationChangeWithTransientMissingNode(t *testing.T) {
	root := multiGPUSysfs().build(t)
	topoDir := filepath.Join(root, KFDTopologyPath)
	props := filepath.Join(topoDir, "nodes/2/properties")
	saved, err := os.ReadFile(props)
	if err != nil {
		t.Fatal(err)
	}
	// The first attempt sees node 2 half-created...
	os.Remove(props)
	var attempts []int
	setCollectAttemptHook(t, func(attempt int) {
		attempts = append(attempts, attempt)
		if attempt == 1 {
			// ... which KFD completes, bumping the generation.
			writeFile(t, props, string(saved))
			writeFile(t, filepath.Join(topoDir, "generation_id"), "8\n")
		}
	})
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), nil, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if !slices.Equal(attempts, []int{1, 2}) || hs.Topology.GenerationID != "8\n" || len(hs.GPUs) != 2 {
		t.Errorf("attempts = %v, GenerationID = %q, GPUs = %d", attempts, hs.Topology.GenerationID, len(hs.GPUs))
	}
}

func TestStableGenerationErrorIsNotRetried(t *testing.T) {
	root := multiGPUSysfs().build(t)
	os.Remove(filepath.Join(root, KFDTopologyPath, "nodes/2/properties"))
	var attempts []int
	setCollectAttemptHook(t, func(attempt int) { attempts = append(attempts, attempt) })
	if _, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), nil, false); err == nil || !strings.Contains(err.Error(), "properties") {
		t.Errorf("CollectHostSettingsFromSysfs = %v, want missing properties error", err)
	}
	if !slices.Equal(attempts, []int{1}) {
		t.Errorf("attempts = %v, want [1]", attempts)
	}
}

// ---------------------------------------------------------------------------
// Extended render minors
// ---------------------------------------------------------------------------

func TestExtendedRenderMinor(t *testing.T) {
	for _, minor := range []uint32{192, 300, 1<<20 - 1} {
		fs := singleGPUSysfs(strixHaloGfx, strixHaloDev)
		fs.nodes[1].gpu.renderMinor = minor
		root := fs.build(t)
		for _, want := range [][]uint32{{minor}, nil} {
			hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, minor), want, false)
			if err != nil {
				t.Fatalf("renderD%d (allowed %v): %v", minor, want, err)
			}
			if got := hs.AllowedRenderMinors(); !slices.Equal(got, []uint32{minor}) || hs.Topology.Nodes[1].DRMRenderMinor != int32(minor) {
				t.Errorf("renderD%d: AllowedRenderMinors() = %v", minor, got)
			}
		}
	}

	// An extended minor must be verified to be a render node.
	for _, tc := range []struct {
		dev     string
		wantErr string
	}{
		{"226:64\n", "not DRM render node renderD192"},
		{"10:192\n", "not DRM render node renderD192"},
		{"-", "required sysfs file"},
	} {
		fs := singleGPUSysfs(strixHaloGfx, strixHaloDev)
		fs.nodes[1].gpu.renderMinor = 192
		fs.nodes[1].gpu.renderDev = tc.dev
		root := fs.build(t)
		if _, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 192), []uint32{192}, false); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("renderD192 with dev %q: err = %v, want %q", tc.dev, err, tc.wantErr)
		}
	}

	for _, m := range []uint32{0, 63, 127, 1 << 20} {
		if _, err := normalizeRenderMinors([]uint32{m}); err == nil {
			t.Errorf("normalizeRenderMinors(%d) succeeded", m)
		}
	}
	if got, err := normalizeRenderMinors([]uint32{192, 128, 191, 192}); err != nil || !slices.Equal(got, []uint32{128, 191, 192}) {
		t.Errorf("normalizeRenderMinors = %v, %v", got, err)
	}
}

// ---------------------------------------------------------------------------
// KFD/PCI identity
// ---------------------------------------------------------------------------

func u32p(v uint32) *uint32 { return &v }

func TestPartitionedLocationID(t *testing.T) {
	// One PCI device (bus 0xc1, device 0, function 0) partitioned into two
	// KFD nodes, whose location_ids have the KFD node IDs 0 and 1 ORed in.
	fs := &fakeSysfs{nodes: []fakeNode{
		{ioLinks: []fakeLink{{0, 1, 2}, {0, 2, 2}}},
		{
			gpu:     &fakeGPU{gpuID: 1111, gfx: rdna4Gfx, renderMinor: 128, deviceID: rdna4Dev, bus: 0xc1, locationID: u32p(0xc100 | 0)},
			ioLinks: []fakeLink{{1, 0, 2}},
		},
		{
			gpu:     &fakeGPU{gpuID: 2222, gfx: rdna4Gfx, renderMinor: 129, deviceID: rdna4Dev, bus: 0xc1, locationID: u32p(0xc100 | 1)},
			ioLinks: []fakeLink{{2, 0, 2}},
		},
	}}
	root := fs.build(t)
	hs, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), nil, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs failed: %v", err)
	}
	if len(hs.GPUs) != 2 || hs.GPUs[0].PCISlot != "0000:c1:00.0" || hs.GPUs[1].PCISlot != "0000:c1:00.0" || hs.Topology.Nodes[2].LocationID != 0xc101 {
		t.Errorf("GPUs = %+v", hs.GPUs)
	}
	// Partition IDs up to MAX_KFD_NODES - 1 are accepted.
	fs.nodes[2].gpu.locationID = u32p(0xc100 | 7)
	if _, err := CollectHostSettingsFromSysfs(fs.build(t), newFakeProber(23, 64, 128, 129), []uint32{129}, false); err != nil {
		t.Errorf("partition 7: %v", err)
	}
}

func TestKFDPCIIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gpu     fakeGPU
		wantErr string
	}{
		{name: "zero location_id at 0000:00:00.0", gpu: fakeGPU{bus: 0, locationID: u32p(0)}},
		{name: "function bits set on both", gpu: fakeGPU{bus: 0x03, locationID: u32p(0x0300)}},
		// Previously skipped because location_id was 0.
		{name: "zero location_id elsewhere", gpu: fakeGPU{bus: 0xc5, locationID: u32p(0)}, wantErr: "location_id 0x0 (00:00.0) does not match PCI slot 0000:c5:00.0"},
		{name: "other bus", gpu: fakeGPU{bus: 0xc5, locationID: u32p(0xc600)}, wantErr: "does not match PCI slot"},
		{name: "other device", gpu: fakeGPU{bus: 0xc5, locationID: u32p(0xc500 | 1<<3)}, wantErr: "does not match PCI slot"},
		{name: "high bits", gpu: fakeGPU{bus: 0xc5, locationID: u32p(0x1c500)}, wantErr: "does not match PCI slot"},
		{name: "other domain", gpu: fakeGPU{bus: 0xc5, kfdDomain: 1}, wantErr: "KFD domain 0x1 does not match PCI domain 0x0"},
		{name: "other vendor", gpu: fakeGPU{bus: 0xc5, kfdVendorID: 0x10de}, wantErr: "KFD vendor_id 0x10de does not match PCI vendor 0x1002"},
		{name: "other device_id", gpu: fakeGPU{bus: 0xc5, kfdDeviceID: 0x1234}, wantErr: "KFD device_id 0x1234 does not match PCI device 0x1586"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.gpu
			g.gpuID, g.gfx, g.renderMinor, g.deviceID = 52141, strixHaloGfx, 128, strixHaloDev
			fs := &fakeSysfs{nodes: []fakeNode{{}, {gpu: &g}}}
			_, err := CollectHostSettingsFromSysfs(fs.build(t), newFakeProber(23, 64, 128), nil, false)
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("CollectHostSettingsFromSysfs failed: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("CollectHostSettingsFromSysfs = %v, want error containing %q", err, tc.wantErr)
			}
			// allowUnsupported does not relax identity checks.
			if _, err := CollectHostSettingsFromSysfs(fs.build(t), newFakeProber(23, 64, 128), nil, true); err == nil {
				t.Errorf("identity mismatch accepted with allowUnsupported")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Persistence
// ---------------------------------------------------------------------------

func TestSaveLoadHostSettings(t *testing.T) {
	hs := collectMultiGPU(t)
	// Save must create missing parent directories.
	dst := filepath.Join(t.TempDir(), "var/lib/gvisor", filepath.Base(SnapshotPath))
	if err := hs.Save(dst); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("Stat(%q) failed: %v", dst, err)
	}
	if got := fi.Mode().Perm(); got&^0644 != 0 {
		t.Errorf("snapshot mode = %#o, want at most 0644", got)
	}
	got, err := LoadHostSettings(dst)
	if err != nil {
		t.Fatalf("LoadHostSettings failed: %v", err)
	}
	if !reflect.DeepEqual(got, hs) {
		t.Errorf("Save/LoadHostSettings round trip mismatch:\ngot  %+v\nwant %+v", got, hs)
	}
}

func TestSaveNilHostSettings(t *testing.T) {
	var hs *HostSettings
	dst := filepath.Join(t.TempDir(), "hs.json")
	if err := hs.Save(dst); err == nil {
		t.Errorf("Save on nil HostSettings succeeded")
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Save on nil HostSettings created %q (err=%v)", dst, err)
	}
}

func TestLoadHostSettingsNotExist(t *testing.T) {
	got, err := LoadHostSettings(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || got != nil {
		t.Errorf("LoadHostSettings(missing) = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestLoadHostSettingsMalformed(t *testing.T) {
	dir := t.TempDir()
	for _, content := range []string{"", "{", "not json", `{"gpus": 5}`} {
		p := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if got, err := LoadHostSettings(p); err == nil {
			t.Errorf("LoadHostSettings(%q) = (%v, nil), want error", content, got)
		}
	}
	// A directory is not a valid snapshot either.
	if _, err := LoadHostSettings(dir); err == nil {
		t.Errorf("LoadHostSettings(directory) succeeded")
	}
}

func TestPopularCapabilitySets(t *testing.T) {
	got := PopularCapabilitySets()
	want := []DriverCaps{
		DefaultDriverCaps,
		DefaultDriverCaps | CapGraphics,
		DefaultDriverCaps | CapVideo,
		AllContainerDriverCaps,
		AllContainerDriverCaps | CapProfiling,
	}
	slices.Sort(want)
	want = slices.Compact(want)
	if !slices.Equal(got, want) {
		t.Errorf("PopularCapabilitySets() = %v, want %v", got, want)
	}
	if !slices.IsSorted(got) {
		t.Errorf("PopularCapabilitySets() = %v is not sorted", got)
	}
	for _, caps := range got {
		if caps&^SupportedDriverCaps != 0 {
			t.Errorf("PopularCapabilitySets() contains unsupported set %v", caps)
		}
	}
}

func TestFilterByRenderMinors(t *testing.T) {
	// 1 CPU node + 2 GPUs, with CPU<->GPU IO links and GPU<->GPU P2P links.
	hs := collectMultiGPU(t)
	orig, err := json.Marshal(hs)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	// Keep only the second GPU (render minor 129, host node 2).
	child, err := hs.FilterByRenderMinors([]uint32{129, 129})
	if err != nil {
		t.Fatalf("FilterByRenderMinors: %v", err)
	}
	topo := &child.Topology
	if topo.NumNodes != 2 || len(topo.Nodes) != 2 || topo.HostNumNodes != 3 {
		t.Fatalf("NumNodes = %d, len(Nodes) = %d, HostNumNodes = %d; want 2, 2, 3", topo.NumNodes, len(topo.Nodes), topo.HostNumNodes)
	}
	if got := propValue(t, topo.SystemProperties, "num_nodes"); got != "2" {
		t.Errorf("system_properties num_nodes = %s, want 2", got)
	}
	cpu := &topo.Nodes[0]
	if cpu.IsGPU() || cpu.Index != 0 || cpu.HostIndex != 0 {
		t.Errorf("node 0 = %+v, want the CPU node", cpu)
	}
	if len(cpu.IOLinks) != 1 {
		t.Fatalf("CPU io_links = %+v, want 1", cpu.IOLinks)
	}
	if l := cpu.IOLinks[0]; l.Index != 0 || l.HostIndex != 1 || l.NodeFrom != 0 || l.NodeTo != 1 ||
		propValue(t, l.Properties, "node_from") != "0" || propValue(t, l.Properties, "node_to") != "1" {
		t.Errorf("CPU io_link = %+v, want index 0 (host 1), 0->1", l)
	}
	if propValue(t, cpu.Properties, "io_links_count") != "1" || propValue(t, cpu.Properties, "p2p_links_count") != "0" {
		t.Errorf("CPU link counts not rewritten:\n%s", cpu.Properties)
	}
	g := &topo.Nodes[1]
	if g.GPUID != 2222 || g.Index != 1 || g.HostIndex != 2 {
		t.Fatalf("node 1 = %+v, want GPU 2222 re-indexed from node 2", g)
	}
	if len(g.IOLinks) != 1 || len(g.P2PLinks) != 0 {
		t.Fatalf("GPU links = %+v / %+v, want only the CPU io_link", g.IOLinks, g.P2PLinks)
	}
	if l := g.IOLinks[0]; l.Index != 0 || l.HostIndex != 0 || l.NodeFrom != 1 || l.NodeTo != 0 ||
		propValue(t, l.Properties, "node_from") != "1" || propValue(t, l.Properties, "node_to") != "0" {
		t.Errorf("GPU io_link = %+v, want 1->0", l)
	}
	if propValue(t, g.Properties, "io_links_count") != "1" || propValue(t, g.Properties, "p2p_links_count") != "0" {
		t.Errorf("GPU link counts not rewritten:\n%s", g.Properties)
	}
	if len(child.GPUs) != 1 {
		t.Fatalf("GPUs = %+v", child.GPUs)
	}
	if gi := child.GPUs[0]; gi.GPUID != 2222 || gi.NodeIndex != 1 || gi.HostNodeIndex != 2 || gi.RenderMinor != 129 {
		t.Errorf("GPUs[0] = %+v", gi)
	}
	if child.HasGPUID(1111) {
		t.Errorf("filtered-out GPU 1111 is exposed")
	}
	checkSerializedTopology(t, topo)

	// Filtering a collected snapshot is equivalent to collecting the subset.
	root := multiGPUSysfs().build(t)
	direct, err := CollectHostSettingsFromSysfs(root, newFakeProber(23, 64, 128, 129), []uint32{129}, false)
	if err != nil {
		t.Fatalf("CollectHostSettingsFromSysfs: %v", err)
	}
	if !reflect.DeepEqual(child, direct) {
		t.Errorf("FilterByRenderMinors(129) differs from collecting render minor 129:\ngot  %+v\nwant %+v", child, direct)
	}

	// Filtering to every GPU is the identity.
	all, err := hs.FilterByRenderMinors([]uint32{129, 128})
	if err != nil {
		t.Fatalf("FilterByRenderMinors(all): %v", err)
	}
	if !reflect.DeepEqual(all, hs) {
		t.Errorf("FilterByRenderMinors(all) differs from the original:\ngot  %+v\nwant %+v", all, hs)
	}

	// The original snapshot is never modified, and shares no mutable
	// state with the result.
	child.Topology.Nodes[0].MemBanks[0].Properties = "mutated"
	child.Topology.Nodes[0].IOLinks[0].Properties = "mutated"
	if got, err := json.Marshal(hs); err != nil || string(got) != string(orig) {
		t.Errorf("FilterByRenderMinors modified the original snapshot")
	}

	for _, test := range []struct {
		name   string
		hs     *HostSettings
		minors []uint32
	}{
		{"nil settings", nil, []uint32{128}},
		{"no minors", hs, nil},
		{"unknown minor", hs, []uint32{128, 130}},
	} {
		if _, err := test.hs.FilterByRenderMinors(test.minors); err == nil {
			t.Errorf("%s: FilterByRenderMinors(%v) succeeded", test.name, test.minors)
		}
	}
}
