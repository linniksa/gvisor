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
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
)

// Shorthands for AMD GPU driver capabilities in ioctl filters.
const (
	// anyCap permits read-only queries whenever any driver capability is enabled.
	anyCap = amdconf.ValidCapabilities

	// capsSMI are the capabilities that permit AMDKFD_IOC_SMI_EVENTS.
	capsSMI = amdconf.CapUtility | amdconf.CapProfiling
)

// ioctlFilter permits ioctl request cmd if any of caps is enabled.
type ioctlFilter struct {
	cmd  uint32
	caps amdconf.DriverCaps
}

// kfdIoctlFilters returns the /dev/kfd ioctls that kfdFD may forward to the
// host. Each handler's capability gate is mirrored: handlers that check a
// capability before every host call are only permitted with that
// capability. AMDKFD_IOC_CREATE_PROCESS is issued by kfdDevice.Open, not on
// behalf of a guest ioctl.
func kfdIoctlFilters() []ioctlFilter {
	return []ioctlFilter{
		{amdgpu.AMDKFD_IOC_CREATE_PROCESS, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_GET_VERSION, anyCap},
		{amdgpu.AMDKFD_IOC_SET_MEMORY_POLICY, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_GET_CLOCK_COUNTERS, anyCap},
		{amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES, anyCap},
		{amdgpu.AMDKFD_IOC_GET_PROCESS_APERTURES_NEW, anyCap},
		{amdgpu.AMDKFD_IOC_GET_TILE_CONFIG, anyCap},
		{amdgpu.AMDKFD_IOC_SET_SCRATCH_BACKING_VA, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_SET_TRAP_HANDLER, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_AVAILABLE_MEMORY, anyCap},
		{amdgpu.AMDKFD_IOC_SET_XNACK_MODE, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_RUNTIME_ENABLE, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_ACQUIRE_VM, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_GET_DMABUF_INFO, anyCap},

		// Queues.
		{amdgpu.AMDKFD_IOC_CREATE_QUEUE, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_DESTROY_QUEUE, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_UPDATE_QUEUE, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_ALLOC_QUEUE_GWS, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_SET_CU_MASK, amdconf.CapCompute},

		// Events.
		{amdgpu.AMDKFD_IOC_CREATE_EVENT, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_DESTROY_EVENT, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_SET_EVENT, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_RESET_EVENT, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_WAIT_EVENTS, amdconf.CapCompute},

		// Memory.
		{amdgpu.AMDKFD_IOC_ALLOC_MEMORY_OF_GPU, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_FREE_MEMORY_OF_GPU, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_MAP_MEMORY_TO_GPU, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_UNMAP_MEMORY_FROM_GPU, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_EXPORT_DMABUF, amdconf.CapCompute},
		{amdgpu.AMDKFD_IOC_IMPORT_DMABUF, amdconf.CapCompute},

		// Monitoring and profiling.
		{amdgpu.AMDKFD_IOC_SMI_EVENTS, capsSMI},
		{amdgpu.AMDKFD_IOC_PROFILER, amdconf.CapProfiling},
	}
}

// drmIoctlFilters returns the render node ioctls that drmRenderFD may
// forward to the host. Only the canonical request of each drmIoctls entry
// (drmIoctlSpec.cmd) is permitted, since drmRenderFD zero-extends older
// argument struct versions and always forwards the canonical request.
//
// Handlers that check capsSubmit before every host call are only permitted
// with capsSubmit. Handlers that may reach the host without a capability
// check are limited to read-only queries and are permitted with anyCap. User queue
// ioctls additionally require that user queues are usable on some GPU.
func drmIoctlFilters(allowUserQ bool) []ioctlFilter {
	filters := []ioctlFilter{
		// Core DRM ioctls.
		{amdgpu.DRM_IOCTL_VERSION, anyCap},
		{amdgpu.DRM_IOCTL_GET_UNIQUE, anyCap},
		{amdgpu.DRM_IOCTL_GET_CAP, anyCap},
		{amdgpu.DRM_IOCTL_SET_CLIENT_NAME, capsSubmit},
		{amdgpu.DRM_IOCTL_GEM_CLOSE, capsSubmit},
		{amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, capsSubmit},
		{amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, capsSubmit},
		{amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, capsSubmit},

		// Syncobj ioctls.
		{amdgpu.DRM_IOCTL_SYNCOBJ_CREATE, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_WAIT, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_RESET, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_QUERY, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_TRANSFER, capsSubmit},
		{amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL, capsSubmit},

		// amdgpu ioctls.
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_CTX, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_CS, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_INFO, anyCap},
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_VM, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, capsSubmit},
		{amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, capsSubmit},
	}
	if allowUserQ {
		filters = append(filters,
			ioctlFilter{amdgpu.DRM_IOCTL_AMDGPU_USERQ, capsUserq},
			ioctlFilter{amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, capsUserq},
			ioctlFilter{amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, capsUserq},
		)
	}
	return filters
}

// fenceIoctlFilters returns the dma-buf and sync_file ioctls that dmabufFD
// and syncFileFD may forward to the host. These FDs can only be obtained
// through ioctls that require capsSubmit.
func fenceIoctlFilters() []ioctlFilter {
	return []ioctlFilter{
		{amdgpu.DMA_BUF_IOCTL_SYNC, capsSubmit},
		{amdgpu.SYNC_IOC_MERGE, capsSubmit},
		{amdgpu.SYNC_IOC_FILE_INFO, capsSubmit},
	}
}

// Filters returns seccomp-bpf filters for this package when using the given
// set of capabilities. allowUserQ is true if DRM user queues are usable on
// any GPU exposed to the sandbox (amdconf.GPUInfo.HasUserQ).
//
// If enabledCaps is empty, no syscalls are permitted at all; amdproxy refuses
// to register devices with an empty capability set, so this case only arises
// if amdproxy is not usable anyway.
//
// mremap(2) is only permitted if a capability in capsSubmit is enabled: it is
// used solely to mirror guest memory backing userptr buffer objects, which
// can only be created with AMDKFD_IOC_ALLOC_MEMORY_OF_GPU (CapCompute) or
// DRM_IOCTL_AMDGPU_GEM_USERPTR (capsSubmit).
//
// On platforms whose base filter already allows every host ioctl(2) (such as
// slimvm), the ioctl rules returned here cannot narrow it, so ioctl
// enforcement relies solely on amdproxy's in-sentry dispatcher, which checks
// every command, capability and argument before forwarding. Platforms with
// a restrictive ioctl filter (such as systrap and kvm) enforce both the
// in-sentry checks and these BPF rules.
func Filters(enabledCaps amdconf.DriverCaps, allowUserQ bool) seccomp.SyscallRules {
	if enabledCaps == 0 {
		return seccomp.MakeSyscallRules(nil)
	}
	var ioctlRules []seccomp.SyscallRule
	var filters []ioctlFilter
	filters = append(filters, kfdIoctlFilters()...)
	filters = append(filters, drmIoctlFilters(allowUserQ)...)
	filters = append(filters, fenceIoctlFilters()...)
	for _, f := range filters {
		if f.caps&enabledCaps != 0 {
			ioctlRules = append(ioctlRules, seccomp.PerArg{
				seccomp.NonNegativeFD{},
				seccomp.EqualTo(uintptr(f.cmd)),
			})
		}
	}
	rules := make(map[uintptr]seccomp.SyscallRule)
	if enabledCaps&capsSubmit != 0 {
		// Used by userptrMirror (mirror_unsafe.go:hostRemapFixed) to alias
		// guest memory backing AMDKFD_IOC_ALLOC_MEMORY_OF_GPU USERPTR and
		// DRM_IOCTL_AMDGPU_GEM_USERPTR buffer objects.
		rules[unix.SYS_MREMAP] = seccomp.PerArg{
			seccomp.AnyValue{},
			seccomp.EqualTo(0), /* old_size */
			seccomp.AnyValue{},
			seccomp.EqualTo(linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED),
			seccomp.AnyValue{},
			seccomp.EqualTo(0),
		}
	}
	if len(ioctlRules) > 0 {
		rules[unix.SYS_IOCTL] = seccomp.Or(ioctlRules)
	}
	return seccomp.MakeSyscallRules(rules)
}
