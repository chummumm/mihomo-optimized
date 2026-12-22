package sing_tun

import (
	"errors"
	"testing"
	"time"

	tun "github.com/metacubex/sing-tun"
	"golang.org/x/sys/windows"
)

// Both the standalone core and the desktop client go through this policy.
func TestDesktopAndStandaloneWindowsTunShareUpstreamAttemptTiming(t *testing.T) {
	type attempt struct {
		cost time.Duration
		err  error
	}
	unknownFailure := errors.New("driver initialization failed")
	for _, test := range []struct {
		name     string
		attempts []attempt
		wantErr  error
	}{
		{name: "immediate success", attempts: []attempt{{}}},
		{name: "slow success", attempts: []attempt{{cost: 4 * time.Second}}},
		{name: "fast name conflict", attempts: []attempt{{err: windows.ERROR_ALREADY_EXISTS}}, wantErr: windows.ERROR_ALREADY_EXISTS},
		{name: "fast transient does not retry", attempts: []attempt{{err: windows.ERROR_BUSY}}, wantErr: windows.ERROR_BUSY},
		{name: "fast permission failure", attempts: []attempt{{err: windows.ERROR_ACCESS_DENIED}}, wantErr: windows.ERROR_ACCESS_DENIED},
		{name: "below one second", attempts: []attempt{{cost: time.Second - time.Nanosecond, err: unknownFailure}}, wantErr: unknownFailure},
		{name: "one second name conflict then success", attempts: []attempt{{cost: time.Second, err: windows.ERROR_ALREADY_EXISTS}, {}}},
		{name: "slow unknown error then success", attempts: []attempt{{cost: time.Second, err: unknownFailure}, {}}},
		{
			name: "at most three slow attempts",
			attempts: []attempt{
				{cost: time.Second, err: unknownFailure},
				{cost: time.Second, err: unknownFailure},
				{cost: time.Second, err: windows.ERROR_ALREADY_EXISTS},
			},
			wantErr: windows.ERROR_ALREADY_EXISTS,
		},
		{
			name: "no total time budget",
			attempts: []attempt{
				{cost: 4 * time.Second, err: unknownFailure},
				{cost: 4 * time.Second, err: unknownFailure},
				{},
			},
		},
		{
			name: "each attempt measures its own elapsed time",
			attempts: []attempt{
				{cost: time.Second, err: unknownFailure},
				{cost: time.Second - time.Nanosecond, err: windows.ERROR_BUSY},
			},
			wantErr: windows.ERROR_BUSY,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := time.Unix(1, 0)
			calls := 0
			result := &tun.NativeTun{}
			device, err := createWindowsTun(tun.Options{Name: "Mihomo"}, func(options tun.Options) (tun.Tun, error) {
				if options.Name != "Mihomo" {
					t.Fatalf("a retry changed the requested alias: %q", options.Name)
				}
				if calls >= len(test.attempts) {
					t.Fatalf("unexpected retry after attempt %d", calls)
				}
				outcome := test.attempts[calls]
				calls++
				current = current.Add(outcome.cost)
				if outcome.err != nil {
					return nil, outcome.err
				}
				return result, nil
			}, func() time.Time { return current })
			if calls != len(test.attempts) || !errors.Is(err, test.wantErr) {
				t.Fatalf("attempts=%d want=%d err=%v want=%v", calls, len(test.attempts), err, test.wantErr)
			}
			if test.wantErr == nil && device != result {
				t.Fatal("successful creation lost its returned device")
			}
			if test.wantErr != nil && device != nil {
				t.Fatal("failed creation returned a device")
			}
		})
	}
}
