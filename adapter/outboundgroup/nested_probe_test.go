package outboundgroup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/outbound"
	"github.com/metacubex/mihomo/adapter/provider"
	"github.com/metacubex/mihomo/common/utils"
	C "github.com/metacubex/mihomo/constant"
	"github.com/stretchr/testify/require"
)

func probeServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &count
}

func TestNestedProbeFiveLevels(t *testing.T) {
	url, count := probeServer(t)
	node := adapter.NewProxy(outbound.NewDirect())
	var groups []ProxyGroup
	wrappers := []C.Proxy{node}
	for _, kind := range []string{"fallback", "url-test", "select", "fallback", "url-test"} {
		g := delayGroup(t, kind, "group-"+string(rune('a'+len(groups))), url, 0, wrappers[len(wrappers)-1])
		groups = append(groups, g)
		wrappers = append(wrappers, adapter.NewProxy(g))
	}
	// Start from the outside. All concurrent requests share the leaf.
	groups[4].Providers()[0].HealthCheck()
	var wg sync.WaitGroup
	for _, g := range groups {
		if g.Type() == C.Selector {
			continue
		}
		wg.Add(1)
		go func(g ProxyGroup) { defer wg.Done(); g.Providers()[0].HealthCheck() }(g)
	}
	wg.Wait()
	require.Equal(t, int32(1), count.Load())
	for _, p := range wrappers[:len(wrappers)-1] {
		require.Len(t, p.DelayHistoryForTestUrl(url), 1)
		require.Equal(t, node.DelayHistoryForTestUrl(url), p.DelayHistoryForTestUrl(url))
	}
}

func TestNestedProbeDifferentPoliciesAndManual(t *testing.T) {
	url, count := probeServer(t)
	node := adapter.NewProxy(outbound.NewDirect())
	aws := delayGroup(t, "fallback", "AWS", url, 300, node)
	child := adapter.NewProxy(aws)
	aws.Providers()[0].HealthCheck()
	for i, test := range []struct {
		url     string
		timeout uint
		status  string
	}{
		{url + "/other", 1500, ""}, {url, 1200, ""}, {url, 1500, "204"},
	} {
		status, err := utils.NewUnsignedRanges[uint16](test.status)
		require.NoError(t, err)
		ps := []C.Proxy{child}
		hc := provider.NewHealthCheck(ps, test.url, test.timeout, 30, true, status)
		pd, err := provider.NewCompatibleProvider("test", ps, hc)
		require.NoError(t, err)
		pd.HealthCheck()
		require.NoError(t, pd.Close())
		require.Equal(t, int32(i+2), count.Load())
		require.Len(t, node.DelayHistory(), 1)
	}
	parent := delayGroup(t, "fallback", "parent", url, 0, child)
	_, err := parent.URLTest(context.Background(), url, nil)
	require.NoError(t, err)
	require.Equal(t, int32(5), count.Load())
	require.Len(t, node.DelayHistory(), 1)
}

func TestNestedProbeSwitchInFlight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	a := adapter.NewProxy(outbound.NewDirectWithOption(outbound.DirectOption{Name: "a"}))
	b := adapter.NewProxy(outbound.NewDirectWithOption(outbound.DirectOption{Name: "b"}))
	aws := delayGroup(t, "fallback", "AWS", srv.URL, 0, a, b).(*Fallback)
	child := adapter.NewProxy(aws)
	parent := delayGroup(t, "fallback", "parent", srv.URL, 0, child)
	done := make(chan struct{})
	go func() { parent.Providers()[0].HealthCheck(); close(done) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("probe not started")
	}
	aws.ForceSet("b")
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("probe blocked")
	}
	require.Len(t, a.DelayHistory(), 1)
	require.Empty(t, child.DelayHistory(), "do not attribute the old exit to the group")
	parent.Providers()[0].HealthCheck()
	require.Len(t, b.DelayHistory(), 1)
	require.Equal(t, b.DelayHistory(), child.DelayHistory())
	aws.ForceSet("a")
	parent.Providers()[0].HealthCheck()
	require.Equal(t, int32(3), count.Load())
	require.Equal(t, a.LastProbeTime(srv.URL), child.LastProbeTime(srv.URL))
}

func TestNestedProbeSkipAndRecover(t *testing.T) {
	url, count := probeServer(t)
	node := adapter.NewProxy(outbound.NewDirect())
	aws := delayGroup(t, "fallback", "AWS", url, 300, node)
	child := adapter.NewProxy(aws)
	parent := delayGroup(t, "fallback", "parent", url, 0, child)
	for _, ms := range []uint16{350, 0} {
		node.RecordProbe(url, adapter.ProbeResult{DelayHistory: C.DelayHistory{Time: time.Now(), Delay: ms}, Alive: ms != 0, Accepted: ms != 0})
		parent.Providers()[0].HealthCheck()
		require.Zero(t, count.Load())
		require.Empty(t, child.DelayHistory())
	}
	aws.Providers()[0].HealthCheck()
	parent.Providers()[0].HealthCheck()
	require.Equal(t, int32(1), count.Load())
	require.True(t, child.AliveForTestUrl(url))
	require.Len(t, child.DelayHistory(), 1)
	require.Equal(t, node.LastProbeTime(url), child.LastProbeTime(url))
}

func TestNestedProbeLoadBalanceKeepsOwnMeasurement(t *testing.T) {
	url, count := probeServer(t)
	node := adapter.NewProxy(outbound.NewDirect())
	lb := delayGroup(t, "load-balance", "pool", url, 0, node)
	child := adapter.NewProxy(lb)
	parent := delayGroup(t, "fallback", "parent", url, 0, child)
	lb.Providers()[0].HealthCheck()
	parent.Providers()[0].HealthCheck()
	require.Equal(t, int32(2), count.Load())
	require.Len(t, child.DelayHistory(), 1)
	require.Len(t, node.DelayHistory(), 1)
}

func TestNestedProbeAWSConcurrent(t *testing.T) {
	url, count := probeServer(t)
	direct := func(name string) C.Proxy {
		return adapter.NewProxy(outbound.NewDirectWithOption(outbound.DirectOption{Name: name}))
	}
	a, b, c, dmit := direct("AWS-01"), direct("AWS-02"), direct("AWS-03"), direct("DMIT")
	aws := delayGroup(t, "fallback", "AWS", url, 300, a, b, c)
	child := adapter.NewProxy(aws)
	parent := delayGroup(t, "fallback", "Proxy", url, 0, child, dmit)
	done := make(chan struct{})
	go func() { aws.Providers()[0].HealthCheck(); close(done) }()
	parent.Providers()[0].HealthCheck()
	<-done
	require.Equal(t, int32(4), count.Load())
	for _, proxy := range []C.Proxy{a, b, c, dmit, child} {
		require.Len(t, proxy.DelayHistoryForTestUrl(url), 1)
	}
	require.Equal(t, a.DelayHistoryForTestUrl(url), child.DelayHistoryForTestUrl(url))
	require.Equal(t, "AWS", parent.Now())
}

func TestNestedProbeRejectsStalePublication(t *testing.T) {
	node := adapter.NewProxy(outbound.NewDirect())
	now := time.Now()
	current := adapter.ProbeResult{DelayHistory: C.DelayHistory{Time: now, Delay: 250}, Alive: true, Accepted: true}
	node.RecordProbe("url", current)
	node.RecordProbe("url", current)
	node.RecordProbe("url", adapter.ProbeResult{DelayHistory: C.DelayHistory{Time: now.Add(-time.Second)}})
	require.Equal(t, uint16(250), node.LastDelayForTestUrl("url"))
	require.Len(t, node.DelayHistory(), 1)
	require.Len(t, node.DelayHistoryForTestUrl("url"), 1)
}
