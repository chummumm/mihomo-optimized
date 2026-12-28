package constant

import "math"

// QualifiedGroup reports whether a group has a usable exit, independently
// of the last-resort proxy it would return when dialed directly.
type QualifiedGroup interface {
	UsesMaxDelay() bool
	HasQualifiedProxy(*Qualification) bool
}

// Qualification belongs to one selection. No result is stored on a shared
// proxy. Touch keeps lazy checks active only for actual routing requests.
type Qualification struct {
	Touch bool
	Root  QualifiedGroup // reject a back edge to the group selecting a member
	path  map[QualifiedGroup]bool
}

// QualifiedForTestUrl evaluates the caller's policy against this URL's
// measurement. A child then applies its own policy to its own members.
func (q *Qualification) QualifiedForTestUrl(p Proxy, url string, maxDelay uint16) bool {
	if !p.AliveForTestUrl(url) {
		return false
	}
	if maxDelay != 0 {
		delay := p.LastDelayForTestUrl(url)
		if delay > maxDelay && (delay != math.MaxUint16 || len(p.DelayHistoryForTestUrl(url)) != 0) {
			return false
		}
	}
	return q.HasExit(p)
}

// HasExit follows a group without imposing an additional probe on a
// selector's chosen child. Path membership is local to the current branch.
func (q *Qualification) HasExit(p Proxy) bool {
	g, ok := p.Adapter().(QualifiedGroup)
	if !ok {
		return true
	}
	if g == q.Root || q.path[g] {
		return false
	}
	if q.path == nil {
		q.path = make(map[QualifiedGroup]bool)
	}
	q.path[g] = true
	defer delete(q.path, g)
	return g.HasQualifiedProxy(q)
}
