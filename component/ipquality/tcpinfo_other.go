//go:build !linux

package ipquality

import "net"

// SampleTCPInfo is a no-op on platforms without Linux TCP_INFO support;
// first-byte TTFB, early failure detection, and dial telemetry remain active.
func SampleTCPInfo(net.Conn) (TCPInfoSample, bool) {
	return TCPInfoSample{}, false
}
