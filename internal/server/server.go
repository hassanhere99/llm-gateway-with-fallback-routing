// Package server builds the gateway's HTTP server and middleware chain.
package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/router"
)

// maxHeaderBytes is far below net/http's 1 MiB default; an API key and a few headers are
// all a legitimate client sends.
const maxHeaderBytes = 32 << 10

// Check is a named readiness probe, e.g. "postgres" or "redis".
type Check struct {
	Name string
	Fn   func(ctx context.Context) error
}

// Server holds the dependencies of the HTTP handlers.
type Server struct {
	// Auth wraps the /v1 routes. cmd/gateway always sets it; it is nil only in tests of
	// handlers that are not about authentication.
	Auth func(http.Handler) http.Handler
	// Checks are run by /readyz.
	Checks []Check
	// Limiter enforces per-team RPM/TPM. cmd/gateway always sets it; nil (tests that are
	// not about rate limiting) disables the check.
	Limiter RateLimiter
	// Budget reserves and settles monthly spend; nil disables budget enforcement (tests).
	Budget Budgeter
	// Ledger receives one usage event per request that reached the router; nil drops them.
	Ledger UsageRecorder

	cfg     *config.Config
	metrics *metrics.Metrics
	router  *router.Router
	log     *slog.Logger
	started time.Time

	usageEstimated atomic.Int64
}

// New returns a Server. providers is keyed by the provider names used in cfg.
func New(cfg *config.Config, providers map[string]provider.Provider, log *slog.Logger, m *metrics.Metrics) *Server {
	return &Server{cfg: cfg, metrics: m, router: router.New(cfg, providers, log, m), log: log, started: time.Now()}
}

// BreakerState returns a provider's breaker state as the gateway_breaker_state value.
func (s *Server) BreakerState(providerName string) float64 {
	st, _ := s.router.BreakerState(providerName)
	return float64(st)
}

// HTTP returns the http.Server for the public API port.
func (s *Server) HTTP() *http.Server {
	return &http.Server{
		Addr:              s.cfg.Server.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
		// No WriteTimeout: it is a hard deadline on the whole response and would cut
		// off long SSE streams. Per-request deadlines come from request_timeout instead.
	}
}

// Handler returns the routed handler wrapped in the middleware chain.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.Handle("POST /v1/chat/completions", s.protect(s.handleChat))
	mux.Handle("GET /v1/models", s.protect(s.handleModels))

	// Request ID is outermost so every log line has it; the access log wraps recovery so
	// a recovered panic is logged as the 500 it produced.
	h := bodyLimit(s.cfg.Server.MaxBodyBytes)(mux)
	h = recoverer(s.log)(h)
	h = accessLog(s.log)(h)
	h = requestID(h)
	return h
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
}

// protect puts the /v1 routes behind authentication; health and readiness stay open.
func (s *Server) protect(h http.HandlerFunc) http.Handler {
	if s.Auth == nil {
		return h
	}
	return s.Auth(annotate(h))
}

const readyCheckTimeout = time.Second

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	body := map[string]string{"status": "ready"}
	code := http.StatusOK
	for _, c := range s.Checks {
		ctx, cancel := context.WithTimeout(r.Context(), readyCheckTimeout)
		err := c.Fn(ctx)
		cancel()
		if err != nil {
			// The detail goes to the log; /readyz is unauthenticated so it only says which dependency.
			s.log.WarnContext(r.Context(), "readiness check failed", "check", c.Name, "error", err)
			body[c.Name] = "unavailable"
			body["status"] = "not_ready"
			code = http.StatusServiceUnavailable
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
