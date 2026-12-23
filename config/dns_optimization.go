package config

import (
	"fmt"
	"math"
	"time"

	"github.com/metacubex/mihomo/dns"
)

// Keep optional SmartDNS-style tuning next to the existing DNS fields.
// Defaults retain upstream cache behavior and require an eligible DIRECT route
// for automatic probes. Prefetch remains an independent, explicit switch.
func parseDNSOptimizations(raw RawDNS) (dns.SpeedCheckConfig, *dns.CacheOptions, error) {
	speed := dns.SpeedCheckConfig{Disabled: raw.IPSelection != nil && !*raw.IPSelection}
	if raw.CacheMaxSize < 0 {
		return speed, nil, fmt.Errorf("dns.cache-max-size must not be negative")
	}
	if raw.ServeExpiredTTL < 0 || raw.ServeExpiredTTL > math.MaxInt64/int64(time.Second) {
		return speed, nil, fmt.Errorf("dns.serve-expired-ttl must be a non-negative duration in seconds")
	}
	if raw.ServeExpiredPrefetchTime < 0 || raw.ServeExpiredPrefetchTime > math.MaxInt32 {
		return speed, nil, fmt.Errorf("dns.serve-expired-prefetch-time must be between 0 and %d seconds", int64(math.MaxInt32))
	}
	options := &dns.CacheOptions{
		ServeExpired:             true,
		ServeExpiredTTL:          time.Duration(raw.ServeExpiredTTL) * time.Second,
		ServeExpiredReplyTTL:     1,
		Prefetch:                 raw.PrefetchDomain,
		ServeExpiredPrefetchTime: time.Duration(raw.ServeExpiredPrefetchTime) * time.Second,
	}
	if raw.ServeExpired != nil {
		options.ServeExpired = *raw.ServeExpired
	}
	if raw.ServeExpiredReplyTTL != nil {
		if *raw.ServeExpiredReplyTTL < 0 || *raw.ServeExpiredReplyTTL > math.MaxUint32 {
			return speed, nil, fmt.Errorf("dns.serve-expired-reply-ttl must be between 0 and %d seconds", uint64(math.MaxUint32))
		}
		options.ServeExpiredReplyTTL = uint32(*raw.ServeExpiredReplyTTL)
	}
	return speed, options, nil
}
