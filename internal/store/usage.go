package store

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/budget"
)

var usageColumns = []string{
	"request_id", "team_id", "api_key_id", "model_alias", "provider", "provider_model",
	"prompt_tokens", "completion_tokens", "cost_usd", "status_code", "attempts", "latency_ms", "created_at",
}

// InsertUsageEvents writes a batch with COPY. Cost goes in as an exact numeric built
// from integer micro-USD (value * 10^-6), never through a float.
func (s *Store) InsertUsageEvents(ctx context.Context, events []budget.Event) error {
	rows := make([][]any, len(events))
	for i, e := range events {
		cost := pgtype.Numeric{Int: big.NewInt(e.CostMicro), Exp: -6, Valid: true}
		rows[i] = []any{e.RequestID, e.TeamID, e.KeyID, e.Alias, e.Provider, e.ProviderModel,
			int32(e.PromptTokens), int32(e.CompletionTokens), cost, int32(e.StatusCode), int32(e.Attempts), int32(e.LatencyMS), e.At}
	}
	if _, err := s.pool.CopyFrom(ctx, pgx.Identifier{"usage_events"}, usageColumns, pgx.CopyFromRows(rows)); err != nil {
		return fmt.Errorf("copying %d usage events: %w", len(events), err)
	}
	return nil
}

// SpendMicro is the team's recorded spend in [from, to), in micro-USD, rounded up.
func (s *Store) SpendMicro(ctx context.Context, teamID string, from, to time.Time) (int64, error) {
	var micro int64
	err := s.pool.QueryRow(ctx,
		`SELECT ceil(COALESCE(SUM(cost_usd), 0) * 1000000)::bigint FROM usage_events
		 WHERE team_id = $1::uuid AND created_at >= $2 AND created_at < $3`, teamID, from, to).Scan(&micro)
	if err != nil {
		return 0, fmt.Errorf("summing usage: %w", err)
	}
	return micro, nil
}

// UsageTotals is a team's usage over a time range.
type UsageTotals struct {
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	CostMicro        int64
}

// Usage totals a team's events in [from, to).
func (s *Store) Usage(ctx context.Context, teamID string, from, to time.Time) (UsageTotals, error) {
	var u UsageTotals
	err := s.pool.QueryRow(ctx,
		`SELECT count(*), COALESCE(sum(prompt_tokens), 0)::bigint, COALESCE(sum(completion_tokens), 0)::bigint,
		        ceil(COALESCE(sum(cost_usd), 0) * 1000000)::bigint
		 FROM usage_events WHERE team_id = $1::uuid AND created_at >= $2 AND created_at < $3`,
		teamID, from, to).Scan(&u.Requests, &u.PromptTokens, &u.CompletionTokens, &u.CostMicro)
	if err != nil {
		return UsageTotals{}, fmt.Errorf("totalling usage: %w", err)
	}
	return u, nil
}
