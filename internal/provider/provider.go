// Package provider defines the contract every upstream LLM adapter implements.
package provider

import (
	"context"
	"fmt"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
)

// Provider is one upstream LLM API. model is the provider-side model name, already
// resolved from the gateway alias; implementations must send it instead of req.Model.
type Provider interface {
	Chat(ctx context.Context, model string, req *api.ChatRequest) (*api.ChatResponse, error)
	// ChatStream returns once upstream answered with a 2xx status, before any chunk is read.
	ChatStream(ctx context.Context, model string, req *api.ChatRequest) (Stream, error)
}

// Stream is a server-sent chunk stream from upstream.
type Stream interface {
	// Recv returns io.EOF after the last chunk.
	Recv() (*api.ChatChunk, error)
	Close() error
}

// Error is how every adapter reports an upstream failure. StatusCode is the upstream HTTP
// status, or 0 with Err set for network-level failures. The router classifies
// retryability from these fields, so adapters must not hide them.
type Error struct {
	Provider   string
	StatusCode int
	// Message is the human-readable upstream message, never the raw body.
	Message string
	// Timeout is true for context deadlines and network timeouts.
	Timeout bool
	Err     error
}

func (e *Error) Error() string {
	s := fmt.Sprintf("provider %s", e.Provider)
	if e.StatusCode != 0 {
		s += fmt.Sprintf(": status %d", e.StatusCode)
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Unwrap returns the underlying error, if any.
func (e *Error) Unwrap() error { return e.Err }
