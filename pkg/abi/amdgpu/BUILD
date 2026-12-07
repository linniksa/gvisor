load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "amdgpu",
    srcs = [
        "amdgpu.go",
        "amdgpu_drm.go",
        "amdgpu_drm_unsafe.go",
        "dmabuf.go",
        "drm.go",
        "ioctl.go",
        "kfd.go",
        "kfd_unsafe.go",
    ],
    hostlayout = True,
    importpath = "gvisor.dev/gvisor/pkg/abi/amdgpu",
    marshal = True,
    visibility = ["//pkg/sentry:internal"],
    deps = [
        "//pkg/abi/linux",
        "//pkg/hostarch",
        "//pkg/marshal",
    ],
)

go_test(
    name = "amdgpu_test",
    size = "small",
    srcs = [
        "abi_tables_unsafe_test.go",
        "abi_unsafe_test.go",
    ],
    embed = [":amdgpu"],
    deps = [
        "//pkg/abi/linux",
        "//pkg/hostarch",
        "//pkg/marshal",
    ],
)
