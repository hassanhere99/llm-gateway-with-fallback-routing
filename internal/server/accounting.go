package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/budget"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/ratelimit"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/router"
)

// Budgeter is the part of *budget.Budget the handlers use; it exists so handler tests
// can run without Redis.
type Budgeter interface {
	Reserve(ctx context.Context, teamID string, budgetMicro, estimate int64) (budget.Reservation, error)
	Settle(ctx context.Context, r budget.Reservation, actual int64) error
}

// UsageRecorder queues a usage event; *budget.Writer implements it without blocking.
type UsageRecorder interface {
	Record(ev budget.Event)
}

const (
	typeInsufficientQuota = "insufficient_quota"
	// reserveTimeout bounds the budget check, including seeding a cold counter from
	// Postgres, so a slow dependency fails the request instead of hanging it.
	reserveTimeout = 3 * time.Second
	// afterRequestTimeout bounds post-response accounting, which runs on a context
	// detached from the request because the client may already be gone.
	afterRequestTimeout = 2 * time.Second
)

// UsageEstimated counts responses whose cost came from our own token estimate because
// the provider reported no usage.
func (s *Server) UsageEstimated() int64 { return s.usageEstimated.Load() }

// reserve holds the request's worst-case cost against the team's monthly budget. It
// returns false after writing the response when the request must not proceed.
//
// It runs after the rate limiter, so a request refused here has already consumed one RPM
// slot and its prompt estimate of TPM. Refunding would need a second Redis round trip
// on a path that is already rejecting; a team over budget has no legitimate reason to
// keep retrying.
func (s *Server) reserve(w http.ResponseWriter, r *http.Request, p auth.Principal, req *api.ChatRequest, targets []config.Target, u *usage) bool {
	if s.Budget == nil {
		return true
	}
	ctx := r.Context()
	if p.TeamID == "" {
		s.log.ErrorContext(ctx, "budget check without an authenticated team", "request_id", RequestIDFrom(ctx))
		api.WriteError(w, http.StatusInternalServerError, "server_error", "internal_error", "internal error")
		return false
	}
	prices := make([]config.Price, len(targets))
	for i, t := range targets {
		prices[i], _ = s.cfg.PriceOf(t) // Load guarantees a price for every target
	}
	completion := budget.DefaultMaxCompletionTokens
	switch {
	case req.MaxCompletionTokens != nil:
		completion = *req.MaxCompletionTokens
	case req.MaxTokens != nil:
		completion = *req.MaxTokens
	}
	estimate := budget.Estimate(prices, ratelimit.EstimatePromptTokens(req), completion)

	rctx, cancel := context.WithTimeout(ctx, reserveTimeout)
	defer cancel()
	res, err := s.Budget.Reserve(rctx, p.TeamID, p.MonthlyBudgetMicroUSD, estimate)
	var exceeded *budget.ExceededError
	switch {
	case err == nil:
		u.reservation = &res
		return true
	case errors.As(err, &exceeded):
		s.metrics.BudgetRejected.WithLabelValues(p.TeamName).Inc()
		api.WriteError(w, http.StatusPaymentRequired, typeInsufficientQuota, "budget_exceeded",
			"monthly budget exceeded for this team; remaining this month: $"+budget.FormatUSD(exceeded.RemainingMicro))
	case ctx.Err() != nil:
		w.WriteHeader(statusClientClosedRequest)
	default:
		s.log.ErrorContext(ctx, "budget unavailable", "error", err, "team", p.TeamName, "request_id", RequestIDFrom(ctx))
		api.WriteError(w, http.StatusServiceUnavailable, "server_error", "budget_unavailable",
			"budget checking is temporarily unavailable")
	}
	return false
}

// usage is what the handler observed of a request, for post-response accounting.
type usage struct {
	start       time.Time
	alias       string
	status      int
	meta        router.Meta
	reservation *budget.Reservation // nil when budgets are not enforced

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
// whether it completed, failed or the client left: TPM debit, budget settlement and the
// usage event. It runs synchronously so work finishes before shutdown, on a short
// context that survives the request's cancellation.
func (s *Server) afterRequest(reqCtx context.Context, p auth.Principal, req *api.ChatRequest, u *usage) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), afterRequestTimeout)
	defer cancel()
	id := RequestIDFrom(reqCtx)

	if s.Limiter != nil {
		// The prompt was charged up front from an estimate; only completion tokens are
		// debited here (the bucket may go negative by design).
		if err := s.Limiter.Debit(ctx, p.TeamID, p.TPMLimit, u.completionTokens()); err != nil && !errors.Is(err, context.Canceled) {
			s.log.ErrorContext(ctx, "tpm debit failed", "error", err, "team", p.TeamName, "request_id", id)
		}
	}

	// No provider answered (all failed, or the client left first): nothing was billed
	// to us that we know of, so the cost is 0 and the whole reservation is released.
	answered := u.meta.Answered
	var prompt, completion int
	var cost int64
	if answered.Provider != "" {
		if u.reported != nil {
			prompt, completion = u.reported.PromptTokens, u.reported.CompletionTokens
		} else {
			prompt, completion = ratelimit.EstimatePromptTokens(req), u.completionTokens()
			s.usageEstimated.Add(1)
		}
		price, _ := s.cfg.PriceOf(answered)
		cost = budget.Cost(price, prompt, completion)
	}

	if u.reservation != nil {
		if err := s.Budget.Settle(ctx, *u.reservation, cost); err != nil && !errors.Is(err, context.Canceled) {
			// The reservation stays held, which errs on the side of blocking spend.
			s.log.ErrorContext(ctx, "budget settle failed", "error", err, "team", p.TeamName, "request_id", id)
		}
	}

	s.metrics.ObserveRequest(p.TeamName, u.alias, answered.Provider, u.status, time.Since(u.start), prompt, completion, cost)

	if s.Ledger != nil {
		s.Ledger.Record(budget.Event{
			At: time.Now(), RequestID: id, TeamID: p.TeamID, KeyID: p.KeyID, Alias: u.alias,
			Provider: answered.Provider, ProviderModel: answered.Model,
			PromptTokens: prompt, CompletionTokens: completion, CostMicro: cost,
			StatusCode: u.status, Attempts: u.meta.Calls(), LatencyMS: int(time.Since(u.start).Milliseconds()),
		})
	}
}
