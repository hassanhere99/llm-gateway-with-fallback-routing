package api

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDecodeChatRequest(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantCode string // RequestError code; "" means success
		check    func(t *testing.T, r *ChatRequest)
	}{
		{
			name: "string content",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			check: func(t *testing.T, r *ChatRequest) {
				if r.Messages[0].Content != "hi" || r.Temperature != nil || r.MaxTokens != nil {
					t.Fatalf("%+v", r)
				}
			},
		},
		{
			name: "array content joined",
			body: `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`,
			check: func(t *testing.T, r *ChatRequest) {
				if r.Messages[0].Content != "a\nb" {
					t.Fatalf("content = %q", r.Messages[0].Content)
				}
			},
		},
		{
			name: "null content",
			body: `{"model":"m","messages":[{"role":"assistant","content":null}]}`,
			check: func(t *testing.T, r *ChatRequest) {
				if r.Messages[0].Content != "" {
					t.Fatal("expected empty content")
				}
			},
		},
		{
			name: "stop string normalized",
			body: `{"model":"m","messages":[{"role":"user","content":"x"}],"stop":"END"}`,
			check: func(t *testing.T, r *ChatRequest) {
				if len(r.Stop) != 1 || r.Stop[0] != "END" {
					t.Fatalf("stop = %v", r.Stop)
				}
			},
		},
		{
			name: "stop array",
			body: `{"model":"m","messages":[{"role":"user","content":"x"}],"stop":["a","b"]}`,
			check: func(t *testing.T, r *ChatRequest) {
				if len(r.Stop) != 2 {
					t.Fatalf("stop = %v", r.Stop)
				}
			},
		},
		{
			name: "zero temperature distinguishable from unset",
			body: `{"model":"m","messages":[{"role":"user","content":"x"}],"temperature":0,"stream":true,"stream_options":{"include_usage":true}}`,
			check: func(t *testing.T, r *ChatRequest) {
				if r.Temperature == nil || *r.Temperature != 0 || !r.WantsUsage() {
					t.Fatalf("%+v", r)
				}
			},
		},
		{name: "image part rejected", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, wantCode: "unsupported_content_type"},
		{name: "text part without text", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"text"}]}]}`, wantCode: "invalid_content"},
		{name: "content number", body: `{"model":"m","messages":[{"role":"user","content":5}]}`, wantCode: "invalid_content"},
		{name: "tools rejected", body: `{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[]}`, wantCode: "unsupported_parameter"},
		{name: "response_format rejected", body: `{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_object"}}`, wantCode: "unsupported_parameter"},
		{name: "unknown message field rejected", body: `{"model":"m","messages":[{"role":"user","content":"x","name":"bob"}]}`, wantCode: "unsupported_parameter"},
		{name: "bad json", body: `{"model":`, wantCode: "invalid_json"},
		{name: "empty body", body: ``, wantCode: "invalid_json"},
		{name: "trailing data", body: `{"model":"m","messages":[]} {}`, wantCode: "invalid_json"},
		{name: "wrong type", body: `{"model":5,"messages":[]}`, wantCode: "invalid_type"},
		{name: "bad stop", body: `{"model":"m","messages":[],"stop":5}`, wantCode: "invalid_stop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := DecodeChatRequest(strings.NewReader(tt.body))
			if tt.wantCode != "" {
				var re *RequestError
				if !errors.As(err, &re) || re.Code != tt.wantCode {
					t.Fatalf("err = %v, want code %q", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, r)
		})
	}
}

func TestUnsupportedParameterNamesField(t *testing.T) {
	_, err := DecodeChatRequest(strings.NewReader(`{"model":"m","messages":[],"logprobs":true}`))
	if err == nil || !strings.Contains(err.Error(), "logprobs") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidate(t *testing.T) {
	ok := func() *ChatRequest {
		return &ChatRequest{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}}
	}
	one, two, zero, neg := 1, 2, 0, -1
	temp3, topp2 := 3.0, 2.0
	tests := []struct {
		name    string
		mutate  func(r *ChatRequest)
		wantErr string
	}{
		{"valid", func(*ChatRequest) {}, ""},
		{"n=1 ok", func(r *ChatRequest) { r.N = &one }, ""},
		{"n=2", func(r *ChatRequest) { r.N = &two }, "n must be 1"},
		{"n=0", func(r *ChatRequest) { r.N = &zero }, "n must be 1"},
		{"no model", func(r *ChatRequest) { r.Model = "" }, "model is required"},
		{"no messages", func(r *ChatRequest) { r.Messages = nil }, "at least one"},
		{"bad role", func(r *ChatRequest) { r.Messages[0].Role = "tool" }, "role"},
		{"negative max_tokens", func(r *ChatRequest) { r.MaxTokens = &neg }, "max_tokens"},
		{"zero max_completion_tokens", func(r *ChatRequest) { r.MaxCompletionTokens = &zero }, "max_completion_tokens"},
		{"temperature high", func(r *ChatRequest) { r.Temperature = &temp3 }, "temperature"},
		{"top_p high", func(r *ChatRequest) { r.TopP = &topp2 }, "top_p"},
		{"too many stops", func(r *ChatRequest) { r.Stop = StopList{"1", "2", "3", "4", "5"} }, "stop"},
		{"stream_options without stream", func(r *ChatRequest) { r.StreamOptions = &StreamOptions{} }, "stream_options"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := ok()
			tt.mutate(r)
			err := r.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var re *RequestError
			if !errors.As(err, &re) || !strings.Contains(re.Message, tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestChunkJSON(t *testing.T) {
	stop := "stop"
	b, err := json.Marshal(ChatChunk{ID: "x", Object: "chat.completion.chunk", Choices: []ChunkChoice{{Delta: Delta{Content: "a"}, FinishReason: &stop}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"finish_reason":"stop"`) || strings.Contains(string(b), "usage") {
		t.Fatalf("%s", b)
	}
	b, _ = json.Marshal(ChunkChoice{})
	if !strings.Contains(string(b), `"finish_reason":null`) {
		t.Fatalf("finish_reason must be explicit null: %s", b)
	}
	if !(&ChatChunk{Usage: &Usage{}}).IsUsageOnly() || (&ChatChunk{}).IsUsageOnly() {
		t.Fatal("IsUsageOnly wrong")
	}
}
