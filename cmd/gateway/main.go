// Command gateway is the LLM gateway entrypoint. It only wires dependencies together.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/budget"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider/anthropic"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider/openai"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/ratelimit"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/redisx"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/server"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/store"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "healthcheck":
		err = healthcheck()
	case "migrate":
		err = runMigrate(os.Args[2:])
	case "teams":
		err = runTeams(os.Args[2:])
	case "keys":
		err = runKeys(os.Args[2:])
	case "usage":
		err = runUsage(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (want serve, migrate, teams, keys, usage or healthcheck)\n", cmd)
		os.Exit(2)
	}
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newLogger() *slog.Logger {
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("LOG_LEVEL"))); err != nil {
		level = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

func serve() error {
	log := newLogger()
	path := os.Getenv("GATEWAY_CONFIG")
	if path == "" {
		path = "config.yaml"
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}

	providers, err := buildProviders(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// No auto-migrate: schema changes are an explicit `gateway migrate` step.
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	st := store.New(pool)

	authn := auth.New(func(ctx context.Context, h [32]byte) (auth.Principal, error) {
		p, err := st.LookupKey(ctx, h)
		if errors.Is(err, store.ErrNotFound) {
			return auth.Principal{}, auth.ErrUnknownKey
		}
		return p, err
	}, log, nil)

	// One pool for the limiter, the budget counters and the readiness check.
	rdb, err := redisx.Open(ctx, os.Getenv("REDIS_URL"))
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()
	limiter := ratelimit.New(rdb)
	spend := budget.New(rdb, st, nil)

	// Closed explicitly after the HTTP server drains (so in-flight requests' events are
	// queued first); the defer covers early error returns and is a no-op after that.
	ledger := budget.NewWriter(st, cfg.Ledger, log)
	defer closeLedger(ledger, log, cfg.Server.ShutdownTimeout.Std())

	m := metrics.New()
	app := server.New(cfg, providers, log, m)
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	m.RegisterBreakers(names, app.BreakerState)
	m.RegisterCounters(ledger.Dropped, app.UsageEstimated)
	app.Auth = authn.Middleware
	app.Limiter = limiter
	app.Budget = spend
	app.Ledger = ledger
	app.Checks = []server.Check{{Name: "postgres", Fn: st.Ping}, {Name: "redis", Fn: func(ctx context.Context) error { return redisx.Ping(ctx, rdb) }}}
	srv := app.HTTP()
	// Own listener so metrics are never reachable through the public port.
	msrv := m.HTTP(cfg.Server.MetricsAddr)
	errc := make(chan error, 1)
	merrc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr)
		errc <- srv.ListenAndServe()
	}()
	go func() {
		log.Info("metrics listening", "addr", msrv.Addr)
		merrc <- msrv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return fmt.Errorf("server: %w", err)
	case err := <-merrc:
		return fmt.Errorf("metrics server: %w", err)
	case <-ctx.Done():
	}

	// Order matters: stop accepting and drain requests first (their usage events are
	// queued as they finish), then flush the ledger, then close the stores it and the
	// handlers depend on. Metrics stay up until last so the final drain is scrapeable.
	log.Info("shutting down")
	timeout := cfg.Server.ShutdownTimeout.Std()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// Streams that outlive shutdown_timeout are cut so the process can exit.
		log.Warn("in-flight requests did not drain in time; closing connections", "error", err)
		_ = srv.Close()
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("server: %w", err)
	}
	closeLedger(ledger, log, timeout)
	if err := rdb.Close(); err != nil {
		log.Warn("closing redis", "error", err)
	}
	pool.Close()
	if err := msrv.Shutdown(shutdownCtx); err != nil {
		_ = msrv.Close()
	}
	if err := <-merrc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("metrics server: %w", err)
	}
	log.Info("stopped")
	return nil
}

func closeLedger(w *budget.Writer, log *slog.Logger, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := w.Close(ctx); err != nil {
		log.Error("usage ledger did not flush before the deadline", "error", err)
	}
	if n := w.Dropped(); n > 0 {
		log.Warn("usage events were dropped", "count", n)
	}
}

// buildProviders constructs an adapter for every provider that some model target uses.
func buildProviders(cfg *config.Config) (map[string]provider.Provider, error) {
	out := make(map[string]provider.Provider)
	for _, targets := range cfg.Models {
		for _, t := range targets {
			if _, done := out[t.Provider]; done {
				continue
			}
			pc := cfg.Providers[t.Provider]
			switch pc.Type {
			case config.TypeOpenAI:
				out[t.Provider] = openai.New(t.Provider, pc.BaseURL, pc.APIKey())
			case config.TypeAnthropic:
				out[t.Provider] = anthropic.New(t.Provider, pc.BaseURL, pc.APIKey())
			default:
				return nil, fmt.Errorf("provider %q: unknown type %q", t.Provider, pc.Type)
			}
		}
	}
	return out, nil
}

const defaultPort = "8080"

// healthcheckPort picks the port to probe: an explicit GATEWAY_HEALTHCHECK_ADDR (a port)
// wins, otherwise the port of server.addr from the config the container was started
// with, so a non-default addr does not leave the container permanently unhealthy.
func healthcheckPort() string {
	if p := os.Getenv("GATEWAY_HEALTHCHECK_ADDR"); p != "" {
		return p
	}
	path := os.Getenv("GATEWAY_CONFIG")
	if path == "" {
		path = "config.yaml"
	}
	cfg, err := config.Load(path)
	if err != nil {
		return defaultPort
	}
	return portOf(cfg.Server.Addr)
}

// portOf extracts the port from a listen address such as ":8080" or "0.0.0.0:9000".
func portOf(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return defaultPort
	}
	return port
}

// healthcheck exists because the distroless image has no curl for Docker HEALTHCHECK.
func healthcheck() error {
	addr := healthcheckPort()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", addr)+"/healthz", nil)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: status %d", resp.StatusCode)
	}
	return nil
}
