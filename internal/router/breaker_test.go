package router

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testBreaker(c *fakeClock) *Breaker {
	return NewBreaker("p", 3, 10*time.Second, c.Now, discard())
}

func fail(t *testing.T, b *Breaker, n int) {
	t.Helper()
	for range n {
		if !b.Allow() {
			t.Fatal("Allow = false while closed")
		}
		b.Failure()
	}
}

func TestBreakerOpensAtThreshold(t *testing.T) {
	b := testBreaker(newClock())
	fail(t, b, 2)
	if b.State() != StateClosed {
		t.Fatalf("state = %v after 2 failures", b.State())
	}
	fail(t, b, 1)
	if b.State() != StateOpen || b.Allow() {
		t.Fatalf("state = %v, want open and rejecting", b.State())
	}
}

func TestBreakerSuccessResetsConsecutiveCount(t *testing.T) {
	b := testBreaker(newClock())
	fail(t, b, 2)
	b.Allow()
	b.Success()
	fail(t, b, 2)
	if b.State() != StateClosed {
		t.Fatalf("state = %v; failures were not consecutive", b.State())
	}
}

func TestBreakerClientErrorsDoNotCountOrReset(t *testing.T) {
	b := testBreaker(newClock())
	fail(t, b, 2)
	for range 10 {
		b.Allow()
		b.Neutral()
	}
	fail(t, b, 1) // third provider failure: neutral calls neither reset nor added
	if b.State() != StateOpen {
		t.Fatalf("state = %v, want open", b.State())
	}
}

func TestBreakerCooldownAndProbe(t *testing.T) {
	tests := []struct {
		name      string
		probe     func(b *Breaker)
		wantState State
		wantAllow bool // is traffic admitted right after the probe finished
	}{
		{"probe success closes", func(b *Breaker) { b.Success() }, StateClosed, true},
		{"probe failure reopens", func(b *Breaker) { b.Failure() }, StateOpen, false},
		{"probe neutral stays half-open", func(b *Breaker) { b.Neutral() }, StateHalfOpen, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClock()
			b := testBreaker(c)
			fail(t, b, 3)
			c.Advance(9 * time.Second)
			if b.Allow() {
				t.Fatal("admitted before cooldown elapsed")
			}
			c.Advance(time.Second)
			if !b.Allow() || b.State() != StateHalfOpen {
				t.Fatalf("probe not admitted after cooldown (state %v)", b.State())
			}
			if b.Allow() {
				t.Fatal("second request admitted while probe in flight")
			}
			tt.probe(b)
			if b.State() != tt.wantState {
				t.Fatalf("state = %v, want %v", b.State(), tt.wantState)
			}
			if got := b.Allow(); got != tt.wantAllow {
				t.Fatalf("Allow after probe = %v, want %v", got, tt.wantAllow)
			}
		})
	}
}

func TestBreakerProbeFailureRestartsCooldown(t *testing.T) {
	c := newClock()
	b := testBreaker(c)
	fail(t, b, 3)
	c.Advance(10 * time.Second)
	b.Allow()
	b.Failure()
	c.Advance(9 * time.Second)
	if b.Allow() {
		t.Fatal("cooldown was not restarted by the failed probe")
	}
	c.Advance(time.Second)
	if !b.Allow() {
		t.Fatal("probe not admitted after fresh cooldown")
	}
}

func TestBreakerSingleProbeConcurrent(t *testing.T) {
	c := newClock()
	b := testBreaker(c)
	fail(t, b, 3)
	c.Advance(time.Minute)

	var admitted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if b.Allow() {
				admitted.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if n := admitted.Load(); n != 1 {
		t.Fatalf("%d probes admitted, want exactly 1", n)
	}
}

func TestBreakerLogsTransitionsAtWarn(t *testing.T) {
	var buf bytes.Buffer
	c := newClock()
	b := NewBreaker("openai", 1, time.Second, c.Now, slog.New(slog.NewTextHandler(&buf, nil)))
	b.Allow()
	b.Failure()
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "provider=openai") || !strings.Contains(out, "to=open") {
		t.Fatalf("log = %q", out)
	}
}
