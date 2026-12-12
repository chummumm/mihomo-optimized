package tunnel

import (
	"encoding/json"
	"net/netip"
	"testing"

	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/tunnel/statistic"
)

type destinationTestConn struct {
	C.Conn
	ip     netip.Addr
	source C.DestinationIPSource
}

func (c destinationTestConn) TCPDestination() (netip.Addr, C.DestinationIPSource) {
	return c.ip, c.source
}
func (destinationTestConn) RemoteDestination() string { return "192.0.2.100" }
func (destinationTestConn) Chains() C.Chain           { return C.Chain{"selected", "group"} }
func (destinationTestConn) ProviderChains() C.Chain   { return nil }

func TestDirectDestinationSnapshot(t *testing.T) {
	old := resolver.DefaultHostMapper
	resolver.DefaultHostMapper = directDestinationMapper{}
	t.Cleanup(func() { resolver.DefaultHostMapper = old })
	for _, tc := range []struct {
		source          C.DestinationIPSource
		ip, want, label string
	}{
		{C.DestinationSocket, "::ffff:203.0.113.2", "203.0.113.2", "socket"},
		{C.DestinationProxy, "2001:db8::1", "2001:db8::1", "proxy"},
		{C.DestinationRemote, "", "", "remote"},
		{C.DestinationSocket, "198.18.0.1", "", "unknown"},
		{C.DestinationSocket, "0.0.0.0", "", "unknown"},
		{"", "", "", "unknown"},
	} {
		ip, _ := netip.ParseAddr(tc.ip)
		c := destinationTestConn{ip: ip, source: tc.source}
		route := &C.Metadata{Host: "original.example", SniffHost: "sniffed.example", DstPort: 443,
			DstIP: netip.MustParseAddr("192.0.2.3"), DstGeoIP: []string{"old"}, DstIPASN: "old"}
		manager := &statistic.Manager{}
		tracked := route.Clone()
		setTCPDestination(tracked, c)
		statistic.NewTCPTracker(c, manager, tracked, nil, 11, 17, true)
		wire, err := json.Marshal(manager.Snapshot().Connections[0].Metadata)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(wire, &m); err != nil {
			t.Fatal(err)
		}
		if m["destinationIP"] != tc.want || m["destinationIPSource"] != tc.label || m["remoteDestination"] != "192.0.2.100" ||
			m["host"] != route.Host || m["sniffHost"] != route.SniffHost || m["destinationGeoIP"] != nil || m["destinationIPASN"] != "" {
			t.Fatalf("unexpected snapshot for %+v: %s", tc, wire)
		}
		if route.RemoteDst != "" || route.DstIPSource != "" || route.DstIP.String() != "192.0.2.3" || route.DstIPASN != "old" {
			t.Fatalf("changed routing metadata: %+v", route)
		}
	}
}

func TestProxyTargetRemotePreservesOnlyUnmodifiedClientIP(t *testing.T) {
	original := netip.MustParseAddr("192.0.2.13")
	for _, tc := range []struct {
		ip         netip.Addr
		overridden bool
		source     C.DestinationIPSource
	}{
		{original, false, C.DestinationClient},
		{original, true, C.DestinationRemote},
		{netip.Addr{}, true, C.DestinationRemote},
		{netip.MustParseAddr("203.0.113.5"), false, C.DestinationRemote},
	} {
		m := &C.Metadata{Host: "mapped.example", DNSMode: C.DNSMapping, InboundDstIP: original, DstIP: tc.ip, DestinationOverride: tc.overridden}
		setTCPDestination(m, destinationTestConn{source: C.DestinationRemote})
		if m.DstIPSource != tc.source || (tc.source == C.DestinationClient && m.DstIP != original) ||
			(tc.source == C.DestinationRemote && m.DstIP.IsValid()) {
			t.Fatalf("unexpected destination for %+v: %+v", tc, m)
		}
	}
}

func TestProxyTargetUDPFirstMappingSnapshot(t *testing.T) {
	route := &C.Metadata{Host: "first.example", NetWork: C.UDP, DstPort: 443, DNSMode: C.DNSFakeIP}
	dial := route.Clone()
	dial.DstIP = netip.MustParseAddr("2001:db8::8")
	tracked := route.Clone()
	setConnectionDestination(tracked, dial.DstIP, C.DestinationUDP)
	sender := newPacketSender()
	defer sender.Close()
	original := &C.Metadata{DstIP: netip.MustParseAddr("198.18.0.1")}
	sender.AddMapping(original, dial)
	dial.DstIP = netip.MustParseAddr("203.0.113.16")
	sender.AddMapping(&C.Metadata{DstIP: netip.MustParseAddr("198.18.0.2")}, dial)
	if tracked.DstIP.String() != "2001:db8::8" || tracked.DstIPSource != C.DestinationUDP ||
		tracked.Host != route.Host || route.DstIP.IsValid() || sender.RestoreReadFrom(tracked.DstIP) != original.DstIP {
		t.Fatalf("first UDP target or NAT mapping lost: %+v", tracked)
	}
}
