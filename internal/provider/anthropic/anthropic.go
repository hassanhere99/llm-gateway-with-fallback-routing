// Package anthropic is the adapter that translates OpenAI chat requests to the Anthropic
// Messages API and its responses and stream events back.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider/sse"
)

const (
	apiVersion = "2023-06-01"

	// defaultMaxTokens is used when the client sets neither max_completion_tokens nor
	// max_tokens: Anthropic requires the field, OpenAI does not.
	defaultMaxTokens = 4096

	errorBodyLimit   = 1024
	maxResponseBytes = 32 << 20
)

// Client talks to one Anthropic Messages API endpoint.
type Client struct {
	name    string
	baseURL string
	apiKey  string
	http    *http.Client
}

// New returns a client for the provider called name. baseURL is the API root without
// /v1, for example https://api.anthropic.com.
func New(name, baseURL, apiKey string) *Client {
	return &Client{
		name:    name,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    newHTTPClient(),
	}
}

// newHTTPClient has no Client.Timeout for the same reason as the openai adapter: it
// would kill healthy long streams. Deadlines come from the request context.
func newHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}}
}

type messagesRequest struct {
	Model         string    `json:"model"`
	MaxTokens     int       `json:"max_tokens"`
	Messages      []message `json:"messages"`
	System        string    `json:"system,omitempty"`
	Temperature   *float64  `json:"temperature,omitempty"`
	TopP          *float64  `json:"top_p,omitempty"`
	StopSequences []string  `json:"stop_sequences,omitempty"`
	Stream        bool      `json:"stream,omitempty"`
	Metadata      *metadata `json:"metadata,omitempty"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type metadata struct {
	UserID string `json:"user_id"`
}

type usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// promptTokens counts cached tokens too: Anthropic reports them separately from
// input_tokens, but they are still prompt tokens (and are billed).
func (u usage) promptTokens() int {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

func (c *Client) badRequest(msg string) *provider.Error {
	return &provider.Error{Provider: c.name, StatusCode: http.StatusBadRequest, Message: msg}
}

// translateRequest converts an OpenAI request. Failures are 400s so the server passes
// them through to the client; failing over would hit the same wall.
func (c *Client) translateRequest(model string, req *api.ChatRequest, stream bool) (*messagesRequest, *provider.Error) {
	out := &messagesRequest{Model: model, MaxTokens: defaultMaxTokens, Stream: stream}

	var system []string
	for _, m := range req.Messages {
		if m.Role == api.RoleSystem {
			system = append(system, string(m.Content))
			continue
		}
		// Anthropic requires strictly alternating roles, which OpenAI clients do not
		// guarantee, so adjacent same-role messages are merged.
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == m.Role {
			out.Messages[n-1].Content += "\n\n" + string(m.Content)
			continue
		}
		out.Messages = append(out.Messages, message{Role: m.Role, Content: string(m.Content)})
	}
	if len(out.Messages) == 0 {
		return nil, c.badRequest("at least one user message is required")
	}
	if out.Messages[0].Role != api.RoleUser {
		return nil, c.badRequest("the first non-system message must have role user")
	}
	out.System = strings.Join(system, "\n\n")

	switch {
	case req.MaxCompletionTokens != nil:
		out.MaxTokens = *req.MaxCompletionTokens
	case req.MaxTokens != nil:
		out.MaxTokens = *req.MaxTokens
	}
	if req.Temperature != nil {
		// OpenAI accepts 0-2, Anthropic only 0-1 and rejects anything higher.
		t := min(*req.Temperature, 1)
		out.Temperature = &t
	}
	// Newer Anthropic models reject a request that sets both temperature and top_p, so
	// temperature wins when a client sends both.
	if req.Temperature == nil {
		out.TopP = req.TopP
	}
	out.StopSequences = req.Stop
	if req.User != "" {
		out.Metadata = &metadata{UserID: req.User}
	}
	return out, nil
}

func (c *Client) do(ctx context.Context, model string, req *api.ChatRequest, stream bool) (*http.Response, error) {
	mr, perr := c.translateRequest(model, req, stream)
	if perr != nil {
		return nil, perr
	}
	body, err := json.Marshal(mr)
	if err != nil {
		return nil, &provider.Error{Provider: c.name, Err: fmt.Errorf("encoding request: %w", err)}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, &provider.Error{Provider: c.name, Err: fmt.Errorf("building request: %w", err)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("anthropic-version", apiVersion)
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, c.netError(ctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer func() { _ = resp.Body.Close() }()
		return nil, c.statusError(resp)
	}
	return resp, nil
}

func (c *Client) netError(ctx context.Context, err error) *provider.Error {
	return &provider.Error{Provider: c.name, Err: err, Timeout: isTimeout(err) || errors.Is(ctx.Err(), context.DeadlineExceeded)}
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

type errorEnvelope struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// statusError converts a non-2xx response into a provider.Error carrying only the
// message from Anthropic's error JSON, never the raw body.
func (c *Client) statusError(resp *http.Response) *provider.Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
	var env errorEnvelope
	msg := ""
	if json.Unmarshal(body, &env) == nil {
		msg = env.Error.Message
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &provider.Error{Provider: c.name, StatusCode: resp.StatusCode, Message: msg}
}

// finishReason maps an Anthropic stop_reason. Unknown values (refusal, pause_turn,
// tool_use, ...) become "stop": tool calls are unsupported, and "stop" is the value
// OpenAI clients handle as a normal end of turn.
func finishReason(stopReason string) string {
	if stopReason == "max_tokens" {
		return "length"
	}
	return "stop"
}

type messageResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      usage  `json:"usage"`
}

// Chat implements provider.Provider.
func (c *Client) Chat(ctx context.Context, model string, req *api.ChatRequest) (*api.ChatResponse, error) {
	resp, err := c.do(ctx, model, req, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var mr messageResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&mr); err != nil {
		pe := c.netError(ctx, err)
		pe.Message = "invalid response body"
		return nil, pe
	}
	var text strings.Builder
	for _, b := range mr.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	return &api.ChatResponse{
		ID:      mr.ID,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   mr.Model,
		Choices: []api.Choice{{
			Message:      api.Message{Role: api.RoleAssistant, Content: api.Content(text.String())},
			FinishReason: finishReason(mr.StopReason),
		}},
		Usage: toUsage(mr.Usage.promptTokens(), mr.Usage.OutputTokens),
	}, nil
}

func toUsage(prompt, completion int) *api.Usage {
	return &api.Usage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
}

// ChatStream implements provider.Provider.
func (c *Client) ChatStream(ctx context.Context, model string, req *api.ChatRequest) (provider.Stream, error) {
	resp, err := c.do(ctx, model, req, true) //nolint:bodyclose // the body is owned by the returned stream and closed by stream.Close
	if err != nil {
		return nil, err
	}
	return &stream{c: c, ctx: ctx, body: resp.Body, r: sse.NewReader(resp.Body)}, nil
}

type stream struct {
	c    *Client
	ctx  context.Context
	body io.ReadCloser
	r    *sse.Reader
	done bool

	// Filled from message_start / message_delta; Anthropic splits what OpenAI sends in
	// one place across several events.
	id, model    string
	created      int64
	promptTokens int
	outputTokens int
	stopReason   string
	// pending holds chunks already produced by one event but not yet returned
	// (message_stop yields a finish chunk and a usage chunk).
	pending []*api.ChatChunk
}

// Close implements provider.Stream.
func (s *stream) Close() error { return s.body.Close() }

type streamEvent struct {
	Type    string `json:"type"`
	Message struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage usage  `json:"usage"`
	} `json:"message"`
	Delta struct {
		Type       string `json:"type"`
		Text       string `json:"text"`
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage usage `json:"usage"`
	Err   struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (s *stream) chunk(delta api.Delta, finish *string) *api.ChatChunk {
	return &api.ChatChunk{
		ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
		Choices: []api.ChunkChoice{{Delta: delta, FinishReason: finish}},
	}
}

// Recv implements provider.Stream.
func (s *stream) Recv() (*api.ChatChunk, error) {
	for {
		if len(s.pending) > 0 {
			ch := s.pending[0]
			s.pending = s.pending[1:]
			return ch, nil
		}
		if s.done {
			return nil, io.EOF
		}
		ev, err := s.r.Next()
		if err != nil {
			s.done = true
			if errors.Is(err, io.EOF) {
				// Body ended before message_stop: the upstream cut the stream.
				err = io.ErrUnexpectedEOF
			}
			pe := s.c.netError(s.ctx, err)
			pe.Message = "stream interrupted"
			return nil, pe
		}
		var se streamEvent
		if err := json.Unmarshal([]byte(ev.Data), &se); err != nil {
			s.done = true
			return nil, &provider.Error{Provider: s.c.name, Message: "invalid stream event", Err: err}
		}
		switch se.Type {
		case "message_start":
			s.id, s.model = se.Message.ID, se.Message.Model
			s.created = time.Now().Unix()
			s.promptTokens = se.Message.Usage.promptTokens()
			s.outputTokens = se.Message.Usage.OutputTokens
			return s.chunk(api.Delta{Role: api.RoleAssistant}, nil), nil
		case "content_block_delta":
			// Only text is supported; thinking, input_json and other delta types are dropped.
			if se.Delta.Type == "text_delta" && se.Delta.Text != "" {
				return s.chunk(api.Delta{Content: se.Delta.Text}, nil), nil
			}
		case "message_delta":
			if se.Delta.StopReason != "" {
				s.stopReason = se.Delta.StopReason
			}
			if se.Usage.OutputTokens > 0 {
				s.outputTokens = se.Usage.OutputTokens
			}
		case "message_stop":
			s.done = true
			fr := finishReason(s.stopReason)
			s.pending = append(s.pending, &api.ChatChunk{
				ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
				Choices: []api.ChunkChoice{},
				Usage:   toUsage(s.promptTokens, s.outputTokens),
			})
			return s.chunk(api.Delta{}, &fr), nil
		case "error":
			s.done = true
			return nil, &provider.Error{
				Provider:   s.c.name,
				StatusCode: errorStatus(se.Err.Type),
				Message:    se.Err.Message,
				Err:        errors.New("upstream error event"),
			}
		}
		// ping, content_block_start, content_block_stop and unknown types are ignored.
	}
}

// errorStatus maps a mid-stream error type to the HTTP status Anthropic would have used,
// so the router classifies it like a pre-stream failure.
func errorStatus(typ string) int {
	switch typ {
	case "overloaded_error":
		return 529
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "api_error":
		return http.StatusInternalServerError
	}
	return http.StatusBadGateway
}
