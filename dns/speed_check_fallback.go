package dns

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"net/netip"
	"strings"

	"github.com/metacubex/mihomo/component/ipquality"
	D "github.com/miekg/dns"
)

// When all active probes fail (e.g. non-443/80 or UDP-only services), still
// honor fresh passive DIRECT data-plane quality observations if available so
// known-good IPs lead and circuit-broken/lossy IPs move behind healthy ones.
// Uses AssessPassive so stored active probe scores from other domains never
// leak into passive fallback, and enforces the same valid-IP filter and 256
// unique candidate cap as active probing.
func speedCheckPassiveAnswer(ctx context.Context, first *D.Msg, question D.Question, responses []*D.Msg, store *ipquality.Store, scopeFn func(netip.Addr) ipquality.Scope, host string, limit int) *D.Msg {
	if store == nil || scopeFn == nil || first == nil || question.Qtype == D.TypeHTTPS {
		return nil
	}
	chain, valid := speedCheckResponseChain(first, question)
	if !valid || speedCheckProtected(first) {
		return nil
	}
	if limit == 0 {
		limit = defaultMaxReplyIPNum
	}
	type entry struct {
		ip      netip.Addr
		record  D.RR
		minTTL  uint32
		sources map[*D.Msg]bool
	}
	byIP := make(map[netip.Addr]*entry)
	var ips []netip.Addr
	anyPassive := false
	for _, response := range responses {
		other, ok := speedCheckResponseChain(response, question)
		if !ok || speedCheckProtected(response) || !chain.matches(other) {
			continue
		}
		for _, rr := range response.Answer {
			if !speedCheckTerminalAddress(rr, chain.owner, question.Qtype) {
				continue
			}
			ip, ok := speedCheckAddress(rr)
			if !ok || !speedCheckValidIP(ip) {
				continue
			}
			if existing := byIP[ip]; existing != nil {
				if rr.Header().Ttl < existing.minTTL {
					existing.minTTL = rr.Header().Ttl
				}
				existing.sources[response] = true
				continue
			}
			if len(byIP) >= maxSpeedCheckCandidates {
				continue
			}
			if !anyPassive {
				if a := store.AssessPassive(scopeFn(ip), host, ip); a.HasPassive || a.ConsecutiveFailures > 0 {
					anyPassive = true
				}
			}
			byIP[ip] = &entry{ip: ip, record: rr, minTTL: rr.Header().Ttl, sources: map[*D.Msg]bool{response: true}}
			ips = append(ips, ip)
		}
	}
	if !anyPassive || len(ips) == 0 {
		return nil
	}
	sorted := store.SortIPsPassiveWithScope(scopeFn, host, ips)
	if len(sorted) > limit {
		sorted = sorted[:limit]
	}
	message := first.Copy()
	records := make([]D.RR, 0, len(sorted))
	contributing := map[*D.Msg]bool{first: true}
	for _, ip := range sorted {
		item := byIP[ip]
		copied := D.Copy(item.record)
		copied.Header().Ttl = item.minTTL
		records = append(records, copied)
		for src := range item.sources {
			contributing[src] = true
		}
	}
	message.Answer = speedCheckReplaceAddresses(message.Answer, chain.owner, question.Qtype, records)
	aliasTTLs := make(map[speedCheckAlias]uint32)
	for src := range contributing {
		inheritDNSAnswerLifetime(ctx, message, src)
		for _, rr := range src.Answer {
			if cname, ok := rr.(*D.CNAME); ok && cname.Hdr.Class == D.ClassINET {
				alias := speedCheckAlias{strings.ToLower(cname.Hdr.Name), strings.ToLower(cname.Target)}
				if ttl, exists := aliasTTLs[alias]; !exists || cname.Hdr.Ttl < ttl {
					aliasTTLs[alias] = cname.Hdr.Ttl
				}
			}
		}
	}
	for _, rr := range message.Answer {
		if cname, ok := rr.(*D.CNAME); ok && cname.Hdr.Class == D.ClassINET {
			alias := speedCheckAlias{strings.ToLower(cname.Hdr.Name), strings.ToLower(cname.Target)}
			if ttl, exists := aliasTTLs[alias]; exists && ttl < cname.Hdr.Ttl {
				cname.Hdr.Ttl = ttl
			}
		}
	}
	return message
}

// Repeated addresses from independent valid answers are useful when probing
// yields no measurements. Count each upstream answer once per address and
// never combine votes across incompatible alias paths. With no agreement,
// retain the normal first valid answer instead of inventing reachability.
func speedCheckUnmeasuredAnswer(ctx context.Context, first *D.Msg, question D.Question, responses []*D.Msg, limit int) *D.Msg {
	// A service binding's hints cannot be voted on independently of its
	// endpoint and TLS parameters. No successful probe means no hint rewrite.
	if question.Qtype == D.TypeHTTPS {
		return first
	}
	type vote struct {
		candidate speedCheckCandidate
		count     int
	}
	type voteKey struct {
		chain [32]byte
		ip    netip.Addr
	}
	votes := make(map[voteKey]*vote)
	var best *vote
	for _, response := range responses {
		chain, valid := speedCheckResponseChain(response, question)
		if !valid || speedCheckProtected(response) {
			continue
		}
		var identity []byte
		for _, link := range chain.links {
			for _, name := range []string{link.owner, link.target} {
				identity = binary.BigEndian.AppendUint32(identity, uint32(len(name)))
				identity = append(identity, name...)
			}
		}
		identity = append(identity, chain.owner...)
		chainKey := sha256.Sum256(identity)
		seen := make(map[netip.Addr]bool)
		for _, candidate := range speedCheckCandidates(response, question) {
			if seen[candidate.ip] {
				continue
			}
			seen[candidate.ip] = true
			key := voteKey{chain: chainKey, ip: candidate.ip}
			current := votes[key]
			if current == nil {
				if len(votes) >= maxSpeedCheckCandidates {
					continue
				}
				current = &vote{candidate: candidate}
				votes[key] = current
			}
			current.count++
			if best == nil || current.count > best.count {
				best = current
			}
		}
	}
	if best != nil && best.count >= 2 {
		// A zero score is local to this selection helper, not a successful
		// probe: it is never published as RTT or address-family evidence.
		return speedCheckAnswer(ctx, speedCheckResult{candidate: best.candidate}, question, responses,
			map[speedCheckEndpointKey]speedCheckMeasurement{best.candidate.endpointKey(): {score: 0}}, 1)
	}
	answer := speedCheckLimitAnswer(first, question, limit)
	inheritDNSAnswerLifetime(ctx, answer, first)
	return answer
}
