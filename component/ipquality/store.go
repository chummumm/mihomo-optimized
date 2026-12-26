package ipquality

import (
	"container/list"
	"context"
	"errors"
	"math"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxIPEntries   = 4096
	maxHostEntries = 8192

	entryTTL        = 15 * time.Minute
	passiveTTL      = 10 * time.Minute
	deliveryTTL     = 5 * time.Minute
	minRTTWindowTTL = 10 * time.Minute
	probeTTL        = 2 * time.Minute
	ewmaHalfLife    = 3 * time.Minute
	probeDedupTTL   = time.Second

	ewmaAlpha      = 0.35
	retransAlpha   = 0.40
	minTCPInfoSegs = 4
	minRateBytes   = 32 * 1024

	// Penalty & threshold tuning.
	degradedRetransRate   = 0.03 // >= 3% retransmits marks an IP as degraded
	retransPenaltyScaleMs = 2000 // 5% retrans => +100ms, 10% => +200ms, 20% => +400ms
	lowDeliveryThreshold  = 256 * 1024
	highDeliveryThreshold = 2 * 1024 * 1024
	maxLowRatePenalty     = 150 * time.Millisecond
	maxHighRateBonus      = 10 * time.Millisecond

	baseCooldown = 10 * time.Second
	maxCooldown  = 5 * time.Minute
)

// ProbeTier describes the confidence level of an active reachability probe.
type ProbeTier uint8

const (
	ProbeTierNone ProbeTier = iota
	ProbeTierHTTP
	ProbeTierTLS
)

// Protocol isolates TCP/app quality signals from UDP signals so UDP blackholes
// or replies never corrupt TCP circuit breakers (and vice versa).
type Protocol uint8

const (
	ProtocolAny Protocol = iota
	ProtocolTCP
	ProtocolUDP
)

// Scope identifies the physical DIRECT outbound policy so observations from
// one interface or routing mark never pollute another outbound's IP scores.
type Scope struct {
	Interface   string
	RoutingMark int
}

// TCPInfoSample carries transport metrics read from the OS kernel socket.
type TCPInfoSample struct {
	RTT              time.Duration
	RTTVar           time.Duration
	MinRTT           time.Duration
	SegsOut          uint32
	TotalRetrans     uint32
	Lost             uint32
	BytesTransferred uint64
	HasKernelBytes   bool
	DeliveryRate     uint64 // bytes/sec
}

// Assessment summarizes the current quality estimate for one (scope, host, ip).
type Assessment struct {
	probeEvidence       evidence
	HasData             bool
	HasPassive          bool
	RecentFirstBytes    bool // two actual responses in the last 30 seconds
	LastPassiveAt       time.Time
	Healthy             bool
	Degraded            bool
	CircuitOpen         bool
	CooldownUntil       time.Time
	EffectiveRTT        time.Duration
	RetransRate         float64
	DeliveryRate        float64
	ConsecutiveFailures uint32
	Samples             uint32
	ProbeTier           ProbeTier
}

type ipKey struct {
	scope Scope
	ip    netip.Addr
}

type hostKey struct {
	scope Scope
	host  string
	ip    netip.Addr
}

type metrics struct {
	tcpEvidence, udpEvidence, tlsEvidence evidence
	updatedAt                             time.Time

	// Application latency is distinct from transport RTT, including its age.
	firstBytes        firstByteWindow
	passiveRTT        time.Duration
	passiveRTTVar     time.Duration
	passiveMinRTT     time.Duration
	minRTTWindowStart time.Time
	passiveSamples    uint32
	lastPassiveAt     time.Time
	dialRTT           time.Duration
	lastDialAt        time.Time

	// Path-level TCP_INFO loss & delivery observations (independently aged).
	retransRate    float64
	retransSamples uint32
	lastRetransAt  time.Time
	deliveryRate   float64
	lastDeliveryAt time.Time

	// Passive UDP observations (isolated from TCP circuit breakers).
	udpRTT            time.Duration
	udpSamples        uint32
	lastUDPAt         time.Time
	udpConsecFailures uint32
	udpFailureRate    float64
	lastUDPFailureAt  time.Time
	udpCooldownUntil  time.Time

	// Active probe observations (TLS strictly host-scoped; never refreshes passive timestamps).
	probeRTT           time.Duration
	probeTier          ProbeTier
	probeAt            time.Time
	probeFailureRate   float64
	lastProbeFailureAt time.Time

	// TCP/app failure & circuit-breaker state.
	tcpConsecFailures uint32
	tcpFailureRate    float64
	lastTCPFailureAt  time.Time
	tcpCooldownUntil  time.Time
}

type lruEntry[K comparable] struct {
	key  K
	data metrics
	elem *list.Element
}

type boundedMetrics[K comparable] struct {
	limit int
	items map[K]*lruEntry[K]
	order *list.List
}

func newBoundedMetrics[K comparable](limit int) *boundedMetrics[K] {
	return &boundedMetrics[K]{
		limit: limit,
		items: make(map[K]*lruEntry[K]),
		order: list.New(),
	}
}

func (b *boundedMetrics[K]) get(key K, now time.Time) (*metrics, bool) {
	entry, ok := b.items[key]
	if !ok {
		return nil, false
	}
	if now.Sub(entry.data.updatedAt) > entryTTL {
		b.remove(entry)
		return nil, false
	}
	return &entry.data, true
}

func (b *boundedMetrics[K]) getOrCreate(key K, now time.Time) *metrics {
	if entry, ok := b.items[key]; ok {
		if now.Sub(entry.data.updatedAt) > entryTTL {
			entry.data = metrics{updatedAt: now}
		}
		b.order.MoveToFront(entry.elem)
		return &entry.data
	}
	if len(b.items) >= b.limit {
		if tail := b.order.Back(); tail != nil {
			b.remove(tail.Value.(*lruEntry[K]))
		}
	}
	entry := &lruEntry[K]{key: key, data: metrics{updatedAt: now}}
	entry.elem = b.order.PushFront(entry)
	b.items[key] = entry
	return &entry.data
}

func (b *boundedMetrics[K]) remove(entry *lruEntry[K]) {
	delete(b.items, entry.key)
	b.order.Remove(entry.elem)
}

func (b *boundedMetrics[K]) clear() {
	b.items = make(map[K]*lruEntry[K])
	b.order.Init()
}

// Store maintains bounded, independently time-decayed real-traffic and
// active-probe IP quality observations for DIRECT destinations.
type Store struct {
	mu    sync.Mutex
	now   func() time.Time
	ips   *boundedMetrics[ipKey]
	hosts *boundedMetrics[hostKey]
}

// Default is the process-wide DIRECT IP quality store shared across DNS
// ranking, ordered dialing, and DIRECT connection telemetry.
var Default = NewStore()

type activeProbeContextKey struct{}

// WithActiveProbeContext marks a context as belonging to an active DNS probe so
// dialers and DIRECT adapters never record it as passive business telemetry.
func WithActiveProbeContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, activeProbeContextKey{}, true)
}

// IsActiveProbeContext reports whether ctx is marked as an active DNS probe.
func IsActiveProbeContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(activeProbeContextKey{}).(bool)
	return v
}

func NewStore() *Store {
	return newStoreWithClock(time.Now)
}

func newStoreWithClock(now func() time.Time) *Store {
	return &Store{
		now:   now,
		ips:   newBoundedMetrics[ipKey](maxIPEntries),
		hosts: newBoundedMetrics[hostKey](maxHostEntries),
	}
}

// Reset clears all stored quality observations.
func (s *Store) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ips.clear()
	s.hosts.clear()
	s.mu.Unlock()
}

// NormalizeHost canonicalizes a domain name for host-scoped quality keys.
// IP literals return the empty string so they only use IP-scoped entries.
func NormalizeHost(host string) string {
	host = strings.TrimSpace(strings.TrimSuffix(host, "."))
	if host == "" {
		return ""
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	return strings.ToLower(host)
}

func normalizeIP(ip netip.Addr) (netip.Addr, bool) {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() {
		return netip.Addr{}, false
	}
	return ip, true
}

func isIgnorableError(err error) bool {
	if err == nil {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed)
}

func decayFactor(age time.Duration) float64 {
	if age <= 0 {
		return 1.0
	}
	return math.Exp(-math.Ln2 * float64(age) / float64(ewmaHalfLife))
}

func blendDuration(prev, sample time.Duration, alpha float64) time.Duration {
	if sample < 0 {
		sample = 0
	}
	if prev <= 0 {
		return sample
	}
	return time.Duration(float64(prev)*(1-alpha) + float64(sample)*alpha)
}

func blendFloat(prev, sample, alpha float64, initialized bool) float64 {
	if !initialized {
		return sample
	}
	return prev*(1-alpha) + sample*alpha
}

// expireSignals clears expired signal buckets using their true observation
// timestamps without shifting those timestamps, so ongoing active probes never
// extend the TTL of stale passive metrics or old failures.
func (m *metrics) expireSignals(now time.Time) {
	if !m.lastPassiveAt.IsZero() && now.Sub(m.lastPassiveAt) > passiveTTL {
		m.passiveRTT = 0
		m.passiveRTTVar = 0
		m.passiveMinRTT = 0
		m.minRTTWindowStart = time.Time{}
		m.passiveSamples = 0
		m.lastPassiveAt = time.Time{}
	}
	if !m.minRTTWindowStart.IsZero() && now.Sub(m.minRTTWindowStart) > minRTTWindowTTL {
		m.passiveMinRTT = 0
		m.minRTTWindowStart = time.Time{}
	}
	if !m.lastDialAt.IsZero() && now.Sub(m.lastDialAt) > passiveTTL {
		m.dialRTT = 0
		m.lastDialAt = time.Time{}
	}
	if !m.lastRetransAt.IsZero() && now.Sub(m.lastRetransAt) > passiveTTL {
		m.retransRate = 0
		m.retransSamples = 0
		m.lastRetransAt = time.Time{}
	}
	if !m.lastDeliveryAt.IsZero() && now.Sub(m.lastDeliveryAt) > deliveryTTL {
		m.deliveryRate = 0
		m.lastDeliveryAt = time.Time{}
	}
	if !m.lastUDPAt.IsZero() && now.Sub(m.lastUDPAt) > passiveTTL {
		m.udpRTT = 0
		m.udpSamples = 0
		m.lastUDPAt = time.Time{}
	}
	if !m.probeAt.IsZero() && now.Sub(m.probeAt) > probeTTL {
		m.probeRTT = 0
		m.probeTier = ProbeTierNone
		m.probeAt = time.Time{}
	}
	if !m.lastTCPFailureAt.IsZero() {
		if now.Sub(m.lastTCPFailureAt) > passiveTTL {
			m.tcpFailureRate = 0
			m.tcpConsecFailures = 0
			m.tcpCooldownUntil = time.Time{}
			m.lastTCPFailureAt = time.Time{}
		} else if m.tcpConsecFailures > 0 && !m.tcpCooldownUntil.IsZero() && now.After(m.tcpCooldownUntil.Add(ewmaHalfLife)) {
			m.tcpConsecFailures = 0
			m.tcpCooldownUntil = time.Time{}
		}
	}
	if !m.lastUDPFailureAt.IsZero() {
		if now.Sub(m.lastUDPFailureAt) > passiveTTL {
			m.udpFailureRate = 0
			m.udpConsecFailures = 0
			m.udpCooldownUntil = time.Time{}
			m.lastUDPFailureAt = time.Time{}
		} else if m.udpConsecFailures > 0 && !m.udpCooldownUntil.IsZero() && now.After(m.udpCooldownUntil.Add(ewmaHalfLife)) {
			m.udpConsecFailures = 0
			m.udpCooldownUntil = time.Time{}
		}
	}
	if !m.lastProbeFailureAt.IsZero() && now.Sub(m.lastProbeFailureAt) > probeTTL {
		m.probeFailureRate = 0
		m.lastProbeFailureAt = time.Time{}
	}
}

func (m *metrics) decayedRetransRate(now time.Time) float64 {
	if m.lastRetransAt.IsZero() || now.Sub(m.lastRetransAt) > passiveTTL {
		return 0
	}
	return m.retransRate * decayFactor(now.Sub(m.lastRetransAt))
}

func (m *metrics) decayedTCPFailureRate(now time.Time) float64 {
	if m.lastTCPFailureAt.IsZero() || now.Sub(m.lastTCPFailureAt) > passiveTTL {
		return 0
	}
	return m.tcpFailureRate * decayFactor(now.Sub(m.lastTCPFailureAt))
}

func (m *metrics) decayedUDPFailureRate(now time.Time) float64 {
	if m.lastUDPFailureAt.IsZero() || now.Sub(m.lastUDPFailureAt) > passiveTTL {
		return 0
	}
	return m.udpFailureRate * decayFactor(now.Sub(m.lastUDPFailureAt))
}

func (m *metrics) decayedProbeFailureRate(now time.Time) float64 {
	if m.lastProbeFailureAt.IsZero() || now.Sub(m.lastProbeFailureAt) > probeTTL {
		return 0
	}
	return m.probeFailureRate * decayFactor(now.Sub(m.lastProbeFailureAt))
}

func (m *metrics) recordTCPSuccess(now time.Time) {
	m.tcpConsecFailures = 0
	m.tcpCooldownUntil = time.Time{}
	if !m.lastTCPFailureAt.IsZero() {
		m.tcpFailureRate = m.decayedTCPFailureRate(now) * 0.5
	}
	if !m.lastProbeFailureAt.IsZero() {
		m.probeFailureRate = m.decayedProbeFailureRate(now) * 0.5
	}
	m.updatedAt = now
}

func (m *metrics) recordTCPFailure(now time.Time, weight float64, openCircuit bool) {
	if openCircuit {
		m.tcpEvidence.observe(now, false)
	}
	prev := m.decayedTCPFailureRate(now)
	m.tcpFailureRate = math.Min(1.0, prev*(1-weight)+weight)
	m.lastTCPFailureAt = now
	m.updatedAt = now
	if openCircuit {
		m.tcpConsecFailures++
		until := now.Add(cooldownForFailures(m.tcpConsecFailures))
		if until.After(m.tcpCooldownUntil) {
			m.tcpCooldownUntil = until
		}
	}
}

func (m *metrics) recordUDPSuccess(now time.Time) {
	m.udpConsecFailures = 0
	m.udpCooldownUntil = time.Time{}
	if !m.lastUDPFailureAt.IsZero() {
		m.udpFailureRate = m.decayedUDPFailureRate(now) * 0.5
	}
	m.updatedAt = now
}

func (m *metrics) recordUDPFailure(now time.Time, weight float64, openCircuit bool) {
	m.udpEvidence.observe(now, false)
	prev := m.decayedUDPFailureRate(now)
	m.udpFailureRate = math.Min(1.0, prev*(1-weight)+weight)
	m.lastUDPFailureAt = now
	m.updatedAt = now
	if openCircuit {
		m.udpConsecFailures++
		until := now.Add(cooldownForFailures(m.udpConsecFailures))
		if until.After(m.udpCooldownUntil) {
			m.udpCooldownUntil = until
		}
	}
}

func cooldownForFailures(failures uint32) time.Duration {
	if failures == 0 {
		return 0
	}
	if failures == 1 {
		return baseCooldown
	}
	shift := failures - 2
	if shift > 6 {
		shift = 6
	}
	d := 30 * time.Second << shift
	if d > maxCooldown {
		d = maxCooldown
	}
	return d
}

// ObserveDialSuccess records a completed TCP dial. Dial success alone does NOT
// clear an application-layer circuit breaker (a SYN-proxy can accept TCP and
// still reset or blackhole TLS/HTTP immediately afterwards).
func (s *Store) ObserveDialSuccess(scope Scope, host string, ip netip.Addr, rtt time.Duration) {
	if s == nil {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok || rtt < 0 {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	apply := func(m *metrics) {
		m.expireSignals(now)
		m.dialRTT = blendDuration(m.dialRTT, rtt, ewmaAlpha)
		m.lastDialAt = now
		m.updatedAt = now
	}
	apply(s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now))
	if host != "" {
		apply(s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now))
	}
}

// ObserveDialFailure records a failed TCP dial (excluding caller cancellation).
func (s *Store) ObserveDialFailure(scope Scope, host string, ip netip.Addr, err error) {
	if s == nil || isIgnorableError(err) {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	// Dial failure is an L3/L4 TCP reachability failure affecting both host and IP.
	ipM := s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now)
	ipM.expireSignals(now)
	ipM.recordTCPFailure(now, 0.45, true)
	if host != "" {
		hostM := s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now)
		hostM.expireSignals(now)
		hostM.recordTCPFailure(now, 0.55, true)
	}
}

// ObserveFirstByte records receipt of the first application payload bytes from
// the peer (e.g. TLS ServerHello or HTTP response header).
func (s *Store) ObserveFirstByte(scope Scope, host string, ip netip.Addr, ttfb time.Duration) {
	if s == nil {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok || ttfb < 0 {
		return
	}
	host = NormalizeHost(host)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	success := func(m *metrics) {
		m.expireSignals(now)
		m.tcpEvidence.observe(now, true)
		m.recordTCPSuccess(now)
	}
	// A reply proves the IP is reachable, but only the requested hostname
	// owns its response time. A slow sibling on the same CDN is unrelated.
	m := s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now)
	success(m)
	if host != "" {
		m = s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now)
		success(m)
	}
	m.firstBytes.observe(now, ttfb)
}

// ObserveEarlyFailure records a hard transport reset/timeout (ECONNRESET,
// EPIPE, ETIMEDOUT, ErrUnexpectedEOF) after the client began writing and before
// any response byte arrived. When host is known, it is strictly host-scoped so
// SNI-specific resets never degrade unrelated domains sharing a CDN IP.
func (s *Store) ObserveEarlyFailure(scope Scope, host string, ip netip.Addr, err error) {
	if s == nil || isIgnorableError(err) {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if host != "" {
		hostM := s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now)
		hostM.expireSignals(now)
		hostM.recordTCPFailure(now, 0.65, true)
	} else {
		ipM := s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now)
		ipM.expireSignals(now)
		ipM.recordTCPFailure(now, 0.55, true)
	}
}

// ObserveEarlyEOF records a clean peer FIN (io.EOF) after writing and before
// any response byte when the local side did not half-close. Because some
// protocols close cleanly without a reply, this applies only a soft host-scoped
// signal without opening the circuit breaker on a single occurrence.
func (s *Store) ObserveEarlyEOF(scope Scope, host string, ip netip.Addr) {
	if s == nil {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if host != "" {
		hostM := s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now)
		hostM.expireSignals(now)
		hostM.recordTCPFailure(now, 0.15, false)
	} else {
		ipM := s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now)
		ipM.expireSignals(now)
		ipM.recordTCPFailure(now, 0.10, false)
	}
}

// ObserveTCPInfo records kernel TCP transport telemetry sampled from an active
// or closing DIRECT socket.
func (s *Store) ObserveTCPInfo(scope Scope, host string, ip netip.Addr, sample TCPInfoSample) {
	if s == nil {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok {
		return
	}
	if sample.RTT <= 0 && sample.SegsOut == 0 && sample.BytesTransferred == 0 {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	apply := func(m *metrics) {
		m.expireSignals(now)
		if sample.RTT > 0 {
			m.passiveRTT = blendDuration(m.passiveRTT, sample.RTT, ewmaAlpha)
			if sample.RTTVar > 0 {
				m.passiveRTTVar = blendDuration(m.passiveRTTVar, sample.RTTVar, ewmaAlpha)
			}
			minSample := sample.MinRTT
			if minSample <= 0 || minSample > sample.RTT {
				minSample = sample.RTT
			}
			if m.passiveMinRTT == 0 || minSample < m.passiveMinRTT {
				m.passiveMinRTT = minSample
				if m.minRTTWindowStart.IsZero() {
					m.minRTTWindowStart = now
				}
			}
			m.passiveSamples++
			m.lastPassiveAt = now
		}
		var sampleRetrans float64
		if sample.SegsOut >= minTCPInfoSegs {
			sampleRetrans = float64(sample.TotalRetrans) / float64(sample.SegsOut)
			if sampleRetrans > 1.0 {
				sampleRetrans = 1.0
			}
			prevRetrans := m.decayedRetransRate(now)
			m.retransRate = blendFloat(prevRetrans, sampleRetrans, retransAlpha, m.retransSamples > 0)
			m.retransSamples++
			m.lastRetransAt = now
		}
		if sample.BytesTransferred >= minRateBytes && sample.DeliveryRate > 0 {
			m.deliveryRate = blendFloat(m.deliveryRate, float64(sample.DeliveryRate), ewmaAlpha, !m.lastDeliveryAt.IsZero())
			m.lastDeliveryAt = now
		}
		// ACKs alone cannot establish application success or clear a reset.
		m.updatedAt = now
	}
	apply(s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now))
	if host != "" {
		apply(s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now))
	}
}

// ObserveUDPReply records the first response received from a UDP destination.
// It updates UDP quality only and never clears a TCP circuit breaker.
func (s *Store) ObserveUDPReply(scope Scope, host string, ip netip.Addr, rtt time.Duration) {
	if s == nil {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok || rtt < 0 {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	apply := func(m *metrics) {
		m.expireSignals(now)
		m.udpRTT = blendDuration(m.udpRTT, rtt, ewmaAlpha)
		m.udpSamples++
		m.lastUDPAt = now
		m.udpEvidence.observe(now, true)
		m.recordUDPSuccess(now)
	}
	apply(s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now))
	if host != "" {
		apply(s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now))
	}
}

// ObserveUDPBlackhole records a UDP destination that received sustained retries
// without any reply. It affects UDP ranking only and never trips TCP breakers.
func (s *Store) ObserveUDPBlackhole(scope Scope, host string, ip netip.Addr) {
	if s == nil {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if host != "" {
		hostM := s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now)
		hostM.expireSignals(now)
		hostM.recordUDPFailure(now, 0.35, true)
	} else {
		ipM := s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now)
		ipM.expireSignals(now)
		ipM.recordUDPFailure(now, 0.25, false)
	}
}

// ObserveActiveProbe records a TLS or HTTP result. On a failed repeat, rtt
// is the loss-adjusted mean of the series. An initial failure passes zero.
// Active probe results never extend passive telemetry timestamps, TLS results
// remain strictly host-scoped, and ECONNREFUSED on probe ports (443/80) never
// degrades healthy services running on other ports.
func (s *Store) ObserveActiveProbe(scope Scope, host string, ip netip.Addr, tier ProbeTier, rtt time.Duration, err error) {
	if s == nil {
		return
	}
	ip, ok := normalizeIP(ip)
	if !ok {
		return
	}
	host = NormalizeHost(host)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	if err != nil {
		if isIgnorableError(err) {
			return
		}
		// A failed confirmation can worsen the ranking of a previous success,
		// but must never refresh its lifetime, reduce penalties or reopen a circuit.
		if rtt > 0 && host != "" {
			if m, found := s.hosts.get(hostKey{scope: scope, host: host, ip: ip}, now); found {
				m.expireSignals(now)
				if m.probeTier == tier && rtt > m.probeRTT {
					m.probeRTT = blendDuration(m.probeRTT, rtt, 0.5)
				}
			}
		}
		// ECONNREFUSED only indicates probe port 443/80 is closed; never penalize
		// general business traffic on non-443/80 ports. Only definite L3 network
		// unreachability applies a bounded, deduplicated probe-failure signal.
		if errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
			m := s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now)
			m.expireSignals(now)
			if m.lastProbeFailureAt.IsZero() || now.Sub(m.lastProbeFailureAt) >= probeDedupTTL {
				m.probeFailureRate = math.Min(1.0, m.decayedProbeFailureRate(now)*0.75+0.25)
				m.lastProbeFailureAt = now
				m.updatedAt = now
			}
		}
		return
	}
	if rtt < 0 {
		return
	}
	apply := func(m *metrics, allowRecovery bool) {
		m.expireSignals(now)
		if tier >= m.probeTier || now.Sub(m.probeAt) > 30*time.Second {
			m.probeRTT = blendDuration(m.probeRTT, rtt, 0.5)
			m.probeTier = tier
			m.probeAt = now
		}
		m.probeFailureRate *= 0.5
		m.updatedAt = now
		// A verified TLS handshake after cooldown expiry confirms recovery;
		// plain HTTP never overrides an application-level failure streak.
		if allowRecovery && tier == ProbeTierTLS && m.tcpConsecFailures > 0 && !now.Before(m.tcpCooldownUntil) {
			m.recordTCPSuccess(now)
		}
	}
	if tier == ProbeTierTLS {
		// Verified TLS belongs strictly to the probed SNI host, never IP-wide.
		if host != "" {
			apply(s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now), true)
		}
		return
	}
	if host != "" {
		apply(s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now), false)
	} else {
		apply(s.ips.getOrCreate(ipKey{scope: scope, ip: ip}, now), false)
	}
}

// Assess evaluates the stored quality of (scope, host, ip) for TCP/general use.
func (s *Store) Assess(scope Scope, host string, ip netip.Addr) Assessment {
	return s.assess(scope, host, ip, ProtocolTCP, 0, ProbeTierNone, true)
}

// AssessForProtocol evaluates stored quality for a specific transport protocol.
func (s *Store) AssessForProtocol(scope Scope, host string, ip netip.Addr, proto Protocol) Assessment {
	return s.assess(scope, host, ip, proto, 0, ProbeTierNone, true)
}

// AssessPassive evaluates ONLY fresh data-plane passive observations (ignoring
// active probes), suitable for passive fallback ranking when all active probes
// fail.
func (s *Store) AssessPassive(scope Scope, host string, ip netip.Addr) Assessment {
	return s.assess(scope, host, ip, ProtocolAny, 0, ProbeTierNone, false)
}

// CombineScore merges fresh passive real-traffic telemetry with the current
// active probe measurement into a single latency-equivalent score (lower is
// better). Tier preference (TLS > HTTP) is preserved in Assessment.ProbeTier
// rather than approximated with a flat RTT handicap.
func (s *Store) CombineScore(scope Scope, host string, ip netip.Addr, activeRTT time.Duration, activeTier ProbeTier) Assessment {
	return s.assess(scope, host, ip, ProtocolTCP, activeRTT, activeTier, true)
}

func (s *Store) assess(scope Scope, host string, ip netip.Addr, proto Protocol, activeRTT time.Duration, activeTier ProbeTier, includeStoredProbes bool) Assessment {
	ip, ok := normalizeIP(ip)
	if !ok {
		return Assessment{}
	}
	host = NormalizeHost(host)
	now := time.Now()
	if s != nil {
		now = s.now()
	}

	var ipCopy, hostCopy metrics
	var hasIP, hasHost bool
	if s != nil {
		s.mu.Lock()
		if m, exists := s.ips.get(ipKey{scope: scope, ip: ip}, now); exists {
			ipCopy = *m
			hasIP = true
		}
		if host != "" {
			if m, exists := s.hosts.get(hostKey{scope: scope, host: host, ip: ip}, now); exists {
				hostCopy = *m
				hasHost = true
			}
		}
		s.mu.Unlock()
	}

	if hasIP {
		ipCopy.expireSignals(now)
	}
	if hasHost {
		hostCopy.expireSignals(now)
	}

	hasActive := activeTier != ProbeTierNone && activeRTT >= 0
	if !hasIP && !hasHost && !hasActive {
		return Assessment{}
	}

	// Merge passive RTT & freshness according to protocol.
	var passiveRTT, rttVar, minRTT time.Duration
	var passiveSamples uint32
	var newestPassiveAt time.Time
	considerPassive := func(rtt, rv, mr time.Duration, samples uint32, at time.Time) {
		if samples == 0 || rtt <= 0 || at.IsZero() {
			return
		}
		if passiveRTT > 0 {
			passiveRTT = (passiveRTT + rtt) / 2
		} else {
			passiveRTT = rtt
		}
		if samples > passiveSamples {
			passiveSamples = samples
		}
		if at.After(newestPassiveAt) {
			newestPassiveAt = at
		}
		if rv > rttVar {
			rttVar = rv
		}
		if mr > 0 && (minRTT == 0 || mr < minRTT) {
			minRTT = mr
		}
	}

	history := &hostCopy
	if host == "" {
		history = &ipCopy
	}
	var response responseEstimate
	var transportRTT time.Duration
	var transportAt time.Time
	if proto == ProtocolUDP {
		if hasHost {
			considerPassive(hostCopy.udpRTT, 0, 0, hostCopy.udpSamples, hostCopy.lastUDPAt)
		}
		if hasIP {
			considerPassive(ipCopy.udpRTT, 0, 0, ipCopy.udpSamples, ipCopy.lastUDPAt)
		}
	} else {
		if hasHost {
			considerPassive(hostCopy.passiveRTT, hostCopy.passiveRTTVar, hostCopy.passiveMinRTT, hostCopy.passiveSamples, hostCopy.lastPassiveAt)
		}
		if hasIP {
			considerPassive(ipCopy.passiveRTT, ipCopy.passiveRTTVar, ipCopy.passiveMinRTT, ipCopy.passiveSamples, ipCopy.lastPassiveAt)
		}
		transportRTT, transportAt = passiveRTT, newestPassiveAt
		response = history.firstBytes.estimate(now)
		if response.count > 0 {
			passiveRTT = response.delay
			passiveSamples, newestPassiveAt = response.count, response.at
			// Newer TCP observations gradually replace old first bytes, but
			// frequent sampling of a single socket adds no confidence.
			if transportAt.After(response.at) {
				passiveRTT = blendDuration(transportRTT, response.delay, decayFactor(transportAt.Sub(response.at)))
			}
		}
		if proto == ProtocolAny && passiveSamples == 0 {
			if hasHost {
				considerPassive(hostCopy.udpRTT, 0, 0, hostCopy.udpSamples, hostCopy.lastUDPAt)
			}
			if hasIP {
				considerPassive(ipCopy.udpRTT, 0, 0, ipCopy.udpSamples, ipCopy.lastUDPAt)
			}
		}
	}

	// Path-level TCP_INFO retransmit & delivery rate (with independent decay).
	retransRate := 0.0
	if hasIP {
		if r := ipCopy.decayedRetransRate(now); r > retransRate {
			retransRate = r
		}
	}
	if hasHost {
		if r := hostCopy.decayedRetransRate(now); r > retransRate {
			retransRate = r
		}
	}

	if proto == ProtocolUDP {
		retransRate = 0
	}
	var deliveryRate float64
	hasDeliveryRate := false
	deliveryDecay := 1.0
	if hasHost && !hostCopy.lastDeliveryAt.IsZero() && hostCopy.deliveryRate > 0 {
		deliveryRate = hostCopy.deliveryRate
		hasDeliveryRate = true
		deliveryDecay = decayFactor(now.Sub(hostCopy.lastDeliveryAt))
	} else if hasIP && !ipCopy.lastDeliveryAt.IsZero() && ipCopy.deliveryRate > 0 {
		deliveryRate = ipCopy.deliveryRate
		hasDeliveryRate = true
		deliveryDecay = decayFactor(now.Sub(ipCopy.lastDeliveryAt))
	}

	// Protocol-scoped failure & circuit state.
	consecFailures := uint32(0)
	failureRate := 0.0
	var cooldownUntil time.Time
	mergeFailure := func(consec uint32, rate float64, cooldown time.Time) {
		if consec > consecFailures {
			consecFailures = consec
		}
		if rate > failureRate {
			failureRate = rate
		}
		if cooldown.After(cooldownUntil) {
			cooldownUntil = cooldown
		}
	}
	for _, m := range []*metrics{&ipCopy, &hostCopy} {
		switch proto {
		case ProtocolUDP:
			mergeFailure(m.udpConsecFailures, m.decayedUDPFailureRate(now), m.udpCooldownUntil)
		case ProtocolTCP:
			mergeFailure(m.tcpConsecFailures, m.decayedTCPFailureRate(now), m.tcpCooldownUntil)
		default: // ProtocolAny (passive DNS fallback): TCP failures dominate; UDP failures only if no TCP passive exists.
			mergeFailure(m.tcpConsecFailures, m.decayedTCPFailureRate(now), m.tcpCooldownUntil)
			if response.count == 0 && transportRTT == 0 && m.udpConsecFailures > 0 {
				mergeFailure(m.udpConsecFailures, m.decayedUDPFailureRate(now), m.udpCooldownUntil)
			}
		}
	}

	probeFailureRate := 0.0
	if includeStoredProbes && hasIP {
		probeFailureRate = ipCopy.decayedProbeFailureRate(now)
	}

	// Stored active probe baseline (TLS strictly from hostCopy; skipped in AssessPassive).
	probeRTT := activeRTT
	probeTier := activeTier
	if !hasActive && includeStoredProbes && proto != ProtocolUDP {
		if hasHost && hostCopy.probeTier != ProbeTierNone {
			probeRTT, probeTier = hostCopy.probeRTT, hostCopy.probeTier
		} else if hasIP && ipCopy.probeTier == ProbeTierHTTP {
			probeRTT, probeTier = ipCopy.probeRTT, ipCopy.probeTier
		}
	}

	// Blend passive RTT with active probe RTT using age-decayed passive weight
	// so recovered IPs are never permanently dominated by stale congestion.
	hasPassive := passiveSamples > 0 && passiveRTT > 0
	var baseRTT time.Duration
	switch {
	case hasPassive && probeTier != ProbeTierNone:
		rawW := 0.45 + 0.15*float64(passiveSamples)
		if rawW > 0.85 {
			rawW = 0.85
		}
		w := rawW * decayFactor(now.Sub(newestPassiveAt))
		baseRTT = time.Duration(float64(passiveRTT)*w + float64(probeRTT)*(1-w))
	case hasPassive:
		baseRTT = passiveRTT
	case probeTier != ProbeTierNone:
		baseRTT = probeRTT
	case proto != ProtocolUDP && hasHost && hostCopy.dialRTT > 0:
		baseRTT = hostCopy.dialRTT
	case proto != ProtocolUDP && hasIP && ipCopy.dialRTT > 0:
		baseRTT = ipCopy.dialRTT
	}

	score := baseRTT

	// Jitter penalty (decayed with passive freshness).
	if rttVar > 0 && !transportAt.IsZero() {
		score += time.Duration(float64(rttVar/2) * decayFactor(now.Sub(transportAt)))
	}

	// Retransmit / packet-loss penalty (dominant factor on congested links).
	if retransRate > 0.005 {
		score += time.Duration(retransRate * float64(retransPenaltyScaleMs*time.Millisecond))
	}

	// Bufferbloat / queueing delay penalty.
	if minRTT > 0 && transportRTT > 2*minRTT && !transportAt.IsZero() {
		score += time.Duration(float64((transportRTT-minRTT)/4) * decayFactor(now.Sub(transportAt)))
	}

	// Throughput adjustment (independently aged & decayed).
	if hasDeliveryRate && proto != ProtocolUDP {
		if deliveryRate < lowDeliveryThreshold {
			ratio := (1.0 - deliveryRate/lowDeliveryThreshold) * deliveryDecay
			score += time.Duration(ratio * float64(maxLowRatePenalty))
		} else if deliveryRate >= highDeliveryThreshold {
			bonus := time.Duration(float64(maxHighRateBonus) * deliveryDecay)
			if score > bonus+time.Millisecond {
				score -= bonus
			}
		}
	}

	// Failure & circuit-breaker penalties.
	circuitOpen := consecFailures > 0 && now.Before(cooldownUntil)
	// Use the stronger of the fast failure signal and learned risk.
	// Counting both additively would penalize the same reset twice.
	traffic := history.tcpEvidence.aged(now)
	if proto == ProtocolUDP || (proto == ProtocolAny && traffic.wins+traffic.losses == 0) {
		traffic = history.udpEvidence.aged(now)
	}
	risk := traffic.risk() * float64(150*time.Millisecond)
	if failureRate > 0.05 {
		risk = math.Max(risk, failureRate*float64(300*time.Millisecond))
	}
	var probes evidence
	if includeStoredProbes && proto != ProtocolUDP {
		probes = hostCopy.tlsEvidence.aged(now)
		// A failed 443 probe cannot penalize a working service on another port.
		if probeTier == ProbeTierTLS && !hasPassive {
			risk = math.Max(risk, probes.tlsPenalty())
		}
		probes.wins += traffic.wins
		probes.losses += traffic.losses
	}
	score += time.Duration(risk)
	if probeFailureRate > 0.05 {
		score += time.Duration(probeFailureRate * float64(100*time.Millisecond))
	}
	switch {
	case consecFailures == 1:
		score += 150 * time.Millisecond
	case consecFailures == 2:
		score += 500 * time.Millisecond
	case consecFailures >= 3:
		score += 2000 * time.Millisecond
	}

	degraded := circuitOpen || consecFailures > 0 || retransRate >= degradedRetransRate || failureRate >= 0.35
	healthy := !degraded && (hasPassive || probeTier != ProbeTierNone)
	hasDial := proto != ProtocolUDP && ((hasHost && hostCopy.dialRTT > 0) || (hasIP && ipCopy.dialRTT > 0))
	hasData := hasPassive || probeTier != ProbeTierNone || consecFailures > 0 || failureRate > 0.05 || probeFailureRate > 0.05 || hasDial

	return Assessment{
		probeEvidence:       probes,
		HasData:             hasData,
		HasPassive:          hasPassive,
		RecentFirstBytes:    response.recentPair,
		LastPassiveAt:       newestPassiveAt,
		Healthy:             healthy,
		Degraded:            degraded,
		CircuitOpen:         circuitOpen,
		CooldownUntil:       cooldownUntil,
		EffectiveRTT:        score,
		RetransRate:         retransRate,
		DeliveryRate:        deliveryRate,
		ConsecutiveFailures: consecFailures,
		Samples:             passiveSamples,
		ProbeTier:           probeTier,
	}
}

// SortIPs stably orders ips by TCP/general observed quality for (scope, host).
func (s *Store) SortIPs(scope Scope, host string, ips []netip.Addr) []netip.Addr {
	return s.SortIPsForProtocol(scope, host, ProtocolTCP, ips)
}

// SortIPsForProtocol stably orders ips using quality observations scoped to a
// specific transport protocol (ProtocolTCP or ProtocolUDP).
func (s *Store) SortIPsForProtocol(scope Scope, host string, proto Protocol, ips []netip.Addr) []netip.Addr {
	return s.sortIPsWithScope(func(netip.Addr) Scope { return scope }, host, proto, ips, rankCombined)
}

// SortIPsWithScope stably orders ips when each candidate IP may resolve to a
// different physical outbound scope (e.g. via DefaultInterfaceFinder).
func (s *Store) SortIPsWithScope(scopeFn func(netip.Addr) Scope, host string, proto Protocol, ips []netip.Addr) []netip.Addr {
	return s.sortIPsWithScope(scopeFn, host, proto, ips, rankCombined)
}

// SortIPsPassive stably orders ips using ONLY fresh data-plane passive
// observations (ignoring stored active probes).
func (s *Store) SortIPsPassive(scope Scope, host string, ips []netip.Addr) []netip.Addr {
	return s.sortIPsWithScope(func(netip.Addr) Scope { return scope }, host, ProtocolAny, ips, rankPassive)
}

// SortIPsPassiveWithScope stably orders ips using ONLY fresh data-plane passive
// observations with per-IP physical scope resolution.
func (s *Store) SortIPsPassiveWithScope(scopeFn func(netip.Addr) Scope, host string, ips []netip.Addr) []netip.Addr {
	return s.sortIPsWithScope(scopeFn, host, ProtocolAny, ips, rankPassive)
}

type rankingMode uint8

const (
	rankCombined rankingMode = iota
	rankPassive
	rankCached
)

// SortCachedIPs keeps the original DNS decision until traffic supplies new
// evidence. Retain probe baselines for peers that have not carried traffic.
func (s *Store) SortCachedIPs(scopeFn func(netip.Addr) Scope, host string, ips []netip.Addr) []netip.Addr {
	return s.sortIPsWithScope(scopeFn, host, ProtocolAny, ips, rankCached)
}

func (s *Store) sortIPsWithScope(scopeFn func(netip.Addr) Scope, host string, proto Protocol, ips []netip.Addr, mode rankingMode) []netip.Addr {
	if s == nil || len(ips) <= 1 {
		return ips
	}
	type ranked struct {
		ip         netip.Addr
		tier       int // 0=healthy, 1=unmeasured, 2=degraded, 3=circuit-open
		assessment Assessment
	}
	items := make([]ranked, len(ips))
	anyData := false
	for i, ip := range ips {
		a := s.assess(scopeFn(ip), host, ip, proto, 0, ProbeTierNone, mode != rankPassive)
		tier := 1
		if a.HasData {
			anyData = anyData || mode != rankCached || a.HasPassive || a.ConsecutiveFailures > 0
			switch {
			case a.CircuitOpen:
				tier = 3
			case a.Degraded:
				tier = 2
			case a.Healthy:
				tier = 0
			}
		}
		items[i] = ranked{ip: ip, tier: tier, assessment: a}
	}
	if !anyData {
		return ips
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].tier != items[j].tier {
			return items[i].tier < items[j].tier
		}
		if items[i].tier == 3 {
			if !items[i].assessment.CooldownUntil.Equal(items[j].assessment.CooldownUntil) {
				return items[i].assessment.CooldownUntil.Before(items[j].assessment.CooldownUntil)
			}
		}
		if items[i].tier == 0 || items[i].tier == 2 {
			if items[i].assessment.EffectiveRTT != items[j].assessment.EffectiveRTT {
				return items[i].assessment.EffectiveRTT < items[j].assessment.EffectiveRTT
			}
		}
		return false
	})
	ordered := make([]netip.Addr, len(items))
	for i, item := range items {
		ordered[i] = item.ip
	}
	return ordered
}
