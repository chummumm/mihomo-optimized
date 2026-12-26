package ipquality

import (
	"context"
	"math"
	"net/netip"
	"syscall"
	"testing"
	"time"
)

func TestLearnedReliabilityChangesBusinessOrder(t *testing.T) {
	now := time.Unix(1700000000, 0)
	s := newStoreWithClock(func() time.Time { return now })
	scope := Scope{Interface: "eth0", RoutingMark: 1}
	scopeFn := func(netip.Addr) Scope { return scope }
	const host = "cdn.example"
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	ips := []netip.Addr{a, b}
	s.ObserveEarlyFailure(scope, host, a, syscall.ECONNRESET)
	for i := 0; i < 5; i++ {
		s.ObserveFirstByte(scope, host, a, 20*time.Millisecond)
		s.ObserveFirstByte(scope, host, b, 25*time.Millisecond)
		s.ObserveUDPReply(scope, host, a, 10*time.Millisecond)
		s.ObserveUDPReply(scope, host, b, 15*time.Millisecond)
	}
	// Five successes have closed the circuit and reduced the fast EWMA
	// below 5%. The learned history alone now reverses the RTT preference.
	x := s.Assess(scope, host, a)
	if !x.Healthy || x.CircuitOpen || x.EffectiveRTT <= 25*time.Millisecond {
		t.Fatalf("score=%v healthy=%v", x.EffectiveRTT, x.Healthy)
	}
	for i := 0; i < 64; i++ {
		_ = x.SampleProbeSuccess()
		if s.SortIPs(scope, host, ips)[0] != b || s.SortCachedIPs(scopeFn, host, ips)[0] != b ||
			s.CombineScore(scope, host, a, 20*time.Millisecond, ProbeTierTLS).EffectiveRTT <= s.CombineScore(scope, host, b, 25*time.Millisecond, ProbeTierTLS).EffectiveRTT {
			t.Fatal("learned risk missing in TCP or DNS")
		}
		if s.SortIPsForProtocol(scope, host, ProtocolUDP, ips)[0] != a || s.SortIPs(scope, "other.example", ips)[0] != a {
			t.Fatal("risk leaked across protocol or SNI")
		}
	}
	s.ObserveUDPBlackhole(scope, host, a)
	for i := 0; i < 5; i++ {
		s.ObserveUDPReply(scope, host, a, 10*time.Millisecond)
	}
	if s.SortIPsForProtocol(scope, host, ProtocolUDP, ips)[0] != b {
		t.Fatal("UDP ignored learned risk")
	}
	now = now.Add(passiveTTL + time.Second)
	for _, ip := range ips {
		s.ObserveFirstByte(scope, host, ip, 25*time.Millisecond)
	}
	if s.SortIPs(scope, host, ips)[0] != a {
		t.Fatal("expired evidence survived")
	}
}

func TestLearningBoundedAndDecayed(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var e evidence
	for i := 0; i < 1000; i++ {
		e.observe(now, i%2 == 0)
	}
	if n := e.wins + e.losses; n > 32.001 || n < 31 {
		t.Fatal(n)
	}
	aged := e.aged(now.Add(ewmaHalfLife))
	if aged.wins != e.wins/2 || aged.losses != e.losses/2 {
		t.Fatal("wrong half life")
	}
	s := newStoreWithClock(func() time.Time { return now })
	ip := netip.MustParseAddr("192.0.2.9")
	scope := Scope{RoutingMark: 3}
	const host = "edge.example"
	s.ObserveDialFailure(scope, host, ip, context.Canceled)
	s.ObserveDialSuccess(scope, host, ip, time.Millisecond)
	if s.Assess(scope, host, ip).probeEvidence != (evidence{}) {
		t.Fatal("dial alone trained application outcomes")
	}
	for i := 0; i < 8; i++ {
		s.ObserveTLSOutcome(scope, host, ip, i < 7)
	}
	a := s.Assess(scope, host, ip)
	if a.HasPassive || !a.HasData || a.EffectiveRTT != time.Millisecond || s.Assess(Scope{}, host, ip).probeEvidence != (evidence{}) || s.AssessPassive(scope, host, ip).probeEvidence != (evidence{}) {
		t.Fatal("probe evidence altered dial state or crossed scope")
	}
	var mean float64
	for i := 0; i < 10000; i++ {
		mean += a.SampleProbeSuccess() / 10000
	}
	if math.Abs(mean-0.8) > 0.025 {
		t.Fatalf("Beta(8,2) sample mean %v", mean)
	}
	s.Reset()
	if s.Assess(scope, host, ip).probeEvidence != (evidence{}) {
		t.Fatal("reset retained model")
	}
}

func TestLearnedTLSRetryCost(t *testing.T) {
	const ms = time.Millisecond
	if got := (evidence{wins: 1, losses: 1}).tlsPenalty(); got != float64(12500*time.Microsecond) {
		t.Fatalf("sparse history penalty=%v", got)
	}
	if got := (evidence{losses: 32}).tlsPenalty(); got != float64(150*ms) {
		t.Fatalf("unbounded retry cost=%v", got)
	}
	now := time.Unix(1700000000, 0)
	s := newStoreWithClock(func() time.Time { return now })
	sc := Scope{}
	const h = "edge.example"
	ip, peer := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	for i := 0; i < 20; i++ {
		s.ObserveTLSOutcome(sc, h, ip, i%5 != 0)
		s.ObserveTLSOutcome(sc, h, peer, true)
	}
	score := func(host string, tier ProbeTier) time.Duration {
		return s.CombineScore(sc, host, ip, 10*ms, tier).EffectiveRTT
	}
	bad := score(h, ProbeTierTLS)
	if bad <= s.CombineScore(sc, h, peer, 30*ms, ProbeTierTLS).EffectiveRTT {
		t.Fatal("a chronically failing endpoint won on latency")
	}
	if score(h, ProbeTierHTTP) != 10*ms || score("other.example", ProbeTierTLS) != 10*ms {
		t.Fatal("TLS retry cost crossed host or tier")
	}
	now = now.Add(ewmaHalfLife)
	if score(h, ProbeTierTLS) >= bad {
		t.Fatal("old evidence did not decay")
	}
	s.ObserveFirstByte(sc, h, ip, 10*ms)
	if score(h, ProbeTierTLS) != 10*ms {
		t.Fatal("probe history overrode a working application")
	}
	now = now.Add(passiveTTL + time.Second)
	if score(h, ProbeTierTLS) != 10*ms {
		t.Fatal("expired failures affected a new probe")
	}
}
