package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeSleep records requested delays without waiting.
type fakeSleep struct{ delays []time.Duration }

func (f *fakeSleep) sleep(_ context.Context, d time.Duration) error {
	f.delays = append(f.delays, d)
	return nil
}

func policy(f *fakeSleep, attempts int) Policy {
	return Policy{MaxAttempts: attempts, Base: 100 * time.Millisecond, Max: 400 * time.Millisecond, Sleep: f.sleep}
}

func TestDoRetriesOnlyRetryableErrors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name      string
		errs      []error // returned per attempt; nil = success
		wantCalls int
		wantErr   error
	}{
		{"success first try", []error{nil}, 1, nil},
		{"retry then succeed", []error{Retryable(boom, 0), nil}, 2, nil},
		{"permanent stops at once", []error{Permanent(boom)}, 1, boom},
		{"unclassified error is permanent", []error{boom}, 1, boom},
		{"exhausts attempts", []error{Retryable(boom, 0), Retryable(boom, 0), Retryable(boom, 0)}, 3, boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fs fakeSleep
			calls := 0
			err := Do(context.Background(), policy(&fs, 3), func(int) error {
				e := tt.errs[calls]
				calls++
				return e
			})
			if calls != tt.wantCalls {
				t.Fatalf("calls = %d, want %d", calls, tt.wantCalls)
			}
			if !errors.Is(err, tt.wantErr) && !(err == nil && tt.wantErr == nil) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestBackoffGrowsCapsAndHonoursRetryAfter(t *testing.T) {
	var fs fakeSleep
	i := 0
	_ = Do(context.Background(), policy(&fs, 5), func(int) error {
		i++
		after := time.Duration(0)
		if i == 3 {
			after = 2 * time.Second // server says wait longer than our backoff
		}
		return Retryable(errors.New("x"), after)
	})
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 2 * time.Second, 400 * time.Millisecond}
	if len(fs.delays) != len(want) {
		t.Fatalf("delays = %v", fs.delays)
	}
	for k := range want {
		if fs.delays[k] != want[k] {
			t.Fatalf("delay %d = %s, want %s (all: %v)", k, fs.delays[k], want[k], fs.delays)
		}
	}
}

func TestJitterStaysWithinBounds(t *testing.T) {
	p := Policy{Base: time.Second, Max: time.Second, Jitter: 0.5}
	for range 200 {
		d := p.delay(1, 0)
		if d < 500*time.Millisecond || d > time.Second {
			t.Fatalf("jittered delay %s outside [500ms, 1s]", d)
		}
	}
}

func TestDoStopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := Do(ctx, Policy{MaxAttempts: 5, Base: time.Hour}, func(int) error {
		calls++
		cancel()
		return Retryable(errors.New("x"), 0)
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestBreakerOpensProbesAndCloses(t *testing.T) {
	now := time.Unix(1000, 0)
	b := NewBreaker(3, 10*time.Second)
	b.now = func() time.Time { return now }

	for range 3 {
		if err := b.Allow(); err != nil {
			t.Fatalf("closed breaker rejected a call: %v", err)
		}
		b.Failure()
	}
	if err := b.Allow(); !errors.Is(err, ErrOpen) {
		t.Fatalf("breaker should be open, got %v", err)
	}

	now = now.Add(11 * time.Second) // cooldown over: exactly one probe
	if err := b.Allow(); err != nil {
		t.Fatalf("probe rejected: %v", err)
	}
	if err := b.Allow(); !errors.Is(err, ErrOpen) {
		t.Fatalf("second concurrent probe allowed: %v", err)
	}
	b.Failure() // probe failed: reopen
	if err := b.Allow(); !errors.Is(err, ErrOpen) {
		t.Fatalf("failed probe should reopen: %v", err)
	}

	now = now.Add(11 * time.Second)
	if err := b.Allow(); err != nil {
		t.Fatal(err)
	}
	b.Success()
	if err := b.Allow(); err != nil {
		t.Fatalf("successful probe should close the breaker: %v", err)
	}
}

func TestNeutralReleasesAProbeWithoutClosing(t *testing.T) {
	now := time.Unix(1000, 0)
	b := NewBreaker(1, time.Second)
	b.now = func() time.Time { return now }
	b.Failure()
	now = now.Add(2 * time.Second)
	if err := b.Allow(); err != nil {
		t.Fatal(err)
	}
	b.Neutral() // the probe was cancelled: tells us nothing
	if err := b.Allow(); err != nil {
		t.Fatalf("a neutral outcome must free the probe slot, got %v", err)
	}
}

func TestSuccessResetsFailureCount(t *testing.T) {
	b := NewBreaker(2, time.Minute)
	b.Failure()
	b.Success()
	b.Failure()
	if err := b.Allow(); err != nil {
		t.Fatalf("non-consecutive failures opened the breaker: %v", err)
	}
}
