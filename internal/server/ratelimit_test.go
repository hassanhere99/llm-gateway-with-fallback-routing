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
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/ratelimit"
)

type fakeLimiter struct {
	mu          sync.Mutex
	res         ratelimit.Result
	allowErr    error
	gotTeam     string
	gotCost     int
	debits      []int
	debitErr    error
	debitCtxErr []error
}

func (f *fakeLimiter) Allow(_ context.Context, team string, _, _, cost int) (ratelimit.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gotTeam, f.gotCost = team, cost
	return f.res, f.allowErr
}

func (f *fakeLimiter) Debit(ctx context.Context, _ string, _, tokens int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.debits = append(f.debits, tokens)
	f.debitCtxErr = append(f.debitCtxErr, ctx.Err())
	return f.debitErr
}

func okResult() ratelimit.Result {
	return ratelimit.Result{Allowed: true, RPMLimit: 60, TPMLimit: 1000, RPMRemaining: 59, TPMRemaining: 990}
}

// limitedServer wires a fake limiter behind a stub auth middleware that injects a
// Principal.
func limitedServer(p provider.Provider, lim *fakeLimiter) http.Handler {
	cfg := &config.Config{
		Server: config.Server{MaxBodyBytes: 1 << 10, RequestTimeout: config.Duration(5 * time.Second)},
		Models: map[string][]config.Target{"smart": {{Provider: "stub", Model: "m"}}},
	}
	s := New(cfg, map[string]provider.Provider{"stub": p}, testLogger(&bytes.Buffer{}), metrics.New())
	s.Limiter = lim
	s.Auth = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pr := auth.Principal{TeamID: "team-1", TeamName: "acme", RPMLimit: 60, TPMLimit: 1000}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), pr)))
		})
	}
	return s.Handler()
}

const chatBody = `{"model":"smart","messages":[{"role":"user","content":"hello world!"}]}` // 12 bytes: 3 + 4 tokens

func TestRateLimitRejections(t *testing.T) {
	tests := []struct {
		name       string
		res        ratelimit.Result
		wantCode   string
		wantRetry  string
		wantHeader bool
	}{
		{"rpm", ratelimit.Result{Reason: ratelimit.ReasonRPM, RetryAfter: 1500 * time.Millisecond, RPMLimit: 60, TPMLimit: 1000}, "rpm_exceeded", "2", true},
		{"tpm sub-second rounds up to 1", ratelimit.Result{Reason: ratelimit.ReasonTPM, RetryAfter: 10 * time.Millisecond, RPMLimit: 60, TPMLimit: 1000, TPMRemaining: 3}, "tpm_exceeded", "1", true},
		{"exact seconds", ratelimit.Result{Reason: ratelimit.ReasonRPM, RetryAfter: 20 * time.Second}, "rpm_exceeded", "20", true},
		{"too large has no retry", ratelimit.Result{Reason: ratelimit.ReasonTooLarge}, "request_too_large_for_tpm", "", false},
		{"blocked has no retry", ratelimit.Result{Reason: ratelimit.ReasonBlocked}, "rate_limit_blocked", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
				t.Fatal("provider must not be called when rate limited")
				return nil, nil
			}}
			lim := &fakeLimiter{res: tt.res}
			rr := post(limitedServer(p, lim), chatBody)
			if rr.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d", rr.Code)
			}
			d := errBody(t, rr)
			if d.Type != "rate_limit_error" || d.Code != tt.wantCode {
				t.Fatalf("error = %+v", d)
			}
			if got := rr.Header().Get("Retry-After"); got != tt.wantRetry {
				t.Fatalf("Retry-After = %q, want %q", got, tt.wantRetry)
			}
			if got := rr.Header().Get("x-ratelimit-limit-requests") != ""; got != tt.wantHeader {
				t.Fatalf("limit headers present = %v, want %v", got, tt.wantHeader)
			}
			if len(lim.debits) != 0 {
				t.Fatal("rejected request must not be debited")
			}
		})
	}
}

func TestRateLimitEstimateAndTeamPassed(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return &api.ChatResponse{Usage: &api.Usage{CompletionTokens: 5}}, nil
	}}
	lim := &fakeLimiter{res: okResult()}
	rr := post(limitedServer(p, lim), chatBody)
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if lim.gotTeam != "team-1" || lim.gotCost != 7 {
		t.Fatalf("team %q cost %d, want team-1 and 7", lim.gotTeam, lim.gotCost)
	}
}

func TestRateLimitHeadersOnSuccess(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return &api.ChatResponse{}, nil
	}}
	rr := post(limitedServer(p, &fakeLimiter{res: okResult()}), chatBody)
	want := map[string]string{
		"x-ratelimit-limit-requests":     "60",
		"x-ratelimit-remaining-requests": "59",
		"x-ratelimit-limit-tokens":       "1000",
		"x-ratelimit-remaining-tokens":   "990",
	}
	for k, v := range want {
		if got := rr.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestLimiterUnavailableFailsClosed(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		t.Fatal("provider must not be called when the limiter is down")
		return nil, nil
	}}
	rr := post(limitedServer(p, &fakeLimiter{allowErr: errors.New("connection refused")}), chatBody)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rr.Code)
	}
	if d := errBody(t, rr); d.Code != "rate_limiter_unavailable" {
		t.Fatalf("error = %+v", d)
	}
}

func TestInvalidRequestDoesNotConsumeQuota(t *testing.T) {
	lim := &fakeLimiter{res: okResult()}
	h := limitedServer(&stubProvider{}, lim)
	for _, body := range []string{`{`, `{"model":"nope","messages":[{"role":"user","content":"x"}]}`} {
		post(h, body)
	}
	if lim.gotTeam != "" {
		t.Fatal("limiter consulted for a request that was rejected as invalid")
	}
}

func TestDebitNonStreamUsesReportedUsage(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return &api.ChatResponse{
			Choices: []api.Choice{{Message: api.Message{Content: "0123456789012345678901234567890123456789"}}},
			Usage:   &api.Usage{PromptTokens: 9, CompletionTokens: 42, TotalTokens: 51},
		}, nil
	}}
	lim := &fakeLimiter{res: okResult()}
	post(limitedServer(p, lim), chatBody)
	if len(lim.debits) != 1 || lim.debits[0] != 42 {
		t.Fatalf("debits = %v, want [42]", lim.debits)
	}
}

func TestDebitNonStreamEstimatesWithoutUsage(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return &api.ChatResponse{Choices: []api.Choice{{Message: api.Message{Content: "01234567"}}}}, nil
	}}
	lim := &fakeLimiter{res: okResult()}
	post(limitedServer(p, lim), chatBody)
	if len(lim.debits) != 1 || lim.debits[0] != 2 {
		t.Fatalf("debits = %v, want [2]", lim.debits)
	}
}

func TestDebitStreamUsesUsageChunk(t *testing.T) {
	// Not asked for by the client, so stripped from the output, but still counted.
	p := &stubProvider{items: []streamItem{{chunk: textChunk("a")}, {chunk: usageChunk()}, {err: io.EOF}}}
	lim := &fakeLimiter{res: okResult()}
	rr := post(limitedServer(p, lim), `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if len(lim.debits) != 1 || lim.debits[0] != 2 { // usageChunk() reports 2 completion tokens
		t.Fatalf("debits = %v, want [2]", lim.debits)
	}
}

func TestDebitStreamEstimatesWhenUsageMissing(t *testing.T) {
	p := &stubProvider{items: []streamItem{{chunk: textChunk("0123")}, {chunk: textChunk("45678")}, {err: io.EOF}}}
	lim := &fakeLimiter{res: okResult()}
	post(limitedServer(p, lim), `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if len(lim.debits) != 1 || lim.debits[0] != 3 { // ceil(9/4)
		t.Fatalf("debits = %v, want [3]", lim.debits)
	}
}

func TestDebitAfterClientDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st := &stubStream{items: []streamItem{{chunk: textChunk("0123456789ab")}}, ctx: ctx}
	lim := &fakeLimiter{res: okResult()}
	h := limitedServer(&streamProvider{stubProvider: &stubProvider{}, st: st}, lim)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rr := &countingRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { h.ServeHTTP(rr, req); close(done) }()
	time.AfterFunc(50*time.Millisecond, cancel)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not stop")
	}
	if len(lim.debits) != 1 || lim.debits[0] != 3 { // ceil(12/4) of what was observed
		t.Fatalf("debits = %v, want [3]", lim.debits)
	}
	if err := lim.debitCtxErr[0]; err != nil {
		t.Fatalf("debit context should survive request cancellation, err = %v", err)
	}
}

func TestNoDebitWhenNothingProduced(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return nil, &provider.Error{Provider: "stub", StatusCode: 400, Message: "bad"}
	}}
	lim := &fakeLimiter{res: okResult()}
	rr := post(limitedServer(p, lim), chatBody)
	if rr.Code == 200 {
		t.Fatal("expected an error response")
	}
	// The fake records every call; Server asks for 0 tokens and the real limiter no-ops.
	for _, d := range lim.debits {
		if d != 0 {
			t.Fatalf("debits = %v, want only zero", lim.debits)
		}
	}
}
