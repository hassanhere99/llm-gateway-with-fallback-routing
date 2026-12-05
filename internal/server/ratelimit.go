package server

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/ratelimit"
)

// RateLimiter is the part of *ratelimit.Limiter the handlers use; it exists so handler
// tests can run without Redis.
type RateLimiter interface {
	Allow(ctx context.Context, teamID string, rpmLimit, tpmLimit, tpmCost int) (ratelimit.Result, error)
	Debit(ctx context.Context, teamID string, tpmLimit, tokens int) error
}

const (
	typeRateLimit = "rate_limit_error"
	// afterRequestTimeout bounds post-response accounting, which runs on a context
	// detached from the request because the client may already be gone.
	afterRequestTimeout = time.Second
)

// admit applies the team's rate limits. It returns false after writing the response when
// the request must not proceed.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, p auth.Principal, req *api.ChatRequest) bool {
	if s.Limiter == nil {
		return true
	}
	ctx := r.Context()
	if p.TeamID == "" {
		// Auth always runs first; reaching here means the wiring is broken, and an
		// unattributed request must not bypass limits.
		s.log.ErrorContext(ctx, "rate limiting without an authenticated team", "request_id", RequestIDFrom(ctx))
		api.WriteError(w, http.StatusInternalServerError, "server_error", "internal_error", "internal error")
		return false
	}
	res, err := s.Limiter.Allow(ctx, p.TeamID, p.RPMLimit, p.TPMLimit, ratelimit.EstimatePromptTokens(req))
	if err != nil {
		if ctx.Err() != nil {
			w.WriteHeader(statusClientClosedRequest)
			return false
		}
		s.log.ErrorContext(ctx, "rate limiter unavailable", "error", err, "team", p.TeamName, "request_id", RequestIDFrom(ctx))
		api.WriteError(w, http.StatusServiceUnavailable, "server_error", "rate_limiter_unavailable",
			"rate limiting is temporarily unavailable")
		return false
	}

	h := w.Header()
	if res.HasRemaining() {
		h.Set("x-ratelimit-limit-requests", strconv.Itoa(res.RPMLimit))
		h.Set("x-ratelimit-remaining-requests", strconv.FormatInt(max(res.RPMRemaining, 0), 10))
		h.Set("x-ratelimit-limit-tokens", strconv.Itoa(res.TPMLimit))
		h.Set("x-ratelimit-remaining-tokens", strconv.FormatInt(max(res.TPMRemaining, 0), 10))
	}
	if res.Allowed {
		return true
	}

	var code, msg string
	switch res.Reason {
	case ratelimit.ReasonRPM:
		code, msg = "rpm_exceeded", "requests per minute limit exceeded for this team"
	case ratelimit.ReasonTPM:
		code, msg = "tpm_exceeded", "tokens per minute limit exceeded for this team"
	case ratelimit.ReasonTooLarge:
		// No Retry-After: waiting never helps, so clients must not retry this request.
		code, msg = "request_too_large_for_tpm", "request is larger than this team's whole tokens-per-minute limit; shorten the prompt"
	case ratelimit.ReasonBlocked:
		code, msg = "rate_limit_blocked", "this team's rate limit is 0, so requests are blocked"
	}
	if res.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(res.RetryAfter.Seconds())))))
	}
	api.WriteError(w, http.StatusTooManyRequests, typeRateLimit, code, msg)
	return false
}

// usage is what the handler observed of a response, for post-response accounting.
type usage struct {
	reported  *api.Usage
	textBytes int
}

func (u *usage) observeResponse(resp *api.ChatResponse) {
	u.reported = resp.Usage
	for _, c := range resp.Choices {
		u.textBytes += len(c.Message.Content)
	}
}

func (u *usage) observeChunk(c *api.ChatChunk) {
	if c.Usage != nil {
		u.reported = c.Usage
	}
	for _, ch := range c.Choices {
		u.textBytes += len(ch.Delta.Content)
	}
}

// completionTokens prefers the provider's number and falls back to a text-length
// estimate (stream cut short, provider without usage).
func (u *usage) completionTokens() int {
	if u.reported != nil {
		return u.reported.CompletionTokens
	}
	return ratelimit.EstimateCompletionTokens(u.textBytes)
}

// afterRequest is the single place for accounting that happens once a response is over,
// whether it completed, failed or the client left. Later phases add budget settlement and
// the usage ledger here. It runs synchronously so work finishes before shutdown, on a
// short context that survives the request's cancellation.
func (s *Server) afterRequest(reqCtx context.Context, p auth.Principal, _ *api.ChatRequest, u *usage) {
	if s.Limiter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), afterRequestTimeout)
	defer cancel()
	// The prompt was charged up front from an estimate; only completion tokens are
	// debited here (the bucket may go negative by design).
	if err := s.Limiter.Debit(ctx, p.TeamID, p.TPMLimit, u.completionTokens()); err != nil && !errors.Is(err, context.Canceled) {
		s.log.ErrorContext(ctx, "tpm debit failed", "error", err, "team", p.TeamName, "request_id", RequestIDFrom(reqCtx))
	}
}
