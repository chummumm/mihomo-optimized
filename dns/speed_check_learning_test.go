package dns

import (
	"context"
	"net/netip"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/ipquality"
)

func TestSpeedCheckLearningAllSlotsAndBudget(t *testing.T) {
	checker := speedCheckTestChecker(t, time.Second, 16)
	checker.quality = ipquality.NewStore()
	const host = "edge.example"
	scope := ipquality.Scope{Interface: "test"}
	ctx := withDNSQualityScope(context.Background(), scope)
	s := newSpeedCheckStages(ctx, checker, host, func(context.Context, netip.Addr, speedCheckMode) (time.Duration, error) {
		return 15 * time.Millisecond, nil
	})
	defer s.close()
	for i := 1; i <= 12; i++ {
		ip := netip.AddrFrom4([4]byte{192, 0, 2, byte(i)})
		key := speedCheckEndpointKey{ip: ip}
		m := speedCheckMeasurement{tier: ipquality.ProbeTierTLS, score: 15 * time.Millisecond}
		switch i {
		case 9:
			m.tier = ipquality.ProbeTierHTTP
		case 10:
			m.score = time.Second
		case 11:
			checker.quality.ObserveEarlyFailure(scope, host, ip, syscall.ECONNRESET)
		case 12:
			for j := 0; j < 2; j++ {
				checker.quality.ObserveFirstByte(scope, host, ip, time.Millisecond)
			}
		}
		s.scores[key] = m
		s.samples[key] = speedCheckSample{tier: m.tier, count: 1, total: m.score}
		s.candidates[key] = speedCheckCandidate{ip: ip}
	}
	winner := s.best().candidate.ip
	var seen [8][confirmCandidates]bool
	for i := 0; i < 1024; i++ {
		order := s.confirmationOrder(s.ranked())
		if len(order) != confirmCandidates {
			t.Fatal("wrong probe count")
		}
		var used [8]bool
		for slot, k := range order {
			idx := int(k.ip.As4()[3]) - 1
			if idx >= 8 || used[idx] {
				t.Fatal("ineligible or duplicate confirmation")
			}
			used[idx] = true
			seen[idx][slot] = true
		}
		if s.best().candidate.ip != winner {
			t.Fatal("random sampling changed winner")
		}
	}
	for i, slots := range seen {
		for _, ok := range slots {
			if !ok {
				t.Fatalf("candidate %d excluded from a slot", i)
			}
		}
	}
	for round := 1; round < confirmSamples; round++ {
		if !s.confirm() || len(s.attempts) != confirmCandidates {
			t.Fatal("wrong confirmation budget")
		}
		for len(s.attempts) > 0 {
			select {
			case r := <-s.results:
				s.record(r)
			case <-time.After(time.Second):
				t.Fatal("missing confirmation")
			}
		}
	}
	if s.confirm() {
		t.Fatal("extra round")
	}
}

func TestSpeedCheckLearningPrioritizesReliablePeer(t *testing.T) {
	checker := speedCheckTestChecker(t, time.Second, 2)
	checker.quality = ipquality.NewStore()
	scope := ipquality.Scope{}
	ctx := withDNSQualityScope(context.Background(), scope)
	const host = "cdn.example"
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	checker.quality.ObserveEarlyFailure(scope, host, a, syscall.ECONNRESET)
	for i := 0; i < 5; i++ {
		checker.quality.ObserveFirstByte(scope, host, a, 20*time.Millisecond)
		checker.quality.ObserveFirstByte(scope, host, b, 25*time.Millisecond)
	}
	s := newSpeedCheckStages(ctx, checker, host, func(context.Context, netip.Addr, speedCheckMode) (time.Duration, error) {
		return 20 * time.Millisecond, nil
	})
	defer s.close()
	s.addBatch([]speedCheckCandidate{{ip: a}, {ip: b}})
	if len(s.order) != 2 || s.order[0].ip != b {
		t.Fatal("probe admission ignored history")
	}
	for len(s.attempts) > 0 {
		select {
		case r := <-s.results:
			s.record(r)
		case <-time.After(time.Second):
			t.Fatal("missing probe")
		}
	}
	if s.best().candidate.ip != b {
		t.Fatal("observed failures did not affect DNS winner")
	}
}

func TestSpeedCheckConfirmationNeedsDistinctFirstBytes(t *testing.T) {
	checker := speedCheckTestChecker(t, time.Second, 2)
	checker.quality = ipquality.NewStore()
	scope := ipquality.Scope{}
	const host = "cdn.example"
	s := newSpeedCheckStages(withDNSQualityScope(context.Background(), scope), checker, host, nil)
	defer s.close()
	key := speedCheckEndpointKey{ip: netip.MustParseAddr("192.0.2.1")}
	s.scores[key] = speedCheckMeasurement{tier: ipquality.ProbeTierTLS, score: 12 * time.Millisecond}
	s.samples[key] = speedCheckSample{tier: ipquality.ProbeTierTLS, count: 1, total: 12 * time.Millisecond}
	checker.quality.ObserveFirstByte(scope, host, key.ip, 12*time.Millisecond)
	for i := 0; i < 20; i++ {
		checker.quality.ObserveTCPInfo(scope, host, key.ip, ipquality.TCPInfoSample{RTT: time.Millisecond})
	}
	if len(s.confirmationOrder(s.ranked())) != 1 {
		t.Fatal("one connection suppressed TLS confirmation")
	}
	checker.quality.ObserveFirstByte(scope, host, key.ip, 12*time.Millisecond)
	if len(s.confirmationOrder(s.ranked())) != 0 {
		t.Fatal("two recent successful responses should save a slot")
	}
}

// A cached handshake is one Bernoulli observation, even when replayed.
// Read the TLS risk through the same deterministic score used by DNS.
func TestSpeedCheckLearningCountsPhysicalHandshakeOnce(t *testing.T) {
	routingTestEnable(t)
	cfg := nativeRoutingTestConfig()
	rs := NewResolver(cfg)
	t.Cleanup(rs.Close)
	const host = "shared.example"
	ctx, reply, err := rs.Resolver.prepareDNSRouting(routingTestContext(newRoutingTestOutbound("direct"), routingTestOrigin()), routingTestQuery(host, 1))
	if err != nil || reply != nil {
		t.Fatal("route")
	}
	checker := speedCheckTestChecker(t, time.Second, 2)
	checker.quality = ipquality.NewStore()
	ip := netip.MustParseAddr("192.0.2.10")
	scope := checker.qualityScopeFn(ctx)(ip)
	var calls atomic.Int32
	probe := func(_ context.Context, _ netip.Addr, mode speedCheckMode) (time.Duration, error) {
		if mode.port != tlsProbePort {
			return 0, syscall.ECONNREFUSED
		}
		calls.Add(1)
		return 10 * time.Millisecond, nil
	}
	checker.quality.ObserveTLSOutcome(scope, host, ip, false)
	for _, port := range []uint16{8443, 0, 0} {
		s := newSpeedCheckStages(ctx, checker, host, probe)
		s.add(speedCheckCandidate{ip: ip, port: port})
		select {
		case r := <-s.results:
			s.record(r)
		case <-time.After(time.Second):
			t.Fatal("missing handshake")
		}
		s.close()
	}
	if calls.Load() != 1 {
		t.Fatalf("physical handshakes=%d", calls.Load())
	}
	score := checker.quality.CombineScore(scope, host, ip, 10*time.Millisecond, ipquality.ProbeTierTLS).EffectiveRTT
	// One failure and one real success add 50ms / (2 + 1 + 1).
	if score < 22*time.Millisecond || score > 23*time.Millisecond {
		t.Fatalf("score after replay=%v", score)
	}
}
