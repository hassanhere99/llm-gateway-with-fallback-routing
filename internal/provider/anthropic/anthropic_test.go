package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func msgs(pairs ...string) []api.Message {
	var out []api.Message
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, api.Message{Role: pairs[i], Content: api.Content(pairs[i+1])})
	}
	return out
}

func ptr[T any](v T) *T { return &v }

// capture starts an upstream that records the request and replies with body.
type capture struct {
	calls  int
	header http.Header
	path   string
	body   map[string]any
}

func (cp *capture) server(t *testing.T, reply string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cp.calls++
		cp.header, cp.path = r.Header.Clone(), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&cp.body)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRequestTranslation(t *testing.T) {
	tests := []struct {
		name    string
		req     api.ChatRequest
		want    map[string]any // subset of the upstream body that must match exactly
		absent  []string       // keys that must not be present
		wantErr string         // non-empty: 400 with this message and no upstream call
	}{
		{
			name: "system messages merged and removed",
			req:  api.ChatRequest{Messages: msgs("system", "be brief", "user", "hi", "system", "be kind")},
			want: map[string]any{
				"system":   "be brief\n\nbe kind",
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			},
		},
		{
			name:   "no system omits the field",
			req:    api.ChatRequest{Messages: msgs("user", "hi")},
			absent: []string{"system", "temperature", "top_p", "stop_sequences", "metadata", "stream"},
		},
		{
			name: "consecutive same-role merged",
			req:  api.ChatRequest{Messages: msgs("user", "a", "user", "b", "assistant", "c", "assistant", "d", "user", "e")},
			want: map[string]any{"messages": []any{
				map[string]any{"role": "user", "content": "a\n\nb"},
				map[string]any{"role": "assistant", "content": "c\n\nd"},
				map[string]any{"role": "user", "content": "e"},
			}},
		},
		{
			name: "same-role merged across a removed system message",
			req:  api.ChatRequest{Messages: msgs("user", "a", "system", "s", "user", "b")},
			want: map[string]any{"system": "s", "messages": []any{map[string]any{"role": "user", "content": "a\n\nb"}}},
		},
		{
			name:    "leading assistant rejected",
			req:     api.ChatRequest{Messages: msgs("system", "s", "assistant", "hi", "user", "q")},
			wantErr: "the first non-system message must have role user",
		},
		{
			name:    "only system messages rejected",
			req:     api.ChatRequest{Messages: msgs("system", "s")},
			wantErr: "at least one user message is required",
		},
		{
			name: "max_tokens default",
			req:  api.ChatRequest{Messages: msgs("user", "hi")},
			want: map[string]any{"max_tokens": float64(defaultMaxTokens)},
		},
		{
			name: "max_tokens used",
			req:  api.ChatRequest{Messages: msgs("user", "hi"), MaxTokens: ptr(100)},
			want: map[string]any{"max_tokens": float64(100)},
		},
		{
			name: "max_completion_tokens wins over max_tokens",
			req:  api.ChatRequest{Messages: msgs("user", "hi"), MaxTokens: ptr(100), MaxCompletionTokens: ptr(200)},
			want: map[string]any{"max_tokens": float64(200)},
		},
		{
			name: "temperature above 1 clamped",
			req:  api.ChatRequest{Messages: msgs("user", "hi"), Temperature: ptr(1.8)},
			want: map[string]any{"temperature": float64(1)},
		},
		{
			name: "temperature within range kept, zero kept",
			req:  api.ChatRequest{Messages: msgs("user", "hi"), Temperature: ptr(0.0)},
			want: map[string]any{"temperature": float64(0)},
		},
		{
			name:   "top_p dropped when temperature is also set",
			req:    api.ChatRequest{Messages: msgs("user", "hi"), Temperature: ptr(0.5), TopP: ptr(0.9)},
			want:   map[string]any{"temperature": 0.5},
			absent: []string{"top_p"},
		},
		{
			name: "top_p, stop and user",
			req:  api.ChatRequest{Messages: msgs("user", "hi"), TopP: ptr(0.9), Stop: api.StopList{"a", "b"}, User: "u-1"},
			want: map[string]any{"top_p": 0.9, "stop_sequences": []any{"a", "b"}, "metadata": map[string]any{"user_id": "u-1"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cp capture
			srv := cp.server(t, fixture(t, "response_ok.json"))
			req := tt.req
			req.Model = "alias"
			_, err := New("anthropic", srv.URL+"/", "sk-ant-test").Chat(context.Background(), "claude-real", &req)

			if tt.wantErr != "" {
				var pe *provider.Error
				if !errors.As(err, &pe) || pe.StatusCode != 400 || pe.Message != tt.wantErr {
					t.Fatalf("err = %v, want 400 %q", err, tt.wantErr)
				}
				if cp.calls != 0 {
					t.Fatal("upstream was called")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cp.path != "/v1/messages" {
				t.Fatalf("path = %q", cp.path)
			}
			if cp.body["model"] != "claude-real" {
				t.Fatalf("model = %v", cp.body["model"])
			}
			for k, want := range tt.want {
				if !reflect.DeepEqual(cp.body[k], want) {
					t.Errorf("%s = %#v, want %#v", k, cp.body[k], want)
				}
			}
			for _, k := range tt.absent {
				if _, ok := cp.body[k]; ok {
					t.Errorf("%s should be absent: %v", k, cp.body[k])
				}
			}
		})
	}
}

func TestHeaders(t *testing.T) {
	var cp capture
	srv := cp.server(t, fixture(t, "response_ok.json"))
	req := &api.ChatRequest{Messages: msgs("user", "hi")}
	if _, err := New("anthropic", srv.URL, "sk-ant-test").Chat(context.Background(), "m", req); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"X-Api-Key":         "sk-ant-test",
		"Anthropic-Version": "2023-06-01",
		"Content-Type":      "application/json",
	} {
		if got := cp.header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if cp.header.Get("Authorization") != "" {
		t.Error("Authorization must not be sent")
	}
}

func TestStreamRequestBody(t *testing.T) {
	var cp capture
	srv := cp.server(t, fixture(t, "stream_ok.sse"))
	req := &api.ChatRequest{Messages: msgs("user", "hi"), Stream: true}
	st, err := New("anthropic", srv.URL, "k").ChatStream(context.Background(), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if cp.body["stream"] != true {
		t.Fatalf("body = %v", cp.body)
	}
}

func TestChatResponse(t *testing.T) {
	tests := []struct {
		stop, want string
	}{
		{"end_turn", "stop"},
		{"stop_sequence", "stop"},
		{"max_tokens", "length"},
		{"tool_use", "stop"},
		{"refusal", "stop"},
		{"", "stop"},
	}
	for _, tt := range tests {
		t.Run("stop_reason="+tt.stop, func(t *testing.T) {
			body := strings.Replace(fixture(t, "response_ok.json"), `"max_tokens"`, `"`+tt.stop+`"`, 1)
			var cp capture
			srv := cp.server(t, body)
			before := time.Now().Unix()
			resp, err := New("anthropic", srv.URL, "k").Chat(context.Background(), "m", &api.ChatRequest{Messages: msgs("user", "hi")})
			if err != nil {
				t.Fatal(err)
			}
			if len(resp.Choices) != 1 {
				t.Fatalf("choices = %d", len(resp.Choices))
			}
			c := resp.Choices[0]
			if c.FinishReason != tt.want || c.Message.Role != "assistant" || c.Message.Content != "Hello there" {
				t.Fatalf("choice = %+v", c)
			}
			if resp.ID != "msg_01xyz" || resp.Model != "claude-sonnet-4-5-20250929" || resp.Object != "chat.completion" || resp.Created < before {
				t.Fatalf("resp = %+v", resp)
			}
			// 20 input + 7 cache creation + 3 cache read.
			if u := resp.Usage; u == nil || u.PromptTokens != 30 || u.CompletionTokens != 9 || u.TotalTokens != 39 {
				t.Fatalf("usage = %+v", resp.Usage)
			}
		})
	}
}

func collect(t *testing.T, st provider.Stream) ([]*api.ChatChunk, error) {
	t.Helper()
	var out []*api.ChatChunk
	for {
		c, err := st.Recv()
		if err != nil {
			return out, err
		}
		out = append(out, c)
	}
}

func streamFrom(t *testing.T, body string) provider.Stream {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	st, err := New("anthropic", srv.URL, "k").ChatStream(context.Background(), "m", &api.ChatRequest{Messages: msgs("user", "hi"), Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestStreamOK(t *testing.T) {
	st := streamFrom(t, fixture(t, "stream_ok.sse"))
	chunks, err := collect(t, st)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v", err)
	}
	// role, 3 text deltas, finish, usage
	if len(chunks) != 6 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	for i, c := range chunks {
		if c.ID != "msg_01abc" || c.Model != "claude-sonnet-4-5-20250929" || c.Object != "chat.completion.chunk" || c.Created == 0 {
			t.Fatalf("chunk %d envelope = %+v", i, c)
		}
	}
	if d := chunks[0].Choices[0].Delta; d.Role != "assistant" || d.Content != "" {
		t.Fatalf("first delta = %+v", d)
	}
	var text string
	for _, c := range chunks[1:4] {
		if c.Choices[0].FinishReason != nil {
			t.Fatal("early finish_reason")
		}
		text += c.Choices[0].Delta.Content
	}
	if text != "Hello, world!" {
		t.Fatalf("text = %q", text)
	}
	fin := chunks[4]
	if fr := fin.Choices[0].FinishReason; fr == nil || *fr != "stop" || fin.Usage != nil {
		t.Fatalf("finish chunk = %+v", fin)
	}
	u := chunks[5]
	if !u.IsUsageOnly() || u.Usage.PromptTokens != 40 || u.Usage.CompletionTokens != 15 || u.Usage.TotalTokens != 55 {
		t.Fatalf("usage chunk = %+v usage=%+v", u, u.Usage)
	}
	if _, err := st.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("after EOF: %v", err)
	}
}

func TestStreamMaxTokensFinish(t *testing.T) {
	body := strings.Replace(fixture(t, "stream_ok.sse"), "end_turn", "max_tokens", 1)
	chunks, _ := collect(t, streamFrom(t, body))
	if fr := chunks[4].Choices[0].FinishReason; fr == nil || *fr != "length" {
		t.Fatalf("finish = %v", fr)
	}
}

func TestStreamIgnoresOtherDeltas(t *testing.T) {
	body := `data: {"type":"message_start","message":{"id":"m","model":"x","usage":{"input_tokens":1}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}

data: {"type":"message_stop"}

`
	chunks, err := collect(t, streamFrom(t, body))
	if !errors.Is(err, io.EOF) || len(chunks) != 3 { // role, finish, usage
		t.Fatalf("chunks = %d, err = %v", len(chunks), err)
	}
}

func TestStreamErrors(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantChunks int
		wantStatus int
		wantMsg    string
	}{
		{"overloaded mid-stream", fixture(t, "stream_error.sse"), 2, 529, "Overloaded"},
		{"rate limit", `data: {"type":"error","error":{"type":"rate_limit_error","message":"slow"}}` + "\n\n", 0, 429, "slow"},
		{"api error", `data: {"type":"error","error":{"type":"api_error","message":"boom"}}` + "\n\n", 0, 500, "boom"},
		{"unknown error type", `data: {"type":"error","error":{"type":"weird","message":"?"}}` + "\n\n", 0, 502, "?"},
		{"truncated", fixture(t, "stream_truncated.sse"), 2, 0, "stream interrupted"},
		{"empty body", "", 0, 0, "stream interrupted"},
		{"invalid json", "data: {nope\n\n", 0, 0, "invalid stream event"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := streamFrom(t, tt.body)
			chunks, err := collect(t, st)
			var pe *provider.Error
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want provider.Error", err)
			}
			if len(chunks) != tt.wantChunks || pe.StatusCode != tt.wantStatus || pe.Message != tt.wantMsg || pe.Timeout || pe.Provider != "anthropic" {
				t.Fatalf("chunks=%d pe=%+v", len(chunks), pe)
			}
			if _, err := st.Recv(); err == nil {
				t.Fatal("expected error after failure")
			}
		})
	}
}

func TestUpstreamErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantMsg string
	}{
		{"overloaded", 529, fixture(t, "error_overloaded.json"), "Overloaded"},
		{"invalid request", 400, `{"type":"error","error":{"type":"invalid_request_error","message":"bad model"}}`, "bad model"},
		{"non-json body falls back to status text", 502, `<html>sk-secret internals</html>`, "Bad Gateway"},
		{"huge body truncated", 500, `{"type":"error","error":{"type":"api_error","message":"` + strings.Repeat("a", 5000) + `"}}`, "Internal Server Error"},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			name := tt.name + "/chat"
			if stream {
				name = tt.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.body)
				}))
				defer srv.Close()
				c := New("anthropic", srv.URL, "sk-secret")
				req := &api.ChatRequest{Messages: msgs("user", "hi")}
				var err error
				if stream {
					_, err = c.ChatStream(context.Background(), "m", req)
				} else {
					_, err = c.Chat(context.Background(), "m", req)
				}
				var pe *provider.Error
				if !errors.As(err, &pe) {
					t.Fatalf("err = %v", err)
				}
				if pe.StatusCode != tt.status || pe.Message != tt.wantMsg || pe.Timeout {
					t.Fatalf("pe = %+v", pe)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Fatalf("error leaks body or key: %v", err)
				}
			})
		}
	}
}

func TestTimeouts(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	c := New("anthropic", srv.URL, "k")
	req := &api.ChatRequest{Messages: msgs("user", "hi")}
	for _, stream := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		var err error
		if stream {
			_, err = c.ChatStream(ctx, "m", req)
		} else {
			_, err = c.Chat(ctx, "m", req)
		}
		cancel()
		var pe *provider.Error
		if !errors.As(err, &pe) || !pe.Timeout || pe.StatusCode != 0 {
			t.Fatalf("stream=%v: err = %v", stream, err)
		}
	}
}

func TestStreamTimeoutMidStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\"}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	st, err := New("anthropic", srv.URL, "k").ChatStream(ctx, "m", &api.ChatRequest{Messages: msgs("user", "hi")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.Recv(); err != nil {
		t.Fatal(err)
	}
	_, err = st.Recv()
	var pe *provider.Error
	if !errors.As(err, &pe) || !pe.Timeout {
		t.Fatalf("err = %v", err)
	}
}
