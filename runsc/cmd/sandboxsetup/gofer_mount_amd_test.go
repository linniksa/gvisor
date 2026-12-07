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

package sandboxsetup

import "testing"

func TestShouldExposeAMDDevice(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{"/dev/kfd", true},
		{"/dev/dri/renderD128", true},
		{"/dev/dri/renderD191", true},
		{"/dev/dri/renderD192", true},
		{"/dev/dri/card0", false},
		{"/dev/dri/card1", false},
		{"/dev/dri/renderD127", false},
		{"/dev/dri/renderD", false},
		{"/dev/dri/renderDx", false},
		{"/dev/dri/renderD99999999999", false},
		{"/dev/dri", false},
		{"/dev/kfd0", false},
		{"/dev/nvidiactl", false},
		{"/dev/infiniband/uverbs0", false},
	} {
		if got := ShouldExposeAMDDevice(test.path); got != test.want {
			t.Errorf("ShouldExposeAMDDevice(%q) = %t, want %t", test.path, got, test.want)
		}
	}
}

func TestShouldExposeDeviceAMDProxy(t *testing.T) {
	for _, test := range []struct {
		path                                   string
		nvproxy, tpuproxy, rdmaproxy, amdproxy bool
		want                                   bool
	}{
		{path: "/dev/kfd", amdproxy: true, want: true},
		{path: "/dev/dri/renderD128", amdproxy: true, want: true},
		{path: "/dev/dri/renderD192", amdproxy: true, want: true},
		{path: "/dev/dri/card0", amdproxy: true, want: false},
		// AMD devices are only exposed if amdproxy is enabled.
		{path: "/dev/kfd", nvproxy: true, tpuproxy: true, rdmaproxy: true, want: false},
		{path: "/dev/dri/renderD128", nvproxy: true, rdmaproxy: true, want: false},
		// amdproxy does not expose other proxies' devices.
		{path: "/dev/nvidiactl", amdproxy: true, want: false},
		{path: "/dev/infiniband/uverbs0", amdproxy: true, want: false},
		{path: "/dev/infiniband/uverbs0", rdmaproxy: true, amdproxy: true, want: true},
		{path: "/dev/nvidia0", nvproxy: true, amdproxy: true, want: true},
	} {
		if got := ShouldExposeDevice(test.path, test.nvproxy, test.tpuproxy, test.rdmaproxy, test.amdproxy); got != test.want {
			t.Errorf("ShouldExposeDevice(%q, nvproxy=%t, tpuproxy=%t, rdmaproxy=%t, amdproxy=%t) = %t, want %t",
				test.path, test.nvproxy, test.tpuproxy, test.rdmaproxy, test.amdproxy, got, test.want)
		}
	}
}
