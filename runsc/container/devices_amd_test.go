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

package container

import (
	"fmt"
	"os"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/runsc/cgroup"
	"gvisor.dev/gvisor/runsc/cmd/sandboxsetup"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/specutils"
)

func amdDeviceSpec(annotations map[string]string) *specs.Spec {
	spec := &specs.Spec{
		Root:        &specs.Root{Path: "/"},
		Annotations: annotations,
		Process:     &specs.Process{},
		Linux:       &specs.Linux{},
	}
	for _, p := range []string{"/dev/kfd", "/dev/dri/renderD128", "/dev/dri/renderD192", "/dev/dri/card0"} {
		spec.Linux.Devices = append(spec.Linux.Devices, specs.LinuxDevice{Path: p, Type: "c", Major: 226})
	}
	return spec
}

func TestSpecDeviceFilterAMDProxy(t *testing.T) {
	for _, test := range []struct {
		name string
		conf *config.Config
		spec *specs.Spec
		want map[string]bool
	}{
		{
			name: "flag",
			conf: &config.Config{AMDProxy: config.AMDProxyEnabled},
			spec: amdDeviceSpec(nil),
			want: map[string]bool{"/dev/kfd": true, "/dev/dri/renderD128": true, "/dev/dri/renderD192": true, "/dev/dri/card0": false},
		},
		{
			name: "annotation",
			conf: &config.Config{},
			spec: amdDeviceSpec(map[string]string{specutils.AnnotationAMDProxy: "true"}),
			want: map[string]bool{"/dev/kfd": true, "/dev/dri/renderD128": true, "/dev/dri/renderD192": true, "/dev/dri/card0": false},
		},
		{
			name: "disabled",
			conf: &config.Config{},
			spec: amdDeviceSpec(nil),
			want: map[string]bool{"/dev/kfd": false, "/dev/dri/renderD128": false, "/dev/dri/renderD192": false, "/dev/dri/card0": false},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSpecDeviceFilter(test.conf, test.spec)
			if got, want := f.amdproxyRoot, specutils.AMDProxyEnabled(test.spec, test.conf); got != want {
				t.Errorf("specDeviceFilter.amdproxyRoot = %t, want %t", got, want)
			}
			for _, dev := range test.spec.Linux.Devices {
				if got, want := f.needsHostAccess(&dev), test.want[dev.Path]; got != want {
					t.Errorf("needsHostAccess(%q) = %t, want %t", dev.Path, got, want)
				}
			}
			if got, want := shouldCreateDeviceGofer(test.spec, test.conf), f.amdproxyRoot; got != want {
				t.Errorf("shouldCreateDeviceGofer() = %t, want %t", got, want)
			}
		})
	}
}

// fakeAMDDevices are the host devices that fakeDeviceLookup knows about.
var fakeAMDDevices = map[string]cgroup.DeviceRule{
	"/dev/kfd":            {Type: "c", Major: 239, Minor: 0},
	"/dev/dri/renderD128": {Type: "c", Major: 226, Minor: 128},
}

// fakeDeviceLookup is a deviceRuleForPath for a host with fakeAMDDevices
// and no other devices.
func fakeDeviceLookup(path, access string) (cgroup.DeviceRule, error) {
	r, ok := fakeAMDDevices[path]
	if !ok {
		return cgroup.DeviceRule{}, fmt.Errorf("stat(%q): %w", path, os.ErrNotExist)
	}
	r.Access = access
	return r, nil
}

// countRules returns the number of rules for the fake device at path with
// access "rw".
func countRules(rules []cgroup.DeviceRule, path string) int {
	want := fakeAMDDevices[path]
	want.Access = "rw"
	n := 0
	for _, r := range rules {
		if r == want {
			n++
		}
	}
	return n
}

func TestSandboxDeviceRulesAMDProxy(t *testing.T) {
	specWith := func(paths ...string) *specs.Spec {
		spec := &specs.Spec{Root: &specs.Root{Path: "/"}, Process: &specs.Process{}, Linux: &specs.Linux{}}
		for _, p := range paths {
			r := fakeAMDDevices[p]
			spec.Linux.Devices = append(spec.Linux.Devices, specs.LinuxDevice{Path: p, Type: "c", Major: r.Major, Minor: r.Minor})
		}
		return spec
	}
	renderOnlyChild := specWith("/dev/dri/renderD128")
	renderOnlyChild.Annotations = map[string]string{
		specutils.ContainerdContainerTypeAnnotation: specutils.ContainerdContainerTypeContainer,
	}
	renderOnlySandbox := specWith("/dev/dri/renderD128")
	renderOnlySandbox.Root = nil
	renderOnlySandbox.Process = nil
	for _, test := range []struct {
		name string
		conf *config.Config
		spec *specs.Spec
		// wantRules maps a fake device path to its number of rules.
		wantRules map[string]int
		// wantExposed are the spec devices mounted in the gofer's /dev.
		wantExposed []string
	}{
		{
			// The sentry probes the host /dev/kfd while setting up its
			// chroot even for a render-only container, which never sees
			// /dev/kfd.
			name:        "render only",
			conf:        &config.Config{Platform: "systrap", AMDProxy: config.AMDProxyEnabled},
			spec:        specWith("/dev/dri/renderD128"),
			wantRules:   map[string]int{"/dev/kfd": 1, "/dev/dri/renderD128": 1},
			wantExposed: []string{"/dev/dri/renderD128"},
		},
		{
			name:        "render only child uses root grants",
			conf:        &config.Config{Platform: "systrap", AMDProxy: config.AMDProxyEnabled},
			spec:        renderOnlyChild,
			wantRules:   map[string]int{"/dev/kfd": 0, "/dev/dri/renderD128": 0},
			wantExposed: []string{"/dev/dri/renderD128"},
		},
		{
			name:      "sandbox without rootfs can probe its devices",
			conf:      &config.Config{Platform: "systrap", AMDProxy: config.AMDProxyEnabled},
			spec:      renderOnlySandbox,
			wantRules: map[string]int{"/dev/kfd": 1, "/dev/dri/renderD128": 1},
		},
		{
			name:        "compute",
			conf:        &config.Config{Platform: "systrap", AMDProxy: config.AMDProxyEnabled},
			spec:        specWith("/dev/kfd", "/dev/dri/renderD128"),
			wantRules:   map[string]int{"/dev/kfd": 1, "/dev/dri/renderD128": 1},
			wantExposed: []string{"/dev/kfd", "/dev/dri/renderD128"},
		},
		{
			name:        "compute with duplicate kfd",
			conf:        &config.Config{Platform: "systrap", AMDProxy: config.AMDProxyEnabled},
			spec:        specWith("/dev/kfd", "/dev/dri/renderD128", "/dev/kfd"),
			wantRules:   map[string]int{"/dev/kfd": 1, "/dev/dri/renderD128": 1},
			wantExposed: []string{"/dev/kfd", "/dev/dri/renderD128", "/dev/kfd"},
		},
		{
			name:      "disabled",
			conf:      &config.Config{Platform: "systrap", CharacterDevicePolicy: config.CharDevEmulatedOnly},
			spec:      specWith("/dev/dri/renderD128"),
			wantRules: map[string]int{"/dev/kfd": 0, "/dev/dri/renderD128": 0},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			oldRule := hostDeviceRule
			t.Cleanup(func() { hostDeviceRule = oldRule })
			hostDeviceRule = fakeDeviceLookup
			rules, err := sandboxDeviceRules(test.conf, test.spec)
			if err != nil {
				t.Fatalf("sandboxDeviceRulesWithLookup: %v", err)
			}
			for path, want := range test.wantRules {
				if got := countRules(rules, path); got != want {
					t.Errorf("got %d rules for %s, want %d (rules: %+v)", got, path, want, rules)
				}
			}
			amd := specutils.AMDProxyEnabled(test.spec, test.conf)
			var exposed []string
			if test.spec.Root != nil {
				for _, dev := range test.spec.Linux.Devices {
					if sandboxsetup.ShouldExposeDevice(dev.Path, false, false, false, amd) {
						exposed = append(exposed, dev.Path)
					}
				}
			}
			if fmt.Sprint(exposed) != fmt.Sprint(test.wantExposed) {
				t.Errorf("exposed devices = %v, want %v", exposed, test.wantExposed)
			}
		})
	}
}
