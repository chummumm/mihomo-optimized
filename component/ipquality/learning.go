package ipquality

import (
	"math"
	"math/rand"
	"net/netip"
	"time"
)

// Fractional Bernoulli evidence. Each stream ages independently: a busy
// socket or a fresh DNS probe must not keep old application failures alive.
type evidence struct {
	wins, losses float32
	at           int64
}

func (e evidence) aged(now time.Time) evidence {
	if e.wins+e.losses == 0 {
		return evidence{}
	}
	age := time.Duration(now.UnixNano() - e.at)
	if age >= passiveTTL {
		return evidence{}
	}
	f := float32(decayFactor(age))
	e.wins *= f
	e.losses *= f
	return e
}

func (e *evidence) observe(now time.Time, success bool) {
	*e = e.aged(now)
	// Limit confidence so a formerly busy endpoint can adapt quickly.
	if n := e.wins + e.losses; n > 31 {
		e.wins *= 31 / n
		e.losses *= 31 / n
	}
	if success {
		e.wins++
	} else {
		e.losses++
	}
	e.at = now.UnixNano()
}

// Remove the prior's synthetic loss from the Beta(1,1) posterior mean
// when pricing retries. A cold start or pure successes cost nothing.
func (e evidence) risk() float64 {
	return float64(e.losses) / (2 + float64(e.wins) + float64(e.losses))
}

// Estimate retry cost for a successful standard-port TLS candidate with
// no application feedback. Keep the 50 ms weight for a sparse history.
// With more evidence, shrink the 300 ms dial fallback cost by n/(n+10).
// A single probe stream can never add more than one half of that delay.
func (e evidence) tlsPenalty() float64 {
	if e.losses == 0 {
		return 0
	}
	const fallback = float64(300 * time.Millisecond)
	n := float64(e.wins) + float64(e.losses)
	weight := math.Max(float64(50*time.Millisecond), fallback*n/(n+10))
	return math.Min(fallback/2, weight*e.risk())
}

// gammaDraw implements Marsaglia and Tsang's sampler for shapes >= 1.
func gammaDraw(shape float64) float64 {
	d := shape - 1.0/3
	c := 1 / math.Sqrt(9*d)
	for {
		x := rand.NormFloat64()
		v := 1 + c*x
		if v <= 0 {
			continue
		}
		v = v * v * v
		u := rand.Float64()
		if u < 1-0.0331*x*x*x*x || math.Log(u) < 0.5*x*x+d*(1-v+math.Log(v)) {
			return d * v
		}
	}
}

// SampleProbeSuccess draws once per candidate, outside the store lock.
// Beta(1,1) gives unexplored endpoints a uniform prior. Never use a draw
// to order business connections or DNS records.
func (a Assessment) SampleProbeSuccess() float64 {
	x := gammaDraw(1 + float64(a.probeEvidence.wins))
	y := gammaDraw(1 + float64(a.probeEvidence.losses))
	return x / (x + y)
}

// ObserveTLSOutcome counts one actual standard-port handshake, independent
// of how many DNS queries share its result. It never clears a circuit.
func (s *Store) ObserveTLSOutcome(scope Scope, host string, ip netip.Addr, success bool) {
	ip, ok := normalizeIP(ip)
	host = NormalizeHost(host)
	if s == nil || !ok || host == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.hosts.getOrCreate(hostKey{scope: scope, host: host, ip: ip}, now)
	m.tlsEvidence.observe(now, success)
}
