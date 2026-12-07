# Experimental AMD GPU proxy

The AMD GPU proxy mediates KFD and DRM render nodes for GPUs listed in the
OCI spec. List at least one render node in the root spec. Enable the proxy
with `--amdproxy=enabled` or set the `dev.gvisor.internal.amdproxy` annotation
to `"true"`. Use `--amdproxy-allowed-driver-capabilities` to set the sandbox
ceiling and `AMD_DRIVER_CAPABILITIES` to select a subset for a container.

Build the split runtime and shim with the standard Bazel target:

```sh
make copy TARGETS=//:release DESTINATION=/tmp/amdproxy
```

KFD requires `--directfs=true`. For ROCm compute on gfx1151, list `/dev/kfd`
and the selected render node. Use `--platform=kvm`,
`--amdproxy-allowed-driver-capabilities=utility,compute` and set
`AMD_DRIVER_CAPABILITIES=utility,compute` and `HSA_USERPTR_FOR_PAGED_MEM=0`
in the container environment.

Use a fresh sandbox for each GPU workload. KFD cleanup can quarantine the
primary context until the sandbox exits. GPU users that share a device must
belong to the same trust domain. Compute capacity, memory usage and device
events can be shared across workloads. AMD GPU sandboxes reject checkpoint
and restore.

Render-only libdrm initialization, finite DRM waits, and DMA-BUF import
interoperability have limitations. The MADV_POPULATE_WRITE support covers
writable private anonymous mappings.
