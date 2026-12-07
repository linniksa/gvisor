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

package amdgpu

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"reflect"
	"structs"
	"testing"
	"unsafe"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
)

type abiType struct {
	cname   string
	new     func() marshal.Marshallable
	goSize  uintptr
	goAlign uintptr
	cSize   int
	cAlign  int
}

type abiField struct {
	ctype  string
	field  string
	goOff  uintptr
	goSize uintptr
	cOff   int
	cSize  int
}

type abiConst struct {
	name string
	got  uint64
	want uint64
}

type abiSignedConst struct {
	name string
	got  int64
	want int64
}

type abiString struct {
	name string
	got  string
	want string
}

type abiSliceTest struct {
	name string
	fn   func(t *testing.T)
}

// blankRanges returns the [start, end) byte ranges of the blank (padding)
// fields of the struct type t.
func blankRanges(t reflect.Type) [][2]uintptr {
	var r [][2]uintptr
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Name == "_" && f.Type.Size() > 0 {
			r = append(r, [2]uintptr{f.Offset, f.Offset + f.Type.Size()})
		}
		if f.Name != "_" && f.Type.Kind() == reflect.Struct {
			for _, sub := range blankRanges(f.Type) {
				r = append(r, [2]uintptr{f.Offset + sub[0], f.Offset + sub[1]})
			}
		}
		if f.Type.Kind() == reflect.Array && f.Type.Elem().Kind() == reflect.Struct {
			es := f.Type.Elem().Size()
			for j := 0; j < f.Type.Len(); j++ {
				for _, sub := range blankRanges(f.Type.Elem()) {
					base := f.Offset + uintptr(j)*es
					r = append(r, [2]uintptr{base + sub[0], base + sub[1]})
				}
			}
		}
	}
	return r
}

// randomImage returns size random bytes with padding bytes zeroed, i.e. a
// byte image that survives a MarshalBytes/UnmarshalBytes round trip.
func randomImage(rng *rand.Rand, typ reflect.Type) []byte {
	b := make([]byte, typ.Size())
	rng.Read(b)
	for _, r := range blankRanges(typ) {
		clear(b[r[0]:r[1]])
	}
	return b
}

func TestTypeLayouts(t *testing.T) {
	seenC := map[string]bool{}
	seenGo := map[string]bool{}
	for _, ty := range abiTypes {
		m := ty.new()
		rt := reflect.TypeOf(m).Elem()
		if seenC[ty.cname] || seenGo[rt.Name()] {
			t.Errorf("%s (%s) listed twice", ty.cname, rt.Name())
		}
		seenC[ty.cname], seenGo[rt.Name()] = true, true
		if got := m.SizeBytes(); got != int(ty.goSize) {
			t.Errorf("%s: SizeBytes() = %d, unsafe.Sizeof = %d", rt.Name(), got, ty.goSize)
		}
		if int(ty.goSize) != ty.cSize {
			t.Errorf("%s: Go size %d, C sizeof(%s) = %d", rt.Name(), ty.goSize, ty.cname, ty.cSize)
		}
		if int(ty.goAlign) != ty.cAlign {
			t.Errorf("%s: Go align %d, C alignof(%s) = %d", rt.Name(), ty.goAlign, ty.cname, ty.cAlign)
		}
		if want := len(blankRanges(rt)) == 0; m.Packed() != want {
			t.Errorf("%s: Packed() = %t, want %t", rt.Name(), m.Packed(), want)
		}
		// SizeBytes must handle a nil receiver.
		if got := reflect.Zero(reflect.TypeOf(m)).Interface().(marshal.Marshallable).SizeBytes(); got != ty.cSize {
			t.Errorf("%s: nil SizeBytes() = %d", rt.Name(), got)
		}
		// No implicit padding: the fields must tile the struct exactly.
		var off uintptr
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if f.Offset != off {
				t.Errorf("%s: implicit padding before field %s (offset %d, want %d)", rt.Name(), f.Name, f.Offset, off)
			}
			off = f.Offset + f.Type.Size()
		}
		if off != rt.Size() {
			t.Errorf("%s: %d bytes of implicit trailing padding", rt.Name(), rt.Size()-off)
		}
		if rt.NumField() == 0 || rt.Field(0).Type != reflect.TypeOf(structs.HostLayout{}) {
			t.Errorf("%s: first field is not structs.HostLayout", rt.Name())
		}
	}
}

func TestFieldOffsets(t *testing.T) {
	for _, f := range abiFields {
		if int(f.goOff) != f.cOff || int(f.goSize) != f.cSize {
			t.Errorf("%s.%s: Go offset/size %d/%d, C %d/%d", f.ctype, f.field, f.goOff, f.goSize, f.cOff, f.cSize)
		}
	}
}

// TestKeyLayouts spells out a few layouts that the proxy depends on, as an
// independent check of the generated tables.
func TestKeyLayouts(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"sizeof(drm_version)", unsafe.Sizeof(DRMVersion{}), 64},
		{"offsetof(drm_version, name_len)", unsafe.Offsetof(DRMVersion{}.NameLen), 16},
		{"offsetof(drm_version, desc)", unsafe.Offsetof(DRMVersion{}.Desc), 56},
		{"sizeof(drm_unique)", unsafe.Sizeof(DRMUnique{}), 16},
		{"offsetof(drm_unique, unique)", unsafe.Offsetof(DRMUnique{}.Unique), 8},
		{"sizeof(drm_prime_handle)", unsafe.Sizeof(DRMPrimeHandle{}), 12},
		{"sizeof(drm_syncobj_wait)", unsafe.Sizeof(DRMSyncobjWait{}), 40},
		{"sizeof(kfd_ioctl_create_queue_args)", unsafe.Sizeof(KFDCreateQueueArgs{}), 96},
		{"offsetof(kfd_ioctl_create_queue_args, gpu_id)", unsafe.Offsetof(KFDCreateQueueArgs{}.GPUID), 36},
		{"sizeof(kfd_ioctl_get_process_apertures_args)", unsafe.Sizeof(KFDGetProcessAperturesArgs{}), 400},
		{"sizeof(kfd_event_data)", unsafe.Sizeof(KFDEventData{}), 48},
		{"offsetof(kfd_event_data, event_id)", unsafe.Offsetof(KFDEventData{}.EventID), 40},
		{"sizeof(kfd_ioctl_svm_args)", unsafe.Sizeof(KFDSVMArgs{}), 24},
		{"sizeof(kfd_ioctl_dbg_trap_args)", unsafe.Sizeof(KFDDbgTrapArgs{}), 32},
		{"offsetof(kfd_ioctl_dbg_trap_args, <union>)", unsafe.Offsetof(KFDDbgTrapArgs{}.Data), 8},
		{"sizeof(kfd_ioctl_profiler_args)", unsafe.Sizeof(KFDProfilerArgs{}), 16},
		{"sizeof(union drm_amdgpu_gem_create)", unsafe.Sizeof(UnionDRMAmdgpuGemCreate{}), 32},
		{"sizeof(union drm_amdgpu_ctx)", unsafe.Sizeof(UnionDRMAmdgpuCtx{}), 16},
		{"sizeof(union drm_amdgpu_cs)", unsafe.Sizeof(UnionDRMAmdgpuCs{}), 24},
		{"sizeof(drm_amdgpu_info)", unsafe.Sizeof(DRMAmdgpuInfo{}), 32},
		{"sizeof(drm_amdgpu_info_device)", unsafe.Sizeof(DRMAmdgpuInfoDevice{}), 440},
		{"sizeof(drm_amdgpu_gem_metadata)", unsafe.Sizeof(DRMAmdgpuGemMetadata{}), 288},
		{"sizeof(drm_amdgpu_gem_va)", unsafe.Sizeof(DRMAmdgpuGemVA{}), 64},
		{"sizeof(union drm_amdgpu_userq)", unsafe.Sizeof(UnionDRMAmdgpuUserq{}), 72},
		{"sizeof(drm_amdgpu_userq_signal)", unsafe.Sizeof(DRMAmdgpuUserqSignal{}), 56},
		{"sizeof(drm_amdgpu_userq_wait)", unsafe.Sizeof(DRMAmdgpuUserqWait{}), 72},
		{"sizeof(union drm_amdgpu_ualink_handle)", unsafe.Sizeof(UnionDRMAmdgpuUalinkHandle{}), 24},
		{"sizeof(sync_file_info)", unsafe.Sizeof(SyncFileInfo{}), 56},
		{"sizeof(sync_merge_data)", unsafe.Sizeof(SyncMergeData{}), 48},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
}

func TestConstants(t *testing.T) {
	for _, c := range abiConsts {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	for _, c := range abiPrivateConsts {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	for _, c := range abiSignedConsts {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	for _, c := range abiStrings {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

func TestIoctlNumbers(t *testing.T) {
	sizes := map[string]int{}
	for _, ty := range abiTypes {
		sizes[ty.cname] = ty.new().SizeBytes()
	}
	for name, cname := range abiIoctlTypes {
		var nr uint64
		found := false
		for _, c := range abiConsts {
			if c.name == name {
				nr, found = c.got, true
			}
		}
		if !found {
			t.Errorf("%s: not in abiConsts", name)
			continue
		}
		if got := int(linux.IOC_SIZE(uint32(nr))); got != sizes[cname] {
			t.Errorf("%s: encoded size %d, sizeof(%s) = %d", name, got, cname, sizes[cname])
		}
	}
	for _, tc := range []struct {
		name string
		got  uint32
		want uint32
	}{
		{"AMDKFD_IOC_GET_VERSION", AMDKFD_IOC_GET_VERSION, 0x80084b01},
		{"AMDKFD_IOC_CREATE_QUEUE", AMDKFD_IOC_CREATE_QUEUE, 0xc0604b02},
		{"AMDKFD_IOC_ALLOC_MEMORY_OF_GPU", AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, 0xc0284b16},
		{"AMDKFD_IOC_SVM", AMDKFD_IOC_SVM, 0xc0184b20},
		{"AMDKFD_IOC_DBG_TRAP", AMDKFD_IOC_DBG_TRAP, 0xc0204b26},
		{"AMDKFD_IOC_CREATE_PROCESS", AMDKFD_IOC_CREATE_PROCESS, 0x00004b27},
		{"AMDKFD_IOC_PROFILER", AMDKFD_IOC_PROFILER, 0xc0104b28},
		{"DRM_IOCTL_VERSION", DRM_IOCTL_VERSION, 0xc0406400},
		{"DRM_IOCTL_GET_UNIQUE", DRM_IOCTL_GET_UNIQUE, 0xc0106401},
		{"DRM_IOCTL_SET_MASTER", DRM_IOCTL_SET_MASTER, 0x0000641e},
		{"DRM_IOCTL_PRIME_HANDLE_TO_FD", DRM_IOCTL_PRIME_HANDLE_TO_FD, 0xc00c642d},
		{"DRM_IOCTL_SYNCOBJ_WAIT", DRM_IOCTL_SYNCOBJ_WAIT, 0xc02864c3},
		{"DRM_IOCTL_AMDGPU_GEM_CREATE", DRM_IOCTL_AMDGPU_GEM_CREATE, 0xc0206440},
		{"DRM_IOCTL_AMDGPU_CS", DRM_IOCTL_AMDGPU_CS, 0xc0186444},
		{"DRM_IOCTL_AMDGPU_INFO", DRM_IOCTL_AMDGPU_INFO, 0x40206445},
		{"DRM_IOCTL_AMDGPU_GEM_VA", DRM_IOCTL_AMDGPU_GEM_VA, 0x40406448},
		{"DMA_BUF_IOCTL_SYNC", DMA_BUF_IOCTL_SYNC, 0x40086200},
		{"DMA_BUF_SET_NAME", DMA_BUF_SET_NAME, 0x40086201},
		{"SYNC_IOC_MERGE", SYNC_IOC_MERGE, 0xc0303e03},
		{"SYNC_IOC_FILE_INFO", SYNC_IOC_FILE_INFO, 0xc0383e04},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	// Every AMDKFD command in [AMDKFD_COMMAND_START, AMDKFD_COMMAND_END) is
	// defined, and every driver DRM command lies in the driver range.
	kfd := map[uint32]bool{}
	for _, c := range abiConsts {
		n := uint32(c.got)
		if len(c.name) > 11 && c.name[:11] == "AMDKFD_IOC_" && (n>>8)&0xff == AMDKFD_IOCTL_BASE {
			kfd[linux.IOC_NR(n)] = true
		}
		if len(c.name) > 17 && c.name[:17] == "DRM_IOCTL_AMDGPU_" {
			if nr := linux.IOC_NR(n); nr < DRM_COMMAND_BASE || nr >= DRM_COMMAND_END {
				t.Errorf("%s: nr %#x outside driver range", c.name, nr)
			}
		}
	}
	for nr := uint32(AMDKFD_COMMAND_START); nr < AMDKFD_COMMAND_END; nr++ {
		if !kfd[nr] {
			t.Errorf("no AMDKFD_IOC_* command with nr %#x", nr)
		}
	}
}

func TestHandwrittenConstants(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uint64
		want uint64
	}{
		{"DRMMajor", DRMMajor, 226},
		{"DRMRenderMinorMin", DRMRenderMinorMin, 128},
		{"DRMRenderMinorLegacyMax", DRMRenderMinorLegacyMax, 191},
		{"DRMExtendedMinorMin", DRMExtendedMinorMin, 192},
		{"DRMMinorMax", DRMMinorMax, 1<<20 - 1},
		{"DRM_RDWR", DRM_RDWR, 2},
		{"DRM_CLOEXEC", DRM_CLOEXEC, 0o2000000},
		{"HSA_CAP_MEM_EDCSUPPORTED", HSA_CAP_MEM_EDCSUPPORTED, 1 << 20},
		{"HSA_CAP_SRAM_EDCSUPPORTED", HSA_CAP_SRAM_EDCSUPPORTED, 1 << 26},
		{"HSA_CAP_SVMAPI_SUPPORTED", HSA_CAP_SVMAPI_SUPPORTED, 1 << 27},
		{"HSA_CAP_FLAGS_COHERENTHOSTACCESS", HSA_CAP_FLAGS_COHERENTHOSTACCESS, 1 << 28},
		{"HSA_CAP_PER_QUEUE_RESET_SUPPORTED", HSA_CAP_PER_QUEUE_RESET_SUPPORTED, 1 << 31},
		{"HSA_CAP_ASIC_REVISION_MASK", HSA_CAP_ASIC_REVISION_MASK, 0xf << HSA_CAP_ASIC_REVISION_SHIFT},
		{"HSA_CAP_WATCH_POINTS_TOTALBITS_MASK", HSA_CAP_WATCH_POINTS_TOTALBITS_MASK, 0xf << HSA_CAP_WATCH_POINTS_TOTALBITS_SHIFT},
		{"HSA_CAP_DOORBELL_TYPE_TOTALBITS_MASK", HSA_CAP_DOORBELL_TYPE_TOTALBITS_MASK, 0x3 << HSA_CAP_DOORBELL_TYPE_TOTALBITS_SHIFT},
		{"KFD_MMAP_TYPE_DOORBELL", KFD_MMAP_TYPE_DOORBELL, 0xc000000000000000},
		{"KFD_MMAP_TYPE_EVENTS", KFD_MMAP_TYPE_EVENTS, 0x8000000000000000},
		{"KFD_MMAP_TYPE_RESERVED_MEM", KFD_MMAP_TYPE_RESERVED_MEM, 0x4000000000000000},
		{"KFD_MMAP_TYPE_MMIO", KFD_MMAP_TYPE_MMIO, 0},
		{"KFD_MMAP_GPU_ID_MASK", KFD_MMAP_GPU_ID_MASK, 0x3fffc00000000000},
		{"KFD_MMAP_OFFSET_VALUE_MASK", KFD_MMAP_OFFSET_VALUE_MASK, (1 << KFD_MMAP_GPU_ID_SHIFT) - 1},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if KFDDeviceName != "kfd" {
		t.Errorf("KFDDeviceName = %q", KFDDeviceName)
	}
	// The HSA_CAP_* single-bit flags and multi-bit fields must not overlap,
	// and together with HSA_CAP_RESERVED must cover all 32 bits.
	fields := []uint64{
		HSA_CAP_HOT_PLUGGABLE, HSA_CAP_ATS_PRESENT, HSA_CAP_SHARED_WITH_GRAPHICS,
		HSA_CAP_QUEUE_SIZE_POW2, HSA_CAP_QUEUE_SIZE_32BIT, HSA_CAP_QUEUE_IDLE_EVENT,
		HSA_CAP_VA_LIMIT, HSA_CAP_WATCH_POINTS_SUPPORTED, HSA_CAP_WATCH_POINTS_TOTALBITS_MASK,
		HSA_CAP_DOORBELL_TYPE_TOTALBITS_MASK, HSA_CAP_AQL_QUEUE_DOUBLE_MAP,
		HSA_CAP_RESERVED_WAS_SRAM_EDCSUPPORTED, HSA_CAP_MEM_EDCSUPPORTED,
		HSA_CAP_RASEVENTNOTIFY, HSA_CAP_ASIC_REVISION_MASK, HSA_CAP_SRAM_EDCSUPPORTED,
		HSA_CAP_SVMAPI_SUPPORTED, HSA_CAP_FLAGS_COHERENTHOSTACCESS,
		HSA_CAP_TRAP_DEBUG_FIRMWARE_SUPPORTED, HSA_CAP_TRAP_DEBUG_PRECISE_ALU_OPERATIONS_SUPPORTED,
		HSA_CAP_PER_QUEUE_RESET_SUPPORTED,
	}
	var all uint64
	for _, f := range fields {
		if all&f != 0 {
			t.Errorf("HSA_CAP field %#x overlaps %#x", f, all)
		}
		all |= f
	}
	// HSA_CAP_RESERVED (0x000f8000) covers bits 15-19, where bits 15-18 are the
	// carved-out debug-trap capability bits and bit 19 is RESERVED_WAS_SRAM_EDCSUPPORTED.
	debug := uint64(HSA_CAP_TRAP_DEBUG_SUPPORT | HSA_CAP_TRAP_DEBUG_WAVE_LAUNCH_TRAP_OVERRIDE_SUPPORTED |
		HSA_CAP_TRAP_DEBUG_WAVE_LAUNCH_MODE_SUPPORTED | HSA_CAP_TRAP_DEBUG_PRECISE_MEMORY_OPERATIONS_SUPPORTED)
	if all&debug != 0 || all|debug|HSA_CAP_RESERVED != 0xffffffff {
		t.Errorf("HSA_CAP_* bits = %#x, debug %#x, reserved %#x", all, debug, uint64(HSA_CAP_RESERVED))
	}
}

func TestRenderMinorRange(t *testing.T) {
	for _, tc := range []struct {
		minor int64
		want  bool
	}{
		{-1, false},
		{0, false},   // card0 (primary)
		{127, false}, // legacy control range
		{128, true},
		{191, true},
		{192, true}, // first extended minor
		{1<<20 - 1, true},
		{1 << 20, false},
	} {
		if got := IsDRMRenderMinorInRange(tc.minor); got != tc.want {
			t.Errorf("IsDRMRenderMinorInRange(%d) = %v, want %v", tc.minor, got, tc.want)
		}
	}
}

// TestPointerSemantics pins the P64 (user pointer) versus uint64 (value,
// offset or GPU VA) typing of 64-bit fields whose meaning is not obvious from
// their names. check_abi.py verifies the complete set of P64 fields.
func TestPointerSemantics(t *testing.T) {
	p64 := reflect.TypeOf(P64(0))
	u64 := reflect.TypeOf(uint64(0))
	for _, tc := range []struct {
		typ   any
		field string
		want  reflect.Type
	}{
		// Unconditional user pointers.
		{DRMAmdgpuUserqIn{}, "MQD", p64},
		{KFDEventData{}, "KFDEventDataExt", p64},
		{DRMAmdgpuGemUserptr{}, "Addr", p64},
		{DRMVersion{}, "Name", p64},
		// An mmap offset despite its name.
		{DRMAmdgpuGemMmapOut{}, "AddrPtr", u64},
		// A CPU VA only for USERPTR allocations; otherwise an mmap offset.
		{KFDAllocMemoryOfGPUArgs{}, "MmapOffset", u64},
		// GPU virtual addresses, not process pointers.
		{KFDAllocMemoryOfGPUArgs{}, "VAAddr", u64},
		{DRMAmdgpuUserqIn{}, "QueueVA", u64},
	} {
		rt := reflect.TypeOf(tc.typ)
		f, ok := rt.FieldByName(tc.field)
		if !ok {
			t.Errorf("%s has no field %s", rt.Name(), tc.field)
			continue
		}
		if f.Type != tc.want {
			t.Errorf("%s.%s has type %s, want %s", rt.Name(), tc.field, f.Type, tc.want)
		}
	}
}

func TestMmapOffsetHelpers(t *testing.T) {
	const gpuID = 0xbeef
	off := KFD_MMAP_TYPE_DOORBELL | KFD_MMAP_GPU_ID(gpuID) | 0x1234000
	if got := KFD_MMAP_GET_GPU_ID(off); got != gpuID {
		t.Errorf("KFD_MMAP_GET_GPU_ID = %#x, want %#x", got, gpuID)
	}
	if got := KFD_MMAP_GET_TYPE(off); got != KFD_MMAP_TYPE_DOORBELL {
		t.Errorf("KFD_MMAP_GET_TYPE = %#x", got)
	}
	if got := KFD_MMAP_OFFSET_VALUE_GET(off); got != 0x1234000 {
		t.Errorf("KFD_MMAP_OFFSET_VALUE_GET = %#x", got)
	}
	off2 := KFD_MMAP_OFFSET_VALUE_SET(off, 0x5000)
	if KFD_MMAP_OFFSET_VALUE_GET(off2) != 0x5000 || KFD_MMAP_GET_GPU_ID(off2) != gpuID || KFD_MMAP_GET_TYPE(off2) != KFD_MMAP_TYPE_DOORBELL {
		t.Errorf("KFD_MMAP_OFFSET_VALUE_SET(%#x, 0x5000) = %#x", off, off2)
	}
	// GPU IDs wider than KFD_GPU_ID_HASH_WIDTH bits are truncated.
	if got := KFD_MMAP_GPU_ID(0x1ffff); got != KFD_MMAP_GPU_ID_MASK {
		t.Errorf("KFD_MMAP_GPU_ID(0x1ffff) = %#x", got)
	}
}

func TestMacroHelpers(t *testing.T) {
	if got := KFD_EC_MASK(EC_QUEUE_NEW); got != 1<<30 {
		t.Errorf("KFD_EC_MASK(EC_QUEUE_NEW) = %#x", got)
	}
	if !KFD_DBG_EC_TYPE_IS_QUEUE(EC_QUEUE_WAVE_TRAP) || KFD_DBG_EC_TYPE_IS_DEVICE(EC_QUEUE_WAVE_TRAP) {
		t.Errorf("EC_QUEUE_WAVE_TRAP misclassified")
	}
	if !KFD_DBG_EC_TYPE_IS_DEVICE(EC_DEVICE_NEW) || !KFD_DBG_EC_TYPE_IS_PROCESS(EC_PROCESS_RUNTIME) || !KFD_DBG_EC_TYPE_IS_PACKET(EC_QUEUE_PACKET_RESERVED) {
		t.Errorf("exception code classification broken")
	}
	if KFD_DBG_EC_IS_VALID(EC_NONE) || KFD_DBG_EC_IS_VALID(EC_MAX) {
		t.Errorf("KFD_DBG_EC_IS_VALID accepts EC_NONE/EC_MAX")
	}
	if got := KFD_SMI_EVENT_MASK_FROM_INDEX(KFD_SMI_EVENT_VMFAULT); got != 1 {
		t.Errorf("KFD_SMI_EVENT_MASK_FROM_INDEX(VMFAULT) = %#x", got)
	}
	v := AMDGPU_TILING_SET(AMDGPU_TILING_SWIZZLE_MODE_SHIFT, AMDGPU_TILING_SWIZZLE_MODE_MASK, 27) |
		AMDGPU_TILING_SET(AMDGPU_TILING_SCANOUT_SHIFT, AMDGPU_TILING_SCANOUT_MASK, 1)
	if v != 27|1<<63 || AMDGPU_TILING_GET(v, AMDGPU_TILING_SWIZZLE_MODE_SHIFT, AMDGPU_TILING_SWIZZLE_MODE_MASK) != 27 {
		t.Errorf("AMDGPU_TILING_SET/GET: %#x", v)
	}
}

// TestUnionAccessors checks that every accessor method returns a pointer into
// the receiver's storage whose pointee fits inside the receiver.
func TestUnionAccessors(t *testing.T) {
	n := 0
	for _, ty := range abiTypes {
		m := ty.new()
		v := reflect.ValueOf(m)
		base := v.Pointer()
		size := uintptr(m.SizeBytes())
		data, hasData := v.Elem().Type().FieldByName("Data")
		for i := 0; i < v.NumMethod(); i++ {
			mt := v.Type().Method(i)
			if mt.Type.NumIn() != 1 || mt.Type.NumOut() != 1 || mt.Type.Out(0).Kind() != reflect.Pointer {
				continue
			}
			if !hasData {
				t.Errorf("%s.%s: accessor without Data storage", mt.Type.In(0), mt.Name)
				continue
			}
			p := v.Method(i).Call(nil)[0]
			start := p.Pointer()
			end := start + p.Type().Elem().Size()
			dStart := base + data.Offset
			if start != dStart || end > dStart+data.Type.Size() || end > base+size {
				t.Errorf("%s.%s: [%#x, %#x) outside Data [%#x, %#x)", mt.Type.In(0), mt.Name, start-base, end-base, data.Offset, data.Offset+data.Type.Size())
			}
			if align := uintptr(p.Type().Elem().Align()); data.Type.Align() < int(align) {
				t.Errorf("%s.%s: member alignment %d exceeds storage alignment %d", mt.Type.In(0), mt.Name, align, data.Type.Align())
			}
			// Union storage is opaque, so marshalling cannot zero the
			// padding of a member.
			if et := p.Type().Elem(); et.Kind() == reflect.Struct && len(blankRanges(et)) != 0 {
				t.Errorf("%s.%s: union member type %s has padding", mt.Type.In(0), mt.Name, et.Name())
			}
			n++
		}
	}
	if n == 0 {
		t.Fatalf("no accessors found")
	}

	// Spot-check aliasing against the C layouts.
	var gc UnionDRMAmdgpuGemCreate
	gc.In().BOSize = 0x1122334455667788
	if gc.Out().Handle != 0x55667788 {
		t.Errorf("gem_create: out.handle = %#x", gc.Out().Handle)
	}
	var ev KFDEventData
	ev.HWExceptionData().GPUID = 7
	if b := ev.Data[1] >> 32; b != 7 { // offset 12
		t.Errorf("kfd_event_data: hw_exception_data.gpu_id at wrong offset (%#x)", ev.Data[1])
	}
	var info DRMAmdgpuInfo
	info.QueryHWIP().IPInstance = 3
	raw := make([]byte, info.SizeBytes())
	info.MarshalBytes(raw)
	if raw[20] != 3 { // offsetof(query_hw_ip.ip_instance) == 16 + 4
		t.Errorf("drm_amdgpu_info: query_hw_ip.ip_instance not at offset 20: %v", raw)
	}
	var dbg KFDDbgTrapArgs
	dbg.Enable().DbgFD = 0x42
	raw = make([]byte, dbg.SizeBytes())
	dbg.MarshalBytes(raw)
	if raw[28] != 0x42 { // 8 + offsetof(enable.dbg_fd) == 8 + 20
		t.Errorf("kfd_ioctl_dbg_trap_args: enable.dbg_fd not at offset 28: %v", raw)
	}
	var uh UnionDRMAmdgpuUalinkHandle
	uh.In().ImportUALinkHandle()[1] = 9
	if uh.Out().ExportUALinkHandle()[1] != 0 || uh.Data[2] != 9 { // in.u at offset 8
		t.Errorf("ualink_handle: in.import_ualink_handle[1] at wrong offset: %v", uh.Data)
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, ty := range abiTypes {
		m := ty.new()
		rt := reflect.TypeOf(m).Elem()
		for iter := 0; iter < 4; iter++ {
			in := randomImage(rng, rt)
			// Trailing bytes must be left untouched / returned.
			tail := []byte{0xde, 0xad}
			src := append(append([]byte{}, in...), tail...)

			a := ty.new()
			if rest := a.UnmarshalBytes(src); !bytes.Equal(rest, tail) {
				t.Fatalf("%s: UnmarshalBytes returned %d trailing bytes", rt.Name(), len(rest))
			}
			out := make([]byte, len(in)+len(tail))
			if rest := a.MarshalUnsafe(out); len(rest) != len(tail) {
				t.Fatalf("%s: MarshalUnsafe returned %d trailing bytes", rt.Name(), len(rest))
			}
			if !bytes.Equal(out[:len(in)], in) {
				t.Errorf("%s: UnmarshalBytes+MarshalUnsafe mismatch:\n got %x\nwant %x", rt.Name(), out[:len(in)], in)
			}

			b := ty.new()
			if rest := b.UnmarshalUnsafe(src); !bytes.Equal(rest, tail) {
				t.Fatalf("%s: UnmarshalUnsafe returned %d trailing bytes", rt.Name(), len(rest))
			}
			out = make([]byte, len(in)+len(tail))
			if rest := b.MarshalBytes(out); len(rest) != len(tail) {
				t.Fatalf("%s: MarshalBytes returned %d trailing bytes", rt.Name(), len(rest))
			}
			if !bytes.Equal(out[:len(in)], in) {
				t.Errorf("%s: UnmarshalUnsafe+MarshalBytes mismatch:\n got %x\nwant %x", rt.Name(), out[:len(in)], in)
			}
			if !reflect.DeepEqual(a, b) {
				t.Errorf("%s: UnmarshalBytes and UnmarshalUnsafe disagree", rt.Name())
			}
		}
	}
}

// fakeMemory is a marshal.CopyContext backed by a byte slice; addresses are
// offsets into it.
type fakeMemory struct {
	b       []byte
	scratch []byte
}

var errFault = errors.New("fault")

// CopyScratchBuffer implements marshal.CopyContext.CopyScratchBuffer. Like
// kernel.Task, it reuses one buffer, so the result holds stale bytes and may
// have spare capacity.
func (f *fakeMemory) CopyScratchBuffer(size int) []byte {
	if cap(f.scratch) < size {
		f.scratch = bytes.Repeat([]byte{0xcc}, size+32)
	}
	return f.scratch[:size]
}

func (f *fakeMemory) CopyOutBytes(addr hostarch.Addr, b []byte) (int, error) {
	if int(addr)+len(b) > len(f.b) {
		return 0, errFault
	}
	return copy(f.b[addr:], b), nil
}

func (f *fakeMemory) CopyInBytes(addr hostarch.Addr, b []byte) (int, error) {
	if int(addr)+len(b) > len(f.b) {
		return 0, errFault
	}
	return copy(b, f.b[addr:]), nil
}

func TestCopyInOut(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for _, ty := range abiTypes {
		src := ty.new()
		rt := reflect.TypeOf(src).Elem()
		img := randomImage(rng, rt)
		src.UnmarshalBytes(img)
		size := src.SizeBytes()
		mem := &fakeMemory{b: make([]byte, size+16)}

		if n, err := src.CopyOut(mem, 8); err != nil || n != size {
			t.Fatalf("%s: CopyOut = %d, %v", rt.Name(), n, err)
		}
		if !bytes.Equal(mem.b[8:8+size], img) {
			t.Errorf("%s: CopyOut wrote %x, want %x", rt.Name(), mem.b[8:8+size], img)
		}
		dst := ty.new()
		if n, err := dst.CopyIn(mem, 8); err != nil || n != size {
			t.Fatalf("%s: CopyIn = %d, %v", rt.Name(), n, err)
		}
		if !reflect.DeepEqual(src, dst) {
			t.Errorf("%s: CopyIn/CopyOut round trip mismatch", rt.Name())
		}

		// Partial copies.
		limit := size / 2
		clear(mem.b)
		if n, err := src.CopyOutN(mem, 0, limit); err != nil || n != limit {
			t.Errorf("%s: CopyOutN(%d) = %d, %v", rt.Name(), limit, n, err)
		}
		if !bytes.Equal(mem.b[:limit], img[:limit]) || !bytes.Equal(mem.b[limit:size], make([]byte, size-limit)) {
			t.Errorf("%s: CopyOutN wrote outside limit", rt.Name())
		}
		part := ty.new()
		if n, err := part.CopyInN(mem, 0, limit); err != nil || n != limit {
			t.Errorf("%s: CopyInN(%d) = %d, %v", rt.Name(), limit, n, err)
		}
		pb := make([]byte, size)
		part.MarshalUnsafe(pb)
		if !bytes.Equal(pb[:limit], img[:limit]) || !bytes.Equal(pb[limit:], make([]byte, size-limit)) {
			t.Errorf("%s: CopyInN read outside limit", rt.Name())
		}

		// Faults are propagated.
		if _, err := src.CopyOut(mem, hostarch.Addr(len(mem.b))); err == nil {
			t.Errorf("%s: CopyOut past end succeeded", rt.Name())
		}

		var buf bytes.Buffer
		if n, err := src.WriteTo(&buf); err != nil || n != int64(size) || !bytes.Equal(buf.Bytes(), img) {
			t.Errorf("%s: WriteTo = %d, %v, %x", rt.Name(), n, err, buf.Bytes())
		}
	}
}

func testSlice[T any, PT interface {
	*T
	marshal.Marshallable
}](
	t *testing.T,
	copyOut func(marshal.CopyContext, hostarch.Addr, []T) (int, error),
	copyIn func(marshal.CopyContext, hostarch.Addr, []T) (int, error),
	marshalUnsafe func([]T, []byte) []byte,
	unmarshalUnsafe func([]T, []byte) []byte,
	read func(io.Reader, []T) (int, error),
	write func(io.Writer, []T) (int, error),
) {
	t.Helper()
	const count = 3
	rng := rand.New(rand.NewSource(3))
	size := PT(nil).SizeBytes()
	rt := reflect.TypeOf((*T)(nil)).Elem()
	var img []byte
	for i := 0; i < count; i++ {
		img = append(img, randomImage(rng, rt)...)
	}
	src := make([]T, count)
	if rest := unmarshalUnsafe(src, append(append([]byte{}, img...), 1)); len(rest) != 1 {
		t.Fatalf("%s: UnmarshalUnsafe slice returned %d bytes", rt.Name(), len(rest))
	}
	for i := range src {
		b := make([]byte, size)
		PT(&src[i]).MarshalBytes(b)
		if !bytes.Equal(b, img[i*size:(i+1)*size]) {
			t.Errorf("%s: element %d mismatch", rt.Name(), i)
		}
	}
	out := make([]byte, count*size+1)
	if rest := marshalUnsafe(src, out); len(rest) != 1 || !bytes.Equal(out[:count*size], img) {
		t.Errorf("%s: MarshalUnsafe slice mismatch", rt.Name())
	}
	mem := &fakeMemory{b: make([]byte, count*size+8)}
	if n, err := copyOut(mem, 8, src); err != nil || n != count*size || !bytes.Equal(mem.b[8:], img) {
		t.Errorf("%s: CopySliceOut = %d, %v", rt.Name(), n, err)
	}
	dst := make([]T, count)
	if n, err := copyIn(mem, 8, dst); err != nil || n != count*size || !reflect.DeepEqual(src, dst) {
		t.Errorf("%s: CopySliceIn = %d, %v", rt.Name(), n, err)
	}
	if n, err := copyIn(mem, 8, nil); n != 0 || err != nil {
		t.Errorf("%s: CopySliceIn(nil) = %d, %v", rt.Name(), n, err)
	}
	var buf bytes.Buffer
	if n, err := write(&buf, src); err != nil || n != count*size || !bytes.Equal(buf.Bytes(), img) {
		t.Errorf("%s: WriteSlice = %d, %v", rt.Name(), n, err)
	}

	// Short buffers (with spare capacity) panic before any access.
	backing := bytes.Repeat([]byte{0xa5}, count*size+64)
	short := backing[:count*size-1]
	mustPanic(t, rt.Name()+": MarshalUnsafe slice into short buffer", func() { marshalUnsafe(src, short) })
	if !bytes.Equal(backing, bytes.Repeat([]byte{0xa5}, len(backing))) {
		t.Errorf("%s: MarshalUnsafe slice wrote to a short buffer before panicking", rt.Name())
	}
	dst = make([]T, count)
	mustPanic(t, rt.Name()+": UnmarshalUnsafe slice from short buffer", func() { unmarshalUnsafe(dst, short) })
	if !reflect.DeepEqual(dst, make([]T, count)) {
		t.Errorf("%s: UnmarshalUnsafe slice read a short buffer before panicking", rt.Name())
	}
	dst = make([]T, count)
	if n, err := read(bytes.NewReader(img), dst); err != nil || n != count*size || !reflect.DeepEqual(src, dst) {
		t.Errorf("%s: ReadSlice = %d, %v", rt.Name(), n, err)
	}
}

func TestSliceHelpers(t *testing.T) {
	for _, st := range abiSliceTests {
		t.Run(st.name, st.fn)
	}
	// The raw slice helpers copy elements verbatim, so slice element types
	// must not have padding.
	for _, st := range abiSliceTests {
		for _, ty := range abiTypes {
			if rt := reflect.TypeOf(ty.new()).Elem(); rt.Name() == st.name && len(blankRanges(rt)) != 0 {
				t.Errorf("slice element type %s has padding", rt.Name())
			}
		}
	}
}

// rawBytes returns the in-memory bytes of m.
func rawBytes(m marshal.Marshallable) []byte {
	return unsafe.Slice((*byte)(reflect.ValueOf(m).UnsafePointer()), m.SizeBytes())
}

// mustPanic fails the test unless fn panics.
func mustPanic(t *testing.T, what string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s: did not panic", what)
		}
	}()
	fn()
}

// TestPaddingZeroed checks that padding bytes never leak: every output path
// writes zero padding over prefilled destinations even if the receiver's
// padding is dirty (and leaves the receiver unchanged), and every input path
// discards dirty input padding.
func TestPaddingZeroed(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	padded := map[string]bool{}
	for _, ty := range abiTypes {
		m := ty.new()
		rt := reflect.TypeOf(m).Elem()
		size := m.SizeBytes()
		pad := blankRanges(rt)
		if len(pad) != 0 {
			padded[rt.Name()] = true
		}
		dirty := make([]byte, size)
		rng.Read(dirty)
		for _, r := range pad {
			for i := r[0]; i < r[1]; i++ {
				dirty[i] = 0xff
			}
		}
		clean := append([]byte(nil), dirty...)
		for _, r := range pad {
			clear(clean[r[0]:r[1]])
		}
		// dirtyObject returns a new object whose in-memory image is dirty,
		// as left by any raw write.
		dirtyObject := func() marshal.Marshallable {
			o := ty.new()
			copy(rawBytes(o), dirty)
			return o
		}
		check := func(what string, got, want []byte) {
			t.Helper()
			if !bytes.Equal(got, want) {
				t.Errorf("%s: %s:\n got %x\nwant %x", rt.Name(), what, got, want)
			}
		}

		// Input paths.
		for _, in := range []struct {
			name string
			fn   func(o marshal.Marshallable)
		}{
			{"UnmarshalBytes", func(o marshal.Marshallable) { o.UnmarshalBytes(dirty) }},
			{"UnmarshalUnsafe", func(o marshal.Marshallable) { o.UnmarshalUnsafe(dirty) }},
			{"CopyIn", func(o marshal.Marshallable) {
				if _, err := o.CopyIn(&fakeMemory{b: append([]byte(nil), dirty...)}, 0); err != nil {
					t.Fatalf("%s: CopyIn: %v", rt.Name(), err)
				}
			}},
			{"CopyInN", func(o marshal.Marshallable) {
				if _, err := o.CopyInN(&fakeMemory{b: append([]byte(nil), dirty...)}, 0, size); err != nil {
					t.Fatalf("%s: CopyInN: %v", rt.Name(), err)
				}
			}},
		} {
			o := dirtyObject() // Stale receiver padding must be cleared too.
			in.fn(o)
			check(in.name+" kept input padding", rawBytes(o), clean)
		}

		// Output paths, from a receiver with dirty padding.
		src := dirtyObject()
		const fill = 0xee
		out := bytes.Repeat([]byte{fill}, size+2)
		src.MarshalBytes(out)
		check("MarshalBytes over a prefilled buffer", out[:size], clean)
		check("MarshalBytes wrote past SizeBytes", out[size:], []byte{fill, fill})
		out = bytes.Repeat([]byte{fill}, size+2)
		src.MarshalUnsafe(out)
		check("MarshalUnsafe over a prefilled buffer", out[:size], clean)
		check("MarshalUnsafe wrote past SizeBytes", out[size:], []byte{fill, fill})
		mem := &fakeMemory{b: bytes.Repeat([]byte{fill}, size+16)}
		if _, err := src.CopyOut(mem, 8); err != nil {
			t.Fatalf("%s: CopyOut: %v", rt.Name(), err)
		}
		check("CopyOut over prefilled memory", mem.b[8:8+size], clean)
		mem = &fakeMemory{b: bytes.Repeat([]byte{fill}, size)}
		if n, err := src.CopyOutN(mem, 0, size-1); err != nil || n != size-1 {
			t.Fatalf("%s: CopyOutN = %d, %v", rt.Name(), n, err)
		}
		check("CopyOutN over prefilled memory", mem.b[:size-1], clean[:size-1])
		check("CopyOutN wrote past limit", mem.b[size-1:], []byte{fill})
		mustPanic(t, rt.Name()+": CopyOutN past SizeBytes", func() { src.CopyOutN(&fakeMemory{b: make([]byte, 2*size)}, 0, size+1) })
		var wb bytes.Buffer
		if _, err := src.(io.WriterTo).WriteTo(&wb); err != nil {
			t.Fatalf("%s: WriteTo: %v", rt.Name(), err)
		}
		check("WriteTo", wb.Bytes(), clean)
		check("output paths modified the receiver", rawBytes(src), dirty)
	}
	for _, name := range []string{"DRMVersion", "DRMAmdgpuInfoHWIP", "KFDCriuArgs", "DRMAmdgpuGemMetadataData", "DRMAmdgpuGemMetadata"} {
		if !padded[name] {
			t.Errorf("%s is not covered as a padded type", name)
		}
	}
}

// TestShortBuffers checks that every buffer-based method panics on a buffer
// shorter than SizeBytes (even with spare capacity) before reading or writing
// any of it.
func TestShortBuffers(t *testing.T) {
	for _, ty := range abiTypes {
		m := ty.new()
		name := reflect.TypeOf(m).Elem().Name()
		size := m.SizeBytes()
		for _, n := range []int{0, size - 1} {
			backing := bytes.Repeat([]byte{0xa5}, size+64)
			short := backing[:n]
			unchanged := func(what string) {
				t.Helper()
				if !bytes.Equal(backing, bytes.Repeat([]byte{0xa5}, len(backing))) {
					t.Errorf("%s: %s wrote to a %d-byte buffer before panicking", name, what, n)
				}
			}
			src := ty.new()
			mustPanic(t, fmt.Sprintf("%s: MarshalBytes(%d bytes)", name, n), func() { src.MarshalBytes(short) })
			unchanged("MarshalBytes")
			mustPanic(t, fmt.Sprintf("%s: MarshalUnsafe(%d bytes)", name, n), func() { src.MarshalUnsafe(short) })
			unchanged("MarshalUnsafe")
			for _, un := range []struct {
				name string
				fn   func(marshal.Marshallable, []byte) []byte
			}{
				{"UnmarshalBytes", marshal.Marshallable.UnmarshalBytes},
				{"UnmarshalUnsafe", marshal.Marshallable.UnmarshalUnsafe},
			} {
				dst := ty.new()
				mustPanic(t, fmt.Sprintf("%s: %s(%d bytes)", name, un.name, n), func() { un.fn(dst, short) })
				if !bytes.Equal(rawBytes(dst), make([]byte, size)) {
					t.Errorf("%s: %s read a %d-byte buffer before panicking", name, un.name, n)
				}
			}
		}
	}
}

type dumpField struct {
	Name   string  `json:"name"`
	Offset uintptr `json:"offset"`
	Size   uintptr `json:"size"`
	// Type is the Go type, e.g. "uint32", "[4]amdgpu.P64".
	Type string `json:"type"`
}

// dumpAccessor is a union member accessor method.
type dumpAccessor struct {
	Name string `json:"name"`
	// Offset is the offset of the returned pointer from the receiver.
	Offset uintptr `json:"offset"`
	Size   uintptr `json:"size"`
	Align  int     `json:"align"`
	Type   string  `json:"type"`
}

type dumpType struct {
	Go        string         `json:"go"`
	Size      uintptr        `json:"size"`
	Align     int            `json:"align"`
	Fields    []dumpField    `json:"fields"`
	Accessors []dumpAccessor `json:"accessors"`
}

// macroSample is the result of a Go macro helper on sample arguments.
type macroSample struct {
	Args  []uint64 `json:"args"`
	Value uint64   `json:"value"`
}

// TestDumpABI writes the Go view of the ABI (reflect-derived layouts and
// constant values) to $AMDGPU_ABI_DUMP for /tmp/amdproxy-logs/check_abi.py,
// which compares it against the C headers. It is skipped otherwise.
func TestDumpABI(t *testing.T) {
	path := os.Getenv("AMDGPU_ABI_DUMP")
	if path == "" {
		t.Skip("AMDGPU_ABI_DUMP not set")
	}
	types := map[string]dumpType{}
	for _, ty := range abiTypes {
		rt := reflect.TypeOf(ty.new()).Elem()
		dt := dumpType{Go: rt.Name(), Size: rt.Size(), Align: rt.Align()}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			dt.Fields = append(dt.Fields, dumpField{f.Name, f.Offset, f.Type.Size(), f.Type.String()})
		}
		v := reflect.ValueOf(ty.new())
		base := uintptr(v.UnsafePointer())
		for i := 0; i < v.NumMethod(); i++ {
			mt := v.Type().Method(i)
			if mt.Type.NumIn() != 1 || mt.Type.NumOut() != 1 || mt.Type.Out(0).Kind() != reflect.Pointer {
				continue
			}
			p := v.Method(i).Call(nil)[0]
			et := p.Type().Elem()
			dt.Accessors = append(dt.Accessors, dumpAccessor{mt.Name, uintptr(p.UnsafePointer()) - base, et.Size(), et.Align(), et.String()})
		}
		types[ty.cname] = dt
	}
	privConsts := map[string]json.Number{}
	for _, c := range abiPrivateConsts {
		privConsts[c.name] = json.Number(fmt.Sprint(c.got))
	}
	samples := map[string][]macroSample{}
	for _, i := range []uint64{1, 2, 7, 13, 63, 64} {
		samples["KFD_SMI_EVENT_MASK_FROM_INDEX"] = append(samples["KFD_SMI_EVENT_MASK_FROM_INDEX"], macroSample{[]uint64{i}, KFD_SMI_EVENT_MASK_FROM_INDEX(i)})
		samples["KFD_EC_MASK"] = append(samples["KFD_EC_MASK"], macroSample{[]uint64{i}, KFD_EC_MASK(i)})
	}
	for _, id := range []uint32{0, 1, 0xbeef, 0xffff, 0x1ffff, 0xffffffff} {
		samples["KFD_MMAP_GPU_ID"] = append(samples["KFD_MMAP_GPU_ID"], macroSample{[]uint64{uint64(id)}, KFD_MMAP_GPU_ID(id)})
	}
	for _, off := range []uint64{0, 0xffffffffffffffff, KFD_MMAP_TYPE_DOORBELL | KFD_MMAP_GPU_ID(0xbeef) | 0x1234000, KFD_MMAP_GPU_ID_MASK} {
		samples["KFD_MMAP_GET_GPU_ID"] = append(samples["KFD_MMAP_GET_GPU_ID"], macroSample{[]uint64{off}, uint64(KFD_MMAP_GET_GPU_ID(off))})
	}
	fmts := map[string]string{
		"KFD_EVENT_FMT_UPDATE_GPU_RESET":   KFD_EVENT_FMT_UPDATE_GPU_RESET,
		"KFD_EVENT_FMT_THERMAL_THROTTLING": KFD_EVENT_FMT_THERMAL_THROTTLING,
		"KFD_EVENT_FMT_VMFAULT":            KFD_EVENT_FMT_VMFAULT,
		"KFD_EVENT_FMT_PAGEFAULT_START":    KFD_EVENT_FMT_PAGEFAULT_START,
		"KFD_EVENT_FMT_PAGEFAULT_END":      KFD_EVENT_FMT_PAGEFAULT_END,
		"KFD_EVENT_FMT_MIGRATE_START":      KFD_EVENT_FMT_MIGRATE_START,
		"KFD_EVENT_FMT_MIGRATE_END":        KFD_EVENT_FMT_MIGRATE_END,
		"KFD_EVENT_FMT_QUEUE_EVICTION":     KFD_EVENT_FMT_QUEUE_EVICTION,
		"KFD_EVENT_FMT_QUEUE_RESTORE":      KFD_EVENT_FMT_QUEUE_RESTORE,
		"KFD_EVENT_FMT_UNMAP_FROM_GPU":     KFD_EVENT_FMT_UNMAP_FROM_GPU,
		"KFD_EVENT_FMT_PROCESS":            KFD_EVENT_FMT_PROCESS,
	}
	// Go helpers for function-like C macros. Listing a function value here
	// makes its existence a compile-time fact.
	helpers := map[string]any{
		"AMDKFD_IO": AMDKFD_IO, "AMDKFD_IOR": AMDKFD_IOR, "AMDKFD_IOW": AMDKFD_IOW, "AMDKFD_IOWR": AMDKFD_IOWR,
		"DRM_IO": DRM_IO, "DRM_IOR": DRM_IOR, "DRM_IOW": DRM_IOW, "DRM_IOWR": DRM_IOWR,
		"KFD_SMI_EVENT_MASK_FROM_INDEX": KFD_SMI_EVENT_MASK_FROM_INDEX,
		"KFD_EC_MASK":                   KFD_EC_MASK,
		"KFD_DBG_EC_IS_VALID":           KFD_DBG_EC_IS_VALID,
		"KFD_DBG_EC_TYPE_IS_QUEUE":      KFD_DBG_EC_TYPE_IS_QUEUE,
		"KFD_DBG_EC_TYPE_IS_DEVICE":     KFD_DBG_EC_TYPE_IS_DEVICE,
		"KFD_DBG_EC_TYPE_IS_PROCESS":    KFD_DBG_EC_TYPE_IS_PROCESS,
		"KFD_DBG_EC_TYPE_IS_PACKET":     KFD_DBG_EC_TYPE_IS_PACKET,
		"KFD_MMAP_GPU_ID":               KFD_MMAP_GPU_ID,
		"KFD_MMAP_GET_GPU_ID":           KFD_MMAP_GET_GPU_ID,
		"AMDGPU_TILING_SET":             AMDGPU_TILING_SET,
		"AMDGPU_TILING_GET":             AMDGPU_TILING_GET,
	}
	var helperNames []string
	for name := range helpers {
		helperNames = append(helperNames, name)
	}
	consts := map[string]json.Number{}
	for _, c := range abiConsts {
		consts[c.name] = json.Number(fmt.Sprint(c.got))
	}
	for _, c := range abiSignedConsts {
		consts[c.name] = json.Number(fmt.Sprint(c.got))
	}
	strs := map[string]string{}
	for _, c := range abiStrings {
		strs[c.name] = c.got
	}
	out, err := json.MarshalIndent(map[string]any{
		"types":          types,
		"consts":         consts,
		"strings":        strs,
		"ioctl_types":    abiIoctlTypes,
		"private_consts": privConsts,
		"macro_samples":  samples,
		"fmt_strings":    fmts,
		"helpers":        helperNames,
	}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0644); err != nil {
		t.Fatal(err)
	}
}
