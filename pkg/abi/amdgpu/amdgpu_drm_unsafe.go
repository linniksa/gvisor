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

import "unsafe"

// In returns the in member of the union.
func (u *UnionDRMAmdgpuGemCreate) In() *DRMAmdgpuGemCreateIn {
	return (*DRMAmdgpuGemCreateIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuGemCreate) Out() *DRMAmdgpuGemCreateOut {
	return (*DRMAmdgpuGemCreateOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuBoList) In() *DRMAmdgpuBoListIn {
	return (*DRMAmdgpuBoListIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuBoList) Out() *DRMAmdgpuBoListOut {
	return (*DRMAmdgpuBoListOut)(unsafe.Pointer(&u.Data))
}

// Alloc returns the alloc member of the union.
func (u *UnionDRMAmdgpuCtxOut) Alloc() *DRMAmdgpuCtxOutAlloc {
	return (*DRMAmdgpuCtxOutAlloc)(unsafe.Pointer(&u.Data))
}

// State returns the state member of the union.
func (u *UnionDRMAmdgpuCtxOut) State() *DRMAmdgpuCtxOutState {
	return (*DRMAmdgpuCtxOutState)(unsafe.Pointer(&u.Data))
}

// Pstate returns the pstate member of the union.
func (u *UnionDRMAmdgpuCtxOut) Pstate() *DRMAmdgpuCtxOutPstate {
	return (*DRMAmdgpuCtxOutPstate)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuCtx) In() *DRMAmdgpuCtxIn {
	return (*DRMAmdgpuCtxIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuCtx) Out() *UnionDRMAmdgpuCtxOut {
	return (*UnionDRMAmdgpuCtxOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuUserq) In() *DRMAmdgpuUserqIn {
	return (*DRMAmdgpuUserqIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuUserq) Out() *DRMAmdgpuUserqOut {
	return (*DRMAmdgpuUserqOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuVM) In() *DRMAmdgpuVMIn {
	return (*DRMAmdgpuVMIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuVM) Out() *DRMAmdgpuVMOut {
	return (*DRMAmdgpuVMOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuSched) In() *DRMAmdgpuSchedIn {
	return (*DRMAmdgpuSchedIn)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuGemMmap) In() *DRMAmdgpuGemMmapIn {
	return (*DRMAmdgpuGemMmapIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuGemMmap) Out() *DRMAmdgpuGemMmapOut {
	return (*DRMAmdgpuGemMmapOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuGemWaitIdle) In() *DRMAmdgpuGemWaitIdleIn {
	return (*DRMAmdgpuGemWaitIdleIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuGemWaitIdle) Out() *DRMAmdgpuGemWaitIdleOut {
	return (*DRMAmdgpuGemWaitIdleOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuWaitCS) In() *DRMAmdgpuWaitCSIn {
	return (*DRMAmdgpuWaitCSIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuWaitCS) Out() *DRMAmdgpuWaitCSOut {
	return (*DRMAmdgpuWaitCSOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuWaitFences) In() *DRMAmdgpuWaitFencesIn {
	return (*DRMAmdgpuWaitFencesIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuWaitFences) Out() *DRMAmdgpuWaitFencesOut {
	return (*DRMAmdgpuWaitFencesOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuCs) In() *DRMAmdgpuCsIn {
	return (*DRMAmdgpuCsIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuCs) Out() *DRMAmdgpuCsOut {
	return (*DRMAmdgpuCsOut)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuFenceToHandle) In() *DRMAmdgpuFenceToHandleIn {
	return (*DRMAmdgpuFenceToHandleIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuFenceToHandle) Out() *DRMAmdgpuFenceToHandleOut {
	return (*DRMAmdgpuFenceToHandleOut)(unsafe.Pointer(&u.Data))
}

// IBData returns the ib_data member of the union.
func (d *DRMAmdgpuCsChunkData) IBData() *DRMAmdgpuCsChunkIB {
	return (*DRMAmdgpuCsChunkIB)(unsafe.Pointer(&d.Data))
}

// FenceData returns the fence_data member of the union.
func (d *DRMAmdgpuCsChunkData) FenceData() *DRMAmdgpuCsChunkFence {
	return (*DRMAmdgpuCsChunkFence)(unsafe.Pointer(&d.Data))
}

// ModeCRTC returns the mode_crtc member of the union.
func (d *DRMAmdgpuInfo) ModeCRTC() *DRMAmdgpuInfoModeCrtc {
	return (*DRMAmdgpuInfoModeCrtc)(unsafe.Pointer(&d.Data))
}

// QueryHWIP returns the query_hw_ip member of the union.
func (d *DRMAmdgpuInfo) QueryHWIP() *DRMAmdgpuInfoQueryHWIP {
	return (*DRMAmdgpuInfoQueryHWIP)(unsafe.Pointer(&d.Data))
}

// ReadMMRReg returns the read_mmr_reg member of the union.
func (d *DRMAmdgpuInfo) ReadMMRReg() *DRMAmdgpuInfoReadMMRReg {
	return (*DRMAmdgpuInfoReadMMRReg)(unsafe.Pointer(&d.Data))
}

// QueryFW returns the query_fw member of the union.
func (d *DRMAmdgpuInfo) QueryFW() *DRMAmdgpuQueryFW {
	return (*DRMAmdgpuQueryFW)(unsafe.Pointer(&d.Data))
}

// VbiosInfo returns the vbios_info member of the union.
func (d *DRMAmdgpuInfo) VbiosInfo() *DRMAmdgpuInfoVbiosInfo {
	return (*DRMAmdgpuInfoVbiosInfo)(unsafe.Pointer(&d.Data))
}

// SensorInfo returns the sensor_info member of the union.
func (d *DRMAmdgpuInfo) SensorInfo() *DRMAmdgpuInfoSensorInfo {
	return (*DRMAmdgpuInfoSensorInfo)(unsafe.Pointer(&d.Data))
}

// VideoCap returns the video_cap member of the union.
func (d *DRMAmdgpuInfo) VideoCap() *DRMAmdgpuInfoVideoCap {
	return (*DRMAmdgpuInfoVideoCap)(unsafe.Pointer(&d.Data))
}

// GFX returns the gfx member of the union.
func (d *DRMAmdgpuInfoUQMetadata) GFX() *DRMAmdgpuInfoUQMetadataGfx {
	return (*DRMAmdgpuInfoUQMetadataGfx)(unsafe.Pointer(&d.Data))
}

// Compute returns the compute member of the union.
func (d *DRMAmdgpuInfoUQMetadata) Compute() *DRMAmdgpuInfoUQMetadataCompute {
	return (*DRMAmdgpuInfoUQMetadataCompute)(unsafe.Pointer(&d.Data))
}

// SDMA returns the sdma member of the union.
func (d *DRMAmdgpuInfoUQMetadata) SDMA() *DRMAmdgpuInfoUQMetadataSdma {
	return (*DRMAmdgpuInfoUQMetadataSdma)(unsafe.Pointer(&d.Data))
}

// GemHandle returns the gem_handle member of the union.
func (d *DRMAmdgpuUalinkHandleIn) GemHandle() *uint32 {
	return (*uint32)(unsafe.Pointer(&d.Data))
}

// ImportUALinkHandle returns the import_ualink_handle member of the union.
func (d *DRMAmdgpuUalinkHandleIn) ImportUALinkHandle() *[2]uint64 {
	return (*[2]uint64)(unsafe.Pointer(&d.Data))
}

// ExportUALinkHandle returns the export_ualink_handle member of the union.
func (u *UnionDRMAmdgpuUalinkHandleOut) ExportUALinkHandle() *[2]uint64 {
	return (*[2]uint64)(unsafe.Pointer(&u.Data))
}

// ImportDMABufHandle returns the import_dmabuf_handle member of the union.
func (u *UnionDRMAmdgpuUalinkHandleOut) ImportDMABufHandle() *uint32 {
	return (*uint32)(unsafe.Pointer(&u.Data))
}

// In returns the in member of the union.
func (u *UnionDRMAmdgpuUalinkHandle) In() *DRMAmdgpuUalinkHandleIn {
	return (*DRMAmdgpuUalinkHandleIn)(unsafe.Pointer(&u.Data))
}

// Out returns the out member of the union.
func (u *UnionDRMAmdgpuUalinkHandle) Out() *UnionDRMAmdgpuUalinkHandleOut {
	return (*UnionDRMAmdgpuUalinkHandleOut)(unsafe.Pointer(&u.Data))
}
