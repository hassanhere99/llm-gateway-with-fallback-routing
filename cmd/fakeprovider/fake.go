package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type fake struct {
	log *slog.Logger
	mu  sync.Mutex
	// mode overrides per-model behaviour for every request until changed: "ok",
	// "fail_<status>" or "slow_<duration>".
	mode string
	// latency is added to every chat response, on top of any slow behaviour.
	latency time.Duration
}

func newFake(log *slog.Logger) *fake { return &fake{log: log, mode: "ok"} }

func (f *fake) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`+"\n")
	})
	mux.HandleFunc("POST /v1/chat/completions", f.handleChat)
	mux.HandleFunc("GET /control", f.handleControlGet)
	mux.HandleFunc("POST /control", f.handleControlSet)
	return mux
}

// behavior is what a request should do, from the control mode or the model name.
type behavior struct {
	failStatus int           // >0: respond with this error status
	delay      time.Duration // sleep before responding
	cutAfter   int           // >=0: abort the connection after this many chunks; -1: never
}

func parseBehavior(spec string, sep byte) (behavior, bool) {
	b := behavior{cutAfter: -1}
	if spec == "ok" || spec == "" {
		return b, true
	}
	name := string(sep)
	switch {
	case strings.HasPrefix(spec, "fail"+name):
		n, err := strconv.Atoi(strings.TrimPrefix(spec, "fail"+name))
		if err != nil || n < 400 || n > 599 {
			return b, false
		}
		b.failStatus = n
	case strings.HasPrefix(spec, "slow"+name):
		d, err := time.ParseDuration(strings.TrimPrefix(spec, "slow"+name))
		if err != nil || d < 0 {
			return b, false
		}
		b.delay = d
	case strings.HasPrefix(spec, "stream-cut"+name):
		n, err := strconv.Atoi(strings.TrimPrefix(spec, "stream-cut"+name))
		if err != nil || n < 0 {
			return b, false
		}
		b.cutAfter = n
	default:
		// Unknown model names are plain successes, like a provider with many models.
		return b, sep == '-'
	}
	return b, true
}

type chatRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func (f *fake) handleChat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	f.mu.Lock()
	mode := f.mode
	f.mu.Unlock()
	b, ok := parseBehavior(mode, '_')
	if !ok {
		writeErr(w, http.StatusInternalServerError, "fake provider has an invalid control mode")
		return
	}
	if mode == "ok" {
		var valid bool
		if b, valid = parseBehavior(req.Model, '-'); !valid {
			writeErr(w, http.StatusBadRequest, "invalid behaviour in model name "+strconv.Quote(req.Model))
			return
		}
	}

	if delay := b.delay + f.latency; delay > 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-r.Context().Done():
			return
		}
	}
	if b.failStatus != 0 {
		writeErr(w, b.failStatus, "fake provider forced failure")
		return
	}

	var promptWords int
	var lastUser string
	for _, m := range req.Messages {
		text := contentText(m.Content)
		promptWords += len(strings.Fields(text))
		if m.Role == "user" {
			lastUser = text
		}
	}
	words := strings.Fields(lastUser)
	if len(words) > 5 {
		words = words[:5]
	}
	reply := append([]string{"fake", "reply:"}, words...)
	usage := map[string]int{
		"prompt_tokens":     promptWords,
		"completion_tokens": len(reply),
		"total_tokens":      promptWords + len(reply),
	}
	id := "chatcmpl-fake-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	created := time.Now().Unix()

	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": req.Model,
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": strings.Join(reply, " ")},
				"finish_reason": "stop",
			}},
			"usage": usage,
		})
		return
	}

	chunk := func(delta map[string]any, finish any, withUsage bool) map[string]any {
		c := map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if withUsage {
			c["usage"] = usage
			c["choices"] = []any{}
		}
		return c
	}
	events := []map[string]any{chunk(map[string]any{"role": "assistant", "content": ""}, nil, false)}
	for i, word := range reply {
		if i > 0 {
			word = " " + word
		}
		events = append(events, chunk(map[string]any{"content": word}, nil, false))
	}
	events = append(events, chunk(map[string]any{}, "stop", false))
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		events = append(events, chunk(nil, nil, true))
	}

	if b.cutAfter == 0 {
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	for i, e := range events {
		data, _ := json.Marshal(e)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		_ = rc.Flush()
		if b.cutAfter > 0 && i+1 >= b.cutAfter {
			panic(http.ErrAbortHandler) // net/http closes the connection without a clean chunked end
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	typ := "server_error"
	if status < 500 {
		typ = "invalid_request_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": nil}})
}

func (f *fake) handleControlGet(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	mode := f.mode
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"mode": mode})
}

func (f *fake) handleControlSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if _, ok := parseBehavior(body.Mode, '_'); !ok || body.Mode == "" {
		writeErr(w, http.StatusBadRequest, `mode must be "ok", "fail_<status>" or "slow_<duration>"`)
		return
	}
	f.mu.Lock()
	f.mode = body.Mode
	f.mu.Unlock()
	f.log.Info("control mode changed", "mode", body.Mode)
	f.handleControlGet(w, r)
}
