// Package ratelimit enforces per-team RPM and TPM limits with token buckets in Redis.
package ratelimit

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
)

//go:embed allow.lua
var allowSrc string

//go:embed debit.lua
var debitSrc string

var (
	allowScript = redis.NewScript(allowSrc)
	debitScript = redis.NewScript(debitSrc)
)

// bucketTTL outlives a full refill from the deepest debt (-limit to +limit takes two
// minutes), so a key only expires once its bucket would be full anyway; an expired key
// reads as a full bucket. Idle teams therefore cost no memory.
const bucketTTL = 125 * time.Second

// Reason says why a request was not allowed.
type Reason int

// The reasons. TooLarge and Blocked never reach Redis.
const (
	// ReasonNone means the request was allowed.
	ReasonNone Reason = iota
	// ReasonRPM means the request bucket is empty; retry after Result.RetryAfter.
	ReasonRPM
	// ReasonTPM means the token bucket is too low for this request; retry after
	// Result.RetryAfter.
	ReasonTPM
	// ReasonTooLarge means the estimated prompt alone exceeds the team's whole TPM
	// capacity, so waiting can never help. RetryAfter is zero.
	ReasonTooLarge
	// ReasonBlocked means the team's RPM or TPM limit is 0, which means blocked.
	ReasonBlocked
)

// Result is the outcome of Allow. Remaining values are what is left after this request
// was consumed (or, when rejected, what the buckets hold) and are only meaningful when
// the script ran, i.e. for ReasonNone, ReasonRPM and ReasonTPM.
type Result struct {
	Allowed      bool
	Reason       Reason
	RetryAfter   time.Duration
	RPMLimit     int
	TPMLimit     int
	RPMRemaining int64
	TPMRemaining int64
}

// HasRemaining reports whether the remaining counts come from Redis.
func (r Result) HasRemaining() bool {
	return r.Reason == ReasonNone || r.Reason == ReasonRPM || r.Reason == ReasonTPM
}

// Limiter is the Redis-backed rate limiter.
type Limiter struct {
	rdb *redis.Client
}

// New connects to the Redis at url and pings it; it fails fast if unset or unreachable.
func New(ctx context.Context, url string) (*Limiter, error) {
	if url == "" {
		return nil, errors.New("REDIS_URL is not set (e.g. redis://localhost:6379/0)")
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parsing REDIS_URL: %w", err)
	}
	// The limiter is on the request hot path: fail quickly rather than stall requests.
	opt.DialTimeout = 2 * time.Second
	opt.ReadTimeout = 500 * time.Millisecond
	opt.WriteTimeout = 500 * time.Millisecond
	// A timed-out EVALSHA may still have run; retrying it could consume twice.
	opt.MaxRetries = -1
	l := &Limiter{rdb: redis.NewClient(opt)}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := l.Ping(pctx); err != nil {
		_ = l.rdb.Close()
		return nil, fmt.Errorf("connecting to redis: %w", err)
	}
	return l, nil
}

// Ping checks that Redis answers.
func (l *Limiter) Ping(ctx context.Context) error {
	if err := l.rdb.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis ping: %w", err)
	}
	return nil
}

// Close releases the connection pool.
func (l *Limiter) Close() error { return l.rdb.Close() }

// The {team} hash tag keeps both keys in one slot should Redis ever be clustered.
func rpmKey(teamID string) string { return "rl:{" + teamID + "}:rpm" }
func tpmKey(teamID string) string { return "rl:{" + teamID + "}:tpm" }

// Allow consumes one request and tpmCost tokens from the team's buckets, or consumes
// nothing and says which limit stopped the request. A limit of 0 blocks the team.
func (l *Limiter) Allow(ctx context.Context, teamID string, rpmLimit, tpmLimit, tpmCost int) (Result, error) {
	res := Result{RPMLimit: rpmLimit, TPMLimit: tpmLimit}
	switch {
	case rpmLimit <= 0 || tpmLimit <= 0:
		res.Reason = ReasonBlocked
		return res, nil
	case tpmCost > tpmLimit:
		res.Reason = ReasonTooLarge
		return res, nil
	}
	raw, err := allowScript.Run(ctx, l.rdb, []string{rpmKey(teamID), tpmKey(teamID)},
		rpmLimit, tpmLimit, tpmCost, bucketTTL.Milliseconds()).Int64Slice()
	if err != nil {
		return res, fmt.Errorf("rate limit script: %w", err)
	}
	if len(raw) != 4 {
		return res, fmt.Errorf("rate limit script: unexpected reply %v", raw)
	}
	res.RetryAfter = time.Duration(raw[1]) * time.Millisecond
	res.RPMRemaining, res.TPMRemaining = raw[2], raw[3]
	switch raw[0] {
	case 0:
		res.Allowed = true
	case 1:
		res.Reason = ReasonRPM
	case 2:
		res.Reason = ReasonTPM
	default:
		return res, fmt.Errorf("rate limit script: unexpected status %d", raw[0])
	}
	return res, nil
}

// Debit subtracts tokens already spent (completion tokens) from the team's TPM bucket
// without checking capacity. The bucket floors at -tpmLimit.
func (l *Limiter) Debit(ctx context.Context, teamID string, tpmLimit, tokens int) error {
	if tokens <= 0 || tpmLimit <= 0 {
		return nil
	}
	if err := debitScript.Run(ctx, l.rdb, []string{tpmKey(teamID)}, tpmLimit, tokens, bucketTTL.Milliseconds()).Err(); err != nil {
		return fmt.Errorf("debit script: %w", err)
	}
	return nil
}

// EstimatePromptTokens is deliberately rough: ceil(content bytes / 4) plus 4 per message
// for role and framing. It only has to be cheap and close enough to gate admission; the
// completion side is reconciled against real usage after the response (Debit).
func EstimatePromptTokens(req *api.ChatRequest) int {
	bytes := 0
	for _, m := range req.Messages {
		bytes += len(m.Content)
	}
	return (bytes+3)/4 + 4*len(req.Messages)
}

// EstimateCompletionTokens estimates tokens from generated text bytes, for responses
// that carry no usage (a stream cut short, or a provider that omits it).
func EstimateCompletionTokens(textBytes int) int {
	return (textBytes + 3) / 4
}
