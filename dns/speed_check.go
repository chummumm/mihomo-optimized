package dns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/metacubex/mihomo/component/ipquality"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/tunnel"

	D "github.com/miekg/dns"
)

const (
	defaultSpeedCheckTimeout     = time.Second
	defaultSpeedCheckConcurrency = 32

	maxSpeedCheckCandidates = 256
)

// defaultMaxReplyIPNum matches SmartDNS's default upper bound for optimized
// address answers. It does not require padding a reply with slower addresses.
const defaultMaxReplyIPNum = 8

// SpeedCheckConfig enables automatic DIRECT selection by default.
type SpeedCheckConfig struct {
	Disabled bool

	// Internal test overrides.
	timeout        time.Duration
	concurrency    int
	measure        speedCheckMeasure
	fullComparison bool
}

type probeMethod uint8

const (
	probeMethodTLS probeMethod = iota
	probeMethodHTTP
)

type speedCheckMode struct {
	method     probeMethod
	port       uint16
	serverName string
}

func (m speedCheckMode) String() string {
	switch m.method {
	case probeMethodTLS:
		return "tls:" + strconv.Itoa(int(m.port))
	default:
		return "http:" + strconv.Itoa(int(m.port))
	}
}

type speedCheckProbe func(context.Context, netip.Addr, speedCheckMode) (time.Duration, error)

type directSpeedChecker struct {
	quality       *ipquality.Store
	maxReplyIPNum int
	timeout       time.Duration
	probe         speedCheckProbe
	measure       speedCheckMeasure
	compareAll    bool
	candidates    *dnsCandidateCache
	pool          *dnsProbePool
}

func newDirectSpeedChecker(config SpeedCheckConfig) *directSpeedChecker {
	if config.Disabled {
		return nil
	}
	if config.timeout == 0 {
		config.timeout = defaultSpeedCheckTimeout
	}
	if config.concurrency == 0 {
		config.concurrency = defaultSpeedCheckConcurrency
	}
	if config.measure == nil {
		config.measure = measureIPQuality
	}
	return &directSpeedChecker{
		quality:       ipquality.Default,
		timeout:       config.timeout,
		maxReplyIPNum: defaultMaxReplyIPNum,
		measure:       config.measure,
		compareAll:    config.fullComparison,
		pool:          newDNSProbePool(config.concurrency, config.timeout),
		candidates:    newDNSCandidateCache(),
	}
}

type speedCheckCandidate struct {
	ip       netip.Addr
	port     uint16 // 0 for A/AAAA; effective port (443 or SVCBPort) for HTTPS
	response *D.Msg
}

func (c speedCheckCandidate) endpointKey() speedCheckEndpointKey {
	return speedCheckEndpointKey{ip: c.ip, port: c.port}
}

type speedCheckMeasurement struct {
	degraded bool
	score    time.Duration
	tier     ipquality.ProbeTier
}

func speedCheckMeasurementBetter(a, b speedCheckMeasurement) bool {
	if a.degraded != b.degraded {
		return !a.degraded
	}
	if a.tier != b.tier {
		return a.tier > b.tier
	}
	return a.score < b.score
}

func speedCheckValidIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsValid() && !ip.IsUnspecified() && !ip.IsMulticast() && ip != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

type speedCheckResult struct {
	candidate speedCheckCandidate
	rtt       time.Duration
	tier      ipquality.ProbeTier
}

type dnsSpeedCheckDeadlineKey struct{}
type dnsQualityScopeKey struct{}

func (s *directSpeedChecker) qualityScopeFn(ctx context.Context) func(netip.Addr) ipquality.Scope {
	if s == nil || s.quality == nil {
		return nil
	}
	if scope, ok := ctx.Value(dnsQualityScopeKey{}).(ipquality.Scope); ok {
		return func(netip.Addr) ipquality.Scope { return scope }
	}
	if route := queryRoute(ctx); route != nil && route.plan != nil && route.err == nil {
		if _, err := route.plan.DirectProbeScope(); err == nil {
			plan := route.plan
			return func(ip netip.Addr) ipquality.Scope {
				scope, _ := plan.DirectProbeScopeForIP(ip)
				return scope
			}
		}
	}
	return nil
}

// The two address families share one optimization budget without shortening
// either family's normal DNS context. A plain exchange starts its own budget.
func withSpeedCheckDeadline(ctx context.Context, timeout time.Duration) context.Context {
	if _, ok := ctx.Value(dnsSpeedCheckDeadlineKey{}).(time.Time); ok {
		return ctx
	}
	return context.WithValue(ctx, dnsSpeedCheckDeadlineKey{}, time.Now().Add(timeout))
}

func speedCheckDeadline(ctx context.Context, timeout time.Duration) time.Time {
	if deadline, ok := ctx.Value(dnsSpeedCheckDeadlineKey{}).(time.Time); ok {
		return deadline
	}
	return time.Now().Add(timeout)
}

// ExchangeWithProbe accepts a per-query probe bound to the already selected
// DIRECT adapter, including that adapter's interface and routing mark. The
// callback must honor its context.
func (s *directSpeedChecker) ExchangeWithProbe(ctx context.Context, clients []dnsClient, query *D.Msg, probe speedCheckProbe) (*D.Msg, bool, error) {
	if query == nil || len(query.Question) == 0 {
		return nil, true, errors.New("DNS speed check requires a question")
	}
	if s == nil || probe == nil || !speedCheckQuestion(query) {
		return batchExchange(ctx, clients, query)
	}
	if route := queryRoute(ctx); route != nil {
		if route.plan == nil || (route.plan.Type() != C.Direct && route.plan.Type() != C.Compatible) {
			return batchExchange(ctx, clients, query)
		}
	}
	for _, client := range clients {
		if _, ok := client.(rcodeClient); ok {
			response, err := client.ExchangeContext(ctx, query)
			return response, false, err
		}
	}
	if len(clients) == 0 {
		return nil, true, errors.New("all DNS requests failed: no upstreams")
	}

	// Upstream DNS and optional optimization have separate lifetimes. In
	// particular, reaching the optimization deadline without a reply must not
	// cancel the only outstanding DNS attempt or restart the upstream batch.
	ctx, cancel := context.WithTimeout(ctx, resolver.DefaultDNSTimeout)
	defer cancel()
	probeCtx, cancelProbes := context.WithDeadline(ctx, speedCheckDeadline(ctx, s.timeout))
	defer cancelProbes()
	probeDone := probeCtx.Done()
	optimizing := true
	fullComparison := s.compareAll || dnsFullComparison(ctx)
	offered := false
	qname := ipquality.NormalizeHost(query.Question[0].Name)

	type upstreamResult struct {
		message    *D.Msg
		err        error
		receivedAt time.Time
	}
	upstreams := make(chan upstreamResult, len(clients))
	for _, client := range clients {
		client := client
		go func() {
			if ctx.Err() != nil {
				return
			}
			message, err := client.ExchangeContext(ctx, query.Copy())
			result := upstreamResult{message: message, err: err, receivedAt: time.Now()}
			select {
			case upstreams <- result:
			case <-ctx.Done():
			}
		}()
	}
	stages := newSpeedCheckStages(probeCtx, s, qname, probe)
	defer stages.close()
	_, familyMeasured := ctx.Value(dnsProbeMeasurementsKey{}).(*dualStackMeasurements)

	var firstResponse *D.Msg
	var firstAddressResponse *D.Msg
	var firstErrorResponse *D.Msg
	var firstError error
	policyRejected := false
	var responses []*D.Msg
	remaining := len(clients)
	finish := func() (*D.Msg, bool, error) {
		if best := stages.best(); best != nil && !stages.scores[best.candidate.endpointKey()].degraded {
			answer := speedCheckAnswer(ctx, *best, query.Question[0], responses, stages.scores, s.maxReplyIPNum)
			return answer, true, nil
		}
		if firstAddressResponse != nil {
			if stages.scopeFn != nil {
				if answer := speedCheckPassiveAnswer(ctx, firstAddressResponse, query.Question[0], responses, s.quality, stages.scopeFn, qname, s.maxReplyIPNum); answer != nil {
					return answer, true, nil
				}
			}
			answer := speedCheckUnmeasuredAnswer(ctx, firstAddressResponse, query.Question[0], responses, s.maxReplyIPNum)
			return answer, true, nil
		}
		if firstResponse != nil {
			answer := speedCheckLimitAnswer(firstResponse, query.Question[0], s.maxReplyIPNum)
			inheritDNSAnswerLifetime(ctx, answer, firstResponse)
			return answer, true, nil
		}
		if firstErrorResponse != nil {
			// An already received error reply remains useful at the DNS
			// deadline, but must not hide an explicit cancellation or close.
			if dnsQueryClosed(ctx) {
				return nil, true, tunnel.ErrDNSNativeQueryClosed
			}
			if ctx.Err() == context.Canceled {
				return nil, true, context.Canceled
			}
			return firstErrorResponse, true, nil
		}
		if firstError != nil {
			return nil, true, fmt.Errorf("all DNS requests failed: %w", firstError)
		}
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		return nil, true, errors.New("all DNS requests failed")
	}
	drainProbes := func() {
		for {
			select {
			case result := <-stages.results:
				stages.record(result)
			default:
				return
			}
		}
	}
	// Reuse a stopped timer so upstream rejection and early returns never
	// leave outstanding timers attached to the exchange.
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	stopTimer := func(wake <-chan time.Time) {
		if wake != nil && !timer.Stop() {
			<-wake
		}
	}
	for remaining > 0 || len(stages.attempts) > 0 || (optimizing && stages.canAdvance()) {
		if dnsQueryClosed(ctx) {
			return nil, true, tunnel.ErrDNSNativeQueryClosed
		}
		var wake <-chan time.Time

		if optimizing {
			if at, ok := stages.next(!offered && !fullComparison); ok {
				if timer == nil {
					timer = time.NewTimer(time.Until(at))
				} else {
					timer.Reset(time.Until(at))
				}
				wake = timer.C
			}
		}
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded && firstResponse == nil && firstErrorResponse != nil {
				// A normal reply may already be queued when the deadline wins
				// the select. Prefer that reply without starting late probes.
				for {
					select {
					case result := <-upstreams:
						if result.err == nil && speedCheckResponseMatches(query, result.message) &&
							isSuccessfulRCode(result.message.Rcode) && speedCheckAcceptResponse(ctx, result.message) {
							recordDNSAnswerReceived(ctx, result.message, result.receivedAt)
							firstResponse = result.message
							return finish()
						}
					default:
						return finish()
					}
				}
			}
			return finish()
		case <-probeDone:
			stopTimer(wake)
			optimizing, probeDone = false, nil
			// Prefer any measurements already delivered when the timer fired.
			drainProbes()
			if ctx.Err() == nil && probeCtx.Err() == context.DeadlineExceeded {
				stages.expire(time.Now(), true)
			}
			stages.close()
			if firstResponse != nil || policyRejected {
				return finish()
			}
		case <-wake:
			// A delivered result ends its probe, even if its channel became
			// ready at exactly the same time as this deadline.
			drainProbes()
		case result := <-upstreams:
			stopTimer(wake)
			remaining--
			if result.err == nil && !speedCheckResponseMatches(query, result.message) {
				result.err = errors.New("invalid DNS upstream response")
			}
			if result.err == nil && (result.message.Rcode == D.RcodeServerFailure || result.message.Rcode == D.RcodeRefused) {
				result.err = fmt.Errorf("server failure: %s", D.RcodeToString[result.message.Rcode])
			}
			if result.err != nil {
				if firstError == nil {
					firstError = result.err
				}
				continue
			}
			recordDNSAnswerReceived(ctx, result.message, result.receivedAt)
			if !isSuccessfulRCode(result.message.Rcode) {
				// Preserve formerly pass-through errors only as a final fallback.
				// They cannot publish an early answer or end the DNS batch when
				// the optional selection budget expires. The main pool's filter
				// still applies, so this fallback cannot bypass a configured pool.
				if !speedCheckAcceptResponse(ctx, result.message) {
					if firstError == nil {
						firstError = errors.New("DNS upstream response requires fallback")
					}
				} else if firstErrorResponse == nil {
					firstErrorResponse = result.message
				}
				continue
			}
			if !speedCheckAcceptResponse(ctx, result.message) {
				policyRejected = true
				if firstError == nil {
					firstError = errors.New("DNS upstream response requires fallback")
				}
				// A valid filtered response is enough to start normal fallback
				// once selection ends; only an unanswered DNS request needs the
				// remaining normal DNS budget.
				if !optimizing || probeCtx.Err() != nil {
					return finish()
				}
				continue
			}
			if firstResponse == nil {
				firstResponse = result.message
			}
			if !optimizing || probeCtx.Err() != nil {
				return finish()
			}
			if speedCheckProtected(result.message) {
				return result.message, true, nil
			}
			candidates := speedCheckCandidates(result.message, query.Question[0])
			if len(candidates) != 0 {
				responses = append(responses, result.message)
			}
			if firstAddressResponse == nil && len(candidates) != 0 {
				firstAddressResponse = result.message
			}
			if remaining == 0 && !familyMeasured && !s.compareAll && !stages.hasChoice(candidates) {
				// A single address leaves nothing to select. Do not spend a
				// handshake, or the client's time, on confirming the only option.
				return finish()
			}
			for _, candidate := range candidates {
				stages.add(candidate)
			}
		case result := <-stages.results:
			stopTimer(wake)
			if optimizing {
				stages.record(result)
			}
		}

		if !optimizing {
			continue
		}
		now := time.Now()
		stages.expire(now, false)
		stages.advance(now)
		if decided, ok := stages.decidedAt(); ok && !offered && !fullComparison && !now.Before(decided) {
			offered = true
			answer, _, _ := finish()
			if !deliverDNSEarlyResponse(ctx, answer) {
				return answer, true, nil
			}
		}
		if remaining == 0 && len(stages.attempts) == 0 && !stages.canAdvance() && (offered || cacheBackground(ctx)) {
			stages.confirm()
		}
		if stages.skipped && len(stages.attempts) == 0 && !stages.canAdvance() && firstResponse != nil {
			return finish()
		}
	}
	return finish()
}

func speedCheckQuestion(message *D.Msg) bool {
	if message == nil || message.CheckingDisabled || speedCheckQueryProtected(message) {
		return false
	}
	if opt := message.IsEdns0(); opt != nil && opt.Do() {
		return false
	}
	return len(message.Question) == 1 && message.Opcode == D.OpcodeQuery &&
		message.Question[0].Qclass == D.ClassINET &&
		(message.Question[0].Qtype == D.TypeA || message.Question[0].Qtype == D.TypeAAAA || message.Question[0].Qtype == D.TypeHTTPS)
}

// HTTPS carries both families in one service record. Only address questions
// may create an auxiliary A/AAAA exchange or a family-preference cache entry.
func speedCheckAddressQuestion(message *D.Msg) bool {
	return speedCheckQuestion(message) && message.Question[0].Qtype != D.TypeHTTPS
}

func speedCheckResponseMatches(query, response *D.Msg) bool {
	if query == nil || len(query.Question) != 1 || response == nil || !response.Response ||
		response.Id != query.Id || response.Opcode != query.Opcode {
		return false
	}
	// Header-only errors are valid DNS responses, just as in the native wire
	// transport. Empty successes and errors carrying unrelated records are not.
	if len(response.Question) == 0 {
		return response.Rcode != D.RcodeSuccess && len(response.Answer)+len(response.Ns)+len(response.Extra) == 0
	}
	if len(response.Question) != 1 {
		return false
	}
	q, r := query.Question[0], response.Question[0]
	return strings.EqualFold(q.Name, r.Name) && q.Qtype == r.Qtype && q.Qclass == r.Qclass
}

func speedCheckCandidates(message *D.Msg, question D.Question) []speedCheckCandidate {
	chain, valid := speedCheckResponseChain(message, question)
	if !valid {
		return nil
	}
	owner := chain.owner
	if question.Qtype == D.TypeHTTPS {
		return speedCheckHTTPSCandidates(message, owner)
	}
	var result []speedCheckCandidate
	for _, rr := range message.Answer {
		if rr.Header().Class != D.ClassINET || rr.Header().Rrtype != question.Qtype || !strings.EqualFold(rr.Header().Name, owner) {
			continue
		}
		ip, ok := speedCheckAddress(rr)
		if ok && speedCheckValidIP(ip) {
			result = append(result, speedCheckCandidate{ip: ip, response: message})
		}
	}
	return result
}

func speedCheckAddress(rr D.RR) (netip.Addr, bool) {
	var address net.IP
	switch record := rr.(type) {
	case *D.A:
		address = record.A
	case *D.AAAA:
		address = record.AAAA
	default:
		return netip.Addr{}, false
	}
	ip, ok := netip.AddrFromSlice(address)
	return ip.Unmap(), ok
}

func speedCheckProtected(message *D.Msg) bool {
	return message != nil && (message.AuthenticatedData || speedCheckQueryProtected(message))
}

// AD in a query advertises that the client understands authenticated replies;
// it does not authenticate the question. Actual message signatures remain an
// end-to-end boundary for both questions and replies.
func speedCheckQueryProtected(message *D.Msg) bool {
	if message == nil {
		return false
	}
	if message.IsTsig() != nil {
		return true
	}
	for _, section := range [][]D.RR{message.Answer, message.Ns, message.Extra} {
		for _, rr := range section {
			if rr.Header().Rrtype == D.TypeRRSIG || rr.Header().Rrtype == D.TypeSIG {
				return true
			}
		}
	}
	return false
}
