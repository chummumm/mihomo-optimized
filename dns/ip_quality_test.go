package dns

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/ca"

	"github.com/metacubex/tls"
	D "github.com/miekg/dns"
)

const qualityTestName = "service.example"

var qualityTestAuthority = sync.OnceValues(func() (*x509.Certificate, *ecdsa.PrivateKey) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "quality test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	certificate, _ := x509.ParseCertificate(der)
	return certificate, key
})

func qualityTestCertificate(t *testing.T, name string) tls.Certificate {
	t.Helper()
	authority, authorityKey := qualityTestAuthority()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, authority, &key.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// qualityTestNet gives documentation addresses real loopback servers, so the
// complete socket and TLS path runs without privileged ports.
type qualityTestNet struct {
	t       *testing.T
	servers map[netip.AddrPort]string
	mu      sync.Mutex
	dials   map[netip.AddrPort]int
}

func newQualityTestNet(t *testing.T) *qualityTestNet {
	t.Helper()
	// Other tests reset the process-wide pool, so trust the test CA every time.
	authority, _ := qualityTestAuthority()
	if err := ca.AddCertificate(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.Raw}))); err != nil {
		t.Fatal(err)
	}
	return &qualityTestNet{t: t, servers: make(map[netip.AddrPort]string), dials: make(map[netip.AddrPort]int)}
}

func (n *qualityTestNet) listen(ip string, port uint16, serve func(net.Conn, int)) {
	n.t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() { _ = listener.Close() })
	n.servers[netip.AddrPortFrom(netip.MustParseAddr(ip), port)] = listener.Addr().String()
	go func() {
		for i := 0; ; i++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(i int) { defer conn.Close(); serve(conn, i) }(i)
		}
	}()
}

// serveTLS waits before answering the ClientHello, like a distant or loaded edge.
func (n *qualityTestNet) serveTLS(ip, name string, delay func(connection int) time.Duration) {
	config := &tls.Config{Certificates: []tls.Certificate{qualityTestCertificate(n.t, name)}}
	n.listen(ip, 443, func(conn net.Conn, i int) {
		time.Sleep(delay(i))
		_ = tls.Server(conn, config).Handshake()
	})
}

func fixedDelay(d time.Duration) func(int) time.Duration {
	return func(int) time.Duration { return d }
}

func (n *qualityTestNet) probe(ctx context.Context, ip netip.Addr, mode speedCheckMode) (time.Duration, error) {
	target := netip.AddrPortFrom(ip, mode.port)
	n.mu.Lock()
	n.dials[target]++
	n.mu.Unlock()
	return measureIPQuality(ctx, mode, func(ctx context.Context) (net.Conn, error) {
		address, exists := n.servers[target]
		if !exists {
			address = "127.0.0.1:1" // a real refused connection
		} else if address == "drop" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	})
}

func (n *qualityTestNet) count(target string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.dials[netip.MustParseAddrPort(target)]
}

func (n *qualityTestNet) exchange(ctx context.Context, timeout time.Duration, ips ...string) ([]string, time.Duration) {
	n.t.Helper()
	checker := newDirectSpeedChecker(SpeedCheckConfig{timeout: timeout})
	defer checker.candidates.Close()
	defer checker.pool.Close()
	checker.probe = n.probe
	query := new(D.Msg).SetQuestion(qualityTestName+".", D.TypeA)
	started := time.Now()
	answer, _, err := checker.Exchange(ctx, []dnsClient{speedCheckTestClient{message: selectionTestAnswer(query, "", ips...)}}, query)
	if err != nil {
		n.t.Fatal(err)
	}
	elapsed := time.Since(started)
	var result []string
	for _, ip := range msgToIP(answer) {
		result = append(result, ip.String())
	}
	return result, elapsed
}

const (
	qualityBad  = "192.0.2.1"
	qualityGood = "192.0.2.2"
)

// Every rival below wins a contest of TCP connects, SYN replies or pings.
func TestSpeedCheckSelectsAddressThatServesTheName(t *testing.T) {
	for _, test := range []struct {
		name  string
		rival func(*qualityTestNet)
	}{
		{"refused connection", func(*qualityTestNet) {}},
		{"accepts TCP but never answers the ClientHello", func(n *qualityTestNet) {
			n.listen(qualityBad, 443, func(conn net.Conn, _ int) { _, _ = io.Copy(io.Discard, conn) })
		}},
		{"resets after the ClientHello", func(n *qualityTestNet) {
			n.listen(qualityBad, 443, func(conn net.Conn, _ int) {
				_, _ = conn.Read(make([]byte, 64))
				_ = conn.(*net.TCPConn).SetLinger(0)
			})
		}},
		{"serves a certificate for another name", func(n *qualityTestNet) {
			n.serveTLS(qualityBad, "other.example", fixedDelay(0))
		}},
		{"answers only plain HTTP", func(n *qualityTestNet) {
			n.listen(qualityBad, 80, func(conn net.Conn, _ int) {
				_, _ = conn.Read(make([]byte, 64))
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
			})
		}},
		{"slower TLS behind an equally fast TCP connect", func(n *qualityTestNet) {
			n.serveTLS(qualityBad, qualityTestName, fixedDelay(150*time.Millisecond))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			network := newQualityTestNet(t)
			network.serveTLS(qualityGood, qualityTestName, fixedDelay(40*time.Millisecond))
			test.rival(network)
			got, elapsed := network.exchange(context.Background(), time.Second, qualityBad, qualityGood)
			if len(got) != 1 || got[0] != qualityGood {
				t.Fatalf("selected %v, want only %s", got, qualityGood)
			}
			if elapsed > 700*time.Millisecond {
				t.Fatalf("a decided selection kept the client waiting: %v", elapsed)
			}
		})
	}
}

func TestSpeedCheckWaitsOnlyWhileARivalCanStillWin(t *testing.T) {
	// The leader needs 30 ms. A rival which started together cannot win once
	// 30 ms have passed, so its 600 ms must never reach the client.
	network := newQualityTestNet(t)
	network.serveTLS(qualityGood, qualityTestName, fixedDelay(30*time.Millisecond))
	network.serveTLS(qualityBad, qualityTestName, fixedDelay(600*time.Millisecond))
	got, elapsed := network.exchange(context.Background(), time.Second, qualityBad, qualityGood)
	if len(got) != 1 || got[0] != qualityGood || elapsed > 200*time.Millisecond {
		t.Fatalf("answer=%v elapsed=%v", got, elapsed)
	}

	// A candidate learned later still gets the time it needs to win.
	checker := speedCheckTestChecker(t, time.Second, 4)
	checker.compareAll = false
	checker.probe = func(ctx context.Context, ip netip.Addr, _ speedCheckMode) (time.Duration, error) {
		cost := 120 * time.Millisecond
		if ip.String() == qualityGood {
			cost = 60 * time.Millisecond
		}
		select {
		case <-time.After(cost):
			return cost, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	query := new(D.Msg).SetQuestion(qualityTestName+".", D.TypeA)
	answer, _, err := checker.Exchange(context.Background(), []dnsClient{
		speedCheckTestClient{message: selectionTestAnswer(query, "", qualityBad)},
		speedCheckTestClient{message: selectionTestAnswer(query, "", qualityGood), delay: 90 * time.Millisecond},
	}, query)
	if err != nil || msgToIP(answer)[0].String() != qualityGood {
		t.Fatalf("late but better address lost to the first finisher: %v %v", answer, err)
	}
}

func TestSpeedCheckRepeatedHandshakesExposeLossyLeader(t *testing.T) {
	network := newQualityTestNet(t)
	// The lossy edge wins the first handshake, then stalls on every other one.
	network.serveTLS(qualityBad, qualityTestName, func(connection int) time.Duration {
		if connection%2 == 1 {
			return 3 * time.Second
		}
		return 10 * time.Millisecond
	})
	network.serveTLS(qualityGood, qualityTestName, fixedDelay(35*time.Millisecond))
	early := make(chan *D.Msg, 1)
	ctx := withDNSEarlyResponse(context.Background(), func(answer *D.Msg) bool { early <- answer; return true })
	got, _ := network.exchange(ctx, 2*time.Second, qualityBad, qualityGood)
	if first := msgToIP(<-early); len(first) != 1 || first[0].String() != qualityBad {
		t.Fatalf("fixture did not give the lossy edge the first round: %v", first)
	}
	if len(got) != 1 || got[0] != qualityGood {
		t.Fatalf("cached selection kept the lossy leader: %v", got)
	}
	if network.count(qualityGood+":443") != confirmSamples || network.count(qualityBad+":443") != confirmSamples {
		t.Fatalf("unexpected repeat count: %v", network.dials)
	}
}

func TestSpeedCheckPlainHTTPAndSilentPort(t *testing.T) {
	serveHTTP := func(network *qualityTestNet, ip string, delay time.Duration) {
		network.listen(ip, 80, func(conn net.Conn, _ int) {
			_, _ = conn.Read(make([]byte, 64))
			time.Sleep(delay)
			_, _ = io.WriteString(conn, "HTTP/1.1 301 Moved\r\n\r\n")
		})
	}
	for _, test := range []struct {
		name    string
		silent  bool
		maximum time.Duration
	}{{"443 refused", false, 250 * time.Millisecond}, {"443 dropped", true, 600 * time.Millisecond}} {
		t.Run(test.name, func(t *testing.T) {
			network := newQualityTestNet(t)
			serveHTTP(network, qualityBad, 100*time.Millisecond)
			serveHTTP(network, qualityGood, 10*time.Millisecond)
			if test.silent {
				network.servers[netip.MustParseAddrPort(qualityBad+":443")] = "drop"
				network.servers[netip.MustParseAddrPort(qualityGood+":443")] = "drop"
			}
			got, elapsed := network.exchange(context.Background(), time.Second, qualityBad, qualityGood)
			if len(got) != 1 || got[0] != qualityGood || elapsed > test.maximum {
				t.Fatalf("answer=%v elapsed=%v", got, elapsed)
			}
		})
	}
}

func TestSpeedCheckUnverifiableServicesPreserveOriginalOrder(t *testing.T) {
	// A wrong router clock or a private CA makes every chain unverifiable.
	network := newQualityTestNet(t)
	network.serveTLS(qualityBad, "private.example", fixedDelay(120*time.Millisecond))
	network.serveTLS(qualityGood, "private.example", fixedDelay(10*time.Millisecond))
	got, _ := network.exchange(context.Background(), time.Second, qualityBad, qualityGood)
	if len(got) != 2 || got[0] != qualityBad || got[1] != qualityGood {
		t.Fatalf("answer=%v", got)
	}
}

func TestSpeedCheckKeepsUpstreamAnswerWhenNothingServes(t *testing.T) {
	network := newQualityTestNet(t)
	got, _ := network.exchange(context.Background(), time.Second, qualityBad, qualityGood)
	if len(got) != 2 || got[0] != qualityBad || got[1] != qualityGood {
		t.Fatalf("unmeasured service lost its valid DNS answer: %v", got)
	}
}

func TestSpeedCheckSingleAddressIsNotProbed(t *testing.T) {
	checker := speedCheckTestChecker(t, time.Second, 4)
	checker.compareAll = false
	var probes atomic.Int32
	checker.probe = func(context.Context, netip.Addr, speedCheckMode) (time.Duration, error) {
		probes.Add(1)
		return 0, errors.New("unexpected probe")
	}
	query := new(D.Msg).SetQuestion(qualityTestName+".", D.TypeA)
	want := selectionTestAnswer(query, "", qualityGood, qualityGood)
	answer, _, err := checker.Exchange(context.Background(), []dnsClient{speedCheckTestClient{message: want}}, query)
	if err != nil || msgToIP(answer)[0].String() != qualityGood || probes.Load() != 0 {
		t.Fatalf("answer=%v probes=%d error=%v", answer, probes.Load(), err)
	}
}

func TestSpeedCheckHostNeverCarriesUnsafeLabels(t *testing.T) {
	for name, want := range map[string]string{"WWW.Example.": "www.example", "_dns.example.": "", "127.0.0.1.": "", "a..b.": "", `a\013\010b.example.`: "", `a\ b.example.`: "", ".": ""} {
		if got, ok := probeHost(name); got != want || ok != (want != "") {
			t.Fatalf("probeHost(%q)=%q,%v", name, got, ok)
		}
	}
	_, err := measureIPQuality(context.Background(), speedCheckMode{port: 80, serverName: `a\013\010b.`}, func(context.Context) (net.Conn, error) {
		t.Fatal("dialed for an unsafe name")
		return nil, nil
	})
	if !errors.Is(err, errDNSProbeNotStarted) {
		t.Fatal(err)
	}
}
