package ipquality

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/metacubex/mihomo/common/net/packet"
	"github.com/metacubex/sing/common/network"
)

const (
	periodicSampleInterval = 15 * time.Second
	periodicSampleMinBytes = 64 * 1024

	maxTrackedUDPPeers = 8
	udpBlackholeDelay  = 1500 * time.Millisecond
	udpBlackholeMinPkt = 3
)

type tcpInfoBaseline struct {
	initialized     bool
	prevSegsOut     uint32
	prevRetrans     uint32
	prevKernelBytes uint64
	hasKernelBytes  bool
	prevUserBytes   uint64
}

// computeTCPInfoDelta converts cumulative kernel counters into an interval
// delta using separate kernel and userspace byte baselines and wrap-safe
// uint32 arithmetic. Returns ok=false when a repeated sample saw no new traffic.
func computeTCPInfoDelta(base *tcpInfoBaseline, cur TCPInfoSample, userTotal uint64) (TCPInfoSample, bool) {
	delta := cur
	if base.initialized {
		delta.SegsOut = cur.SegsOut - base.prevSegsOut
		delta.TotalRetrans = cur.TotalRetrans - base.prevRetrans
	}
	if cur.HasKernelBytes {
		if base.hasKernelBytes && cur.BytesTransferred >= base.prevKernelBytes {
			delta.BytesTransferred = cur.BytesTransferred - base.prevKernelBytes
		} else if !base.hasKernelBytes {
			delta.BytesTransferred = cur.BytesTransferred
		} else {
			delta.BytesTransferred = 0
		}
		base.prevKernelBytes = cur.BytesTransferred
		base.hasKernelBytes = true
	} else {
		if userTotal >= base.prevUserBytes {
			delta.BytesTransferred = userTotal - base.prevUserBytes
		} else {
			delta.BytesTransferred = 0
		}
	}
	base.prevUserBytes = userTotal
	wasInit := base.initialized
	base.prevSegsOut = cur.SegsOut
	base.prevRetrans = cur.TotalRetrans
	base.initialized = true

	if wasInit && delta.SegsOut == 0 && delta.BytesTransferred == 0 {
		return TCPInfoSample{}, false
	}
	return delta, true
}

type tcpQualityConn struct {
	net.Conn
	store    *Store
	scope    Scope
	host     string
	ip       netip.Addr
	dialedAt time.Time

	firstWriteStarted atomic.Int64 // unix nano, 0 until first Write starts
	firstWriteDone    atomic.Bool
	firstReadDone     atomic.Bool
	localHalfClosed   atomic.Bool
	localClosed       atomic.Bool
	outcomeRecorded   atomic.Bool

	totalBytes      atomic.Uint64
	lastSampleBytes atomic.Uint64
	lastSampleAt    atomic.Int64

	sampleMu     sync.Mutex
	baseline     tcpInfoBaseline
	closedSample bool
}

type syscallTCPQualityConn struct {
	*tcpQualityConn
	sc syscall.Conn
}

func (c *syscallTCPQualityConn) SyscallConn() (syscall.RawConn, error) {
	return c.sc.SyscallConn()
}

// tcpQualityCounterConn sits outside tcpQualityConn so sing/common/bufio.Copy
// attaches our byte counter via ReadCounter/WriteCounter, runs CopyExtendedOnce
// through tcpQualityConn for the first read/write (without bypassing via
// syscall.Conn splice or syscall ReadWaiter), and then unwraps down to the raw
// socket for zero-copy splice while still invoking onBytes for periodic sampling.
type tcpQualityCounterConn struct {
	net.Conn
	inner *tcpQualityConn
}

type syscallTCPQualityCounterConn struct {
	*tcpQualityCounterConn
	sc syscall.Conn
}

func (c *syscallTCPQualityCounterConn) SyscallConn() (syscall.RawConn, error) {
	return c.sc.SyscallConn()
}

func (c *tcpQualityCounterConn) Upstream() any {
	return c.Conn
}

func (c *tcpQualityCounterConn) UnwrapReader() (io.Reader, []network.CountFunc) {
	return c.Conn, []network.CountFunc{c.inner.onBytes}
}

func (c *tcpQualityCounterConn) UnwrapWriter() (io.Writer, []network.CountFunc) {
	return c.Conn, []network.CountFunc{c.inner.onBytes}
}

// Direct callers count here. sing removes this outer layer and uses the
// counter callbacks instead, including during CopyExtendedOnce.
func (c *tcpQualityCounterConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.inner.onBytes(int64(n))
	return n, err
}
func (c *tcpQualityCounterConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.inner.onBytes(int64(n))
	return n, err
}

func (c *tcpQualityCounterConn) CloseWrite() error {
	return c.inner.CloseWrite()
}

func (c *tcpQualityCounterConn) Close() error {
	return c.inner.Close()
}

// WrapTCPConn wraps an established DIRECT TCP connection with passive quality
// telemetry (first-byte TTFB, hard early reset detection, and periodic plus
// on-close kernel TCP_INFO). Preserves syscall.Conn when present, prevents
// sing/bufio.Copy from bypassing the first read/write via splice or syscall
// ReadWaiter, and restores zero-copy splice immediately after the initial exchange.
func WrapTCPConn(c net.Conn, store *Store, scope Scope, host string, ip netip.Addr, dialedAt time.Time) net.Conn {
	if c == nil || store == nil {
		return c
	}
	ip, ok := normalizeIP(ip)
	if !ok {
		return c
	}
	if dialedAt.IsZero() {
		dialedAt = time.Now()
	}
	inner := &tcpQualityConn{
		Conn:     c,
		store:    store,
		scope:    scope,
		host:     NormalizeHost(host),
		ip:       ip,
		dialedAt: dialedAt,
	}
	inner.lastSampleAt.Store(dialedAt.UnixNano())
	var mid net.Conn = inner
	if sc, ok := c.(syscall.Conn); ok {
		mid = &syscallTCPQualityConn{tcpQualityConn: inner, sc: sc}
		return &syscallTCPQualityCounterConn{
			tcpQualityCounterConn: &tcpQualityCounterConn{Conn: mid, inner: inner},
			sc:                    sc,
		}
	}
	return &tcpQualityCounterConn{Conn: mid, inner: inner}
}

func (c *tcpQualityConn) Upstream() any {
	return c.Conn
}

func (c *tcpQualityConn) ReaderReplaceable() bool {
	return c.firstReadDone.Load()
}

func (c *tcpQualityConn) WriterReplaceable() bool {
	return c.firstWriteDone.Load()
}

func (c *tcpQualityConn) ReaderPossiblyReplaceable() bool {
	return !c.firstReadDone.Load()
}

func (c *tcpQualityConn) WriterPossiblyReplaceable() bool {
	return !c.firstWriteDone.Load()
}

// Prevent sing/bufio.CopyExtendedOnce from bypassing Read() via
// createSyscallReadWaiter before the first response byte has been observed.
// Once firstReadDone is true, ReaderReplaceable() unwraps directly to c.Conn.
func (c *tcpQualityConn) CreateReadWaiter() (network.ReadWaiter, bool) {
	return nil, false
}

func (c *tcpQualityConn) CloseWrite() error {
	c.localHalfClosed.Store(true)
	if wc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		err := wc.CloseWrite()
		if err != nil {
			c.localHalfClosed.Store(false)
		}
		return err
	}
	return c.Close()
}

func (c *tcpQualityConn) onBytes(n int64) {
	if n <= 0 {
		return
	}
	total := c.totalBytes.Add(uint64(n))
	c.maybeSamplePeriodic(total)
}

func (c *tcpQualityConn) Write(p []byte) (int, error) {
	if len(p) > 0 && c.firstWriteStarted.Load() == 0 {
		c.firstWriteStarted.CompareAndSwap(0, time.Now().UnixNano())
	}
	// Check whether an underlying lazy dialer (e.g. TFO) has not dialed yet;
	// if that first Write fails, the dialer itself records ObserveDialFailure.
	lazyDial := false
	if early, ok := c.Conn.(interface{ NeedHandshake() bool }); ok && early.NeedHandshake() {
		lazyDial = true
	}
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.firstWriteDone.Store(true)
	}
	if err != nil && !lazyDial && !c.firstReadDone.Load() && !c.localClosed.Load() && !c.localHalfClosed.Load() && isHardTransportReset(err) {
		if c.outcomeRecorded.CompareAndSwap(false, true) {
			c.store.ObserveEarlyFailure(c.scope, c.host, c.ip, err)
		}
	}
	return n, err
}

func (c *tcpQualityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.firstReadDone.Store(true)
		if c.outcomeRecorded.CompareAndSwap(false, true) {
			now := time.Now()
			start := c.dialedAt
			if written := c.firstWriteStarted.Load(); written > 0 {
				if writeTime := time.Unix(0, written); writeTime.After(start) && !writeTime.After(now) {
					start = writeTime
				}
			}
			ttfb := now.Sub(start)
			if ttfb < 0 {
				ttfb = 0
			}
			c.store.ObserveFirstByte(c.scope, c.host, c.ip, ttfb)
		}
		return n, err
	}
	if err != nil && !c.firstReadDone.Load() && !c.localClosed.Load() && !c.localHalfClosed.Load() && c.firstWriteStarted.Load() != 0 {
		if isHardTransportReset(err) {
			if c.outcomeRecorded.CompareAndSwap(false, true) {
				c.store.ObserveEarlyFailure(c.scope, c.host, c.ip, err)
			}
		} else if errors.Is(err, io.EOF) {
			if c.outcomeRecorded.CompareAndSwap(false, true) {
				c.store.ObserveEarlyEOF(c.scope, c.host, c.ip)
			}
		}
	}
	return n, err
}

func (c *tcpQualityConn) Close() error {
	c.localClosed.Store(true)
	c.sampleNow(true)
	return c.Conn.Close()
}

func (c *tcpQualityConn) maybeSamplePeriodic(totalBytes uint64) {
	if last := c.lastSampleBytes.Load(); totalBytes <= last || totalBytes-last < periodicSampleMinBytes {
		return
	}
	now := time.Now().UnixNano()
	prev := c.lastSampleAt.Load()
	if now-prev < int64(periodicSampleInterval) {
		return
	}
	if !c.lastSampleAt.CompareAndSwap(prev, now) {
		return
	}
	c.lastSampleBytes.Store(totalBytes)
	c.sampleNow(false)
}

func (c *tcpQualityConn) sampleNow(final bool) {
	c.sampleMu.Lock()
	defer c.sampleMu.Unlock()
	if c.closedSample {
		return
	}
	if final {
		c.closedSample = true
	}
	sample, ok := SampleTCPInfo(c.Conn)
	if !ok {
		return
	}
	delta, valid := computeTCPInfoDelta(&c.baseline, sample, c.totalBytes.Load())
	if !valid {
		return
	}
	c.store.ObserveTCPInfo(c.scope, c.host, c.ip, delta)
}

// Only classify genuine remote transport resets/aborts/timeouts as hard early
// failures. Local SetReadDeadline teardowns (os.ErrDeadlineExceeded) and clean
// half-close FINs are handled separately so healthy peers are never tripped.
func isHardTransportReset(err error) bool {
	if err == nil || isIgnorableError(err) {
		return false
	}
	return errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ETIMEDOUT)
}

type udpPeerState struct {
	registered time.Time
	pending    int
	firstSent  time.Time
	lastSent   time.Time
	packets    uint32
	replied    bool
}

type udpQualityPacketConn struct {
	packet.EnhancePacketConn
	store   *Store
	scopeFn func(netip.Addr) Scope
	host    string

	mu     sync.Mutex
	peers  map[netip.AddrPort]*udpPeerState
	closed bool
}

type syscallUDPQualityPacketConn struct {
	*udpQualityPacketConn
	sc syscall.Conn
}

func (c *syscallUDPQualityPacketConn) SyscallConn() (syscall.RawConn, error) {
	return c.sc.SyscallConn()
}

// WrapPacketConn wraps a DIRECT UDP PacketConn while preserving the underlying
// *net.UDPConn WaitReadFrom fast path (enhanceUDPConn). Peers are tracked by
// AddrPort, pre-registered before WriteTo so fast replies never race peer
// registration, and require sustained retries over udpBlackholeDelay before
// reporting a UDP blackhole.
func WrapPacketConn(pc net.PacketConn, store *Store, scopeFn func(netip.Addr) Scope, host string) packet.EnhancePacketConn {
	epc := packet.NewEnhancePacketConn(pc)
	if pc == nil || store == nil {
		return epc
	}
	if scopeFn == nil {
		scopeFn = func(netip.Addr) Scope { return Scope{} }
	}
	wrapped := &udpQualityPacketConn{
		EnhancePacketConn: epc,
		store:             store,
		scopeFn:           scopeFn,
		host:              NormalizeHost(host),
		peers:             make(map[netip.AddrPort]*udpPeerState),
	}
	if sc, ok := pc.(syscall.Conn); ok {
		return &syscallUDPQualityPacketConn{udpQualityPacketConn: wrapped, sc: sc}
	}
	return wrapped
}

func (c *udpQualityPacketConn) Upstream() any {
	return c.EnhancePacketConn
}

func (c *udpQualityPacketConn) ReaderReplaceable() bool {
	return false
}

func (c *udpQualityPacketConn) WriterReplaceable() bool {
	return false
}

func (c *udpQualityPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	ap, hasPeer := udpAddrPort(addr)
	var peer *udpPeerState
	var sent time.Time
	if hasPeer && len(p) > 0 {
		sent = time.Now()
		c.mu.Lock()
		if !c.closed {
			peer = c.peers[ap]
			if peer == nil && len(c.peers) < maxTrackedUDPPeers {
				peer = &udpPeerState{registered: sent}
				c.peers[ap] = peer
			}
			if peer != nil {
				peer.pending++
			}
		}
		c.mu.Unlock()
	}
	n, err := c.EnhancePacketConn.WriteTo(p, addr)
	if peer != nil {
		c.mu.Lock()
		peer.pending--
		if !peer.replied && !c.closed {
			if err == nil && n > 0 {
				if peer.firstSent.IsZero() || sent.Before(peer.firstSent) {
					peer.firstSent = sent
				}
				if sent.After(peer.lastSent) {
					peer.lastSent = sent
				}
				peer.packets++
			} else if peer.packets == 0 && peer.pending == 0 {
				delete(c.peers, ap)
			}
		}
		c.mu.Unlock()
	}
	return n, err
}

func (c *udpQualityPacketConn) observeReply(addr net.Addr) {
	ap, ok := udpAddrPort(addr)
	if !ok {
		return
	}
	var rtt time.Duration
	observed := false
	c.mu.Lock()
	if peer := c.peers[ap]; peer != nil && !peer.replied {
		peer.replied = true
		start := peer.firstSent
		if start.IsZero() {
			start = peer.registered
		}
		rtt = time.Since(start)
		if rtt < 0 {
			rtt = 0
		}
		observed = true
	}
	c.mu.Unlock()
	if observed {
		c.store.ObserveUDPReply(c.scopeFn(ap.Addr()), c.host, ap.Addr(), rtt)
	}
}

func (c *udpQualityPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.EnhancePacketConn.ReadFrom(p)
	if err == nil && n > 0 {
		c.observeReply(addr)
	}
	return n, addr, err
}

func (c *udpQualityPacketConn) WaitReadFrom() (data []byte, put func(), addr net.Addr, err error) {
	data, put, addr, err = c.EnhancePacketConn.WaitReadFrom()
	if err == nil && len(data) > 0 {
		c.observeReply(addr)
	}
	return data, put, addr, err
}

func (c *udpQualityPacketConn) Close() error {
	var blackholes []netip.Addr
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		for ap, peer := range c.peers {
			// Require sustained retries spanning >= udpBlackholeDelay, not a
			// short one-way burst followed by NAT idle expiry.
			if !peer.replied && peer.packets >= udpBlackholeMinPkt && peer.lastSent.Sub(peer.firstSent) >= udpBlackholeDelay {
				blackholes = append(blackholes, ap.Addr())
			}
		}
		c.peers = nil
	}
	c.mu.Unlock()
	for _, ip := range blackholes {
		c.store.ObserveUDPBlackhole(c.scopeFn(ip), c.host, ip)
	}
	return c.EnhancePacketConn.Close()
}

func udpAddrPort(addr net.Addr) (netip.AddrPort, bool) {
	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok || udpAddr == nil {
		return netip.AddrPort{}, false
	}
	ap := udpAddr.AddrPort()
	ip, valid := normalizeIP(ap.Addr())
	if !valid || ap.Port() == 0 {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip, ap.Port()), true
}
