package dns

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/ipquality"
	D "github.com/miekg/dns"
)

func TestSpeedCheckPassiveQualityDemotesLossyAndCircuitBrokenIP(t *testing.T) {
	store := ipquality.NewStore()
	scope := ipquality.Scope{Interface: "eth0", RoutingMark: 7}
	lossyIP := netip.MustParseAddr("192.0.2.1")
	healthyIP := netip.MustParseAddr("192.0.2.2")

	// Data-plane telemetry shows lossyIP has 12% retransmits despite low base RTT.
	store.ObserveTCPInfo(scope, "cdn.example", lossyIP, ipquality.TCPInfoSample{
		RTT: 15 * time.Millisecond, MinRTT: 14 * time.Millisecond,
		SegsOut: 100, TotalRetrans: 12, BytesTransferred: 128 * 1024, DeliveryRate: 512 * 1024,
	})
	store.ObserveTCPInfo(scope, "cdn.example", healthyIP, ipquality.TCPInfoSample{
		RTT: 45 * time.Millisecond, MinRTT: 42 * time.Millisecond,
		SegsOut: 100, TotalRetrans: 0, BytesTransferred: 128 * 1024, DeliveryRate: 4 * 1024 * 1024,
	})

	checker := speedCheckTestChecker(t, time.Second, 4)
	checker.quality = store
	checker.probe = func(_ context.Context, ip netip.Addr, mode speedCheckMode) (time.Duration, error) {
		if mode.method != probeMethodTLS || mode.serverName != "cdn.example" {
			t.Errorf("expected TLS probe with SNI cdn.example, got %+v", mode)
		}
		if ip == lossyIP {
			return 15 * time.Millisecond, nil
		}
		return 45 * time.Millisecond, nil
	}

	query := new(D.Msg).SetQuestion("cdn.example.", D.TypeA)
	answer := selectionTestAnswer(query, "", lossyIP.String(), healthyIP.String())
	ctx := withDNSQualityScope(context.Background(), scope)
	got, _, err := checker.Exchange(ctx, []dnsClient{speedCheckTestClient{message: answer}}, query)
	if err != nil {
		t.Fatal(err)
	}
	ips := msgToIP(got)
	if len(ips) == 0 || ips[0] != healthyIP {
		t.Fatalf("DNS ranking did not prefer healthy IP over lossy low-RTT IP: %v", ips)
	}
}

func TestSpeedCheckPassiveFallbackRanksWhenAllActiveProbesFail(t *testing.T) {
	store := ipquality.NewStore()
	scope := ipquality.Scope{Interface: "eth0"}
	brokenIP := netip.MustParseAddr("192.0.2.10")
	workingIP := netip.MustParseAddr("192.0.2.11")

	// Service runs on a non-443/80 port, so active probes fail, but data-plane
	// observations already know brokenIP fails while workingIP delivers bytes.
	store.ObserveEarlyFailure(scope, "custom-port.example", brokenIP, syscall.ECONNRESET)
	store.ObserveFirstByte(scope, "custom-port.example", workingIP, 25*time.Millisecond)

	checker := speedCheckTestChecker(t, time.Second, 4)
	checker.quality = store
	checker.probe = func(context.Context, netip.Addr, speedCheckMode) (time.Duration, error) {
		return 0, syscall.ECONNREFUSED
	}

	query := new(D.Msg).SetQuestion("custom-port.example.", D.TypeA)
	answer := selectionTestAnswer(query, "", brokenIP.String(), workingIP.String())
	ctx := withDNSQualityScope(context.Background(), scope)
	got, _, err := checker.Exchange(ctx, []dnsClient{speedCheckTestClient{message: answer}}, query)
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Addr{workingIP, brokenIP}
	if !reflect.DeepEqual(msgToIP(got), want) {
		t.Fatalf("passive fallback did not rank by real data-plane quality: got %v want %v", msgToIP(got), want)
	}
}

func TestSpeedCheckHTTPSSVCBPortAndTLSSNIIsolation(t *testing.T) {
	checker := speedCheckTestChecker(t, time.Second, 4)
	var mu sync.Mutex
	var modes []speedCheckMode
	checker.probe = func(_ context.Context, _ netip.Addr, mode speedCheckMode) (time.Duration, error) {
		mu.Lock()
		modes = append(modes, mode)
		mu.Unlock()
		return 10 * time.Millisecond, nil
	}

	query := new(D.Msg).SetQuestion("svc.example.", D.TypeHTTPS)
	answer := speedCheckTestReply(t, query, `svc.example. 60 IN HTTPS 1 . alpn="h2" port=8443 ipv4hint=192.0.2.5`)
	if _, _, err := checker.Exchange(context.Background(), []dnsClient{speedCheckTestClient{message: answer}}, query); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(modes) != 1 || modes[0].method != probeMethodTLS || modes[0].port != 8443 || modes[0].serverName != "svc.example" {
		t.Fatalf("HTTPS SVCBPort or SNI was not forwarded to TLS probe: %+v", modes)
	}
}

func TestSpeedCheckPlainHTTPFallbackWhenTLSFailsImmediately(t *testing.T) {
	checker := speedCheckTestChecker(t, time.Second, 2)
	var seen []string
	checker.probe = func(_ context.Context, _ netip.Addr, mode speedCheckMode) (time.Duration, error) {
		seen = append(seen, mode.String())
		if mode.method == probeMethodTLS {
			return 0, errors.New("self-signed certificate")
		}
		return 8 * time.Millisecond, nil
	}
	query := new(D.Msg).SetQuestion("lan.example.", D.TypeA)
	answer := selectionTestAnswer(query, "", "192.0.2.50")
	started := time.Now()
	got, _, err := checker.Exchange(context.Background(), []dnsClient{speedCheckTestClient{message: answer}}, query)
	if err != nil || !speedCheckTestEqual(got, answer) {
		t.Fatalf("fallback to HTTP failed: %v %v", got, err)
	}
	if !reflect.DeepEqual(seen, []string{"tls:443", "http:80"}) {
		t.Fatalf("unexpected fallback sequence: %v", seen)
	}
	if elapsed := time.Since(started); elapsed > 80*time.Millisecond {
		t.Fatalf("immediate TLS failure waited needlessly for stage timer: %v", elapsed)
	}
}

func TestSpeedCheckDelayedUpstreamStillStartsAtTLS(t *testing.T) {
	// Reproduces P1-03: Upstream A returns IP1 whose both stages fail immediately;
	// Upstream B arrives 40ms later with IP2 that only serves HTTPS (tls:443).
	checker := speedCheckTestChecker(t, time.Second, 4)
	var mu sync.Mutex
	var events []string
	checker.probe = func(_ context.Context, ip netip.Addr, mode speedCheckMode) (time.Duration, error) {
		mu.Lock()
		events = append(events, ip.String()+"/"+mode.String())
		mu.Unlock()
		if ip == netip.MustParseAddr("192.0.2.2") && mode.method == probeMethodTLS && mode.port == 443 {
			return 15 * time.Millisecond, nil
		}
		return 0, syscall.ECONNREFUSED
	}
	query := new(D.Msg).SetQuestion("delayed-tls.example.", D.TypeA)
	first := selectionTestAnswer(query, "", "192.0.2.1")
	delayed := selectionTestAnswer(query, "", "192.0.2.2")

	got, _, err := checker.Exchange(context.Background(), []dnsClient{
		speedCheckTestClient{message: first},
		speedCheckTestClient{message: delayed, delay: 40 * time.Millisecond},
	}, query)
	if err != nil {
		t.Fatal(err)
	}
	if ips := msgToIP(got); !reflect.DeepEqual(ips, []netip.Addr{netip.MustParseAddr("192.0.2.2")}) {
		t.Fatalf("delayed HTTPS-only upstream did not win via TLS: got=%v events=%v", ips, events)
	}
	mu.Lock()
	defer mu.Unlock()
	foundLateTLS := false
	for _, ev := range events {
		if ev == "192.0.2.2/tls:443" {
			foundLateTLS = true
		}
	}
	if !foundLateTLS {
		t.Fatalf("delayed candidate skipped TLS stage: events=%v", events)
	}
}

func TestSpeedCheckHTTPSMultiPortSharedIPIsolated(t *testing.T) {
	// Reproduces P1-04: 192.0.2.1:443 is healthy, 192.0.2.1:8443 is dead,
	// 192.0.2.2:8443 is healthy. Binding 2 must pick 192.0.2.2, never reuse :443.
	checker := speedCheckTestChecker(t, time.Second, 8)
	checker.probe = func(_ context.Context, ip netip.Addr, mode speedCheckMode) (time.Duration, error) {
		switch {
		case ip == netip.MustParseAddr("192.0.2.1") && mode.port == 443 && mode.method == probeMethodTLS:
			return 5 * time.Millisecond, nil
		case ip == netip.MustParseAddr("192.0.2.2") && mode.port == 8443 && mode.method == probeMethodTLS:
			return 20 * time.Millisecond, nil
		default:
			return 0, syscall.ECONNREFUSED
		}
	}
	query := new(D.Msg).SetQuestion("multiport.example.", D.TypeHTTPS)
	answer := speedCheckTestReply(t, query,
		`multiport.example. 60 IN HTTPS 1 a.example. alpn="h2" port=443 ipv4hint=192.0.2.1`,
		`multiport.example. 60 IN HTTPS 2 b.example. alpn="h2" port=8443 ipv4hint=192.0.2.1,192.0.2.2`,
	)
	got, _, err := checker.Exchange(context.Background(), []dnsClient{speedCheckTestClient{message: answer}}, query)
	if err != nil {
		t.Fatal(err)
	}
	h1, _ := speedCheckHTTPSHintsWithPort(got.Answer[0].(*D.HTTPS))
	h2, _ := speedCheckHTTPSHintsWithPort(got.Answer[1].(*D.HTTPS))
	if !reflect.DeepEqual(h1, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) ||
		!reflect.DeepEqual(h2, []netip.Addr{netip.MustParseAddr("192.0.2.2")}) {
		t.Fatalf("multi-port HTTPS bindings cross-contaminated: h1=%v h2=%v", h1, h2)
	}
}

func TestSpeedCheckVerifiedTLSOutranksFasterPlainHTTPFallback(t *testing.T) {
	// Reproduces P2-05: 160ms verified TLS must beat and never be pruned by 5ms
	// plain HTTP where TLS failed.
	checker := speedCheckTestChecker(t, time.Second, 4)
	checker.probe = func(_ context.Context, ip netip.Addr, mode speedCheckMode) (time.Duration, error) {
		if ip == netip.MustParseAddr("192.0.2.1") {
			if mode.method == probeMethodTLS {
				return 160 * time.Millisecond, nil
			}
			return 0, errors.New("not needed")
		}
		// 192.0.2.2 fails TLS (e.g. SNI reset / forged cert) but accepts plain HTTP in 5ms.
		if mode.method == probeMethodTLS {
			return 0, errors.New("tls handshake failed")
		}
		return 5 * time.Millisecond, nil
	}
	query := new(D.Msg).SetQuestion("tls-tier.example.", D.TypeA)
	answer := selectionTestAnswer(query, "", "192.0.2.2", "192.0.2.1")
	got, _, err := checker.Exchange(context.Background(), []dnsClient{speedCheckTestClient{message: answer}}, query)
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	if !reflect.DeepEqual(msgToIP(got), want) {
		t.Fatalf("plain HTTP fallback beat or mixed with verified TLS: got=%v want=%v", msgToIP(got), want)
	}
}

func TestSpeedCheckDualStackPlainHTTPCannotSuppressVerifiedTLS(t *testing.T) {
	// Reproduces P2-05 in dual-stack: IPv6 passes verified TLS (120ms), IPv4 fails
	// TLS and only passes plain HTTP (5ms). HTTP must not suppress IPv6.
	q6 := new(D.Msg).SetQuestion("ds-tls.example.", D.TypeAAAA)
	q4 := new(D.Msg).SetQuestion("ds-tls.example.", D.TypeA)
	a6 := selectionTestAnswer(q6, "", "2001:db8::1")
	a4 := selectionTestAnswer(q4, "", "192.0.2.1")
	m6 := &dualStackMeasurements{rtts: make(map[netip.Addr]time.Duration)}
	m4 := &dualStackMeasurements{rtts: make(map[netip.Addr]time.Duration)}
	m6.observeTiered(netip.MustParseAddr("2001:db8::1"), 120*time.Millisecond, ipquality.ProbeTierTLS, nil)
	m4.observeTiered(netip.MustParseAddr("192.0.2.1"), 5*time.Millisecond, ipquality.ProbeTierHTTP, nil)
	d := dualStackDecision{
		query: q6, otherQuery: q4, primary: m6, other: m4,
		threshold: 10 * time.Millisecond, ready: true,
		auxiliary: dualStackExchangeResult{message: a4, cache: true},
	}
	got, _ := d.prefer(a6, true)
	if len(msgToIP(got)) != 1 || msgToIP(got)[0] != netip.MustParseAddr("2001:db8::1") {
		t.Fatalf("HTTP IPv4 suppressed verified-TLS IPv6: %v", got)
	}
}

func TestSpeedCheckSharedPoolIsolatesSNIAcrossDomains(t *testing.T) {
	// Reproduces P2-09: Real frozen DIRECT route with shared probe pool must NOT
	// reuse a.example's TLS probe for b.example on the same IP, while concurrent
	// queries for a.example share 1 probe.
	routingTestEnable(t)
	leaf := newRoutingTestOutbound("sni-direct")
	checker := speedCheckTestChecker(t, time.Second, 8)
	var mu sync.Mutex
	counts := make(map[string]int)
	checker.probe = func(_ context.Context, ip netip.Addr, mode speedCheckMode) (time.Duration, error) {
		mu.Lock()
		counts[mode.serverName+"|"+ip.String()+"|"+mode.String()]++
		mu.Unlock()
		return 10 * time.Millisecond, nil
	}

	r := NewResolver(nativeRoutingTestConfig())
	defer r.Close()

	runQuery := func(domain string) {
		q := new(D.Msg).SetQuestion(domain+".", D.TypeA)
		ctx, _, err := r.Resolver.prepareDNSRouting(routingTestContext(leaf, routingTestOrigin()), q)
		if err != nil {
			t.Fatal(err)
		}
		ans := selectionTestAnswer(q, "", "192.0.2.77")
		if _, _, err := checker.Exchange(ctx, []dnsClient{speedCheckTestClient{message: ans}}, q); err != nil {
			t.Fatal(err)
		}
	}
	runQuery("a.example")
	runQuery("a.example") // within 1s pool sample cache -> reused!
	runQuery("b.example") // different SNI on same IP -> MUST probe separately!

	mu.Lock()
	defer mu.Unlock()
	if counts["a.example|192.0.2.77|tls:443"] != 1 {
		t.Fatalf("same-SNI probe was not reused from shared pool: %v", counts)
	}
	if counts["b.example|192.0.2.77|tls:443"] != 1 {
		t.Fatalf("different-SNI domain reused another domain's TLS probe: %v", counts)
	}
}

func TestSpeedCheckADOnlyQueryStillOptimizes(t *testing.T) {
	query := new(D.Msg).SetQuestion("ad-query.example.", D.TypeA)
	query.AuthenticatedData = true
	answer := speedCheckTestReply(t, query, "ad-query.example. 60 IN A 192.0.2.1", "ad-query.example. 60 IN A 192.0.2.2")
	answer.AuthenticatedData = false
	checker := speedCheckTestChecker(t, time.Second, 2)
	checker.probe = func(_ context.Context, ip netip.Addr, _ speedCheckMode) (time.Duration, error) {
		if ip == netip.MustParseAddr("192.0.2.2") {
			return time.Millisecond, nil
		}
		return time.Second, nil
	}
	got, _, err := checker.Exchange(context.Background(), []dnsClient{speedCheckTestClient{message: answer}}, query)
	if err != nil || len(got.Answer) != 1 || got.Answer[0].(*D.A).A.String() != "192.0.2.2" {
		t.Fatalf("AD query flag disabled optimization: answer=%v error=%v", got, err)
	}
	checker.candidates.store("ad-only", 0, query, answer)
	if cached, _ := checker.candidates.get("ad-only"); cached == nil {
		t.Fatal("AD-only query disabled safe raw candidate reuse")
	}
}

func TestSpeedCheckCircuitOpenTLSCannotHideHealthyPassivePeer(t *testing.T) {
	query := new(D.Msg).SetQuestion("edge.example.", D.TypeA)
	checker := speedCheckTestChecker(t, time.Second, 4)
	checker.quality = ipquality.NewStore()
	scope := ipquality.Scope{}
	bad, good := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	checker.quality.ObserveEarlyFailure(scope, "edge.example", bad, syscall.ECONNRESET)
	checker.quality.ObserveFirstByte(scope, "edge.example", good, 8*time.Millisecond)
	checker.probe = func(_ context.Context, ip netip.Addr, _ speedCheckMode) (time.Duration, error) {
		if ip == good {
			return 0, syscall.ECONNREFUSED
		}
		return time.Millisecond, nil
	}
	answer, _, err := checker.Exchange(withDNSQualityScope(context.Background(), scope), []dnsClient{speedCheckTestClient{message: selectionTestAnswer(query, "", bad.String(), good.String())}}, query)
	if err != nil {
		t.Fatal(err)
	}
	if ips := msgToIP(answer); len(ips) == 0 || ips[0] != good {
		t.Fatalf("unexpected order: %v", ips)
	}
}

// withDNSQualityScope supplies an explicit quality scope in unit tests without
// constructing a full tunnel routing plan.
func withDNSQualityScope(ctx context.Context, scope ipquality.Scope) context.Context {
	return context.WithValue(ctx, dnsQualityScopeKey{}, scope)
}
