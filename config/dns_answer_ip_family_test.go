package config

import (
	"strings"
	"testing"

	C "github.com/metacubex/mihomo/constant"
)

func TestDNSAnswerIPFamilyConfiguration(t *testing.T) {
	raw, err := UnmarshalRawConfig([]byte(`ipv6: true
dns:
  ipv6: true
  answer-ip-family-policy:
    "+.example, *.service.test, exact.test": ipv4
    private.example: ipv6
    dual.example: any
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseDNS(raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]C.TargetIPFamily{
		"www.example":      C.TargetIPv4,
		"api.service.test": C.TargetIPv4,
		"a.b.service.test": C.TargetIPAny,
		"exact.test":       C.TargetIPv4,
		"private.example":  C.TargetIPv6,
		"dual.example":     C.TargetIPAny,
	} {
		if got := cfg.AnswerPolicy.IPFamily.Family(name); got != want {
			t.Errorf("family of %s: got %v, want %v", name, got, want)
		}
	}
}

func TestDNSAnswerIPFamilyConfigurationErrors(t *testing.T) {
	const disabled = "is disabled by the existing DNS/global policy"
	for _, tt := range []struct{ input, want string }{
		{"dns:\n  answer-ip-family-policy: {example: auto}", "expected any, ipv4 or ipv6"},
		{"dns:\n  answer-ip-family-policy: {'*.example,': ipv4}", "empty domain pattern"},
		{"dns:\n  answer-ip-family-policy: {example: ipv4, example: any}", "already defined"},
		{"dns:\n  answer-ip-family-policy: {'+.Example, example': ipv4, '+.example.': any}", `duplicate domain pattern "+.example"`},
		{"ipv6: false\ndns:\n  ipv6: true\n  answer-ip-family-policy: {'*.example, exact.test': ipv6}", disabled},
		{"ipv6: true\ndns:\n  ipv6: false\n  answer-ip-family-policy: {'*.example, exact.test': ipv6}", disabled},
		{"dns:\n  force-qtype-SOA: [1]\n  answer-ip-family-policy: {'*.example, exact.test': ipv4}", disabled},
		{"ipv6: true\ndns:\n  ipv6: true\n  force-qtype-SOA: [28]\n  answer-ip-family-policy: {'*.example, exact.test': ipv6}", disabled},
		{"ipv6: true\ndns:\n  ipv6: true\n  force-AAAA-SOA: true\n  answer-ip-family-policy: {'*.example, exact.test': ipv6}", disabled},
	} {
		raw, err := UnmarshalRawConfig([]byte(tt.input))
		if err == nil {
			_, err = parseDNS(raw, nil)
		}
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("expected error containing %q, got %v for:\n%s", tt.want, err, tt.input)
		}
	}
}
