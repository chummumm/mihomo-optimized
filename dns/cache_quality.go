package dns

import (
	"context"
	"net/netip"
	"strings"

	"github.com/metacubex/mihomo/component/ipquality"
	D "github.com/miekg/dns"
)

// rankCachedAddresses only permutes terminal address records on the private
// copy returned by getMsgFromCache. No cache writes, refreshes or probes.
func (r *Resolver) rankCachedAddresses(ctx context.Context, query, answer *D.Msg) {
	if r.speedChecker == nil || len(answer.Answer) < 2 || queryRoute(ctx) == nil ||
		!answerPolicyCanRewrite(query, answer) || query.Question[0].Qtype == D.TypeHTTPS {
		return
	}
	main, fallback := r.dnsQueryServers(ctx, query)
	if !r.speedCheckEligible(ctx, main, query) {
		return
	}
	if _, explicit := dnsQueryCapabilities(query, nil, fallback); explicit {
		return
	}
	q := query.Question[0]
	chain, ok := speedCheckResponseChain(answer, q)
	if !ok {
		return
	}
	// Bound work even for oversized upstream answers that bypassed selection.
	var slots [defaultMaxReplyIPNum]int
	var ips [defaultMaxReplyIPNum]netip.Addr
	n := 0
	for i, rr := range answer.Answer {
		h := rr.Header()
		if h.Class != D.ClassINET || h.Rrtype != q.Qtype || !strings.EqualFold(h.Name, chain.owner) {
			continue
		}
		ip, ok := speedCheckAddress(rr)
		if !ok || !speedCheckValidIP(ip) || n == len(ips) {
			return
		}
		slots[n], ips[n] = i, ip
		n++
	}
	if n < 2 {
		return
	}
	scope := r.speedChecker.qualityScopeFn(ctx)
	if scope == nil {
		return
	}
	ranked := r.speedChecker.quality.SortCachedIPs(scope, ipquality.NormalizeHost(q.Name), ips[:n])
	// Move whole records, preserving per-record TTLs and duplicate order.
	var records [defaultMaxReplyIPNum]D.RR
	for i, slot := range slots[:n] {
		records[i] = answer.Answer[slot]
	}
	for i, ip := range ranked {
		for j, original := range ips[:n] {
			if records[j] != nil && original == ip {
				answer.Answer[slots[i]], records[j] = records[j], nil
				break
			}
		}
	}
}
