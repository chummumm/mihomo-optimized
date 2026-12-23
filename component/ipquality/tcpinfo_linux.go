//go:build linux

package ipquality

import (
	"net"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// SampleTCPInfo reads Linux kernel TCP_INFO metrics from an open TCP socket.
// Returns (sample, true) only when the socket exposes meaningful TCP telemetry.
func SampleTCPInfo(c net.Conn) (TCPInfoSample, bool) {
	sc := unwrapSyscallConn(c)
	if sc == nil {
		return TCPInfoSample{}, false
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return TCPInfoSample{}, false
	}
	var info *unix.TCPInfo
	var sockErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		info, sockErr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	}); ctrlErr != nil || sockErr != nil || info == nil {
		return TCPInfoSample{}, false
	}
	segsOut := info.Data_segs_out
	if segsOut == 0 {
		segsOut = info.Segs_out
	}
	bytesTransferred := info.Bytes_acked + info.Bytes_received
	hasKernelBytes := bytesTransferred > 0
	if info.Rtt == 0 && segsOut == 0 && !hasKernelBytes {
		return TCPInfoSample{}, false
	}
	sample := TCPInfoSample{
		RTT:              time.Duration(info.Rtt) * time.Microsecond,
		RTTVar:           time.Duration(info.Rttvar) * time.Microsecond,
		MinRTT:           time.Duration(info.Min_rtt) * time.Microsecond,
		SegsOut:          segsOut,
		TotalRetrans:     info.Total_retrans,
		Lost:             info.Lost,
		BytesTransferred: bytesTransferred,
		HasKernelBytes:   hasKernelBytes,
		DeliveryRate:     info.Delivery_rate,
	}
	return sample, true
}

func unwrapSyscallConn(c net.Conn) syscall.Conn {
	var cur any = c
	for depth := 0; depth < 8 && cur != nil; depth++ {
		if sc, ok := cur.(syscall.Conn); ok {
			return sc
		}
		up, ok := cur.(interface{ Upstream() any })
		if !ok {
			return nil
		}
		cur = up.Upstream()
	}
	return nil
}
