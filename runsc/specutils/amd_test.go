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

package specutils

import (
	"slices"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/runsc/config"
)

// amdSpec returns a spec listing devices at paths.
func amdSpec(paths ...string) *specs.Spec {
	spec := &specs.Spec{Linux: &specs.Linux{}, Process: &specs.Process{}}
	for _, p := range paths {
		spec.Linux.Devices = append(spec.Linux.Devices, specs.LinuxDevice{Path: p, Type: "c"})
	}
	return spec
}

func TestAMDRenderMinorFromPath(t *testing.T) {
	for _, test := range []struct {
		path  string
		minor uint32
		ok    bool
	}{
		{"/dev/dri/renderD128", 128, true},
		{"/dev/dri/renderD191", 191, true},
		{"/dev/dri/renderD192", 192, true},
		{"/dev/dri/renderD255", 255, true},
		{"/dev/dri/renderD511", 511, true},
		{"/dev/dri/renderD127", 0, false},
		{"/dev/dri/renderD0", 0, false},
		{"/dev/dri/renderD", 0, false},
		{"/dev/dri/renderD99999999999", 0, false},
		{"/dev/dri/renderD128x", 0, false},
		{"/dev/dri/renderD-1", 0, false},
		{"/dev/dri/card0", 0, false},
		{"/dev/dri/card128", 0, false},
		{"/dev/dri/by-path/pci-0000:c3:00.0-render", 0, false},
		{"/dev/renderD128", 0, false},
		{"/dev/dri/renderD128/", 0, false},
		{"dev/dri/renderD128", 0, false},
		{"/dev/kfd", 0, false},
	} {
		minor, ok := AMDRenderMinorFromPath(test.path)
		if minor != test.minor || ok != test.ok {
			t.Errorf("AMDRenderMinorFromPath(%q) = (%d, %t), want (%d, %t)", test.path, minor, ok, test.minor, test.ok)
		}
	}
}

func TestAMDDevicesInSpec(t *testing.T) {
	for _, test := range []struct {
		name   string
		spec   *specs.Spec
		hasKFD bool
		minors []uint32
	}{
		{name: "nil linux", spec: &specs.Spec{}},
		{name: "no devices", spec: amdSpec()},
		{name: "kfd only", spec: amdSpec("/dev/kfd"), hasKFD: true},
		{name: "render only", spec: amdSpec("/dev/dri/renderD128"), minors: []uint32{128}},
		{
			name:   "full",
			spec:   amdSpec("/dev/kfd", "/dev/dri/card0", "/dev/dri/renderD129", "/dev/dri/renderD128"),
			hasKFD: true,
			minors: []uint32{128, 129},
		},
		{
			name:   "duplicates and extended minors",
			spec:   amdSpec("/dev/dri/renderD192", "/dev/kfd", "/dev/dri/renderD128", "/dev/dri/renderD192", "/dev/kfd", "/dev/dri/renderD300"),
			hasKFD: true,
			minors: []uint32{128, 192, 300},
		},
		{name: "cards only", spec: amdSpec("/dev/dri/card0", "/dev/dri/card1")},
		{name: "other devices", spec: amdSpec("/dev/nvidiactl", "/dev/nvidia0", "/dev/infiniband/uverbs0", "/dev/kfd0", "/dev/dri/renderD127")},
	} {
		t.Run(test.name, func(t *testing.T) {
			hasKFD, minors := AMDDevicesInSpec(test.spec)
			if hasKFD != test.hasKFD || !slices.Equal(minors, test.minors) {
				t.Errorf("AMDDevicesInSpec() = (%t, %v), want (%t, %v)", hasKFD, minors, test.hasKFD, test.minors)
			}
			if got, want := AMDFunctionalityRequested(test.spec), test.hasKFD || len(test.minors) > 0; got != want {
				t.Errorf("AMDFunctionalityRequested() = %t, want %t", got, want)
			}
		})
	}
}

func TestAMDProxyEnabled(t *testing.T) {
	withAnnotation := func(spec *specs.Spec, val string) *specs.Spec {
		spec.Annotations = map[string]string{AnnotationAMDProxy: val}
		return spec
	}
	for _, test := range []struct {
		name string
		spec *specs.Spec
		flag config.AMDProxyMode
		want bool
	}{
		{name: "flag with devices", spec: amdSpec("/dev/kfd", "/dev/dri/renderD128"), flag: config.AMDProxyEnabled, want: true},
		{name: "flag with render node only", spec: amdSpec("/dev/dri/renderD192"), flag: config.AMDProxyEnabled, want: true},
		{name: "flag without devices", spec: amdSpec(), flag: config.AMDProxyEnabled},
		{name: "flag with card only", spec: amdSpec("/dev/dri/card0"), flag: config.AMDProxyEnabled},
		{name: "no flag", spec: amdSpec("/dev/kfd", "/dev/dri/renderD128")},
		{name: "annotation", spec: withAnnotation(amdSpec("/dev/kfd"), "true"), want: true},
		{name: "annotation false", spec: withAnnotation(amdSpec("/dev/kfd"), "false")},
		{name: "annotation invalid", spec: withAnnotation(amdSpec("/dev/kfd"), "yes please")},
		{name: "annotation without devices", spec: withAnnotation(amdSpec(), "true")},
	} {
		t.Run(test.name, func(t *testing.T) {
			conf := &config.Config{AMDProxy: test.flag}
			if got := AMDProxyEnabled(test.spec, conf); got != test.want {
				t.Errorf("AMDProxyEnabled() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestAMDProxyDriverCapsAllowed(t *testing.T) {
	for _, test := range []struct {
		allowed string
		want    amdconf.DriverCaps
		wantErr bool
	}{
		{allowed: "", wantErr: true},
		{allowed: " , ", wantErr: true},
		{allowed: "utility,compute", want: amdconf.DefaultDriverCaps},
		{allowed: " compute , graphics ", want: amdconf.CapCompute | amdconf.CapGraphics},
		{allowed: "all", want: amdconf.AllContainerDriverCaps},
		{allowed: "all,profiling", want: amdconf.SupportedDriverCaps},
		{allowed: "compute,bogus", wantErr: true},
	} {
		got, err := AMDProxyDriverCapsAllowed(&config.Config{AMDProxyAllowedDriverCapabilities: test.allowed})
		if (err != nil) != test.wantErr || (err == nil && got != test.want) {
			t.Errorf("AMDProxyDriverCapsAllowed(%q) = (%v, %v), want (%v, error %t)", test.allowed, got, err, test.want, test.wantErr)
		}
	}
}

func TestAMDProxyDriverCapsFromEnv(t *testing.T) {
	for _, test := range []struct {
		name    string
		allowed string
		env     []string
		noProc  bool
		want    amdconf.DriverCaps
		wantErr bool
	}{
		{name: "unset", allowed: "utility,compute", want: amdconf.DefaultDriverCaps},
		{name: "unset restricted", allowed: "compute,graphics", want: amdconf.CapCompute},
		{name: "unset all allowed", allowed: "all", want: amdconf.DefaultDriverCaps},
		{name: "no process", allowed: "utility,compute", noProc: true, want: amdconf.DefaultDriverCaps},
		{name: "empty", allowed: "all", env: []string{"AMD_DRIVER_CAPABILITIES="}, want: amdconf.DefaultDriverCaps},
		{name: "subset", allowed: "all", env: []string{"AMD_DRIVER_CAPABILITIES=compute"}, want: amdconf.CapCompute},
		{name: "graphics", allowed: "all", env: []string{"AMD_DRIVER_CAPABILITIES=graphics,video"}, want: amdconf.CapGraphics | amdconf.CapVideo},
		{name: "all", allowed: "utility,compute,graphics", env: []string{"AMD_DRIVER_CAPABILITIES=all"}, want: amdconf.DefaultDriverCaps | amdconf.CapGraphics},
		{name: "all drops profiling", allowed: "all", env: []string{"AMD_DRIVER_CAPABILITIES=all,profiling"}, want: amdconf.AllContainerDriverCaps},
		{name: "profiling allowed", allowed: "all,profiling", env: []string{"AMD_DRIVER_CAPABILITIES=compute,profiling"}, want: amdconf.CapCompute | amdconf.CapProfiling},
		{name: "disallowed", allowed: "utility,compute", env: []string{"AMD_DRIVER_CAPABILITIES=compute,graphics"}, wantErr: true},
		{name: "profiling disallowed", allowed: "all", env: []string{"AMD_DRIVER_CAPABILITIES=profiling"}, wantErr: true},
		{name: "invalid", allowed: "all", env: []string{"AMD_DRIVER_CAPABILITIES=compute,display"}, wantErr: true},
		{name: "invalid allowed", allowed: "nope", wantErr: true},
		{name: "nvidia env ignored", allowed: "utility,compute", env: []string{"NVIDIA_DRIVER_CAPABILITIES=graphics"}, want: amdconf.DefaultDriverCaps},
		// An empty effective capability set is rejected on every path.
		{name: "nothing allowed unset", allowed: "", wantErr: true},
		{name: "nothing allowed requested", allowed: "", env: []string{"AMD_DRIVER_CAPABILITIES=compute"}, wantErr: true},
		{name: "nothing allowed all", allowed: "", env: []string{"AMD_DRIVER_CAPABILITIES=all"}, wantErr: true},
		{name: "default disjoint from allowed", allowed: "graphics", wantErr: true},
		{name: "default disjoint from allowed empty env", allowed: "graphics", env: []string{"AMD_DRIVER_CAPABILITIES="}, wantErr: true},
		{name: "requested set empty", allowed: "all", env: []string{"AMD_DRIVER_CAPABILITIES= , "}, wantErr: true},
		{name: "explicit within disjoint allowed", allowed: "graphics", env: []string{"AMD_DRIVER_CAPABILITIES=graphics"}, want: amdconf.CapGraphics},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := amdSpec("/dev/kfd")
			spec.Process.Env = test.env
			if test.noProc {
				spec.Process = nil
			}
			conf := &config.Config{AMDProxyAllowedDriverCapabilities: test.allowed}
			got, err := AMDProxyDriverCapsFromEnv(spec, conf)
			if (err != nil) != test.wantErr || (err == nil && got != test.want) {
				t.Errorf("AMDProxyDriverCapsFromEnv() = (%v, %v), want (%v, error %t)", got, err, test.want, test.wantErr)
			}
			if err == nil && got == 0 {
				t.Errorf("AMDProxyDriverCapsFromEnv() returned an empty capability set without an error")
			}
		})
	}
}
