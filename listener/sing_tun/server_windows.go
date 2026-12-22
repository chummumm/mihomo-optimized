package sing_tun

import (
	"time"

	"github.com/metacubex/mihomo/constant/features"
	"github.com/metacubex/mihomo/log"

	tun "github.com/metacubex/sing-tun"
)

// Standalone and desktop-supervised cores create the same Windows TUN device
// through a single upstream creation and retry path.
func tunNew(options tun.Options) (tunIf tun.Tun, err error) {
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
