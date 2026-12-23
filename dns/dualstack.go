package dns

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"github.com/metacubex/mihomo/component/ipquality"
	C "github.com/metacubex/mihomo/constant"

	D "github.com/miekg/dns"
)

// Internal family selection policy. Production keeps A records available.
type dualStackConfig struct {
	Enabled   bool
	Threshold time.Duration
}

type dnsProbeMeasurementsKey struct{}

type dualStackMeasurements struct {
	mu     sync.Mutex
	rtts   map[netip.Addr]time.Duration
	tiers  map[netip.Addr]ipquality.ProbeTier
	failed map[netip.Addr]bool
}

func (m *dualStackMeasurements) observeTiered(ip netip.Addr, rtt time.Duration, tier ipquality.ProbeTier, err error) {
	if err != nil {
		// A skipped probe, permission failure or canceled waiter does not
		// prove that a destination is unreachable. Only an actual network
		// failure or an attempted probe's timeout can prefer the other family.
		var networkError net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) || errors.Is(err, syscall.ETIMEDOUT) ||
			errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
			m.mu.Lock()
			if m.failed == nil {
				m.failed = make(map[netip.Addr]bool)
			}
			m.failed[ip] = true
			m.mu.Unlock()
		}
		return
	}
	if rtt < 0 {
		return
	}
	m.mu.Lock()
	if m.tiers == nil {
		m.tiers = make(map[netip.Addr]ipquality.ProbeTier)
	}
	// The exchange publishes a running mean, including failed confirmation attempts.
	if tier >= m.tiers[ip] {
		m.rtts[ip] = rtt
		m.tiers[ip] = tier
	}
	m.mu.Unlock()
}

func (m *dualStackMeasurements) unreachable(query, response *D.Msg) bool {
	if !speedCheckResponseMatches(query, response) || !answerPolicyCanRewrite(query, response) {
		return false
	}
	candidates := speedCheckCandidates(response, query.Question[0])
	if len(candidates) == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, candidate := range candidates {
		if _, measured := m.rtts[candidate.ip]; measured || !m.failed[candidate.ip] {
			return false
		}
	}
	return true
}

func (m *dualStackMeasurements) fastest(query, response *D.Msg) (time.Duration, bool) {
	best, _, found := m.fastestWithTier(query, response)
	return best, found
}

func (m *dualStackMeasurements) fastestWithTier(query, response *D.Msg) (time.Duration, ipquality.ProbeTier, bool) {
	if !speedCheckResponseMatches(query, response) || response.CheckingDisabled || speedCheckProtected(response) {
		return 0, ipquality.ProbeTierNone, false
	}
	if opt := response.IsEdns0(); opt != nil && opt.Do() {
		return 0, ipquality.ProbeTierNone, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var best time.Duration
	var bestTier ipquality.ProbeTier
	found := false
	for _, candidate := range speedCheckCandidates(response, query.Question[0]) {
		if rtt, ok := m.rtts[candidate.ip]; ok {
			tier := m.tiers[candidate.ip]
			if !found || tier > bestTier || (tier == bestTier && rtt < best) {
				best, bestTier, found = rtt, tier, true
			}
		}
	}
	return best, bestTier, found
}

type dualStackExchangeResult struct {
	message *D.Msg
	cache   bool
	err     error
}

// Owned by the primary exchange goroutine. A result consumed for an early
// response remains available for the final decision, so neither phase waits
// on an already consumed channel. Unknown measurements never suppress a family.
type dualStackDecision struct {
	query, otherQuery *D.Msg
	primary, other    *dualStackMeasurements
	threshold         time.Duration
	pending           <-chan dualStackExchangeResult
	auxiliary         dualStackExchangeResult
	ready             bool
	pool              string
	otherCached       bool
}

func (d *dualStackDecision) collect() bool {
	if !d.ready {
		select {
		case d.auxiliary = <-d.pending:
			d.ready = true
		default:
		}
	}
	return d.ready
}

func (d *dualStackDecision) prefer(message *D.Msg, cache bool) (*D.Msg, bool) {
	if !d.ready || d.auxiliary.err != nil {
		return message, cache
	}
	primaryRTT, primaryTier, primaryMeasured := d.primary.fastestWithTier(d.query, message)
	otherRTT, otherTier, otherMeasured := d.other.fastestWithTier(d.otherQuery, d.auxiliary.message)
	if !otherMeasured || (!primaryMeasured && !d.primary.unreachable(d.query, message)) {
		return message, cache
	}
	// Never let a plain HTTP fallback family suppress a
	// verified-TLS family solely because HTTP skips the TLS handshake RTT.
	if primaryMeasured && primaryTier > otherTier {
		return message, cache
	}
	if primaryMeasured && primaryRTT-otherRTT < d.threshold {
		return message, cache
	}
	return dualStackNoData(d.query, message), false
}

func (d *dualStackDecision) answer(ctx context.Context, positive *D.Msg, cache bool) (*D.Msg, bool) {
	message, cache := d.prefer(positive, cache)
	inheritDNSAnswerSources(ctx, message, positive)
	selection := &dnsDualStackSelection{positive: positive, measurements: d.primary, pool: d.pool}
	if d.ready {
		selection.otherQuery, selection.other, selection.otherMeasurements = d.otherQuery, d.auxiliary, d.other
		selection.otherCached = d.otherCached
	}
	recordDNSDualStackSelection(ctx, message, selection)
	return message, cache
}

// exchangeDualStackWithProbe shares the original query's upstream pool, route
// and optimization deadline with one auxiliary question. It never calls the
// resolver recursively or selects a second outbound. The owning resolver may
// commit the selected positive pair, under its ordinary generation/write lock.
// The shared worker pool bounds all probes across both families and callers.
func (s *directSpeedChecker) exchangeDualStackWithProbe(ctx context.Context, clients []dnsClient, query *D.Msg, probe speedCheckProbe, config dualStackConfig) (*D.Msg, bool, error) {
	if speedCheckAddressQuestion(query) {
		clients = s.shareCandidateClients(ctx, clients)
	}
	eligible := s != nil && probe != nil && config.Enabled && speedCheckAddressQuestion(query)
	if route := queryRoute(ctx); route != nil && (route.plan == nil || (route.plan.Type() != C.Direct && route.plan.Type() != C.Compatible)) {
		eligible = false
	}
	if !eligible {
		return s.ExchangeWithProbe(ctx, clients, query, probe)
	}

	ctx = withSpeedCheckDeadline(ctx, s.timeout)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	other := query.Copy()
	other.Question[0].Qtype = D.TypeA
	primaryMeasurements := &dualStackMeasurements{rtts: make(map[netip.Addr]time.Duration)}
	otherMeasurements := &dualStackMeasurements{rtts: make(map[netip.Addr]time.Duration)}
	otherResult := make(chan dualStackExchangeResult, 1)
	decision := dualStackDecision{
		query: query, otherQuery: other, primary: primaryMeasurements,
		other: otherMeasurements, threshold: config.Threshold, pending: otherResult,
		pool: dnsDualStackPool(clients),
	}
	compare := query.Question[0].Qtype == D.TypeAAAA
	if compare {
		if cached, measurements, hit := cachedDNSDualStackFamily(ctx, clients, other); hit {
			decision.auxiliary, decision.other = cached, measurements
			decision.ready, decision.otherCached = true, true
		}
	}
	// Timer and request-triggered refreshes update only the demanded family.
	// They may use existing measurements but never generate auxiliary demand.
	if compare && !decision.ready && !cacheBackground(ctx) {
		go func() {
			// The auxiliary family cannot answer the caller's question. Complete
			// its bounded comparison for the final cache result, without emitting
			// an early response or starting a second background continuation.
			auxiliaryCtx := withDNSEarlyResponse(ctx, nil)
			auxiliaryCtx = context.WithValue(auxiliaryCtx, dnsFullComparisonKey{}, true)
			message, cache, err := s.ExchangeWithProbe(context.WithValue(auxiliaryCtx, dnsProbeMeasurementsKey{}, otherMeasurements), clients, other, probe)
			otherResult <- dualStackExchangeResult{message, cache, err}
		}()
	} else if !decision.ready {
		decision.ready = true // no auxiliary exchange to wait for
	}
	earlyReturned := false
	primaryCtx := context.WithValue(ctx, dnsEarlyReturnKey{}, &earlyReturned)
	deliver, _ := ctx.Value(dnsEarlyResponseKey{}).(dnsEarlyResponse)
	primaryCtx = withDNSEarlyResponse(primaryCtx, func(message *D.Msg) bool {
		decision.collect()
		early, _ := decision.answer(primaryCtx, message, true)
		return deliver != nil && deliver(early)
	})
	message, cache, err := s.ExchangeWithProbe(context.WithValue(primaryCtx, dnsProbeMeasurementsKey{}, primaryMeasurements), clients, query, probe)
	if err != nil {
		return message, cache, err
	}
	if earlyReturned {
		// The caller declined continuation. Use an already completed and
		// reliably measured other family, but never wait to obtain evidence.
		decision.collect()
		message, cache = decision.answer(ctx, message, cache)
		return message, cache, nil
	}
	_, primaryMeasured := primaryMeasurements.fastest(query, message)
	if !primaryMeasured && !primaryMeasurements.unreachable(query, message) {
		decision.collect()
		message, cache = decision.answer(ctx, message, cache)
		return message, cache, nil // Unknown speed and signed answers are never filtered.
	}
	if decision.collect() {
		message, cache = decision.answer(ctx, message, cache)
		return message, cache, nil
	}
	wait := time.NewTimer(time.Until(speedCheckDeadline(ctx, s.timeout)))
	defer wait.Stop()
	select {
	case decision.auxiliary = <-otherResult:
		decision.ready = true
	case <-wait.C:
		// Prefer a completed auxiliary result when completion and the
		// optimization deadline become ready together. Otherwise retain the
		// primary answer; its normal DNS budget was never shortened.
		select {
		case decision.auxiliary = <-otherResult:
			decision.ready = true
		default:
			message, cache = decision.answer(ctx, message, cache)
			return message, cache, nil
		}
	case <-ctx.Done():
		select {
		case decision.auxiliary = <-otherResult:
			decision.ready = true
		default:
			message, cache = decision.answer(ctx, message, cache)
			return message, cache, nil
		}
	}
	message, cache = decision.answer(ctx, message, cache)
	return message, cache, nil
}

func dualStackNoData(query, original *D.Msg) *D.Msg {
	message := new(D.Msg).SetReply(query)
	message.RecursionAvailable = original.RecursionAvailable
	// A zero-TTL SOA gives a transient NODATA answer without claiming that the
	// domain does not exist. In particular, this measured preference must not
	// become a negative entry eligible for seven days of serve-expired reuse.
	message.Ns = []D.RR{&D.SOA{
		Hdr: D.RR_Header{Name: query.Question[0].Name, Rrtype: D.TypeSOA, Class: D.ClassINET, Ttl: 0},
		Ns:  ".", Mbox: ".", Minttl: 0,
	}}
	if opt := original.IsEdns0(); opt != nil {
		message.Extra = []D.RR{D.Copy(opt)}
	}
	return message
}
