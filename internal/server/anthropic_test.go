package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider/anthropic"
)

// TestAnthropicStreamThroughHandler checks the whole translation chain: Anthropic SSE
// from an upstream becomes valid OpenAI SSE ending in [DONE].
func TestAnthropicStreamThroughHandler(t *testing.T) {
	fixture, err := os.ReadFile("../provider/anthropic/testdata/stream_ok.sse")
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(fixture)
	}))
	defer upstream.Close()
	h := testServer(anthropic.New("stub", upstream.URL, "k"))

	tests := []struct {
		name      string
		body      string
		wantUsage bool
	}{
		{"usage not requested is stripped", `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`, false},
		{"usage requested is kept", `{"model":"smart","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := post(h, tt.body)
			if rr.Code != 200 || rr.Header().Get("Content-Type") != "text/event-stream" {
				t.Fatalf("status %d ct %q body %s", rr.Code, rr.Header().Get("Content-Type"), rr.Body)
			}
			raw, _ := io.ReadAll(rr.Body)
			events := strings.Split(strings.TrimSpace(string(raw)), "\n\n")
			if events[len(events)-1] != "data: [DONE]" {
				t.Fatalf("stream does not end with [DONE]: %q", raw)
			}
			var text string
			var finish string
			var sawUsage bool
			for _, ev := range events[:len(events)-1] {
				payload, ok := strings.CutPrefix(ev, "data: ")
				if !ok {
					t.Fatalf("malformed event %q", ev)
				}
				var c api.ChatChunk
				if err := json.Unmarshal([]byte(payload), &c); err != nil {
					t.Fatalf("event %q: %v", ev, err)
				}
				if c.Usage != nil {
					sawUsage = true
					if c.Usage.TotalTokens != 55 {
						t.Fatalf("usage = %+v", c.Usage)
					}
				}
				for _, ch := range c.Choices {
					text += ch.Delta.Content
					if ch.FinishReason != nil {
						finish = *ch.FinishReason
					}
				}
			}
			if text != "Hello, world!" || finish != "stop" || sawUsage != tt.wantUsage {
				t.Fatalf("text %q finish %q usage %v", text, finish, sawUsage)
			}
		})
	}
}

func TestAnthropicRejectedRequestPassesThrough(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("upstream must not be called")
	}))
	defer upstream.Close()
	rr := post(testServer(anthropic.New("stub", upstream.URL, "k")),
		`{"model":"smart","messages":[{"role":"assistant","content":"hi"}]}`)
	if rr.Code != 400 {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
	}
	if d := errBody(t, rr); !strings.Contains(d.Message, "first non-system message") {
		t.Fatalf("error = %+v", d)
	}
}

// TestAnthropicOverloadedAfterMessageStartFailsOver covers the common real-world shape:
// message_start (a role-only chunk) then an overloaded error. The client must get a
// clean stream from the second target, not a 200 followed by an SSE error.
func TestAnthropicOverloadedAfterMessageStartFailsOver(t *testing.T) {
	ok, err := os.ReadFile("../provider/anthropic/testdata/stream_ok.sse")
	if err != nil {
		t.Fatal(err)
	}
	const broken = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"m\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n" +
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			_, _ = io.WriteString(w, broken)
			return
		}
		_, _ = w.Write(ok)
	}))
	defer upstream.Close()

	rr := post(testServer(anthropic.New("stub", upstream.URL, "k")), `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := rr.Body.String()
	if rr.Code != 200 || calls != 2 || rr.Header().Get("X-Gateway-Attempts") != "2" || rr.Header().Get("X-Gateway-Provider") != "stub/second" {
		t.Fatalf("status %d calls %d headers %v", rr.Code, calls, rr.Header())
	}
	if strings.Contains(body, "upstream_error") || !strings.HasSuffix(body, "data: [DONE]\n\n") || strings.Count(body, `"role":"assistant"`) != 1 {
		t.Fatalf("body is not one clean stream: %s", body)
	}
}
