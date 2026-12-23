package dns

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	D "github.com/miekg/dns"
)

func TestDNSProbeReplacementWaitsForCanceledSocketToExit(t *testing.T) {
	pool := newDNSProbePool(1, time.Second)
	defer pool.Close()
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var firstActive, overlapped atomic.Bool
	first, err := pool.submit(context.Background(), "old-mode", func(ctx context.Context) (time.Duration, error) {
		firstActive.Store(true)
		defer firstActive.Store(false)
		close(started)
		<-ctx.Done()
		close(canceled)
		// Simulate a socket taking time to complete cancellation cleanup.
		<-release
		return 0, ctx.Err()
	}, func(time.Duration, error) { t.Error("released old waiter received a result") })
	if err != nil {
		t.Fatal(err)
	}
	<-started
	first.Release()
	<-canceled
	results := make(chan error, 1)
	second, err := pool.submit(context.Background(), "next-mode", func(context.Context) (time.Duration, error) {
		overlapped.Store(firstActive.Load())
		return time.Millisecond, nil
	}, func(_ time.Duration, err error) { results <- err })
	if err != nil {
		close(release)
		t.Fatalf("canceled admission was not available to the next mode: %v", err)
	}
	defer second.Release()
	select {
	case <-results:
		close(release)
		t.Fatal("replacement started before the canceled worker released its socket")
	default:
	}
	close(release)
	select {
	case err := <-results:
		if err != nil || overlapped.Load() {
			t.Fatalf("probe replacement exceeded actual concurrency: overlap=%v error=%v", overlapped.Load(), err)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement did not start after old work exited")
	}
}

func TestDNSProbeExpiredBeforeStartingIsNotUnreachable(t *testing.T) {
	pool := newDNSProbePool(1, time.Second)
	defer pool.Close()
	started, release := make(chan struct{}), make(chan struct{})
	first, err := pool.submit(context.Background(), "retiring", func(ctx context.Context) (time.Duration, error) {
		close(started)
		<-ctx.Done()
		<-release
		return 0, ctx.Err()
	}, func(time.Duration, error) {})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	first.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var calls atomic.Int32
	results := make(chan error, 1)
	_, err = pool.submit(ctx, "expires-while-retiring", func(context.Context) (time.Duration, error) {
		calls.Add(1)
		return 0, context.DeadlineExceeded
	}, func(_ time.Duration, err error) { results <- err })
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	<-ctx.Done()
	close(release)
	select {
	case err := <-results:
		if !errors.Is(err, errDNSProbeNotStarted) || errors.Is(err, context.DeadlineExceeded) || calls.Load() != 0 {
			t.Fatalf("unstarted probe became a network timeout: calls=%d error=%v", calls.Load(), err)
		}
		measurements := &dualStackMeasurements{rtts: make(map[netip.Addr]time.Duration)}
		query := new(D.Msg).SetQuestion("unstarted.example.", D.TypeA)
		answer := speedCheckTestReply(t, query, "unstarted.example. 60 IN A 192.0.2.1")
		measurements.observeTiered(netip.MustParseAddr("192.0.2.1"), 0, 0, err)
		if measurements.unreachable(query, answer) {
			t.Fatal("unstarted probe can suppress a valid family")
		}
	case <-time.After(time.Second):
		t.Fatal("expired queued probe did not finish")
	}
}

func TestSpeedCheckBudgetChargesRunningConfirmation(t *testing.T) {
	checker := speedCheckTestChecker(t, 100*time.Millisecond, 2)
	checker.compareAll = false
	query := new(D.Msg).SetQuestion("budget.example.", D.TypeA)
	answer := selectionTestAnswer(query, "", "192.0.2.1", "192.0.2.2")
	var attempts atomic.Int32
	release := make(chan struct{})
	defer close(release)
	checker.probe = func(ctx context.Context, ip netip.Addr, _ speedCheckMode) (time.Duration, error) {
		if ip == netip.MustParseAddr("192.0.2.2") {
			return 70 * time.Millisecond, nil
		}
		if attempts.Add(1) == 1 {
			return 50 * time.Millisecond, nil
		}
		// The callback cannot deliver its error before the exchange returns.
		<-ctx.Done()
		<-release
		return 0, ctx.Err()
	}
	ctx := withDNSEarlyResponse(context.Background(), func(*D.Msg) bool { return true })
	got, _, err := checker.Exchange(ctx, []dnsClient{speedCheckTestClient{message: answer}}, query)
	if err != nil {
		t.Fatal(err)
	}
	if ips := msgToIP(got); attempts.Load() != 2 || len(ips) != 1 || ips[0].String() != "192.0.2.2" {
		t.Fatalf("attempts=%d, ips=%v", attempts.Load(), ips)
	}
}

func TestSpeedCheckConfirmationExpiryOnlyChargesStartedWork(t *testing.T) {
	for _, tc := range []struct {
		name              string
		started, canceled bool
		want              int
	}{
		{"queued", false, false, 1},
		{"canceled", true, true, 1},
		{"running", true, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := speedCheckTestChecker(t, time.Second, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stages := newSpeedCheckStages(ctx, checker, "expiry.example", nil)
			candidate := speedCheckCandidate{ip: netip.MustParseAddr("192.0.2.1")}
			key := candidate.endpointKey()
			stages.candidates[key] = candidate
			stages.attempts[1] = speedCheckAttempt{candidate: candidate}
			stages.record(speedCheckAttemptResult{id: 1, rtt: time.Millisecond})
			task := &dnsProbeTask{key: "repeat", cancel: func() {}, waiters: map[uint64]dnsProbeDeliver{2: nil}}
			task.started.Store(tc.started)
			checker.pool.tasks[task.key] = task
			stages.attempts[2] = speedCheckAttempt{candidate: candidate, confirm: true, ticket: &dnsProbeTicket{checker.pool, task, 2}}
			if tc.canceled {
				cancel()
			}
			stages.expire(time.Now(), true)
			if n := stages.samples[key].count; n != tc.want {
				t.Fatalf("samples=%d, want %d", n, tc.want)
			}
		})
	}
}

func TestSpeedCheckDeadlineKeepsCompletedConfirmation(t *testing.T) {
	checker := speedCheckTestChecker(t, time.Second, 1)
	stages := newSpeedCheckStages(context.Background(), checker, "completed.example", nil)
	c := speedCheckCandidate{ip: netip.MustParseAddr("192.0.2.1")}
	key := c.endpointKey()
	stages.candidates[key] = c
	stages.attempts[1] = speedCheckAttempt{candidate: c}
	stages.record(speedCheckAttemptResult{id: 1, rtt: time.Millisecond})
	// Hold delivery after the worker publishes its success but before the
	// exchange can read the result from the channel.
	published := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	ticket, err := checker.pool.submit(context.Background(), "", func(context.Context) (time.Duration, error) {
		return 3 * time.Millisecond, nil
	}, func(rtt time.Duration, err error) {
		close(published)
		<-release
		stages.results <- speedCheckAttemptResult{id: 2, rtt: rtt, err: err}
	})
	if err != nil {
		t.Fatal(err)
	}
	stages.attempts[2] = speedCheckAttempt{candidate: c, confirm: true, ticket: ticket}
	<-published
	stages.expire(time.Now(), true)
	if score := stages.scores[key].score; score != 2*time.Millisecond {
		t.Fatalf("completed repeat produced score %v", score)
	}
}
