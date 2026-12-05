package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestObserveRequest(t *testing.T) {
	m := New()
	m.ObserveRequest("acme", "smart", "openai", 200, 1500*time.Millisecond, 10, 20, 2_500_000)
	m.ObserveRequest("acme", "smart", "", 502, time.Second, 0, 0, 0)
	if got := testutil.ToFloat64(m.Requests.WithLabelValues("acme", "smart", "openai", "200")); got != 1 {
		t.Fatalf("200 = %v", got)
	}
	if got := testutil.ToFloat64(m.Requests.WithLabelValues("acme", "smart", NoProvider, "502")); got != 1 {
		t.Fatalf("502 = %v", got)
	}
	if got := testutil.ToFloat64(m.CostUSD.WithLabelValues("acme", "openai")); got != 2.5 {
		t.Fatalf("cost = %v, want 2.5 USD from 2.5M micro-USD", got)
	}
	if got := testutil.ToFloat64(m.Tokens.WithLabelValues("acme", "openai", "completion")); got != 20 {
		t.Fatalf("completion = %v", got)
	}
	if n := testutil.CollectAndCount(m.Tokens); n != 2 {
		t.Fatalf("token series = %d, want 2 (unanswered requests add none)", n)
	}
}

func TestBreakerGaugeAndCounterFuncsReadLive(t *testing.T) {
	m := New()
	state := map[string]float64{"a": 0, "b": 2}
	m.RegisterBreakers([]string{"a", "b"}, func(p string) float64 { return state[p] })
	var dropped, estimated int64
	m.RegisterCounters(func() int64 { return dropped }, func() int64 { return estimated })

	scrape := func() string {
		rec := httptest.NewRecorder()
		m.HTTP(":0").Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}
	out := scrape()
	for _, want := range []string{`gateway_breaker_state{provider="a"} 0`, `gateway_breaker_state{provider="b"} 2`, "gateway_ledger_dropped_total 0", "go_goroutines", "process_"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	state["a"], dropped, estimated = 1, 7, 3
	out = scrape()
	for _, want := range []string{`gateway_breaker_state{provider="a"} 1`, "gateway_ledger_dropped_total 7", "gateway_usage_estimated_total 3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q after change", want)
		}
	}
}

func TestMetricsServerServesOnlyMetrics(t *testing.T) {
	h := New().HTTP(":0").Handler
	for path, want := range map[string]int{"/metrics": 200, "/v1/chat/completions": 404, "/": 404} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Fatalf("%s = %d, want %d", path, rec.Code, want)
		}
	}
}
