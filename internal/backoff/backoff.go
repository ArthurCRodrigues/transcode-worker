// Package backoff implements capped exponential backoff with full jitter.
//
// Full jitter (sleep = random(0, min(cap, base*2^n))) keeps several workers
// from hammering the orchestrator in lockstep after it comes back up.
package backoff

import (
	"context"
	"math"
	"math/rand/v2"
	"time"
)

// Backoff is not safe for concurrent use; give each retry loop its own.
type Backoff struct {
	Min time.Duration // first delay ceiling (default 500ms)
	Max time.Duration // cap (default 1m)
	// Rand returns a float in [0,1). Defaults to math/rand/v2; tests can pin it.
	Rand    func() float64
	attempt int
}

// New returns a Backoff with the given bounds.
func New(minDelay, maxDelay time.Duration) *Backoff {
	return &Backoff{Min: minDelay, Max: maxDelay}
}

// Next returns the delay before the next attempt and advances the attempt counter.
// The returned delay is in [Min/2, ceiling] where ceiling = min(Max, Min*2^attempt).
func (b *Backoff) Next() time.Duration {
	lo, hi := b.Min, b.Max
	if lo <= 0 {
		lo = 500 * time.Millisecond
	}
	if hi <= 0 {
		hi = time.Minute
	}
	if hi < lo {
		hi = lo
	}
	ceil := float64(lo) * math.Pow(2, float64(b.attempt))
	if ceil > float64(hi) || math.IsInf(ceil, 0) {
		ceil = float64(hi)
	} else {
		b.attempt++
	}
	r := rand.Float64
	if b.Rand != nil {
		r = b.Rand
	}
	// "Equal jitter" floor of lo/2 avoids degenerate near-zero sleeps.
	floor := float64(lo) / 2
	return time.Duration(floor + r()*(ceil-floor))
}

// Attempt reports how many times Next has grown the ceiling since the last Reset.
func (b *Backoff) Attempt() int { return b.attempt }

// Reset starts over from Min, typically after a success.
func (b *Backoff) Reset() { b.attempt = 0 }

// Sleep waits for d or until ctx is done. It returns ctx.Err() if interrupted.
func Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Jitter returns d randomly spread by +/- fraction (e.g. 0.1 = ±10%).
func Jitter(d time.Duration, fraction float64) time.Duration {
	if d <= 0 || fraction <= 0 {
		return d
	}
	delta := (rand.Float64()*2 - 1) * fraction * float64(d)
	return d + time.Duration(delta)
}
