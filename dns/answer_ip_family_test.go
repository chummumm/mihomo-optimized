package dns

import (
	"context"
	"crypto"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/fakeip"
	"github.com/metacubex/mihomo/component/resolver"
	"github.com/metacubex/mihomo/component/trie"
	C "github.com/metacubex/mihomo/constant"
	icontext "github.com/metacubex/mihomo/context"
	D "github.com/miekg/dns"
)

func TestAnswerIPFamilyMatching(t *testing.T) {
	p, err := NewAnswerIPFamilyPolicy(map[string]string{
		"+.example, single.test , *.level.test.":             "ipv4",
		"+.nested.example, *.example":                        "ipv6",
		"free.nested.example, exact.example, +.long.example": "any",
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]C.TargetIPFamily{
		"EXAMPLE.":            C.TargetIPv4,
		"x.example":           C.TargetIPv6,
		"b.x.example":         C.TargetIPv4,
		"long.example":        C.TargetIPv6,
		"child.long.example":  C.TargetIPAny,
		"x.nested.example":    C.TargetIPv6,
		"free.nested.example": C.TargetIPAny,
		"EXACT.EXAMPLE.":      C.TargetIPAny,
		"notexample":          C.TargetIPAny,
		"single.test":         C.TargetIPv4,
		"a.single.test":       C.TargetIPAny,
		"a.level.test":        C.TargetIPv4,
		"level.test":          C.TargetIPAny,
		"a.b.level.test":      C.TargetIPAny,
	} {
		if got := p.Family(name); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

func TestAnswerIPFamilyRejectsInvalidPatterns(t *testing.T) {
	for _, tt := range []struct {
		entries map[string]string
		want    string
	}{
		{map[string]string{"+.a.com,": "ipv4"}, "empty domain pattern"},
		{map[string]string{",+.a.com": "ipv4"}, "empty domain pattern"},
		{map[string]string{"+.a.com, ,+.b.com": "ipv4"}, "empty domain pattern"},
		{map[string]string{"": "ipv4"}, "empty domain pattern"},
		{map[string]string{"+.a.com,+.A.com.": "ipv4"}, `duplicate domain pattern "+.a.com"`},
		{map[string]string{"a.test, *.B.test.": "ipv4", "*.b.test": "any"}, `duplicate domain pattern "*.b.test"`},
		{map[string]string{"Example": "ipv4", "example.": "ipv6"}, `duplicate domain pattern "example"`},
		{map[string]string{"+.example": "auto"}, "expected any, ipv4 or ipv6"},
		{map[string]string{"example": ""}, "expected any, ipv4 or ipv6"},
		{map[string]string{"example.*.test": "ipv4"}, "invalid domain pattern"},
		{map[string]string{"*.": "ipv4"}, "invalid domain pattern"},
		{map[string]string{"geosite:a,b": "ipv4"}, `invalid domain pattern "geosite:a"`},
		{map[string]string{"rule-set:a,b": "ipv4"}, `invalid domain pattern "rule-set:a"`},
	} {
		if _, err := NewAnswerIPFamilyPolicy(tt.entries); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("policy %v: expected error containing %q, got %v", tt.entries, tt.want, err)
		}
	}
}

func TestAnswerIPFamilyCopiesAndFiltersEverySection(t *testing.T) {
	q, a := answerPolicyMessage(t, D.TypeAAAA, "www.example. 60 IN CNAME alias.example.", "alias.example. 120 IN AAAA 2001:db8::1")
	soa, _ := D.NewRR("example. 120 IN SOA ns.example. hostmaster.example. 1 60 60 60 120")
	ns, _ := D.NewRR("example. 60 IN NS ns.example.")
	a.Authoritative = true
	a.Ns = []D.RR{soa, ns, a.Answer[1]}
	a.Extra = []D.RR{a.Answer[0], a.Answer[1]}
	a.SetEdns0(1400, false)
	a.IsEdns0().Option = []D.EDNS0{&D.EDNS0_PADDING{Padding: []byte{0, 0}}}
	before := a.String()
	got := applyAnswerIPFamily(q, a, C.TargetIPv4)
	assertAnswerFamilyNODATA(t, got)
	if len(got.Extra) != 1 || got.IsEdns0() == nil || got.IsEdns0().String() != a.IsEdns0().String() {
		t.Fatalf("expected only the original OPT in Extra: %v", got)
	}
	if a.String() != before {
		t.Fatal("mutated shared upstream message")
	}
}

func assertAnswerFamilyNODATA(t *testing.T, answer *D.Msg) {
	t.Helper()
	if answer == nil || answer.Rcode != D.RcodeSuccess || len(answer.Answer) != 0 ||
		len(answer.Ns) != 1 || answer.AuthenticatedData || answer.Authoritative {
		t.Fatalf("expected clean NOERROR/NODATA: %v", answer)
	}
	soa, ok := answer.Ns[0].(*D.SOA)
	if !ok || soa.Hdr.Ttl != 0 || soa.Minttl != 0 {
		t.Fatalf("expected SOA with zero TTL and MINIMUM: %v", answer)
	}
}

func TestAnswerIPFamilyDropsCNAMEWithoutBlockedAddress(t *testing.T) {
	q, a := answerPolicyMessage(t, D.TypeAAAA, "www.example. 60 IN CNAME alias.other.")
	glue, _ := D.NewRR("alias.other. 120 IN A 192.0.2.1")
	a.Extra = []D.RR{glue}
	before := a.String()

	got := applyAnswerIPFamily(q, a, C.TargetIPv4)
	assertAnswerFamilyNODATA(t, got)
	if len(got.Extra) != 0 || a.String() != before {
		t.Fatalf("alias glue escaped or original response changed: %v", got)
	}

	q.Question[0].Qtype = D.TypeA
	a.Question = q.Question
	if got := applyAnswerIPFamily(q, a, C.TargetIPv4); got != a {
		t.Fatalf("incomplete allowed chain was changed: %v", got)
	}

	q, a = answerPolicyMessage(t, D.TypeCNAME, "www.example. 60 IN CNAME alias.other.")
	if got := applyAnswerIPFamily(q, a, C.TargetIPv4); got != a {
		t.Fatalf("explicit CNAME answer was changed: %v", got)
	}
}

func TestAnswerIPFamilyFlattensCompleteAllowedCNAME(t *testing.T) {
	for _, tc := range []struct {
		name   string
		qtype  uint16
		family C.TargetIPFamily
		record string
		ip     string
	}{
		{"ipv4", D.TypeA, C.TargetIPv4, "edge.other. 120 IN A 192.0.2.1", "192.0.2.1"},
		{"ipv6", D.TypeAAAA, C.TargetIPv6, "edge.other. 120 IN AAAA 2001:db8::1", "2001:db8::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, a := answerPolicyMessage(t, tc.qtype,
				"www.example. 30 IN CNAME alias.other.", "alias.other. 60 IN CNAME edge.other.", tc.record)
			before := a.String()
			got := applyAnswerIPFamily(q, a, tc.family)
			if got.Rcode != D.RcodeSuccess || len(got.Answer) != 1 {
				t.Fatalf("expected one flattened address: %v", got)
			}
			rr := got.Answer[0]
			address, valid := speedCheckAddress(rr)
			if !valid || address.String() != tc.ip || rr.Header().Name != q.Question[0].Name ||
				rr.Header().Rrtype != tc.qtype || rr.Header().Ttl != 30 || a.String() != before {
				t.Fatalf("wrong flattened address or mutated upstream response: %v", got)
			}
			if unchanged := applyAnswerIPFamily(q, got, tc.family); unchanged != got {
				t.Fatal("copied an unchanged direct answer")
			}
		})
	}
}

func TestAnswerIPFamilyHTTPSAndSVCBHints(t *testing.T) {
	for _, rrtype := range []string{"HTTPS", "SVCB"} {
		for _, family := range []C.TargetIPFamily{C.TargetIPv4, C.TargetIPv6} {
			qtype := D.TypeHTTPS
			if rrtype == "SVCB" {
				qtype = D.TypeSVCB
			}
			q, a := answerPolicyMessage(t, qtype, "www.example. 60 IN "+rrtype+" 1 . mandatory=alpn,ipv4hint,ipv6hint alpn=h2 ipv4hint=192.0.2.1 ipv6hint=2001:db8::1")
			a.Extra = append(a.Extra, D.Copy(a.Answer[0]))
			before := a.String()
			got := applyAnswerIPFamily(q, a, family)
			blocked, allowed := "ipv6hint", "ipv4hint"
			if family == C.TargetIPv6 {
				blocked, allowed = allowed, blocked
			}
			if strings.Contains(got.String(), blocked) || !strings.Contains(got.String(), allowed) || !strings.Contains(got.String(), "alpn") {
				t.Fatalf("invalid service filtering: %s", got)
			}
			wire, err := got.Pack()
			if err != nil {
				t.Fatal(err)
			}
			if err := new(D.Msg).Unpack(wire); err != nil {
				t.Fatal(err)
			}
			if a.String() != before {
				t.Fatal("mutated a shared SvcParam")
			}
		}
	}
	q, a := answerPolicyMessage(t, D.TypeHTTPS, "www.example. 60 IN HTTPS 1 . mandatory=ipv6hint ipv6hint=2001:db8::1")
	got := applyAnswerIPFamily(q, a, C.TargetIPv4)
	if strings.Contains(got.String(), "mandatory") || len(got.Answer) != 1 {
		t.Fatalf("empty mandatory not removed: %s", got)
	}
}

func TestAnswerIPFamilyProtectedResponses(t *testing.T) {
	for _, protection := range []string{"DO", "CD", "AD", "RRSIG", "TC"} {
		t.Run(protection, func(t *testing.T) {
			q, a := answerPolicyMessage(t, D.TypeAAAA, "www.example. 60 IN CNAME alias.other.", "alias.other. 60 IN AAAA 2001:db8::1")
			q.SetEdns0(1232, protection == "DO")
			switch protection {
			case "CD":
				q.CheckingDisabled = true
			case "AD":
				a.AuthenticatedData = true
			case "TC":
				a.Truncated = true
			case "RRSIG":
				a.Answer = append(a.Answer, &D.RRSIG{Hdr: D.RR_Header{Name: "www.example.", Rrtype: D.TypeRRSIG, Class: D.ClassINET}})
			}
			before := a.String()
			got := applyAnswerIPFamily(q, a, C.TargetIPv4)
			if got.Rcode != D.RcodeRefused || len(got.Answer) != 0 || len(got.Ns) != 0 || got.AuthenticatedData || got.IsEdns0() == nil {
				t.Fatalf("unsafe protected answer: %s", got)
			}
			opts := got.IsEdns0().Option
			if len(opts) != 1 || opts[0].(*D.EDNS0_EDE).InfoCode != D.ExtendedErrorCodeFiltered {
				t.Fatalf("missing filter reason: %s", got)
			}
			if a.String() != before {
				t.Fatal("mutated protected shared response")
			}
			if got := applyAnswerIPFamily(q, a, C.TargetIPv6); got != a {
				t.Fatal("changed permitted protected response")
			}
			a.Answer = append(a.Answer[:1], a.Answer[2:]...)
			if got := applyAnswerIPFamily(q, a, C.TargetIPv4); got.Rcode != D.RcodeRefused {
				t.Fatalf("protected CNAME without an address escaped filtering: %v", got)
			}
		})
	}
}

func TestAnswerIPFamilyKeepsResolverErrorsAndNegativeFacts(t *testing.T) {
	q, a := answerPolicyMessage(t, D.TypeAAAA, "www.example. 60 IN CNAME alias.other.")
	soa, _ := D.NewRR("example. 120 IN SOA ns.example. hostmaster.example. 1 60 60 60 120")
	a.Ns = []D.RR{soa}
	for _, code := range []int{D.RcodeNameError, D.RcodeServerFailure} {
		a.Rcode = code
		if got := applyAnswerIPFamily(q, a, C.TargetIPv4); got != a {
			t.Fatal("changed an upstream negative fact")
		}
	}
	a.Rcode, a.Answer = D.RcodeSuccess, nil
	if got := applyAnswerIPFamily(q, a, C.TargetIPv4); got != a || a.Ns[0].Header().Ttl != 120 {
		t.Fatalf("changed an upstream NODATA answer: %v", got)
	}
	p, _ := NewAnswerIPFamilyPolicy(map[string]string{"+.example": "ipv4"})
	failure := errors.New("upstream timeout")
	h := withAnswerIPFamilyPolicy(p)(func(*icontext.DNSContext, *D.Msg) (*D.Msg, error) { return nil, failure })
	if _, err := h(icontext.NewDNSContext(context.Background()), q); !errors.Is(err, failure) {
		t.Fatal("lost upstream error", err)
	}
}

func TestAnswerIPFamilyOnlyChangesClientOutputNotCache(t *testing.T) {
	q, a := answerPolicyMessage(t, D.TypeAAAA, "www.example. 120 IN AAAA 2001:db8::1")
	client := &answerPolicyTestClient{answer: a}
	r := NewResolverFromClient(client)
	defer r.Close()
	r.answerPolicy.IPFamily, _ = NewAnswerIPFamilyPolicy(map[string]string{"+.example": "ipv4"})
	h := newHandler(r, &ResolverEnhancer{mode: C.DNSNormal, ipv6: true})
	got, err := h(icontext.NewDNSContext(context.Background()), q)
	if err != nil || len(got.Answer) != 0 {
		t.Fatalf("client not filtered: %v %v", got, err)
	}
	raw, err := r.ExchangeContext(context.Background(), q)
	if err != nil || len(raw.Answer) != 1 || raw.Answer[0].Header().Ttl == 0 || client.calls.Load() != 1 {
		t.Fatalf("raw cache was changed: %v %v", raw, err)
	}
	// A newly installed handler can remove the policy without waiting for a
	// synthetic negative cache to expire.
	r.answerPolicy.IPFamily = nil
	got, err = newHandler(r, &ResolverEnhancer{mode: C.DNSNormal, ipv6: true})(icontext.NewDNSContext(context.Background()), q)
	if err != nil || len(got.Answer) != 1 {
		t.Fatalf("reload retained derived NODATA: %v %v", got, err)
	}
}

func TestAnswerIPFamilyOnNewService(t *testing.T) {
	policy, err := NewAnswerIPFamilyPolicy(map[string]string{"restricted.example": "ipv4"})
	if err != nil {
		t.Fatal(err)
	}
	r := NewResolver(Config{IPv6: true, AnswerPolicy: AnswerPolicy{IPFamily: policy}})
	t.Cleanup(r.Close)
	service := NewService(r, NewEnhancer(fakeIPRoutingTestEnhancer(t)))
	ctx := context.Background()

	blocked := fakeIPRoutingTestServe(t, service, ctx, "restricted.example", D.TypeAAAA)
	if len(blocked.Answer) != 0 || len(blocked.Ns) != 1 || blocked.Ns[0].Header().Rrtype != D.TypeSOA || blocked.Ns[0].Header().Ttl != 0 {
		t.Fatalf("restricted AAAA did not return zero-TTL NODATA: %v", blocked)
	}
	allowed := fakeIPRoutingTestServe(t, service, ctx, "restricted.example", D.TypeA)
	if len(allowed.Answer) != 1 || allowed.Answer[0].Header().Rrtype != D.TypeA {
		t.Fatalf("restricted domain did not receive an allowed A answer: %v", allowed)
	}
	unmatched := fakeIPRoutingTestServe(t, service, ctx, "unmatched.example", D.TypeAAAA)
	if len(unmatched.Answer) != 1 || unmatched.Answer[0].Header().Rrtype != D.TypeAAAA {
		t.Fatalf("unmatched domain did not receive an AAAA answer: %v", unmatched)
	}
}

func TestAnswerIPFamilyCNAMEOnNewService(t *testing.T) {
	policy, err := NewAnswerIPFamilyPolicy(map[string]string{"+.example": "ipv4"})
	if err != nil {
		t.Fatal(err)
	}
	upstream := newSharedDNSTestServer(t, "udp")
	r := NewResolver(Config{
		IPv6:         true,
		Main:         []NameServer{{Net: "udp", Addr: upstream.address}},
		SpeedCheck:   SpeedCheckConfig{Mode: []string{}},
		AnswerPolicy: AnswerPolicy{IPFamily: policy},
	})
	t.Cleanup(r.Close)
	service := NewService(r, NewEnhancer(EnhancerConfig{IPv6: true, EnhancedMode: C.DNSNormal}))
	for _, tc := range []struct {
		qtype  uint16
		record string
	}{
		{D.TypeAAAA, "alias.other. 120 IN AAAA 2001:db8::1"},
		{D.TypeA, "alias.other. 120 IN A 192.0.2.1"},
	} {
		t.Run(D.TypeToString[tc.qtype], func(t *testing.T) {
			query, upstreamAnswer := answerPolicyMessage(t, tc.qtype, "www.example. 60 IN CNAME alias.other.", tc.record)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			type response struct {
				answer *D.Msg
				err    error
			}
			results := make(chan response, 1)
			go func() {
				answer, err := service.ServeMsg(ctx, query)
				results <- response{answer, err}
			}()
			wire := upstream.next(t)
			if err := wire.reply(upstreamAnswer.SetReply(wire.message)); err != nil {
				t.Fatal(err)
			}
			got := <-results
			if got.err != nil {
				t.Fatal(got.err)
			}
			if tc.qtype == D.TypeAAAA {
				assertAnswerFamilyNODATA(t, got.answer)
			} else if got.answer == nil || len(got.answer.Answer) != 1 ||
				got.answer.Answer[0].Header().Rrtype != D.TypeA || got.answer.Answer[0].Header().Name != "www.example." {
				t.Fatalf("service leaked the alias target in the allowed reply: %v", got.answer)
			}

			cached, _, hit := r.cache.GetWithExpire(r.cacheKey(ctx, query))
			if !hit || len(cached.Answer) != 2 || cached.Answer[0].Header().Rrtype != D.TypeCNAME ||
				cached.Answer[0].Header().Ttl != 60 || cached.Answer[1].Header().Name != "alias.other." ||
				cached.Answer[1].Header().Rrtype != tc.qtype {
				t.Fatalf("service changed the cached upstream chain: %v", cached)
			}
		})
	}
}

func TestAnswerIPFamilyFollowsOriginalHostsAlias(t *testing.T) {
	saved := resolver.DefaultHosts
	t.Cleanup(func() { resolver.DefaultHosts = saved })
	hosts := trie.New[resolver.HostValue]()
	_ = hosts.Insert("original.example", resolver.HostValue{IsDomain: true, Domain: "alias.other"})
	resolver.DefaultHosts = resolver.NewHosts(hosts)
	p, _ := NewAnswerIPFamilyPolicy(map[string]string{"original.example": "ipv4", "alias.other": "ipv6"})
	terminal := func(_ *icontext.DNSContext, query *D.Msg) (*D.Msg, error) {
		if query.Question[0].Name != "alias.other." {
			t.Fatalf("hosts did not resolve the alias target: %v", query)
		}
		return fakeIPRoutingTestReply(query), nil
	}
	h := withAnswerIPFamilyPolicy(p)(withHosts(&ResolverEnhancer{mode: C.DNSNormal})(terminal))
	q := new(D.Msg).SetQuestion("original.example.", D.TypeAAAA)
	got, err := h(icontext.NewDNSContext(context.Background()), q)
	if err != nil || got == nil || got.Question[0].Name != q.Question[0].Name {
		t.Fatalf("alias changed the selected family: %v %v", got, err)
	}
	assertAnswerFamilyNODATA(t, got)
	q.SetQuestion("original.example.", D.TypeA)
	got, err = h(icontext.NewDNSContext(context.Background()), q)
	if err != nil || got == nil || len(got.Answer) != 1 ||
		got.Answer[0].Header().Rrtype != D.TypeA || got.Answer[0].Header().Name != q.Question[0].Name {
		t.Fatalf("expected an A record for the original alias: %v %v", got, err)
	}
}

func TestAnswerIPFamilyBlocksFakeAllocationWithoutLookup(t *testing.T) {
	pool, err := fakeip.New(fakeip.Options{IPNet: netip.MustParsePrefix("198.18.0.1/16"), Size: 16})
	if err != nil {
		t.Fatal(err)
	}
	pool6, err := fakeip.New(fakeip.Options{IPNet: netip.MustParsePrefix("fd00::1/64"), Size: 16})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := NewAnswerIPFamilyPolicy(map[string]string{"+.example": "ipv4"})
	endpoint := func(*icontext.DNSContext, *D.Msg) (*D.Msg, error) {
		t.Fatal("fake-IP issued a real DNS lookup")
		return nil, nil
	}
	h := withAnswerIPFamilyPolicy(p)(withFakeIP(&fakeip.Skipper{}, pool, pool6, 1)(endpoint))
	q := new(D.Msg).SetQuestion("www.example.", D.TypeAAAA)
	got, err := h(icontext.NewDNSContext(context.Background()), q)
	if err != nil || len(got.Answer) != 0 || got.Rcode != D.RcodeSuccess || got.Ns[0].Header().Ttl != 0 {
		t.Fatalf("forbidden fake family escaped: %v %v", got, err)
	}
	q.SetQuestion("www.example.", D.TypeA)
	got, err = h(icontext.NewDNSContext(context.Background()), q)
	if err != nil || len(got.Answer) != 1 || got.Answer[0].Header().Rrtype != D.TypeA {
		t.Fatalf("allowed fake family stopped: %v %v", got, err)
	}
}

func TestAnswerIPFamilyDNSSECValidatingWireClient(t *testing.T) {
	key := &D.DNSKEY{Hdr: D.RR_Header{Name: "example.", Rrtype: D.TypeDNSKEY, Class: D.ClassINET, Ttl: 60},
		Flags: 256, Protocol: 3, Algorithm: D.ED25519}
	private, err := key.Generate(256)
	if err != nil {
		t.Fatal(err)
	}
	q, signed := answerPolicyMessage(t, D.TypeAAAA, "www.example. 60 IN AAAA 2001:db8::1")
	now := time.Now()
	signature := &D.RRSIG{Hdr: D.RR_Header{Name: q.Question[0].Name, Rrtype: D.TypeRRSIG, Class: D.ClassINET, Ttl: 60},
		Algorithm: key.Algorithm, KeyTag: key.KeyTag(), SignerName: key.Hdr.Name,
		Inception: uint32(now.Add(-time.Minute).Unix()), Expiration: uint32(now.Add(time.Hour).Unix())}
	if err := signature.Sign(private.(crypto.Signer), signed.Answer); err != nil {
		t.Fatal(err)
	}
	signed.Answer = append(signed.Answer, signature)
	q.SetEdns0(1232, true)
	for _, family := range []string{"ipv6", "ipv4"} {
		t.Run(family, func(t *testing.T) {
			r := NewResolverFromClient(&answerPolicyTestClient{answer: signed})
			defer r.Close()
			r.answerPolicy.IPFamily, _ = NewAnswerIPFamilyPolicy(map[string]string{"+.example": family})
			h := newHandler(r, &ResolverEnhancer{mode: C.DNSNormal, ipv6: true})
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			server := &D.Server{PacketConn: pc, NotifyStartedFunc: func() { close(started) }, Handler: D.HandlerFunc(func(w D.ResponseWriter, query *D.Msg) {
				answer, err := h(icontext.NewDNSContext(context.Background()), query)
				if err != nil {
					answer = new(D.Msg).SetRcode(query, D.RcodeServerFailure)
				}
				_ = w.WriteMsg(answer)
			})}
			defer server.Shutdown()
			finished := make(chan error, 1)
			go func() { finished <- server.ActivateAndServe() }()
			select {
			case <-started:
			case err := <-finished:
				t.Fatal(err)
			case <-time.After(time.Second):
				t.Fatal("local validating fixture did not start")
			}
			client := &D.Client{Net: "udp", Timeout: time.Second}
			answer, _, err := client.Exchange(q.Copy(), pc.LocalAddr().String())
			if err != nil {
				t.Fatal(err)
			}
			if family == "ipv4" {
				if answer.Rcode != D.RcodeRefused || answer.AuthenticatedData || len(answer.Answer) != 0 || len(answer.Ns) != 0 {
					t.Fatalf("validator received a forged negative or forbidden address: %s", answer)
				}
				opt := answer.IsEdns0()
				if opt == nil || len(opt.Option) != 1 {
					t.Fatalf("wire refusal lost its filter reason: %s", answer)
				}
				if ede, ok := opt.Option[0].(*D.EDNS0_EDE); !ok || ede.InfoCode != D.ExtendedErrorCodeFiltered {
					t.Fatalf("unexpected refusal reason: %v", opt.Option)
				}
				return
			}
			if answer.Rcode != D.RcodeSuccess || len(answer.Answer) != 2 {
				t.Fatalf("permitted signed RRset was changed: %s", answer)
			}
			wireSignature, ok := answer.Answer[1].(*D.RRSIG)
			if !ok || !wireSignature.ValidityPeriod(time.Now()) {
				t.Fatal("wire signature is missing or outside its validity period")
			}
			if err := wireSignature.Verify(key, answer.Answer[:1]); err != nil {
				t.Fatal("client verification against the local trust key failed:", err)
			}
		})
	}
}
