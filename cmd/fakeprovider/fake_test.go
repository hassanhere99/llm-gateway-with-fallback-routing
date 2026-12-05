package main

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newFake(slog.New(slog.NewJSONHandler(io.Discard, nil))).handler())
	t.Cleanup(srv.Close)
	return srv
}

func chat(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func status(t *testing.T, srv *httptest.Server, body string) int {
	t.Helper()
	resp := chat(t, srv, body)
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

const msgs = `"messages":[{"role":"system","content":"be nice"},{"role":"user","content":"one two three four five six seven"}]`

func TestNonStream(t *testing.T) {
	srv := newTestServer(t)
	resp := chat(t, srv, `{"model":"anything",`+msgs+`}`)
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Choices []struct {
			Message struct{ Content string }
		}
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != 200 {
		t.Fatalf("status %d err %v", resp.StatusCode, err)
	}
	if got := out.Choices[0].Message.Content; got != "fake reply: one two three four five" {
		t.Fatalf("content = %q", got)
	}
	// prompt = 2 words ("be nice") + 7; completion = "fake","reply:" + 5.
	if out.Usage.PromptTokens != 9 || out.Usage.CompletionTokens != 7 || out.Usage.TotalTokens != 16 {
		t.Fatalf("usage = %+v", out.Usage)
	}
}

func readSSE(t *testing.T, resp *http.Response) (events []string, err error) {
	t.Helper()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if p, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			events = append(events, p)
		}
	}
	return events, sc.Err()
}

func TestStream(t *testing.T) {
	srv := newTestServer(t)
	for _, usage := range []bool{false, true} {
		body := `{"model":"m","stream":true,` + msgs
		if usage {
			body += `,"stream_options":{"include_usage":true}`
		}
		resp := chat(t, srv, body+`}`)
		defer func() { _ = resp.Body.Close() }()
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("content-type %q", ct)
		}
		events, err := readSSE(t, resp)
		if err != nil {
			t.Fatal(err)
		}
		if events[len(events)-1] != "[DONE]" {
			t.Fatalf("no DONE: %v", events)
		}
		var text strings.Builder
		var finish string
		var usageChunks int
		for _, e := range events[:len(events)-1] {
			var c struct {
				Choices []struct {
					Delta        struct{ Content string }
					FinishReason *string `json:"finish_reason"`
				}
				Usage *struct {
					PromptTokens     int `json:"prompt_tokens"`
					CompletionTokens int `json:"completion_tokens"`
				}
			}
			if err := json.Unmarshal([]byte(e), &c); err != nil {
				t.Fatal(err)
			}
			if c.Usage != nil {
				usageChunks++
				if len(c.Choices) != 0 || c.Usage.PromptTokens != 9 || c.Usage.CompletionTokens != 7 {
					t.Fatalf("usage chunk = %s", e)
				}
				continue
			}
			text.WriteString(c.Choices[0].Delta.Content)
			if c.Choices[0].FinishReason != nil {
				finish = *c.Choices[0].FinishReason
			}
		}
		if text.String() != "fake reply: one two three four five" || finish != "stop" {
			t.Fatalf("text %q finish %q", text.String(), finish)
		}
		if (usageChunks == 1) != usage || usageChunks > 1 {
			t.Fatalf("usage=%v but got %d usage chunks", usage, usageChunks)
		}
	}
}

func TestFailModels(t *testing.T) {
	srv := newTestServer(t)
	for _, status := range []int{400, 429, 500, 503} {
		resp := chat(t, srv, `{"model":"fail-`+itoa(status)+`",`+msgs+`}`)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != status {
			t.Fatalf("status = %d, want %d", resp.StatusCode, status)
		}
		var eb struct {
			Error struct{ Message, Type string }
		}
		if err := json.NewDecoder(resp.Body).Decode(&eb); err != nil || eb.Error.Message == "" || eb.Error.Type == "" {
			t.Fatalf("error body %+v (%v)", eb, err)
		}
	}
	if got := status(t, srv, `{"model":"fail-abc",`+msgs+`}`); got != 400 {
		t.Fatalf("bad fail spec status = %d", got)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestSlowModel(t *testing.T) {
	srv := newTestServer(t)
	start := time.Now()
	got := status(t, srv, `{"model":"slow-150ms",`+msgs+`}`)
	if got != 200 || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("status %d after %v", got, time.Since(start))
	}
}

func TestSlowRespectsClientCancel(t *testing.T) {
	srv := newTestServer(t)
	client := &http.Client{Timeout: 100 * time.Millisecond}
	start := time.Now()
	resp, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"slow-1h",`+msgs+`}`))
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
}

func TestStreamCut(t *testing.T) {
	srv := newTestServer(t)
	for _, n := range []string{"1", "3"} {
		resp := chat(t, srv, `{"model":"stream-cut-`+n+`","stream":true,`+msgs+`}`)
		defer func() { _ = resp.Body.Close() }()
		events, err := readSSE(t, resp)
		if err == nil {
			t.Fatalf("n=%s: stream ended cleanly, want abrupt close (events %v)", n, events)
		}
		if len(events) != int(n[0]-'0') {
			t.Fatalf("n=%s: got %d events", n, len(events))
		}
		for _, e := range events {
			if e == "[DONE]" {
				t.Fatal("DONE sent on cut stream")
			}
		}
	}
	// Zero chunks: the connection dies before a response.
	if resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"stream-cut-0","stream":true,`+msgs+`}`)); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected transport error for stream-cut-0")
	}
}

func TestControl(t *testing.T) {
	srv := newTestServer(t)
	setMode := func(body string) int {
		resp, err := http.Post(srv.URL+"/control", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	getMode := func() string {
		resp, err := http.Get(srv.URL + "/control")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var m map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return m["mode"]
	}
	if getMode() != "ok" {
		t.Fatal("default mode not ok")
	}
	if setMode(`{"mode":"fail_500"}`) != 200 || getMode() != "fail_500" {
		t.Fatal("fail_500 not applied")
	}
	// Control mode wins over a model that would otherwise succeed, including streams.
	for _, stream := range []string{"false", "true"} {
		if got := status(t, srv, `{"model":"fine","stream":`+stream+`,`+msgs+`}`); got != 500 {
			t.Fatalf("stream=%s status = %d", stream, got)
		}
	}
	if setMode(`{"mode":"slow_100ms"}`) != 200 {
		t.Fatal("slow not accepted")
	}
	start := time.Now()
	if got := status(t, srv, `{"model":"fine",`+msgs+`}`); got != 200 || time.Since(start) < 100*time.Millisecond {
		t.Fatalf("slow mode: status %d after %v", got, time.Since(start))
	}
	if setMode(`{"mode":"bogus"}`) != 400 || setMode(`{"mode":""}`) != 400 || setMode(`nope`) != 400 {
		t.Fatal("invalid modes must be rejected")
	}
	if getMode() != "slow_100ms" {
		t.Fatal("rejected mode changed state")
	}
	if setMode(`{"mode":"ok"}`) != 200 {
		t.Fatal()
	}
	if got := status(t, srv, `{"model":"fine",`+msgs+`}`); got != 200 {
		t.Fatalf("status after reset = %d", got)
	}
}

func TestControlConcurrent(t *testing.T) {
	srv := newTestServer(t)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 20; j++ {
				resp, err := http.Post(srv.URL+"/control", "application/json", strings.NewReader(`{"mode":"ok"}`))
				if err == nil {
					_ = resp.Body.Close()
				}
				resp, err = http.Get(srv.URL + "/control")
				if err == nil {
					_ = resp.Body.Close()
				}
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

func TestHealthz(t *testing.T) {
	srv := newTestServer(t)
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	_ = resp.Body.Close()
}

func TestBaseLatency(t *testing.T) {
	f := newFake(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	f.latency = 80 * time.Millisecond
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	for _, stream := range []string{"false", "true"} {
		start := time.Now()
		got := status(t, srv, `{"model":"m","stream":`+stream+`,`+msgs+`}`)
		if got != 200 || time.Since(start) < 80*time.Millisecond {
			t.Errorf("stream=%s: status %d after %v, want 200 after >= 80ms", stream, got, time.Since(start))
		}
	}
}
