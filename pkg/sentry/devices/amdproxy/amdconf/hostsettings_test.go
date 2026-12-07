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

package amdconf

import "testing"

func TestCollectHostSettingsSkipsUserQProbe(t *testing.T) {
	fs := strixHaloSysfs()
	fs.userQueueParam = "-1"
	probe := newFakeProber(23, 63, 128)
	probe.userq[128] = true
	settings, err := CollectHostSettingsFromSysfsWithOptions(fs.build(t), probe, CollectOptions{ProbeUserQ: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(probe.userqCalls) != 0 {
		t.Errorf("DRMUserQSupported called for render minors %v", probe.userqCalls)
	}
	if len(settings.GPUs) != 1 {
		t.Fatalf("got %d GPUs, want 1", len(settings.GPUs))
	}
	if settings.GPUs[0].HasUserQ || settings.SupportsDRMUserQ() {
		t.Error("user queues reported as supported with probing disabled")
	}
}
