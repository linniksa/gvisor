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

// MemoryExceptionData returns the memory_exception_data member of the union.
func (k *KFDEventData) MemoryExceptionData() *KFDHsaMemoryExceptionData {
	return (*KFDHsaMemoryExceptionData)(unsafe.Pointer(&k.Data))
}

// HWExceptionData returns the hw_exception_data member of the union.
func (k *KFDEventData) HWExceptionData() *KFDHsaHwExceptionData {
	return (*KFDHsaHwExceptionData)(unsafe.Pointer(&k.Data))
}

// SignalEventData returns the signal_event_data member of the union.
func (k *KFDEventData) SignalEventData() *KFDHsaSignalEventData {
	return (*KFDHsaSignalEventData)(unsafe.Pointer(&k.Data))
}

// Enable returns the enable member of the union.
func (k *KFDDbgTrapArgs) Enable() *KFDDbgTrapEnableArgs {
	return (*KFDDbgTrapEnableArgs)(unsafe.Pointer(&k.Data))
}

// SendRuntimeEvent returns the send_runtime_event member of the union.
func (k *KFDDbgTrapArgs) SendRuntimeEvent() *KFDDbgTrapSendRuntimeEventArgs {
	return (*KFDDbgTrapSendRuntimeEventArgs)(unsafe.Pointer(&k.Data))
}

// SetExceptionsEnabled returns the set_exceptions_enabled member of the union.
func (k *KFDDbgTrapArgs) SetExceptionsEnabled() *KFDDbgTrapSetExceptionsEnabledArgs {
	return (*KFDDbgTrapSetExceptionsEnabledArgs)(unsafe.Pointer(&k.Data))
}

// LaunchOverride returns the launch_override member of the union.
func (k *KFDDbgTrapArgs) LaunchOverride() *KFDDbgTrapSetWaveLaunchOverrideArgs {
	return (*KFDDbgTrapSetWaveLaunchOverrideArgs)(unsafe.Pointer(&k.Data))
}

// LaunchMode returns the launch_mode member of the union.
func (k *KFDDbgTrapArgs) LaunchMode() *KFDDbgTrapSetWaveLaunchModeArgs {
	return (*KFDDbgTrapSetWaveLaunchModeArgs)(unsafe.Pointer(&k.Data))
}

// SuspendQueues returns the suspend_queues member of the union.
func (k *KFDDbgTrapArgs) SuspendQueues() *KFDDbgTrapSuspendQueuesArgs {
	return (*KFDDbgTrapSuspendQueuesArgs)(unsafe.Pointer(&k.Data))
}

// ResumeQueues returns the resume_queues member of the union.
func (k *KFDDbgTrapArgs) ResumeQueues() *KFDDbgTrapResumeQueuesArgs {
	return (*KFDDbgTrapResumeQueuesArgs)(unsafe.Pointer(&k.Data))
}

// SetNodeAddressWatch returns the set_node_address_watch member of the union.
func (k *KFDDbgTrapArgs) SetNodeAddressWatch() *KFDDbgTrapSetNodeAddressWatchArgs {
	return (*KFDDbgTrapSetNodeAddressWatchArgs)(unsafe.Pointer(&k.Data))
}

// ClearNodeAddressWatch returns the clear_node_address_watch member of the union.
func (k *KFDDbgTrapArgs) ClearNodeAddressWatch() *KFDDbgTrapClearNodeAddressWatchArgs {
	return (*KFDDbgTrapClearNodeAddressWatchArgs)(unsafe.Pointer(&k.Data))
}

// SetFlags returns the set_flags member of the union.
func (k *KFDDbgTrapArgs) SetFlags() *KFDDbgTrapSetFlagsArgs {
	return (*KFDDbgTrapSetFlagsArgs)(unsafe.Pointer(&k.Data))
}

// QueryDebugEvent returns the query_debug_event member of the union.
func (k *KFDDbgTrapArgs) QueryDebugEvent() *KFDDbgTrapQueryDebugEventArgs {
	return (*KFDDbgTrapQueryDebugEventArgs)(unsafe.Pointer(&k.Data))
}

// QueryExceptionInfo returns the query_exception_info member of the union.
func (k *KFDDbgTrapArgs) QueryExceptionInfo() *KFDDbgTrapQueryExceptionInfoArgs {
	return (*KFDDbgTrapQueryExceptionInfoArgs)(unsafe.Pointer(&k.Data))
}

// QueueSnapshot returns the queue_snapshot member of the union.
func (k *KFDDbgTrapArgs) QueueSnapshot() *KFDDbgTrapQueueSnapshotArgs {
	return (*KFDDbgTrapQueueSnapshotArgs)(unsafe.Pointer(&k.Data))
}

// DeviceSnapshot returns the device_snapshot member of the union.
func (k *KFDDbgTrapArgs) DeviceSnapshot() *KFDDbgTrapDeviceSnapshotArgs {
	return (*KFDDbgTrapDeviceSnapshotArgs)(unsafe.Pointer(&k.Data))
}

// Pmc returns the pmc member of the union.
func (k *KFDProfilerArgs) Pmc() *KFDPmcSettings {
	return (*KFDPmcSettings)(unsafe.Pointer(&k.Data))
}

// Ptl returns the ptl member of the union.
func (k *KFDProfilerArgs) Ptl() *KFDPtlControl {
	return (*KFDPtlControl)(unsafe.Pointer(&k.Data))
}

// Version returns the version member of the union.
func (k *KFDProfilerArgs) Version() *uint32 {
	return (*uint32)(unsafe.Pointer(&k.Data))
}
