package dns

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sort"
	"time"

	"github.com/metacubex/mihomo/component/ipquality"
)

const (
	// A silent port 443 must not consume the whole budget. This is a hedge, not
	// a preference: a plain HTTP answer never outranks a TLS one.
	plainProbeHedge = 300 * time.Millisecond
	// One lucky handshake says nothing about loss or jitter. The leaders are
	// sampled this many times in total once the client has been answered.
	confirmSamples    = 3
	confirmCandidates = 3
)

// speedCheckEndpointKey uniquely identifies one probed destination endpoint.
// For A/AAAA queries port is 0; for HTTPS ServiceMode bindings port is the
// binding's effective target port (default 443 or SVCBPort) so distinct
// bindings sharing an IP never cross-contaminate measurements.
type speedCheckEndpointKey struct {
	ip   netip.Addr
	port uint16
}

type speedCheckAttempt struct {
	ticket    *dnsProbeTicket
	candidate speedCheckCandidate
	started   time.Time
	plain     bool
	confirm   bool
}

type speedCheckAttemptResult struct {
	id  uint64
	rtt time.Duration
	err error
}

type speedCheckSample struct {
	tier  ipquality.ProbeTier
	total time.Duration
	count int
}

// One query controls its probes; only an individual IP+name+port probe is
// shared. All fields except the buffered results channel belong to the
// exchange loop.
type speedCheckStages struct {
	scopeFn     func(netip.Addr) ipquality.Scope
	scores      map[speedCheckEndpointKey]speedCheckMeasurement
	checker     *directSpeedChecker
	ctx         context.Context
	probe       speedCheckProbe
	host        string
	results     chan speedCheckAttemptResult
	attempts    map[uint64]speedCheckAttempt
	candidates  map[speedCheckEndpointKey]speedCheckCandidate
	order       []speedCheckEndpointKey
	plain       map[speedCheckEndpointKey]bool
	samples     map[speedCheckEndpointKey]speedCheckSample
	serial      uint64
	round       int
	firstStart  time.Time
	measuredTLS bool
	admitted    bool
	blocked     bool
	skipped     bool
}

func newSpeedCheckStages(ctx context.Context, checker *directSpeedChecker, host string, probe speedCheckProbe) *speedCheckStages {
	scopeFn := checker.qualityScopeFn(ctx)
	return &speedCheckStages{
		scopeFn: scopeFn,
		scores:  make(map[speedCheckEndpointKey]speedCheckMeasurement),
		checker: checker, ctx: ctx, host: host, probe: probe, round: 1,
		// Two ports per candidate and the bounded repeats can never block a worker.
		results:    make(chan speedCheckAttemptResult, 2*maxSpeedCheckCandidates+confirmSamples*confirmCandidates),
		attempts:   make(map[uint64]speedCheckAttempt),
		candidates: make(map[speedCheckEndpointKey]speedCheckCandidate),
		plain:      make(map[speedCheckEndpointKey]bool),
		samples:    make(map[speedCheckEndpointKey]speedCheckSample),
	}
}

// Prefer historically reliable addresses when a batch competes for limited
// workers. Only reorder probe submissions, never the original DNS records.
func (s *speedCheckStages) addBatch(batch []speedCheckCandidate) {
	if s.scopeFn != nil && len(batch) > 1 && len(batch) <= maxSpeedCheckCandidates && batch[0].port == 0 {
		ips := make([]netip.Addr, 0, len(batch))
		for _, c := range batch {
			ips = append(ips, c.ip)
		}
		for _, ip := range s.checker.quality.SortIPsWithScope(s.scopeFn, s.host, ipquality.ProtocolTCP, ips) {
			s.add(speedCheckCandidate{ip: ip, response: batch[0].response})
		}
		return
	}
	for _, c := range batch {
		s.add(c)
	}
}

// Every address starts with TLS, including one learned late from a slower
// upstream after earlier addresses have already failed.
func (s *speedCheckStages) add(candidate speedCheckCandidate) {
	key := candidate.endpointKey()
	if _, seen := s.candidates[key]; seen || len(s.candidates) >= maxSpeedCheckCandidates {
		return
	}
	s.candidates[key] = candidate
	s.order = append(s.order, key)
	if candidate.port != 0 {
		s.plain[key] = true
	}
	if !s.start(candidate, false, false) {
		s.plain[key] = true
	}
}

// hasChoice reports whether the known and the new candidates name at least two
// different addresses.
func (s *speedCheckStages) hasChoice(candidates []speedCheckCandidate) bool {
	if len(s.order) > 1 {
		return true
	}
	for _, candidate := range candidates {
		if candidate.endpointKey() != candidates[0].endpointKey() || (len(s.order) == 1 && candidate.endpointKey() != s.order[0]) {
			return true
		}
	}
	return false
}

func (s *speedCheckStages) hedge() time.Duration {
	if half := s.checker.timeout / 2; half < plainProbeHedge {
		return half
	}
	return plainProbeHedge
}

// Port 80 is consulted only while no address has completed TLS.
func (s *speedCheckStages) canAdvance() bool {
	return !s.measuredTLS && !s.blocked && s.admitted && len(s.plain) < len(s.order)
}

func (s *speedCheckStages) pendingTLS() bool {
	for _, attempt := range s.attempts {
		if !attempt.plain {
			return true
		}
	}
	return false
}

func (s *speedCheckStages) advance(now time.Time) {
	if !s.canAdvance() || s.ctx.Err() != nil || (s.pendingTLS() && now.Sub(s.firstStart) < s.hedge()) {
		return
	}
	started := false
	for _, ip := range s.order {
		if !s.plain[ip] {
			s.plain[ip] = true
			started = s.start(s.candidates[ip], true, false) || started
		}
	}
	if !started && len(s.attempts) == 0 {
		// Another query owns the remaining workers. Preserve the valid DNS
		// answer instead of creating a backlog behind unrelated requests.
		s.blocked = true
	}
}

func (s *speedCheckStages) start(candidate speedCheckCandidate, plain, confirm bool) bool {
	s.serial++
	id := s.serial
	mode := speedCheckMode{port: tlsProbePort, serverName: s.host}
	if candidate.port != 0 {
		mode.port = candidate.port
	}
	if plain {
		mode.method = probeMethodHTTP
		mode.port = plainProbePort
	}
	key := dnsProbeScope(s.ctx, candidate.ip)
	if key != "" {
		key += "|" + mode.String() + "|sni:" + s.host
		if confirm {
			// A repeat must be a new handshake, never the shared first sample.
			key += "|" + string(rune('0'+s.round))
		}
	}
	work := func(ctx context.Context) (time.Duration, error) {
		rtt, err := s.probe(ctx, candidate.ip, mode)
		// Count the physical handshake once, not each pooled waiter or cache hit.
		if !plain && mode.port == tlsProbePort && s.scopeFn != nil && dnsProbeContextActive(ctx) &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, errDNSProbeNotStarted) &&
			!errors.Is(err, errDNSProbeClosed) && !errors.Is(err, errDNSProbeBusy) {
			s.checker.quality.ObserveTLSOutcome(s.scopeFn(candidate.ip), s.host, candidate.ip, err == nil)
		}
		return rtt, err
	}
	deliver := func(rtt time.Duration, err error) { s.results <- speedCheckAttemptResult{id: id, rtt: rtt, err: err} }
	ticket, err := s.checker.pool.submit(s.ctx, key, work, deliver)
	if errors.Is(err, errDNSProbeBusy) && plain {
		// A full pool must not let a silent port 443 consume every worker.
		// Cancel only our old waiters; other queries keep their work.
		for _, old := range s.waitingTLS() {
			attempt := s.attempts[old]
			if canceled, _ := attempt.ticket.detach(); canceled {
				delete(s.attempts, old)
			}
			ticket, err = s.checker.pool.submit(s.ctx, key, work, deliver)
			if !errors.Is(err, errDNSProbeBusy) {
				break
			}
		}
	}
	if err != nil {
		if !confirm {
			s.skipped = true
		}
		return false
	}
	now := time.Now()
	if !plain && !confirm && !s.pendingTLS() {
		s.firstStart = now
	}
	s.admitted = true
	s.attempts[id] = speedCheckAttempt{ticket: ticket, candidate: candidate, started: now, plain: plain, confirm: confirm}
	return true
}

func (s *speedCheckStages) waitingTLS() []uint64 {
	var ids []uint64
	for id, attempt := range s.attempts {
		if !attempt.plain && attempt.ticket != nil {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (s *speedCheckStages) record(result speedCheckAttemptResult) {
	a, ok := s.attempts[result.id]
	if !ok {
		return
	}
	delete(s.attempts, result.id)
	if errors.Is(result.err, errDNSProbeBusy) || errors.Is(result.err, errDNSProbeNotStarted) || errors.Is(result.err, errDNSProbeClosed) || errors.Is(result.err, context.Canceled) {
		return
	}
	key := a.candidate.endpointKey()
	tier := ipquality.ProbeTierTLS
	if a.plain {
		tier = ipquality.ProbeTierHTTP
	}
	if result.err != nil && !a.confirm {
		if s.scopeFn != nil && key.port == 0 {
			s.checker.quality.ObserveActiveProbe(s.scopeFn(key.ip), s.host, key.ip, tier, 0, result.err)
		}
		if m, _ := s.ctx.Value(dnsProbeMeasurementsKey{}).(*dualStackMeasurements); m != nil {
			m.observeTiered(key.ip, 0, tier, result.err)
		}
		return
	}
	if result.rtt < 0 {
		return
	}
	sample := s.samples[key]
	if a.confirm {
		if result.err != nil {
			result.rtt = time.Second
		}
		sample.total += result.rtt
		sample.count++
	} else {
		if sample.tier >= tier {
			return
		}
		if !a.plain {
			s.measuredTLS = true
		}
		sample = speedCheckSample{tier: tier, total: result.rtt, count: 1}
	}
	s.samples[key] = sample
	mean := sample.total / time.Duration(sample.count)
	score := speedCheckMeasurement{score: mean, tier: tier}
	if s.scopeFn != nil && (key.port == 0 || key.port == tlsProbePort) {
		scope := s.scopeFn(key.ip)
		// Publish the same mean used for DNS so the dialer sees losses too.
		s.checker.quality.ObserveActiveProbe(scope, s.host, key.ip, tier, mean, result.err)
		quality := s.checker.quality.CombineScore(scope, s.host, key.ip, mean, tier)
		score.score, score.degraded = quality.EffectiveRTT, quality.Degraded || quality.CircuitOpen
	}
	s.scores[key] = score
	if m, _ := s.ctx.Value(dnsProbeMeasurementsKey{}).(*dualStackMeasurements); m != nil && !score.degraded {
		m.observeTiered(key.ip, score.score, tier, nil)
	}
}

func (s *speedCheckStages) ranked() []speedCheckEndpointKey {
	costs := s.scores
	ranked := make([]speedCheckEndpointKey, 0, len(costs))
	for ip := range costs {
		ranked = append(ranked, ip)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if costs[ranked[i]] != costs[ranked[j]] {
			return speedCheckMeasurementBetter(costs[ranked[i]], costs[ranked[j]])
		}
		return ranked[i].less(ranked[j])
	})
	return ranked
}

func (s *speedCheckStages) best() *speedCheckResult {
	// This is evaluated on every completion. Only confirmation needs a full sort.
	var winner speedCheckEndpointKey
	var best speedCheckMeasurement
	found := false
	for key, score := range s.scores {
		if !found || speedCheckMeasurementBetter(score, best) || (score == best && key.less(winner)) {
			best, winner, found = score, key, true
		}
	}
	if !found {
		return nil
	}
	return &speedCheckResult{candidate: s.candidates[winner], rtt: best.score, tier: best.tier}
}

func (key speedCheckEndpointKey) less(other speedCheckEndpointKey) bool {
	if key.ip == other.ip {
		return key.port < other.port
	}
	return key.ip.Less(other.ip)
}

// Give every pending candidate at least the leader's effective time, starting
// from its own admission. Passive feedback or later arrivals may still change
// the final ranking during the bounded background comparison.
func (s *speedCheckStages) decidedAt() (time.Time, bool) {
	best := s.best()
	if best == nil || s.scores[best.candidate.endpointKey()].degraded {
		return time.Time{}, false
	}
	var decided time.Time
	for _, attempt := range s.attempts {
		needed := best.rtt
		if !attempt.plain && best.tier != ipquality.ProbeTierTLS && needed < s.hedge() {
			// A slower rival could still earn a better grade.
			needed = s.hedge()
		} else if attempt.plain && best.tier != ipquality.ProbeTierHTTP {
			continue
		}
		if at := attempt.started.Add(needed); at.After(decided) {
			decided = at
		}
	}
	return decided, true
}

// A probe running far beyond the leader is no longer a candidate. Release its
// worker for other queries; an overdue repeat is evidence of loss.
func (s *speedCheckStages) overdueAt(attempt speedCheckAttempt, leader time.Duration) time.Time {
	limit := s.checker.timeout
	if attempt.confirm {
		sample := s.samples[attempt.candidate.endpointKey()]
		if bound := 3*(sample.total/time.Duration(sample.count)) + speedCheckNearFastestWindow; bound < limit {
			limit = bound
		}
	} else if s.measuredTLS {
		if bound := 3*leader + speedCheckNearFastestWindow; bound < limit {
			limit = bound
		}
	}
	return attempt.started.Add(limit)
}

func (s *speedCheckStages) expire(now time.Time, budgetExpired bool) {
	best := s.best()
	if best == nil {
		return
	}
	for id, attempt := range s.attempts {
		if !budgetExpired && now.Before(s.overdueAt(attempt, best.rtt)) {
			continue
		}
		// Only charge work that actually ran. Queued replacements, shutdown,
		// and completed tasks whose callbacks are in transit are not losses.
		if attempt.ticket == nil { // Cached results are already buffered.
			continue
		}
		started := attempt.ticket.task.started.Load()
		canceled, completed := attempt.ticket.detach()
		if !canceled {
			if completed != nil {
				s.record(speedCheckAttemptResult{id: id, rtt: completed.rtt, err: completed.err})
			}
			continue
		}
		if attempt.confirm && started && !errors.Is(s.ctx.Err(), context.Canceled) {
			s.record(speedCheckAttemptResult{id: id, err: context.DeadlineExceeded})
		} else {
			delete(s.attempts, id)
		}
	}
}

// Select a bounded set without replacement. Draw once per eligible endpoint,
// never inside the sort comparator. The draw cannot change s.scores.
func (s *speedCheckStages) confirmationOrder(ranked []speedCheckEndpointKey) []speedCheckEndpointKey {
	best := s.scores[ranked[0]]
	type choice struct {
		key  speedCheckEndpointKey
		cost time.Duration
	}
	choices := make([]choice, 0, len(ranked))
	for _, key := range ranked {
		m := s.scores[key]
		if m.degraded || m.tier != best.tier || (s.samples[key].count == 1 && !speedCheckNearFastest(best.score, m.score)) {
			continue
		}
		cost := m.score
		if s.scopeFn != nil && (key.port == 0 || key.port == tlsProbePort) {
			a := s.checker.quality.Assess(s.scopeFn(key.ip), s.host, key.ip)
			if a.Degraded || a.CircuitOpen || (a.HasPassive && a.Healthy && a.Samples >= 2 && time.Since(a.LastPassiveAt) < 30*time.Second) {
				continue
			}
			if m.tier == ipquality.ProbeTierTLS {
				loss := 1 - a.SampleProbeSuccess()
				cost += time.Duration(loss * float64(speedCheckNearFastestWindow))
			}
		}
		choices = append(choices, choice{key, cost})
	}
	sort.SliceStable(choices, func(i, j int) bool { return choices[i].cost < choices[j].cost })
	out := ranked[:0]
	for _, c := range choices {
		if len(out) == confirmCandidates {
			break
		}
		out = append(out, c.key)
	}
	return out
}

// Only after the client has its answer or in a background refresh.
func (s *speedCheckStages) confirm() bool {
	if s.round >= confirmSamples || s.ctx.Err() != nil {
		return false
	}
	ranked := s.ranked()
	if len(ranked) < 2 {
		return false
	}
	if s.round == 1 && (s.scores[ranked[1]].degraded || s.scores[ranked[1]].tier != s.scores[ranked[0]].tier || !speedCheckNearFastest(s.scores[ranked[0]].score, s.scores[ranked[1]].score)) {
		return false
	}
	s.round++
	started := false
	for _, key := range s.confirmationOrder(ranked) {
		started = s.start(s.candidates[key], s.scores[key].tier == ipquality.ProbeTierHTTP, true) || started
	}
	return started
}

// next is the earliest moment at which time alone changes a decision.
func (s *speedCheckStages) next(offering bool) (time.Time, bool) {
	var next time.Time
	consider := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if s.canAdvance() {
		consider(s.firstStart.Add(s.hedge()))
	}
	if best := s.best(); best != nil {
		for _, attempt := range s.attempts {
			consider(s.overdueAt(attempt, best.rtt))
		}
		if decided, ok := s.decidedAt(); ok && offering {
			consider(decided)
		}
	}
	return next, !next.IsZero()
}

func (s *speedCheckStages) close() {
	for id, attempt := range s.attempts {
		attempt.ticket.Release()
		delete(s.attempts, id)
	}
}
