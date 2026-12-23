package config

import (
	"encoding/json"
	"testing"

	"github.com/metacubex/mihomo/common/yaml"
)

func TestDNSSpeedCheckSwitchSemantics(t *testing.T) {
	for _, test := range []struct {
		name, field  string
		wantDisabled bool
	}{
		{name: "omitted-enables", wantDisabled: false},
		{name: "explicit-true", field: "  ip-selection: true\n", wantDisabled: false},
		{name: "explicit-false", field: "  ip-selection: false\n", wantDisabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := UnmarshalRawConfig([]byte("dns:\n  enable: true\n  nameserver: [192.0.2.53]\n" + test.field))
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseDNS(raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.SpeedCheck.Disabled != test.wantDisabled {
				t.Fatalf("ip-selection disabled=%v, want %v", got.SpeedCheck.Disabled, test.wantDisabled)
			}
			if got.CacheOptions.Prefetch {
				t.Fatal("ip-selection switch enabled an independent optimization")
			}
		})
	}
}

func TestDNSSpeedCheckJSONAndYAMLRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name, input  string
		wantDisabled bool
	}{
		{"json-omitted", `{}`, false},
		{"json-true", `{"ip-selection":true}`, false},
		{"json-false", `{"ip-selection":false}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw RawDNS
			if err := json.Unmarshal([]byte(tc.input), &raw); err != nil {
				t.Fatal(err)
			}
			got, _, err := parseDNSOptimizations(raw)
			if err != nil || got.Disabled != tc.wantDisabled {
				t.Fatalf("JSON ip-selection=%+v err=%v wantDisabled=%v", got, err, tc.wantDisabled)
			}
			out, err := yaml.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			var decoded RawDNS
			if err := yaml.Unmarshal(out, &decoded); err != nil {
				t.Fatal(err)
			}
			got2, _, err := parseDNSOptimizations(decoded)
			if err != nil || got2.Disabled != tc.wantDisabled {
				t.Fatalf("YAML round-trip changed ip-selection: %+v err=%v", got2, err)
			}
		})
	}
}

func TestDNSSpeedCheckIgnoresLegacyOptions(t *testing.T) {
	for _, legacy := range []string{
		`"speed-check":false`,
		`"speed-check-mode":"auto"`,
		`"speed-check-mode":["tcp:443","ping"]`,
		`"SPEED-CHECK-MODE":[]`,
		`"speed-check-mode":null`,
		`"response-mode":"first-ping"`,
		`"speed-check-timeout":1000`,
		`"speed-check-concurrency":32`,
		`"max-reply-ip-num":8`,
		`"dualstack-ip-selection":true`,
		`"dualstack-ip-selection-threshold":10`,
		`"dualstack-ip-allow-force-AAAA":true`,
	} {
		t.Run(legacy, func(t *testing.T) {
			var dns RawDNS
			if err := json.Unmarshal([]byte("{"+legacy+"}"), &dns); err != nil {
				t.Fatal(err)
			}
			if dns.IPSelection != nil {
				t.Fatal("legacy JSON option changed the default")
			}
			for _, tc := range []struct {
				document string
				disabled bool
			}{
				{"dns: {" + legacy + "}\n", false},
				{"defaults: &defaults {" + legacy + "}\ndns:\n  <<: *defaults\n  ip-selection: false\n", true},
			} {
				raw, err := UnmarshalRawConfig([]byte(tc.document))
				if err != nil {
					t.Fatal(err)
				}
				selection, _, err := parseDNSOptimizations(raw.DNS)
				if err != nil {
					t.Fatal(err)
				}
				if selection.Disabled != tc.disabled {
					t.Fatal("legacy option changed IP selection")
				}
			}
		})
	}
}
