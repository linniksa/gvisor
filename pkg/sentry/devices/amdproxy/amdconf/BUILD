load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "amdconf",
    srcs = [
        "amdconf.go",
        "caps.go",
        "hostprobe_unsafe.go",
        "hostsettings.go",
    ],
    importpath = "gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf",
    visibility = ["//pkg/sentry:internal"],
    deps = [
        "//pkg/abi/amdgpu",
        "//pkg/log",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "amdconf_test",
    size = "small",
    srcs = [
        "amdconf_test.go",
        "hostsettings_test.go",
    ],
    embed = [":amdconf"],
    deps = [
        "//pkg/abi/amdgpu",
        "//pkg/state",
    ],
)
