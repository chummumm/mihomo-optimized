package tun

import (
	"errors"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/metacubex/sing-tun/internal/wintun"
	"golang.org/x/sys/windows"
)

type failingAdapter struct {
	closed         int
	readAfterClose int
	err            error
}

func (a *failingAdapter) StartSession(uint32) (wintun.Session, error) {
	return wintun.Session{}, a.err
}
func (a *failingAdapter) Close() error { a.closed++; return nil }
func (a *failingAdapter) LUID() uint64 {
	if a.closed != 0 {
		a.readAfterClose++
	}
	return 123
}

func legacyProductIdentity(name string) windowsAdapterIdentity {
	guid := *generateLegacyGUIDByDeviceName(name)
	return windowsAdapterIdentity{
		// A valid product instance need not use our guessed PnP spelling.
		InstanceID:   `SWD\Wintun\decorated-` + guid.String(),
		GUID:         guid,
		Name:         name,
		TunnelType:   legacyWindowsTunnelType,
		FriendlyName: legacyWindowsTunnelType + " Tunnel",
		HardwareIDs:  []string{"Wintun"},
		ClassGUID:    windowsNetworkClass,
		StatusKnown:  true,
	}
}

// replaceWindowsAdapterCalls leaves New itself in place and only takes the driver away.
func replaceWindowsAdapterCalls(t *testing.T, create func(Options) (windowsAdapter, error), open func(string) (windowsAdapter, error)) {
	t.Helper()
	originalMigrate, originalCreate, originalOpen := migrateLegacyWindowsAdapter, createWindowsAdapter, openWindowsAdapter
	t.Cleanup(func() {
		migrateLegacyWindowsAdapter, createWindowsAdapter, openWindowsAdapter = originalMigrate, originalCreate, originalOpen
	})
	migrateLegacyWindowsAdapter = func(string) error { return nil }
	createWindowsAdapter, openWindowsAdapter = create, open
}

func TestDesktopDeviceNameCheckOnlyRefusesOtherAdapters(t *testing.T) {
	name := "utun"
	current, legacy := *generateGUIDByDeviceName(name), *generateLegacyGUIDByDeviceName(name)
	if current == legacy || legacy == *generateLegacyGUIDByDeviceName(name + "other") {
		t.Fatal("the namespace of older versions must stay separate and stable")
	}
	foreign := windows.GUID{Data1: 1}
	for _, test := range []struct {
		name string
		rows []windowsInterfaceIdentity
		ok   bool
	}{
		{"free name", []windowsInterfaceIdentity{{Alias: "Ethernet", GUID: foreign}}, true},
		// This is what the ordinary core has always reused, so the desktop must too:
		// left by a crash, or created by another program built on the same library.
		{"shared device", []windowsInterfaceIdentity{{Alias: name, GUID: current, OperStatus: 2}}, true},
		{"device of an older version", []windowsInterfaceIdentity{{Alias: name, GUID: legacy}}, true},
		{"own device under another name", []windowsInterfaceIdentity{{Alias: "renamed", GUID: current}}, true},
		{"another adapter", []windowsInterfaceIdentity{{Alias: name, GUID: foreign}}, false},
		{"another adapter, other case, disconnected", []windowsInterfaceIdentity{{Alias: "UTUN", GUID: foreign, OperStatus: 2}}, false},
		{"another adapter beside the shared device", []windowsInterfaceIdentity{{Alias: name, GUID: current}, {Alias: name, GUID: foreign}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := time.Unix(1, 0)
			err := checkWindowsDeviceName(name, func() ([]windowsInterfaceIdentity, error) { return test.rows, nil },
				func() time.Time { return current }, func(delay time.Duration) { current = current.Add(delay) })
			if test.ok {
				if err != nil || current != time.Unix(1, 0) {
					t.Fatalf("usable name was refused or delayed: err=%v waited=%s", err, current.Sub(time.Unix(1, 0)))
				}
				return
			}
			if !errors.Is(err, os.ErrExist) || current.Sub(time.Unix(1, 0)) != 500*time.Millisecond {
				t.Fatalf("another adapter was not refused after the grace period: err=%v waited=%s", err, current.Sub(time.Unix(1, 0)))
			}
			for _, detail := range []string{`adapter "utun": [wintun stage=inspect reason=foreign_alias expected_guid=`, "actual_guid=" + foreign.String()} {
				if !strings.Contains(err.Error(), detail) {
					t.Fatalf("refusal lost %q: %v", detail, err)
				}
			}
		})
	}
}

func TestDesktopDeviceNameCheckWaitsForClosingAdapterButNotForQueryFailure(t *testing.T) {
	started := time.Unix(1, 0)
	current, reads := started, 0
	err := checkWindowsDeviceName("utun", func() ([]windowsInterfaceIdentity, error) {
		if reads++; reads > 2 {
			return nil, nil
		}
		return []windowsInterfaceIdentity{{Alias: "utun", GUID: windows.GUID{Data1: 1}}}, nil
	}, func() time.Time { return current }, func(delay time.Duration) { current = current.Add(delay) })
	if err != nil || reads != 3 || current.Sub(started) != 100*time.Millisecond {
		t.Fatalf("a name released during the check was not accepted: err=%v reads=%d waited=%s", err, reads, current.Sub(started))
	}
	err = checkWindowsDeviceName("utun", func() ([]windowsInterfaceIdentity, error) {
		return nil, windows.ERROR_ACCESS_DENIED
	}, time.Now, func(time.Duration) { t.Fatal("a failed query is not an adapter being removed") })
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "stage=inspect reason=interface_query_failed") {
		t.Fatalf("query failure was misclassified: %v", err)
	}
}

func TestDesktopAndStandaloneOpenExistingDeviceOnlyAfterCreateReportsIt(t *testing.T) {
	inUse := windows.ERROR_ALREADY_INITIALIZED
	for _, test := range []struct {
		name       string
		createErr  error
		openErr    error
		sessionErr error
		opens      int
		header     string
	}{
		{"new device, broken session", nil, nil, windows.ERROR_GEN_FAILURE, 0, "stage=initialize reason=native_initialization_failed"},
		{"shared device in use", windows.ERROR_ALREADY_EXISTS, nil, inUse, 1, "stage=create reason=native_busy"},
		{"shared device cannot be opened", windows.ERROR_ALREADY_EXISTS, windows.ERROR_NOT_FOUND, nil, 1, "stage=create reason=native_busy"},
		{"access denied", windows.ERROR_ACCESS_DENIED, nil, nil, 0, "stage=create reason=native_create_failed"},
		{"driver busy", windows.ERROR_BUSY, nil, nil, 0, "stage=create reason=native_busy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			adapter, creates, opens := &failingAdapter{err: test.sessionErr}, 0, 0
			replaceWindowsAdapterCalls(t, func(options Options) (windowsAdapter, error) {
				creates++
				if test.createErr != nil {
					return nil, test.createErr
				}
				return adapter, nil
			}, func(name string) (windowsAdapter, error) {
				opens++
				if name != "utun" {
					t.Fatalf("opened another device: %q", name)
				}
				if test.openErr != nil {
					return nil, test.openErr
				}
				return adapter, nil
			})
			device, err := New(Options{Name: "utun"})
			if device != nil || creates != 1 || opens != test.opens {
				t.Fatalf("device=%v creates=%d opens=%d want_opens=%d err=%v", device, creates, opens, test.opens, err)
			}
			if err == nil || !strings.HasPrefix(err.Error(), `adapter "utun": [wintun `+test.header+" expected_guid="+generateGUIDByDeviceName("utun").String()) {
				t.Fatalf("failure lost its stage or identity: %v", err)
			}
			for _, cause := range []error{test.openErr, test.sessionErr} {
				if cause != nil && !errors.Is(err, cause) {
					t.Fatalf("native cause was lost: %v", err)
				}
			}
			if test.sessionErr != nil && (adapter.closed != 1 || adapter.readAfterClose != 0 || !strings.Contains(err.Error(), "start Wintun session (luid=123)")) {
				t.Fatalf("failed session left the adapter open or used a closed handle: %+v err=%v", adapter, err)
			}
		})
	}
}

func TestDesktopAdapterDiagnosticHeaderRetainsNativeCodes(t *testing.T) {
	identity := legacyProductIdentity("utun")
	inspection := windowsAdapterInspection{
		ExpectedGUID: identity.GUID,
		Native:       &identity,
		Interfaces:   []windowsInterfaceIdentity{{GUID: identity.GUID, LUID: 123, Index: 18}},
	}
	raw := syscall.Errno(0x800700b7)
	err := inspection.failure("create", "native_busy", errors.Join(raw, windows.ERROR_ALREADY_EXISTS))
	header, _, found := strings.Cut(err.Error(), "]")
	if !found || !errors.Is(err, raw) || !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		t.Fatalf("diagnostic wrapping lost native causes: %v", err)
	}
	for _, detail := range []string{"native_code=0x800700b7", "win32_code=183", "actual_guid=" + identity.GUID.String(), "luid=123", "index=18"} {
		if !strings.Contains(header, detail) {
			t.Fatalf("safe diagnostic header lost %q: %s", detail, header)
		}
	}
}

func TestDesktopWindowsRouteFailureCannotBeOverwrittenByLaterSuccess(t *testing.T) {
	options := Options{
		AutoRoute:         true,
		Inet4Address:      []netip.Prefix{netip.MustParsePrefix("172.19.0.1/30")},
		Inet6Address:      []netip.Prefix{netip.MustParsePrefix("fd00::1/126")},
		Inet4RouteAddress: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/1"), netip.MustParsePrefix("128.0.0.0/1")},
	}
	routes, err := options.BuildAutoRouteRanges(false)
	if err != nil || len(routes) != 3 {
		t.Fatalf("invalid test routes: %v %v", routes, err)
	}
	failure := errors.New("route creation failed")
	for _, failedAttempt := range []int{1, 2} {
		attempts := 0
		err := configureWindowsRoutes(options, func(prefix netip.Prefix, gateway netip.Addr, metric uint32) error {
			attempts++
			if attempts == failedAttempt {
				return failure
			}
			return nil
		})
		if !errors.Is(err, failure) || attempts != failedAttempt || !strings.Contains(err.Error(), routes[failedAttempt-1].String()) {
			t.Fatalf("partial route failure was lost: failure_at=%d attempts=%d err=%v", failedAttempt, attempts, err)
		}
	}
	attempts := 0
	if err := configureWindowsRoutes(options, func(prefix netip.Prefix, gateway netip.Addr, metric uint32) error {
		if prefix != routes[attempts] || metric != 0 {
			t.Fatalf("unexpected route %s metric=%d", prefix, metric)
		}
		expectedGateway := netip.MustParseAddr("fd00::2")
		if prefix.Addr().Is4() {
			expectedGateway = netip.MustParseAddr("172.19.0.2")
		}
		if gateway != expectedGateway {
			t.Fatalf("route %s used gateway %s instead of %s", prefix, gateway, expectedGateway)
		}
		attempts++
		return nil
	}); err != nil || attempts != len(routes) {
		t.Fatalf("complete route configuration failed: attempts=%d err=%v", attempts, err)
	}
}

func TestDesktopWindowsRouteReplacesExistingEntryOnBorrowedAdapter(t *testing.T) {
	prefix := netip.MustParsePrefix("198.18.77.77/32")
	gateway := netip.MustParseAddr("198.18.0.2")
	adds, deletes := 0, 0
	err := addOrReplaceWindowsRoute(prefix, gateway, 0,
		func(gotPrefix netip.Prefix, gotGateway netip.Addr, metric uint32) error {
			adds++
			if gotPrefix != prefix || gotGateway != gateway || metric != 0 {
				t.Fatalf("unexpected route params: %s %s %d", gotPrefix, gotGateway, metric)
			}
			if adds == 1 {
				return windows.ERROR_OBJECT_ALREADY_EXISTS
			}
			return nil
		},
		func(gotPrefix netip.Prefix, gotGateway netip.Addr) error {
			deletes++
			if gotPrefix != prefix || gotGateway != gateway {
				t.Fatalf("unexpected delete params: %s %s", gotPrefix, gotGateway)
			}
			return nil
		},
	)
	if err != nil || adds != 2 || deletes != 1 {
		t.Fatalf("existing route was not replaced cleanly: err=%v adds=%d deletes=%d", err, adds, deletes)
	}
	otherErr := windows.ERROR_ACCESS_DENIED
	err = addOrReplaceWindowsRoute(prefix, gateway, 0,
		func(netip.Prefix, netip.Addr, uint32) error { return otherErr },
		func(netip.Prefix, netip.Addr) error { t.Fatal("must not delete on non-exist error"); return nil },
	)
	if !errors.Is(err, otherErr) {
		t.Fatalf("non-exist route failure was lost: %v", err)
	}
}
