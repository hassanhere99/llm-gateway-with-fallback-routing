package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

type stubProvider struct {
	chat      func(ctx context.Context, model string, req *api.ChatRequest) (*api.ChatResponse, error)
	streamErr error
	items     []streamItem // chunks, then a terminal error (io.EOF for a clean end)
	stream    *stubStream
	gotModel  string
}

type streamItem struct {
	chunk *api.ChatChunk
	err   error
}

type stubStream struct {
	items  []streamItem
	closed bool
	// block, when set, makes Recv wait for the context instead of returning items.
	ctx context.Context
}

func (s *stubStream) Recv() (*api.ChatChunk, error) {
	if len(s.items) == 0 {
		if s.ctx != nil {
			<-s.ctx.Done()
			return nil, &provider.Error{Provider: "stub", Err: s.ctx.Err()}
		}
		return nil, io.EOF
	}
	it := s.items[0]
	s.items = s.items[1:]
	return it.chunk, it.err
}

func (s *stubStream) Close() error { s.closed = true; return nil }

func (p *stubProvider) Chat(ctx context.Context, model string, req *api.ChatRequest) (*api.ChatResponse, error) {
	p.gotModel = model
	return p.chat(ctx, model, req)
}

func (p *stubProvider) ChatStream(_ context.Context, model string, _ *api.ChatRequest) (provider.Stream, error) {
	p.gotModel = model
	if p.streamErr != nil {
		return nil, p.streamErr
	}
	p.stream = &stubStream{items: p.items}
	return p.stream, nil
}

func textChunk(s string) *api.ChatChunk {
	return &api.ChatChunk{ID: "c", Object: "chat.completion.chunk", Choices: []api.ChunkChoice{{Delta: api.Delta{Content: s}}}}
}

func usageChunk() *api.ChatChunk {
	return &api.ChatChunk{ID: "c", Object: "chat.completion.chunk", Choices: []api.ChunkChoice{}, Usage: &api.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3}}
}

type countingRecorder struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *countingRecorder) Flush() { f.flushes++; f.ResponseRecorder.Flush() }

func testServer(p provider.Provider, mutate ...func(*config.Config)) http.Handler {
	cfg := &config.Config{
		Server:    config.Server{MaxBodyBytes: 1 << 10, RequestTimeout: config.Duration(5 * time.Second)},
		Providers: map[string]config.Provider{"stub": {Type: "openai", BaseURL: "http://x"}},
		Models: map[string][]config.Target{
			"smart": {{Provider: "stub", Model: "real-model"}, {Provider: "stub", Model: "second"}},
			"alpha": {{Provider: "stub", Model: "a"}},
		},
	}
	for _, m := range mutate {
		m(cfg)
	}
	return New(cfg, map[string]provider.Provider{"stub": p}, testLogger(&bytes.Buffer{}), metrics.New()).Handler()
}

func post(h http.Handler, body string) *countingRecorder {
	rr := &countingRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	return rr
}

func errBody(t *testing.T, rr *countingRecorder) api.ErrorDetail {
	t.Helper()
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q, want JSON error", ct)
	}
	if rr.Header().Get("Cache-Control") != "" {
		t.Fatal("SSE headers set on an error response")
	}
	var eb api.ErrorBody
	if err := json.Unmarshal(rr.Body.Bytes(), &eb); err != nil {
		t.Fatalf("body %q: %v", rr.Body.String(), err)
	}
	return eb.Error
}

func TestChatNonStream(t *testing.T) {
	p := &stubProvider{chat: func(_ context.Context, _ string, req *api.ChatRequest) (*api.ChatResponse, error) {
		return &api.ChatResponse{ID: "x", Object: "chat.completion", Model: "real-model",
			Choices: []api.Choice{{Message: api.Message{Role: "assistant", Content: api.Content("echo:" + string(req.Messages[0].Content))}, FinishReason: "stop"}},
			Usage:   &api.Usage{TotalTokens: 3}}, nil
	}}
	rr := post(testServer(p), `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d ct %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if got := rr.Header().Get("X-Gateway-Provider"); got != "stub/real-model" {
		t.Fatalf("X-Gateway-Provider = %q", got)
	}
	if p.gotModel != "real-model" {
		t.Fatalf("provider model = %q, want first target", p.gotModel)
	}
	var resp api.ChatResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Choices[0].Message.Content != "echo:hi" {
		t.Fatalf("resp = %s (%v)", rr.Body.String(), err)
	}
}

func TestChatStream(t *testing.T) {
	fin := "stop"
	items := []streamItem{{chunk: textChunk("a")}, {chunk: textChunk("b")}, {chunk: &api.ChatChunk{Choices: []api.ChunkChoice{{FinishReason: &fin}}}}, {chunk: usageChunk()}, {err: io.EOF}}
	tests := []struct {
		name       string
		body       string
		wantEvents int // data events before [DONE]
		wantUsage  bool
	}{
		{"usage stripped when not requested", `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`, 3, false},
		{"usage stripped when explicitly false", `{"model":"smart","stream":true,"stream_options":{"include_usage":false},"messages":[{"role":"user","content":"hi"}]}`, 3, false},
		{"usage kept when requested", `{"model":"smart","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, 4, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &stubProvider{items: items}
			rr := post(testServer(p), tt.body)
			if rr.Code != 200 {
				t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
			}
			h := rr.Header()
			if h.Get("Content-Type") != "text/event-stream" || h.Get("Cache-Control") != "no-cache" || h.Get("X-Accel-Buffering") != "no" {
				t.Fatalf("headers = %v", h)
			}
			events := strings.Split(strings.TrimSuffix(rr.Body.String(), "\n\n"), "\n\n")
			if events[len(events)-1] != "data: [DONE]" {
				t.Fatalf("stream does not end with [DONE]: %q", rr.Body.String())
			}
			events = events[:len(events)-1]
			if len(events) != tt.wantEvents {
				t.Fatalf("events = %d, want %d: %q", len(events), tt.wantEvents, rr.Body.String())
			}
			var sawUsage bool
			for _, e := range events {
				payload, ok := strings.CutPrefix(e, "data: ")
				if !ok {
					t.Fatalf("bad framing %q", e)
				}
				var c api.ChatChunk
				if err := json.Unmarshal([]byte(payload), &c); err != nil {
					t.Fatal(err)
				}
				sawUsage = sawUsage || c.Usage != nil
			}
			if sawUsage != tt.wantUsage {
				t.Fatalf("usage present = %v, want %v", sawUsage, tt.wantUsage)
			}
			if rr.flushes < len(events)+1 {
				t.Fatalf("flushes = %d, want at least one per event (%d)", rr.flushes, len(events)+1)
			}
			if !p.stream.closed {
				t.Fatal("stream not closed")
			}
		})
	}
}

func TestChatStreamErrorAfterFirstChunk(t *testing.T) {
	p := &stubProvider{items: []streamItem{{chunk: textChunk("a")}, {err: &provider.Error{Provider: "stub", Message: "secret detail", Err: errors.New("boom")}}}}
	rr := post(testServer(p), `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "[DONE]") || strings.Contains(body, "secret detail") {
		t.Fatalf("body = %q", body)
	}
	events := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
	if len(events) != 2 {
		t.Fatalf("events = %q", events)
	}
	var eb api.ErrorBody
	if err := json.Unmarshal([]byte(strings.TrimPrefix(events[1], "data: ")), &eb); err != nil || eb.Error.Type != "upstream_error" || eb.Error.Message == "" {
		t.Fatalf("final event = %q (%v)", events[1], err)
	}
	if !p.stream.closed {
		t.Fatal("stream not closed")
	}
}

func TestUpstreamErrorBeforeFirstByte(t *testing.T) {
	timeoutErr := &provider.Error{Provider: "stub", Timeout: true, Err: context.DeadlineExceeded}
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantType   string
	}{
		{"timeout", timeoutErr, 504, "upstream_error"},
		{"upstream 500", &provider.Error{Provider: "stub", StatusCode: 500, Message: "db exploded sk-123"}, 502, "upstream_error"},
		{"upstream 401", &provider.Error{Provider: "stub", StatusCode: 401, Message: "bad key sk-123"}, 502, "upstream_error"},
		{"upstream 429", &provider.Error{Provider: "stub", StatusCode: 429, Message: "slow"}, 502, "upstream_error"},
		{"network", &provider.Error{Provider: "stub", Err: errors.New("connection refused")}, 502, "upstream_error"},
		{"plain error", errors.New("weird"), 502, "upstream_error"},
		{"upstream 400", &provider.Error{Provider: "stub", StatusCode: 400, Message: "unknown parameter"}, 400, "invalid_request_error"},
		{"upstream 404", &provider.Error{Provider: "stub", StatusCode: 404, Message: "no such model"}, 404, "invalid_request_error"},
		{"upstream 413", &provider.Error{Provider: "stub", StatusCode: 413, Message: "too big"}, 413, "invalid_request_error"},
		{"upstream 422", &provider.Error{Provider: "stub", StatusCode: 422, Message: "unprocessable"}, 422, "invalid_request_error"},
	}
	for _, tt := range tests {
		for _, stream := range []string{"false", "true"} {
			t.Run(tt.name+"/stream="+stream, func(t *testing.T) {
				p := &stubProvider{
					chat:      func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) { return nil, tt.err },
					streamErr: tt.err,
				}
				rr := post(testServer(p), `{"model":"smart","stream":`+stream+`,"messages":[{"role":"user","content":"hi"}]}`)
				if rr.Code != tt.wantStatus {
					t.Fatalf("status = %d, want %d: %s", rr.Code, tt.wantStatus, rr.Body.String())
				}
				e := errBody(t, rr)
				if e.Type != tt.wantType {
					t.Fatalf("error = %+v", e)
				}
				if strings.Contains(rr.Body.String(), "sk-123") || strings.Contains(rr.Body.String(), "refused") {
					t.Fatalf("leaked upstream detail: %s", rr.Body.String())
				}
			})
		}
	}
}

func TestStreamRoleOnlyThenErrorFailsOver(t *testing.T) {
	role := &api.ChatChunk{ID: "c", Choices: []api.ChunkChoice{{Delta: api.Delta{Role: api.RoleAssistant}}}}
	p := &scriptedProvider{scripts: [][]streamItem{
		{{chunk: role}, {err: &provider.Error{Provider: "stub", StatusCode: 529}}},
		{{chunk: role}, {chunk: textChunk("hi")}, {err: io.EOF}},
	}}
	rr := post(testServer(p), `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := rr.Body.String()
	if rr.Code != 200 || rr.Header().Get("X-Gateway-Attempts") != "2" || strings.Contains(body, "upstream_error") ||
		strings.Count(body, `"role":"assistant"`) != 1 || !strings.Contains(body, `"content":"hi"`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("status %d headers %v body %s", rr.Code, rr.Header(), body)
	}
}

// scriptedProvider serves one script per ChatStream call.
type scriptedProvider struct {
	scripts [][]streamItem
	calls   int
}

func (p *scriptedProvider) Chat(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
	return nil, errors.New("not used")
}

func (p *scriptedProvider) ChatStream(context.Context, string, *api.ChatRequest) (provider.Stream, error) {
	i := min(p.calls, len(p.scripts)-1)
	p.calls++
	return &stubStream{items: append([]streamItem(nil), p.scripts[i]...)}, nil
}

func TestStreamFailsOnFirstRecv(t *testing.T) {
	tests := []struct {
		name  string
		items []streamItem
		want  int
	}{
		{"error", []streamItem{{err: &provider.Error{Provider: "stub", StatusCode: 0, Err: errors.New("reset")}}}, 502},
		{"timeout", []streamItem{{err: &provider.Error{Provider: "stub", Timeout: true}}}, 504},
		{"immediate EOF", []streamItem{{err: io.EOF}}, 502},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &stubProvider{items: tt.items}
			rr := post(testServer(p), `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if rr.Code != tt.want {
				t.Fatalf("status = %d, want %d", rr.Code, tt.want)
			}
			errBody(t, rr)
			if !p.stream.closed {
				t.Fatal("stream not closed")
			}
		})
	}
}

func TestStreamClientDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st := &stubStream{items: []streamItem{{chunk: textChunk("a")}}, ctx: ctx}
	p := &stubProvider{}
	h := testServer(&streamProvider{stubProvider: p, st: st})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rr := &countingRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { h.ServeHTTP(rr, req); close(done) }()
	time.AfterFunc(50*time.Millisecond, cancel)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not stop after client disconnect")
	}
	if !st.closed {
		t.Fatal("stream not closed")
	}
	if strings.Contains(rr.Body.String(), "error") || strings.Contains(rr.Body.String(), "[DONE]") {
		t.Fatalf("wrote to a disconnected client: %q", rr.Body.String())
	}
}

type streamProvider struct {
	*stubProvider
	st *stubStream
}

func (s *streamProvider) ChatStream(context.Context, string, *api.ChatRequest) (provider.Stream, error) {
	return s.st, nil
}

func TestRequestValidation(t *testing.T) {
	p := &stubProvider{chat: func(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
		t.Fatal("provider must not be called")
		return nil, nil
	}}
	h := testServer(p)
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"unknown alias", `{"model":"nope","messages":[{"role":"user","content":"hi"}]}`, 404, "model_not_found"},
		{"unsupported param", `{"model":"smart","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"}}`, 400, "unsupported_parameter"},
		{"tools", `{"model":"smart","messages":[{"role":"user","content":"hi"}],"tools":[]}`, 400, "unsupported_parameter"},
		{"n=2", `{"model":"smart","messages":[{"role":"user","content":"hi"}],"n":2}`, 400, "unsupported_parameter"},
		{"bad json", `{`, 400, "invalid_json"},
		{"no messages", `{"model":"smart","messages":[]}`, 400, "invalid_messages"},
		{"bad role", `{"model":"smart","messages":[{"role":"tool","content":"hi"}]}`, 400, "invalid_role"},
		{"image part", `{"model":"smart","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, 400, "unsupported_content_type"},
		{"too large", `{"model":"smart","messages":[{"role":"user","content":"` + strings.Repeat("x", 2000) + `"}]}`, 413, "request_too_large"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := post(h, tt.body)
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tt.wantStatus, rr.Body.String())
			}
			e := errBody(t, rr)
			if e.Code != tt.wantCode || e.Type != "invalid_request_error" || e.Message == "" {
				t.Fatalf("error = %+v", e)
			}
		})
	}
}

func TestRequestTimeoutApplied(t *testing.T) {
	var deadline time.Time
	p := &stubProvider{chat: func(ctx context.Context, _ string, _ *api.ChatRequest) (*api.ChatResponse, error) {
		deadline, _ = ctx.Deadline()
		return &api.ChatResponse{}, nil
	}}
	h := testServer(p, func(c *config.Config) { c.Server.RequestTimeout = config.Duration(time.Minute) })
	post(h, `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`)
	if d := time.Until(deadline); d <= 0 || d > time.Minute {
		t.Fatalf("deadline in %v", d)
	}
}

func TestModels(t *testing.T) {
	h := testServer(&stubProvider{})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	var list api.ModelList
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Object != "list" || len(list.Data) != 2 || list.Data[0].ID != "alpha" || list.Data[1].ID != "smart" {
		t.Fatalf("list = %+v", list)
	}
	for _, m := range list.Data {
		if m.Object != "model" || m.OwnedBy != "gateway" || m.Created == 0 {
			t.Fatalf("model = %+v", m)
		}
	}
}

// seqProvider answers per call from scripted results, so a test can give each target its
// own behaviour through one provider name.
type seqProvider struct {
	errs  []error // consumed one per call; nil means success
	calls int
	items []streamItem
}

func (p *seqProvider) next() error {
	i := p.calls
	p.calls++
	if i < len(p.errs) {
		return p.errs[i]
	}
	return nil
}

func (p *seqProvider) Chat(context.Context, string, *api.ChatRequest) (*api.ChatResponse, error) {
	if err := p.next(); err != nil {
		return nil, err
	}
	return &api.ChatResponse{ID: "x", Object: "chat.completion"}, nil
}

func (p *seqProvider) ChatStream(context.Context, string, *api.ChatRequest) (provider.Stream, error) {
	if err := p.next(); err != nil {
		return nil, err
	}
	return &stubStream{items: append([]streamItem(nil), p.items...)}, nil
}

func TestFailoverHeaders(t *testing.T) {
	e503 := &provider.Error{Provider: "stub", StatusCode: 503}
	streamOK := []streamItem{{chunk: textChunk("a")}, {err: io.EOF}}
	tests := []struct {
		name         string
		stream       bool
		errs         []error
		wantStatus   int
		wantProvider string
		wantAttempts string
		wantCode     string
	}{
		{"first answers", false, nil, 200, "stub/real-model", "1", ""},
		{"second answers", false, []error{e503}, 200, "stub/second", "2", ""},
		{"stream second answers", true, []error{e503}, 200, "stub/second", "2", ""},
		{"stream first answers", true, nil, 200, "stub/real-model", "1", ""},
		{"all fail", false, []error{e503, e503}, 502, "", "2", "upstream_failure"},
		{"client error stops", false, []error{&provider.Error{Provider: "stub", StatusCode: 400, Message: "bad"}}, 400, "", "1", "upstream_rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &seqProvider{errs: tt.errs, items: streamOK}
			rr := post(testServer(p), `{"model":"smart","stream":`+map[bool]string{true: "true", false: "false"}[tt.stream]+`,"messages":[{"role":"user","content":"hi"}]}`)
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("X-Gateway-Provider"); got != tt.wantProvider {
				t.Fatalf("X-Gateway-Provider = %q, want %q", got, tt.wantProvider)
			}
			if got := rr.Header().Get("X-Gateway-Attempts"); got != tt.wantAttempts {
				t.Fatalf("X-Gateway-Attempts = %q, want %q", got, tt.wantAttempts)
			}
			if tt.wantCode != "" {
				if e := errBody(t, rr); e.Code != tt.wantCode {
					t.Fatalf("error = %+v", e)
				}
			}
		})
	}
}

func TestAllProvidersUnavailable(t *testing.T) {
	e500 := &provider.Error{Provider: "stub", StatusCode: 500}
	p := &seqProvider{errs: []error{e500, e500, e500, e500}}
	h := testServer(p, func(c *config.Config) {
		c.Breaker = config.Breaker{FailureThreshold: 2, Cooldown: config.Duration(time.Hour)}
		c.Models["smart"] = []config.Target{{Provider: "stub", Model: "a"}}
	})
	body := `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`
	for range 2 {
		if rr := post(h, body); rr.Code != 502 {
			t.Fatalf("status = %d", rr.Code)
		}
	}
	rr := post(h, body)
	if rr.Code != 503 || errBody(t, rr).Code != "all_providers_unavailable" {
		t.Fatalf("status = %d body %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("X-Gateway-Attempts") != "" || p.calls != 2 {
		t.Fatalf("attempts header %q, upstream calls %d", rr.Header().Get("X-Gateway-Attempts"), p.calls)
	}
}

func TestSummaryLog(t *testing.T) {
	var buf bytes.Buffer
	p := &seqProvider{errs: []error{&provider.Error{Provider: "stub", StatusCode: 401}}}
	cfg := &config.Config{
		Server:    config.Server{MaxBodyBytes: 1 << 10, RequestTimeout: config.Duration(5 * time.Second)},
		Providers: map[string]config.Provider{"stub": {Type: "openai", BaseURL: "http://x"}},
		Models:    map[string][]config.Target{"smart": {{Provider: "stub", Model: "a"}, {Provider: "stub", Model: "b"}}},
	}
	h := New(cfg, map[string]provider.Provider{"stub": p}, testLogger(&buf), metrics.New()).Handler()
	post(h, `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`)
	out := buf.String()
	for _, want := range []string{`"attempts":"stub/a:401,stub/b:ok"`, `"provider":"stub/b"`, `"alias":"smart"`, `"level":"ERROR"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s:\n%s", want, out)
		}
	}
}
