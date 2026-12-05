//go:build integration

package store

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/budget"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
)

func teamWithKey(t *testing.T, st *Store, name string) (teamID, keyID string) {
	t.Helper()
	ctx := context.Background()
	team, err := st.CreateTeam(ctx, name, "100", 60, 1000)
	if err != nil {
		t.Fatal(err)
	}
	key, prefix := auth.GenerateKey()
	k, err := st.CreateAPIKey(ctx, team.ID, "k", prefix, auth.Hash(key))
	if err != nil {
		t.Fatal(err)
	}
	return team.ID, k.ID
}

func TestInsertUsageEventsStoresExactCost(t *testing.T) {
	ctx := context.Background()
	st, pool := migrated(t)
	teamID, keyID := teamWithKey(t, st, "acme")
	at := time.Date(2026, 3, 31, 23, 59, 59, 0, time.UTC)
	events := []budget.Event{
		{At: at, RequestID: "r1", TeamID: teamID, KeyID: keyID, Alias: "smart", Provider: "openai", ProviderModel: "gpt",
			PromptTokens: 12, CompletionTokens: 34, CostMicro: 1, StatusCode: 200, Attempts: 1, LatencyMS: 55},
		{At: at, RequestID: "r2", TeamID: teamID, KeyID: keyID, Alias: "smart", CostMicro: 123_456_789_012, StatusCode: 502, Attempts: 2, LatencyMS: 9},
		{At: at, RequestID: "r3", TeamID: teamID, KeyID: keyID, Alias: "smart", CostMicro: 0, StatusCode: 200, Attempts: 1},
	}
	if err := st.InsertUsageEvents(ctx, events); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT request_id, cost_usd::text, prompt_tokens, completion_tokens, provider, provider_model, status_code, attempts, latency_ms, created_at
		FROM usage_events ORDER BY request_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := []struct {
		id, cost string
	}{{"r1", "0.00000100"}, {"r2", "123456.78901200"}, {"r3", "0.00000000"}}
	i := 0
	for rows.Next() {
		var id, cost, prov, model string
		var pt, ct, status, attempts, lat int
		var created time.Time
		if err := rows.Scan(&id, &cost, &pt, &ct, &prov, &model, &status, &attempts, &lat, &created); err != nil {
			t.Fatal(err)
		}
		if id != want[i].id || cost != want[i].cost || !created.Equal(at) {
			t.Fatalf("row %d = %s cost %s created %v, want %+v at %v", i, id, cost, created, want[i], at)
		}
		if i == 0 && (pt != 12 || ct != 34 || prov != "openai" || model != "gpt" || status != 200 || attempts != 1 || lat != 55) {
			t.Fatalf("row 0 fields wrong: %d %d %s %s %d %d %d", pt, ct, prov, model, status, attempts, lat)
		}
		i++
	}
	if i != 3 {
		t.Fatalf("read %d rows, want 3", i)
	}
}

func TestSpendMicroAndUsageCoverOnlyTheMonth(t *testing.T) {
	ctx := context.Background()
	st, _ := migrated(t)
	teamID, keyID := teamWithKey(t, st, "acme")
	otherID, otherKey := teamWithKey(t, st, "other")
	ev := func(team, key string, at time.Time, cost int64) budget.Event {
		return budget.Event{At: at, RequestID: "r", TeamID: team, KeyID: key, Alias: "a", CostMicro: cost, PromptTokens: 1, CompletionTokens: 2, StatusCode: 200, Attempts: 1}
	}
	mar := func(d, h int) time.Time { return time.Date(2026, 3, d, h, 0, 0, 0, time.UTC) }
	if err := st.InsertUsageEvents(ctx, []budget.Event{
		ev(teamID, keyID, time.Date(2026, 2, 28, 23, 59, 59, 0, time.UTC), 1_000_000), // previous month
		ev(teamID, keyID, mar(1, 0), 10),                                              // first instant of March counts
		ev(teamID, keyID, mar(31, 23), 25),
		ev(teamID, keyID, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), 1_000_000), // next month
		ev(otherID, otherKey, mar(5, 0), 999),
	}); err != nil {
		t.Fatal(err)
	}
	from, to := mar(1, 0), time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	if got, err := st.SpendMicro(ctx, teamID, from, to); err != nil || got != 35 {
		t.Fatalf("SpendMicro = %d, %v, want 35", got, err)
	}
	u, err := st.Usage(ctx, teamID, from, to)
	if err != nil || u != (UsageTotals{Requests: 2, PromptTokens: 2, CompletionTokens: 4, CostMicro: 35}) {
		t.Fatalf("Usage = %+v, %v", u, err)
	}
	if got, err := st.SpendMicro(ctx, teamID, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)); err != nil || got != 0 {
		t.Fatalf("empty month = %d, %v", got, err)
	}
}

func testBudget(t *testing.T, st *Store, now time.Time) (*budget.Budget, *redis.Client) {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	b, err := budget.New(context.Background(), url, st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	return b, rdb
}

func TestReserveSeedsFromUsageEvents(t *testing.T) {
	ctx := context.Background()
	st, _ := migrated(t)
	teamID, keyID := teamWithKey(t, st, "acme")
	now := time.Now().UTC()
	if err := st.InsertUsageEvents(ctx, []budget.Event{
		{At: now, RequestID: "r", TeamID: teamID, KeyID: keyID, Alias: "a", CostMicro: 700, StatusCode: 200, Attempts: 1},
	}); err != nil {
		t.Fatal(err)
	}
	b, rdb := testBudget(t, st, now)
	key := "spend:{" + teamID + "}:" + now.Format("2006-01")
	t.Cleanup(func() { rdb.Del(context.Background(), key) })

	if _, err := b.Reserve(ctx, teamID, 1_000, 301); err == nil {
		t.Fatal("700 recorded + 301 reserved must exceed a 1000 budget")
	}
	r, err := b.Reserve(ctx, teamID, 1_000, 300)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if got, _ := rdb.Get(ctx, key).Result(); got != "1000" {
		t.Fatalf("spend = %q, want seed 700 + 300", got)
	}
	if err := b.Settle(ctx, r, 50); err != nil {
		t.Fatal(err)
	}
	if got, _ := rdb.Get(ctx, key).Result(); got != "750" {
		t.Fatalf("spend after settle = %q, want 750", got)
	}
}

func TestConcurrentReservationsNeverExceedBudget(t *testing.T) {
	ctx := context.Background()
	st, _ := migrated(t)
	teamID, keyID := teamWithKey(t, st, "acme")
	now := time.Now().UTC()
	// A cold counter on purpose: the racing requests all try to seed it at once.
	if err := st.InsertUsageEvents(ctx, []budget.Event{
		{At: now, RequestID: "r", TeamID: teamID, KeyID: keyID, Alias: "a", CostMicro: 300, StatusCode: 200, Attempts: 1},
	}); err != nil {
		t.Fatal(err)
	}
	b, rdb := testBudget(t, st, now)
	key := "spend:{" + teamID + "}:" + now.Format("2006-01")
	t.Cleanup(func() { rdb.Del(context.Background(), key) })

	const workers, budgetMicro, estimate = 40, 1_000, 100
	var allowed, exceeded atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := b.Reserve(ctx, teamID, budgetMicro, estimate)
			var ex *budget.ExceededError
			switch {
			case err == nil:
				allowed.Add(1)
			case errors.As(err, &ex):
				exceeded.Add(1)
			default:
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Reserve: %v", err)
	}
	if allowed.Load() != 7 || exceeded.Load() != workers-7 {
		t.Fatalf("allowed %d, exceeded %d; want exactly 7 of %d (300 seeded + 7*100 = 1000)", allowed.Load(), exceeded.Load(), workers)
	}
	if got, _ := rdb.Get(ctx, key).Result(); got != "1000" {
		t.Fatalf("final spend = %q, want exactly the budget", got)
	}
}

func TestLedgerWriterEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, pool := migrated(t)
	teamID, keyID := teamWithKey(t, st, "acme")
	w := budget.NewWriter(st, cfgLedger(), nopLogger())
	for range 25 {
		w.Record(budget.Event{At: time.Now(), RequestID: "r", TeamID: teamID, KeyID: keyID, Alias: "a", CostMicro: 3, StatusCode: 200, Attempts: 1})
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := w.Close(cctx); err != nil {
		t.Fatal(err)
	}
	var n int
	var sum string
	if err := pool.QueryRow(ctx, "SELECT count(*), sum(cost_usd)::text FROM usage_events").Scan(&n, &sum); err != nil || n != 25 || sum != "0.00007500" {
		t.Fatalf("rows %d sum %s err %v", n, sum, err)
	}
	if w.Dropped() != 0 {
		t.Fatalf("dropped = %d", w.Dropped())
	}
}

func cfgLedger() config.Ledger {
	return config.Ledger{BatchSize: 10, FlushInterval: config.Duration(50 * time.Millisecond), Buffer: 100}
}

func nopLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
