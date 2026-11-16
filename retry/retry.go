// Package retry holds the two outbound-call safeguards shared by every client:
// bounded retries with jittered exponential backoff, and a circuit breaker.
package retry

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// Policy bounds a retry loop.
type Policy struct {
	MaxAttempts int           // total tries including the first
	Base        time.Duration // delay before the second try
	Max         time.Duration // cap on any single delay
	Jitter      float64       // 0..1: each delay is scaled by a random factor in [1-Jitter, 1]

	// Sleep waits between tries; nil uses a real timer. Tests inject a fake.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Standard suits calls to a remote API.
var Standard = Policy{MaxAttempts: 4, Base: 500 * time.Millisecond, Max: 8 * time.Second, Jitter: 0.5}

// Error classifies a failure for Do. Anything that is not an *Error is treated
// as permanent: retrying an unknown failure is how duplicates happen.
type Error struct {
	Err       error
	Retryable bool
	After     time.Duration // server-requested minimum wait (Retry-After)
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

func Retryable(err error, after time.Duration) error {
	return &Error{Err: err, Retryable: true, After: after}
}

func Permanent(err error) error { return &Error{Err: err} }

// Do runs fn until it succeeds, fails permanently, runs out of attempts, or ctx
// ends. The last error is returned unwrapped from the classification.
func Do(ctx context.Context, p Policy, fn func(attempt int) error) error {
	if p.MaxAttempts < 1 {
		p.MaxAttempts = 1
	}
	var last error
	for attempt := 1; attempt <= p.MaxAttempts; attempt++ {
		err := fn(attempt)
		if err == nil {
			return nil
		}
		var re *Error
		if errors.As(err, &re) {
			last = re.Err
			if !re.Retryable {
				return last
			}
		} else {
			return err
		}
		if attempt == p.MaxAttempts || ctx.Err() != nil {
			break
		}
		if err := p.sleep(ctx, p.delay(attempt, re.After)); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return last
}

// Delay is the wait before try number attempt+1: exponential, capped, jittered,
// and never shorter than a server-requested wait. Use it for loops that retry
// forever (polling, registration) and so cannot use Do.
func (p Policy) Delay(attempt int, after time.Duration) time.Duration { return p.delay(attempt, after) }

// Wait sleeps for d or until ctx ends.
func (p Policy) Wait(ctx context.Context, d time.Duration) error { return p.sleep(ctx, d) }

func (p Policy) delay(attempt int, after time.Duration) time.Duration {
	d := p.Base
	for i := 1; i < attempt && d < p.Max; i++ {
		d *= 2
	}
	if p.Max > 0 && d > p.Max {
		d = p.Max
	}
	if p.Jitter > 0 {
		d = time.Duration(float64(d) * (1 - p.Jitter*rand.Float64()))
	}
	if after > d {
		d = after
	}
	return d
}

func (p Policy) sleep(ctx context.Context, d time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ErrOpen is returned while a breaker is rejecting calls.
var ErrOpen = errors.New("circuit open")

// Breaker stops hammering a dependency that is clearly down. After Threshold
// consecutive failures it rejects calls for Cooldown, then lets one probe
// through; a success closes it again. Only report failures that mean the
// upstream is unhealthy (network errors, 5xx), never bad requests.
type Breaker struct {
	Threshold int
	Cooldown  time.Duration
	now       func() time.Time

	mu       sync.Mutex
	failures int
	openedAt time.Time
	probing  bool
}

func NewBreaker(threshold int, cooldown time.Duration) *Breaker {
	return &Breaker{Threshold: threshold, Cooldown: cooldown, now: time.Now}
}

// Allow reports whether a call may proceed.
func (b *Breaker) Allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures < b.Threshold {
		return nil
	}
	if b.now().Sub(b.openedAt) < b.Cooldown || b.probing {
		return ErrOpen
	}
	b.probing = true // half-open: one probe at a time
	return nil
}

// Success and Failure record the outcome of an allowed call.
func (b *Breaker) Success() {
	b.mu.Lock()
	b.failures, b.probing = 0, false
	b.mu.Unlock()
}

// Neutral releases a half-open probe slot when a call ended without telling us
// anything about the upstream's health (cancelled, rate limited, ...).
func (b *Breaker) Neutral() {
	b.mu.Lock()
	b.probing = false
	b.mu.Unlock()
}

func (b *Breaker) Failure() {
	b.mu.Lock()
	b.failures++
	b.probing = false
	if b.failures >= b.Threshold {
		b.openedAt = b.now()
	}
	b.mu.Unlock()
}
