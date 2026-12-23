package outbound

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"time"

	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/ipquality"
	"github.com/metacubex/mihomo/component/loopback"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
	icontext "github.com/metacubex/mihomo/context"
)

type Direct struct {
	*Base
	loopBack *loopback.Detector
}

type DirectOption struct {
	BasicOption
	Name string `proxy:"name"`
}

// DialContext implements C.ProxyAdapter
func (d *Direct) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	return d.DialContextWithOptions(ctx, metadata)
}

// DialContextWithOptions preserves this DIRECT adapter's socket policy while
// allowing a caller such as an IP latency probe to require an eager connection.
func (d *Direct) DialContextWithOptions(ctx context.Context, metadata *C.Metadata, extra ...dialer.Option) (C.Conn, error) {
	ctx = icontext.WithDNSFixedOutbound(ctx, d)
	address := metadata.RemoteAddress()
	checkMetadata := metadata
	if ip := directDestinationIP(ctx, metadata); ip.IsValid() {
		address = net.JoinHostPort(ip.String(), strconv.Itoa(int(metadata.DstPort)))
		checkMetadata = metadata.Clone()
		checkMetadata.DstIP = ip
	}
	if err := d.loopBack.CheckConn(checkMetadata); err != nil {
		return nil, err
	}
	opts := d.DialOptions()
	opts = append(opts, dialer.WithResolver(resolver.DirectHostResolver),
		dialer.WithPreferResolverOrder(!icontext.DNSBootstrap(ctx)))
	qualityHost := directQualityHost(metadata)
	observeQuality := !icontext.DNSBootstrap(ctx) && !ipquality.IsActiveProbeContext(ctx) && resolver.PreferIPOrder(resolver.DirectHostResolver) && !directQualityDisabled(extra)
	if observeQuality {
		opts = append(opts, dialer.WithIPQuality(ipquality.Default, qualityHost))
	}
	opts = append(opts, extra...)
	c, err := dialer.DialContext(ctx, "tcp", address, opts...)
	if err != nil {
		return nil, err
	}
	var targetIP netip.Addr
	var scope ipquality.Scope
	hasTarget := false
	if target, ok := c.(interface {
		DirectQualityTarget() (netip.Addr, ipquality.Scope, bool)
	}); ok {
		targetIP, scope, hasTarget = target.DirectQualityTarget()
	}
	if unwrapped, ok := c.(interface{ UnwrapDirectTargetConn() net.Conn }); ok {
		c = unwrapped.UnwrapDirectTargetConn()
	}
	if observeQuality {
		if !hasTarget {
			targetIP = directRemoteIP(c, checkMetadata.DstIP)
			scope = d.qualityScopeForIP(targetIP)
		}
		if targetIP.IsValid() {
			c = ipquality.WrapTCPConn(c, ipquality.Default, scope, qualityHost, targetIP, time.Now())
		}
	}
	return d.loopBack.NewConn(newSocketConn(c, d)), nil
}

// ListenPacketContext implements C.ProxyAdapter
func (d *Direct) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	if err := d.loopBack.CheckPacketConn(metadata); err != nil {
		return nil, err
	}
	if err := d.ResolveUDP(ctx, metadata); err != nil {
		return nil, err
	}
	packetDialer := dialer.NewDialer(d.DialOptions()...)
	pc, err := packetDialer.ListenPacket(ctx, "udp", "", metadata.AddrPort())
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "ios" {
		// The outbound socket listens on a wildcard address, so it also receives datagrams sent to
		// local addresses such as the TUN address. If it gets the session's source port (macOS picks
		// IPv6 ephemeral ports without checking IPv4 sockets), then once the client closes, packets
		// written back to it reach this socket and get relayed back forever (#3302, #3349).
		// Keep the colliding socket open while listening again, so the kernel cannot reuse the same port.
		if addr, ok := pc.LocalAddr().(interface{ AddrPort() netip.AddrPort }); ok && addr.AddrPort().Port() == metadata.SrcPort {
			conflict := pc
			defer conflict.Close()
			if pc, err = packetDialer.ListenPacket(ctx, "udp", "", metadata.AddrPort()); err != nil {
				return nil, err
			}
		}
	}
	if !icontext.DNSBootstrap(ctx) && !ipquality.IsActiveProbeContext(ctx) && resolver.PreferIPOrder(resolver.DirectHostResolver) {
		pc = ipquality.WrapPacketConn(pc, ipquality.Default, d.qualityScopeForIP, directQualityHost(metadata))
	}
	return d.loopBack.NewPacketConn(NewPacketConn(pc, d)), nil
}

func (d *Direct) ResolveUDP(ctx context.Context, metadata *C.Metadata) error {
	ctx = icontext.WithDNSFixedOutbound(ctx, d)
	if ip := directDestinationIP(ctx, metadata); ip.IsValid() {
		metadata.DstIP = ip
		return nil
	}
	if metadata.Host != "" {
		ip, err := d.resolveIP(ctx, metadata.Host)
		if err != nil {
			return fmt.Errorf("can't resolve ip: %w", err)
		}
		metadata.DstIP = ip
	}
	return nil
}

func directDestinationIP(ctx context.Context, metadata *C.Metadata) netip.Addr {
	if !icontext.DNSBootstrap(ctx) && metadata.InboundDstIP.IsValid() {
		return metadata.InboundDstIP.Unmap()
	}
	// An IP filled in while matching GEOIP rules for a domain-only request is
	// not the client's fixed destination. Resolve that domain through DIRECT's
	// own resolver; literal/internal destinations already have no hostname.
	if metadata.Host == "" && metadata.DstIP.IsValid() && !resolver.IsFakeIP(metadata.DstIP) {
		return metadata.DstIP.Unmap()
	}
	return netip.Addr{}
}

func (d *Direct) resolveIP(ctx context.Context, host string) (netip.Addr, error) {
	r := resolver.DirectHostResolver
	if icontext.DNSBootstrap(ctx) || !resolver.PreferIPOrder(r) {
		return resolveIPWithResolver(ctx, host, d.prefer, r)
	}
	var ips []netip.Addr
	var err error
	switch d.prefer {
	case C.IPv4Only:
		ips, err = resolver.LookupIPv4WithResolver(ctx, host, r)
	case C.IPv6Only:
		ips, err = resolver.LookupIPv6WithResolver(ctx, host, r)
	default:
		ips, err = resolver.LookupIPWithResolver(ctx, host, r)
	}
	if err != nil {
		return netip.Addr{}, err
	}
	if len(ips) == 0 {
		return netip.Addr{}, fmt.Errorf("%w: %s", resolver.ErrIPNotFound, host)
	}
	if len(ips) > 1 {
		ips = ipquality.Default.SortIPsWithScope(d.qualityScopeForIP, host, ipquality.ProtocolUDP, ips)
	}
	// Honor the configured family preference, then take its highest-ranked IP.
	// Unlike TCP, a UDP socket has no handshake with which to race candidates.
	wantIPv6 := d.prefer == C.IPv6Prefer || d.prefer == C.IPv6Only
	for _, ip := range ips {
		if ip.Is6() == wantIPv6 {
			return ip, nil
		}
	}
	return ips[0], nil
}

func (d *Direct) qualityScopeForIP(ip netip.Addr) ipquality.Scope {
	return dialer.QualityScopeForIP(d.iface, d.rmark, ip)
}

func directQualityHost(metadata *C.Metadata) string {
	if metadata == nil {
		return ""
	}
	if metadata.Host != "" {
		return metadata.Host
	}
	return metadata.SniffHost
}

func directRemoteIP(c net.Conn, fallback netip.Addr) netip.Addr {
	if c != nil && c.RemoteAddr() != nil {
		switch addr := c.RemoteAddr().(type) {
		case *net.TCPAddr:
			if ip, ok := netip.AddrFromSlice(addr.IP); ok {
				return ip.Unmap()
			}
		default:
			if ap, err := netip.ParseAddrPort(addr.String()); err == nil {
				return ap.Addr().Unmap()
			}
		}
	}
	return fallback.Unmap()
}

func directQualityDisabled(extra []dialer.Option) bool {
	return len(extra) > 0 && dialer.IsIPQualityDisabled(extra...)
}

func (d *Direct) IsL3Protocol(metadata *C.Metadata) bool {
	return true // tell DNSDialer don't send domain to DialContext, avoid lookback to DefaultResolver
}

func NewDirectWithOption(option DirectOption) *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:         option.Name,
			Type:         C.Direct,
			ProviderName: option.ProviderName,
			UDP:          true,
			TFO:          option.TFO,
			MPTCP:        option.MPTCP,
			Interface:    option.Interface,
			RoutingMark:  option.RoutingMark,
			Prefer:       option.IPVersion,
		}),
		loopBack: loopback.NewDetector(),
	}
}

func NewDirect() *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:   "DIRECT",
			Type:   C.Direct,
			UDP:    true,
			Prefer: C.DualStack,
		}),
		loopBack: loopback.NewDetector(),
	}
}

func NewCompatible() *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:   "COMPATIBLE",
			Type:   C.Compatible,
			UDP:    true,
			Prefer: C.DualStack,
		}),
		loopBack: loopback.NewDetector(),
	}
}
