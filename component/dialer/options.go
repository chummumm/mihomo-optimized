package dialer

import (
	"context"
	"net"
	"net/netip"

	"github.com/metacubex/mihomo/common/atomic"
	"github.com/metacubex/mihomo/component/ipquality"
	"github.com/metacubex/mihomo/component/resolver"
)

var (
	DefaultInterface   = atomic.NewTypedValue[string]("")
	DefaultRoutingMark = atomic.NewInt32(0)

	DefaultInterfaceFinder = atomic.NewTypedValue[InterfaceFinder](nil)
)

type InterfaceFinder interface {
	FindInterfaceName(destination netip.Addr) string
}

type NetDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

type NetDialerFunc func(ctx context.Context, network, address string) (net.Conn, error)

func (f NetDialerFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

type option struct {
	interfaceName       string
	fallbackBind        bool
	addrReuse           bool
	routingMark         int
	network             int
	prefer              int
	tfo                 bool
	mpTcp               bool
	resolver            resolver.Resolver
	netDialer           NetDialer
	preferResolverOrder bool
	defaultInterface    *string
	defaultRoutingMark  *int
	qualityStore        *ipquality.Store
	qualityHost         string
	qualitySet          bool
}

type Option func(opt *option)

// WithDefaults selects the candidate configuration's socket defaults without
// changing the live runtime. Explicit per-node options still take precedence.
func WithDefaults(interfaceName string, routingMark int) Option {
	return func(opt *option) {
		opt.defaultInterface, opt.defaultRoutingMark = &interfaceName, &routingMark
	}
}

func (o option) interfaceDefault() string {
	if o.defaultInterface != nil {
		return *o.defaultInterface
	}
	return DefaultInterface.Load()
}

func (o option) routingMarkDefault() int {
	if o.defaultRoutingMark != nil {
		return *o.defaultRoutingMark
	}
	return int(DefaultRoutingMark.Load())
}

func WithInterface(name string) Option {
	return func(opt *option) {
		opt.interfaceName = name
	}
}

func WithFallbackBind(fallback bool) Option {
	return func(opt *option) {
		opt.fallbackBind = fallback
	}
}

func WithAddrReuse(reuse bool) Option {
	return func(opt *option) {
		opt.addrReuse = reuse
	}
}

func WithRoutingMark(mark int) Option {
	return func(opt *option) {
		opt.routingMark = mark
	}
}

func WithResolver(r resolver.Resolver) Option {
	return func(opt *option) {
		opt.resolver = r
	}
}

// WithPreferResolverOrder lets a DIRECT connection retain DNS optimization's
// address order. A resolver without an active preference keeps normal dialing.
func WithPreferResolverOrder(prefer bool) Option {
	return func(opt *option) {
		opt.preferResolverOrder = prefer
	}
}

// WithIPQuality attaches a real-traffic IP quality store to DIRECT dials.
// Passing a nil store explicitly disables quality observation (for probes).
func WithIPQuality(store *ipquality.Store, host string) Option {
	return func(opt *option) {
		opt.qualityStore = store
		opt.qualityHost = host
		opt.qualitySet = true
	}
}

// IsIPQualityDisabled reports whether options explicitly disabled IP quality
// observation via WithIPQuality(nil, "").
func IsIPQualityDisabled(options ...Option) bool {
	opt := applyOptions(options...)
	return opt.qualitySet && opt.qualityStore == nil
}

func (o option) qualityScopeForIP(ip netip.Addr) ipquality.Scope {
	iface := o.interfaceName
	if iface == "" {
		iface = o.interfaceDefault()
	}
	if iface == "" && ip.IsValid() {
		if finder := DefaultInterfaceFinder.Load(); finder != nil {
			iface = finder.FindInterfaceName(ip.Unmap())
		}
	}
	mark := o.routingMark
	if mark == 0 {
		mark = o.routingMarkDefault()
	}
	return ipquality.Scope{Interface: iface, RoutingMark: mark}
}

// QualityScopeForIP computes the normalized physical outbound scope for an IP
// using explicit interface/mark overrides, global defaults, and dynamic
// DefaultInterfaceFinder lookup.
func QualityScopeForIP(interfaceName string, routingMark int, ip netip.Addr) ipquality.Scope {
	if interfaceName == "" {
		interfaceName = DefaultInterface.Load()
	}
	if interfaceName == "" && ip.IsValid() {
		if finder := DefaultInterfaceFinder.Load(); finder != nil {
			interfaceName = finder.FindInterfaceName(ip.Unmap())
		}
	}
	if routingMark == 0 {
		routingMark = int(DefaultRoutingMark.Load())
	}
	return ipquality.Scope{Interface: interfaceName, RoutingMark: routingMark}
}

func WithPreferIPv4() Option {
	return func(opt *option) {
		opt.prefer = 4
	}
}

func WithPreferIPv6() Option {
	return func(opt *option) {
		opt.prefer = 6
	}
}

func WithOnlySingleStack(isIPv4 bool) Option {
	return func(opt *option) {
		if isIPv4 {
			opt.network = 4
		} else {
			opt.network = 6
		}
	}
}

func WithTFO(tfo bool) Option {
	return func(opt *option) {
		opt.tfo = tfo
	}
}

func WithMPTCP(mpTcp bool) Option {
	return func(opt *option) {
		opt.mpTcp = mpTcp
	}
}

func WithNetDialer(netDialer NetDialer) Option {
	return func(opt *option) {
		opt.netDialer = netDialer
	}
}

func WithOption(o option) Option {
	return func(opt *option) {
		*opt = o
	}
}

func WithOptions(options ...Option) Option {
	return func(opt *option) {
		for _, o := range options {
			o(opt)
		}
	}
}

func IsZeroOptions(opts []Option) bool {
	return applyOptions(opts...) == option{}
}

func applyOptions(options ...Option) option {
	opt := option{}
	for _, o := range options {
		o(&opt)
	}
	return opt
}
