package dns

import (
	"net/netip"
	"syscall"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/ipquality"
	C "github.com/metacubex/mihomo/constant"
	D "github.com/miekg/dns"
)

func TestSpeedCheckCachedAddressQuality(t *testing.T) {
	routingTestEnable(t)
	for _, tc := range []struct {
		name          string
		typ           uint16
		first, second string
	}{
		{"v4", D.TypeA, "192.0.2.1", "192.0.2.2"},
		{"v6", D.TypeAAAA, "2001:db8::1", "2001:db8::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := nativeRoutingTestConfig()
			cfg.SpeedCheck = SpeedCheckConfig{}
			cfg.IPv6 = true
			rs := NewResolver(cfg)
			t.Cleanup(rs.Close)
			r := rs.Resolver
			store := ipquality.NewStore()
			r.speedChecker.quality = store
			leaf := newRoutingTestOutbound("direct")
			ctx := routingTestContext(leaf, routingTestOrigin())
			q := new(D.Msg).SetQuestion("edge.example.", tc.typ)
			routed, reply, err := r.prepareDNSRouting(ctx, q)
			if err != nil || reply != nil {
				t.Fatal("route")
			}
			key := r.cacheKey(routed, q)
			a := selectionTestAnswer(q, "origin.example.", tc.first, tc.second)
			a.Answer[2].Header().Ttl = 90
			putMsgToCache(r.cache, key, q.Question[0], a)
			first, second := netip.MustParseAddr(tc.first), netip.MustParseAddr(tc.second)
			scope := r.speedChecker.qualityScopeFn(routed)
			check := func(want netip.Addr) {
				t.Helper()
				got := routingTestExchange(t, r, ctx, q)
				if len(got.Answer) != 3 || got.Answer[0].Header().Rrtype != D.TypeCNAME || leaf.queryCount.Load() != 0 {
					t.Fatal("cache miss or lost CNAME")
				}
				if ip, _ := speedCheckAddress(got.Answer[1]); ip != want {
					t.Fatalf("first = %v want %v", ip, want)
				}
			}
			store.ObserveActiveProbe(scope(second), "edge.example", second, ipquality.ProbeTierTLS, time.Millisecond, nil)
			check(first)
			store.ObserveFirstByte(scope(first), "edge.example", first, 180*time.Millisecond)
			store.ObserveFirstByte(scope(second), "edge.example", second, 12*time.Millisecond)
			check(second)
			// Neither repeated TCP_INFO from the fast handshake nor slow
			// application traffic from a sibling may reverse the result.
			for i := 0; i < 16; i++ {
				store.ObserveTCPInfo(scope(first), "edge.example", first, ipquality.TCPInfoSample{RTT: time.Millisecond})
				store.ObserveFirstByte(scope(second), "other.example", second, 500*time.Millisecond)
			}
			check(second)
			for i := 0; i < 10; i++ {
				store.ObserveFirstByte(scope(second), "edge.example", second, 12*time.Millisecond)
			}
			store.ObserveFirstByte(scope(second), "edge.example", second, time.Second)
			check(second)
			store.ObserveFirstByte(scope(second), "edge.example", second, time.Second)
			check(first)
			for i := 0; i < 5; i++ {
				store.ObserveFirstByte(scope(second), "edge.example", second, 12*time.Millisecond)
			}
			check(second)
			// A different exit must not inherit the first exit's ranking.
			other := withDNSQualityScope(routed, ipquality.Scope{Interface: "other"})
			unchanged := a.Copy()
			r.rankCachedAddresses(other, q, unchanged)
			if ip, _ := speedCheckAddress(unchanged.Answer[1]); ip != first {
				t.Fatal("quality crossed interfaces")
			}
			mixed := a.Copy()
			unrelated := D.Copy(mixed.Answer[1])
			unrelated.Header().Name = "unrelated.example."
			mixed.Answer = append(mixed.Answer, unrelated, D.Copy(mixed.Answer[2]))
			mixed.Answer[4].Header().Ttl = 120
			r.rankCachedAddresses(routed, q, mixed)
			if mixed.Answer[3] != unrelated || mixed.Answer[1].Header().Ttl != 90 || mixed.Answer[2].Header().Ttl != 120 || mixed.Answer[4].Header().Ttl != 60 {
				t.Fatal("lost duplicate, TTL or unrelated record")
			}
			store.ObserveEarlyFailure(scope(second), "edge.example", second, syscall.ECONNRESET)
			check(first)
			store = ipquality.NewStore()
			r.speedChecker.quality = store
			store.ObserveEarlyFailure(scope(first), "edge.example", first, syscall.ECONNRESET)
			check(second)
			cached, _, _ := getMsgFromCache(r.cache, key)
			if ip, _ := speedCheckAddress(cached.Answer[1]); ip != first {
				t.Fatal("cache snapshot mutated")
			}
			for _, protect := range []func(*D.Msg, *D.Msg){
				func(q, a *D.Msg) { a.AuthenticatedData = true },
				func(q, a *D.Msg) { q.SetEdns0(1232, true) },
				func(q, a *D.Msg) { a.Truncated = true },
				func(q, a *D.Msg) { a.Answer = append(a.Answer, &D.RRSIG{Hdr: D.RR_Header{Rrtype: D.TypeRRSIG}}) },
			} {
				query, answer := q.Copy(), a.Copy()
				protect(query, answer)
				r.rankCachedAddresses(routed, query, answer)
				if ip, _ := speedCheckAddress(answer.Answer[1]); ip != first {
					t.Fatal("protected answer reordered")
				}
			}
			leaf.kind.Store(int32(C.Socks5))
			proxy, _, err := r.prepareDNSRouting(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			r.rankCachedAddresses(proxy, q, a)
			if ip, _ := speedCheckAddress(a.Answer[1]); ip != first {
				t.Fatal("proxy answer reordered")
			}
		})
	}
}
