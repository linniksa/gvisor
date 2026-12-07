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
	"runtime"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/amdgpu"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/cleanup"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/usermem"
)

// Bounds on guest-controlled array lengths in DRM and amdgpu ioctls.
const (
	// maxDRMStringLen bounds each string returned by DRM_IOCTL_VERSION and
	// DRM_IOCTL_GET_UNIQUE.
	maxDRMStringLen = 4096
	// maxSyncobjCount bounds arrays of syncobj handles.
	maxSyncobjCount = 1024
	// maxInfoReturnSize bounds DRM_IOCTL_AMDGPU_INFO's return_size.
	maxInfoReturnSize = 64 * 1024
	// maxBOListEntries bounds BO lists (AMDGPU_BO_LIST and
	// AMDGPU_CHUNK_ID_BO_HANDLES) and the BO handle arrays of user queue
	// signal and wait ioctls.
	maxBOListEntries = 4096
	// maxCSChunks bounds DRM_IOCTL_AMDGPU_CS's num_chunks.
	maxCSChunks = 64
	// maxCSDependencies bounds AMDGPU_CHUNK_ID_*DEPENDENCIES chunks.
	maxCSDependencies = 256
	// maxWaitFences bounds DRM_IOCTL_AMDGPU_WAIT_FENCES's fence_count.
	maxWaitFences = 1024
	// maxGemVMEntries bounds AMDGPU_GEM_OP_GET_MAPPING_INFO's num_entries.
	maxGemVMEntries = 1024
	// maxGemListHandles bounds DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES.
	maxGemListHandles = 4096
	// maxUserqFences bounds DRM_IOCTL_AMDGPU_USERQ_WAIT's num_fences.
	maxUserqFences = 1024
)

// waitSliceNS bounds each host wait of a DRM or amdgpu wait ioctl, so that
// the waiting task can observe interrupts.
const waitSliceNS = int64(100 * time.Millisecond)

// capsSubmit are the capabilities that permit creating GPU work and the
// objects that it uses.
const capsSubmit = amdconf.CapCompute | amdconf.CapGraphics | amdconf.CapVideo

// drmIoctlSpec describes a DRM ioctl number on render nodes.
type drmIoctlSpec struct {
	// cmd is the canonical ioctl request, which determines the direction
	// and maximum argument size, and which is always used for the host
	// ioctl.
	cmd uint32
	// validSizes are the argument sizes accepted from the guest, which are
	// the sizes of every version of a struct that has been extended. Each
	// version is a prefix of the canonical struct; amdproxy zero-extends
	// older versions (like Linux's drm_ioctl()) and always forwards the
	// canonical size to the host, so that the host never truncates the
	// fields that amdproxy rewrites (e.g. staged pointers). If empty, only
	// the canonical size is accepted.
	validSizes []uint32
	// handler implements the ioctl.
	handler func(c *drmIoctl) (uintptr, error)
	// If deny is not nil, the ioctl fails with deny without reaching the
	// host.
	deny error
}

// validSize returns true if the guest may pass an argument of size bytes.
func (spec *drmIoctlSpec) validSize(size uint32) bool {
	if size == linux.IOC_SIZE(spec.cmd) {
		return true
	}
	for _, vs := range spec.validSizes {
		if size == vs {
			return true
		}
	}
	return false
}

func drmNR(cmd uint32) uint32 {
	return linux.IOC_NR(cmd)
}

// drmIoctls maps ioctl numbers to their specs. Ioctl numbers that are not in
// the table fail with EINVAL, as for an unknown ioctl in Linux's drm_ioctl().
var drmIoctls = map[uint32]drmIoctlSpec{
	// Core DRM ioctls.
	drmNR(amdgpu.DRM_IOCTL_VERSION):            {cmd: amdgpu.DRM_IOCTL_VERSION, handler: (*drmIoctl).version},
	drmNR(amdgpu.DRM_IOCTL_GET_UNIQUE):         {cmd: amdgpu.DRM_IOCTL_GET_UNIQUE, handler: (*drmIoctl).getUnique},
	drmNR(amdgpu.DRM_IOCTL_GET_CAP):            {cmd: amdgpu.DRM_IOCTL_GET_CAP, handler: (*drmIoctl).getCap},
	drmNR(amdgpu.DRM_IOCTL_SET_CLIENT_NAME):    {cmd: amdgpu.DRM_IOCTL_SET_CLIENT_NAME, handler: (*drmIoctl).setClientName},
	drmNR(amdgpu.DRM_IOCTL_GEM_CLOSE):          {cmd: amdgpu.DRM_IOCTL_GEM_CLOSE, handler: (*drmIoctl).gemClose},
	drmNR(amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE):  {cmd: amdgpu.DRM_IOCTL_GEM_CHANGE_HANDLE, handler: (*drmIoctl).gemChangeHandle},
	drmNR(amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD): {cmd: amdgpu.DRM_IOCTL_PRIME_HANDLE_TO_FD, handler: (*drmIoctl).primeHandleToFD},
	drmNR(amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE): {cmd: amdgpu.DRM_IOCTL_PRIME_FD_TO_HANDLE, handler: (*drmIoctl).primeFDToHandle},

	// Syncobj ioctls.
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_CREATE):          {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_CREATE, handler: (*drmIoctl).syncobjCreate},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY):         {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_DESTROY, handler: (*drmIoctl).syncobjDestroy},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD):    {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD, validSizes: []uint32{16, 24}, handler: (*drmIoctl).syncobjHandleToFD},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE):    {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE, validSizes: []uint32{16, 24}, handler: (*drmIoctl).syncobjFDToHandle},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_WAIT):            {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_WAIT, validSizes: []uint32{32, 40}, handler: (*drmIoctl).syncobjWait},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_RESET):           {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_RESET, handler: (*drmIoctl).syncobjArray},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL):          {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_SIGNAL, handler: (*drmIoctl).syncobjArray},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT):   {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT, validSizes: []uint32{40, 48}, handler: (*drmIoctl).syncobjTimelineWait},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_QUERY):           {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_QUERY, handler: (*drmIoctl).syncobjTimelineArray},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_TRANSFER):        {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_TRANSFER, handler: (*drmIoctl).syncobjTransfer},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL): {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL, handler: (*drmIoctl).syncobjTimelineArray},

	// Denied core DRM ioctls. Global GEM names would let the guest name
	// buffer objects of other DRM files (including other sandboxes').
	drmNR(amdgpu.DRM_IOCTL_GEM_FLINK): {cmd: amdgpu.DRM_IOCTL_GEM_FLINK, deny: linuxerr.EPERM},
	drmNR(amdgpu.DRM_IOCTL_GEM_OPEN):  {cmd: amdgpu.DRM_IOCTL_GEM_OPEN, deny: linuxerr.EPERM},
	// Authentication and master ioctls only apply to primary nodes.
	drmNR(amdgpu.DRM_IOCTL_GET_MAGIC):   {cmd: amdgpu.DRM_IOCTL_GET_MAGIC, deny: linuxerr.EACCES},
	drmNR(amdgpu.DRM_IOCTL_AUTH_MAGIC):  {cmd: amdgpu.DRM_IOCTL_AUTH_MAGIC, deny: linuxerr.EACCES},
	drmNR(amdgpu.DRM_IOCTL_SET_MASTER):  {cmd: amdgpu.DRM_IOCTL_SET_MASTER, deny: linuxerr.EACCES},
	drmNR(amdgpu.DRM_IOCTL_DROP_MASTER): {cmd: amdgpu.DRM_IOCTL_DROP_MASTER, deny: linuxerr.EACCES},
	// Interface version negotiation and client caps only affect KMS on
	// primary nodes; syncobj eventfds would require eventfd translation.
	drmNR(amdgpu.DRM_IOCTL_SET_VERSION):     {cmd: amdgpu.DRM_IOCTL_SET_VERSION, deny: linuxerr.EOPNOTSUPP},
	drmNR(amdgpu.DRM_IOCTL_SET_CLIENT_CAP):  {cmd: amdgpu.DRM_IOCTL_SET_CLIENT_CAP, deny: linuxerr.EOPNOTSUPP},
	drmNR(amdgpu.DRM_IOCTL_SYNCOBJ_EVENTFD): {cmd: amdgpu.DRM_IOCTL_SYNCOBJ_EVENTFD, deny: linuxerr.EOPNOTSUPP},

	// amdgpu ioctls.
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE):       {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_CREATE, handler: (*drmIoctl).gemCreate},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP):         {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_MMAP, handler: (*drmIoctl).gemMmap},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_CTX):              {cmd: amdgpu.DRM_IOCTL_AMDGPU_CTX, handler: (*drmIoctl).ctxOp},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_BO_LIST):          {cmd: amdgpu.DRM_IOCTL_AMDGPU_BO_LIST, handler: (*drmIoctl).boList},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_CS):               {cmd: amdgpu.DRM_IOCTL_AMDGPU_CS, handler: (*drmIoctl).cs},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_INFO):             {cmd: amdgpu.DRM_IOCTL_AMDGPU_INFO, handler: (*drmIoctl).info},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA):     {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_METADATA, handler: (*drmIoctl).gemMetadata},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE):    {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE, handler: (*drmIoctl).gemWaitIdle},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_VA):           {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_VA, validSizes: []uint32{40, 64}, handler: (*drmIoctl).gemVA},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS):          {cmd: amdgpu.DRM_IOCTL_AMDGPU_WAIT_CS, handler: (*drmIoctl).waitCS},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_OP):           {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, validSizes: []uint32{16, 24}, handler: (*drmIoctl).gemOp},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR):      {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_USERPTR, handler: (*drmIoctl).gemUserptr},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES):      {cmd: amdgpu.DRM_IOCTL_AMDGPU_WAIT_FENCES, handler: (*drmIoctl).waitFences},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_VM):               {cmd: amdgpu.DRM_IOCTL_AMDGPU_VM, handler: (*drmIoctl).vmOp},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE):  {cmd: amdgpu.DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE, handler: (*drmIoctl).fenceToHandle},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_USERQ):            {cmd: amdgpu.DRM_IOCTL_AMDGPU_USERQ, handler: (*drmIoctl).userq},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL):     {cmd: amdgpu.DRM_IOCTL_AMDGPU_USERQ_SIGNAL, handler: (*drmIoctl).userqSignal},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT):       {cmd: amdgpu.DRM_IOCTL_AMDGPU_USERQ_WAIT, handler: (*drmIoctl).userqWait},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES): {cmd: amdgpu.DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES, handler: (*drmIoctl).gemListHandles},

	// Denied amdgpu ioctls. AMDGPU_SCHED overrides the priority of other
	// processes' contexts (and requires CAP_SYS_NICE on the host).
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_SCHED):         {cmd: amdgpu.DRM_IOCTL_AMDGPU_SCHED, deny: linuxerr.EPERM},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_PROC_OPTIONS):  {cmd: amdgpu.DRM_IOCTL_AMDGPU_PROC_OPTIONS, deny: linuxerr.EOPNOTSUPP},
	drmNR(amdgpu.DRM_IOCTL_AMDGPU_UALINK_HANDLE): {cmd: amdgpu.DRM_IOCTL_AMDGPU_UALINK_HANDLE, deny: linuxerr.EOPNOTSUPP},
}

// drmIoctl holds the state of one guest ioctl on a drmRenderFD.
type drmIoctl struct {
	ctx  context.Context
	fd   *drmRenderFD
	amdp *amdproxy
	env  taskEnv
	cc   marshal.CopyContext
	// cmd is the guest's ioctl request.
	cmd  uint32
	addr hostarch.Addr
	// dir and size are the direction and argument size encoded in cmd. size
	// is only used for guest I/O.
	dir  uint32
	size uint32
	// hostCmd is the canonical ioctl request (with argument size maxSize),
	// which is used for host ioctls.
	hostCmd uint32
	maxSize uint32
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (fd *drmRenderFD) Ioctl(ctx context.Context, uio usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	cmd := args[1].Uint()
	if (cmd>>linux.IOC_TYPESHIFT)&(1<<linux.IOC_TYPEBITS-1) != amdgpu.DRM_IOCTL_BASE {
		ctx.Debugf("amdproxy: non-DRM render node ioctl %#x", cmd)
		return 0, linuxerr.ENOTTY
	}
	spec, ok := drmIoctls[linux.IOC_NR(cmd)]
	if !ok {
		ctx.Debugf("amdproxy: unsupported render node ioctl %#x", cmd)
		return 0, linuxerr.EINVAL
	}
	if spec.deny != nil {
		ctx.Debugf("amdproxy: denied render node ioctl %#x", cmd)
		return 0, spec.deny
	}
	dir := cmd >> linux.IOC_DIRSHIFT
	size := linux.IOC_SIZE(cmd)
	if dir != spec.cmd>>linux.IOC_DIRSHIFT || !spec.validSize(size) {
		ctx.Debugf("amdproxy: render node ioctl %#x does not match %#x", cmd, spec.cmd)
		return 0, linuxerr.EINVAL
	}
	env, err := fd.amdp.env(ctx)
	if err != nil {
		return 0, err
	}
	c := &drmIoctl{
		ctx:     ctx,
		fd:      fd,
		amdp:    fd.amdp,
		env:     env,
		cc:      &ioCopyContext{ctx: ctx, io: uio},
		cmd:     cmd,
		addr:    args[2].Pointer(),
		dir:     dir,
		size:    size,
		hostCmd: spec.cmd,
		maxSize: linux.IOC_SIZE(spec.cmd),
	}
	return spec.handler(c)
}

// copyIn copies the first c.size bytes of the ioctl argument struct from the
// guest, if the ioctl request has an input direction, and zero-extends them
// to args, matching Linux's drm_ioctl().
func (c *drmIoctl) copyIn(args marshal.Marshallable) error {
	buf := make([]byte, args.SizeBytes())
	if c.dir&linux.IOC_WRITE != 0 {
		if _, err := c.cc.CopyInBytes(c.addr, buf[:c.size]); err != nil {
			return err
		}
	}
	args.UnmarshalUnsafe(buf)
	return nil
}

// finish completes an ioctl that was forwarded to the host. Like Linux's
// drm_ioctl(), if the ioctl request has an output direction, it copies the
// first c.size bytes of args back to the guest whether or not the host call
// succeeded, and a failure to do so takes precedence over the host's error.
// Callers must have restored all guest pointers and FDs in args (and must
// not leave any other sentry-internal value in it), even on failure.
//
// Callers must not hold c.fd.mu, since copying to guest memory may fault.
func (c *drmIoctl) finish(n uintptr, errno unix.Errno, args marshal.Marshallable) (uintptr, error) {
	if c.dir&linux.IOC_READ != 0 {
		buf := make([]byte, args.SizeBytes())
		args.MarshalUnsafe(buf)
		if _, err := c.cc.CopyOutBytes(c.addr, buf[:c.size]); err != nil {
			return 0, err
		}
	}
	if errno != 0 {
		return 0, errno
	}
	return n, nil
}

// finishErr completes an ioctl that fails with err after its argument was
// copied in (e.g. because it failed validation or names an object that the
// caller does not own). Like Linux's drm_ioctl(), which copies the argument
// back for requests with an output direction even if the handler failed, it
// copies the first c.size bytes of args back to the guest, and a failure to
// do so (EFAULT) takes precedence over err.
//
// args must only contain the guest's own (zero-extended) values: no staging
// pointers, host FDs or other sentry-internal values.
//
// Callers must not hold c.fd.mu, since copying to guest memory may fault.
func (c *drmIoctl) finishErr(err error, args marshal.Marshallable) (uintptr, error) {
	if c.dir&linux.IOC_READ != 0 {
		buf := make([]byte, args.SizeBytes())
		args.MarshalUnsafe(buf)
		if _, copyErr := c.cc.CopyOutBytes(c.addr, buf[:c.size]); copyErr != nil {
			return 0, copyErr
		}
	}
	return 0, err
}

// finishInstalled completes a successful ioctl whose args report a guest FD
// that was installed with rollback (see installFDWithRollback). If the guest
// can not be told about the FD, it is uninstalled again.
func (c *drmIoctl) finishInstalled(n uintptr, args marshal.Marshallable, rollback func()) (uintptr, error) {
	n, err := c.finish(n, 0, args)
	if err != nil {
		rollback()
	}
	return n, err
}

// host forwards the ioctl to the host with args, always using the canonical
// ioctl request (args is zero-extended to the canonical size by copyIn).
func (c *drmIoctl) host(args marshal.Marshallable) (uintptr, unix.Errno) {
	return hostIoctlSized(c.amdp.hostOps, c.fd.hostFD, c.hostCmd, args, int(c.maxSize))
}

// requireCaps returns EPERM unless one of caps is enabled for c.fd.
func (c *drmIoctl) requireCaps(caps amdconf.DriverCaps) error {
	if !c.fd.hasCaps(caps) {
		return linuxerr.EPERM
	}
	return nil
}

// sizeOf returns the marshalled size of T.
func sizeOf[T any, PT marshalPtr[T]]() int {
	return PT(new(T)).SizeBytes()
}

// drmCopyIn allocates a T and copies the ioctl argument into it.
func drmCopyIn[T any, PT marshalPtr[T]](c *drmIoctl) (PT, error) {
	args := PT(new(T))
	return args, c.copyIn(args)
}

// drmForward implements ioctls whose arguments contain no pointers, FDs or
// object IDs: it copies in args, calls check (if not nil), forwards args to
// the host and copies them back out.
func drmForward[T any, PT marshalPtr[T]](c *drmIoctl, check func(PT) error) (uintptr, error) {
	args, err := drmCopyIn[T, PT](c)
	if err != nil {
		return 0, err
	}
	if check != nil {
		if err := check(args); err != nil {
			return c.finishErr(err, args)
		}
	}
	n, errno := c.host(args)
	return c.finish(n, errno, args)
}

// copyInU32s copies n uint32s at addr from the guest into a staging buffer.
func (c *drmIoctl) copyInU32s(addr hostarch.Addr, n int) ([]uint32, error) {
	s := newStaging[uint32](n)
	if n == 0 {
		return s, nil
	}
	if _, err := primitive.CopyUint32SliceIn(c.cc, addr, s); err != nil {
		return nil, err
	}
	return s, nil
}

// copyInU64s copies n uint64s at addr from the guest into a staging buffer.
func (c *drmIoctl) copyInU64s(addr hostarch.Addr, n int) ([]uint64, error) {
	s := newStaging[uint64](n)
	if n == 0 {
		return s, nil
	}
	if _, err := primitive.CopyUint64SliceIn(c.cc, addr, s); err != nil {
		return nil, err
	}
	return s, nil
}

// gemLocked returns the GEM object with handle handle, unless it does not
// exist or is being closed.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) gemLocked(handle uint32) (*drmGEMObj, bool) {
	obj, ok := fd.gemHandles[handle]
	if !ok || obj.closing {
		return nil, false
	}
	return obj, true
}

// checkGEMsLocked returns ENOENT unless every handle in handles is an open
// GEM handle of fd.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) checkGEMsLocked(handles []uint32) error {
	for _, h := range handles {
		if _, ok := fd.gemLocked(h); !ok {
			return linuxerr.ENOENT
		}
	}
	return nil
}

// objSet collects distinct objects in insertion order in O(N): a map of
// members is only built once it holds more than one object.
type objSet struct {
	objs []*drmGEMObj
	seen map[*drmGEMObj]struct{}
}

// add adds obj to s unless it is already a member.
func (s *objSet) add(obj *drmGEMObj) {
	if len(s.objs) == 0 {
		s.objs = append(s.objs, obj)
		return
	}
	if s.seen == nil {
		s.seen = make(map[*drmGEMObj]struct{}, 2*len(s.objs))
		for _, o := range s.objs {
			s.seen[o] = struct{}{}
		}
	}
	if _, ok := s.seen[obj]; ok {
		return
	}
	s.seen[obj] = struct{}{}
	s.objs = append(s.objs, obj)
}

// addGEMsLocked adds the objects with handles handles to set, or returns
// ENOENT unless every handle is an open GEM handle of fd.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) addGEMsLocked(set *objSet, handles []uint32) error {
	for _, h := range handles {
		obj, ok := fd.gemLocked(h)
		if !ok {
			return linuxerr.ENOENT
		}
		set.add(obj)
	}
	return nil
}

// gemsLocked returns the distinct objects with handles handles, or ENOENT
// unless every handle is an open GEM handle of fd.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) gemsLocked(handles []uint32) ([]*drmGEMObj, error) {
	set := objSet{objs: make([]*drmGEMObj, 0, len(handles))}
	if err := fd.addGEMsLocked(&set, handles); err != nil {
		return nil, err
	}
	return set.objs, nil
}

// beginOpLocked marks objs, and list if not nil, as referenced by a host
// ioctl that runs without fd.mu (see drmGEMObj.inFlight and
// drmBOList.inFlight), which stabilizes the handles that the host resolves
// during the call. The caller must call endOp after the host ioctl returns.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) beginOpLocked(objs []*drmGEMObj, list *drmBOList) {
	for _, obj := range objs {
		obj.inFlight++
	}
	if list != nil {
		list.inFlight++
	}
}

// endOp drops the references taken by beginOpLocked, and closes objects that
// the guest closed while the ioctl was in progress (if nothing else still
// references them).
//
// Preconditions: fd.mu is unlocked.
func (fd *drmRenderFD) endOp(ctx context.Context, env taskEnv, objs []*drmGEMObj, list *drmBOList) {
	if len(objs) == 0 && list == nil {
		return
	}
	fd.mu.Lock()
	for _, obj := range objs {
		obj.inFlight--
	}
	if list != nil {
		list.inFlight--
	}
	reap := len(fd.detachedHandles) != 0
	fd.mu.Unlock()
	if reap {
		fd.reapDetachedHandles(ctx, env, false)
	}
}

// detachHandleLocked removes the guest's handle to obj, which is still
// referenced (see drmRenderFD.detachedHandles), without closing it on the
// host.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) detachHandleLocked(obj *drmGEMObj) {
	delete(fd.gemHandles, obj.handle)
	fd.removeMMapTokens(obj.handle)
	fd.detachedHandles[obj.handle] = obj
}

// checkSyncobjsLocked returns ENOENT unless every handle in handles is a
// syncobj of fd.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) checkSyncobjsLocked(handles []uint32) error {
	for _, h := range handles {
		if _, ok := fd.syncobjs[h]; !ok {
			return linuxerr.ENOENT
		}
	}
	return nil
}

// checkCtxsLocked returns EINVAL (like amdgpu_ctx_get() failures) unless
// every ID in ctxIDs is a context of fd.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) checkCtxsLocked(ctxIDs []uint32) error {
	for _, id := range ctxIDs {
		if _, ok := fd.ctxs[id]; !ok {
			return linuxerr.EINVAL
		}
	}
	return nil
}

// Core DRM ioctls.

// version implements DRM_IOCTL_VERSION.
func (c *drmIoctl) version() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMVersion](c)
	if err != nil {
		return 0, err
	}
	fields := []struct {
		ptr      *amdgpu.P64
		len      *uint64
		guest    amdgpu.P64
		guestLen uint64
		buf      []byte
	}{
		{ptr: &args.Name, len: &args.NameLen},
		{ptr: &args.Date, len: &args.DateLen},
		{ptr: &args.Desc, len: &args.DescLen},
	}
	for i := range fields {
		f := &fields[i]
		f.guest, f.guestLen = *f.ptr, *f.len
		if *f.ptr != 0 && *f.len != 0 {
			f.buf = newStaging[byte](int(min(*f.len, maxDRMStringLen)))
		}
		*f.ptr = amdgpu.P64(stagingAddr(f.buf))
		*f.len = uint64(len(f.buf))
	}
	n, errno := c.host(args)
	for i := range fields {
		f := &fields[i]
		runtime.KeepAlive(f.buf)
		*f.ptr = f.guest
		if errno != 0 {
			// The lengths were clamped for the staging buffers.
			*f.len = f.guestLen
		}
	}
	if errno == 0 {
		// Like drm_copy_field(), the host sets each length to the full
		// length of the string, but only copies as much as fits.
		for i := range fields {
			f := &fields[i]
			if cnt := min(*f.len, uint64(len(f.buf))); cnt != 0 {
				if _, err := c.cc.CopyOutBytes(f.guest.Addr(), f.buf[:cnt]); err != nil {
					return 0, err
				}
			}
		}
	}
	return c.finish(n, errno, args)
}

// getUnique implements DRM_IOCTL_GET_UNIQUE.
func (c *drmIoctl) getUnique() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMUnique](c)
	if err != nil {
		return 0, err
	}
	guest, guestLen := args.Unique, args.UniqueLen
	var buf []byte
	if args.Unique != 0 && args.UniqueLen != 0 {
		buf = newStaging[byte](int(min(args.UniqueLen, maxDRMStringLen)))
	}
	args.Unique = amdgpu.P64(stagingAddr(buf))
	args.UniqueLen = uint64(len(buf))
	n, errno := c.host(args)
	runtime.KeepAlive(buf)
	args.Unique = guest
	if errno != 0 {
		// The length was clamped for the staging buffer.
		args.UniqueLen = guestLen
	}
	// Like drm_getunique(), the host only copies the string if it fits.
	if errno == 0 && args.UniqueLen != 0 && args.UniqueLen <= uint64(len(buf)) {
		if _, err := c.cc.CopyOutBytes(guest.Addr(), buf[:args.UniqueLen]); err != nil {
			return 0, err
		}
	}
	return c.finish(n, errno, args)
}

// allowedDRMCaps are the DRM_CAP_* values that DRM_IOCTL_GET_CAP may query.
var allowedDRMCaps = map[uint64]struct{}{
	amdgpu.DRM_CAP_DUMB_BUFFER:            {},
	amdgpu.DRM_CAP_VBLANK_HIGH_CRTC:       {},
	amdgpu.DRM_CAP_DUMB_PREFERRED_DEPTH:   {},
	amdgpu.DRM_CAP_DUMB_PREFER_SHADOW:     {},
	amdgpu.DRM_CAP_PRIME:                  {},
	amdgpu.DRM_CAP_TIMESTAMP_MONOTONIC:    {},
	amdgpu.DRM_CAP_ASYNC_PAGE_FLIP:        {},
	amdgpu.DRM_CAP_CURSOR_WIDTH:           {},
	amdgpu.DRM_CAP_CURSOR_HEIGHT:          {},
	amdgpu.DRM_CAP_ADDFB2_MODIFIERS:       {},
	amdgpu.DRM_CAP_PAGE_FLIP_TARGET:       {},
	amdgpu.DRM_CAP_CRTC_IN_VBLANK_EVENT:   {},
	amdgpu.DRM_CAP_SYNCOBJ:                {},
	amdgpu.DRM_CAP_SYNCOBJ_TIMELINE:       {},
	amdgpu.DRM_CAP_ATOMIC_ASYNC_PAGE_FLIP: {},
}

// getCap implements DRM_IOCTL_GET_CAP.
func (c *drmIoctl) getCap() (uintptr, error) {
	return drmForward(c, func(a *amdgpu.DRMGetCap) error {
		if _, ok := allowedDRMCaps[a.Capability]; !ok {
			return linuxerr.EINVAL
		}
		return nil
	})
}

// setClientName implements DRM_IOCTL_SET_CLIENT_NAME.
func (c *drmIoctl) setClientName() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSetClientName](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.NameLen > amdgpu.DRM_CLIENT_NAME_MAX_LEN {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guest := args.Name
	var name []byte
	if args.NameLen != 0 {
		if guest == 0 {
			return c.finishErr(linuxerr.EINVAL, args)
		}
		// Stage a NUL-terminated copy, as the host reads the name with
		// strndup_user(name, name_len + 1).
		name = newStaging[byte](int(args.NameLen) + 1)
		if _, err := c.cc.CopyInBytes(guest.Addr(), name[:args.NameLen]); err != nil {
			return 0, err
		}
	}
	args.Name = amdgpu.P64(stagingAddr(name))
	n, errno := c.host(args)
	runtime.KeepAlive(name)
	args.Name = guest
	return c.finish(n, errno, args)
}

// gemClose implements DRM_IOCTL_GEM_CLOSE.
func (c *drmIoctl) gemClose() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMGEMClose](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	fd := c.fd
	handle := args.Handle
	fd.mu.Lock()
	obj, ok := fd.gemLocked(handle)
	if !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	// An ioctl in progress (GEM_VA or CS, which run without fd.mu) may not
	// have resolved the handle on the host yet. Closing the host handle now
	// would let the host reuse its number for another object, which the
	// ioctl would then resolve instead; so only detach the handle from the
	// guest, and close it on the host once the ioctls complete (see
	// reapDetachedHandles).
	//
	// The guest pages backing a userptr object may only be released once
	// the GPU can no longer access them. If a BO list, a submission in
	// progress or a user queue may still access the object, closing the
	// host handle would not stop that (the host's BO lists and jobs hold
	// their own references), but would make it impossible to wait for the
	// object; so likewise only detach it, and close it once the last such
	// reference is gone.
	if obj.inFlight > 0 || (obj.userptr && fd.lifetimeRefsLocked(obj)) {
		fd.detachHandleLocked(obj)
		fd.mu.Unlock()
		return c.finish(0, 0, args)
	}
	if !obj.userptr {
		n, errno := c.host(args)
		if errno == 0 {
			delete(fd.gemHandles, handle)
			fd.removeMMapTokens(handle)
		}
		fd.mu.Unlock()
		return c.finish(n, errno, args)
	}

	// Otherwise wait for the object to become idle without holding fd.mu
	// (other handles remain usable meanwhile; closing prevents new
	// references to this one).
	obj.closing = true
	fd.mu.Unlock()
	status, waitErrno := fd.hostWaitIdle(handle, 0)
	if (waitErrno == 0 && status != 0) || waitErrno == unix.EINTR {
		waitDeadline := clampMonotonicDeadline(fd.amdp.hostOps.MonotonicNowNS(), drmUserptrWaitBudget)
		status, waitErrno = fd.waitUserptrIdleInterruptible(handle, waitDeadline, c.env)
	}
	outcome := classifyUserptrWait(status, waitErrno)

	fd.mu.Lock()
	if fd.released {
		// Release owns teardown.
		fd.mu.Unlock()
		return 0, nil
	}
	obj.waitDeferred = outcome == userptrWaitInconclusive
	if fd.lifetimeRefsLocked(obj) || obj.waitDeferred {
		// A user queue may have been created while waiting, or the wait may
		// not have established that the object is idle.
		obj.closing = false
		fd.detachHandleLocked(obj)
		fd.mu.Unlock()
		return c.finish(0, 0, args)
	}
	n, errno := c.host(args)
	if errno != 0 {
		// The handle (and the pinned pages) remain.
		obj.closing = false
		fd.mu.Unlock()
		return c.finish(n, errno, args)
	}
	delete(fd.gemHandles, handle)
	fd.removeMMapTokens(handle)
	fd.mu.Unlock()
	if outcome == userptrWaitIdle {
		if obj.mirror != nil {
			obj.mirror.Release(c.ctx)
		}
		fd.amdp.releaseUserptrBytes(obj.pinnedBytes)
	} else {
		fd.amdp.quarantineMirror(obj.mirror, obj.pinnedBytes)
		c.ctx.Warningf("amdproxy: userptr GEM handle %d closed without becoming idle (wait %v, status %d); quarantining %d pinned bytes", handle, waitErrno, status, obj.pinnedBytes)
	}
	return c.finish(n, 0, args)
}

// gemChangeHandle implements DRM_IOCTL_GEM_CHANGE_HANDLE.
func (c *drmIoctl) gemChangeHandle() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMGEMChangeHandle](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.NewHandle == 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	fd := c.fd
	fd.mu.Lock()
	obj, ok := fd.gemLocked(args.Handle)
	if !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	if obj.inFlight > 0 {
		// A GEM_VA or CS in progress may not have resolved the handle on
		// the host yet; renaming it now would make that ioctl fail, or
		// resolve another object that takes the old number.
		fd.mu.Unlock()
		return c.finishErr(linuxerr.EBUSY, args)
	}
	if args.NewHandle == args.Handle {
		fd.mu.Unlock()
		return c.finish(0, 0, args)
	}
	if _, exists := fd.gemHandles[args.NewHandle]; exists || fd.detachedHandles[args.NewHandle] != nil {
		// Never let the host replace a handle that the guest owns, or that
		// amdproxy still holds for a detached object.
		fd.mu.Unlock()
		return c.finishErr(linuxerr.EEXIST, args)
	}
	n, errno := c.host(args)
	if errno == 0 {
		delete(fd.gemHandles, args.Handle)
		obj.handle = args.NewHandle
		fd.gemHandles[args.NewHandle] = obj
		fd.updateMMapTokens(args.Handle, func(tok *drmMMapToken) { tok.handle = args.NewHandle })
	}
	fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// primeHandleToFD implements DRM_IOCTL_PRIME_HANDLE_TO_FD.
func (c *drmIoctl) primeHandleToFD() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMPrimeHandle](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.Flags&^(amdgpu.DRM_RDWR|amdgpu.DRM_CLOEXEC) != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	fd := c.fd
	fd.mu.Lock()
	obj, ok := fd.gemLocked(args.Handle)
	if !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	if obj.userptr {
		// Importers could keep accessing the pinned guest pages after the
		// handle is closed.
		fd.mu.Unlock()
		return c.finishErr(linuxerr.EPERM, args)
	}
	size, memType := obj.size, obj.memType
	guestFlags, guestFD := args.Flags, args.FD
	// The sentry never execs, but never leak host FDs regardless.
	args.Flags |= amdgpu.DRM_CLOEXEC
	n, errno := c.host(args)
	if errno == 0 {
		// The dma-buf maps the object with memType from now on.
		obj.aliased = true
	}
	fd.mu.Unlock()
	args.Flags = guestFlags
	if errno != 0 {
		args.FD = guestFD
		return c.finish(n, errno, args)
	}
	accMode := uint32(linux.O_RDONLY)
	if guestFlags&amdgpu.DRM_RDWR != 0 {
		accMode = linux.O_RDWR
	}
	// newDMABufFD closes the host FD on failure.
	newFD, rollback, err := newDMABufFD(c.ctx, c.env, c.amdp, args.FD, accMode, size, memType, guestFlags&amdgpu.DRM_CLOEXEC != 0)
	if err != nil {
		return 0, err
	}
	args.FD = newFD
	return c.finishInstalled(n, args, rollback)
}

// hostGEMCreateInfoLocked returns the creation parameters of GEM handle
// handle.
//
// +checklocks:fd.mu
func (fd *drmRenderFD) hostGEMCreateInfoLocked(handle uint32) (amdgpu.DRMAmdgpuGemCreateIn, unix.Errno) {
	ci := newStaging[amdgpu.DRMAmdgpuGemCreateIn](1)
	op := amdgpu.DRMAmdgpuGemOp{
		Handle: handle,
		Op:     amdgpu.AMDGPU_GEM_OP_GET_GEM_CREATE_INFO,
		Value:  stagingAddr(ci),
	}
	_, errno := fd.hostIoctl(amdgpu.DRM_IOCTL_AMDGPU_GEM_OP, &op)
	runtime.KeepAlive(ci)
	return ci[0], errno
}

// primeFDToHandle implements DRM_IOCTL_PRIME_FD_TO_HANDLE.
func (c *drmIoctl) primeFDToHandle() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMPrimeHandle](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	file := c.env.GetFile(args.FD)
	if file == nil {
		return c.finishErr(linuxerr.EBADF, args)
	}
	defer file.DecRef(c.ctx)
	dfd, ok := file.Impl().(*dmabufFD)
	if !ok || dfd.amdp != c.amdp {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	fd := c.fd
	guestFD := args.FD
	fd.mu.Lock()
	args.FD = dfd.hostFD
	n, errno := c.host(args)
	args.FD = guestFD
	if errno == 0 {
		// Importing a buffer object that already has a handle in this file
		// returns the existing handle (GEM handles are not refcounted), so
		// preserve its state. Either way, the dma-buf (and its other
		// importers) may map the object with its current memory type.
		if obj, ok := fd.gemHandles[args.Handle]; ok {
			obj.aliased = true
		} else if obj, ok := fd.detachedHandles[args.Handle]; ok && !obj.userptr {
			// The guest closed the handle while an ioctl in progress used
			// it, so the host still has it open and returned it again:
			// the guest owns it again (and it must no longer be closed on
			// the host when the ioctl completes). Userptr objects can not
			// be exported, so they are never imported.
			delete(fd.detachedHandles, args.Handle)
			obj.aliased = true
			fd.gemHandles[args.Handle] = obj
		} else {
			obj := &drmGEMObj{
				handle:  args.Handle,
				size:    dfd.size,
				memType: dfd.memType,
				aliased: true,
			}
			if obj.size == 0 {
				if ci, errno := fd.hostGEMCreateInfoLocked(args.Handle); errno == 0 {
					obj.size = ci.BOSize
					obj.domains = ci.Domains
					obj.flags = ci.DomainFlags
					obj.memType = drmGEMMemType(ci.Domains, ci.DomainFlags)
				} else {
					c.ctx.Debugf("amdproxy: querying imported GEM handle %d: %v", args.Handle, errno)
				}
			}
			fd.gemHandles[args.Handle] = obj
		}
	}
	fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// Syncobj ioctls.

// syncobjCreate implements DRM_IOCTL_SYNCOBJ_CREATE.
func (c *drmIoctl) syncobjCreate() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjCreate](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.Flags&^amdgpu.DRM_SYNCOBJ_CREATE_SIGNALED != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	c.fd.mu.Lock()
	n, errno := c.host(args)
	if errno == 0 {
		c.fd.syncobjs[args.Handle] = struct{}{}
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// syncobjDestroy implements DRM_IOCTL_SYNCOBJ_DESTROY.
func (c *drmIoctl) syncobjDestroy() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjDestroy](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.Pad != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	c.fd.mu.Lock()
	if _, ok := c.fd.syncobjs[args.Handle]; !ok {
		c.fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	n, errno := c.host(args)
	if errno == 0 {
		delete(c.fd.syncobjs, args.Handle)
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// syncobjHandleToFD implements DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD.
func (c *drmIoctl) syncobjHandleToFD() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjHandle](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	const (
		export   = amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_EXPORT_SYNC_FILE
		timeline = amdgpu.DRM_SYNCOBJ_HANDLE_TO_FD_FLAGS_TIMELINE
	)
	if args.Flags&^(export|timeline) != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	// A timeline point is only meaningful when exporting a sync_file, and
	// can only be passed in the extended (24-byte) struct.
	if args.Flags&timeline != 0 && (args.Flags&export == 0 || c.size < 24) {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guestFD := args.FD
	c.fd.mu.Lock()
	if _, ok := c.fd.syncobjs[args.Handle]; !ok {
		c.fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	n, errno := c.host(args)
	c.fd.mu.Unlock()
	if errno != 0 {
		args.FD = guestFD
		return c.finish(n, errno, args)
	}
	// Linux always creates both kinds of FD with O_CLOEXEC. Both
	// constructors close the host FD on failure.
	var newFD int32
	var rollback func()
	if args.Flags&export != 0 {
		newFD, rollback, err = newSyncFileFD(c.ctx, c.env, c.amdp, args.FD)
	} else {
		newFD, rollback, err = newSyncobjFD(c.ctx, c.env, c.amdp, args.FD, true /* cloexec */)
	}
	if err != nil {
		return 0, err
	}
	args.FD = newFD
	return c.finishInstalled(n, args, rollback)
}

// syncobjFDToHandle implements DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE.
func (c *drmIoctl) syncobjFDToHandle() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjHandle](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	const (
		importSF = amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_IMPORT_SYNC_FILE
		timeline = amdgpu.DRM_SYNCOBJ_FD_TO_HANDLE_FLAGS_TIMELINE
	)
	if args.Flags&^(importSF|timeline) != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if args.Flags&timeline != 0 && (args.Flags&importSF == 0 || c.size < 24) {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	file := c.env.GetFile(args.FD)
	if file == nil {
		return c.finishErr(linuxerr.EBADF, args)
	}
	defer file.DecRef(c.ctx)
	var hostFD int32
	if args.Flags&importSF != 0 {
		sff, ok := file.Impl().(*syncFileFD)
		if !ok || sff.amdp != c.amdp {
			return c.finishErr(linuxerr.EINVAL, args)
		}
		hostFD = sff.hostFD
	} else {
		sfd, ok := file.Impl().(*syncobjFD)
		if !ok || sfd.amdp != c.amdp {
			return c.finishErr(linuxerr.EINVAL, args)
		}
		hostFD = sfd.hostFD
	}
	guestFD := args.FD
	c.fd.mu.Lock()
	if args.Flags&importSF != 0 {
		// The sync_file's fence replaces the fence of an existing syncobj.
		if _, ok := c.fd.syncobjs[args.Handle]; !ok {
			c.fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
	}
	args.FD = hostFD
	n, errno := c.host(args)
	args.FD = guestFD
	if errno == 0 && args.Flags&importSF == 0 {
		c.fd.syncobjs[args.Handle] = struct{}{}
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// stageSyncobjHandles copies in and validates a guest array of count syncobj
// handles.
func (c *drmIoctl) stageSyncobjHandles(ptr amdgpu.P64, count uint32) ([]uint32, error) {
	if count == 0 || count > maxSyncobjCount {
		return nil, linuxerr.EINVAL
	}
	return c.copyInU32s(ptr.Addr(), int(count))
}

// syncobjArray implements DRM_IOCTL_SYNCOBJ_RESET and DRM_IOCTL_SYNCOBJ_SIGNAL.
func (c *drmIoctl) syncobjArray() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjArray](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.Pad != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guest := args.Handles
	handles, err := c.stageSyncobjHandles(guest, args.CountHandles)
	if err != nil {
		return c.finishErr(err, args)
	}
	c.fd.mu.Lock()
	if err := c.fd.checkSyncobjsLocked(handles); err != nil {
		c.fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	args.Handles = amdgpu.P64(stagingAddr(handles))
	n, errno := c.host(args)
	c.fd.mu.Unlock()
	runtime.KeepAlive(handles)
	args.Handles = guest
	return c.finish(n, errno, args)
}

// syncobjTimelineArray implements DRM_IOCTL_SYNCOBJ_QUERY and
// DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL.
func (c *drmIoctl) syncobjTimelineArray() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjTimelineArray](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	query := linux.IOC_NR(c.cmd) == linux.IOC_NR(amdgpu.DRM_IOCTL_SYNCOBJ_QUERY)
	validFlags := uint32(0)
	if query {
		validFlags = amdgpu.DRM_SYNCOBJ_QUERY_FLAGS_LAST_SUBMITTED
	}
	if args.Flags&^validFlags != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guestHandles, guestPoints := args.Handles, args.Points
	handles, err := c.stageSyncobjHandles(guestHandles, args.CountHandles)
	if err != nil {
		return c.finishErr(err, args)
	}
	var points []uint64
	if query {
		points = newStaging[uint64](len(handles))
	} else if points, err = c.copyInU64s(guestPoints.Addr(), len(handles)); err != nil {
		return 0, err
	}
	c.fd.mu.Lock()
	if err := c.fd.checkSyncobjsLocked(handles); err != nil {
		c.fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	args.Handles = amdgpu.P64(stagingAddr(handles))
	args.Points = amdgpu.P64(stagingAddr(points))
	n, errno := c.host(args)
	c.fd.mu.Unlock()
	runtime.KeepAlive(handles)
	runtime.KeepAlive(points)
	args.Handles, args.Points = guestHandles, guestPoints
	if errno == 0 && query {
		if _, err := primitive.CopyUint64SliceOut(c.cc, guestPoints.Addr(), points); err != nil {
			return 0, err
		}
	}
	return c.finish(n, errno, args)
}

// syncobjTransfer implements DRM_IOCTL_SYNCOBJ_TRANSFER.
func (c *drmIoctl) syncobjTransfer() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjTransfer](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	// drm_syncobj_transfer_ioctl() passes flags to drm_syncobj_find_fence(),
	// which only interprets WAIT_FOR_SUBMIT.
	if args.Pad != 0 || args.Flags&^amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_FOR_SUBMIT != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	c.fd.mu.Lock()
	if err := c.fd.checkSyncobjsLocked([]uint32{args.SrcHandle, args.DstHandle}); err != nil {
		c.fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	n, errno := c.host(args)
	c.fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// syncobjWaitFlags are the valid flags of DRM_IOCTL_SYNCOBJ_WAIT and
// DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT.
const syncobjWaitFlags = amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_ALL |
	amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_FOR_SUBMIT |
	amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_AVAILABLE |
	amdgpu.DRM_SYNCOBJ_WAIT_FLAGS_WAIT_DEADLINE

// waitSyncobjSliced implements the timeout of DRM syncobj waits, whose
// timeout_nsec is an absolute CLOCK_MONOTONIC time (with 0 meaning poll). The
// host wait can not observe signals delivered to the guest, so long waits are
// split into host waits of at most waitSliceNS, checking for interrupts in
// between. call performs one host wait with the given absolute timeout.
func (c *drmIoctl) waitSyncobjSliced(timeout int64, call func(deadline int64) (uintptr, unix.Errno)) (uintptr, unix.Errno, error) {
	for {
		now := c.amdp.hostOps.MonotonicNowNS()
		deadline, final := timeout, true
		if timeout > now && timeout-now > waitSliceNS {
			deadline, final = now+waitSliceNS, false
		}
		n, errno := call(deadline)
		if errno != unix.ETIME || final {
			return n, errno, nil
		}
		if c.env.Interrupted() {
			return 0, 0, linuxerr.ERESTARTSYS
		}
	}
}

// syncobjWait implements DRM_IOCTL_SYNCOBJ_WAIT.
func (c *drmIoctl) syncobjWait() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjWait](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.Flags&^syncobjWaitFlags != 0 || args.Pad != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guestHandles, guestTimeout := args.Handles, args.TimeoutNsec
	handles, err := c.stageSyncobjHandles(guestHandles, args.CountHandles)
	if err != nil {
		return c.finishErr(err, args)
	}
	c.fd.mu.Lock()
	err = c.fd.checkSyncobjsLocked(handles)
	c.fd.mu.Unlock()
	if err != nil {
		return c.finishErr(err, args)
	}
	args.Handles = amdgpu.P64(stagingAddr(handles))
	n, errno, err := c.waitSyncobjSliced(guestTimeout, func(deadline int64) (uintptr, unix.Errno) {
		args.TimeoutNsec = deadline
		return c.host(args)
	})
	runtime.KeepAlive(handles)
	args.Handles, args.TimeoutNsec = guestHandles, guestTimeout
	if err != nil {
		return 0, err
	}
	return c.finish(n, errno, args)
}

// syncobjTimelineWait implements DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT.
func (c *drmIoctl) syncobjTimelineWait() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMSyncobjTimelineWait](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.Flags&^syncobjWaitFlags != 0 || args.Pad != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guestHandles, guestPoints, guestTimeout := args.Handles, args.Points, args.TimeoutNsec
	handles, err := c.stageSyncobjHandles(guestHandles, args.CountHandles)
	if err != nil {
		return c.finishErr(err, args)
	}
	points, err := c.copyInU64s(guestPoints.Addr(), len(handles))
	if err != nil {
		return 0, err
	}
	c.fd.mu.Lock()
	err = c.fd.checkSyncobjsLocked(handles)
	c.fd.mu.Unlock()
	if err != nil {
		return c.finishErr(err, args)
	}
	args.Handles = amdgpu.P64(stagingAddr(handles))
	args.Points = amdgpu.P64(stagingAddr(points))
	n, errno, err := c.waitSyncobjSliced(guestTimeout, func(deadline int64) (uintptr, unix.Errno) {
		args.TimeoutNsec = deadline
		return c.host(args)
	})
	runtime.KeepAlive(handles)
	runtime.KeepAlive(points)
	args.Handles, args.Points, args.TimeoutNsec = guestHandles, guestPoints, guestTimeout
	if err != nil {
		return 0, err
	}
	return c.finish(n, errno, args)
}

// amdgpu ioctls.

// alwaysAllowedInfoQueries are the AMDGPU_INFO queries that only report
// device properties and the caller's own usage.
var alwaysAllowedInfoQueries = map[uint32]struct{}{
	amdgpu.AMDGPU_INFO_ACCEL_WORKING:            {},
	amdgpu.AMDGPU_INFO_HW_IP_INFO:               {},
	amdgpu.AMDGPU_INFO_HW_IP_COUNT:              {},
	amdgpu.AMDGPU_INFO_TIMESTAMP:                {},
	amdgpu.AMDGPU_INFO_FW_VERSION:               {},
	amdgpu.AMDGPU_INFO_NUM_BYTES_MOVED:          {},
	amdgpu.AMDGPU_INFO_VRAM_USAGE:               {},
	amdgpu.AMDGPU_INFO_GTT_USAGE:                {},
	amdgpu.AMDGPU_INFO_GDS_CONFIG:               {},
	amdgpu.AMDGPU_INFO_VRAM_GTT:                 {},
	amdgpu.AMDGPU_INFO_DEV_INFO:                 {},
	amdgpu.AMDGPU_INFO_VIS_VRAM_USAGE:           {},
	amdgpu.AMDGPU_INFO_NUM_EVICTIONS:            {},
	amdgpu.AMDGPU_INFO_MEMORY:                   {},
	amdgpu.AMDGPU_INFO_NUM_HANDLES:              {},
	amdgpu.AMDGPU_INFO_NUM_VRAM_CPU_PAGE_FAULTS: {},
	amdgpu.AMDGPU_INFO_VRAM_LOST_COUNTER:        {},
	amdgpu.AMDGPU_INFO_RAS_ENABLED_FEATURES:     {},
	amdgpu.AMDGPU_INFO_MAX_IBS:                  {},
	amdgpu.AMDGPU_INFO_GPUVM_FAULT:              {},
}

// checkInfoQuery returns an error if the guest may not issue AMDGPU_INFO
// query args.Query.
func (c *drmIoctl) checkInfoQuery(args *amdgpu.DRMAmdgpuInfo) error {
	if _, ok := alwaysAllowedInfoQueries[args.Query]; ok {
		return nil
	}
	switch args.Query {
	case amdgpu.AMDGPU_INFO_SENSOR:
		return c.requireCaps(amdconf.CapUtility | amdconf.CapGraphics | amdconf.CapProfiling)
	case amdgpu.AMDGPU_INFO_VIDEO_CAPS:
		if err := c.requireCaps(amdconf.CapVideo | amdconf.CapGraphics | amdconf.CapUtility); err != nil {
			return err
		}
		switch args.VideoCap().Type {
		case amdgpu.AMDGPU_INFO_VIDEO_CAPS_DECODE, amdgpu.AMDGPU_INFO_VIDEO_CAPS_ENCODE:
			return nil
		default:
			return linuxerr.EINVAL
		}
	case amdgpu.AMDGPU_INFO_UQ_FW_AREAS:
		if !c.fd.gpu.HasUserQ {
			return linuxerr.EOPNOTSUPP
		}
		if err := c.requireCaps(amdconf.CapCompute | amdconf.CapGraphics); err != nil {
			return err
		}
		switch args.QueryHWIP().Type {
		case amdgpu.AMDGPU_HW_IP_GFX, amdgpu.AMDGPU_HW_IP_COMPUTE, amdgpu.AMDGPU_HW_IP_DMA:
			return nil
		default:
			return linuxerr.EINVAL
		}
	case amdgpu.AMDGPU_INFO_CRTC_FROM_ID, amdgpu.AMDGPU_INFO_VCE_CLOCK_TABLE:
		// KMS and VCE (pre-VCN) only.
		return linuxerr.EOPNOTSUPP
	case amdgpu.AMDGPU_INFO_READ_MMR_REG, amdgpu.AMDGPU_INFO_VBIOS:
		// Raw register and firmware image access.
		return linuxerr.EPERM
	default:
		return linuxerr.EINVAL
	}
}

// zeroRange zeroes the bytes of buf in [off, off+n).
func zeroRange(buf []byte, off, n int) {
	for i := off; i < off+n && i < len(buf); i++ {
		buf[i] = 0
	}
}

// info implements DRM_IOCTL_AMDGPU_INFO.
func (c *drmIoctl) info() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMAmdgpuInfo](c)
	if err != nil {
		return 0, err
	}
	if args.ReturnSize > maxInfoReturnSize {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	// libdrm requests GB_ADDR_CONFIG during device discovery. KFD already
	// exposes this layout for the selected GPU. Never forward a register read.
	if args.Query == amdgpu.AMDGPU_INFO_READ_MMR_REG && args.Data == [4]uint32{0x263e, 1, 0xffffffff, 0} &&
		args.ReturnSize == 4 && c.fd.hasCaps(amdconf.CapCompute) && c.fd.gpu.GBAddrConfig != 0 {
		var result [4]byte
		hostarch.ByteOrder.PutUint32(result[:], c.fd.gpu.GBAddrConfig)
		_, err := c.cc.CopyOutBytes(args.ReturnPointer.Addr(), result[:])
		return 0, err
	}
	if err := c.checkInfoQuery(args); err != nil {
		return c.finishErr(err, args)
	}
	guest := args.ReturnPointer
	var buf []byte
	if args.ReturnSize != 0 {
		// The host writes at most return_size bytes (often fewer); start
		// from the guest's buffer so that the bytes the host does not write
		// are copied back unchanged.
		buf = newStaging[byte](int(args.ReturnSize))
		if _, err := c.cc.CopyInBytes(guest.Addr(), buf); err != nil {
			return 0, err
		}
	}
	args.ReturnPointer = amdgpu.P64(stagingAddr(buf))
	n, errno := c.host(args)
	runtime.KeepAlive(buf)
	args.ReturnPointer = guest
	if errno == 0 && len(buf) != 0 {
		if !c.fd.gpu.HasUserQ {
			// Don't advertise user queues that amdproxy does not support
			// on this GPU.
			switch args.Query {
			case amdgpu.AMDGPU_INFO_DEV_INFO:
				zeroRange(buf, devInfoUserqIPMaskOffset, 4)
			case amdgpu.AMDGPU_INFO_HW_IP_INFO:
				zeroRange(buf, hwIPInfoUserqSlotsOffset, 4)
			}
		}
		if _, err := c.cc.CopyOutBytes(guest.Addr(), buf); err != nil {
			return 0, err
		}
	}
	return c.finish(n, errno, args)
}

// gemCreateDomains are the AMDGPU_GEM_DOMAIN_* bits that guests may request.
const gemCreateDomains = amdgpu.AMDGPU_GEM_DOMAIN_CPU |
	amdgpu.AMDGPU_GEM_DOMAIN_GTT |
	amdgpu.AMDGPU_GEM_DOMAIN_VRAM |
	amdgpu.AMDGPU_GEM_DOMAIN_GDS |
	amdgpu.AMDGPU_GEM_DOMAIN_GWS |
	amdgpu.AMDGPU_GEM_DOMAIN_OA |
	amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL |
	amdgpu.AMDGPU_GEM_DOMAIN_MMIO_REMAP

// gemCreateFlags are the AMDGPU_GEM_CREATE_* bits known to amdproxy.
const gemCreateFlags = amdgpu.AMDGPU_GEM_CREATE_CPU_ACCESS_REQUIRED |
	amdgpu.AMDGPU_GEM_CREATE_NO_CPU_ACCESS |
	amdgpu.AMDGPU_GEM_CREATE_CPU_GTT_USWC |
	amdgpu.AMDGPU_GEM_CREATE_VRAM_CLEARED |
	amdgpu.AMDGPU_GEM_CREATE_VRAM_CONTIGUOUS |
	amdgpu.AMDGPU_GEM_CREATE_VM_ALWAYS_VALID |
	amdgpu.AMDGPU_GEM_CREATE_EXPLICIT_SYNC |
	amdgpu.AMDGPU_GEM_CREATE_CP_MQD_GFX9 |
	amdgpu.AMDGPU_GEM_CREATE_VRAM_WIPE_ON_RELEASE |
	amdgpu.AMDGPU_GEM_CREATE_ENCRYPTED |
	amdgpu.AMDGPU_GEM_CREATE_PREEMPTIBLE |
	amdgpu.AMDGPU_GEM_CREATE_DISCARDABLE |
	amdgpu.AMDGPU_GEM_CREATE_COHERENT |
	amdgpu.AMDGPU_GEM_CREATE_UNCACHED |
	amdgpu.AMDGPU_GEM_CREATE_EXT_COHERENT |
	amdgpu.AMDGPU_GEM_CREATE_GFX12_DCC

// checkGEMDomains validates guest-requested placement domains.
func (c *drmIoctl) checkGEMDomains(domains uint64) error {
	if domains == 0 || domains&^gemCreateDomains != 0 {
		return linuxerr.EINVAL
	}
	if domains&amdgpu.AMDGPU_GEM_DOMAIN_DOORBELL != 0 && !c.fd.gpu.HasUserQ {
		// Doorbell BOs are only used by user queues.
		return linuxerr.EOPNOTSUPP
	}
	return nil
}

// gemCreate implements DRM_IOCTL_AMDGPU_GEM_CREATE.
func (c *drmIoctl) gemCreate() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuGemCreate](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	in := *args.In()
	if in.BOSize == 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if err := c.checkGEMDomains(in.Domains); err != nil {
		return c.finishErr(err, args)
	}
	if in.DomainFlags&^gemCreateFlags != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if in.DomainFlags&amdgpu.AMDGPU_GEM_CREATE_ENCRYPTED != 0 {
		// Trusted memory zone buffers are for protected content.
		return c.finishErr(linuxerr.EPERM, args)
	}
	c.fd.mu.Lock()
	n, errno := c.host(args)
	if errno == 0 {
		handle := args.Out().Handle
		c.fd.gemHandles[handle] = &drmGEMObj{
			handle:  handle,
			size:    in.BOSize,
			domains: in.Domains,
			flags:   in.DomainFlags,
			memType: drmGEMMemType(in.Domains, in.DomainFlags),
		}
	}
	c.fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// gemMmap implements DRM_IOCTL_AMDGPU_GEM_MMAP.
func (c *drmIoctl) gemMmap() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuGemMmap](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	handle := args.In().Handle
	fd := c.fd
	fd.mu.Lock()
	obj, ok := fd.gemLocked(handle)
	if !ok {
		fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	if obj.userptr {
		// Like amdgpu_mode_dumb_mmap(); the guest already maps the memory.
		fd.mu.Unlock()
		return c.finishErr(linuxerr.EPERM, args)
	}
	n, errno := c.host(args)
	if errno == 0 {
		size, ok := hostarch.Addr(obj.size).RoundUp()
		if ok && size != 0 {
			fd.addMMapToken(&drmMMapToken{
				offset:  args.Out().AddrPtr,
				size:    uint64(size),
				memType: obj.memType,
				handle:  obj.handle,
			})
			// Guest mappings with memType may exist from now on.
			obj.mmapAuthorized = true
		}
	}
	fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// gemUserptrFlags are the valid AMDGPU_GEM_USERPTR_* flags.
const gemUserptrFlags = amdgpu.AMDGPU_GEM_USERPTR_READONLY |
	amdgpu.AMDGPU_GEM_USERPTR_ANONONLY |
	amdgpu.AMDGPU_GEM_USERPTR_VALIDATE |
	amdgpu.AMDGPU_GEM_USERPTR_REGISTER

// gemUserptr implements DRM_IOCTL_AMDGPU_GEM_USERPTR. The guest's pages are
// pinned and mirrored into the sentry's address space, and the host buffer
// object is created from the mirror.
func (c *drmIoctl) gemUserptr() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMAmdgpuGemUserptr](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	ps := uint64(hostarch.PageSize)
	if args.Addr == 0 || uint64(args.Addr)%ps != 0 || args.Size == 0 || args.Size%ps != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if args.Flags&^gemUserptrFlags != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	guestAddr := args.Addr
	appAR, err := mirrorAlignedRange(uint64(guestAddr), args.Size)
	if err != nil {
		return c.finishErr(err, args)
	}
	pinnedBytes := uint64(appAR.Length())
	c.fd.mu.Lock()
	if c.fd.kfdVMAcquired || c.fd.kfdVMAcquiring > 0 {
		c.fd.mu.Unlock()
		return c.finishErr(linuxerr.EBUSY, args)
	}
	hasDetached := len(c.fd.detachedHandles) != 0
	c.fd.mu.Unlock()
	if hasDetached {
		c.fd.reapDetachedHandles(c.ctx, c.env, true /* pollOnly */)
	}
	if err := c.amdp.reserveUserptrBytes(pinnedBytes); err != nil {
		return c.finishErr(err, args)
	}
	cu := cleanup.Make(func() { c.amdp.releaseUserptrBytes(pinnedBytes) })
	defer cu.Clean()
	writable := args.Flags&amdgpu.AMDGPU_GEM_USERPTR_READONLY == 0
	mp, sentryVA, err := c.env.MirrorGuestPages(uint64(guestAddr), args.Size, writable)
	if err != nil {
		return c.finishErr(err, args)
	}
	c.fd.mu.Lock()
	if c.fd.kfdVMAcquired || c.fd.kfdVMAcquiring > 0 {
		c.fd.mu.Unlock()
		mp.Release(c.ctx)
		return c.finishErr(linuxerr.EBUSY, args)
	}
	args.Addr = amdgpu.P64(sentryVA)
	n, errno := c.host(args)
	// Never reveal the sentry address to the guest.
	args.Addr = guestAddr
	if errno != 0 {
		c.fd.mu.Unlock()
		mp.Release(c.ctx)
		return c.finish(n, errno, args)
	}
	c.fd.gemHandles[args.Handle] = &drmGEMObj{
		handle:      args.Handle,
		size:        args.Size,
		domains:     amdgpu.AMDGPU_GEM_DOMAIN_CPU,
		flags:       uint64(args.Flags),
		memType:     hostarch.MemoryTypeWriteBack,
		userptr:     true,
		mirror:      mp,
		pinnedBytes: pinnedBytes,
	}
	cu.Release()
	c.fd.mu.Unlock()
	return c.finish(n, 0, args)
}

// waitAmdgpuSliced implements the timeout of amdgpu wait ioctls
// (GEM_WAIT_IDLE, WAIT_CS and WAIT_FENCES), which is an absolute
// CLOCK_MONOTONIC time in nanoseconds (amdgpu_gem_timeout()): 0 polls, and
// values that are negative as int64 (e.g. AMDGPU_TIMEOUT_INFINITE) wait
// forever. These ioctls report timeouts in their output status rather than
// as errors. Long waits are split into host waits of at most waitSliceNS,
// checking for interrupts in between; call performs one host wait with the
// given deadline and returns done if the wait completed.
func (c *drmIoctl) waitAmdgpuSliced(timeout uint64, call func(deadline uint64) (n uintptr, errno unix.Errno, done bool)) (uintptr, unix.Errno, error) {
	infinite := int64(timeout) < 0
	slice := uint64(waitSliceNS)
	for {
		now := uint64(c.amdp.hostOps.MonotonicNowNS())
		deadline, final := timeout, true
		if timeout != 0 && (infinite || (timeout > now && timeout-now > slice)) {
			deadline, final = now+slice, false
		}
		n, errno, done := call(deadline)
		if errno != 0 || done || final {
			return n, errno, nil
		}
		if c.env.Interrupted() {
			return 0, 0, linuxerr.ERESTARTSYS
		}
	}
}

// gemWaitIdle implements DRM_IOCTL_AMDGPU_GEM_WAIT_IDLE.
func (c *drmIoctl) gemWaitIdle() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuGemWaitIdle](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	origIn := *args.In()
	c.fd.mu.Lock()
	_, ok := c.fd.gemLocked(origIn.Handle)
	c.fd.mu.Unlock()
	if !ok {
		return c.finishErr(linuxerr.ENOENT, args)
	}
	n, errno, err := c.waitAmdgpuSliced(origIn.Timeout, func(deadline uint64) (uintptr, unix.Errno, bool) {
		// in and out share the union, so rebuild in for every slice.
		*args = amdgpu.UnionDRMAmdgpuGemWaitIdle{}
		*args.In() = origIn
		args.In().Timeout = deadline
		n, errno := c.host(args)
		return n, errno, args.Out().Status == 0
	})
	if err != nil {
		return 0, err
	}
	if errno != 0 {
		// The host does not write out on failure; never return the
		// sentry's slice deadline (in.timeout does not overlap out).
		args.In().Timeout = origIn.Timeout
		return c.finish(n, errno, args)
	}
	// Like Linux, return only out (zeroing the rest of the union).
	out := *args.Out()
	*args = amdgpu.UnionDRMAmdgpuGemWaitIdle{}
	*args.Out() = out
	return c.finish(n, errno, args)
}

// waitCS implements DRM_IOCTL_AMDGPU_WAIT_CS.
func (c *drmIoctl) waitCS() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuWaitCS](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	origIn := *args.In()
	c.fd.mu.Lock()
	err = c.fd.checkCtxsLocked([]uint32{origIn.CtxID})
	c.fd.mu.Unlock()
	if err != nil {
		return c.finishErr(err, args)
	}
	n, errno, err := c.waitAmdgpuSliced(origIn.Timeout, func(deadline uint64) (uintptr, unix.Errno, bool) {
		*args = amdgpu.UnionDRMAmdgpuWaitCS{}
		*args.In() = origIn
		args.In().Timeout = deadline
		n, errno := c.host(args)
		// status is 1 if the wait timed out.
		return n, errno, args.Out().Status == 0
	})
	if err != nil {
		return 0, err
	}
	if errno != 0 {
		// As for GEM_WAIT_IDLE (in.timeout does not overlap out.status).
		args.In().Timeout = origIn.Timeout
		return c.finish(n, errno, args)
	}
	out := *args.Out()
	*args = amdgpu.UnionDRMAmdgpuWaitCS{}
	*args.Out() = out
	return c.finish(n, errno, args)
}

// waitFences implements DRM_IOCTL_AMDGPU_WAIT_FENCES.
func (c *drmIoctl) waitFences() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuWaitFences](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	origIn := *args.In()
	if origIn.FenceCount == 0 || origIn.FenceCount > maxWaitFences {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	fences := newStaging[amdgpu.DRMAmdgpuFence](int(origIn.FenceCount))
	if _, err := amdgpu.CopyDRMAmdgpuFenceSliceIn(c.cc, origIn.Fences.Addr(), fences); err != nil {
		return 0, err
	}
	ctxIDs := make([]uint32, len(fences))
	for i := range fences {
		ctxIDs[i] = fences[i].CtxID
	}
	c.fd.mu.Lock()
	err = c.fd.checkCtxsLocked(ctxIDs)
	c.fd.mu.Unlock()
	if err != nil {
		return c.finishErr(err, args)
	}
	n, errno, err := c.waitAmdgpuSliced(origIn.TimeoutNS, func(deadline uint64) (uintptr, unix.Errno, bool) {
		*args = amdgpu.UnionDRMAmdgpuWaitFences{}
		*args.In() = origIn
		args.In().Fences = amdgpu.P64(stagingAddr(fences))
		args.In().TimeoutNS = deadline
		n, errno := c.host(args)
		// Unlike the other waits, status is 1 if the fences signaled.
		return n, errno, args.Out().Status != 0
	})
	runtime.KeepAlive(fences)
	if err != nil {
		return 0, err
	}
	if errno != 0 {
		// in.fences (which out overlays) holds the staged fences pointer;
		// never return it, nor the sentry's slice deadline.
		args.In().Fences = origIn.Fences
		args.In().TimeoutNS = origIn.TimeoutNS
		return c.finish(n, errno, args)
	}
	// out overlays the staged fences pointer; never return anything else.
	out := *args.Out()
	*args = amdgpu.UnionDRMAmdgpuWaitFences{}
	*args.Out() = out
	return c.finish(n, errno, args)
}

// gemVAFlags are the valid DRM_IOCTL_AMDGPU_GEM_VA flags.
const gemVAFlags = amdgpu.AMDGPU_VM_DELAY_UPDATE |
	amdgpu.AMDGPU_VM_PAGE_READABLE |
	amdgpu.AMDGPU_VM_PAGE_WRITEABLE |
	amdgpu.AMDGPU_VM_PAGE_EXECUTABLE |
	amdgpu.AMDGPU_VM_PAGE_PRT |
	amdgpu.AMDGPU_VM_MTYPE_MASK |
	amdgpu.AMDGPU_VM_PAGE_NOALLOC

// gemVA implements DRM_IOCTL_AMDGPU_GEM_VA.
func (c *drmIoctl) gemVA() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMAmdgpuGemVA](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	switch args.Operation {
	case amdgpu.AMDGPU_VA_OP_MAP, amdgpu.AMDGPU_VA_OP_UNMAP, amdgpu.AMDGPU_VA_OP_CLEAR, amdgpu.AMDGPU_VA_OP_REPLACE:
	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if args.Flags&^gemVAFlags != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	if args.OffsetInBO+args.MapSize < args.OffsetInBO {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	// Linux's amdgpu_gem_va_ioctl() ignores the handle for
	// AMDGPU_VA_OP_CLEAR and PRT mappings.
	needHandle := args.Operation != amdgpu.AMDGPU_VA_OP_CLEAR && args.Flags&amdgpu.AMDGPU_VM_PAGE_PRT == 0
	guestFences := args.InputFenceSyncobjHandles
	var fences []uint32
	var syncobjs []uint32
	// The timeline syncobj output and input fences only exist in the
	// extended (64-byte) struct; they are zero in older (40-byte) structs,
	// which copyIn zero-extends.
	if args.VMTimelineSyncobjOut != 0 {
		syncobjs = append(syncobjs, args.VMTimelineSyncobjOut)
	}
	if args.NumSyncobjHandles != 0 {
		if args.NumSyncobjHandles > maxSyncobjCount {
			return c.finishErr(linuxerr.EINVAL, args)
		}
		if fences, err = c.copyInU32s(guestFences.Addr(), int(args.NumSyncobjHandles)); err != nil {
			return 0, err
		}
		syncobjs = append(syncobjs, fences...)
	}
	fd := c.fd
	fd.mu.Lock()
	var objs []*drmGEMObj
	if needHandle {
		obj, ok := fd.gemLocked(args.Handle)
		if !ok {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
		objs = append(objs, obj)
	}
	if err := fd.checkSyncobjsLocked(syncobjs); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	// The host waits for the input fences (uninterruptibly); signaling them
	// may require other ioctls on fd, so fd.mu must not be held meanwhile.
	// The object can not be released, and its handle can not be renamed or
	// reused, while the ioctl is in progress.
	fd.beginOpLocked(objs, nil)
	fd.mu.Unlock()
	args.InputFenceSyncobjHandles = amdgpu.P64(stagingAddr(fences))
	n, errno := c.host(args)
	runtime.KeepAlive(fences)
	args.InputFenceSyncobjHandles = guestFences
	fd.endOp(c.ctx, c.env, objs, nil)
	return c.finish(n, errno, args)
}

// gemMetadata implements DRM_IOCTL_AMDGPU_GEM_METADATA.
func (c *drmIoctl) gemMetadata() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMAmdgpuGemMetadata](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	switch args.Op {
	case amdgpu.AMDGPU_GEM_METADATA_OP_GET_METADATA:
	case amdgpu.AMDGPU_GEM_METADATA_OP_SET_METADATA:
		if args.Data.DataSizeBytes > uint32(len(args.Data.Data)*4) {
			return c.finishErr(linuxerr.EINVAL, args)
		}
	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
	c.fd.mu.Lock()
	if _, ok := c.fd.gemLocked(args.Handle); !ok {
		c.fd.mu.Unlock()
		return c.finishErr(linuxerr.ENOENT, args)
	}
	n, errno := c.host(args)
	c.fd.mu.Unlock()
	return c.finish(n, errno, args)
}

// gemOp implements DRM_IOCTL_AMDGPU_GEM_OP.
func (c *drmIoctl) gemOp() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMAmdgpuGemOp](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	fd := c.fd
	switch args.Op {
	case amdgpu.AMDGPU_GEM_OP_GET_GEM_CREATE_INFO:
		if args.Value == 0 {
			return c.finishErr(linuxerr.EFAULT, args)
		}
		guestVal := args.Value
		ci := newStaging[amdgpu.DRMAmdgpuGemCreateIn](1)
		fd.mu.Lock()
		if _, ok := fd.gemLocked(args.Handle); !ok {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
		args.Value = stagingAddr(ci)
		n, errno := c.host(args)
		fd.mu.Unlock()
		runtime.KeepAlive(ci)
		args.Value = guestVal
		if errno == 0 {
			if _, err := ci[0].CopyOut(c.cc, hostarch.Addr(guestVal)); err != nil {
				return 0, err
			}
		}
		return c.finish(n, errno, args)

	case amdgpu.AMDGPU_GEM_OP_SET_PLACEMENT:
		domains := args.Value
		if err := c.checkGEMDomains(domains); err != nil {
			return c.finishErr(err, args)
		}
		fd.mu.Lock()
		obj, ok := fd.gemLocked(args.Handle)
		if !ok {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
		// Existing guest mappings (through this FD, or dma-bufs that this
		// handle was exported to or imported from) keep the memory type
		// with which they were established, and
		// mapping one buffer object with conflicting cache attributes must
		// be avoided. Linux only changes the preferred and allowed domains
		// here, which does not establish where (and thus with which memory
		// type) the object currently resides, so refuse changes of the
		// memory type once the object may be mapped.
		newMemType := drmGEMMemType(domains, obj.flags)
		if newMemType != obj.memType && (obj.mmapAuthorized || obj.aliased) {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.EBUSY, args)
		}
		n, errno := c.host(args)
		if errno == 0 {
			obj.domains = domains
			obj.memType = newMemType
			fd.updateMMapTokens(obj.handle, func(tok *drmMMapToken) { tok.memType = newMemType })
		}
		fd.mu.Unlock()
		return c.finish(n, errno, args)

	case amdgpu.AMDGPU_GEM_OP_GET_MAPPING_INFO:
		if c.size < 24 {
			// num_entries does not exist in the old struct.
			return c.finishErr(linuxerr.EINVAL, args)
		}
		if args.NumEntries > maxGemVMEntries {
			return c.finishErr(linuxerr.EINVAL, args)
		}
		guestVal := args.Value
		var entries []amdgpu.DRMAmdgpuGemVMEntry
		if args.NumEntries != 0 {
			if guestVal == 0 {
				return c.finishErr(linuxerr.EFAULT, args)
			}
			entries = newStaging[amdgpu.DRMAmdgpuGemVMEntry](int(args.NumEntries))
		}
		fd.mu.Lock()
		if _, ok := fd.gemLocked(args.Handle); !ok {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
		args.Value = stagingAddr(entries)
		n, errno := c.host(args)
		fd.mu.Unlock()
		runtime.KeepAlive(entries)
		args.Value = guestVal
		// The host reports the number of mappings, but only copies them if
		// they all fit.
		if errno == 0 && args.NumEntries != 0 && args.NumEntries <= uint32(len(entries)) {
			if _, err := amdgpu.CopyDRMAmdgpuGemVMEntrySliceOut(c.cc, hostarch.Addr(guestVal), entries[:args.NumEntries]); err != nil {
				return 0, err
			}
		}
		return c.finish(n, errno, args)

	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
}

// gemListHandles implements DRM_IOCTL_AMDGPU_GEM_LIST_HANDLES. The host
// lists every handle of the host DRM file, which may include handles that
// the guest does not own (e.g. created by KFD on a render FD bound by
// AMDKFD_IOC_ACQUIRE_VM), so amdproxy fetches the full list and filters it.
func (c *drmIoctl) gemListHandles() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.DRMAmdgpuGemListHandles](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	if args.NumEntries > maxGemListHandles {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	fd := c.fd
	fd.mu.Lock()
	var entries []amdgpu.DRMAmdgpuGemListHandlesEntry
	var n uintptr
	for attempt := 0; ; attempt++ {
		// Query the number of host handles, then fetch them.
		query := amdgpu.DRMAmdgpuGemListHandles{NumEntries: uint32(len(entries))}
		query.Entries = amdgpu.P64(stagingAddr(entries))
		var errno unix.Errno
		n, errno = c.host(&query)
		runtime.KeepAlive(entries)
		if errno != 0 {
			fd.mu.Unlock()
			// The guest's arguments were not passed to the host.
			return c.finish(n, errno, args)
		}
		if query.NumEntries <= uint32(len(entries)) {
			entries = entries[:query.NumEntries]
			break
		}
		if query.NumEntries > maxGemListHandles || attempt == 3 {
			fd.mu.Unlock()
			c.ctx.Warningf("amdproxy: host reports %d GEM handles", query.NumEntries)
			return c.finishErr(linuxerr.EINVAL, args)
		}
		entries = newStaging[amdgpu.DRMAmdgpuGemListHandlesEntry](int(query.NumEntries))
	}
	owned := make([]amdgpu.DRMAmdgpuGemListHandlesEntry, 0, len(entries))
	for _, e := range entries {
		if _, ok := fd.gemLocked(e.GemHandle); ok {
			owned = append(owned, e)
		}
	}
	fd.mu.Unlock()
	// Like amdgpu_gem_list_handles_ioctl(), only copy entries if they all
	// fit, and always report the number of handles.
	if len(owned) != 0 && len(owned) <= int(args.NumEntries) {
		if _, err := amdgpu.CopyDRMAmdgpuGemListHandlesEntrySliceOut(c.cc, args.Entries.Addr(), owned); err != nil {
			return 0, err
		}
	}
	args.NumEntries = uint32(len(owned))
	return c.finish(n, 0, args)
}

// ctxOp implements DRM_IOCTL_AMDGPU_CTX.
func (c *drmIoctl) ctxOp() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuCtx](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	in := *args.In()
	fd := c.fd
	switch in.Op {
	case amdgpu.AMDGPU_CTX_OP_ALLOC_CTX:
		if in.Flags != 0 || in.Priority < amdgpu.AMDGPU_CTX_PRIORITY_UNSET {
			return c.finishErr(linuxerr.EINVAL, args)
		}
		if in.Priority > amdgpu.AMDGPU_CTX_PRIORITY_NORMAL {
			// High priority contexts can preempt other tenants' work;
			// Linux requires CAP_SYS_NICE or DRM master.
			return c.finishErr(linuxerr.EACCES, args)
		}
		fd.mu.Lock()
		n, errno := c.host(args)
		if errno == 0 {
			fd.ctxs[args.Out().Alloc().CtxID] = struct{}{}
		}
		fd.mu.Unlock()
		return c.finish(n, errno, args)

	case amdgpu.AMDGPU_CTX_OP_FREE_CTX:
		fd.mu.Lock()
		if err := fd.checkCtxsLocked([]uint32{in.CtxID}); err != nil {
			fd.mu.Unlock()
			return c.finishErr(err, args)
		}
		n, errno := c.host(args)
		if errno == 0 {
			delete(fd.ctxs, in.CtxID)
		}
		fd.mu.Unlock()
		return c.finish(n, errno, args)

	case amdgpu.AMDGPU_CTX_OP_QUERY_STATE, amdgpu.AMDGPU_CTX_OP_QUERY_STATE2, amdgpu.AMDGPU_CTX_OP_GET_STABLE_PSTATE,
		amdgpu.AMDGPU_CTX_OP_SET_STABLE_PSTATE:
		if in.Op == amdgpu.AMDGPU_CTX_OP_SET_STABLE_PSTATE {
			// Stable pstates pin device-wide clocks.
			if err := c.requireCaps(amdconf.CapProfiling); err != nil {
				return c.finishErr(err, args)
			}
			if in.Flags&^amdgpu.AMDGPU_CTX_STABLE_PSTATE_FLAGS_MASK != 0 || in.Flags > amdgpu.AMDGPU_CTX_STABLE_PSTATE_PEAK {
				return c.finishErr(linuxerr.EINVAL, args)
			}
		}
		fd.mu.Lock()
		if err := fd.checkCtxsLocked([]uint32{in.CtxID}); err != nil {
			fd.mu.Unlock()
			return c.finishErr(err, args)
		}
		n, errno := c.host(args)
		fd.mu.Unlock()
		return c.finish(n, errno, args)

	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
}

// stageBOList copies in and validates a guest array of BO list entries.
func (c *drmIoctl) stageBOList(ptr amdgpu.P64, number, infoSize uint32) ([]amdgpu.DRMAmdgpuBoListEntry, []uint32, error) {
	if number == 0 {
		return nil, nil, nil
	}
	if number > maxBOListEntries || infoSize != uint32(sizeOf[amdgpu.DRMAmdgpuBoListEntry]()) {
		return nil, nil, linuxerr.EINVAL
	}
	entries := newStaging[amdgpu.DRMAmdgpuBoListEntry](int(number))
	if _, err := amdgpu.CopyDRMAmdgpuBoListEntrySliceIn(c.cc, ptr.Addr(), entries); err != nil {
		return nil, nil, err
	}
	handles := make([]uint32, len(entries))
	for i := range entries {
		handles[i] = entries[i].BOHandle
	}
	return entries, handles, nil
}

// boList implements DRM_IOCTL_AMDGPU_BO_LIST.
func (c *drmIoctl) boList() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuBoList](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	in := *args.In()
	fd := c.fd
	switch in.Operation {
	case amdgpu.AMDGPU_BO_LIST_OP_CREATE, amdgpu.AMDGPU_BO_LIST_OP_UPDATE:
		entries, handles, err := c.stageBOList(in.BOInfoPtr, in.BONumber, in.BOInfoSize)
		if err != nil {
			return c.finishErr(err, args)
		}
		update := in.Operation == amdgpu.AMDGPU_BO_LIST_OP_UPDATE
		fd.mu.Lock()
		var list *drmBOList
		if update {
			var ok bool
			if list, ok = fd.boLists[in.ListHandle]; !ok {
				fd.mu.Unlock()
				return c.finishErr(linuxerr.ENOENT, args)
			}
			if list.inFlight > 0 {
				// A CS in progress may not have resolved the list on the
				// host yet, and must use the generation whose members it
				// counted.
				fd.mu.Unlock()
				return c.finishErr(linuxerr.EBUSY, args)
			}
		}
		objs, err := fd.gemsLocked(handles)
		if err != nil {
			fd.mu.Unlock()
			return c.finishErr(err, args)
		}
		args.In().BOInfoPtr = amdgpu.P64(stagingAddr(entries))
		n, errno := c.host(args)
		runtime.KeepAlive(entries)
		// The host only writes out.list_handle, which does not overlap
		// bo_info_ptr; never return the staged pointer.
		args.In().BOInfoPtr = in.BOInfoPtr
		if errno == 0 {
			// The host list holds references to its members, which outlive
			// their handles.
			for _, obj := range objs {
				obj.listRefs++
			}
			if update {
				for _, obj := range list.objs {
					obj.listRefs--
				}
				list.objs = objs
			} else {
				fd.boLists[args.Out().ListHandle] = &drmBOList{objs: objs}
			}
		}
		fd.mu.Unlock()
		if errno == 0 && update {
			fd.reapDetachedHandles(c.ctx, c.env, false)
		}
		return c.finish(n, errno, args)

	case amdgpu.AMDGPU_BO_LIST_OP_DESTROY:
		fd.mu.Lock()
		list, ok := fd.boLists[in.ListHandle]
		if !ok {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
		if list.inFlight > 0 {
			// As for UPDATE; the host could also reuse the list handle.
			fd.mu.Unlock()
			return c.finishErr(linuxerr.EBUSY, args)
		}
		n, errno := c.host(args)
		if errno == 0 {
			for _, obj := range list.objs {
				obj.listRefs--
			}
			list.objs = nil
			delete(fd.boLists, in.ListHandle)
		}
		fd.mu.Unlock()
		if errno == 0 {
			fd.reapDetachedHandles(c.ctx, c.env, false)
		}
		return c.finish(n, errno, args)

	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
}

// csRefs collects the objects referenced by a command submission, which are
// validated under drmRenderFD.mu.
type csRefs struct {
	gems     []uint32
	ctxs     []uint32
	syncobjs []uint32
}

// ibIPCaps returns the capabilities that permit submitting IBs to ipType.
func ibIPCaps(ipType uint32) (amdconf.DriverCaps, bool) {
	switch ipType {
	case amdgpu.AMDGPU_HW_IP_GFX:
		return amdconf.CapGraphics, true
	case amdgpu.AMDGPU_HW_IP_COMPUTE:
		return amdconf.CapCompute | amdconf.CapGraphics, true
	case amdgpu.AMDGPU_HW_IP_DMA:
		return amdconf.CapCompute | amdconf.CapGraphics | amdconf.CapVideo, true
	case amdgpu.AMDGPU_HW_IP_VCN_DEC, amdgpu.AMDGPU_HW_IP_VCN_ENC, amdgpu.AMDGPU_HW_IP_VCN_JPEG,
		amdgpu.AMDGPU_HW_IP_VPE, amdgpu.AMDGPU_HW_IP_UVD, amdgpu.AMDGPU_HW_IP_UVD_ENC, amdgpu.AMDGPU_HW_IP_VCE:
		return amdconf.CapVideo, true
	default:
		return 0, false
	}
}

// stageCSChunk copies in, validates and stages the payload of one CS chunk,
// returning the sentry address of the staged payload. Staging buffers are
// appended to keepAlive.
func (c *drmIoctl) stageCSChunk(chunk *amdgpu.DRMAmdgpuCsChunk, refs *csRefs, keepAlive *[]any) (uint64, error) {
	nbytes := uint64(chunk.LengthDW) * 4
	src := chunk.ChunkData.Addr()
	// count returns the number of elements of size elemSize in the chunk,
	// which must be in [1, max].
	count := func(elemSize, max int) (int, error) {
		if nbytes == 0 || nbytes%uint64(elemSize) != 0 || nbytes/uint64(elemSize) > uint64(max) {
			return 0, linuxerr.EINVAL
		}
		return int(nbytes / uint64(elemSize)), nil
	}
	switch chunk.ChunkID {
	case amdgpu.AMDGPU_CHUNK_ID_IB:
		if nbytes != uint64(sizeOf[amdgpu.DRMAmdgpuCsChunkIB]()) {
			return 0, linuxerr.EINVAL
		}
		ib := newStaging[amdgpu.DRMAmdgpuCsChunkIB](1)
		if _, err := ib[0].CopyIn(c.cc, src); err != nil {
			return 0, err
		}
		if ib[0].Flags&amdgpu.AMDGPU_IB_FLAGS_SECURE != 0 {
			// Trusted memory zone submissions are for protected content.
			return 0, linuxerr.EPERM
		}
		caps, ok := ibIPCaps(ib[0].IPType)
		if !ok {
			return 0, linuxerr.EINVAL
		}
		if err := c.requireCaps(caps); err != nil {
			return 0, err
		}
		*keepAlive = append(*keepAlive, ib)
		return stagingAddr(ib), nil

	case amdgpu.AMDGPU_CHUNK_ID_FENCE:
		if nbytes != uint64(sizeOf[amdgpu.DRMAmdgpuCsChunkFence]()) {
			return 0, linuxerr.EINVAL
		}
		fence := newStaging[amdgpu.DRMAmdgpuCsChunkFence](1)
		if _, err := fence[0].CopyIn(c.cc, src); err != nil {
			return 0, err
		}
		refs.gems = append(refs.gems, fence[0].Handle)
		*keepAlive = append(*keepAlive, fence)
		return stagingAddr(fence), nil

	case amdgpu.AMDGPU_CHUNK_ID_DEPENDENCIES, amdgpu.AMDGPU_CHUNK_ID_SCHEDULED_DEPENDENCIES:
		n, err := count(sizeOf[amdgpu.DRMAmdgpuCsChunkDep](), maxCSDependencies)
		if err != nil {
			return 0, err
		}
		deps := newStaging[amdgpu.DRMAmdgpuCsChunkDep](n)
		if _, err := amdgpu.CopyDRMAmdgpuCsChunkDepSliceIn(c.cc, src, deps); err != nil {
			return 0, err
		}
		for i := range deps {
			refs.ctxs = append(refs.ctxs, deps[i].CtxID)
		}
		*keepAlive = append(*keepAlive, deps)
		return stagingAddr(deps), nil

	case amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_IN, amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_OUT:
		// Binary syncobj chunks are arrays of struct drm_amdgpu_cs_chunk_sem
		// (amdgpu_cs_p2_syncobj_in/out()).
		n, err := count(sizeOf[amdgpu.DRMAmdgpuCsChunkSem](), maxSyncobjCount)
		if err != nil {
			return 0, err
		}
		sems := newStaging[amdgpu.DRMAmdgpuCsChunkSem](n)
		if _, err := amdgpu.CopyDRMAmdgpuCsChunkSemSliceIn(c.cc, src, sems); err != nil {
			return 0, err
		}
		for i := range sems {
			refs.syncobjs = append(refs.syncobjs, sems[i].Handle)
		}
		*keepAlive = append(*keepAlive, sems)
		return stagingAddr(sems), nil

	case amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_WAIT, amdgpu.AMDGPU_CHUNK_ID_SYNCOBJ_TIMELINE_SIGNAL:
		n, err := count(sizeOf[amdgpu.DRMAmdgpuCsChunkSyncobj](), maxSyncobjCount)
		if err != nil {
			return 0, err
		}
		syncobjs := newStaging[amdgpu.DRMAmdgpuCsChunkSyncobj](n)
		if _, err := amdgpu.CopyDRMAmdgpuCsChunkSyncobjSliceIn(c.cc, src, syncobjs); err != nil {
			return 0, err
		}
		for i := range syncobjs {
			refs.syncobjs = append(refs.syncobjs, syncobjs[i].Handle)
		}
		*keepAlive = append(*keepAlive, syncobjs)
		return stagingAddr(syncobjs), nil

	case amdgpu.AMDGPU_CHUNK_ID_BO_HANDLES:
		// The chunk is a struct drm_amdgpu_bo_list_in pointing to the BO
		// list entries: a third level of indirection.
		if nbytes != uint64(sizeOf[amdgpu.DRMAmdgpuBoListIn]()) {
			return 0, linuxerr.EINVAL
		}
		list := newStaging[amdgpu.DRMAmdgpuBoListIn](1)
		if _, err := list[0].CopyIn(c.cc, src); err != nil {
			return 0, err
		}
		entries, handles, err := c.stageBOList(list[0].BOInfoPtr, list[0].BONumber, list[0].BOInfoSize)
		if err != nil {
			return 0, err
		}
		refs.gems = append(refs.gems, handles...)
		list[0].BOInfoPtr = amdgpu.P64(stagingAddr(entries))
		*keepAlive = append(*keepAlive, list, entries)
		return stagingAddr(list), nil

	case amdgpu.AMDGPU_CHUNK_ID_CP_GFX_SHADOW:
		if err := c.requireCaps(amdconf.CapGraphics); err != nil {
			return 0, err
		}
		if nbytes != uint64(sizeOf[amdgpu.DRMAmdgpuCsChunkCpGfxShadow]()) {
			return 0, linuxerr.EINVAL
		}
		shadow := newStaging[amdgpu.DRMAmdgpuCsChunkCpGfxShadow](1)
		if _, err := shadow[0].CopyIn(c.cc, src); err != nil {
			return 0, err
		}
		if shadow[0].Flags&^amdgpu.AMDGPU_CS_CHUNK_CP_GFX_SHADOW_FLAGS_INIT_SHADOW != 0 {
			return 0, linuxerr.EINVAL
		}
		*keepAlive = append(*keepAlive, shadow)
		return stagingAddr(shadow), nil

	default:
		return 0, linuxerr.EINVAL
	}
}

// cs implements DRM_IOCTL_AMDGPU_CS.
//
// The argument is a three-level pointer structure: in.chunks points to an
// array of pointers to struct drm_amdgpu_cs_chunk, each of whose chunk_data
// points to a chunk-specific payload (which, for AMDGPU_CHUNK_ID_BO_HANDLES,
// points to an array of BO list entries). Every level is copied into sentry
// staging buffers and validated against a strict allowlist; the host only
// sees sentry pointers.
func (c *drmIoctl) cs() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuCs](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	in := *args.In()
	if in.Flags != 0 || in.NumChunks == 0 || in.NumChunks > maxCSChunks {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	chunkPtrs := make([]uint64, in.NumChunks)
	if _, err := primitive.CopyUint64SliceIn(c.cc, in.Chunks.Addr(), chunkPtrs); err != nil {
		return 0, err
	}
	stagedChunkPtrs := newStaging[uint64](len(chunkPtrs))
	keepAlive := []any{stagedChunkPtrs}
	refs := csRefs{ctxs: []uint32{in.CtxID}}
	for i, p := range chunkPtrs {
		stagedChunk := newStaging[amdgpu.DRMAmdgpuCsChunk](1)
		if _, err := stagedChunk[0].CopyIn(c.cc, hostarch.Addr(p)); err != nil {
			return 0, err
		}
		data, err := c.stageCSChunk(&stagedChunk[0], &refs, &keepAlive)
		if err != nil {
			return c.finishErr(err, args)
		}
		stagedChunk[0].ChunkData = amdgpu.P64(data)
		stagedChunkPtrs[i] = stagingAddr(stagedChunk)
		keepAlive = append(keepAlive, stagedChunk)
	}

	fd := c.fd
	fd.mu.Lock()
	if err := fd.checkCtxsLocked(refs.ctxs); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	// objs are the distinct buffer objects that the submission references,
	// through the BO list and its chunks. BO list members may include
	// objects whose handles the guest has closed (which the host list keeps
	// alive).
	var set objSet
	if err := fd.addGEMsLocked(&set, refs.gems); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	var list *drmBOList
	if in.BOListHandle != 0 {
		var ok bool
		if list, ok = fd.boLists[in.BOListHandle]; !ok {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
		for _, obj := range list.objs {
			set.add(obj)
		}
	}
	objs := set.objs
	for _, obj := range objs {
		if obj.closing {
			fd.mu.Unlock()
			return c.finishErr(linuxerr.ENOENT, args)
		}
	}
	if err := fd.checkSyncobjsLocked(refs.syncobjs); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	// Submission may wait for fences (e.g. for userptr pages); see gemVA.
	// Until it returns, the referenced handles and the BO list generation
	// are stable.
	fd.beginOpLocked(objs, list)
	fd.mu.Unlock()
	args.In().Chunks = amdgpu.P64(stagingAddr(stagedChunkPtrs))
	n, errno := c.host(args)
	runtime.KeepAlive(keepAlive)
	// The host only writes out.handle, which does not overlap chunks; never
	// return the staged pointer.
	args.In().Chunks = in.Chunks
	fd.endOp(c.ctx, c.env, objs, list)
	return c.finish(n, errno, args)
}

// fenceToHandle implements DRM_IOCTL_AMDGPU_FENCE_TO_HANDLE.
func (c *drmIoctl) fenceToHandle() (uintptr, error) {
	args, err := drmCopyIn[amdgpu.UnionDRMAmdgpuFenceToHandle](c)
	if err != nil {
		return 0, err
	}
	if err := c.requireCaps(capsSubmit); err != nil {
		return c.finishErr(err, args)
	}
	in := *args.In()
	if in.Pad != 0 {
		return c.finishErr(linuxerr.EINVAL, args)
	}
	switch in.What {
	case amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ, amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ_FD, amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNC_FILE_FD:
	default:
		return c.finishErr(linuxerr.EINVAL, args)
	}
	fd := c.fd
	fd.mu.Lock()
	if err := fd.checkCtxsLocked([]uint32{in.Fence.CtxID}); err != nil {
		fd.mu.Unlock()
		return c.finishErr(err, args)
	}
	n, errno := c.host(args)
	if errno == 0 && in.What == amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ {
		fd.syncobjs[args.Out().Handle] = struct{}{}
	}
	fd.mu.Unlock()
	if errno != 0 {
		if in.What != amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ {
			// out.handle, which overlays in, would be a host FD; never
			// return anything but the guest's input.
			*args = amdgpu.UnionDRMAmdgpuFenceToHandle{}
			*args.In() = in
		}
		return c.finish(n, errno, args)
	}
	if in.What == amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ {
		return c.finish(n, 0, args)
	}
	// The host returned a host FD; both constructors close it on failure.
	hostFD := int32(args.Out().Handle)
	var newFD int32
	var rollback func()
	if in.What == amdgpu.AMDGPU_FENCE_TO_HANDLE_GET_SYNCOBJ_FD {
		newFD, rollback, err = newSyncobjFD(c.ctx, c.env, c.amdp, hostFD, true /* cloexec */)
	} else {
		newFD, rollback, err = newSyncFileFD(c.ctx, c.env, c.amdp, hostFD)
	}
	if err != nil {
		return 0, err
	}
	args.Out().Handle = uint32(newFD)
	return c.finishInstalled(n, args, rollback)
}

// vmOp implements DRM_IOCTL_AMDGPU_VM.
func (c *drmIoctl) vmOp() (uintptr, error) {
	return drmForward(c, func(a *amdgpu.UnionDRMAmdgpuVM) error {
		if err := c.requireCaps(capsSubmit); err != nil {
			return err
		}
		in := a.In()
		if in.Flags != 0 {
			return linuxerr.EINVAL
		}
		switch in.Op {
		case amdgpu.AMDGPU_VM_OP_RESERVE_VMID, amdgpu.AMDGPU_VM_OP_UNRESERVE_VMID:
			return nil
		default:
			return linuxerr.EINVAL
		}
	})
}
