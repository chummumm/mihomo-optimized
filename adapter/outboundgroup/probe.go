package outboundgroup

import (
	"strings"
	"time"

	C "github.com/metacubex/mihomo/constant"
)

// SharedProbeTarget is deliberately limited to groups with a stable exit.
// Load balancing depends on request metadata and must use normal dialing.
func (f *Fallback) SharedProbeTarget(url string, timeout time.Duration, status string, touch bool) C.Proxy {
	return sharedProbeTarget(f, url, timeout, status, touch)
}

func (u *URLTest) SharedProbeTarget(url string, timeout time.Duration, status string, touch bool) C.Proxy {
	return sharedProbeTarget(u, url, timeout, status, touch)
}

func sharedProbeTarget(group ProxyGroup, url string, timeout time.Duration, status string, touch bool) C.Proxy {
	testURL, expected, budget := ProbeOptions(group)
	if strings.TrimSpace(testURL) != url || budget != timeout || expected.String() != status {
		return nil
	}
	member := group.Unwrap(nil, touch)
	if member == nil {
		return nil
	}
	// A subscription may use a different timeout or status policy than
	// the group. Only pin a member which the provider actually checks.
	for _, pd := range group.Providers() {
		if checker, ok := pd.(interface {
			MatchesProbe(C.Proxy, string, time.Duration, string) bool
		}); ok && checker.MatchesProbe(member, url, timeout, status) {
			return member
		}
	}
	return nil
}

// A selector has no policy of its own. Only pass through to a selected
// subgroup which can establish its own automatic measurement policy.
func (s *Selector) SharedProbeTarget(_ string, _ time.Duration, _ string, touch bool) C.Proxy {
	member := s.selectedProxy(touch)
	if member != nil {
		if _, ok := member.Adapter().(C.QualifiedGroup); ok {
			return member
		}
	}
	return nil
}
