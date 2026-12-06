package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

func testReq() *api.ChatRequest {
	return &api.ChatRequest{Model: "alias", Messages: []api.Message{{Role: "user", Content: "hi"}}}
}

func chunkLine(content string) string {
	return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":%q},"finish_reason":null}]}`, content)
}

func TestChat(t *testing.T) {
	var gotBody map[string]any
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","created":5,"model":"gpt","choices":[{"index":0,"message":{"role":"assistant","content":"yo"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	defer srv.Close()

	temp := 0.5
	req := testReq()
	req.Temperature = &temp
	resp, err := New("openai", srv.URL+"/v1/", "sk-test").Chat(context.Background(), "gpt-real", req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Choices[0].Message.Content != "yo" || resp.Usage.TotalTokens != 3 {
		t.Fatalf("resp = %+v", resp)
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer sk-test" {
		t.Fatalf("path %q auth %q", gotPath, gotAuth)
	}
	if gotBody["model"] != "gpt-real" || gotBody["temperature"] != 0.5 {
		t.Fatalf("body = %v", gotBody)
	}
	if _, ok := gotBody["stream"]; ok {
		t.Fatalf("non-stream request must not set stream: %v", gotBody)
	}
	if req.Model != "alias" {
		t.Fatal("caller's request was mutated")
	}
}

func TestNoAuthHeaderWithoutKey(t *testing.T) {
	var hasAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasAuth = r.Header["Authorization"]
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer srv.Close()
	if _, err := New("ollama", srv.URL, "").Chat(context.Background(), "m", testReq()); err != nil {
		t.Fatal(err)
	}
	if hasAuth {
		t.Fatal("Authorization header sent without key")
	}
}

func TestStream(t *testing.T) {
	long := strings.Repeat("x", 200_000) // bigger than the 64KiB read buffer
	tests := []struct {
		name     string
		body     string
		want     []string // contents of chunks
		wantErr  bool
		wantTail error // error expected from the Recv after the chunks; io.EOF for a clean end
	}{
		{
			name: "basic with DONE",
			body: chunkLine("a") + "\n\n" + chunkLine("b") + "\n\ndata: [DONE]\n\n",
			want: []string{"a", "b"}, wantTail: io.EOF,
		},
		{
			name: "no space after colon, CRLF, comments and other fields",
			body: ": keepalive\r\n\r\nevent: message\r\nid: 7\r\nretry: 10\r\n" + strings.Replace(chunkLine("a"), "data: ", "data:", 1) + "\r\n\r\ndata:[DONE]\r\n\r\n",
			want: []string{"a"}, wantTail: io.EOF,
		},
		{
			name: "long line",
			body: chunkLine(long) + "\n\ndata: [DONE]\n\n",
			want: []string{long}, wantTail: io.EOF,
		},
		{
			name: "stops at DONE, ignores the rest",
			body: chunkLine("a") + "\n\ndata: [DONE]\n\n" + chunkLine("late") + "\n\n",
			want: []string{"a"}, wantTail: io.EOF,
		},
		{
			name: "body ends without DONE is an error",
			body: chunkLine("a") + "\n\n",
			want: []string{"a"}, wantErr: true,
		},
		{
			name:    "invalid json is an error",
			body:    "data: {nope\n\n",
			wantErr: true,
		},
		{
			name: "embedded error event",
			body: chunkLine("a") + "\n\n" + `data: {"error":{"message":"overloaded","type":"server_error"}}` + "\n\n",
			want: []string{"a"}, wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			st, err := New("openai", srv.URL, "").ChatStream(context.Background(), "m", testReq())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			var got []string
			var last error
			for {
				c, err := st.Recv()
				if err != nil {
					last = err
					break
				}
				got = append(got, c.Choices[0].Delta.Content)
			}
			if strings.Join(got, "|") != strings.Join(tt.want, "|") {
				t.Fatalf("chunks = %d, want %d", len(got), len(tt.want))
			}
			if tt.wantErr {
				var pe *provider.Error
				if !errors.As(last, &pe) {
					t.Fatalf("last = %v, want provider.Error", last)
				}
			} else if !errors.Is(last, tt.wantTail) {
				t.Fatalf("last = %v", last)
			}
			// After the end, Recv keeps returning an error rather than blocking.
			if _, err := st.Recv(); err == nil {
				t.Fatal("expected error after stream end")
			}
		})
	}
}

func TestStreamInjectsIncludeUsage(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	req := testReq()
	req.Stream = true // client did not ask for usage
	st, err := New("openai", srv.URL, "").ChatStream(context.Background(), "real", req)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	opts, _ := body["stream_options"].(map[string]any)
	if body["stream"] != true || opts["include_usage"] != true || body["model"] != "real" {
		t.Fatalf("upstream body = %v", body)
	}
	if req.StreamOptions != nil {
		t.Fatal("caller's request was mutated")
	}
}

func TestUpstreamErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantMsg string
	}{
		{"openai error json", 429, `{"error":{"message":"slow down","type":"rate_limit_error"}}`, "slow down"},
		{"bad request", 400, `{"error":{"message":"bad model"}}`, "bad model"},
		{"non-json body falls back to status text", 502, `<html>secret internals</html>`, "Bad Gateway"},
		{"huge body truncated", 500, `{"error":{"message":"` + strings.Repeat("a", 5000) + `"}}`, "Internal Server Error"},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tt.name, stream), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.body)
				}))
				defer srv.Close()
				c := New("openai", srv.URL, "sk-secret")
				var err error
				if stream {
					_, err = c.ChatStream(context.Background(), "m", testReq())
				} else {
					_, err = c.Chat(context.Background(), "m", testReq())
				}
				var pe *provider.Error
				if !errors.As(err, &pe) {
					t.Fatalf("err = %v", err)
				}
				if pe.StatusCode != tt.status || pe.Message != tt.wantMsg || pe.Timeout || pe.Provider != "openai" {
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

	c := New("openai", srv.URL, "")
	for _, stream := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		var err error
		if stream {
			_, err = c.ChatStream(ctx, "m", testReq())
		} else {
			_, err = c.Chat(ctx, "m", testReq())
		}
		cancel()
		var pe *provider.Error
		if !errors.As(err, &pe) || !pe.Timeout || pe.StatusCode != 0 {
			t.Fatalf("stream=%v: err = %v", stream, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stream=%v: should unwrap to DeadlineExceeded: %v", stream, err)
		}
	}
}

func TestCancelIsNotTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := New("openai", srv.URL, "").Chat(ctx, "m", testReq())
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Timeout {
		t.Fatalf("err = %v", err)
	}
}

func TestConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := New("openai", url, "").Chat(context.Background(), "m", testReq())
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.StatusCode != 0 || pe.Timeout || pe.Err == nil {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamTimeoutMidStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, chunkLine("a")+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	st, err := New("openai", srv.URL, "").ChatStream(ctx, "m", testReq())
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

func TestChatRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"`)
		chunk := strings.Repeat("a", 1<<20)
		for range provider.MaxResponseBytes/len(chunk) + 1 {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
		_, _ = io.WriteString(w, `"}}]}`)
	}))
	defer srv.Close()

	_, err := New("openai", srv.URL, "").Chat(context.Background(), "m", testReq())
	if !errors.Is(err, provider.ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.StatusCode != 0 {
		t.Fatalf("err = %#v, want a status-0 provider.Error so the router fails over", err)
	}
}
