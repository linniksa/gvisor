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

// Package amdproxy implements a passthrough proxy for AMD GPU devices
// (/dev/kfd and /dev/dri/renderD*), enabling ROCm and Mesa inside gVisor
// sandboxes on Strix Halo (gfx1151) and newer GPUs.
//
// # Design
//
// Every guest ioctl is decoded against an explicit allowlist. Arguments that
// carry guest pointers are copied into sentry staging buffers, the pointers
// are rewritten to point at the staging buffers for the host call, and the
// original guest pointers are restored before the arguments are copied back
// to the guest, so that sentry addresses never leak to the guest. Arguments
// that name host resources (GPU IDs, queue, event and buffer handles, file
// descriptors) are checked against the set of GPUs exposed to the sandbox and
// against per-FD ownership tables, so that a guest can only name resources
// that it created through the same proxied file descriptor.
//
// # KFD process contexts
//
// The host KFD associates a kfd_process with the opening process' mm_struct.
// Since every guest process shares the sentry's mm, at most one guest /dev/kfd
// FD can use the sentry's "primary" kfd_process at a time. Further FDs are
// isolated in secondary kfd_process contexts via AMDKFD_IOC_CREATE_PROCESS
// (KFD ABI 1.19+), which the host kernel restricts (e.g. no USERPTR or SVM).
//
// The host's primary kfd_process outlives the /dev/kfd file that created it:
// it is torn down when the sentry's mm is released, not when the file is
// closed. amdproxy therefore explicitly destroys every queue, buffer and event
// that a guest FD created when the FD is released. Some host state can not be
// undone this way (e.g. the DRM file bound by AMDKFD_IOC_ACQUIRE_VM and the
// signal event page), so a later guest FD that reacquires the primary context
// may observe EBUSY/EINVAL from the host for those operations.
//
// amdproxy FDs are not checkpoint/restored.
package amdproxy

import (
	"fmt"
	"sort"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/waiter"
)

// Options holds arguments to Register.
type Options struct {
	// HostSettings describes the host AMD GPU driver stack and the GPUs
	// exposed to the sandbox. It is required.
	HostSettings *amdconf.HostSettings

	// DriverCaps is the set of driver capabilities that may be exposed to
	// applications: the ceiling of every ContainerPolicy. It must not be
	// empty.
	DriverCaps amdconf.DriverCaps

	// If UseDevGofer is true, open device files via the device gofer.
	UseDevGofer bool

	// HostOps implements host kernel interactions. If nil, the real host
	// kernel is used. Tests substitute a mock.
	HostOps HostOps
}

// HostOps abstracts every interaction between amdproxy and the host kernel
// that does not go through fsutil.MmapPreciseFile (which maps host FDs into
// the sentry directly). It exists so that tests can substitute a stateful
// mock driver without touching /dev.
type HostOps interface {
	// Open opens the host device file /dev/<relpath>, returning the host FD
	// and the name of the container on whose behalf the device gofer opened
	// it (if any).
	Open(ctx context.Context, relpath string, useDevGofer bool, flags uint32) (hostFD int32, containerName string, err error)

	// Close closes a host FD.
	Close(fd int32) error

	// Ioctl invokes ioctl(2) on a host FD. arg is a sentry address (or
	// scalar) that remains valid for the duration of the call.
	Ioctl(fd int32, cmd uint32, arg uintptr) (uintptr, unix.Errno)

	// Read invokes read(2) on a host FD.
	Read(fd int32, buf []byte) (int, unix.Errno)

	// Write invokes write(2) on a host FD.
	Write(fd int32, buf []byte) (int, unix.Errno)

	// NotifierAdd, NotifierUpdate and NotifierRemove wrap
	// fdnotifier.AddFD, UpdateFD and RemoveFD respectively.
	NotifierAdd(fd int32, queue *waiter.Queue) error
	NotifierUpdate(fd int32) error
	NotifierRemove(fd int32)

	// NonBlockingPoll wraps fdnotifier.NonBlockingPoll.
	NonBlockingPoll(fd int32, mask waiter.EventMask) waiter.EventMask

	// MonotonicNowNS returns the host's CLOCK_MONOTONIC time in
	// nanoseconds, the clock against which DRM and amdgpu wait ioctls
	// interpret absolute timeouts.
	MonotonicNowNS() int64
}

// DeviceInfo describes the devices registered by amdproxy.
type DeviceInfo struct {
	// KFDMajor is the (dynamically allocated) char device major of /dev/kfd,
	// whose minor is 0.
	KFDMajor uint32

	// DRMMajor is the char device major of /dev/dri/renderD*
	// (amdgpu.DRMMajor).
	DRMMajor uint32

	// RenderMinors are the minors of the registered /dev/dri/renderD* nodes.
	RenderMinors []uint32

	// HostSettings is Options.HostSettings.
	HostSettings *amdconf.HostSettings

	// amdp is the amdproxy that registered the devices.
	amdp *amdproxy
}

// ContainerPolicy restricts the driver capabilities and GPUs available to
// files opened on behalf of one container via the device gofer.
type ContainerPolicy struct {
	// DriverCaps is the set of driver capabilities available to the
	// container. It must be non-empty and a subset of Options.DriverCaps.
	DriverCaps amdconf.DriverCaps

	// RenderMinors are the render node minors of the GPUs available to the
	// container. It must be non-empty, and every minor must be registered.
	RenderMinors []uint32
}

// resolvedContainerPolicy is a validated ContainerPolicy, indexed for
// lookups. It is immutable once constructed, so it may be shared by FDs
// without synchronization.
type resolvedContainerPolicy struct {
	caps        amdconf.DriverCaps
	gpusByID    map[uint32]amdconf.GPUInfo
	gpusByMinor map[uint32]amdconf.GPUInfo
}

// SetContainerPolicy sets the policy that applies to devices opened on behalf
// of the container named containerName. A container name may have at most one
// active policy, so that two live containers can never share one; the
// previous policy must be removed with RemoveContainerPolicy first. Files
// that are already open are unaffected.
func (d *DeviceInfo) SetContainerPolicy(containerName string, policy ContainerPolicy) error {
	if d == nil || d.amdp == nil {
		return fmt.Errorf("amdproxy: devices are not registered")
	}
	amdp := d.amdp
	if containerName == "" {
		return fmt.Errorf("amdproxy: empty container name")
	}
	if policy.DriverCaps == 0 {
		return fmt.Errorf("amdproxy: container %q: AMD GPU driver capability set is empty", containerName)
	}
	if excess := policy.DriverCaps &^ amdp.caps; excess != 0 {
		return fmt.Errorf("amdproxy: container %q: driver capabilities %v exceed the sandbox's allowed capabilities %v", containerName, excess, amdp.caps)
	}
	if len(policy.RenderMinors) == 0 {
		return fmt.Errorf("amdproxy: container %q: no GPUs", containerName)
	}
	resolved := resolvedContainerPolicy{
		caps:        policy.DriverCaps,
		gpusByID:    make(map[uint32]amdconf.GPUInfo),
		gpusByMinor: make(map[uint32]amdconf.GPUInfo),
	}
	for _, minor := range policy.RenderMinors {
		gpu, ok := amdp.gpusByMinor[minor]
		if !ok {
			return fmt.Errorf("amdproxy: container %q: render minor %d is not exposed to the sandbox", containerName, minor)
		}
		resolved.gpusByID[gpu.GPUID] = gpu
		resolved.gpusByMinor[minor] = gpu
	}

	amdp.policyMu.Lock()
	defer amdp.policyMu.Unlock()
	if _, exists := amdp.policies[containerName]; exists {
		return fmt.Errorf("amdproxy: container %q already has an active policy", containerName)
	}
	amdp.policies[containerName] = resolved
	log.Infof("amdproxy: container %q may use render minors %v with caps %q", containerName, sortedKeys(resolved.gpusByMinor), policy.DriverCaps)
	return nil
}

// RemoveContainerPolicy removes the policy of the container named
// containerName, so that it can no longer open devices. Files that are
// already open are unaffected.
func (d *DeviceInfo) RemoveContainerPolicy(containerName string) {
	if d == nil || d.amdp == nil || containerName == "" {
		return
	}
	amdp := d.amdp
	amdp.policyMu.Lock()
	defer amdp.policyMu.Unlock()
	delete(amdp.policies, containerName)
}

// mmapToken authorizes guest mmap(2) of [offset, offset+size) through the
// render node file whose drmRenderFD.id is renderID (and which has render
// minor minor). Like Linux, which grants the buffer object's VMA node to the
// specific drm_file bound by AMDKFD_IOC_ACQUIRE_VM, only that file
// description (including dup(2)s of it, which share it) is authorized; a
// separate open(2) of the same render node is not.
type mmapToken struct {
	renderID uint64
	minor    uint32
	offset   uint64
	size     uint64
	memType  hostarch.MemoryType
	// owner identifies the object that registered the token, for removal.
	owner any
}

// contains returns true if t covers [offset, offset+size).
func (t *mmapToken) contains(offset, size uint64) bool {
	end := offset + size
	if end < offset {
		return false
	}
	return offset >= t.offset && end <= t.offset+t.size
}

// amdproxy is the state shared by all devices registered by one call to
// Register.
type amdproxy struct {
	userptrMu sync.Mutex
	// +checklocks:userptrMu
	userptrPinnedBytes uint64
	// +checklocks:userptrMu
	quarantinedMirrors []*MirroredPages
	// +checklocks:userptrMu
	quarantinedBytes uint64
	// +checklocks:userptrMu
	userptrBudgetWarned bool
	// maxUserptrPinnedBytes overrides defaultMaxUserptrPinnedBytes when non-zero (tests only).
	maxUserptrPinnedBytes uint64

	settings    *amdconf.HostSettings
	caps        amdconf.DriverCaps
	useDevGofer bool
	hostOps     HostOps
	vfsObj      *vfs.VirtualFilesystem
	devInfo     DeviceInfo

	// gpusByID and gpusByMinor index settings.GPUs. Immutable after Register.
	gpusByID    map[uint32]amdconf.GPUInfo
	gpusByMinor map[uint32]amdconf.GPUInfo

	// policyMu protects policies.
	policyMu sync.RWMutex
	// policies maps container names to the policy that applies to devices
	// opened on their behalf. See policyForContainer.
	//
	// +checklocks:policyMu
	policies map[string]resolvedContainerPolicy

	// kfdMu protects primaryKFDFD and primaryQuarantined.
	kfdMu sync.Mutex
	// primaryKFDFD is the open kfdFD that currently uses the sentry's primary
	// host kfd_process, or nil if there is none.
	//
	// +checklocks:kfdMu
	primaryKFDFD *kfdFD
	// primaryQuarantined is true if a kfdFD that used the primary host
	// kfd_process was released without confirming that everything it
	// created was destroyed (e.g. a queue could not be destroyed, so the GPU
	// may still execute it). The primary context is then never reused, since
	// a later guest FD would share host state that amdproxy lost track of;
	// later opens use secondary contexts (or fail).
	//
	// +checklocks:kfdMu
	primaryQuarantined bool

	// nextRenderID is the last drmRenderFD.id allocated.
	nextRenderID atomicbitops.Uint64

	// mmapMu protects mmapTokens.
	mmapMu sync.Mutex
	// mmapTokens maps drmRenderFD.id -> mmap offset -> token.
	//
	// +checklocks:mmapMu
	mmapTokens map[uint64]map[uint64]*mmapToken

	// envFn, if not nil, replaces taskEnvFromContext. It is only set by
	// tests.
	envFn func(ctx context.Context) (taskEnv, error)
}

// Register registers /dev/kfd and the /dev/dri/renderD* nodes of every GPU in
// opts.HostSettings with vfsObj.
func Register(vfsObj *vfs.VirtualFilesystem, opts *Options) (*DeviceInfo, error) {
	if opts == nil {
		return nil, fmt.Errorf("amdproxy: nil options")
	}
	hs := opts.HostSettings
	if hs == nil {
		return nil, fmt.Errorf("amdproxy: nil host settings")
	}
	if len(hs.GPUs) == 0 {
		return nil, fmt.Errorf("amdproxy: no GPUs are exposed to the sandbox")
	}
	if !amdconf.IsSupportedKFDVersion(hs.KFDVersion) {
		if !hs.AllowUnsupported {
			return nil, fmt.Errorf("amdproxy: unsupported KFD ABI version %s", hs.KFDVersion)
		}
		log.Warningf("amdproxy: KFD ABI version %s is not supported", hs.KFDVersion)
	}
	if unknown := opts.DriverCaps &^ amdconf.SupportedDriverCaps; unknown != 0 {
		return nil, fmt.Errorf("amdproxy: unsupported driver capabilities %s", unknown)
	}
	if opts.DriverCaps == 0 {
		// The sandbox's seccomp filters permit no amdproxy ioctls with an
		// empty capability set (see Filters), not even those that every
		// open issues.
		return nil, fmt.Errorf("amdproxy: AMD GPU driver capability set is empty")
	}

	amdp := &amdproxy{
		settings:    hs,
		caps:        opts.DriverCaps,
		useDevGofer: opts.UseDevGofer,
		hostOps:     opts.HostOps,
		vfsObj:      vfsObj,
		gpusByID:    make(map[uint32]amdconf.GPUInfo),
		gpusByMinor: make(map[uint32]amdconf.GPUInfo),
		mmapTokens:  make(map[uint64]map[uint64]*mmapToken),
		policies:    make(map[string]resolvedContainerPolicy),
	}
	if amdp.hostOps == nil {
		amdp.hostOps = osHostOps{}
	}
	for _, gpu := range hs.GPUs {
		if gpu.GPUID == 0 {
			return nil, fmt.Errorf("amdproxy: GPU %+v has gpu_id 0", gpu.PCISlot)
		}
		if !amdgpu.IsDRMRenderMinorInRange(int64(gpu.RenderMinor)) {
			return nil, fmt.Errorf("amdproxy: GPU %#x has invalid render minor %d", gpu.GPUID, gpu.RenderMinor)
		}
		if _, ok := amdp.gpusByID[gpu.GPUID]; ok {
			return nil, fmt.Errorf("amdproxy: duplicate gpu_id %#x", gpu.GPUID)
		}
		if _, ok := amdp.gpusByMinor[gpu.RenderMinor]; ok {
			return nil, fmt.Errorf("amdproxy: duplicate render minor %d", gpu.RenderMinor)
		}
		amdp.gpusByID[gpu.GPUID] = gpu
		amdp.gpusByMinor[gpu.RenderMinor] = gpu
	}

	kfdMajor, err := vfsObj.GetDynamicCharDevMajor()
	if err != nil {
		return nil, fmt.Errorf("amdproxy: allocating device major number for kfd: %w", err)
	}
	if err := vfsObj.RegisterDevice(vfs.CharDevice, kfdMajor, 0, &kfdDevice{amdp: amdp}, &vfs.RegisterDeviceOptions{
		GroupName: amdgpu.KFDDeviceName,
		Pathname:  amdgpu.KFDDeviceName,
		FilePerms: 0666,
	}); err != nil {
		return nil, err
	}
	amdp.devInfo = DeviceInfo{
		KFDMajor:     kfdMajor,
		DRMMajor:     amdgpu.DRMMajor,
		HostSettings: hs,
		amdp:         amdp,
	}
	for _, gpu := range hs.GPUs {
		if err := vfsObj.RegisterDevice(vfs.CharDevice, amdgpu.DRMMajor, gpu.RenderMinor, &drmRenderDevice{amdp: amdp, minor: gpu.RenderMinor}, &vfs.RegisterDeviceOptions{
			GroupName: "dri",
			Pathname:  renderNodeRelPath(gpu.RenderMinor),
			FilePerms: 0666,
		}); err != nil {
			return nil, err
		}
		amdp.devInfo.RenderMinors = append(amdp.devInfo.RenderMinors, gpu.RenderMinor)
	}
	log.Infof("amdproxy: registered kfd (major %d) and render minors %v with caps %q", kfdMajor, amdp.devInfo.RenderMinors, opts.DriverCaps)
	return &amdp.devInfo, nil
}

// renderNodeRelPath returns the path of render node minor relative to /dev.
func renderNodeRelPath(minor uint32) string {
	return fmt.Sprintf("dri/renderD%d", minor)
}

// DeviceInfoFromVFS returns the DeviceInfo returned by a previous call to
// Register for vfsObj, or nil if Register has not been called.
func DeviceInfoFromVFS(vfsObj *vfs.VirtualFilesystem) *DeviceInfo {
	if amdp := amdproxyFromVFS(vfsObj); amdp != nil {
		return &amdp.devInfo
	}
	return nil
}

// amdproxyFromVFS returns the amdproxy registered with vfsObj, or nil.
func amdproxyFromVFS(vfsObj *vfs.VirtualFilesystem) *amdproxy {
	// /dev/kfd's major number is dynamic, so find it by path. ForEachDevice
	// holds the device registry lock while calling its callback, so defer
	// the lookup until it returns.
	var candidates [][2]uint32
	vfsObj.ForEachDevice(func(pathname string, kind vfs.DeviceKind, major, minor uint32, perms uint16) error {
		if kind == vfs.CharDevice && pathname == amdgpu.KFDDeviceName {
			candidates = append(candidates, [2]uint32{major, minor})
		}
		return nil
	})
	for _, c := range candidates {
		if dev, ok := vfsObj.GetRegisteredDevice(vfs.CharDevice, c[0], c[1]).(*kfdDevice); ok {
			return dev.amdp
		}
	}
	return nil
}

// policyForContainer returns the policy that applies to devices opened on
// behalf of the container named containerName (as reported by
// HostOps.Open).
//
// If devices are opened via the device gofer, or any container policy has
// been set, only containers with a policy may use devices: this fails closed
// for containers without an admitted policy (e.g. GPU-free sidecars), even
// if they manage to reach a device file. Otherwise (only in tests, which
// open host devices directly), the sandbox-wide registration applies.
func (amdp *amdproxy) policyForContainer(containerName string) (resolvedContainerPolicy, bool) {
	amdp.policyMu.RLock()
	defer amdp.policyMu.RUnlock()
	if amdp.useDevGofer || len(amdp.policies) > 0 {
		if containerName == "" {
			return resolvedContainerPolicy{}, false
		}
		policy, ok := amdp.policies[containerName]
		return policy, ok
	}
	return resolvedContainerPolicy{
		caps:        amdp.caps,
		gpusByID:    amdp.gpusByID,
		gpusByMinor: amdp.gpusByMinor,
	}, true
}

// gpuByRenderMinor returns the GPU registered with render node minor minor.
func (amdp *amdproxy) gpuByRenderMinor(minor uint32) (amdconf.GPUInfo, bool) {
	gpu, ok := amdp.gpusByMinor[minor]
	return gpu, ok
}

// gpuByID returns the GPU with KFD gpu_id gpuID in gpus.
func gpuByID(gpus map[uint32]amdconf.GPUInfo, gpuID uint32) (amdconf.GPUInfo, bool) {
	if gpuID == 0 {
		return amdconf.GPUInfo{}, false
	}
	gpu, ok := gpus[gpuID]
	return gpu, ok
}

// RecordMMapOffset authorizes guest mmap(2) of [offset, offset+size) through
// the render node file with drmRenderFD.id renderID and render minor minor,
// on behalf of owner.
func (amdp *amdproxy) RecordMMapOffset(renderID uint64, minor uint32, offset, size uint64, memType hostarch.MemoryType, owner any) error {
	if size == 0 || offset+size < offset {
		return fmt.Errorf("invalid mmap range [%#x, %#x+%#x)", offset, offset, size)
	}
	if renderID == 0 {
		return fmt.Errorf("no render node file")
	}
	if _, ok := amdp.gpuByRenderMinor(minor); !ok {
		return fmt.Errorf("render minor %d is not exposed", minor)
	}
	amdp.mmapMu.Lock()
	defer amdp.mmapMu.Unlock()
	m := amdp.mmapTokens[renderID]
	if m == nil {
		m = make(map[uint64]*mmapToken)
		amdp.mmapTokens[renderID] = m
	}
	m[offset] = &mmapToken{
		renderID: renderID,
		minor:    minor,
		offset:   offset,
		size:     size,
		memType:  memType,
		owner:    owner,
	}
	return nil
}

// LookupMMapOffset returns the token authorizing mmap(2) of
// [offset, offset+size) through the render node file with drmRenderFD.id
// renderID and render minor minor.
func (amdp *amdproxy) LookupMMapOffset(renderID uint64, minor uint32, offset, size uint64) (mmapToken, bool) {
	if renderID == 0 {
		return mmapToken{}, false
	}
	amdp.mmapMu.Lock()
	defer amdp.mmapMu.Unlock()
	m := amdp.mmapTokens[renderID]
	if t, ok := m[offset]; ok && t.minor == minor && t.contains(offset, size) {
		return *t, true
	}
	// Mapping a subrange of a buffer object is permitted, as in Linux's
	// drm_gem_mmap().
	for _, t := range m {
		if t.minor == minor && t.contains(offset, size) {
			return *t, true
		}
	}
	return mmapToken{}, false
}

// RemoveMMapOffsetsByOwner revokes all mmap authorizations registered by
// owner. Existing mappings are unaffected.
func (amdp *amdproxy) RemoveMMapOffsetsByOwner(owner any) {
	amdp.mmapMu.Lock()
	defer amdp.mmapMu.Unlock()
	for renderID, m := range amdp.mmapTokens {
		for off, t := range m {
			if t.owner == owner {
				delete(m, off)
			}
		}
		if len(m) == 0 {
			delete(amdp.mmapTokens, renderID)
		}
	}
}

// numMMapTokens returns the number of registered mmap tokens. Used by tests.
func (amdp *amdproxy) numMMapTokens() int {
	amdp.mmapMu.Lock()
	defer amdp.mmapMu.Unlock()
	n := 0
	for _, m := range amdp.mmapTokens {
		n += len(m)
	}
	return n
}

// sortedKeys returns the keys of m in ascending order.
func sortedKeys[K uint32 | uint64, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

const defaultMaxUserptrPinnedBytes uint64 = 256 << 20

type mirrorAccounting struct {
	mirror      *MirroredPages
	pinnedBytes uint64
}

func (amdp *amdproxy) userptrPinnedLimit() uint64 {
	if amdp.maxUserptrPinnedBytes != 0 {
		return amdp.maxUserptrPinnedBytes
	}
	return defaultMaxUserptrPinnedBytes
}

func (amdp *amdproxy) reserveUserptrBytes(alignedBytes uint64) error {
	amdp.userptrMu.Lock()
	defer amdp.userptrMu.Unlock()
	limit := amdp.userptrPinnedLimit()
	if alignedBytes > limit || amdp.userptrPinnedBytes > limit-alignedBytes {
		if !amdp.userptrBudgetWarned {
			amdp.userptrBudgetWarned = true
			log.Warningf("amdproxy: USERPTR pinned-memory budget exceeded: requested %d bytes, charged %d of %d bytes", alignedBytes, amdp.userptrPinnedBytes, limit)
		}
		return linuxerr.ENOMEM
	}
	amdp.userptrPinnedBytes += alignedBytes
	return nil
}

func (amdp *amdproxy) releaseUserptrBytes(alignedBytes uint64) {
	if alignedBytes == 0 {
		return
	}
	amdp.userptrMu.Lock()
	defer amdp.userptrMu.Unlock()
	if alignedBytes > amdp.userptrPinnedBytes || amdp.userptrPinnedBytes-alignedBytes < amdp.quarantinedBytes {
		panic("amdproxy: releasing unreserved USERPTR bytes")
	}
	amdp.userptrPinnedBytes -= alignedBytes
}

func (amdp *amdproxy) quarantineMirror(mp *MirroredPages, alignedBytes uint64) {
	if mp == nil {
		return
	}
	amdp.userptrMu.Lock()
	defer amdp.userptrMu.Unlock()
	if alignedBytes > amdp.userptrPinnedBytes-amdp.quarantinedBytes {
		panic("amdproxy: quarantining unreserved USERPTR bytes")
	}
	amdp.quarantinedMirrors = append(amdp.quarantinedMirrors, mp)
	amdp.quarantinedBytes += alignedBytes
}

func (amdp *amdproxy) userptrStats() (pinnedBytes, quarantinedBytes uint64, quarantinedMirrors int) {
	amdp.userptrMu.Lock()
	defer amdp.userptrMu.Unlock()
	return amdp.userptrPinnedBytes, amdp.quarantinedBytes, len(amdp.quarantinedMirrors)
}

func (amdp *amdproxy) isPrimaryQuarantined() bool {
	amdp.kfdMu.Lock()
	defer amdp.kfdMu.Unlock()
	return amdp.primaryQuarantined
}
