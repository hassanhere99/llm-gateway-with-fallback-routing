package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
)

func testLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, nil))
}

func TestHealthz(t *testing.T) {
	rr := httptest.NewRecorder()
	New(&config.Config{}, nil, testLogger(&bytes.Buffer{}), metrics.New()).Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body["status"] != "ok" {
		t.Fatalf("body = %q (%v)", rr.Body.String(), err)
	}
}

func TestRequestID(t *testing.T) {
	tests := []struct {
		name     string
		incoming string
		wantSame bool
	}{
		{"honored", "abc-123", true},
		{"max length honored", strings.Repeat("a", 128), true},
		{"too long replaced", strings.Repeat("a", 129), false},
		{"space replaced", "has space", false},
		{"control char replaced", "bad\x01id", false},
		{"missing generated", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seen string
			h := requestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				seen = RequestIDFrom(r.Context())
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.incoming != "" {
				req.Header["X-Request-Id"] = []string{tt.incoming}
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			got := rr.Header().Get("X-Request-ID")
			if got == "" || got != seen {
				t.Fatalf("header %q, context %q", got, seen)
			}
			if tt.wantSame && got != tt.incoming {
				t.Fatalf("got %q, want %q", got, tt.incoming)
			}
			if !tt.wantSame && (got == tt.incoming || len(got) != 32) {
				t.Fatalf("expected generated 32-char id, got %q", got)
			}
		})
	}
}

func TestRecoverer(t *testing.T) {
	var buf bytes.Buffer
	log := testLogger(&buf)
	h := requestID(accessLog(log)(recoverer(log)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/x", nil))

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rr.Code)
	}
	var body struct {
		Error struct{ Message, Type string }
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if body.Error.Type != "server_error" || body.Error.Message == "" {
		t.Fatalf("body = %+v", body)
	}
	if !strings.Contains(buf.String(), `"status":500`) {
		t.Fatalf("access log missing 500: %s", buf.String())
	}
}

type flushRecorder struct {
	*httptest.ResponseRecorder
	flushed bool
}

func (f *flushRecorder) Flush() { f.flushed = true }

func TestStatusRecorder(t *testing.T) {
	under := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	rec := &statusRecorder{ResponseWriter: under, status: http.StatusOK}
	rec.WriteHeader(http.StatusTeapot)
	rec.WriteHeader(http.StatusOK) // ignored
	_, _ = rec.Write([]byte("hello"))
	rec.Flush()
	if rec.status != http.StatusTeapot || rec.bytes != 5 || !under.flushed {
		t.Fatalf("status=%d bytes=%d flushed=%v", rec.status, rec.bytes, under.flushed)
	}
	if rec.Unwrap() != http.ResponseWriter(under) {
		t.Fatal("Unwrap mismatch")
	}
}

func TestAccessLogFields(t *testing.T) {
	var buf bytes.Buffer
	h := New(&config.Config{}, nil, testLogger(&buf), metrics.New()).Handler()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"method", "path", "status", "duration_ms", "request_id", "bytes"} {
		if _, ok := line[k]; !ok {
			t.Errorf("missing field %q in %v", k, line)
		}
	}
}

func TestBodyLimitAppliesToEveryRoute(t *testing.T) {
	h := bodyLimit(8)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		}
	}))
	for _, tt := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, "/v1/chat/completions", strings.Repeat("x", 9), http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/any/future/route", strings.Repeat("x", 9), http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/v1/chat/completions", "12345678", http.StatusOK},
		{http.MethodGet, "/healthz", "", http.StatusOK},
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body)))
		if rr.Code != tt.want {
			t.Errorf("%s %s (%d bytes): status %d, want %d", tt.method, tt.path, len(tt.body), rr.Code, tt.want)
		}
	}
}

func TestHTTPServerLimits(t *testing.T) {
	srv := New(&config.Config{}, nil, testLogger(&bytes.Buffer{}), metrics.New()).HTTP()
	if srv.ReadHeaderTimeout == 0 || srv.ReadTimeout == 0 || srv.IdleTimeout == 0 {
		t.Errorf("missing read/idle timeouts: %+v", srv)
	}
	if srv.MaxHeaderBytes != maxHeaderBytes {
		t.Errorf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, maxHeaderBytes)
	}
	if srv.WriteTimeout != 0 {
		t.Error("WriteTimeout must stay unset: it would cut off long SSE streams")
	}
}
