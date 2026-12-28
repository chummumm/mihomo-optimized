package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/outbound"
	"github.com/metacubex/mihomo/common/utils"
	C "github.com/metacubex/mihomo/constant"
	"github.com/stretchr/testify/require"
)

func probeHealth(t *testing.T, p C.Proxy, url string, timeout uint, status string) *HealthCheck {
	t.Helper()
	expected, err := utils.NewUnsignedRanges[uint16](status)
	require.NoError(t, err)
	hc := NewHealthCheck([]C.Proxy{p}, url, timeout, 30, true, expected)
	t.Cleanup(hc.close)
	return hc
}

func TestHealthCheckSharedHistoryAndManualBypass(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	p := adapter.NewProxy(outbound.NewDirect())
	a := probeHealth(t, p, srv.URL, 1500, "204")
	b := probeHealth(t, p, srv.URL, 1500, "204")
	a.check()
	b.check()
	require.Equal(t, int32(1), requests.Load())
	require.Len(t, p.DelayHistoryForTestUrl(srv.URL), 1)
	require.True(t, p.AliveForTestUrl(srv.URL))

	// Both provider and individual dashboard tests must get a fresh sample.
	bp := &baseProvider{healthCheck: b}
	bp.HealthCheckNow()
	_, err := p.URLTest(context.Background(), srv.URL, nil)
	require.NoError(t, err)
	require.Equal(t, int32(3), requests.Load())
	require.Len(t, p.DelayHistoryForTestUrl(srv.URL), 3)
}

func TestHealthCheckProbeIdentity(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	p := adapter.NewProxy(outbound.NewDirect())
	a := probeHealth(t, p, srv.URL, 1500, "204")
	a.check()
	probeHealth(t, p, srv.URL, 1500, "204").check()
	require.Equal(t, int32(1), requests.Load())
	probeHealth(t, p, srv.URL, 1000, "204").check()
	probeHealth(t, p, srv.URL+"/other", 1500, "204").check()
	probeHealth(t, p, srv.URL, 1500, "200").check()
	require.Equal(t, int32(4), requests.Load())
	require.False(t, p.AliveForTestUrl(srv.URL))
	// The intervening status policy marked this URL down. The earlier
	// success must not prevent a check against the original policy.
	a.check()
	require.True(t, p.AliveForTestUrl(srv.URL))
	require.Equal(t, int32(5), requests.Load())

	replacement := adapter.NewProxy(outbound.NewDirect())
	a.setProxies([]C.Proxy{replacement})
	a.check()
	require.Equal(t, int32(6), requests.Load())
	require.Len(t, replacement.DelayHistoryForTestUrl(srv.URL), 1)
}

func TestProbeWindows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		window time.Duration
	}{
		{"success", 204, 2 * time.Second},
		{"unexpected status", 503, 500 * time.Millisecond},
		{"transport failure", 0, 500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.code == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(tc.code)
			}))
			defer srv.Close()
			p := adapter.NewProxy(outbound.NewDirect())
			hc := probeHealth(t, p, srv.URL, 1500, "204")
			key := probeKey{p, srv.URL, hc.timeout, "204", adapter.UnifiedDelay.Load()}
			before := time.Now()
			hc.check()
			after := time.Now()
			healthProbes.mu.Lock()
			call := healthProbes.calls[key]
			var expiry time.Time
			if call != nil {
				expiry = call.expires
			}
			healthProbes.mu.Unlock()
			require.True(t, !expiry.Before(before.Add(tc.window)) && !expiry.After(after.Add(tc.window)))
			hc.check()
			require.Len(t, p.DelayHistoryForTestUrl(srv.URL), 1)
			// Cross the deadline without real-time sleeps. A delayed cleanup timer
			// must never extend the reuse window or evict a newer result.
			healthProbes.mu.Lock()
			call.expires = time.Now().Add(-time.Millisecond)
			healthProbes.mu.Unlock()
			hc.check()
			require.Len(t, p.DelayHistoryForTestUrl(srv.URL), 2)
		})
	}
}

type blockingProbe struct {
	C.Proxy
	started  chan struct{}
	release  chan struct{}
	canceled chan struct{}
	calls    atomic.Int32
}

func (p *blockingProbe) URLTest(ctx context.Context, _ string, _ utils.IntRanges[uint16]) (uint16, error) {
	if p.calls.Add(1) == 1 {
		close(p.started)
	}
	select {
	case <-ctx.Done():
		close(p.canceled)
		return 0, ctx.Err()
	case <-p.release:
		return 1, nil
	}
}

func newBlockingProbe() *blockingProbe {
	return &blockingProbe{Proxy: adapter.NewProxy(outbound.NewDirect()), started: make(chan struct{}), release: make(chan struct{}), canceled: make(chan struct{})}
}

func runProbe(hc *HealthCheck) <-chan struct{} {
	done := make(chan struct{})
	go func() { hc.check(); close(done) }()
	return done
}

func awaitProbe(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("probe blocked")
	}
}

func TestProbeJoinAndOwnerCancellation(t *testing.T) {
	p := newBlockingProbe()
	a := probeHealth(t, p, "http://probe.test", 5000, "")
	b := probeHealth(t, p, a.url, 5000, "")
	first := runProbe(a)
	awaitProbe(t, p.started)
	second := runProbe(b)
	key := probeKey{p, a.url, a.timeout, "*", adapter.UnifiedDelay.Load()}
	require.Eventually(t, func() bool {
		healthProbes.mu.Lock()
		defer healthProbes.mu.Unlock()
		call := healthProbes.calls[key]
		return call != nil && call.waiters == 2
	}, time.Second, time.Millisecond)
	a.close()
	awaitProbe(t, first)
	select {
	case <-p.canceled:
		t.Fatal("one provider canceled a shared request")
	case <-second:
		t.Fatal("waiter returned before probe finished")
	default:
	}
	close(p.release)
	awaitProbe(t, second)
	require.Equal(t, int32(1), p.calls.Load())
}

func TestProbeCancelLastWaiter(t *testing.T) {
	p := newBlockingProbe()
	hc := probeHealth(t, p, "http://probe.test", 5000, "")
	done := runProbe(hc)
	awaitProbe(t, p.started)
	hc.close()
	awaitProbe(t, done)
	awaitProbe(t, p.canceled)
	close(p.release)
	probeHealth(t, p, hc.url, 5000, "").check()
	require.Equal(t, int32(2), p.calls.Load())
}

func TestProbeReplacementDuringFlight(t *testing.T) {
	p := newBlockingProbe()
	hc := probeHealth(t, p, "http://probe.test", 5000, "")
	first := runProbe(hc)
	awaitProbe(t, p.started)
	replacement := newBlockingProbe()
	close(replacement.release)
	hc.setProxies([]C.Proxy{replacement})
	awaitProbe(t, runProbe(hc))
	require.Equal(t, int32(1), replacement.calls.Load())
	close(p.release)
	awaitProbe(t, first)
}
