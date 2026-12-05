package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGenerateKey(t *testing.T) {
	re := regexp.MustCompile(`^lgw_[A-Za-z0-9_-]{43}$`)
	seen := map[string]bool{}
	for range 100 {
		k, prefix := GenerateKey()
		if !re.MatchString(k) {
			t.Fatalf("key %q has wrong format", k)
		}
		if len(prefix) != PrefixLen || !strings.HasPrefix(k, prefix) {
			t.Fatalf("prefix %q for key %q", prefix, k)
		}
		if seen[k] {
			t.Fatalf("duplicate key %q", k)
		}
		seen[k] = true
		if _, ok := ParseBearer("Bearer " + k); !ok {
			t.Fatalf("generated key rejected by ParseBearer")
		}
	}
}

func TestHash(t *testing.T) {
	a, b := Hash("lgw_a"), Hash("lgw_a")
	if a != b || a == Hash("lgw_b") {
		t.Fatal("hash must be deterministic and input-sensitive")
	}
	// sha256("abc")
	if got := Hash("abc"); got[0] != 0xba || got[1] != 0x78 || got[31] != 0xad {
		t.Fatalf("not sha256: %x", got)
	}
}

func TestParseBearer(t *testing.T) {
	good, _ := GenerateKey()
	tests := []struct {
		name, header string
		ok           bool
	}{
		{"valid", "Bearer " + good, true},
		{"scheme case-insensitive", "bearer " + good, true},
		{"empty", "", false},
		{"no scheme", good, false},
		{"basic", "Basic " + good, false},
		{"scheme only", "Bearer", false},
		{"empty key", "Bearer ", false},
		{"wrong prefix", "Bearer sk-" + strings.Repeat("a", 43), false},
		{"too short", "Bearer " + good[:20], false},
		{"too long", "Bearer " + good + "x", false},
		{"inner space", "Bearer " + good[:10] + " " + good[11:], false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, ok := ParseBearer(tt.header)
			if ok != tt.ok || (ok && k != good) {
				t.Fatalf("ParseBearer(%q) = %q, %v", tt.header, k, ok)
			}
		})
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestCacheTTLs(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newCache(clk.now)
	hit, miss := Hash("hit"), Hash("miss")
	c.put(hit, Principal{TeamName: "a"}, true)
	c.put(miss, Principal{}, false)

	clk.advance(negativeTTL - time.Nanosecond)
	if _, ok := c.get(miss); !ok {
		t.Fatal("negative entry expired early")
	}
	clk.advance(time.Nanosecond)
	if _, ok := c.get(miss); ok {
		t.Fatal("negative entry should expire after 5s")
	}
	if e, ok := c.get(hit); !ok || e.p.TeamName != "a" {
		t.Fatal("positive entry should still be live at 5s")
	}
	clk.advance(hitTTL - negativeTTL)
	if _, ok := c.get(hit); ok {
		t.Fatal("positive entry should expire after 30s")
	}
}

func TestCacheSizeBound(t *testing.T) {
	c := newCache(time.Now)
	for i := range maxEntries {
		c.put(Hash(string(rune(i))+"x"+strings.Repeat("k", i%7)), Principal{}, false)
	}
	var h [32]byte
	h[0], h[1] = 0xff, 0xee
	c.put(h, Principal{}, true)
	if len(c.m) != 1 {
		t.Fatalf("cache should flush when full, has %d entries", len(c.m))
	}
	if _, ok := c.get(h); !ok {
		t.Fatal("new entry missing after flush")
	}
}

type harness struct {
	clk   *fakeClock
	calls atomic.Int32
	mu    sync.Mutex
	err   error
	auth  *Authenticator
	key   string
	logs  *bytes.Buffer
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{clk: &fakeClock{t: time.Unix(1000, 0)}, logs: &bytes.Buffer{}}
	h.key, _ = GenerateKey()
	known := Hash(h.key)
	h.auth = New(func(_ context.Context, hash [32]byte) (Principal, error) {
		h.calls.Add(1)
		if e := h.getErr(); e != nil {
			return Principal{}, e
		}
		if hash != known {
			return Principal{}, ErrUnknownKey
		}
		return Principal{TeamID: "t1", TeamName: "acme", KeyPrefix: h.key[:PrefixLen], RPMLimit: 5}, nil
	}, slog.New(slog.NewJSONHandler(h.logs, nil)), h.clk.now)
	return h
}

func (h *harness) getErr() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

func (h *harness) setErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err = err
}

func (h *harness) do(authz string) *httptest.ResponseRecorder {
	var seen *Principal
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := PrincipalFrom(r.Context()); ok {
			seen = &p
			_, _ = w.Write([]byte(p.TeamName))
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	rr := httptest.NewRecorder()
	h.auth.Middleware(next).ServeHTTP(rr, req)
	if rr.Code == http.StatusOK && seen == nil {
		panic("handler ran without principal")
	}
	return rr
}

func errCode(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct{ Error struct{ Code, Type string } }
	if err := json.Unmarshal(rr.Body.Bytes(), &b); err != nil {
		t.Fatalf("body %q: %v", rr.Body.String(), err)
	}
	return b.Error.Code
}

func TestMiddleware401(t *testing.T) {
	h := newHarness(t)
	other, _ := GenerateKey()
	for name, authz := range map[string]string{
		"missing":   "",
		"malformed": "Bearer nope",
		"basic":     "Basic abc",
		"unknown":   "Bearer " + other,
	} {
		t.Run(name, func(t *testing.T) {
			rr := h.do(authz)
			if rr.Code != http.StatusUnauthorized || errCode(t, rr) != "invalid_api_key" {
				t.Fatalf("got %d %s", rr.Code, rr.Body)
			}
		})
	}
	if h.calls.Load() != 1 {
		t.Fatalf("malformed/missing must not hit the store; calls = %d", h.calls.Load())
	}
}

func TestMiddlewareSuccessAndCache(t *testing.T) {
	h := newHarness(t)
	for range 3 {
		if rr := h.do("Bearer " + h.key); rr.Code != 200 || rr.Body.String() != "acme" {
			t.Fatalf("got %d %q", rr.Code, rr.Body)
		}
	}
	if h.calls.Load() != 1 {
		t.Fatalf("lookup calls = %d, want 1 (cached)", h.calls.Load())
	}
	h.clk.advance(hitTTL)
	h.do("Bearer " + h.key)
	if h.calls.Load() != 2 {
		t.Fatalf("lookup calls = %d, want 2 after TTL", h.calls.Load())
	}
}

func TestMiddlewareNegativeCache(t *testing.T) {
	h := newHarness(t)
	bad, _ := GenerateKey()
	for range 5 {
		h.do("Bearer " + bad)
	}
	if h.calls.Load() != 1 {
		t.Fatalf("bad key hit the store %d times, want 1", h.calls.Load())
	}
	h.clk.advance(negativeTTL)
	h.do("Bearer " + bad)
	if h.calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 after negative TTL", h.calls.Load())
	}
}

func TestMiddlewareStoreDown(t *testing.T) {
	h := newHarness(t)
	h.do("Bearer " + h.key) // warm the cache
	h.setErr(errors.New("connection refused"))

	if rr := h.do("Bearer " + h.key); rr.Code != 200 {
		t.Fatalf("cached key must keep working while the store is down, got %d", rr.Code)
	}

	other, _ := GenerateKey()
	rr := h.do("Bearer " + other)
	if rr.Code != http.StatusServiceUnavailable || errCode(t, rr) != "auth_unavailable" {
		t.Fatalf("uncached key: got %d %s", rr.Code, rr.Body)
	}
	if !strings.Contains(h.logs.String(), "auth lookup failed") || strings.Contains(h.logs.String(), other) {
		t.Fatalf("expected an error log without the key: %s", h.logs)
	}

	// Errors are not cached: once the store recovers the same key works at once.
	h.setErr(nil)
	if rr := h.do("Bearer " + h.key); rr.Code != 200 {
		t.Fatalf("got %d after recovery", rr.Code)
	}

	// After the TTL a down store means 503 even for a previously known key.
	h.setErr(errors.New("down"))
	h.clk.advance(hitTTL)
	if rr := h.do("Bearer " + h.key); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expired entry with store down: got %d", rr.Code)
	}
}
