// Package server builds the gateway's HTTP server and middleware chain.
package server

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
)

// New returns the HTTP server for the public API port.
func New(cfg config.Server, log *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              cfg.Addr,
		Handler:           Handler(log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: it is a hard deadline on the whole response and would cut
		// off long SSE streams. Per-request deadlines come from request_timeout instead.
	}
}

// Handler returns the routed handler wrapped in the middleware chain.
func Handler(log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)

	// Request ID is outermost so every log line has it; the access log wraps recovery so
	// a recovered panic is logged as the 500 it produced.
	var h http.Handler = mux
	h = recoverer(log)(h)
	h = accessLog(log)(h)
	h = requestID(h)
	return h
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
}
