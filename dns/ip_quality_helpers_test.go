package dns

import (
	"context"
	"time"
)

// Resolver tests use synthetic outbounds whose connections carry no server.
// They cover pools, caches and lifetimes; the real handshake has its own tests.
func testConnectOnly(ctx context.Context, _ speedCheckMode, connect speedCheckConnect) (time.Duration, error) {
	started := time.Now()
	conn, err := connect(ctx)
	if err != nil {
		return 0, err
	}
	_ = conn.Close()
	return time.Since(started), nil
}

const (
	comparisonAdaptive = "adaptive"
	comparisonFull     = "full-comparison"
)
