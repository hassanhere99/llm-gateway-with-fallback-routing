// Package router resolves a model alias to its targets and calls them in order until one
// answers, guarded by per-provider circuit breakers and per-target first-byte timeouts.
package router

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

// Outcomes of an attempt that are not an HTTP status.
const (
	OutcomeOK          = "ok"
	OutcomeSkippedOpen = "skipped_open"
	OutcomeTimeout     = "timeout"
	OutcomeNetwork     = "network"
	OutcomeCanceled    = "canceled"
)

// Kind classifies why a request got no answer.
type Kind int

const (
	// KindRejected is a non-retryable provider error (bad request). Err is the provider error.
	KindRejected Kind = iota
	// KindUnavailable is every target was skipped because its breaker is open.
	KindUnavailable
	// KindTimeout is every upstream call timed out, or the overall request deadline passed.
	KindTimeout
	// KindUpstream is every target failed for other reasons.
	KindUpstream
	// KindCanceled is the client went away.
	KindCanceled
)

// Failure is the error returned when no target answered.
type Failure struct {
	Kind Kind
	Err  error // the last underlying error; nil for KindUnavailable
}

func (f *Failure) Error() string {
	if f.Err == nil {
		return "no provider available"
	}
	return "no provider answered: " + f.Err.Error()
}

// Unwrap returns the last underlying error.
func (f *Failure) Unwrap() error { return f.Err }

// ErrUnknownAlias is returned for an alias that is not configured.
var ErrUnknownAlias = errors.New("unknown model alias")

// Attempt is what happened with one target.
type Attempt struct {
	Target  config.Target
	Outcome string
	Err     error // nil for ok and skipped_open
}

// Meta describes how a request was served, for headers and logs.
type Meta struct {
	// Answered is the target that served the request; zero when none did.
	Answered config.Target
	Attempts []Attempt
}

// Calls counts real upstream calls; targets skipped by an open breaker are not included.
func (m Meta) Calls() int {
	n := 0
	for _, a := range m.Attempts {
		if a.Outcome != OutcomeSkippedOpen {
			n++
		}
	}
	return n
}

// Summary renders attempts compactly, e.g. "fake-a/ok:503,fake-b/ok:ok".
func (m Meta) Summary() string {
	parts := make([]string, len(m.Attempts))
	for i, a := range m.Attempts {
		parts[i] = a.Target.Provider + "/" + a.Target.Model + ":" + a.Outcome
	}
	return strings.Join(parts, ",")
}

// Stream is an open upstream stream that has reached its commit point: Head holds the
// chunks read so far, the last of which is the first one carrying content, a finish
// reason or usage. Earlier ones are role-only preambles (Anthropic message_start, OpenAI's
// opening {"role":"assistant"} delta); they are buffered rather than trusted as "first
// byte" because an upstream error right after them is common and must still fail over.
//
// The provider's breaker is not told anything at the commit point: a provider that answers
// and then cuts every stream is unhealthy, and a Success there would reset the failure
// count that Fail is trying to build. The verdict comes at the end: io.EOF from Recv is
// a Success, Fail is a Failure, and Close without either releases the breaker neutrally
// (client left). Until then a half-open breaker's probe slot stays taken, bounded by the
// request timeout.
type Stream struct {
	Head   []*api.ChatChunk
	st     provider.Stream
	cancel context.CancelFunc
	br     *Breaker

	eof      bool
	resolved bool
}

// Recv returns the chunks after Head, then io.EOF.
func (s *Stream) Recv() (*api.ChatChunk, error) {
	c, err := s.st.Recv()
	if errors.Is(err, io.EOF) {
		s.eof = true
	}
	return c, err
}

// Fail records that the upstream broke the stream after the commit point, against the
// provider's breaker. Call it for upstream faults only, not for a departed client.
func (s *Stream) Fail() {
	if !s.resolved {
		s.resolved = true
		s.br.Failure()
	}
}

// Close closes the upstream stream, settles the breaker if Fail has not and releases
// the stream's context. It must be called exactly once, from the goroutine that called Recv.
func (s *Stream) Close() error {
	if !s.resolved {
		s.resolved = true
		if s.eof {
			s.br.Success()
		} else {
			s.br.Neutral()
		}
	}
	err := s.st.Close()
	s.cancel()
	return err
}

// Router holds the failover state shared by all requests.
type Router struct {
	models    map[string][]config.Target
	providers map[string]provider.Provider
	breakers  map[string]*Breaker
	metrics   *metrics.Metrics
}

// New builds a Router and one breaker per provider.
func New(cfg *config.Config, providers map[string]provider.Provider, log *slog.Logger, m *metrics.Metrics) *Router {
	return newWithClock(cfg, providers, log, m, time.Now)
}

func newWithClock(cfg *config.Config, providers map[string]provider.Provider, log *slog.Logger, m *metrics.Metrics, now func() time.Time) *Router {
	threshold, cooldown := cfg.Breaker.FailureThreshold, cfg.Breaker.Cooldown.Std()
	if threshold < 1 {
		threshold = 5
	}
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	r := &Router{models: cfg.Models, providers: providers, breakers: make(map[string]*Breaker, len(providers)), metrics: m}
	for name := range providers {
		r.breakers[name] = NewBreaker(name, threshold, cooldown, now, log)
	}
	return r
}

// BreakerState returns the breaker state of a provider, for the metrics phase.
func (r *Router) BreakerState(providerName string) (State, bool) {
	b, ok := r.breakers[providerName]
	if !ok {
		return StateClosed, false
	}
	return b.State(), true
}

// Chat serves a non-streaming request, failing over between targets.
func (r *Router) Chat(ctx context.Context, alias string, req *api.ChatRequest) (*api.ChatResponse, Meta, error) {
	var resp *api.ChatResponse
	meta, err := r.run(ctx, alias, true, func(a *attempt, p provider.Provider, t config.Target) error {
		defer a.cancel()
		var err error
		resp, err = p.Chat(a.ctx, t.Model, req)
		if err == nil {
			a.stopTimer()
		}
		return err
	})
	if err != nil {
		return nil, meta, err
	}
	return resp, meta, nil
}

// ChatStream returns an open stream that has reached its commit point (see Stream).
// Failover only happens before that point; afterwards the caller owns the stream and
// must Close it.
func (r *Router) ChatStream(ctx context.Context, alias string, req *api.ChatRequest) (*Stream, Meta, error) {
	var out *Stream
	meta, err := r.run(ctx, alias, false, func(a *attempt, p provider.Provider, t config.Target) error {
		st, err := p.ChatStream(a.ctx, t.Model, req)
		if err != nil {
			return err
		}
		var head []*api.ChatChunk
		for {
			var chunk *api.ChatChunk
			chunk, err = st.Recv()
			if err != nil {
				break
			}
			head = append(head, chunk)
			if carriesPayload(chunk) {
				break
			}
		}
		if errors.Is(err, io.EOF) {
			err = &provider.Error{Provider: t.Provider, Message: "upstream stream ended without data"}
		}
		// The timer covers the whole wait for the commit point, not just the first chunk.
		if err == nil && !a.stopTimer() {
			err = context.DeadlineExceeded // timer fired while the chunk arrived; ctx is already cancelled
		}
		if err != nil {
			_ = st.Close()
			return err
		}
		out = &Stream{Head: head, st: st, cancel: a.cancel, br: r.breakers[t.Provider]}
		return nil
	})
	if err != nil {
		return nil, meta, err
	}
	return out, meta, nil
}

// carriesPayload reports whether a chunk is more than a role-only preamble.
func carriesPayload(c *api.ChatChunk) bool {
	if c.Usage != nil {
		return true
	}
	for _, ch := range c.Choices {
		if ch.Delta.Content != "" || ch.FinishReason != nil {
			return true
		}
	}
	return false
}

// attempt is the per-target context with its first-byte timer.
type attempt struct {
	ctx      context.Context
	cancel   context.CancelFunc
	timer    *time.Timer
	timedOut atomic.Bool
}

func newAttempt(parent context.Context, firstByte time.Duration) *attempt {
	ctx, cancel := context.WithCancel(parent)
	a := &attempt{ctx: ctx, cancel: cancel}
	a.timer = time.AfterFunc(firstByte, func() {
		a.timedOut.Store(true)
		cancel()
	})
	return a
}

// stopTimer is called at the stream's commit point or when a non-streaming reply arrives. It returns false if the timer had
// already fired, meaning the context is cancelled and the attempt must count as timed out.
func (a *attempt) stopTimer() bool { return a.timer.Stop() }

// classify turns a failure caused by our own first-byte timer into a timeout error.
func (a *attempt) classify(providerName string, err error) error {
	if !a.timedOut.Load() {
		return err
	}
	var pe *provider.Error
	if errors.As(err, &pe) {
		c := *pe
		c.Timeout = true
		return &c
	}
	return &provider.Error{Provider: providerName, Timeout: true, Err: err}
}

// run walks the alias's targets. settleOnAnswer says whether a successful call settles
// the breaker here; streams settle it when they end instead.
func (r *Router) run(ctx context.Context, alias string, settleOnAnswer bool, call func(*attempt, provider.Provider, config.Target) error) (Meta, error) {
	var meta Meta
	targets := r.models[alias]
	if len(targets) == 0 {
		return meta, ErrUnknownAlias
	}
	var timeouts int
	var last error
	for i, t := range targets {
		if err := ctx.Err(); err != nil {
			return meta, ctxFailure(err, last)
		}
		br, p := r.breakers[t.Provider], r.providers[t.Provider]
		if br == nil || p == nil {
			last = errors.New("provider " + t.Provider + " is not wired")
			meta.Attempts = append(meta.Attempts, Attempt{Target: t, Outcome: "unwired", Err: last})
			continue
		}
		if !br.Allow() {
			meta.Attempts = append(meta.Attempts, Attempt{Target: t, Outcome: OutcomeSkippedOpen})
			continue
		}

		fb := t.FirstByteTimeout.Std()
		if fb <= 0 {
			fb = config.DefaultFirstByteTimeout
		}
		a := newAttempt(ctx, fb)
		err := call(a, p, t)
		if err == nil {
			if settleOnAnswer {
				br.Success()
			}
			meta.Attempts = append(meta.Attempts, Attempt{Target: t, Outcome: OutcomeOK})
			meta.Answered = t
			return meta, nil
		}
		a.stopTimer()
		a.cancel()
		err = a.classify(t.Provider, err)
		last = err

		if cerr := ctx.Err(); cerr != nil {
			// The client left or the whole-request deadline passed: not the provider's fault.
			br.Neutral()
			outcome := OutcomeCanceled
			if errors.Is(cerr, context.DeadlineExceeded) {
				outcome = OutcomeTimeout
			}
			meta.Attempts = append(meta.Attempts, Attempt{Target: t, Outcome: outcome, Err: err})
			return meta, ctxFailure(cerr, err)
		}

		outcome := outcomeOf(err)
		meta.Attempts = append(meta.Attempts, Attempt{Target: t, Outcome: outcome, Err: err})
		if !Retryable(err) {
			br.Neutral()
			return meta, &Failure{Kind: KindRejected, Err: err}
		}
		if i < len(targets)-1 {
			r.metrics.Failovers.WithLabelValues(alias, t.Provider, failoverReason(err)).Inc()
		}
		if countsAgainstProvider(err) {
			br.Failure()
		} else {
			br.Neutral()
		}
		if outcome == OutcomeTimeout {
			timeouts++
		}
	}

	calls := meta.Calls()
	switch {
	case calls == 0 && last == nil:
		return meta, &Failure{Kind: KindUnavailable}
	case calls > 0 && timeouts == calls:
		return meta, &Failure{Kind: KindTimeout, Err: last}
	default:
		return meta, &Failure{Kind: KindUpstream, Err: last}
	}
}

func ctxFailure(ctxErr, last error) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return &Failure{Kind: KindTimeout, Err: errOr(last, ctxErr)}
	}
	return &Failure{Kind: KindCanceled, Err: errOr(last, ctxErr)}
}

func errOr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// failoverReason buckets a retryable error into a small fixed label set.
func failoverReason(err error) string {
	var pe *provider.Error
	if !errors.As(err, &pe) {
		return "network"
	}
	switch {
	case pe.Timeout:
		return "timeout"
	case pe.StatusCode == 0:
		return "network"
	case pe.StatusCode == http.StatusTooManyRequests:
		return "429"
	case pe.StatusCode == http.StatusUnauthorized || pe.StatusCode == http.StatusForbidden:
		return "auth"
	case pe.StatusCode >= 500:
		return "5xx"
	}
	return "other"
}

func outcomeOf(err error) string {
	var pe *provider.Error
	if !errors.As(err, &pe) {
		return OutcomeNetwork
	}
	switch {
	case pe.Timeout:
		return OutcomeTimeout
	case pe.StatusCode != 0:
		return strconv.Itoa(pe.StatusCode)
	}
	return OutcomeNetwork
}
