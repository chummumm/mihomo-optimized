package dialer

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/metacubex/mihomo/component/ipquality"
	"github.com/metacubex/tfo-go"
)

var DisableTFO = false

type tfoConn struct {
	mu          sync.Mutex
	start       sync.Once
	dialErr     error
	conn        net.Conn
	closed      bool
	dialed      chan struct{}
	cancel      context.CancelFunc
	ctx         context.Context
	dialFn      func(ctx context.Context, earlyData []byte) (net.Conn, error)
	onDial      func(rtt time.Duration, err error)
	targetIP    netip.Addr
	targetScope ipquality.Scope
	hasTarget   bool
}

func (c *tfoConn) getConn() net.Conn {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	return conn
}

func (c *tfoConn) DirectQualityTarget() (netip.Addr, ipquality.Scope, bool) {
	return c.targetIP, c.targetScope, c.hasTarget
}

// The first writer owns early data. Concurrent writers wait for publication
// and then send their own payload on the same socket. Close never waits on start.
func (c *tfoConn) connect(data []byte) {
	started := time.Now()
	conn, err := c.dialFn(c.ctx, data)
	c.mu.Lock()
	if c.closed {
		err = net.ErrClosed
	}
	if err == nil {
		c.conn = conn
	}
	c.dialErr = err
	close(c.dialed)
	c.mu.Unlock()
	if err != nil && conn != nil {
		_ = conn.Close()
	}
	if c.onDial != nil {
		c.onDial(time.Since(started), err)
	}
}

func (c *tfoConn) ready() (net.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, net.ErrClosed
	}
	return c.conn, c.dialErr
}

func (c *tfoConn) Read(b []byte) (int, error) {
	conn, err := c.ready()
	if err == nil && conn == nil {
		select {
		case <-c.dialed:
		case <-c.ctx.Done():
		}
		conn, err = c.ready()
		if err == nil && conn == nil {
			return 0, c.ctx.Err()
		}
	}
	if err != nil {
		return 0, err
	}
	return conn.Read(b)
}

func (c *tfoConn) Write(b []byte) (int, error) {
	conn, err := c.ready()
	if err != nil {
		return 0, err
	}
	if conn == nil {
		first := false
		c.start.Do(func() { first = true; c.connect(b) })
		conn, err = c.ready()
		if err != nil {
			return 0, err
		}
		if first {
			return len(b), nil
		}
	}
	return conn.Write(b)
}

func (c *tfoConn) CloseWrite() error {
	conn, err := c.ready()
	if err != nil {
		return err
	}
	if wc, ok := conn.(interface{ CloseWrite() error }); ok {
		return wc.CloseWrite()
	}
	return c.Close()
}

func (c *tfoConn) Close() error {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.mu.Unlock()
	c.cancel()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

func (c *tfoConn) LocalAddr() net.Addr {
	if conn := c.getConn(); conn != nil {
		return conn.LocalAddr()
	}
	return &net.TCPAddr{}
}

func (c *tfoConn) RemoteAddr() net.Addr {
	if conn := c.getConn(); conn != nil {
		return conn.RemoteAddr()
	}
	return &net.TCPAddr{}
}

func (c *tfoConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *tfoConn) SetReadDeadline(t time.Time) error {
	if conn := c.getConn(); conn != nil {
		return conn.SetReadDeadline(t)
	}
	return nil
}

func (c *tfoConn) SetWriteDeadline(t time.Time) error {
	if conn := c.getConn(); conn != nil {
		return conn.SetWriteDeadline(t)
	}
	return nil
}

func (c *tfoConn) Upstream() any {
	if conn := c.getConn(); conn != nil {
		return conn
	}
	return nil
}

func (c *tfoConn) NeedAdditionalReadDeadline() bool {
	return c.getConn() == nil
}

func (c *tfoConn) NeedHandshake() bool {
	return c.getConn() == nil
}

func (c *tfoConn) ReaderReplaceable() bool {
	return c.getConn() != nil
}

func (c *tfoConn) WriterReplaceable() bool {
	return c.getConn() != nil
}

func dialTFO(ctx context.Context, netDialer net.Dialer, network, address string, targetIP netip.Addr, scope ipquality.Scope, hasTarget bool, onDial func(time.Duration, error)) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(context.Background(), DefaultTCPTimeout)
	d := tfo.Dialer{Dialer: netDialer, DisableTFO: false}
	return &tfoConn{
		dialed: make(chan struct{}),
		cancel: cancel,
		ctx:    dialCtx,
		dialFn: func(ctx context.Context, earlyData []byte) (net.Conn, error) {
			return d.DialContext(ctx, network, address, earlyData)
		},
		onDial:      onDial,
		targetIP:    targetIP,
		targetScope: scope,
		hasTarget:   hasTarget,
	}, nil
}
