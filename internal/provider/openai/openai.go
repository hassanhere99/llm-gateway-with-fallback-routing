// Package openai is the adapter for OpenAI and OpenAI-compatible APIs such as Ollama.
package openai

import (
	"bufio"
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
)

const (
	errorBodyLimit = 1024
	// A single SSE line larger than this is treated as a broken upstream rather than
	// buffered without bound.
	maxLineBytes     = 4 << 20
	maxResponseBytes = 32 << 20
)

// Client talks to one OpenAI-compatible endpoint.
type Client struct {
	name    string
	baseURL string
	apiKey  string
	http    *http.Client
}

// New returns a client for the provider called name. apiKey may be empty (Ollama), in
// which case no Authorization header is sent.
func New(name, baseURL, apiKey string) *Client {
	return &Client{
		name:    name,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    newHTTPClient(),
	}
}

// newHTTPClient builds the per-provider client. It deliberately has no Client.Timeout:
// that is a deadline on the whole exchange including reading the body, which would kill
// healthy long-running streams. Deadlines come from the request context instead.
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

// upstreamRequest builds the body sent upstream: the client's request with the provider
// model substituted and, for streams, usage reporting forced on (needed for billing).
func upstreamRequest(model string, req *api.ChatRequest, stream bool) *api.ChatRequest {
	out := *req
	out.Model = model
	out.Stream = stream
	if stream {
		out.StreamOptions = &api.StreamOptions{IncludeUsage: true}
	} else {
		out.StreamOptions = nil
	}
	return &out
}

func (c *Client) do(ctx context.Context, model string, req *api.ChatRequest, stream bool) (*http.Response, error) {
	body, err := json.Marshal(upstreamRequest(model, req, stream))
	if err != nil {
		return nil, &provider.Error{Provider: c.name, Err: fmt.Errorf("encoding request: %w", err)}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, &provider.Error{Provider: c.name, Err: fmt.Errorf("building request: %w", err)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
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
	// ctx.Err() covers the case where the transport wraps the deadline in a url.Error
	// without the DeadlineExceeded chain being visible.
	return &provider.Error{Provider: c.name, Err: err, Timeout: isTimeout(err) || errors.Is(ctx.Err(), context.DeadlineExceeded)}
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// statusError converts a non-2xx response into a provider.Error carrying only the message
// extracted from the OpenAI error JSON, never the raw body.
func (c *Client) statusError(resp *http.Response) *provider.Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
	var eb api.ErrorBody
	msg := ""
	if json.Unmarshal(body, &eb) == nil {
		msg = eb.Error.Message
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &provider.Error{Provider: c.name, StatusCode: resp.StatusCode, Message: msg}
}

// Chat implements provider.Provider.
func (c *Client) Chat(ctx context.Context, model string, req *api.ChatRequest) (*api.ChatResponse, error) {
	resp, err := c.do(ctx, model, req, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out api.ChatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&out); err != nil {
		pe := c.netError(ctx, err)
		pe.Message = "invalid response body"
		return nil, pe
	}
	return &out, nil
}

// ChatStream implements provider.Provider.
func (c *Client) ChatStream(ctx context.Context, model string, req *api.ChatRequest) (provider.Stream, error) {
	resp, err := c.do(ctx, model, req, true) //nolint:bodyclose // the body is owned by the returned stream and closed by stream.Close
	if err != nil {
		return nil, err
	}
	return &stream{c: c, ctx: ctx, body: resp.Body, r: bufio.NewReaderSize(resp.Body, 64<<10)}, nil
}

type stream struct {
	c    *Client
	ctx  context.Context
	body io.ReadCloser
	r    *bufio.Reader
	done bool
}

// Close implements provider.Stream.
func (s *stream) Close() error { return s.body.Close() }

// readLine returns the next line without its terminator, joining buffer-sized fragments
// so arbitrarily long lines work, up to maxLineBytes.
func (s *stream) readLine() (string, error) {
	var buf []byte
	for {
		frag, isPrefix, err := s.r.ReadLine()
		if err != nil {
			return "", err
		}
		buf = append(buf, frag...)
		if len(buf) > maxLineBytes {
			return "", errors.New("SSE line too long")
		}
		if !isPrefix {
			return string(buf), nil
		}
	}
}

// Recv implements provider.Stream. Each `data:` line is one event; OpenAI never splits
// an event over several data lines, so multi-line events are not reassembled.
func (s *stream) Recv() (*api.ChatChunk, error) {
	if s.done {
		return nil, io.EOF
	}
	for {
		line, err := s.readLine()
		if err != nil {
			s.done = true
			if errors.Is(err, io.EOF) {
				// Body ended without [DONE]: the upstream cut the stream.
				err = io.ErrUnexpectedEOF
			}
			pe := s.c.netError(s.ctx, err)
			pe.Message = "stream interrupted"
			return nil, pe
		}
		payload, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue // blank separator, ": comment", or an event:/id:/retry: field
		}
		payload = strings.TrimPrefix(payload, " ")
		if strings.TrimSpace(payload) == "[DONE]" {
			s.done = true
			return nil, io.EOF
		}
		if strings.TrimSpace(payload) == "" {
			continue
		}
		if msg, ok := embeddedError(payload); ok {
			s.done = true
			return nil, &provider.Error{Provider: s.c.name, Message: msg, Err: errors.New("upstream error event")}
		}
		var chunk api.ChatChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			s.done = true
			return nil, &provider.Error{Provider: s.c.name, Message: "invalid stream chunk", Err: err}
		}
		return &chunk, nil
	}
}

// embeddedError detects `data: {"error": {...}}` events some upstreams send mid-stream.
func embeddedError(payload string) (string, bool) {
	if !strings.Contains(payload, `"error"`) {
		return "", false
	}
	var eb api.ErrorBody
	if json.Unmarshal([]byte(payload), &eb) != nil || eb.Error.Message == "" {
		return "", false
	}
	return eb.Error.Message, true
}
