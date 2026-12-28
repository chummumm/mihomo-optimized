package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/mihomo/common/atomic"
	"github.com/metacubex/mihomo/common/queue"
	"github.com/metacubex/mihomo/common/utils"
	"github.com/metacubex/mihomo/common/xsync"
	"github.com/metacubex/mihomo/component/ca"
	"github.com/metacubex/mihomo/component/lanpreconnect"
	C "github.com/metacubex/mihomo/constant"
	icontext "github.com/metacubex/mihomo/context"
	"github.com/metacubex/mihomo/log"

	"github.com/metacubex/http"
)

var UnifiedDelay = atomic.NewBool(false)

const (
	defaultHistoriesNum = 10
)

type internalProxyState struct {
	alive   atomic.Bool
	history *queue.Queue[C.DelayHistory]
}

type Proxy struct {
	C.ProxyAdapter
	probeMu sync.Mutex
	forceIP bool
	alive   atomic.Bool
	history *queue.Queue[C.DelayHistory]
	extra   xsync.Map[string, *internalProxyState]
}

// ForceIPPolicy is the immutable policy snapshot used when this proxy was
// constructed. Groups can preserve the hostname until their normal selection
// reaches the leaf without changing behavior for an existing configuration.
func (p *Proxy) ForceIPPolicy() bool { return p.forceIP }

// Adapter implements C.Proxy
func (p *Proxy) Adapter() C.ProxyAdapter {
	return p.ProxyAdapter
}

// AliveForTestUrl implements C.Proxy
func (p *Proxy) AliveForTestUrl(url string) bool {
	if state, ok := p.extra.Load(url); ok {
		return state.alive.Load()
	}

	return p.alive.Load()
}

// DialContext implements C.ProxyAdapter
func (p *Proxy) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	ctx = selectLANOutbound(ctx, p.ProxyAdapter)
	// A group calls its selected child's Proxy method. Updating at each
	// layer pins any subsequent local target lookup to the actual adapter,
	// without selecting a round-robin/load-balance group a second time.
	ctx = icontext.WithDNSFixedOutbound(ctx, p.ProxyAdapter)
	conn, err := p.ProxyAdapter.DialContext(ctx, metadata)
	return conn, err
}

// ListenPacketContext implements C.ProxyAdapter
func (p *Proxy) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	unselected := lanpreconnect.NeedsSelection(ctx)
	ctx = selectLANOutbound(ctx, p.ProxyAdapter)
	original := metadata
	if !p.forceIP && unselected && !lanpreconnect.NeedsSelection(ctx) {
		metadata = metadata.Pure()
	}
	ctx = icontext.WithDNSFixedOutbound(ctx, p.ProxyAdapter)
	pc, err := p.ProxyAdapter.ListenPacketContext(ctx, metadata)
	if err == nil {
		original.DstIP = metadata.DstIP
	}
	return pc, err
}

// DelayHistory implements C.Proxy
func (p *Proxy) DelayHistory() []C.DelayHistory {
	queueM := p.history.Copy()
	histories := []C.DelayHistory{}
	for _, item := range queueM {
		histories = append(histories, item)
	}
	return histories
}

// DelayHistoryForTestUrl implements C.Proxy
func (p *Proxy) DelayHistoryForTestUrl(url string) []C.DelayHistory {
	var queueM []C.DelayHistory

	if state, ok := p.extra.Load(url); ok {
		queueM = state.history.Copy()
	}
	histories := []C.DelayHistory{}
	for _, item := range queueM {
		histories = append(histories, item)
	}
	return histories
}

// ExtraDelayHistories return all delay histories for each test URL
// implements C.Proxy
func (p *Proxy) ExtraDelayHistories() map[string]C.ProxyState {
	histories := map[string]C.ProxyState{}

	p.extra.Range(func(k string, v *internalProxyState) bool {
		testUrl := k
		state := v

		queueM := state.history.Copy()
		var history []C.DelayHistory

		for _, item := range queueM {
			history = append(history, item)
		}

		histories[testUrl] = C.ProxyState{
			Alive:   state.alive.Load(),
			History: history,
		}
		return true
	})
	return histories
}

// LastDelayForTestUrl return last history record of the specified URL. if proxy is not alive, return the max value of uint16.
// implements C.Proxy
func (p *Proxy) LastDelayForTestUrl(url string) (delay uint16) {
	var maxDelay uint16 = 0xffff

	alive := false
	var history C.DelayHistory

	if state, ok := p.extra.Load(url); ok {
		alive = state.alive.Load()
		history = state.history.Last()
	}

	if !alive || history.Delay == 0 {
		return maxDelay
	}
	return history.Delay
}

// MarshalJSON implements C.ProxyAdapter
func (p *Proxy) MarshalJSON() ([]byte, error) {
	inner, err := p.ProxyAdapter.MarshalJSON()
	if err != nil {
		return inner, err
	}

	mapping := map[string]any{}
	_ = json.Unmarshal(inner, &mapping)
	mapping["history"] = p.DelayHistory()
	mapping["extra"] = p.ExtraDelayHistories()
	mapping["alive"] = p.alive.Load()
	mapping["name"] = p.Name()
	mapping["udp"] = p.SupportUDP()
	mapping["uot"] = p.SupportUOT()

	proxyInfo := p.ProxyInfo()
	mapping["xudp"] = proxyInfo.XUDP
	mapping["tfo"] = proxyInfo.TFO
	mapping["mptcp"] = proxyInfo.MPTCP
	mapping["smux"] = proxyInfo.SMUX
	mapping["interface"] = proxyInfo.Interface
	mapping["routing-mark"] = proxyInfo.RoutingMark
	mapping["provider-name"] = proxyInfo.ProviderName
	mapping["dialer-proxy"] = proxyInfo.DialerProxy

	return json.Marshal(mapping)
}

// ProbeResult is one completed measurement. A matching parent can record
// the same sample without dialing again or inventing a new timestamp.
type ProbeResult struct {
	C.DelayHistory
	Alive    bool
	Accepted bool
}

func (p *Proxy) URLTest(ctx context.Context, url string, expectedStatus utils.IntRanges[uint16]) (uint16, error) {
	result, err := p.ProbeURL(ctx, url, expectedStatus, UnifiedDelay.Load())
	return result.Delay, err
}

func (p *Proxy) ProbeURL(ctx context.Context, url string, expectedStatus utils.IntRanges[uint16], unified bool) (ProbeResult, error) {
	delay, accepted, err := p.testURL(ctx, url, expectedStatus, unified)
	result := ProbeResult{DelayHistory: C.DelayHistory{Time: time.Now(), Delay: delay}, Alive: err == nil, Accepted: accepted}
	p.RecordProbe(url, result)
	return result, err
}

// RecordProbe serializes publication only. Out-of-order completions and
// repeated cache hits must not overwrite a newer sample or duplicate history.
func (p *Proxy) RecordProbe(url string, result ProbeResult) {
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	state, _ := p.extra.LoadOrStoreFn(url, func() *internalProxyState {
		return &internalProxyState{history: queue.New[C.DelayHistory](defaultHistoriesNum), alive: atomic.NewBool(true)}
	})
	record := result.DelayHistory
	if !record.Time.After(state.history.Last().Time) {
		return
	}
	if record.Time.After(p.history.Last().Time) {
		p.alive.Store(result.Alive)
		p.history.Put(record)
		if p.history.Len() > defaultHistoriesNum {
			p.history.Pop()
		}
	}
	if !result.Accepted {
		record.Delay = 0
	}
	state.alive.Store(result.Alive && result.Accepted)
	state.history.Put(record)
	if state.history.Len() > defaultHistoriesNum {
		state.history.Pop()
	}
}

func (p *Proxy) LastProbeTime(url string) time.Time {
	if state, ok := p.extra.Load(url); ok {
		return state.history.Last().Time
	}
	return time.Time{}
}

func (p *Proxy) testURL(ctx context.Context, url string, expectedStatus utils.IntRanges[uint16], unifiedDelay bool) (t uint16, satisfied bool, err error) {
	addr, err := urlToMetadata(url)
	if err != nil {
		return
	}

	start := time.Now()
	instance, err := p.DialContext(ctx, &addr)
	if err != nil {
		return
	}
	defer func() {
		_ = instance.Close()
	}()

	req, err := http.NewRequest(http.MethodHead, url, nil)
	if err != nil {
		return
	}
	req = req.WithContext(ctx)

	tlsConfig, err := ca.GetTLSConfig(ca.Option{})
	if err != nil {
		return
	}

	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return instance, nil
		},
		// from http.DefaultTransport
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       tlsConfig,
	}

	client := http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	defer client.CloseIdleConnections()

	resp, err := client.Do(req)

	if err != nil {
		return
	}

	_ = resp.Body.Close()

	if unifiedDelay {
		second := time.Now()
		var ignoredErr error
		var secondResp *http.Response
		secondResp, ignoredErr = client.Do(req)
		if ignoredErr == nil {
			resp = secondResp
			_ = resp.Body.Close()
			start = second
		} else {
			if strings.HasPrefix(url, "http://") {
				log.Errorln("%s failed to get the second response from %s: %v", p.Name(), url, ignoredErr)
				log.Warnln("It is recommended to use HTTPS for provider.health-check.url and group.url to ensure better reliability. Due to some proxy providers hijacking test addresses and not being compatible with repeated HEAD requests, using HTTP may result in failed tests.")
			}
		}
	}

	satisfied = resp != nil && (expectedStatus == nil || expectedStatus.Check(uint16(resp.StatusCode)))
	t = uint16(time.Since(start) / time.Millisecond)
	if t == 0 {
		// a zero delay means a failed test to callers, so report a test
		// that completed in under a millisecond as 1 ms
		t = 1
	}
	return
}

func NewProxy(adapter C.ProxyAdapter, forceIP ...bool) *Proxy {
	policy := len(forceIP) > 0 && forceIP[0]
	return &Proxy{
		ProxyAdapter: adapter,
		forceIP:      policy,
		history:      queue.New[C.DelayHistory](defaultHistoriesNum),
		alive:        atomic.NewBool(true),
	}
}

func urlToMetadata(rawURL string) (addr C.Metadata, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return
	}

	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			err = fmt.Errorf("%s scheme not Support", rawURL)
			return
		}
	}

	err = addr.SetRemoteAddress(net.JoinHostPort(u.Hostname(), port))
	return
}
