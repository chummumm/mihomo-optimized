package ipquality

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/metacubex/sing/common/bufio"
)

func TestStoreRetransmitPenaltyOutweighsLowerBaseRTT(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	scope := Scope{Interface: "eth0", RoutingMark: 42}
	lossy := netip.MustParseAddr("192.0.2.1")
	clean := netip.MustParseAddr("192.0.2.2")

	store.ObserveTCPInfo(scope, "cdn.example", lossy, TCPInfoSample{
		RTT: 20 * time.Millisecond, MinRTT: 18 * time.Millisecond,
		SegsOut: 100, TotalRetrans: 10, BytesTransferred: 128 * 1024, HasKernelBytes: true, DeliveryRate: 512 * 1024,
	})
	store.ObserveTCPInfo(scope, "cdn.example", clean, TCPInfoSample{
		RTT: 80 * time.Millisecond, MinRTT: 75 * time.Millisecond,
		SegsOut: 100, TotalRetrans: 0, BytesTransferred: 128 * 1024, HasKernelBytes: true, DeliveryRate: 4 * 1024 * 1024,
	})

	lossyA := store.Assess(scope, "cdn.example", lossy)
	cleanA := store.Assess(scope, "cdn.example", clean)
	if !lossyA.Degraded || !cleanA.Healthy {
		t.Fatalf("unexpected health classification: lossy=%+v clean=%+v", lossyA, cleanA)
	}
	if cleanA.EffectiveRTT >= lossyA.EffectiveRTT {
		t.Fatalf("clean 80ms IP should beat 20ms 10%%-loss IP: clean=%v lossy=%v", cleanA.EffectiveRTT, lossyA.EffectiveRTT)
	}
	ordered := store.SortIPs(scope, "cdn.example", []netip.Addr{lossy, clean})
	want := []netip.Addr{clean, lossy}
	if !reflect.DeepEqual(ordered, want) {
		t.Fatalf("SortIPs did not demote lossy IP: got %v want %v", ordered, want)
	}
}

func TestStoreRepeatedSNIResetNeverDegradesSiblingHost(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	scope := Scope{}
	sharedIP := netip.MustParseAddr("192.0.2.10")
	backup := netip.MustParseAddr("192.0.2.11")

	store.ObserveFirstByte(scope, "healthy.example", sharedIP, 20*time.Millisecond)

	// 10 consecutive SNI resets on blocked.example sharing the same CDN IP.
	for i := 0; i < 10; i++ {
		store.ObserveDialSuccess(scope, "blocked.example", sharedIP, 5*time.Millisecond)
		store.ObserveEarlyFailure(scope, "blocked.example", sharedIP, syscall.ECONNRESET)
	}
	// Dial success alone must not clear blocked.example's circuit breaker.
	store.ObserveDialSuccess(scope, "blocked.example", sharedIP, 4*time.Millisecond)
	blocked := store.Assess(scope, "blocked.example", sharedIP)
	if !blocked.CircuitOpen || !blocked.Degraded {
		t.Fatalf("dial success cleared early-failure circuit breaker: %+v", blocked)
	}

	// Sibling domain on the same CDN IP must stay completely healthy and unaffected.
	healthy := store.Assess(scope, "healthy.example", sharedIP)
	if healthy.CircuitOpen || healthy.Degraded || !healthy.Healthy || healthy.EffectiveRTT > 25*time.Millisecond {
		t.Fatalf("repeated SNI reset degraded unrelated sibling host on shared IP: %+v", healthy)
	}
	orderedHealthy := store.SortIPs(scope, "healthy.example", []netip.Addr{backup, sharedIP})
	if !reflect.DeepEqual(orderedHealthy, []netip.Addr{sharedIP, backup}) {
		t.Fatalf("healthy sibling host was demoted behind unmeasured IP: %v", orderedHealthy)
	}
	orderedBlocked := store.SortIPs(scope, "blocked.example", []netip.Addr{sharedIP, backup})
	if !reflect.DeepEqual(orderedBlocked, []netip.Addr{backup, sharedIP}) {
		t.Fatalf("blocked host did not demote circuit-open IP: %v", orderedBlocked)
	}

	// After cooldown expires, verified TLS probe recovers blocked.example.
	now = now.Add(maxCooldown + time.Second)
	store.ObserveActiveProbe(scope, "blocked.example", sharedIP, ProbeTierTLS, 25*time.Millisecond, nil)
	recovered := store.Assess(scope, "blocked.example", sharedIP)
	if recovered.CircuitOpen || recovered.ConsecutiveFailures != 0 {
		t.Fatalf("verified TLS probe after cooldown did not recover IP: %+v", recovered)
	}
}

func TestStoreActiveProbeRefusalsDoNotDegradeNon443Service(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	scope := Scope{}
	ip := netip.MustParseAddr("192.0.2.15")

	// Healthy real traffic on custom port 8443.
	store.ObserveFirstByte(scope, "custom.example", ip, 25*time.Millisecond)
	// Active probes on 443/80 all receive ECONNREFUSED.
	store.ObserveActiveProbe(scope, "custom.example", ip, ProbeTierTLS, 0, syscall.ECONNREFUSED)
	store.ObserveActiveProbe(scope, "custom.example", ip, ProbeTierHTTP, 0, syscall.ECONNREFUSED)
	store.ObserveActiveProbe(scope, "custom.example", ip, ProbeTierHTTP, 0, syscall.ECONNREFUSED)

	a := store.Assess(scope, "custom.example", ip)
	if !a.Healthy || a.Degraded || a.EffectiveRTT != 25*time.Millisecond {
		t.Fatalf("active probe ECONNREFUSED degraded healthy non-443 service: %+v", a)
	}
	pa := store.AssessPassive(scope, "custom.example", ip)
	if !pa.Healthy || pa.Degraded {
		t.Fatalf("passive assessment degraded by probe refusals: %+v", pa)
	}
}

func TestStoreActiveTLSProbeDoesNotLeakAcrossHostsOrIntoPassive(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	scope := Scope{}
	ip := netip.MustParseAddr("192.0.2.16")

	store.ObserveActiveProbe(scope, "a.example", ip, ProbeTierTLS, 12*time.Millisecond, nil)
	if a := store.Assess(scope, "b.example", ip); a.HasData || a.ProbeTier != ProbeTierNone {
		t.Fatalf("host A active TLS probe leaked into host B: %+v", a)
	}
	if pa := store.AssessPassive(scope, "a.example", ip); pa.HasData || pa.HasPassive {
		t.Fatalf("active TLS probe leaked into AssessPassive: %+v", pa)
	}
}

func TestStoreStalePassiveCongestionExpiresDespiteOngoingActiveProbes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	scope := Scope{}
	ip := netip.MustParseAddr("192.0.2.17")

	// Simulate severe historic congestion + throttling with high sample count.
	for i := 0; i < 10; i++ {
		store.ObserveTCPInfo(scope, "recover.example", ip, TCPInfoSample{
			RTT: 400 * time.Millisecond, MinRTT: 40 * time.Millisecond,
			SegsOut: 100, TotalRetrans: 15, BytesTransferred: 128 * 1024, HasKernelBytes: true, DeliveryRate: 32 * 1024,
		})
	}
	before := store.CombineScore(scope, "recover.example", ip, 20*time.Millisecond, ProbeTierTLS)
	if !before.Degraded || before.EffectiveRTT < 300*time.Millisecond {
		t.Fatalf("expected severe congestion score initially: %+v", before)
	}

	// Ongoing active TLS probes run every minute for 11 minutes while no real
	// business traffic uses this IP. Active probes must NOT extend passive TTL.
	for min := 1; min <= 11; min++ {
		now = now.Add(time.Minute)
		store.ObserveActiveProbe(scope, "recover.example", ip, ProbeTierTLS, 20*time.Millisecond, nil)
	}
	after := store.CombineScore(scope, "recover.example", ip, 20*time.Millisecond, ProbeTierTLS)
	if after.HasPassive || after.Degraded || !after.Healthy || after.EffectiveRTT > 30*time.Millisecond {
		t.Fatalf("stale passive congestion starved recovered IP despite fresh TLS probes: %+v", after)
	}
}

func TestStoreUDPAndTCPIsolation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	scope := Scope{}
	ip := netip.MustParseAddr("192.0.2.18")

	// UDP blackhole must NOT open TCP circuit breaker.
	store.ObserveFirstByte(scope, "dual.example", ip, 20*time.Millisecond)
	store.ObserveUDPBlackhole(scope, "dual.example", ip)
	if tcpA := store.AssessForProtocol(scope, "dual.example", ip, ProtocolTCP); tcpA.CircuitOpen || tcpA.Degraded {
		t.Fatalf("UDP blackhole corrupted TCP state: %+v", tcpA)
	}
	if udpA := store.AssessForProtocol(scope, "dual.example", ip, ProtocolUDP); !udpA.CircuitOpen {
		t.Fatalf("UDP blackhole did not record UDP circuit breaker: %+v", udpA)
	}

	// UDP reply must NOT clear a TCP circuit breaker.
	store.ObserveEarlyFailure(scope, "dual.example", ip, syscall.ECONNRESET)
	store.ObserveUDPReply(scope, "dual.example", ip, 15*time.Millisecond)
	if tcpA := store.AssessForProtocol(scope, "dual.example", ip, ProtocolTCP); !tcpA.CircuitOpen {
		t.Fatalf("UDP reply cleared TCP circuit breaker: %+v", tcpA)
	}
}

func TestStoreCanceledDialDoesNotPenalize(t *testing.T) {
	store := NewStore()
	ip := netip.MustParseAddr("192.0.2.20")
	store.ObserveDialFailure(Scope{}, "example.com", ip, context.Canceled)
	if a := store.Assess(Scope{}, "example.com", ip); a.HasData {
		t.Fatalf("canceled dial polluted quality store: %+v", a)
	}
}

func TestStoreScopeIsolationAndLRU(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	ip := netip.MustParseAddr("192.0.2.30")
	store.ObserveDialFailure(Scope{Interface: "eth0"}, "example.com", ip, errors.New("timeout"))
	if a := store.Assess(Scope{Interface: "eth1"}, "example.com", ip); a.HasData {
		t.Fatalf("different outbound interface inherited failure state: %+v", a)
	}
	now = now.Add(entryTTL + time.Second)
	if a := store.Assess(Scope{Interface: "eth0"}, "example.com", ip); a.HasData {
		t.Fatalf("expired entry remained active: %+v", a)
	}
}

func TestComputeTCPInfoDeltaSeparateBaselinesAndWrap(t *testing.T) {
	var base tcpInfoBaseline
	// First sample with kernel bytes.
	d1, ok := computeTCPInfoDelta(&base, TCPInfoSample{
		RTT: 20 * time.Millisecond, SegsOut: math.MaxUint32 - 5, TotalRetrans: math.MaxUint32 - 1,
		BytesTransferred: 10000, HasKernelBytes: true,
	}, 12000)
	if !ok || d1.BytesTransferred != 10000 {
		t.Fatalf("first delta unexpected: %+v ok=%v", d1, ok)
	}
	// Second sample: idle (zero new segs & zero new kernel bytes) must be skipped.
	if _, ok := computeTCPInfoDelta(&base, TCPInfoSample{
		RTT: 20 * time.Millisecond, SegsOut: math.MaxUint32 - 5, TotalRetrans: math.MaxUint32 - 1,
		BytesTransferred: 10000, HasKernelBytes: true,
	}, 12000); ok {
		t.Fatal("idle repeated sample was not suppressed")
	}
	// Third sample: uint32 wraparound on SegsOut and TotalRetrans.
	d3, ok := computeTCPInfoDelta(&base, TCPInfoSample{
		RTT: 25 * time.Millisecond, SegsOut: 10, TotalRetrans: 1,
		BytesTransferred: 25000, HasKernelBytes: true,
	}, 26000)
	if !ok || d3.SegsOut != 16 || d3.TotalRetrans != 3 || d3.BytesTransferred != 15000 {
		t.Fatalf("uint32 wraparound or kernel byte delta wrong: %+v ok=%v", d3, ok)
	}
}

func TestWrapTCPConnBufioCopyCapturesFirstByteBeforeClose(t *testing.T) {
	// Reproduces P1-01: two real *net.TCPConn endpoints relayed via sing/bufio.Copy.
	// Must capture TTFB BEFORE Close() without being bypassed by splice/RawConn.
	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		conn, err := echoLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		if err == nil && n > 0 {
			time.Sleep(15 * time.Millisecond)
			_, _ = conn.Write(buf[:n])
		}
		// Keep open until client closes so we can assert HasPassive BEFORE Close().
		_, _ = io.ReadAll(conn)
	}()

	clientLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer clientLn.Close()

	clientDone := make(chan string, 1)
	go func() {
		c, err := net.Dial("tcp4", clientLn.Addr().String())
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("hello"))
		buf := make([]byte, 5)
		if _, err := io.ReadFull(c, buf); err == nil {
			clientDone <- string(buf)
		}
	}()

	left, err := clientLn.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer left.Close()

	rawRight, err := net.Dial("tcp4", echoLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	ip := netip.MustParseAddr("127.0.0.1")
	right := WrapTCPConn(rawRight, store, Scope{}, "splice.example", ip, time.Now())
	if _, ok := right.(syscall.Conn); !ok {
		t.Fatal("WrapTCPConn lost syscall.Conn on *net.TCPConn")
	}

	// Relay bidirectionally via sing/bufio.Copy (same as common/net.Relay).
	sent := make(chan struct{})
	received := make(chan struct{})
	go func() { defer close(sent); _, _ = bufio.Copy(right, left) }()
	go func() { defer close(received); _, _ = bufio.Copy(left, right) }()

	select {
	case got := <-clientDone:
		if got != "hello" {
			t.Fatalf("unexpected echoed payload: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not deliver echoed payload")
	}

	// CRITICAL assertion: BEFORE right.Close() runs, TTFB must already be recorded!
	beforeClose := store.Assess(Scope{}, "splice.example", ip)
	if !beforeClose.HasPassive || !beforeClose.Healthy || beforeClose.EffectiveRTT < 10*time.Millisecond {
		t.Fatalf("bufio.Copy bypassed first-byte TTFB telemetry before Close(): %+v", beforeClose)
	}
	_ = right.Close()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("relay writer did not exit")
	}
	// The peer can finish reading before Copy has run its post-write
	// counter. Join both directions before asserting the combined total.
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("relay reader did not exit")
	}
	if total := right.(*syscallTCPQualityCounterConn).inner.totalBytes.Load(); total != 10 {
		t.Fatalf("copied %d bytes, want 5 in each direction", total)
	}
}

func TestWrapTCPConnHalfCloseAndWriteReset(t *testing.T) {
	t.Run("closewrite-half-close-not-penalized", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.ReadAll(c)
		}()
		raw, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		store := NewStore()
		ip := netip.MustParseAddr("127.0.0.1")
		wrapped := WrapTCPConn(raw, store, Scope{}, "halfclose.example", ip, time.Now())
		defer wrapped.Close()

		if _, err := wrapped.Write([]byte("fire-and-forget")); err != nil {
			t.Fatal(err)
		}
		if wc, ok := wrapped.(interface{ CloseWrite() error }); !ok {
			t.Fatal("wrapped TCP conn lost CloseWrite")
		} else if err := wc.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		if _, err := wrapped.Read(make([]byte, 16)); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF after CloseWrite, got %v", err)
		}
		if a := store.Assess(Scope{}, "halfclose.example", ip); a.CircuitOpen || a.ConsecutiveFailures != 0 {
			t.Fatalf("normal CloseWrite half-close opened circuit breaker: %+v", a)
		}
	})

	t.Run("hard-write-reset-opens-circuit", func(t *testing.T) {
		store := NewStore()
		ip := netip.MustParseAddr("192.0.2.42")
		wrapped := WrapTCPConn(errWriteConn{err: syscall.ECONNRESET}, store, Scope{}, "writerst.example", ip, time.Now())
		if _, err := wrapped.Write([]byte("hello")); !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("expected ECONNRESET, got %v", err)
		}
		if a := store.Assess(Scope{}, "writerst.example", ip); !a.CircuitOpen || a.ConsecutiveFailures != 1 {
			t.Fatalf("hard Write ECONNRESET did not trip circuit breaker: %+v", a)
		}
	})

	t.Run("clean-eof-is-soft-signal-only", func(t *testing.T) {
		store := NewStore()
		ip := netip.MustParseAddr("192.0.2.43")
		client, server := net.Pipe()
		wrapped := WrapTCPConn(client, store, Scope{}, "eof.example", ip, time.Now())
		defer wrapped.Close()
		go func() {
			_, _ = server.Read(make([]byte, 16))
			_ = server.Close()
		}()
		_, _ = wrapped.Write([]byte("hello"))
		_, _ = wrapped.Read(make([]byte, 16))
		if a := store.Assess(Scope{}, "eof.example", ip); a.CircuitOpen {
			t.Fatalf("single clean io.EOF should not immediately open circuit breaker: %+v", a)
		}
	})
}

func TestWrapPacketConnOneWayBurstAndWaitReadFrom(t *testing.T) {
	t.Run("one-way-burst-not-blackhole", func(t *testing.T) {
		store := NewStore()
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		wrapped := WrapPacketConn(pc, store, func(netip.Addr) Scope { return Scope{} }, "oneway.example")
		dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
		_, _ = wrapped.WriteTo([]byte("pkt1"), dst)
		_, _ = wrapped.WriteTo([]byte("pkt2"), dst)
		_ = wrapped.Close()
		if a := store.AssessForProtocol(Scope{}, "oneway.example", netip.MustParseAddr("127.0.0.1"), ProtocolUDP); a.CircuitOpen {
			t.Fatalf("short one-way UDP burst falsely triggered UDP blackhole: %+v", a)
		}
	})

	t.Run("waitreadfrom-fast-path-records-reply", func(t *testing.T) {
		srv, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()
		go func() {
			buf := make([]byte, 64)
			n, from, err := srv.ReadFrom(buf)
			if err == nil && n > 0 {
				_, _ = srv.WriteTo(buf[:n], from)
			}
		}()

		cli, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		store := NewStore()
		wrapped := WrapPacketConn(cli, store, func(netip.Addr) Scope { return Scope{} }, "quic.example")
		defer wrapped.Close()
		if _, err := wrapped.WriteTo([]byte("initial"), srv.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		data, put, _, err := wrapped.WaitReadFrom()
		if err != nil || string(data) != "initial" {
			t.Fatalf("WaitReadFrom failed: %q %v", data, err)
		}
		if put != nil {
			put()
		}
		a := store.AssessForProtocol(Scope{}, "quic.example", netip.MustParseAddr("127.0.0.1"), ProtocolUDP)
		if !a.HasPassive || !a.Healthy {
			t.Fatalf("WaitReadFrom did not record UDP reply telemetry: %+v", a)
		}
	})
}

type errWriteConn struct {
	net.Conn
	err error
}

func (c errWriteConn) Write([]byte) (int, error) { return 0, c.err }
func (c errWriteConn) Read([]byte) (int, error)  { return 0, c.err }
func (c errWriteConn) Close() error              { return nil }

func TestTCPInfoAfterResetDoesNotRecoverHost(t *testing.T) {
	store := NewStore()
	ip := netip.MustParseAddr("192.0.2.1")
	store.ObserveEarlyFailure(Scope{}, "reset.example", ip, syscall.ECONNRESET)
	// A peer can ACK all request data before resetting without sending any reply.
	store.ObserveTCPInfo(Scope{}, "reset.example", ip, TCPInfoSample{RTT: time.Millisecond, SegsOut: 4, BytesTransferred: 2048})
	if a := store.Assess(Scope{}, "reset.example", ip); !a.CircuitOpen || a.ConsecutiveFailures != 1 {
		t.Fatalf("failure count after final sample = %d", a.ConsecutiveFailures)
	}
}

func TestStoreFailedConfirmationDoesNotRecoverAfterCooldown(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newStoreWithClock(func() time.Time { return now })
	ip := netip.MustParseAddr("192.0.2.1")
	const host = "lossy.example"
	store.ObserveActiveProbe(Scope{}, host, ip, ProbeTierTLS, 10*time.Millisecond, nil)
	store.ObserveEarlyFailure(Scope{}, host, ip, syscall.ECONNRESET)
	now = now.Add(baseCooldown + time.Millisecond)
	before := store.Assess(Scope{}, host, ip)
	store.ObserveActiveProbe(Scope{}, host, ip, ProbeTierTLS, 505*time.Millisecond, context.DeadlineExceeded)
	after := store.Assess(Scope{}, host, ip)
	if before.ConsecutiveFailures != 1 || after.ConsecutiveFailures != 1 || after.EffectiveRTT <= before.EffectiveRTT {
		t.Fatalf("failures %d -> %d, score %v -> %v", before.ConsecutiveFailures, after.ConsecutiveFailures, before.EffectiveRTT, after.EffectiveRTT)
	}
	store.ObserveActiveProbe(Scope{}, host, ip, ProbeTierTLS, 12*time.Millisecond, nil)
	if a := store.Assess(Scope{}, host, ip); a.ConsecutiveFailures != 0 {
		t.Fatal("verified handshake did not recover the host")
	}
}
