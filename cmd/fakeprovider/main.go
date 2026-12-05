// Command fakeprovider is a deterministic OpenAI-compatible upstream for tests, compose,
// CI and chaos demos. Behaviour is selected by model name (fail-<status>, slow-<duration>,
// stream-cut-<n>) or globally at runtime through POST /control.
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
)

func main() {
	addr := os.Getenv("FAKE_ADDR")
	if addr == "" {
		addr = ":8081"
	}
	flag.StringVar(&addr, "addr", addr, "listen address (env FAKE_ADDR)")
	latency := flag.Duration("latency", envDuration("FAKE_LATENCY"), "fixed delay added to every chat response (env FAKE_LATENCY), so load tests measure gateway overhead against a realistic upstream")
	health := flag.Bool("healthcheck", false, "probe /healthz on the listen port and exit (distroless has no curl)")
	flag.Parse()

	var err error
	if *health {
		err = healthcheck(addr)
	} else {
		err = serve(addr, *latency)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func serve(addr string, latency time.Duration) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	f := newFake(log)
	f.latency = latency
	srv := &http.Server{
		Addr:              addr,
		Handler:           f.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		log.Info("fakeprovider listening", "addr", addr, "latency", latency.String())
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return fmt.Errorf("server: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("server: %w", err)
	}
	return nil
}

// envDuration returns the named variable as a duration, 0 when unset or invalid (an
// invalid value is reported by the flag parser only if passed as a flag).
func envDuration(name string) time.Duration {
	d, err := time.ParseDuration(os.Getenv(name))
	if err != nil || d < 0 {
		return 0
	}
	return d
}

func healthcheck(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("parsing addr %q: %w", addr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", port)+"/healthz", nil)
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
