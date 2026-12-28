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

// Use the proxy instance, never its name or its current unwrapped exit.
// A new provider snapshot can contain an unrelated proxy with the same name.
type probeKey struct {
	proxy   C.Proxy
	url     string
	timeout time.Duration
	status  string
	unified bool
}

type probeCall struct {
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

// check joins an identical probe across providers. URLTest itself publishes
// the measurement, so waiters must never append or replay history records.
func (g *probeGroup) check(ctx context.Context, p C.Proxy, url string, timeout time.Duration, status utils.IntRanges[uint16], fresh bool) string {
	if ctx.Err() != nil {
		return "canceled"
	}
	key := probeKey{p, url, timeout, status.String(), adapter.UnifiedDelay.Load()}
	// Another policy or a manual probe may have changed this URL's state.
	// Do not suppress a fresh measurement on the strength of a stale success.
	alive := p.AliveForTestUrl(url)
	g.mu.Lock()
	call := g.calls[key]
	if call != nil && !call.expires.IsZero() {
		if !fresh && call.alive == alive && time.Now().Before(call.expires) {
			g.mu.Unlock()
			return "cached"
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
		probeCtx, cancel := context.WithTimeout(context.Background(), timeout)
		call = &probeCall{done: make(chan struct{}), cancel: cancel}
		g.calls[key] = call
		go g.run(probeCtx, key, status, call)
	}
	call.waiters++
	g.mu.Unlock()

	select {
	case <-call.done:
		return source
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
		return "canceled"
	}
}

func (g *probeGroup) run(ctx context.Context, key probeKey, status utils.IntRanges[uint16], call *probeCall) {
	defer call.cancel()
	_, err := key.proxy.URLTest(ctx, key.url, status)
	finished := time.Now()
	alive := key.proxy.AliveForTestUrl(key.url)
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
