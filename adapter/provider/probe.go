package provider

import (
	"context"
	"sync"
	"time"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/common/utils"
	C "github.com/metacubex/mihomo/constant"
)

const (
	successWindow = 2 * time.Second
	failureWindow = 500 * time.Millisecond
)

// Use the exact measurement target, never a node name.
// A new provider snapshot can contain an unrelated proxy with the same name.
type probeKey struct {
	proxy   C.Proxy
	url     string
	timeout time.Duration
	status  string
	unified bool
}

type probeCall struct {
	result  adapter.ProbeResult
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	expires time.Time // zero while running
	alive   bool      // last published URL state for this probe
}

type probeGroup struct {
	mu    sync.Mutex
	calls map[probeKey]*probeCall
}

var healthProbes probeGroup

// measure coalesces actual network work. A cached result must still be
// the latest measurement of this target for the URL.
func (g *probeGroup) measure(ctx context.Context, key probeKey, status utils.IntRanges[uint16], fresh bool, latest time.Time) (string, *probeCall) {
	alive := key.proxy.AliveForTestUrl(key.url)
	g.mu.Lock()
	call := g.calls[key]
	if call != nil && !call.expires.IsZero() {
		if !fresh && !call.result.Time.Before(latest) && call.alive == alive && time.Now().Before(call.expires) {
			g.mu.Unlock()
			proxy, real := key.proxy.(*adapter.Proxy)
			if !real || proxy.LastProbeTime(key.url).Equal(call.result.Time) {
				return "cached", call
			}
			return g.measure(ctx, key, status, true, latest)
		}
		call = nil
	}
	source := "joined"
	if call == nil {
		source = "measured"
		if g.calls == nil {
			g.calls = make(map[probeKey]*probeCall)
		}
		// No one provider owns a shared request. Closing one must not cancel
		// the remaining groups' measurement.
		probeCtx, cancel := context.WithTimeout(context.Background(), key.timeout)
		call = &probeCall{done: make(chan struct{}), cancel: cancel}
		g.calls[key] = call
		go g.run(probeCtx, key, status, call)
	}
	call.waiters++
	g.mu.Unlock()

	select {
	case <-call.done:
		return source, call
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		cancel := call.waiters == 0 && call.expires.IsZero()
		if cancel {
			delete(g.calls, key)
		}
		g.mu.Unlock()
		if cancel {
			call.cancel()
		}
		return "canceled", nil
	}
}

func (g *probeGroup) run(ctx context.Context, key probeKey, status utils.IntRanges[uint16], call *probeCall) {
	defer call.cancel()
	var err error
	var alive bool
	if proxy, ok := key.proxy.(*adapter.Proxy); ok {
		call.result, err = proxy.ProbeURL(ctx, key.url, status, key.unified)
		alive = call.result.Alive && call.result.Accepted
	} else {
		_, err = key.proxy.URLTest(ctx, key.url, status)
		alive = key.proxy.AliveForTestUrl(key.url)
	}
	finished := time.Now()
	window := failureWindow
	// Non-matching HTTP statuses can return nil error but mark the URL dead.
	if err == nil && alive {
		window = successWindow
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	close(call.done)
	if g.calls[key] != call {
		return
	}
	call.alive = alive
	call.expires = finished.Add(window)
	// Release old proxy instances even if this policy is never requested again.
	time.AfterFunc(window, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.calls[key] == call {
			delete(g.calls, key)
		}
	})
}
