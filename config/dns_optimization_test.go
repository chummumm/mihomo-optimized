package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDNSOptimizationDefaultsAndExplicitValues(t *testing.T) {
	for _, test := range []struct {
		name, fields string
		explicit     bool
	}{
		{"defaults", "", false},
		{"explicit", `  ip-selection: true
  prefetch-domain: true
  serve-expired-prefetch-time: 60
  serve-expired: false
  serve-expired-ttl: 604800
  serve-expired-reply-ttl: 0
`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := UnmarshalRawConfig([]byte("dns-rule-routing: true\ndns:\n  enable: true\n  nameserver: [192.0.2.53]\n  direct-nameserver: [198.51.100.53]\n" + test.fields))
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseDNS(raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.CacheOptions == nil {
				t.Fatal("cache options were not wired")
			}
			if test.explicit {
				if got.SpeedCheck.Disabled || !got.CacheOptions.Prefetch || got.CacheOptions.ServeExpiredPrefetchTime != time.Minute || got.CacheOptions.ServeExpired || got.CacheOptions.ServeExpiredTTL != 7*24*time.Hour || got.CacheOptions.ServeExpiredReplyTTL != 0 {
					t.Fatalf("explicit DNS options lost: %+v %+v", got.SpeedCheck, got.CacheOptions)
				}
			} else if got.SpeedCheck.Disabled || got.CacheOptions.Prefetch || got.CacheOptions.ServeExpiredPrefetchTime != 8*time.Hour || !got.CacheOptions.ServeExpired || got.CacheOptions.ServeExpiredTTL != 0 || got.CacheOptions.ServeExpiredReplyTTL != 1 {
				t.Fatalf("upgrade changed default behavior: %+v %+v", got.SpeedCheck, got.CacheOptions)
			}
		})
	}
}

func TestDNSOptimizationRejectsInvalidConfiguration(t *testing.T) {
	for _, test := range []struct{ field, want string }{
		{"serve-expired-ttl: -1", "serve-expired-ttl"},
		{"serve-expired-ttl: 9223372036854775807", "serve-expired-ttl"},
		{"serve-expired-prefetch-time: -1", "serve-expired-prefetch-time"},
		{"serve-expired-prefetch-time: 2147483648", "serve-expired-prefetch-time"},
		{"serve-expired-reply-ttl: -1", "serve-expired-reply-ttl"},
		{"serve-expired-reply-ttl: 4294967296", "serve-expired-reply-ttl"},
		{"cache-max-size: -1", "cache-max-size"},
	} {
		t.Run(test.field, func(t *testing.T) {
			raw, err := UnmarshalRawConfig([]byte("dns:\n  " + test.field + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = parseDNS(raw, nil); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("invalid option %q accepted or unclear error: %v", test.field, err)
			}
		})
	}
}

func TestDNSOptimizationPrefetchSwitchPreservesOtherDefaults(t *testing.T) {
	for _, test := range []struct {
		name, fields string
		enabled      bool
		period       time.Duration
	}{
		{"omitted", "", false, 8 * time.Hour},
		{"enabled", "  prefetch-domain: true\n", true, 8 * time.Hour},
		{"disabled", "  prefetch-domain: false\n", false, 8 * time.Hour},
		{"omitted-with-short-retention", "  serve-expired-ttl: 60\n", false, 8 * time.Hour},
		{"explicit-zero", "  prefetch-domain: true\n  serve-expired-prefetch-time: 0\n", true, 0},
		{"one-second", "  prefetch-domain: true\n  serve-expired-prefetch-time: 1\n", true, time.Second},
		{"one-minute", "  prefetch-domain: true\n  serve-expired-prefetch-time: 60\n", true, time.Minute},
		{"largest-interval", "  prefetch-domain: true\n  serve-expired-prefetch-time: 2147483647\n", true, 2147483647 * time.Second},
		{"interval-does-not-enable-prefetch", "  serve-expired-prefetch-time: 60\n", false, time.Minute},
		{"explicitly-disabled-with-interval", "  prefetch-domain: false\n  serve-expired-prefetch-time: 60\n", false, time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := UnmarshalRawConfig([]byte("dns:\n  enable: true\n  nameserver: [192.0.2.53]\n" + test.fields))
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseDNS(raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.CacheOptions.Prefetch != test.enabled || got.CacheOptions.ServeExpiredPrefetchTime != test.period {
				t.Fatalf("prefetch switch/interval was ignored or enabled background work implicitly: %+v", got.CacheOptions)
			}
			if !got.CacheOptions.ServeExpired || got.CacheOptions.ServeExpiredTTL != time.Duration(raw.DNS.ServeExpiredTTL)*time.Second || got.CacheOptions.ServeExpiredReplyTTL != 1 || got.SpeedCheck.Disabled {
				t.Fatal("prefetch switch changed independent Mihomo cache/probe defaults")
			}
		})
	}
}

func TestDNSOptimizationRemovedPrefetchModeRequiresMigration(t *testing.T) {
	for _, test := range []struct{ key, value string }{
		{"prefetch-mode", `"smartdns"`},
	} {
		for _, value := range []string{test.value, "null"} {
			t.Run("YAML/"+test.key+"/"+value, func(t *testing.T) {
				_, err := UnmarshalRawConfig([]byte("dns:\n  " + test.key + ": " + value + "\n"))
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(test.key)) {
					t.Fatalf("removed option silently accepted or unclear migration error: %v", err)
				}
			})
			t.Run("JSON/"+test.key+"/"+value, func(t *testing.T) {
				var raw RawDNS
				err := json.Unmarshal([]byte(`{"`+test.key+`":`+value+`}`), &raw)
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(test.key)) {
					t.Fatalf("removed JSON option silently accepted or unclear migration error: %v", err)
				}
			})
			t.Run("YAML-merge/"+test.key+"/"+value, func(t *testing.T) {
				document := "defaults: &defaults {" + test.key + ": " + value + "}\ndns:\n  <<: *defaults\n  prefetch-domain: true\n"
				_, err := UnmarshalRawConfig([]byte(document))
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(test.key)) {
					t.Fatalf("YAML merge hid a removed option: %v", err)
				}
			})
		}
	}
}
