package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/budget"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/ratelimit"
)

func ratelimitDenied() ratelimit.Result {
	return ratelimit.Result{Reason: ratelimit.ReasonRPM, RetryAfter: time.Second}
}

type fakeBudget struct {
	mu          sync.Mutex
	err         error
	gotTeam     string
	gotBudget   int64
	gotEstimate int64
	settled     []int64
	settleErr   error
	settleCtx   []error
}

func (f *fakeBudget) Reserve(_ context.Context, team string, budgetMicro, estimate int64) (budget.Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gotTeam, f.gotBudget, f.gotEstimate = team, budgetMicro, estimate
	return budget.Reservation{Estimate: estimate}, f.err
}

func (f *fakeBudget) Settle(ctx context.Context, _ budget.Reservation, actual int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settled = append(f.settled, actual)
	f.settleCtx = append(f.settleCtx, ctx.Err())
	return f.settleErr
}

type fakeRecorder struct {
	mu     sync.Mutex
	events []budget.Event
}

func (f *fakeRecorder) Record(ev budget.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

// 1 USD per 1M input tokens and 2 USD per 1M output at "a"; 10 and 20 at "b".
func budgetServer(p provider.Provider, fb *fakeBudget, rec *fakeRecorder, lim *fakeLimiter) http.Handler {
	return budgetServerWith(p, fb, rec, lim, metrics.New())
}

func budgetServerWith(p provider.Provider, fb *fakeBudget, rec *fakeRecorder, lim *fakeLimiter, m *metrics.Metrics, mutate ...func(*config.Config)) http.Handler {
	cfg := &config.Config{
		Server: config.Server{MaxBodyBytes: 1 << 10, RequestTimeout: config.Duration(5 * time.Second)},
		Models: map[string][]config.Target{
			"smart": {{Provider: "stub", Model: "a"}, {Provider: "stub", Model: "b"}},
		},
		Pricing: map[string]config.Price{
			"stub/a": {Input: 1_000_000, Output: 2_000_000},
			"stub/b": {Input: 10_000_000, Output: 20_000_000},
		},
	}
	for _, m := range mutate {
		m(cfg)
	}
	s := New(cfg, map[string]provider.Provider{"stub": p}, testLogger(&bytes.Buffer{}), m)
	s.Budget = fb
	s.Ledger = rec
	if lim != nil {
		s.Limiter = lim
	}
	s.Auth = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pr := auth.Principal{TeamID: "team-1", TeamName: "acme", KeyID: "key-1", KeyPrefix: "lgw_abcd1234", MonthlyBudgetMicroUSD: 5_000_000, RPMLimit: 60, TPMLimit: 1000}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), pr)))
		})
	}
	return s.Handler()
}

func usageResp(prompt, completion int) *api.ChatResponse {
	return &api.ChatResponse{Usage: &api.Usage{PromptTokens: prompt, CompletionTokens: completion}}
}

func TestBudgetExceededIs402(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		t.Fatal("provider must not be called over budget")
		return nil, nil
	}}
	fb := &fakeBudget{err: &budget.ExceededError{RemainingMicro: 1_500_000}}
	rec := &fakeRecorder{}
	rr := post(budgetServer(p, fb, rec, nil), chatBody)
	if rr.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d", rr.Code)
	}
	d := errBody(t, rr)
	if d.Type != "insufficient_quota" || d.Code != "budget_exceeded" || !strings.Contains(d.Message, "$1.500000") {
		t.Fatalf("error = %+v", d)
	}
	if len(fb.settled) != 0 || len(rec.events) != 0 {
		t.Fatalf("a rejected request must not settle (%v) or be recorded (%v)", fb.settled, rec.events)
	}
}

func TestBudgetErrorFailsClosedWith503(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		t.Fatal("provider must not be called when the budget cannot be checked")
		return nil, nil
	}}
	fb := &fakeBudget{err: errors.New("redis: connection refused 10.0.0.5")}
	rr := post(budgetServer(p, fb, &fakeRecorder{}, nil), chatBody)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rr.Code)
	}
	d := errBody(t, rr)
	if d.Code != "budget_unavailable" || strings.Contains(rr.Body.String(), "10.0.0.5") {
		t.Fatalf("error = %+v, body %s", d, rr.Body.String())
	}
}

func TestReserveEstimateUsesPriciestTargetAndMaxTokens(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		completion int
	}{
		{"default 4096", chatBody, 4096},
		{"max_tokens", `{"model":"smart","max_tokens":100,"messages":[{"role":"user","content":"hello world!"}]}`, 100},
		{"max_completion_tokens wins", `{"model":"smart","max_tokens":100,"max_completion_tokens":50,"messages":[{"role":"user","content":"hello world!"}]}`, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
				return usageResp(1, 1), nil
			}}
			fb := &fakeBudget{}
			if rr := post(budgetServer(p, fb, &fakeRecorder{}, nil), tt.body); rr.Code != 200 {
				t.Fatalf("status = %d", rr.Code)
			}
			// 12 bytes of text = 3 tokens + 4 for the message = 7 prompt tokens; target b is priciest.
			want := budget.Cost(config.Price{Input: 10_000_000, Output: 20_000_000}, 7, tt.completion)
			if fb.gotEstimate != want || fb.gotTeam != "team-1" || fb.gotBudget != 5_000_000 {
				t.Fatalf("reserve(team %q, budget %d, estimate %d), want estimate %d", fb.gotTeam, fb.gotBudget, fb.gotEstimate, want)
			}
		})
	}
}

func TestSettleUsesAnsweringTargetPriceAndRecordsEvent(t *testing.T) {
	// "a" fails, so "b" (10/20 USD per 1M) answers: failover must be billed at b's price.
	p := &stubProvider{chat: func(_ context.Context, model string, _ *api.ChatRequest) (*api.ChatResponse, error) {
		if model == "a" {
			return nil, &provider.Error{Provider: "stub", StatusCode: 503}
		}
		return usageResp(1000, 500), nil
	}}
	fb, rec := &fakeBudget{}, &fakeRecorder{}
	h := budgetServer(p, fb, rec, &fakeLimiter{res: okResult()})
	rr := post(h, chatBody)
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	wantCost := int64(10_000 + 10_000) // 1000 * 10 + 500 * 20 micro-USD
	if len(fb.settled) != 1 || fb.settled[0] != wantCost {
		t.Fatalf("settled = %v, want [%d]", fb.settled, wantCost)
	}
	if fb.settleCtx[0] != nil {
		t.Fatalf("settle ran on a cancelled context: %v", fb.settleCtx[0])
	}
	if len(rec.events) != 1 {
		t.Fatalf("events = %v", rec.events)
	}
	ev := rec.events[0]
	if ev.TeamID != "team-1" || ev.KeyID != "key-1" || ev.Alias != "smart" || ev.Provider != "stub" || ev.ProviderModel != "b" ||
		ev.PromptTokens != 1000 || ev.CompletionTokens != 500 || ev.CostMicro != wantCost ||
		ev.StatusCode != 200 || ev.Attempts != 2 || ev.At.IsZero() || ev.LatencyMS < 0 {
		t.Fatalf("event = %+v", ev)
	}
	if got := rr.Header().Get("X-Gateway-Provider"); got != "stub/b" {
		t.Fatalf("provider header = %q", got)
	}
}

func TestTotalFailureReleasesReservationAndRecordsFailure(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return nil, &provider.Error{Provider: "stub", StatusCode: 500}
	}}
	fb, rec := &fakeBudget{}, &fakeRecorder{}
	rr := post(budgetServer(p, fb, rec, nil), chatBody)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rr.Code)
	}
	if len(fb.settled) != 1 || fb.settled[0] != 0 {
		t.Fatalf("settled = %v, want a full release (actual 0)", fb.settled)
	}
	if len(rec.events) != 1 {
		t.Fatalf("events = %v", rec.events)
	}
	ev := rec.events[0]
	if ev.StatusCode != 502 || ev.Provider != "" || ev.CostMicro != 0 || ev.PromptTokens != 0 || ev.CompletionTokens != 0 || ev.Attempts != 2 {
		t.Fatalf("event = %+v", ev)
	}
}

func TestStreamWithoutUsageFallsBackToEstimate(t *testing.T) {
	// 40 bytes of text -> 10 completion tokens; prompt estimate is 7. Target "a" answers.
	p := &stubProvider{items: []streamItem{{chunk: textChunk(strings.Repeat("x", 40))}, {err: io.EOF}}}
	fb, rec := &fakeBudget{}, &fakeRecorder{}
	s := budgetServer(p, fb, rec, nil)
	rr := post(s, `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hello world!"}]}`)
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	want := budget.Cost(config.Price{Input: 1_000_000, Output: 2_000_000}, 7, 10)
	if len(fb.settled) != 1 || fb.settled[0] != want {
		t.Fatalf("settled = %v, want [%d]", fb.settled, want)
	}
	if ev := rec.events[0]; ev.PromptTokens != 7 || ev.CompletionTokens != 10 {
		t.Fatalf("event = %+v", ev)
	}
}

func TestUsageEstimatedCounter(t *testing.T) {
	cfg := &config.Config{
		Server: config.Server{MaxBodyBytes: 1 << 10, RequestTimeout: config.Duration(5 * time.Second)},
		Models: map[string][]config.Target{"smart": {{Provider: "stub", Model: "a"}}},
	}
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return &api.ChatResponse{}, nil
	}}
	s := New(cfg, map[string]provider.Provider{"stub": p}, testLogger(&bytes.Buffer{}), metrics.New())
	s.Ledger = &fakeRecorder{}
	h := s.Handler()
	post(h, chatBody)
	if s.UsageEstimated() != 1 {
		t.Fatalf("estimated = %d, want 1 for a response without usage", s.UsageEstimated())
	}
	p.chat = func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return usageResp(1, 1), nil
	}
	post(h, chatBody)
	if s.UsageEstimated() != 1 {
		t.Fatalf("estimated = %d; a response with usage must not count", s.UsageEstimated())
	}
}

func TestReserveRunsAfterRateLimit(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return usageResp(1, 1), nil
	}}
	fb := &fakeBudget{}
	lim := &fakeLimiter{res: ratelimitDenied()}
	rr := post(budgetServer(p, fb, &fakeRecorder{}, lim), chatBody)
	if rr.Code != http.StatusTooManyRequests || fb.gotTeam != "" {
		t.Fatalf("status %d, budget consulted for %q; a rate-limited request must not reserve", rr.Code, fb.gotTeam)
	}
}

func TestSettleFailureIsLoggedNotFatal(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return usageResp(1, 1), nil
	}}
	fb := &fakeBudget{settleErr: errors.New("redis gone")}
	rec := &fakeRecorder{}
	if rr := post(budgetServer(p, fb, rec, nil), chatBody); rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if len(rec.events) != 1 {
		t.Fatal("usage event must be recorded even if settlement fails")
	}
}

const streamBody = `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hello world!"}]}`

func TestMidStreamFailureIsRecordedAs502ButClientSees200(t *testing.T) {
	p := &stubProvider{items: []streamItem{{chunk: textChunk("partial")}, {err: &provider.Error{Provider: "stub", Err: errors.New("reset")}}}}
	rec := &fakeRecorder{}
	rr := post(budgetServer(p, &fakeBudget{}, rec, nil), streamBody)
	if rr.Code != http.StatusOK {
		t.Fatalf("client status = %d, want 200 (header went out with the first chunk)", rr.Code)
	}
	if len(rec.events) != 1 || rec.events[0].StatusCode != http.StatusBadGateway {
		t.Fatalf("events = %+v, want one with status 502", rec.events)
	}
	if rec.events[0].Provider != "stub" {
		t.Fatalf("provider = %q: the partial answer still came from stub", rec.events[0].Provider)
	}
}

func TestStreamClientDisconnectIsRecorded499(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st := &stubStream{items: []streamItem{{chunk: textChunk("a")}}, ctx: ctx}
	rec := &fakeRecorder{}
	h := budgetServer(&streamProvider{stubProvider: &stubProvider{}, st: st}, &fakeBudget{}, rec, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(streamBody)).WithContext(ctx)
	done := make(chan struct{})
	go func() { h.ServeHTTP(httptest.NewRecorder(), req); close(done) }()
	time.AfterFunc(50*time.Millisecond, cancel)
	<-done
	if len(rec.events) != 1 || rec.events[0].StatusCode != 499 {
		t.Fatalf("events = %+v, want one with status 499", rec.events)
	}
}

func TestCompletedStreamIsRecorded200(t *testing.T) {
	p := &stubProvider{items: []streamItem{{chunk: textChunk("ok")}, {err: io.EOF}}}
	rec := &fakeRecorder{}
	post(budgetServer(p, &fakeBudget{}, rec, nil), streamBody)
	if len(rec.events) != 1 || rec.events[0].StatusCode != 200 {
		t.Fatalf("events = %+v", rec.events)
	}
}

// A provider that always cuts its streams after one chunk is unhealthy even though every
// request starts fine: its breaker must open and requests then fail fast with 503.
func TestTruncatingProviderOpensBreaker(t *testing.T) {
	cut := func() *stubProvider {
		return &stubProvider{items: []streamItem{{chunk: textChunk("a")}, {err: &provider.Error{Provider: "stub", Err: errors.New("reset")}}}}
	}
	p := cut()
	h := budgetServerWith(p, &fakeBudget{}, &fakeRecorder{}, nil, metrics.New(), func(c *config.Config) {
		c.Breaker = config.Breaker{FailureThreshold: 3, Cooldown: config.Duration(time.Minute)}
	})
	for i := 0; i < 3; i++ {
		if rr := post(h, streamBody); rr.Code != http.StatusOK {
			t.Fatalf("stream %d: status %d", i, rr.Code)
		}
	}
	rr := post(h, streamBody)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("after 3 truncated streams: status %d, want 503 (breaker open)", rr.Code)
	}
}
