package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

const typeInvalidRequest = "invalid_request_error"

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.Server.MaxBodyBytes)
	req, err := api.DecodeChatRequest(r.Body)
	if err == nil {
		err = req.Validate()
	}
	if err != nil {
		writeRequestError(w, err)
		return
	}

	targets, ok := s.cfg.Models[req.Model]
	if !ok || len(targets) == 0 {
		api.WriteError(w, http.StatusNotFound, typeInvalidRequest, "model_not_found",
			"model "+quote(req.Model)+" does not exist; see GET /v1/models")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Server.RequestTimeout.Std())
	defer cancel()

	// Phase 3 turns this into a loop over targets; the first-chunk-before-headers rule
	// in serveStream is what makes failing over safe.
	target := targets[0]
	prov, ok := s.providers[target.Provider]
	if !ok {
		s.log.ErrorContext(ctx, "provider not wired", "provider", target.Provider, "request_id", RequestIDFrom(ctx))
		api.WriteError(w, http.StatusInternalServerError, "server_error", "internal_error", "internal server error")
		return
	}

	if req.Stream {
		s.serveStream(ctx, w, req, target, prov)
		return
	}
	s.serveChat(ctx, w, req, target, prov)
}

func (s *Server) serveChat(ctx context.Context, w http.ResponseWriter, req *api.ChatRequest, t config.Target, prov provider.Provider) {
	resp, err := prov.Chat(ctx, t.Model, req)
	if err != nil {
		s.writeUpstreamError(ctx, w, t, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Gateway-Provider", t.Provider+"/"+t.Model)
	// The status line is already sent; an encode failure means the client went away.
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) serveStream(ctx context.Context, w http.ResponseWriter, req *api.ChatRequest, t config.Target, prov provider.Provider) {
	st, err := prov.ChatStream(ctx, t.Model, req)
	if err != nil {
		s.writeUpstreamError(ctx, w, t, err)
		return
	}
	defer func() { _ = st.Close() }()

	// Read the first chunk before any header goes out: until then an upstream failure can
	// still be reported as a proper HTTP error (and, in phase 3, failed over).
	chunk, err := st.Recv()
	if errors.Is(err, io.EOF) {
		err = &provider.Error{Provider: t.Provider, Message: "upstream stream ended without data"}
	}
	if err != nil {
		s.writeUpstreamError(ctx, w, t, err)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Gateway-Provider", t.Provider+"/"+t.Model)
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	wantUsage := req.WantsUsage()

	for {
		// We always ask upstream for usage; the client only sees it if it asked too.
		if wantUsage || !chunk.IsUsageOnly() {
			if err := writeEvent(w, rc, chunk); err != nil {
				return // client is gone
			}
		}
		chunk, err = st.Recv()
		if errors.Is(err, io.EOF) {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			_ = rc.Flush()
			return
		}
		if err != nil {
			if r := ctx.Err(); r != nil && !errors.Is(r, context.DeadlineExceeded) {
				return // client disconnected; nobody to tell
			}
			s.log.WarnContext(ctx, "stream failed after first byte",
				"provider", t.Provider, "model", t.Model, "request_id", RequestIDFrom(ctx), "error", err)
			msg, code := "upstream stream failed", "upstream_stream_error"
			if ctx.Err() != nil {
				msg, code = "request timed out", "upstream_timeout"
			}
			_ = writeEvent(w, rc, api.ErrorBody{Error: api.ErrorDetail{Message: msg, Type: "upstream_error", Code: code}})
			return
		}
	}
}

func writeEvent(w io.Writer, rc *http.ResponseController, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	buf := make([]byte, 0, len(data)+8)
	buf = append(buf, "data: "...)
	buf = append(buf, data...)
	buf = append(buf, '\n', '\n')
	if _, err := w.Write(buf); err != nil {
		return err
	}
	return rc.Flush()
}

func writeRequestError(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	var re *api.RequestError
	switch {
	case errors.As(err, &mbe):
		api.WriteError(w, http.StatusRequestEntityTooLarge, typeInvalidRequest, "request_too_large", "request body too large")
	case errors.As(err, &re):
		api.WriteError(w, http.StatusBadRequest, typeInvalidRequest, re.Code, re.Message)
	default:
		api.WriteError(w, http.StatusBadRequest, typeInvalidRequest, "invalid_request", "could not read request body")
	}
}

// writeUpstreamError maps a provider failure to what the client sees. Only the message
// extracted from a 4xx is passed through; anything else is replaced with a generic one so
// upstream internals never leak.
func (s *Server) writeUpstreamError(ctx context.Context, w http.ResponseWriter, t config.Target, err error) {
	var pe *provider.Error
	if !errors.As(err, &pe) {
		pe = &provider.Error{Provider: t.Provider, Err: err}
	}
	s.log.WarnContext(ctx, "upstream error",
		"provider", t.Provider, "model", t.Model, "upstream_status", pe.StatusCode,
		"timeout", pe.Timeout, "request_id", RequestIDFrom(ctx), "error", pe.Error())

	switch {
	case pe.Timeout:
		api.WriteError(w, http.StatusGatewayTimeout, "upstream_error", "upstream_timeout", "upstream provider timed out")
	case passthroughStatus(pe.StatusCode):
		api.WriteError(w, pe.StatusCode, typeInvalidRequest, "upstream_rejected", pe.Message)
	default:
		api.WriteError(w, http.StatusBadGateway, "upstream_error", "upstream_failure", "upstream provider error")
	}
}

func passthroughStatus(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
