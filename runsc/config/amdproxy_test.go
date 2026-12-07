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

package config_test

import (
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/flag"
	"gvisor.dev/gvisor/runsc/specutils"
)

func TestAMDProxyAllowedDriverCapabilitiesDefault(t *testing.T) {
	flags := flag.NewFlagSet("amdproxy", flag.ContinueOnError)
	config.RegisterFlags(flags)
	f := flags.Lookup("amdproxy-allowed-driver-capabilities")
	if f == nil {
		t.Fatal("amdproxy-allowed-driver-capabilities flag was not registered")
	}
	if got := f.DefValue; got != "utility" {
		t.Errorf("flag default = %q, want utility", got)
	}
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	conf, err := config.NewFromFlags(flags)
	if err != nil {
		t.Fatal(err)
	}
	caps, err := specutils.AMDProxyDriverCapsAllowed(conf)
	if err != nil {
		t.Fatal(err)
	}
	if caps != amdconf.CapUtility {
		t.Errorf("default allowed capabilities = %v, want utility", caps)
	}
}

func TestAMDProxyModeFlags(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  config.AMDProxyMode
	}{
		{"enabled", config.AMDProxyEnabled},
		{"true", config.AMDProxyEnabled},
		{"disabled", config.AMDProxyDisabled},
		{"false", config.AMDProxyDisabled},
	} {
		t.Run(tc.value, func(t *testing.T) {
			flags := flag.NewFlagSet("amdproxy", flag.ContinueOnError)
			config.RegisterFlags(flags)
			if err := flags.Parse([]string{"--amdproxy=" + tc.value, "--amdproxy-allow-unsupported=" + tc.value}); err != nil {
				t.Fatal(err)
			}
			conf, err := config.NewFromFlags(flags)
			if err != nil {
				t.Fatal(err)
			}
			if conf.AMDProxy != tc.want || conf.AMDProxyAllowUnsupported != tc.want {
				t.Errorf("AMD proxy mode = %v, unsupported mode = %v, want %v", conf.AMDProxy, conf.AMDProxyAllowUnsupported, tc.want)
			}
		})
	}
}
