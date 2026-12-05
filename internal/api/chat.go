package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Chat message roles accepted by the gateway. tool/function roles arrive with tool
// support, which is a non-goal for now.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// RequestError is a client-correctable problem with a request body. Code is the OpenAI
// error code (for example "unsupported_parameter").
type RequestError struct {
	Code    string
	Message string
}

func (e *RequestError) Error() string { return e.Message }

func badRequest(code, format string, args ...any) *RequestError {
	return &RequestError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// StreamOptions is the stream_options object. Only include_usage is supported.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatRequest is the subset of the OpenAI chat completions request the gateway supports.
// Optional numerics are pointers so "unset" can be told apart from zero.
type ChatRequest struct {
	Model               string         `json:"model"`
	Messages            []Message      `json:"messages"`
	Stream              bool           `json:"stream,omitempty"`
	StreamOptions       *StreamOptions `json:"stream_options,omitempty"`
	MaxTokens           *int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int           `json:"max_completion_tokens,omitempty"`
	Temperature         *float64       `json:"temperature,omitempty"`
	TopP                *float64       `json:"top_p,omitempty"`
	Stop                StopList       `json:"stop,omitempty"`
	User                string         `json:"user,omitempty"`
	N                   *int           `json:"n,omitempty"`
}

// Message is one chat message. Content is always normalized to a plain string.
type Message struct {
	Role    string  `json:"role"`
	Content Content `json:"content"`
}

// Content is message text. On the wire it is a JSON string or an array of text parts;
// after decoding it is always the joined string.
type Content string

// UnmarshalJSON implements json.Unmarshaler.
func (c *Content) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	switch {
	case bytes.Equal(data, []byte("null")):
		*c = ""
		return nil
	case len(data) > 0 && data[0] == '"':
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*c = Content(s)
		return nil
	case len(data) > 0 && data[0] == '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(data, &parts); err != nil {
			return err
		}
		texts := make([]string, 0, len(parts))
		for i, raw := range parts {
			var p struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return badRequest("invalid_content", "content part %d is not an object", i)
			}
			if p.Type != "text" {
				return badRequest("unsupported_content_type", "content part %d has unsupported type %q; only \"text\" is supported", i, p.Type)
			}
			if p.Text == nil {
				return badRequest("invalid_content", "content part %d is missing text", i)
			}
			texts = append(texts, *p.Text)
		}
		*c = Content(strings.Join(texts, "\n"))
		return nil
	default:
		return badRequest("invalid_content", "content must be a string or an array of text parts")
	}
}

// StopList is the stop parameter; the wire form is a string or an array of strings.
type StopList []string

// UnmarshalJSON implements json.Unmarshaler.
func (s *StopList) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		*s = nil
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var one string
		if err := json.Unmarshal(data, &one); err != nil {
			return err
		}
		*s = StopList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return badRequest("invalid_stop", "stop must be a string or an array of strings")
	}
	*s = many
	return nil
}

// DecodeChatRequest reads one request body. Decoding is an allow-list: any field the
// gateway does not implement (tools, response_format, logprobs, ...) is rejected rather
// than silently dropped, because dropping it would return a subtly wrong answer.
// Read errors (such as http.MaxBytesError) are returned wrapped so callers can inspect them.
func DecodeChatRequest(r io.Reader) (*ChatRequest, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var req ChatRequest
	if err := dec.Decode(&req); err != nil {
		return nil, classifyDecodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, badRequest("invalid_json", "request body must contain a single JSON object")
		}
		return nil, classifyDecodeError(err)
	}
	return &req, nil
}

func classifyDecodeError(err error) error {
	var re *RequestError
	if errors.As(err, &re) {
		return re
	}
	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return badRequest("unsupported_parameter", "unsupported parameter: %s", name)
	}
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return badRequest("invalid_json", "invalid JSON in request body: %v", err)
	case errors.As(err, &typ):
		return badRequest("invalid_type", "invalid value for %q: expected %s", typ.Field, typ.Type)
	}
	// Anything else is an I/O failure (e.g. body too large); let the caller decide.
	return fmt.Errorf("reading request body: %w", err)
}

// Validate checks the semantic constraints that JSON decoding cannot express.
func (r *ChatRequest) Validate() error {
	if r.Model == "" {
		return badRequest("missing_model", "model is required")
	}
	if len(r.Messages) == 0 {
		return badRequest("invalid_messages", "messages must contain at least one message")
	}
	for i, m := range r.Messages {
		switch m.Role {
		case RoleSystem, RoleUser, RoleAssistant:
		default:
			return badRequest("invalid_role", "messages[%d].role %q is not supported (want system, user or assistant)", i, m.Role)
		}
	}
	if r.N != nil && *r.N != 1 {
		return badRequest("unsupported_parameter", "n must be 1 (got %d)", *r.N)
	}
	if r.MaxTokens != nil && *r.MaxTokens <= 0 {
		return badRequest("invalid_max_tokens", "max_tokens must be positive")
	}
	if r.MaxCompletionTokens != nil && *r.MaxCompletionTokens <= 0 {
		return badRequest("invalid_max_tokens", "max_completion_tokens must be positive")
	}
	if r.Temperature != nil && (*r.Temperature < 0 || *r.Temperature > 2) {
		return badRequest("invalid_temperature", "temperature must be between 0 and 2")
	}
	if r.TopP != nil && (*r.TopP < 0 || *r.TopP > 1) {
		return badRequest("invalid_top_p", "top_p must be between 0 and 1")
	}
	if len(r.Stop) > 4 {
		return badRequest("invalid_stop", "stop accepts at most 4 sequences")
	}
	if r.StreamOptions != nil && !r.Stream {
		return badRequest("invalid_stream_options", "stream_options is only allowed when stream is true")
	}
	return nil
}

// WantsUsage reports whether the client asked for the final usage chunk in a stream.
func (r *ChatRequest) WantsUsage() bool {
	return r.StreamOptions != nil && r.StreamOptions.IncludeUsage
}

// Usage is the token accounting reported by the provider.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatResponse is a non-streaming chat completion.
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// Choice is one completion in a ChatResponse.
type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// ChatChunk is one SSE event of a streaming completion.
type ChatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
}

// ChunkChoice is one choice delta in a ChatChunk. FinishReason is null until the last chunk.
type ChunkChoice struct {
	Index        int     `json:"index"`
	Delta        Delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

// Delta is the incremental message content in a chunk.
type Delta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

// IsUsageOnly reports whether the chunk is the trailing usage chunk (no choices, usage set).
func (c *ChatChunk) IsUsageOnly() bool {
	return len(c.Choices) == 0 && c.Usage != nil
}

// Model is one entry of the /v1/models list.
type Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ModelList is the /v1/models response.
type ModelList struct {
	Object string  `json:"object"`
	Data   []Model `json:"data"`
}
