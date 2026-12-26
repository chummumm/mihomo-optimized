package ipquality

import (
	"net/netip"
	"syscall"
	"testing"
	"time"
)

func TestFirstByteWindow(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name  string
		input []int
		want  int
	}{
		{"cold", []int{20}, 20},
		{"isolated", []int{20, 20, 1200}, 20},
		{"two consecutive", []int{20, 20, 180, 180}, 180},
		{"low outlier", []int{70, 10, 80}, 70},
		{"recurring", []int{220, 20, 20, 20, 20, 220, 20, 20, 20, 20}, 70},
		{"retired", []int{220, 220, 220, 20, 20, 20, 20, 20}, 20},
		{"capped", []int{2500, 20, 2500, 20, 20}, 120},
		{"evicted", []int{220, 20, 20, 20, 20, 20, 20, 20, 20, 220, 20}, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			var w firstByteWindow
			for _, v := range tc.input {
				now = now.Add(time.Second)
				w.observe(now, time.Duration(v)*ms)
			}
			got := w.estimate(now)
			if got.delay != time.Duration(tc.want)*ms || got.count > 10 {
				t.Fatalf("delay=%v count=%d", got.delay, got.count)
			}
		})
	}
}

func TestFirstByteIsolationAndAge(t *testing.T) {
	now := time.Unix(1700000000, 0)
	s := newStoreWithClock(func() time.Time { return now })
	sc := Scope{RoutingMark: 1}
	ip := netip.MustParseAddr("2001:db8::1")
	const h = "edge.example"
	const ms = time.Millisecond
	for i := 0; i < 4; i++ {
		s.ObserveFirstByte(sc, "EDGE.EXAMPLE.", ip, 22*ms)
		s.ObserveFirstByte(sc, "other.example", ip, 750*ms)
	}
	if a := s.Assess(sc, h, ip); a.EffectiveRTT != 22*ms || !a.RecentFirstBytes || a.Samples != 4 {
		t.Fatalf("unexpected response delay=%v samples=%d", a.EffectiveRTT, a.Samples)
	}
	if s.Assess(sc, "third.example", ip).HasPassive || s.Assess(Scope{}, h, ip).HasPassive || s.AssessForProtocol(sc, h, ip, ProtocolUDP).HasPassive {
		t.Fatal("response timing crossed host, scope or protocol")
	}
	s.ObserveFirstByte(sc, "", ip, 160*ms)
	if s.Assess(sc, ip.String(), ip).EffectiveRTT != 160*ms || s.Assess(sc, h, ip).EffectiveRTT != 22*ms {
		t.Fatal("literal and named destinations shared first bytes")
	}
	now = now.Add(31 * time.Second)
	s.ObserveFirstByte(sc, h, ip, 20*ms)
	if s.Assess(sc, h, ip).RecentFirstBytes {
		t.Fatal("only one recent request, still eligible for a probe")
	}
	now = now.Add(passiveTTL - 30*time.Second)
	a := s.Assess(sc, h, ip)
	if a.Samples != 1 || a.EffectiveRTT != 20*ms {
		t.Fatal("the last observation refreshed expired samples")
	}
	now = now.Add(time.Minute)
	s.ObserveActiveProbe(sc, h, ip, ProbeTierTLS, 10*ms, nil)
	if s.Assess(sc, h, ip).HasPassive || s.AssessPassive(sc, h, ip).HasData {
		t.Fatal("active TLS probe refreshed first bytes")
	}
}

func TestFirstByteRankUnderRepeatedTCPSampling(t *testing.T) {
	now := time.Unix(1700000000, 0)
	s := newStoreWithClock(func() time.Time { return now })
	sc := Scope{}
	const h = "edge.example"
	const ms = time.Millisecond
	slow, fast := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	ips := []netip.Addr{slow, fast}
	fn := func(netip.Addr) Scope { return sc }
	for k, ip := range ips {
		probe := []time.Duration{10 * ms, 24 * ms}[k]
		delay := []time.Duration{180 * ms, 42 * ms}[k]
		s.ObserveFirstByte(sc, h, ip, delay)
		s.ObserveActiveProbe(sc, h, ip, ProbeTierTLS, probe, nil)
		for i := 0; i < 32; i++ {
			s.ObserveTCPInfo(sc, h, ip, TCPInfoSample{RTT: probe, MinRTT: probe})
		}
		if a := s.AssessPassive(sc, h, ip); a.EffectiveRTT != delay || a.Samples != 1 || a.RecentFirstBytes {
			t.Fatalf("repeated kernel samples changed first byte %v or count %d", a.EffectiveRTT, a.Samples)
		}
	}
	if s.CombineScore(sc, h, slow, 10*ms, ProbeTierTLS).EffectiveRTT <= s.CombineScore(sc, h, fast, 24*ms, ProbeTierTLS).EffectiveRTT ||
		s.SortCachedIPs(fn, h, ips)[0] != fast || s.SortIPs(sc, h, ips)[0] != fast || s.SortIPsPassive(sc, h, ips)[0] != fast {
		t.Fatal("active, cached, dial and passive rankings must prefer the responsive peer")
	}
	s.ObserveEarlyFailure(sc, h, fast, syscall.ECONNRESET)
	if s.SortIPs(sc, h, ips)[0] != slow || !s.Assess(sc, h, fast).CircuitOpen {
		t.Fatal("response history hid a hard failure")
	}
	now = now.Add(passiveTTL + time.Second)
	s.ObserveTCPInfo(sc, h, slow, TCPInfoSample{RTT: 14 * ms})
	if a := s.Assess(sc, h, slow); !a.Healthy || a.EffectiveRTT != 14*ms || a.RecentFirstBytes {
		t.Fatal("expired response history suppressed fresh transport fallback")
	}
}
