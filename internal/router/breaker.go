package router

import (
	"log/slog"
	"sync"
	"time"
)

// State is a circuit breaker state. The numeric values match the
// gateway_breaker_state metric: 0 closed, 1 half-open, 2 open.
type State int

// Breaker states.
const (
	StateClosed State = iota
	StateHalfOpen
	StateOpen
)

func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateHalfOpen:
		return "half_open"
	default:
		return "open"
	}
}

// Breaker is a per-provider circuit breaker. Every Allow that returns true must be
// followed by exactly one of Success, Failure or Neutral, otherwise a half-open breaker
// keeps waiting for its probe forever.
type Breaker struct {
	name      string
	threshold int
	cooldown  time.Duration
	now       func() time.Time
	log       *slog.Logger

	mu       sync.Mutex
	state    State
	failures int
	openedAt time.Time
	probing  bool
}

// NewBreaker returns a closed breaker. now is injectable so tests control the cooldown.
func NewBreaker(name string, threshold int, cooldown time.Duration, now func() time.Time, log *slog.Logger) *Breaker {
	return &Breaker{name: name, threshold: threshold, cooldown: cooldown, now: now, log: log}
}

// Allow reports whether a request may go to the provider now. In half-open state exactly
// one caller at a time gets true (the probe); the rest are treated as if the circuit were open.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case StateClosed:
		return true
	case StateOpen:
		if b.now().Sub(b.openedAt) < b.cooldown {
			return false
		}
		b.transition(StateHalfOpen)
		b.probing = true
		return true
	default:
		if b.probing {
			return false
		}
		b.probing = true
		return true
	}
}

// Success records a request that the provider served.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
	if b.state == StateOpen {
		return // a straggler admitted before the circuit opened; only a probe may close it
	}
	b.failures = 0
	if b.state != StateClosed {
		b.transition(StateClosed)
	}
}

// Failure records a provider-fault error.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
	switch b.state {
	case StateClosed:
		b.failures++
		if b.failures >= b.threshold {
			b.open()
		}
	case StateHalfOpen:
		b.open()
	}
}

// Neutral releases a probe slot without judging the provider: used for client-fault
// errors and client cancellation, which say nothing about provider health.
func (b *Breaker) Neutral() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
}

// State returns the current state. An open breaker reports open until the next Allow
// call moves it to half-open.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *Breaker) open() {
	b.openedAt = b.now()
	b.transition(StateOpen)
}

func (b *Breaker) transition(to State) {
	if b.state == to {
		return
	}
	b.log.Warn("circuit breaker state change", "provider", b.name, "from", b.state.String(), "to", to.String())
	b.state = to
}
