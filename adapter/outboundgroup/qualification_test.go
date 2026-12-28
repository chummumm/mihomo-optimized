package outboundgroup

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/outbound"
	C "github.com/metacubex/mihomo/constant"
	P "github.com/metacubex/mihomo/constant/provider"
	"github.com/stretchr/testify/require"
)

// -1 is a failed probe, 0 is an empty history.
type measuredProxy struct {
	C.Proxy
	url string
	ms  atomic.Int32
}

func measured(name, url string, ms int32) *measuredProxy {
	p := &measuredProxy{Proxy: adapter.NewProxy(outbound.NewDirectWithOption(outbound.DirectOption{Name: name})), url: url}
	p.ms.Store(ms)
	return p
}

func (p *measuredProxy) AliveForTestUrl(url string) bool { return url == p.url && p.ms.Load() >= 0 }
func (p *measuredProxy) LastDelayForTestUrl(url string) uint16 {
	if v := p.ms.Load(); url == p.url && v > 0 {
		return uint16(v)
	}
	return math.MaxUint16
}
func (p *measuredProxy) DelayHistoryForTestUrl(url string) []C.DelayHistory {
	if url != p.url || p.ms.Load() == 0 {
		return nil
	}
	return []C.DelayHistory{{Delay: p.LastDelayForTestUrl(url)}}
}

func delayGroup(t *testing.T, kind, name, url string, limit int, members ...C.Proxy) ProxyGroup {
	t.Helper()
	proxies := map[string]C.Proxy{"COMPATIBLE": adapter.NewProxy(outbound.NewCompatible())}
	var names []string
	for _, p := range members {
		proxies[p.Name()] = p
		names = append(names, p.Name())
	}
	cfg := map[string]any{"type": kind, "name": name, "url": url, "timeout": 1500, "proxies": names, "tolerance": 100}
	if limit >= 0 {
		cfg["max-delay"] = limit
	}
	g, err := ParseProxyGroup(cfg, proxies, map[string]P.ProxyProvider{}, nil, nil)
	require.NoError(t, err)
	for _, pd := range g.Providers() {
		closer := pd.(interface{ Close() error })
		t.Cleanup(func() { _ = closer.Close() })
	}
	return g
}

func TestMaxDelayConfig(t *testing.T) {
	for _, kind := range []string{"fallback", "url-test"} {
		for _, limit := range []int{-1, 65536} {
			_, err := ParseProxyGroup(map[string]any{"type": kind, "name": "aws", "max-delay": limit}, nil, nil, nil, nil)
			require.ErrorContains(t, err, "max-delay")
		}
		for _, limit := range []int{-1, 0, 300, 65535} {
			g := delayGroup(t, kind, "aws", "inner", limit, measured("a", "inner", 350))
			data, err := g.MarshalJSON()
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(data, &fields))
			if limit > 0 {
				require.Equal(t, float64(limit), fields["maxDelay"])
			} else {
				require.NotContains(t, fields, "maxDelay")
			}
			_, _, timeout := ProbeOptions(g)
			require.Equal(t, 1500*time.Millisecond, timeout)
		}
	}
}

func TestMaxDelayFallback(t *testing.T) {
	a, b, c := measured("a", "inner", 300), measured("b", "inner", 200), measured("c", "inner", 100)
	g := delayGroup(t, "fallback", "aws", "inner", 300, a, b, c).(*Fallback)
	require.Equal(t, "a", g.Now())
	a.ms.Store(301)
	require.Equal(t, "b", g.Now())
	g.ForceSet("c")
	require.Equal(t, "c", g.Now())
	c.ms.Store(350)
	require.Equal(t, "b", g.Now())
	require.Empty(t, g.selected.Load())
	b.ms.Store(-1)
	require.Equal(t, "a", g.Now())
	require.False(t, g.HasQualifiedProxy(&C.Qualification{}))
	b.ms.Store(0)
	require.Equal(t, "b", g.Now())
	b.ms.Store(65535)
	require.False(t, g.HasQualifiedProxy(&C.Qualification{}))
	other := delayGroup(t, "fallback", "video", "inner", 500, a, b, c)
	require.Equal(t, "a", other.Now())
	require.True(t, other.HasQualifiedProxy(&C.Qualification{}))
	require.Equal(t, uint16(301), a.LastDelayForTestUrl("inner"))
}

func TestMaxDelayURLTest(t *testing.T) {
	a, b, c := measured("a", "inner", 450), measured("b", "inner", 250), measured("c", "inner", 290)
	g := delayGroup(t, "url-test", "aws", "inner", 300, a, b, c).(*URLTest)
	require.Equal(t, "b", g.Now())
	c.ms.Store(200)
	require.Equal(t, "b", g.Now(), "tolerance keeps a qualified node")
	b.ms.Store(301)
	require.Equal(t, "c", g.Now())
	g.ForceSet("a")
	require.Equal(t, "c", g.Now())
	a.ms.Store(300)
	require.Equal(t, "a", g.Now())
	a.ms.Store(450)
	c.ms.Store(-1)
	require.Equal(t, "a", g.Now())
	require.False(t, g.HasQualifiedProxy(&C.Qualification{}))
	c.ms.Store(0)
	require.Equal(t, "c", g.Now())
}

func TestMaxDelayNestedRecovery(t *testing.T) {
	for _, inner := range []string{"fallback", "url-test"} {
		for _, outer := range []string{"fallback", "url-test"} {
			t.Run(outer+"/"+inner, func(t *testing.T) {
				a, b := measured("a", "inner", 350), measured("b", "inner", 300)
				aws := delayGroup(t, inner, "AWS", "inner", 300, a, b)
				child := &measuredProxy{Proxy: adapter.NewProxy(aws), url: "outer"}
				child.ms.Store(120)
				dmit := measured("DMIT", "outer", 360)
				parent := delayGroup(t, outer, "Proxy", "outer", -1, child, dmit)
				require.Equal(t, "AWS", parent.Now())
				b.ms.Store(800)
				require.Equal(t, "a", aws.Now())
				require.Equal(t, "DMIT", parent.Now())
				a.ms.Store(-1)
				b.ms.Store(-1)
				require.Equal(t, "DMIT", parent.Now())
				b.ms.Store(280)
				require.Equal(t, "AWS", parent.Now())
				child.ms.Store(-1)
				require.Equal(t, "DMIT", parent.Now())
				child.ms.Store(420)
				strict := delayGroup(t, "fallback", "strict", "outer", 400, child, dmit)
				require.Equal(t, "DMIT", strict.Now())
				require.Equal(t, "AWS", delayGroup(t, "fallback", "normal", "outer", 0, child, dmit).Now())
			})
		}
	}
}

func TestMaxDelayIntermediateGroups(t *testing.T) {
	slow := measured("slow", "inner", 800)
	aws := adapter.NewProxy(delayGroup(t, "fallback", "AWS", "inner", 300, slow))
	alt := measured("alt", "middle", 500)
	sel := delayGroup(t, "select", "region", "middle", 0, aws, alt).(*Selector)
	parent := delayGroup(t, "fallback", "proxy", "outer", 0, adapter.NewProxy(sel), measured("DMIT", "outer", 360))
	require.Equal(t, "DMIT", parent.Now())
	sel.ForceSet("alt")
	require.Equal(t, "region", parent.Now())
	lb := delayGroup(t, "load-balance", "pool", "middle", 0, aws, alt).(*LoadBalance)
	require.Equal(t, "alt", lb.Unwrap(nil, true).Name())
	alt.ms.Store(-1)
	require.False(t, lb.HasQualifiedProxy(&C.Qualification{}))
	legacy := delayGroup(t, "fallback", "legacy", "inner", 0, measured("failed", "inner", -1))
	require.Equal(t, "legacy", delayGroup(t, "fallback", "old", "outer", 0, adapter.NewProxy(legacy), measured("DMIT", "outer", 360)).Now())
}

func TestMaxDelayCycle(t *testing.T) {
	a := delayGroup(t, "fallback", "a", "inner", 300, measured("leaf", "inner", 200)).(*Fallback)
	b := delayGroup(t, "url-test", "b", "inner", 300, adapter.NewProxy(a))
	// Inject an otherwise invalid cycle into a private, preloaded snapshot.
	a.GetProxies(false)
	a.providerProxies = []C.Proxy{adapter.NewProxy(b)}
	q := &C.Qualification{}
	require.False(t, q.HasExit(adapter.NewProxy(a)))
	a.providerProxies = append(a.providerProxies, measured("exit", "inner", 200))
	require.Equal(t, "exit", a.Now())
	require.True(t, q.HasExit(adapter.NewProxy(a)))
	require.True(t, q.HasExit(adapter.NewProxy(b)))
}

func TestMaxDelayRealHealthCheck(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(30 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	node := adapter.NewProxy(outbound.NewDirect())
	aws := delayGroup(t, "fallback", "AWS", srv.URL, 10, node)
	aws.Providers()[0].HealthCheck()
	require.True(t, node.AliveForTestUrl(srv.URL))
	require.Greater(t, node.LastDelayForTestUrl(srv.URL), uint16(10))
	child := adapter.NewProxy(aws)
	parent := delayGroup(t, "fallback", "Proxy", srv.URL, 0, child, measured("DMIT", srv.URL, 360))
	parent.Providers()[0].HealthCheck()
	require.True(t, child.AliveForTestUrl(srv.URL))
	require.Empty(t, child.DelayHistoryForTestUrl(srv.URL))
	require.Len(t, node.DelayHistoryForTestUrl(srv.URL), 1)
	require.Equal(t, int32(2), requests.Load(), "only the node and DMIT are probed")
	before := requests.Load()
	for i := 0; i < 100; i++ {
		require.Equal(t, "DMIT", parent.Unwrap(nil, true).Name())
	}
	require.Equal(t, before, requests.Load())

	// Write and trim the actual measurement queue while selection reads it.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := node.URLTest(context.Background(), srv.URL, nil)
			if err != nil {
				t.Error(err)
			}
			parent.Now()
		}()
	}
	wg.Wait()
}

func TestMaxDelayConcurrent(t *testing.T) {
	a, b := measured("a", "inner", 200), measured("b", "inner", 400)
	aws := delayGroup(t, "url-test", "AWS", "inner", 300, a, b).(*URLTest)
	sel := delayGroup(t, "select", "sel", "inner", 0, adapter.NewProxy(aws), b).(*Selector)
	parent := delayGroup(t, "fallback", "Proxy", "outer", 0, adapter.NewProxy(sel), measured("DMIT", "outer", 360)).(*Fallback)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				switch i {
				case 0:
					a.ms.Store(int32(200 + 200*(j%2)))
				case 1:
					aws.ForceSet("b")
					sel.ForceSet("AWS")
					parent.ForceSet("sel")
				case 2:
					_, _ = aws.MarshalJSON()
					_, _ = parent.MarshalJSON()
				default:
					parent.Unwrap(nil, true)
					aws.Now()
				}
			}
		}(i)
	}
	wg.Wait()
}

type touchProvider struct {
	P.ProxyProvider
	touches atomic.Int32
}

func (p *touchProvider) Touch() {
	p.touches.Add(1)
	p.ProxyProvider.Touch()
}

func TestMaxDelayLazyRecovery(t *testing.T) {
	node := measured("a", "inner", 400)
	aws := delayGroup(t, "fallback", "AWS", "inner", 300, node).(*Fallback)
	watched := &touchProvider{ProxyProvider: aws.providers[0]}
	aws.providers[0] = watched
	outer := delayGroup(t, "fallback", "Proxy", "outer", 0, adapter.NewProxy(aws), measured("DMIT", "outer", 360))
	require.Equal(t, "DMIT", outer.Now())
	require.Zero(t, watched.touches.Load())
	require.Equal(t, "DMIT", outer.Unwrap(nil, true).Name())
	require.Positive(t, watched.touches.Load(), "keep lazy child checks active even while routing through DMIT")
	node.ms.Store(300)
	require.Equal(t, "AWS", outer.Now())
}

func TestMaxDelayEmptyGroup(t *testing.T) {
	empty := adapter.NewProxy(outbound.NewCompatible())
	aws, err := NewFallback(GroupCommonOption{Name: "AWS", MaxDelay: 300}, FallbackOption{}, empty, nil)
	require.NoError(t, err)
	require.Equal(t, "COMPATIBLE", aws.Now())
	require.False(t, aws.HasQualifiedProxy(&C.Qualification{}))
}

func TestSharedProbeIndependentDelayLimits(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		time.Sleep(30 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	node := adapter.NewProxy(outbound.NewDirect())
	strict := delayGroup(t, "fallback", "games", srv.URL, 10, node)
	relaxed := delayGroup(t, "url-test", "video", srv.URL, 1500, node)
	strict.Providers()[0].HealthCheck()
	relaxed.Providers()[0].HealthCheck()
	require.Equal(t, int32(1), requests.Load())
	require.Len(t, node.DelayHistoryForTestUrl(srv.URL), 1)
	require.False(t, strict.HasQualifiedProxy(&C.Qualification{}))
	require.True(t, relaxed.HasQualifiedProxy(&C.Qualification{}))

	// The group inherits the matching exit sample, including its timestamp.
	group := adapter.NewProxy(relaxed)
	parent := delayGroup(t, "fallback", "parent", srv.URL, 0, group)
	parent.Providers()[0].HealthCheck()
	require.Equal(t, int32(1), requests.Load())
	require.Equal(t, node.DelayHistoryForTestUrl(srv.URL), group.DelayHistoryForTestUrl(srv.URL))
	require.Len(t, group.DelayHistoryForTestUrl(srv.URL), 1)
	require.Len(t, node.DelayHistoryForTestUrl(srv.URL), 1)
}
