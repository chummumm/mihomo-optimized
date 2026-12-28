package provider

import (
	"context"
	"time"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/common/utils"
	C "github.com/metacubex/mihomo/constant"
)

type stableProbeGroup interface {
	C.QualifiedGroup
	SharedProbeTarget(url string, timeout time.Duration, status string, touch bool) C.Proxy
}

// probePath resolves a chain only when all hops use the same test policy.
// A nil target means the chain is unqualified or cyclic. Unsupported routes
// keep their original group probe, without guessing an exit.
func probePath(root C.Proxy, url string, timeout time.Duration, status string, touch bool) (C.Proxy, []*adapter.Proxy) {
	var path []*adapter.Proxy
	p := root
	for {
		proxy, ok := p.(*adapter.Proxy)
		if !ok {
			return root, nil
		}
		group, ok := proxy.Adapter().(C.QualifiedGroup)
		if !ok {
			return p, path
		}
		for _, ancestor := range path {
			if ancestor == proxy {
				return nil, nil
			}
		}
		// Touch even skipped subgroups so lazy checks can discover recovery.
		if group.UsesMaxDelay() && !group.HasQualifiedProxy(&C.Qualification{Root: group, Touch: touch}) {
			return nil, nil
		}
		stable, ok := group.(stableProbeGroup)
		if !ok {
			return root, nil
		}
		next := stable.SharedProbeTarget(url, timeout, status, touch)
		if next == nil {
			return root, nil
		}
		path = append(path, proxy)
		p = next
	}
}

func (g *probeGroup) check(ctx context.Context, p C.Proxy, url string, timeout time.Duration, status utils.IntRanges[uint16], fresh bool) string {
	if ctx.Err() != nil {
		return "canceled"
	}
	target := p
	var path []*adapter.Proxy
	policy := status.String()
	if !fresh {
		target, path = probePath(p, url, timeout, policy, true)
		if target == nil {
			return "unqualified"
		}
	}
	key := probeKey{target, url, timeout, policy, adapter.UnifiedDelay.Load()}
	// A recently reselected exit can have an older cached result than the
	// group's previous exit. In this case get a new sample for the current exit.
	var latest time.Time
	for _, hop := range path {
		if stamp := hop.LastProbeTime(url); stamp.After(latest) {
			latest = stamp
		}
	}
	source, call := g.measure(ctx, key, status, fresh, latest)
	if call == nil || len(path) == 0 {
		return source
	}
	// Results can arrive after a manual selection, provider update, or
	// failover. Re-resolve without touching timers before publishing.
	current, chain := probePath(p, url, timeout, policy, false)
	if target != current || len(path) != len(chain) || ctx.Err() != nil {
		return "changed"
	}
	for i, hop := range path {
		if hop != chain[i] {
			return "changed"
		}
	}
	for i := len(path) - 1; i >= 0; i-- {
		path[i].RecordProbe(url, call.result)
	}
	return "exit-" + source
}
