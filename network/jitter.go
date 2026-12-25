package network

import (
	"context"
	"time"

	"github.com/Christopher-Schulze/Artemis/internal/random"
)

// The spread of request delays: normally distributed around the base, because a
// fixed or an evenly spread delay is itself a sign of automation. They are constants
// so that no configuration can switch the jitter off.
const (
	requestDelayBase  = 200 * time.Millisecond
	requestDelaySigma = 50 * time.Millisecond
	requestDelayLimit = 3 // draws beyond this many sigmas are drawn again
)

// NormalRandom draws from the standard normal distribution.
type NormalRandom interface {
	NormFloat64() float64
}

// RequestDelayJitter draws the time that every request delay adds: 200 ms on
// average, sigma 50 ms, always within 50 to 350 ms. A nil rng uses the secure source.
func RequestDelayJitter(rng NormalRandom) time.Duration {
	if rng == nil {
		rng = random.Source{}
	}
	for range 16 {
		// The comparison also rejects NaN.
		if draw := rng.NormFloat64(); draw >= -requestDelayLimit && draw <= requestDelayLimit {
			return requestDelayBase + time.Duration(draw*float64(requestDelaySigma))
		}
	}
	return requestDelayBase
}

// WaitRequestDelay waits for delay plus jitter, or until ctx ends.
func WaitRequestDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(max(delay, 0) + RequestDelayJitter(nil))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
