package tun

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/metacubex/sing-tun/internal/winipcfg"
	"github.com/metacubex/sing-tun/internal/wintun"
	"golang.org/x/sys/windows"
)

// Run only on an elevated Windows test runner with:
// MIHOMO_TUN_INTEGRATION=1 go test -timeout 2m -run '^TestDesktop' .
// The process timeout bounds synchronous native driver calls that cannot be
// cancelled safely from a test goroutine.
func TestDesktopNativeAdapterLifecycle(t *testing.T) {
	requireDesktopNativeIntegration(t)
	if runDesktopNativeHarness(t) {
		return
	}

	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	// Exercise explicit utun names without touching a runner's real adapter.
	name := fmt.Sprintf("utun-%x", nonce)
	rows, err := readWindowsInterfaceIdentities()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if strings.EqualFold(row.Alias, name) {
			t.Fatal("random fixture alias already exists; refusing to create it")
		}
	}
	fixtureGUID, err := windows.GenerateGUID()
	if err != nil {
		t.Fatal(err)
	}
	if fixtureGUID == *generateGUIDByDeviceName(name) {
		t.Fatal("fixture GUID must differ from the one New requests")
	}

	fixture, err := wintun.CreateAdapter(name, TunnelType, &fixtureGUID)
	if err != nil {
		t.Fatalf("create independent fixture adapter: %v", err)
	}
	t.Cleanup(func() {
		if fixture != nil {
			// The underlying WintunCloseAdapter API returns VOID. Verify its
			// lifecycle through recreation, not the wrapper's return register.
			_ = fixture.Close()
		}
	})
	fixtureLUID := fixture.LUID()
	if fixtureLUID == 0 {
		t.Fatal("fixture adapter has no LUID")
	}
	actualGUID, err := winipcfg.LUID(fixtureLUID).GUID()
	if err != nil || *actualGUID == *generateGUIDByDeviceName(name) {
		t.Fatalf("fixture must have an independent actual GUID: guid=%v err=%v", actualGUID, err)
	}
	assertAlias := func(luid uint64) {
		t.Helper()
		row, err := winipcfg.LUID(luid).Interface()
		if err != nil {
			t.Fatalf("read held adapter LUID %d: %v", luid, err)
		}
		if row.InterfaceLUID != winipcfg.LUID(luid) || row.Alias() != name {
			t.Fatalf("held adapter identity changed: luid=%d alias=%q, want luid=%d alias=%q", row.InterfaceLUID, row.Alias(), luid, name)
		}
	}
	assertAlias(fixtureLUID)
	options := desktopNativeFixtureOptions(name)
	if err := CheckDeviceName(name); !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "reason=foreign_alias") {
		t.Errorf("a name held by another adapter must be refused before creation: %v", err)
	}
	if after := fixture.LUID(); after != fixtureLUID {
		t.Fatalf("conflict changed the fixture LUID: before=%d after=%d", fixtureLUID, after)
	}
	assertAlias(fixtureLUID)
	if t.Failed() {
		t.FailNow()
	}

	var owned WinTun
	t.Cleanup(func() {
		if owned != nil {
			_ = owned.Close()
		}
	})
	for cycle := 1; cycle <= 2; cycle++ {
		if fixture != nil {
			_ = fixture.Close()
			fixture = nil
		} else {
			_ = owned.Close()
			owned = nil
		}
		// Do not poll or sleep here. CheckDeviceName waits for a closing foreign
		// adapter; New's own device goes directly to native creation while closing.
		started := time.Now()
		if err = CheckDeviceName(name); err != nil {
			t.Fatalf("name was not free for cycle %d after %s: %v", cycle, time.Since(started), err)
		}
		owned, err = New(options)
		if err != nil {
			t.Fatalf("immediate recreate cycle %d after %s: %v", cycle, time.Since(started), err)
		}
		native, ok := owned.(*NativeTun)
		if !ok || native.InterfaceLUID() == 0 {
			t.Fatalf("recreate cycle %d did not return an owned native adapter", cycle)
		}
		assertAlias(native.InterfaceLUID())
		assertDesktopNativeSession(t, native)
		t.Logf("immediate recreate cycle %d completed in %s with LUID %d", cycle, time.Since(started), native.InterfaceLUID())
	}
}

func requireDesktopNativeIntegration(t *testing.T) {
	t.Helper()
	if os.Getenv("MIHOMO_TUN_INTEGRATION") != "1" {
		t.Skip("native Wintun lifecycle test requires MIHOMO_TUN_INTEGRATION=1")
	}
	if deadline, ok := t.Deadline(); !ok || time.Until(deadline) > 2*time.Minute {
		t.Fatal("native Wintun lifecycle test requires go test -timeout 2m or shorter")
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Fatal("native Wintun lifecycle test requires an elevated Windows test runner")
	}
}

// The native scenario runs in a fresh process, so that Wintun's asynchronous
// orphan cleanup from it cannot affect anything after it. Crashes, live owners and
// devices of older versions are exercised with a real core, in both modes, by
// scripts/test-windows-tun-compat.py.
func runDesktopNativeHarness(t *testing.T) bool {
	t.Helper()
	if os.Getenv("MIHOMO_TUN_NATIVE_HARNESS") == t.Name() {
		return false
	}
	deadline, _ := t.Deadline()
	timeout := 90 * time.Second
	if remaining := time.Until(deadline) - 5*time.Second; remaining < timeout {
		timeout = remaining
	}
	if timeout <= 0 {
		t.Fatal("insufficient time for native Wintun harness")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout="+timeout.String())
	command.Env = append(os.Environ(), "MIHOMO_TUN_NATIVE_HARNESS="+t.Name())
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		t.Fatalf("native Wintun harness failed: %v (context: %v)", err, ctx.Err())
	}
	return true
}

func desktopNativeFixtureOptions(name string) Options {
	return Options{
		Name:         name,
		MTU:          1500,
		Inet4Address: []netip.Prefix{netip.MustParsePrefix("198.18.255.1/30")},
		AutoRoute:    false,
		DNSMode:      DNSModeDisabled,
	}
}

func assertDesktopNativeSession(t *testing.T, native *NativeTun) {
	t.Helper()
	event := native.session.ReadWaitEvent()
	if event == 0 || event != native.readWait {
		t.Fatal("native TUN session has no matching read event")
	}
	state, err := windows.WaitForSingleObject(event, 0)
	if err != nil || (state != windows.WAIT_OBJECT_0 && state != uint32(windows.WAIT_TIMEOUT)) {
		t.Fatalf("native TUN read event is not usable: state=%d err=%v", state, err)
	}
	packet, err := native.session.ReceivePacket()
	if err == nil {
		if len(packet) == 0 {
			t.Fatal("native TUN session returned an empty packet")
		}
		native.session.ReleaseReceivePacket(packet)
	} else if !errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
		t.Fatalf("native TUN session receive failed: %v", err)
	}
}
