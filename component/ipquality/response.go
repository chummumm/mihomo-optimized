package ipquality

import "time"

// Each successful connection contributes exactly one first byte. A window
// belongs to one (scope, host, IP), or to the IP alone for a literal address.
// TCP_INFO samples from a long transfer must never advance this window.
type firstByteSample struct {
	at    int64
	delay time.Duration
}

type firstByteWindow [10]firstByteSample

func (w *firstByteWindow) observe(now time.Time, delay time.Duration) {
	if delay <= 0 {
		return
	}
	copy(w[1:], w[:len(w)-1])
	w[0] = firstByteSample{at: now.UnixNano(), delay: delay}
}

type responseEstimate struct {
	delay      time.Duration
	at         time.Time
	count      uint32
	recentPair bool
}

func (w *firstByteWindow) estimate(now time.Time) responseEstimate {
	if w[0].delay == 0 {
		return responseEstimate{}
	}
	var r responseEstimate
	var highest, second, recent time.Duration
	for i, v := range w {
		age := time.Duration(now.UnixNano() - v.at)
		if v.delay == 0 || age > passiveTTL {
			break
		}
		r.count++
		if i == 1 {
			r.recentPair = age < 30*time.Second
		}
		if i < len(w)/2 && v.delay > recent {
			recent = v.delay
		}
		if v.delay > highest {
			highest, second = v.delay, highest
		} else if v.delay > second {
			second = v.delay
		}
	}
	if r.count == 0 {
		return r
	}
	r.at = time.Unix(0, w[0].at)
	switch r.count {
	case 1:
		r.delay = w[0].delay
	case 2:
		r.delay = blendDuration(w[1].delay, w[0].delay, ewmaAlpha)
	default:
		// A three-point median ignores an isolated stall but responds to
		// two consecutive slow connections, including on a full window.
		r.delay = medianDelay(w[0].delay, w[1].delay, w[2].delay)
		// Second largest is the nearest-rank P90 at ten samples. Keep
		// that rank on shorter histories so one outlier never defines it.
		// Five good responses retire an old burst even in a busy window.
		if second > recent {
			second = recent
		}
		if second > r.delay {
			extra := (second - r.delay) / 4
			if extra > 100*time.Millisecond {
				extra = 100 * time.Millisecond
			}
			r.delay += extra
		}
	}
	return r
}

func medianDelay(a, b, c time.Duration) time.Duration {
	if a > b {
		a, b = b, a
	}
	if c < a {
		return a
	}
	if c < b {
		return c
	}
	return b
}
