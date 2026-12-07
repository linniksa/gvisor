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
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
)

// This file exports test-only hooks to the external amdproxy_test package
// (sentry_seccomp_test.go).

// SetSentryFilterForTest sets sentryFilterForTest to f.
func SetSentryFilterForTest(f func(t *testing.T, caps amdconf.DriverCaps, userQ bool) func(sysno uintptr, args ...uintptr) bool) {
	if f == nil {
		sentryFilterForTest = nil
		return
	}
	sentryFilterForTest = func(t *testing.T, caps amdconf.DriverCaps, userQ bool) syscallChecker {
		return f(t, caps, userQ)
	}
}

// RunSentrySeccompScenarioForTest runs runSentrySeccompScenario.
func RunSentrySeccompScenarioForTest(t *testing.T, caps amdconf.DriverCaps, userQ bool) {
	runSentrySeccompScenario(t, caps, userQ)
}
