package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/budget"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/ratelimit"
)

// histCount returns how many observations the named histogram has across all series.
func histCount(t *testing.T, m *metrics.Metrics, name string) uint64 {
	t.Helper()
	fams, err := m.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var n uint64
	for _, f := range fams {
		if f.GetName() == name {
			for _, mm := range f.GetMetric() {
				n += mm.GetHistogram().GetSampleCount()
			}
		}
	}
	return n
}

func TestMetricsSuccess(t *testing.T) {
	m := metrics.New()
	p := &stubProvider{chat: func(_ context.Context, _ string, _ *api.ChatRequest) (*api.ChatResponse, error) {
		return usageResp(1_000_000, 500_000), nil
	}}
	rr := post(budgetServerWith(p, &fakeBudget{}, &fakeRecorder{}, nil, m), chatBody)
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	if got := testutil.ToFloat64(m.Requests.WithLabelValues("acme", "smart", "stub", "200")); got != 1 {
		t.Fatalf("requests_total = %v", got)
	}
	if got := histCount(t, m, "gateway_request_duration_seconds"); got != 1 {
		t.Fatalf("duration observations = %d", got)
	}
	if got := testutil.ToFloat64(m.Tokens.WithLabelValues("acme", "stub", "prompt")); got != 1_000_000 {
		t.Fatalf("prompt tokens = %v", got)
	}
	if got := testutil.ToFloat64(m.Tokens.WithLabelValues("acme", "stub", "completion")); got != 500_000 {
		t.Fatalf("completion tokens = %v", got)
	}
	// 1M in at $1 + 0.5M out at $2 per 1M.
	if got := testutil.ToFloat64(m.CostUSD.WithLabelValues("acme", "stub")); got != 2 {
		t.Fatalf("cost = %v USD, want 2", got)
	}
}

func TestMetricsStreamTTFTAndMidStreamFailure(t *testing.T) {
	m := metrics.New()
	p := &stubProvider{items: []streamItem{{chunk: textChunk("a")}, {err: &provider.Error{Provider: "stub", Err: errors.New("reset")}}}}
	rr := post(budgetServerWith(p, &fakeBudget{}, &fakeRecorder{}, nil, m), streamBody)
	if rr.Code != 200 {
		t.Fatalf("client status %d", rr.Code)
	}
	if got := testutil.ToFloat64(m.Requests.WithLabelValues("acme", "smart", "stub", "502")); got != 1 {
		t.Fatalf("502 series = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.Requests.WithLabelValues("acme", "smart", "stub", "200")); got != 0 {
		t.Fatalf("200 series = %v, want 0 for a failed stream", got)
	}
	if got := histCount(t, m, "gateway_time_to_first_token_seconds"); got != 1 {
		t.Fatalf("ttft observations = %d", got)
	}
}

func TestMetricsFailover(t *testing.T) {
	m := metrics.New()
	p := &seqProvider{errs: []error{
		&provider.Error{Provider: "stub", StatusCode: 503}, nil, // request 1: first target fails, second answers
		&provider.Error{Provider: "stub", StatusCode: 429}, nil,
	}}
	h := budgetServerWith(p, &fakeBudget{}, &fakeRecorder{}, nil, m)
	for i := 0; i < 2; i++ {
		if rr := post(h, chatBody); rr.Code != 200 {
			t.Fatalf("status %d", rr.Code)
		}
	}
	for _, reason := range []string{"5xx", "429"} {
		if got := testutil.ToFloat64(m.Failovers.WithLabelValues("smart", "stub", reason)); got != 1 {
			t.Fatalf("failovers{%s} = %v", reason, got)
		}
	}
}

func TestMetricsAllFailedHasNoProvider(t *testing.T) {
	m := metrics.New()
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return nil, &provider.Error{Provider: "stub", StatusCode: 500}
	}}
	post(budgetServerWith(p, &fakeBudget{}, &fakeRecorder{}, nil, m), chatBody)
	if got := testutil.ToFloat64(m.Requests.WithLabelValues("acme", "smart", metrics.NoProvider, "502")); got != 1 {
		t.Fatalf("requests{none,502} = %v", got)
	}
	if got := testutil.ToFloat64(m.Failovers.WithLabelValues("smart", "stub", "5xx")); got != 1 {
		t.Fatalf("failovers = %v (first target of two failed over)", got)
	}
}

func TestMetricsRateLimitAndBudgetRejections(t *testing.T) {
	m := metrics.New()
	p := &stubProvider{}
	tests := []struct {
		res  ratelimit.Result
		kind string
	}{
		{ratelimit.Result{Reason: ratelimit.ReasonRPM, RetryAfter: time.Second}, "rpm"},
		{ratelimit.Result{Reason: ratelimit.ReasonTPM, RetryAfter: time.Second}, "tpm"},
		{ratelimit.Result{Reason: ratelimit.ReasonTooLarge}, "tpm"},
		{ratelimit.Result{Reason: ratelimit.ReasonBlocked, RPMLimit: 0, TPMLimit: 5}, "rpm"},
		{ratelimit.Result{Reason: ratelimit.ReasonBlocked, RPMLimit: 5, TPMLimit: 0}, "tpm"},
	}
	want := map[string]float64{}
	for _, tt := range tests {
		post(budgetServerWith(p, &fakeBudget{}, &fakeRecorder{}, &fakeLimiter{res: tt.res}, m), chatBody)
		want[tt.kind]++
	}
	for kind, n := range want {
		if got := testutil.ToFloat64(m.RateLimited.WithLabelValues("acme", kind)); got != n {
			t.Fatalf("ratelimited{%s} = %v, want %v", kind, got, n)
		}
	}

	fb := &fakeBudget{err: &budget.ExceededError{}}
	post(budgetServerWith(p, fb, &fakeRecorder{}, nil, m), chatBody)
	if got := testutil.ToFloat64(m.BudgetRejected.WithLabelValues("acme")); got != 1 {
		t.Fatalf("budget_rejected = %v", got)
	}
	// A budget outage is a 503, not a budget rejection.
	post(budgetServerWith(p, &fakeBudget{err: errors.New("redis down")}, &fakeRecorder{}, nil, m), chatBody)
	if got := testutil.ToFloat64(m.BudgetRejected.WithLabelValues("acme")); got != 1 {
		t.Fatalf("budget_rejected = %v after an outage", got)
	}
}

func TestMetricsLabelsNeverContainKeyIdentity(t *testing.T) {
	m := metrics.New()
	p := &stubProvider{items: []streamItem{{chunk: textChunk("a")}, {err: io.EOF}}}
	post(budgetServerWith(p, &fakeBudget{}, &fakeRecorder{}, nil, m), streamBody)
	post(budgetServerWith(p, &fakeBudget{err: &budget.ExceededError{}}, &fakeRecorder{}, nil, m), chatBody)
	rec := httptest.NewRecorder()
	m.HTTP(":0").Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `team="acme"`) {
		t.Fatalf("no team label in output:\n%s", body)
	}
	for _, secret := range []string{"key-1", "lgw_abcd", "team-1", "request_id"} {
		if strings.Contains(body, secret) {
			t.Fatalf("metrics output leaks %q", secret)
		}
	}
}
