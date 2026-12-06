package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/router"
)

const typeInvalidRequest = "invalid_request_error"

// statusClientClosedRequest is nginx's non-standard code, used so the access log does not
// show a 200 for a request whose client left before an answer existed.
const statusClientClosedRequest = 499

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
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

	// Rate limiting needs the decoded body for the token estimate and the model check
	// first, so malformed or unknown-model requests do not consume quota.
	p, _ := auth.PrincipalFrom(r.Context())
	if !s.admit(w, r, p, req) {
		return
	}

	used := usage{start: time.Now(), alias: req.Model, status: http.StatusOK}
	if !s.reserve(w, r, p, req, targets, &used) {
		return
	}
	// From here on the request is accounted for: afterRequest settles the reservation,
	// debits TPM and records the usage event however the request ends.
	defer s.afterRequest(r.Context(), p, req, &used)

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Server.RequestTimeout.Std())
	defer cancel()
	if req.Stream {
		s.serveStream(ctx, w, req, &used)
		return
	}
	s.serveChat(ctx, w, req, &used)
}

func (s *Server) serveChat(ctx context.Context, w http.ResponseWriter, req *api.ChatRequest, used *usage) {
	resp, meta, err := s.router.Chat(ctx, req.Model, req)
	s.logAttempts(ctx, req.Model, meta)
	used.meta = meta
	if err != nil {
		used.status = s.writeRouteError(ctx, w, meta, err)
		return
	}
	used.observeResponse(resp)
	setRouteHeaders(w.Header(), meta)
	w.Header().Set("Content-Type", "application/json")
	// The status line is already sent; an encode failure means the client went away.
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) serveStream(ctx context.Context, w http.ResponseWriter, req *api.ChatRequest, used *usage) {
	// The router returns only once a content-bearing chunk is in hand, so no header has
	// gone out yet and failing over to another target was still possible.
	st, meta, err := s.router.ChatStream(ctx, req.Model, req)
	s.logAttempts(ctx, req.Model, meta)
	used.meta = meta
	if err != nil {
		used.status = s.writeRouteError(ctx, w, meta, err)
		return
	}
	defer func() { _ = st.Close() }()
	t := meta.Answered
	s.metrics.TTFT.WithLabelValues(req.Model, t.Provider).Observe(time.Since(used.start).Seconds())

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	setRouteHeaders(h, meta)
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	wantUsage := req.WantsUsage()

	// Head is the buffered preamble plus the commit chunk; replay it before reading on.
	head := st.Head
	var chunk *api.ChatChunk
	for {
		if len(head) > 0 {
			chunk, head = head[0], head[1:]
		}
		// Count before writing: a client that disconnects mid-write still consumed these.
		used.observeChunk(chunk)
		// We always ask upstream for usage; the client only sees it if it asked too.
		if wantUsage || !chunk.IsUsageOnly() {
			if err := writeEvent(w, rc, chunk); err != nil {
				used.status = statusClientClosedRequest // client is gone
				return
			}
		}
		if len(head) > 0 {
			continue
		}
		chunk, err = st.Recv()
		if errors.Is(err, io.EOF) {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			_ = rc.Flush()
			return
		}
		if err != nil {
			if r := ctx.Err(); r != nil && !errors.Is(r, context.DeadlineExceeded) {
				used.status = statusClientClosedRequest // client disconnected; nobody to tell
				return
			}
			// The client saw 200 and keeps seeing it: the status line went out with the
			// first chunk. The ledger and metrics record the outcome instead, so a
			// stream that died upstream is 502 there, not a success.
			used.status = http.StatusBadGateway
			st.Fail()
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

func setRouteHeaders(h http.Header, meta router.Meta) {
	if n := meta.Calls(); n > 0 {
		h.Set("X-Gateway-Attempts", strconv.Itoa(n))
	}
	if t := meta.Answered; t.Provider != "" {
		h.Set("X-Gateway-Provider", t.Provider+"/"+t.Model)
	}
}

// logAttempts writes the one summary line per request, plus a loud line for every
// 401/403 because those mean our own provider key is wrong.
func (s *Server) logAttempts(ctx context.Context, alias string, meta router.Meta) {
	id := RequestIDFrom(ctx)
	for _, a := range meta.Attempts {
		var pe *provider.Error
		if errors.As(a.Err, &pe) && (pe.StatusCode == http.StatusUnauthorized || pe.StatusCode == http.StatusForbidden) {
			s.log.ErrorContext(ctx, "provider rejected our credentials; check its API key",
				"provider", a.Target.Provider, "upstream_status", pe.StatusCode, "request_id", id)
		}
	}
	answered := ""
	if t := meta.Answered; t.Provider != "" {
		answered = t.Provider + "/" + t.Model
	}
	attrs := []any{"alias", alias, "attempts", meta.Summary(), "provider", answered, "request_id", id}
	if p, ok := auth.PrincipalFrom(ctx); ok {
		attrs = append(attrs, "team", p.TeamName, "key_prefix", p.KeyPrefix)
	}
	s.log.InfoContext(ctx, "chat routed", attrs...)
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

// writeRouteError maps a router failure to what the client sees. Only the message
// extracted from a 4xx is passed through; anything else is replaced with a generic one so
// upstream internals never leak.
func (s *Server) writeRouteError(ctx context.Context, w http.ResponseWriter, meta router.Meta, err error) int {
	var f *router.Failure
	if !errors.As(err, &f) {
		f = &router.Failure{Kind: router.KindUpstream, Err: err}
	}
	setRouteHeaders(w.Header(), meta)
	if f.Kind == router.KindCanceled {
		w.WriteHeader(statusClientClosedRequest)
		return statusClientClosedRequest
	}
	var pe *provider.Error
	if errors.As(f.Err, &pe) {
		s.log.WarnContext(ctx, "upstream error",
			"provider", pe.Provider, "upstream_status", pe.StatusCode,
			"timeout", pe.Timeout, "request_id", RequestIDFrom(ctx), "error", pe.Error())
	}

	status := http.StatusBadGateway
	typ, code, msg := "upstream_error", "upstream_failure", "upstream provider error"
	switch {
	case f.Kind == router.KindUnavailable:
		status, code, msg = http.StatusServiceUnavailable, "all_providers_unavailable", "all upstream providers are temporarily unavailable"
	case f.Kind == router.KindTimeout:
		status, code, msg = http.StatusGatewayTimeout, "upstream_timeout", "upstream provider timed out"
	case f.Kind == router.KindRejected && pe != nil && passthroughStatus(pe.StatusCode):
		status, typ, code, msg = pe.StatusCode, typeInvalidRequest, "upstream_rejected", pe.Message
	}
	api.WriteError(w, status, typ, code, msg)
	return status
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
