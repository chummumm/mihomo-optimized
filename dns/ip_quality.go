package dns

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/metacubex/mihomo/common/contextutils"
	"github.com/metacubex/mihomo/component/ca"

	"github.com/metacubex/tls"
)

// An address is judged by whether it can actually serve the queried name, not
// by whether something on the path answers a packet. One probe opens the same
// connection a client is about to open and stops where application data would
// begin:
//
//	TCP connect -> ClientHello with the real SNI -> certificate -> Finished
//
// A refused or reset connection, an ICMP echo and a bare SYN-ACK are not
// successes: middleboxes, closed ports and overloaded edges all produce them,
// usually faster than a healthy server can finish a handshake.
const (
	tlsProbePort   uint16 = 443
	plainProbePort uint16 = 80
)

type speedCheckConnect func(context.Context) (net.Conn, error)
type speedCheckMeasure func(context.Context, speedCheckMode, speedCheckConnect) (time.Duration, error)

// probeHost returns the name to present to the server. Labels which cannot
// appear in a real SNI or Host value are never put on the wire.
func probeHost(qname string) (string, bool) {
	host := strings.ToLower(strings.TrimSuffix(qname, "."))
	if host == "" || len(host) > 253 || net.ParseIP(host) != nil {
		return "", false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return "", false
		}
	}
	return host, true
}

func measureIPQuality(ctx context.Context, mode speedCheckMode, connect speedCheckConnect) (time.Duration, error) {
	if ctx.Err() != nil {
		return 0, errDNSProbeNotStarted
	}
	host, ok := probeHost(mode.serverName)
	if !ok {
		return 0, errDNSProbeNotStarted
	}
	started := time.Now()
	conn, err := connect(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, err
	}
	defer conn.Close()
	// A deadline in the past interrupts blocked I/O when the last waiter leaves.
	stop := contextutils.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if mode.method == probeMethodHTTP {
		err = requestPlainHTTP(conn, host)
	} else {
		err = completeTLSHandshake(ctx, conn, host)
	}
	elapsed := time.Since(started)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	return elapsed, nil
}

func completeTLSHandshake(ctx context.Context, conn net.Conn, host string) error {
	config, err := ca.GetTLSConfig(ca.Option{TLSConfig: &tls.Config{
		ServerName:             host,
		NextProtos:             []string{"h2", "http/1.1"},
		SessionTicketsDisabled: true,
	}})
	if err != nil {
		return err
	}
	return tls.Client(conn, config).HandshakeContext(ctx)
}

func requestPlainHTTP(conn net.Conn, host string) error {
	if _, err := io.WriteString(conn, "HEAD / HTTP/1.1\r\nHost: "+host+"\r\nUser-Agent: Mozilla/5.0\r\nAccept: */*\r\nConnection: close\r\n\r\n"); err != nil {
		return err
	}
	line, err := bufio.NewReaderSize(conn, 1024).ReadSlice('\n')
	if err != nil {
		return err
	}
	version, rest, ok := strings.Cut(string(line), " ")
	code, _, hasReason := strings.Cut(rest, " ")
	n, err := strconv.Atoi(code)
	if !ok || (version != "HTTP/1.1" && version != "HTTP/1.0") || !hasReason || len(code) != 3 || err != nil || n < 100 || n >= 600 {
		return errors.New("port 80 did not answer with HTTP")
	}
	return nil
}
