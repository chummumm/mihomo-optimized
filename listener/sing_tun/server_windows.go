package sing_tun

import (
	"time"

	"github.com/metacubex/mihomo/component/desktop"
	"github.com/metacubex/mihomo/constant/features"
	"github.com/metacubex/mihomo/log"

	tun "github.com/metacubex/sing-tun"
)

// A standalone core and one supervised by the desktop client create the same
// device, the same way, with the same retries. The desktop only checks first that
// the name is not taken by another adapter, so that it can say so instead of
// letting Wintun rename that adapter.
func tunNew(options tun.Options) (tunIf tun.Tun, err error) {
	if desktop.Enabled() {
		if err = tun.CheckDeviceName(options.Name); err != nil {
			return nil, err
		}
	}
	return createWindowsTun(options, func(options tun.Options) (tun.Tun, error) {
		return tun.New(options)
	}, time.Now)
}

// The upstream v1.19.34 Windows retry policy: only a failed attempt taking at
// least one second admits another attempt.
func createWindowsTun(options tun.Options, create func(tun.Options) (tun.Tun, error), now func() time.Time) (device tun.Tun, err error) {
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		started := now()
		device, err = create(options)
		if err == nil || now().Sub(started) < time.Second {
			return
		}
		log.Warnln("Start Tun interface timeout: %s [retrying %d/%d]", err, attempt, maxAttempts)
	}
	return
}

func init() {
	tun.TunnelType = InterfaceName

	if features.WindowsMajorVersion < 10 {
		// to resolve "bind: The requested address is not valid in its context"
		EnforceBindInterface = true
	}
}
