// Package server builds the gateway's HTTP server and middleware chain.
package server

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/router"
)

// Server holds the dependencies of the HTTP handlers.
type Server struct {
	cfg     *config.Config
	router  *router.Router
	log     *slog.Logger
	started time.Time
}

// New returns a Server. providers is keyed by the provider names used in cfg.
func New(cfg *config.Config, providers map[string]provider.Provider, log *slog.Logger) *Server {
	return &Server{cfg: cfg, router: router.New(cfg, providers, log), log: log, started: time.Now()}
}

// HTTP returns the http.Server for the public API port.
func (s *Server) HTTP() *http.Server {
	return &http.Server{
		Addr:              s.cfg.Server.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: it is a hard deadline on the whole response and would cut
		// off long SSE streams. Per-request deadlines come from request_timeout instead.
	}
}

// Handler returns the routed handler wrapped in the middleware chain.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	mux.HandleFunc("GET /v1/models", s.handleModels)

	// Request ID is outermost so every log line has it; the access log wraps recovery so
	// a recovered panic is logged as the 500 it produced.
	var h http.Handler = mux
	h = recoverer(s.log)(h)
	h = accessLog(s.log)(h)
	h = requestID(h)
	return h
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
}
