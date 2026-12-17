package internal

import (
	"math/rand/v2"
	"time"
)

// reconnectPolicy computes a jittered exponential backoff. The cap sequence is
// base, 2*base, 4*base, ... max; jitteredDelay spreads each cap over [0, cap]
// (full jitter) so a fleet of Connectors does not reconnect in lockstep.
type reconnectPolicy struct {
	base   time.Duration
	max    time.Duration
	jitter func(time.Duration) time.Duration
}

func defaultReconnectPolicy() reconnectPolicy {
	return reconnectPolicy{base: time.Second, max: 30 * time.Second, jitter: fullJitter}
}

func (p reconnectPolicy) delay(attempt int) time.Duration {
	base, maximum := p.base, p.max
	if base <= 0 {
		base = time.Second
	}
	if maximum <= 0 {
		maximum = 30 * time.Second
	}
	if maximum < base {
		maximum = base
	}
	if attempt < 1 {
		attempt = 1
	}
	delay := base
	for i := 1; i < attempt && delay < maximum; i++ {
		if delay > maximum/2 {
			delay = maximum
			break
		}
		delay *= 2
	}
	if delay > maximum {
		delay = maximum
	}
	if p.jitter != nil {
		if jittered := p.jitter(delay); jittered >= 0 && jittered <= delay {
			return jittered
		}
		return delay
	}
	return delay
}

func fullJitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(delay) + 1))
}
