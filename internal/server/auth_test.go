package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

func authedServer(t *testing.T, buf *bytes.Buffer, checks ...Check) (h http.Handler, key string) {
	t.Helper()
	key, prefix := auth.GenerateKey()
	known := auth.Hash(key)
	authn := auth.New(func(_ context.Context, hash [32]byte) (auth.Principal, error) {
		if hash != known {
			return auth.Principal{}, auth.ErrUnknownKey
		}
		return auth.Principal{TeamName: "acme", KeyPrefix: prefix}, nil
	}, testLogger(buf), nil)
	cfg := &config.Config{
		Server: config.Server{MaxBodyBytes: 1 << 10, RequestTimeout: config.Duration(5 * time.Second)},
		Models: map[string][]config.Target{"smart": {{Provider: "stub", Model: "m"}}},
	}
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		return &api.ChatResponse{ID: "x", Object: "chat.completion"}, nil
	}}
	s := New(cfg, map[string]provider.Provider{"stub": p}, testLogger(buf), metrics.New())
	s.Auth = authn.Middleware
	s.Checks = checks
	return s.Handler(), key
}

func TestAuthOnlyGuardsV1(t *testing.T) {
	h, key := authedServer(t, &bytes.Buffer{})
	do := func(method, path, authz string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"model":"smart","messages":[{"role":"user","content":"hi"}]}`))
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	tests := []struct {
		name, method, path, authz string
		want                      int
	}{
		{"healthz open", "GET", "/healthz", "", 200},
		{"readyz open", "GET", "/readyz", "", 200},
		{"chat no key", "POST", "/v1/chat/completions", "", 401},
		{"models no key", "GET", "/v1/models", "", 401},
		{"chat bad key", "POST", "/v1/chat/completions", "Bearer lgw_bad", 401},
		{"chat good key", "POST", "/v1/chat/completions", "Bearer " + key, 200},
		{"models good key", "GET", "/v1/models", "Bearer " + key, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := do(tt.method, tt.path, tt.authz); got != tt.want {
				t.Fatalf("status = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestAuthLogFields(t *testing.T) {
	var buf bytes.Buffer
	h, key := authedServer(t, &buf)
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"smart","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	h.ServeHTTP(httptest.NewRecorder(), req)

	if strings.Contains(buf.String(), key) {
		t.Fatal("full key leaked into logs")
	}
	seen := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		if m["msg"] == "request" || m["msg"] == "chat routed" {
			seen[m["msg"].(string)] = m["team"] == "acme" && m["key_prefix"] == key[:auth.PrefixLen]
		}
	}
	if !seen["request"] || !seen["chat routed"] {
		t.Fatalf("team/key_prefix missing from access log or chat routed line: %v\n%s", seen, buf.String())
	}
}

func TestReadyz(t *testing.T) {
	ok := Check{Name: "postgres", Fn: func(context.Context) error { return nil }}
	down := Check{Name: "postgres", Fn: func(context.Context) error { return errors.New("dial tcp 10.0.0.1:5432: refused") }}
	slow := Check{Name: "postgres", Fn: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}

	tests := []struct {
		name   string
		checks []Check
		code   int
		body   map[string]string
	}{
		{"no checks", nil, 200, map[string]string{"status": "ready"}},
		{"ok", []Check{ok}, 200, map[string]string{"status": "ready"}},
		{"down", []Check{down}, 503, map[string]string{"status": "not_ready", "postgres": "unavailable"}},
		{"timeout", []Check{slow}, 503, map[string]string{"status": "not_ready", "postgres": "unavailable"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			h, _ := authedServer(t, &buf, tt.checks...)
			rr := httptest.NewRecorder()
			start := time.Now()
			h.ServeHTTP(rr, httptest.NewRequest("GET", "/readyz", nil))
			if time.Since(start) > 3*time.Second {
				t.Fatal("readyz did not enforce its timeout")
			}
			var got map[string]string
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if rr.Code != tt.code || len(got) != len(tt.body) || got["status"] != tt.body["status"] || got["postgres"] != tt.body["postgres"] {
				t.Fatalf("got %d %v, want %d %v", rr.Code, got, tt.code, tt.body)
			}
			if strings.Contains(rr.Body.String(), "10.0.0.1") {
				t.Fatal("readyz leaked error detail")
			}
		})
	}
}
