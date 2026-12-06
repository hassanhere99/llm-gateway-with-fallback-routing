// Package metrics defines the gateway's Prometheus metrics on a dedicated registry.
//
// Labels stay low-cardinality on purpose: team is the team name, never a key id, key
// prefix or request id.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NoProvider is the provider label of requests that no provider answered.
const NoProvider = "none"

// Metrics holds every collector the gateway updates.
type Metrics struct {
	Registry *prometheus.Registry

	// Requests counts finished requests by the outcome recorded in the usage ledger, so a
	// stream that failed after its 200 status line shows up as 502.
	Requests       *prometheus.CounterVec
	Duration       *prometheus.HistogramVec
	TTFT           *prometheus.HistogramVec
	Tokens         *prometheus.CounterVec
	CostUSD        *prometheus.CounterVec
	Failovers      *prometheus.CounterVec
	RateLimited    *prometheus.CounterVec
	BudgetRejected *prometheus.CounterVec
}

// New builds the metrics on a fresh registry that also carries the Go runtime and
// process collectors.
func New() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	f := func(name, help string, labels ...string) *prometheus.CounterVec {
		c := prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
		reg.MustRegister(c)
		return c
	}
	h := func(name, help string, buckets []float64) *prometheus.HistogramVec {
		v := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Help: help, Buckets: buckets}, []string{"alias", "provider"})
		reg.MustRegister(v)
		return v
	}
	return &Metrics{
		Registry:       reg,
		Requests:       f("gateway_requests_total", "Finished chat requests by outcome status as recorded in the ledger.", "team", "alias", "provider", "code"),
		Duration:       h("gateway_request_duration_seconds", "Chat request duration.", []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 40, 80, 120}),
		TTFT:           h("gateway_time_to_first_token_seconds", "Time until the first content-bearing streamed chunk reached the gateway, including failover.", []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20}),
		Tokens:         f("gateway_tokens_total", "Tokens billed, prompt and completion.", "team", "provider", "kind"),
		CostUSD:        f("gateway_cost_usd_total", "Cost in USD.", "team", "provider"),
		Failovers:      f("gateway_failovers_total", "Attempts that failed over to the next target.", "alias", "from_provider", "reason"),
		RateLimited:    f("gateway_ratelimited_total", "Requests rejected by the rate limiter.", "team", "kind"),
		BudgetRejected: f("gateway_budget_rejected_total", "Requests rejected for exceeding the monthly budget.", "team"),
	}
}

// ObserveRequest records a finished request. costMicro is micro-USD.
func (m *Metrics) ObserveRequest(team, alias, provider string, code int, d time.Duration, promptTokens, completionTokens int, costMicro int64) {
	if provider == "" {
		provider = NoProvider
	}
	m.Requests.WithLabelValues(team, alias, provider, itoa(code)).Inc()
	m.Duration.WithLabelValues(alias, provider).Observe(d.Seconds())
	if provider == NoProvider {
		return
	}
	m.Tokens.WithLabelValues(team, provider, "prompt").Add(float64(promptTokens))
	m.Tokens.WithLabelValues(team, provider, "completion").Add(float64(completionTokens))
	m.CostUSD.WithLabelValues(team, provider).Add(float64(costMicro) / 1e6)
}

// RegisterBreakers exposes gateway_breaker_state{provider} (0 closed, 1 half-open,
// 2 open), read live from state at scrape time.
func (m *Metrics) RegisterBreakers(providers []string, state func(provider string) float64) {
	for _, name := range providers {
		m.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "gateway_breaker_state",
			Help:        "Circuit breaker state: 0 closed, 1 half-open, 2 open.",
			ConstLabels: prometheus.Labels{"provider": name},
		}, func() float64 { return state(name) }))
	}
}

// RegisterCounters exposes the existing atomic counters instead of counting twice.
func (m *Metrics) RegisterCounters(ledgerDropped, usageEstimated func() int64) {
	m.Registry.MustRegister(
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "gateway_ledger_dropped_total", Help: "Usage events lost to a full buffer or failed write.",
		}, func() float64 { return float64(ledgerDropped()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "gateway_usage_estimated_total", Help: "Responses whose cost used our token estimate because the provider reported no usage.",
		}, func() float64 { return float64(usageEstimated()) }),
	)
}

// HTTP returns the server for the metrics port, which is never the public one.
func (m *Metrics) HTTP(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{}))
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
