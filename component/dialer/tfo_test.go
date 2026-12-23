package dialer

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestTCPDialTFOConcurrentFirstWrite(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	local, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	remote, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	c := &tfoConn{ctx: ctx, cancel: cancel, dialed: make(chan struct{}), dialFn: func(ctx context.Context, p []byte) (net.Conn, error) {
		calls.Add(1)
		_, err := local.Write(p)
		return local, err
	}}
	defer c.Close()
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, p := range []string{"a", "b"} {
		go func(p string) { <-start; _, err := c.Write([]byte(p)); done <- err }(p)
	}
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("dial count = %d", calls.Load())
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	remote.SetReadDeadline(time.Now().Add(time.Second))
	data, err := io.ReadAll(remote)
	if err != nil || (string(data) != "ab" && string(data) != "ba") {
		t.Fatalf("received %q, err=%v", data, err)
	}
}
