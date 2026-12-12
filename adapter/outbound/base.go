package outbound

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"syscall"

	N "github.com/metacubex/mihomo/common/net"
	"github.com/metacubex/mihomo/common/utils"
	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/lanpreconnect"
	"github.com/metacubex/mihomo/component/proxydialer"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/log"

	"github.com/gofrs/uuid/v5"
)

type ProxyAdapter interface {
	C.ProxyAdapter
	DialOptions() []dialer.Option
	ResolveUDP(ctx context.Context, metadata *C.Metadata) error
}

type Base struct {
	name             string
	addr             string
	tp               C.AdapterType
	pdName           string
	udp              bool
	xudp             bool
	tfo              bool
	mpTcp            bool
	iface            string
	rmark            int
	prefer           C.DNSPrefer
	dialer           C.Dialer
	id               uuid.UUID
	dnsStatsIdentity string
}

type BaseOption struct {
	Name         string
	Addr         string
	Type         C.AdapterType
	ProviderName string
	UDP          bool
	XUDP         bool
	TFO          bool
	MPTCP        bool
	Interface    string
	RoutingMark  int
	Prefer       C.DNSPrefer
}

func NewBase(opt BaseOption) *Base {
	return &Base{
		name:             opt.Name,
		addr:             opt.Addr,
		tp:               opt.Type,
		pdName:           opt.ProviderName,
		udp:              opt.UDP,
		xudp:             opt.XUDP,
		tfo:              opt.TFO,
		mpTcp:            opt.MPTCP,
		iface:            opt.Interface,
		rmark:            opt.RoutingMark,
		prefer:           opt.Prefer,
		id:               utils.NewUUIDV4(),
		dnsStatsIdentity: directDNSStatsIdentity(opt),
	}
}

// Name implements C.ProxyAdapter
func (b *Base) Name() string {
	return b.name
}

// Id implements C.ProxyAdapter
func (b *Base) Id() string {
	return b.id.String()
}

// Type implements C.ProxyAdapter
func (b *Base) Type() C.AdapterType {
	return b.tp
}

func (b *Base) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	return nil, C.ErrNotSupport
}

// ListenPacketContext implements C.ProxyAdapter
func (b *Base) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	return nil, C.ErrNotSupport
}

// SupportUOT implements C.ProxyAdapter
func (b *Base) SupportUOT() bool {
	return false
}

// SupportUDP implements C.ProxyAdapter
func (b *Base) SupportUDP() bool {
	return b.udp
}

// ProxyInfo implements C.ProxyAdapter
func (b *Base) ProxyInfo() (info C.ProxyInfo) {
	info.XUDP = b.xudp
	info.TFO = b.tfo
	info.MPTCP = b.mpTcp
	info.SMUX = false
	info.Interface = b.iface
	info.RoutingMark = b.rmark
	info.ProviderName = b.pdName
	return
}

// IsL3Protocol implements C.ProxyAdapter
func (b *Base) IsL3Protocol(metadata *C.Metadata) bool {
	return false
}

// MarshalJSON implements C.ProxyAdapter
func (b *Base) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{
		"type": b.Type().String(),
		"id":   b.Id(),
	})
}

// Addr implements C.ProxyAdapter
func (b *Base) Addr() string {
	return b.addr
}

// Unwrap implements C.ProxyAdapter
func (b *Base) Unwrap(metadata *C.Metadata, touch bool) C.Proxy {
	return nil
}

// DialOptions return []dialer.Option from struct
func (b *Base) DialOptions() (opts []dialer.Option) {
	if b.iface != "" {
		opts = append(opts, dialer.WithInterface(b.iface))
	}

	if b.rmark != 0 {
		opts = append(opts, dialer.WithRoutingMark(b.rmark))
	}

	switch b.prefer {
	case C.IPv4Only:
		opts = append(opts, dialer.WithOnlySingleStack(true))
	case C.IPv6Only:
		opts = append(opts, dialer.WithOnlySingleStack(false))
	case C.IPv4Prefer:
		opts = append(opts, dialer.WithPreferIPv4())
	case C.IPv6Prefer:
		opts = append(opts, dialer.WithPreferIPv6())
	default:
	}

	if b.tfo {
		opts = append(opts, dialer.WithTFO(true))
	}

	if b.mpTcp {
		opts = append(opts, dialer.WithMPTCP(true))
	}

	return opts
}

func (b *Base) ResolveUDP(ctx context.Context, metadata *C.Metadata) error {
	if !metadata.Resolved() {
		ip, err := resolveIPWithResolver(ctx, metadata.Host, b.prefer, resolver.DefaultResolver)
		if err != nil {
			return fmt.Errorf("can't resolve ip: %w", err)
		}
		metadata.DstIP = ip
	}
	return nil
}

func (b *Base) Close() error {
	return nil
}

type BasicOption struct {
	TFO         bool        `proxy:"tfo,omitempty"`
	MPTCP       bool        `proxy:"mptcp,omitempty"`
	Interface   string      `proxy:"interface-name,omitempty"`
	RoutingMark int         `proxy:"routing-mark,omitempty"`
	IPVersion   C.DNSPrefer `proxy:"ip-version,omitempty"`
	DialerProxy string      `proxy:"dialer-proxy,omitempty"` // don't apply this option into groups, but can set a group name in a proxy

	//
	// The following parameters are used internally, assign value by the structure decoder are disallowed
	//
	DialerForAPI C.Dialer `proxy:"-"` // the dialer used for API usage has higher priority than all the above configurations.
	// Factory injection preserves each protocol's socket options while replacing
	// only the transport resolver or an explicitly resolved local proxy chain.
	DialerFactoryForAPI func([]dialer.Option) C.Dialer `proxy:"-"`
	TunnelForAPI        C.Tunnel                       `proxy:"-"`
	ProviderName        string                         `proxy:"-"`
}

func (b *BasicOption) NewDialer(opts []dialer.Option) C.Dialer {
	if b.DialerFactoryForAPI != nil {
		return b.DialerFactoryForAPI(opts)
	}
	cDialer := b.DialerForAPI
	if cDialer == nil {
		if b.DialerProxy != "" {
			cDialer = proxydialer.NewByName(b.DialerProxy, b.NewTunnel())
		} else {
			cDialer = dialer.NewDialer(opts...)
		}
	}
	return cDialer
}

func (b *BasicOption) NewTunnel() C.Tunnel {
	return b.TunnelForAPI
}

type conn struct {
	N.ExtendedConn
	targetIP     netip.Addr
	targetSource C.DestinationIPSource
	chain        C.Chain
	pdChain      C.Chain
	adapterAddr  string
	localDNS     bool
}

// LocalDNS identifies the terminal adapter that created this connection.
// Groups append their chain later without changing who handles its traffic.
func (c *conn) LocalDNS() bool { return c.localDNS }

// TCPDestination is the business destination of this stream. Stop at the first
// outbound wrapper, even for an unknown target: a nested dialer serves another hop.
func (c *conn) TCPDestination() (netip.Addr, C.DestinationIPSource) {
	if c.targetSource == C.DestinationSocket {
		// A lazy socket may only acquire its peer after the initial write.
		var peer C.Metadata
		_ = peer.SetRemoteAddr(c.RemoteAddr())
		return peer.DstIP, c.targetSource
	}
	return c.targetIP, c.targetSource
}

func (c *conn) RemoteDestination() string {
	if remoteAddr := c.RemoteAddr(); remoteAddr != nil {
		m := C.Metadata{}
		if err := m.SetRemoteAddr(remoteAddr); err == nil {
			if m.Valid() {
				return m.String()
			}
		}
	}
	host, _, _ := net.SplitHostPort(c.adapterAddr)
	return host
}

// Chains implements C.Connection
func (c *conn) Chains() C.Chain {
	return c.chain
}

// ProviderChains implements C.Connection
func (c *conn) ProviderChains() C.Chain {
	return c.pdChain
}

// AppendToChains implements C.Connection
func (c *conn) AppendToChains(a C.ProxyAdapter) {
	c.chain = append(c.chain, a.Name())
	c.pdChain = append(c.pdChain, a.ProxyInfo().ProviderName)
}

func (c *conn) Upstream() any {
	return c.ExtendedConn
}

func (c *conn) WriterReplaceable() bool {
	return true
}

func (c *conn) ReaderReplaceable() bool {
	return true
}

func (c *conn) AddRef(ref any) {
	c.ExtendedConn = N.NewRefConn(c.ExtendedConn, ref) // add ref for autoCloseProxyAdapter
}

// ipstackConn is a common experimental API interface implemented by:
// *mipstack.TCPConn, *mipstack.UDPConn, *mipstack.IPConn
// it's also implemented by our gVisor fork
type ipstackConn interface {
	ReadWithBuffer(getBuffer func(sizeHint int) []byte) (int, error)
}

func NewConn(c net.Conn, a C.ProxyAdapter) C.Conn {
	return newConn(c, a)
}

// Only use this for sockets whose peer is the target itself (DIRECT or
// a TCP socket inside an IP tunnel), never a proxy's transport socket.
func newSocketConn(c net.Conn, a C.ProxyAdapter) C.Conn {
	cc := newConn(c, a)
	cc.targetSource = C.DestinationSocket
	return cc
}

// Capture the address passed to the protocol before its metadata is discarded.
// A hostname takes precedence over an IP looked up solely for rule matching.
func newProxyConn(c net.Conn, a C.ProxyAdapter, target *C.Metadata) C.Conn {
	cc := newConn(c, a)
	if target.Host != "" {
		cc.targetSource = C.DestinationRemote
	} else {
		cc.targetIP, cc.targetSource = target.DstIP, C.DestinationProxy
	}
	return cc
}

func newConn(c net.Conn, a C.ProxyAdapter) *conn {
	switch c.(type) {
	case syscall.Conn: // exclusion system conn like *net.TCPConn
		break
	case ipstackConn: // exclusion *mipstack.TCPConn
		break
	default:
		c = N.NewDeadlineConn(c) // most conn from outbound can't handle readDeadline correctly
	}
	cc := &conn{ExtendedConn: N.NewExtendedConn(c), adapterAddr: a.Addr(), localDNS: a.Type() == C.Dns}
	cc.AppendToChains(a)
	return cc
}

type packetConn struct {
	N.EnhancePacketConn
	chain       C.Chain
	pdChain     C.Chain
	adapterName string
	connID      string
	adapterAddr string
	resolveUDP  func(ctx context.Context, metadata *C.Metadata) error
	observeLAN  lanpreconnect.Preparer
	localDNS    bool
}

func (c *packetConn) LocalDNS() bool { return c.localDNS }

func (c *packetConn) WriteTo(payload []byte, destination net.Addr) (int, error) {
	if c.observeLAN != nil {
		if address, ok := destination.(*net.UDPAddr); ok {
			lanpreconnect.Default.Observe(c.observeLAN, address.AddrPort().Addr())
		}
	}
	return c.EnhancePacketConn.WriteTo(payload, destination)
}

func (c *packetConn) ResolveUDP(ctx context.Context, metadata *C.Metadata) error {
	return c.resolveUDP(ctx, metadata)
}

func (c *packetConn) RemoteDestination() string {
	host, _, _ := net.SplitHostPort(c.adapterAddr)
	return host
}

// Chains implements C.Connection
func (c *packetConn) Chains() C.Chain {
	return c.chain
}

// ProviderChains implements C.Connection
func (c *packetConn) ProviderChains() C.Chain {
	return c.pdChain
}

// AppendToChains implements C.Connection
func (c *packetConn) AppendToChains(a C.ProxyAdapter) {
	c.chain = append(c.chain, a.Name())
	c.pdChain = append(c.pdChain, a.ProxyInfo().ProviderName)
}

func (c *packetConn) LocalAddr() net.Addr {
	lAddr := c.EnhancePacketConn.LocalAddr()
	return N.NewCustomAddr(c.adapterName, c.connID, lAddr) // make quic-go's connMultiplexer happy
}

func (c *packetConn) Upstream() any {
	return c.EnhancePacketConn
}

func (c *packetConn) WriterReplaceable() bool {
	return c.observeLAN == nil
}

func (c *packetConn) ReaderReplaceable() bool {
	return true
}

func (c *packetConn) AddRef(ref any) {
	c.EnhancePacketConn = N.NewRefPacketConn(c.EnhancePacketConn, ref) // add ref for autoCloseProxyAdapter
}

func NewPacketConn(pc net.PacketConn, a ProxyAdapter) C.PacketConn {
	epc := N.NewEnhancePacketConn(pc)
	switch pc.(type) {
	case syscall.Conn: // exclusion system conn like *net.UDPConn
		break
	case ipstackConn: // exclusion *mipstack.UDPConn
		break
	default:
		epc = N.NewDeadlineEnhancePacketConn(epc) // most conn from outbound can't handle readDeadline correctly
	}
	cpc := &packetConn{EnhancePacketConn: epc, adapterName: a.Name(), connID: utils.NewUUIDV4().String(), adapterAddr: a.Addr(), resolveUDP: a.ResolveUDP, localDNS: a.Type() == C.Dns}
	cpc.AppendToChains(a)
	return cpc
}

func newLANPacketConn(ctx context.Context, pc net.PacketConn, a ProxyAdapter, preparer lanpreconnect.Preparer) C.PacketConn {
	cpc := NewPacketConn(pc, a).(*packetConn)
	if lanpreconnect.Selected(ctx, preparer) {
		cpc.observeLAN = preparer
	}
	return cpc
}

// Observe only concrete destination addresses at the L3 dial boundary. A
// hostname resolved only for rule matching is not a preconnection hint.
func observeLANDial(ctx context.Context, preparer lanpreconnect.Preparer, address netip.Addr) {
	lanpreconnect.Observe(ctx, preparer, address)
}

type AddRef interface {
	AddRef(ref any)
}

type autoCloseProxyAdapter struct {
	ProxyAdapter
	closeOnce        sync.Once
	closeErr         error
	dnsStatsIdentity string
}

func (p *autoCloseProxyAdapter) UnderlyingProxyAdapter() C.ProxyAdapter { return p.ProxyAdapter }

func (p *autoCloseProxyAdapter) DialContext(ctx context.Context, metadata *C.Metadata) (_ C.Conn, err error) {
	c, err := p.ProxyAdapter.DialContext(ctx, metadata)
	if err != nil {
		return nil, err
	}
	if c, ok := c.(AddRef); ok {
		c.AddRef(p)
	}
	return c, nil
}

func (p *autoCloseProxyAdapter) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (_ C.PacketConn, err error) {
	pc, err := p.ProxyAdapter.ListenPacketContext(ctx, metadata)
	if err != nil {
		return nil, err
	}
	if pc, ok := pc.(AddRef); ok {
		pc.AddRef(p)
	}
	return pc, nil
}

func (p *autoCloseProxyAdapter) Close() error {
	p.closeOnce.Do(func() {
		log.Debugln("Closing outdated proxy [%s]", p.Name())
		runtime.SetFinalizer(p, nil)
		p.closeErr = p.ProxyAdapter.Close()
	})
	return p.closeErr
}

func NewAutoCloseProxyAdapter(adapter ProxyAdapter) ProxyAdapter {
	return newAutoCloseProxyAdapter(adapter)
}

func newAutoCloseProxyAdapter(adapter ProxyAdapter) *autoCloseProxyAdapter {
	proxy := &autoCloseProxyAdapter{
		ProxyAdapter: adapter,
	}
	if source, ok := adapter.(interface{ DNSStatsIdentity() string }); ok {
		proxy.dnsStatsIdentity = source.DNSStatsIdentity()
	}
	// auto close ProxyAdapter
	runtime.SetFinalizer(proxy, (*autoCloseProxyAdapter).Close)
	return proxy
}
