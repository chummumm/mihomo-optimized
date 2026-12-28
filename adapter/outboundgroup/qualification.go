package outboundgroup

import C "github.com/metacubex/mihomo/constant"

func usesMaxDelay(proxies []C.Proxy) bool {
	for _, p := range proxies {
		if child, ok := p.Adapter().(C.QualifiedGroup); ok && child.UsesMaxDelay() {
			return true
		}
	}
	return false
}

// Only standalone candidate snapshots lack a precomputed group policy.
func (gb *GroupBase) delayPolicyActive(proxies []C.Proxy) bool {
	if gb == nil || len(gb.providers) == 0 {
		return usesMaxDelay(proxies)
	}
	return gb.usesMaxDelay
}

// Do not run a child's routing strategy during traversal. members
// returns an immutable snapshot after releasing getProxiesMutex.
func (gb *GroupBase) hasExit(q *C.Qualification, url string, limit uint16) bool {
	for _, p := range gb.members(q.Touch) {
		if q.QualifiedForTestUrl(p, url, limit) {
			return true
		}
	}
	return false
}

func (f *Fallback) HasQualifiedProxy(q *C.Qualification) bool {
	return f.hasExit(q, f.testUrl, f.maxDelay)
}

func (u *URLTest) HasQualifiedProxy(q *C.Qualification) bool {
	return u.hasExit(q, u.testUrl, u.maxDelay)
}

func (lb *LoadBalance) HasQualifiedProxy(q *C.Qualification) bool {
	return lb.hasExit(q, lb.testUrl, 0)
}

func (s *Selector) HasQualifiedProxy(q *C.Qualification) bool {
	p := s.SelectFrom(s.members(q.Touch), nil, false)
	return p != nil && q.HasExit(p)
}

// Filter before taking the selection lock. Never modify provider-owned
// storage, and keep object identity for tolerance and bootstrap snapshots.
func qualifiedMembers(root C.QualifiedGroup, proxies []C.Proxy, url string, limit uint16, touch bool) []C.Proxy {
	q := C.Qualification{Touch: touch, Root: root}
	var kept []C.Proxy
	for i, p := range proxies {
		if !q.QualifiedForTestUrl(p, url, limit) {
			if kept == nil {
				kept = make([]C.Proxy, i, len(proxies))
				copy(kept, proxies[:i])
			}
		} else if kept != nil {
			kept = append(kept, p)
		}
	}
	if kept == nil {
		return proxies
	}
	return kept
}
