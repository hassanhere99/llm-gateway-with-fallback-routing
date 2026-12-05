package budget

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/redisx"

	"github.com/alicebob/miniredis/v2"
)

type fakeSummer struct {
	micro      int64
	err        error
	calls      atomic.Int32
	from, to   time.Time
	beforeRead func()
}

func (f *fakeSummer) SpendMicro(_ context.Context, _ string, from, to time.Time) (int64, error) {
	f.calls.Add(1)
	f.from, f.to = from, to
	if f.beforeRead != nil {
		f.beforeRead()
	}
	return f.micro, f.err
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestBudget(t *testing.T, sum *fakeSummer, clk *clock) (*Budget, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb, err := redisx.Open(context.Background(), "redis://"+mr.Addr()+"/0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return New(rdb, sum, clk.now), mr
}

func at(s string) *clock {
	tm, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &clock{tm}
}

func mustReserve(t *testing.T, b *Budget, team string, budget, est int64) Reservation {
	t.Helper()
	r, err := b.Reserve(context.Background(), team, budget, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	return r
}

func TestMissingKeySeedsFromPostgresThenReserves(t *testing.T) {
	sum := &fakeSummer{micro: 4_000}
	b, mr := newTestBudget(t, sum, at("2026-03-15T10:00:00Z"))
	mustReserve(t, b, "t1", 10_000, 1_000)
	if got, _ := mr.Get("spend:{t1}:2026-03"); got != "5000" {
		t.Fatalf("spend = %q, want seed 4000 + reservation 1000", got)
	}
	if ttl := mr.TTL("spend:{t1}:2026-03"); ttl < 34*24*time.Hour || ttl > 35*24*time.Hour {
		t.Fatalf("ttl = %v, want about 35 days", ttl)
	}
	wantFrom, wantTo := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	if !sum.from.Equal(wantFrom) || !sum.to.Equal(wantTo) {
		t.Fatalf("summed %v..%v, want the whole calendar month", sum.from, sum.to)
	}
	mustReserve(t, b, "t1", 10_000, 1_000)
	if sum.calls.Load() != 1 {
		t.Fatalf("summer called %d times; an existing key must not re-seed", sum.calls.Load())
	}
}

func TestSeedDoesNotOverwriteConcurrentSeed(t *testing.T) {
	// Another gateway seeds and reserves between our miss and our SET NX.
	sum := &fakeSummer{micro: 100}
	b, mr := newTestBudget(t, sum, at("2026-03-15T10:00:00Z"))
	sum.beforeRead = func() { _ = mr.Set("spend:{t1}:2026-03", "700") }
	mustReserve(t, b, "t1", 10_000, 50)
	if got, _ := mr.Get("spend:{t1}:2026-03"); got != "750" {
		t.Fatalf("spend = %q, want the other seeder's 700 + 50", got)
	}
}

func TestOverBudgetRejectsWithoutReserving(t *testing.T) {
	b, mr := newTestBudget(t, &fakeSummer{}, at("2026-03-15T10:00:00Z"))
	mustReserve(t, b, "t1", 1_000, 600)
	_, err := b.Reserve(context.Background(), "t1", 1_000, 401)
	var ex *ExceededError
	if !errors.As(err, &ex) || ex.RemainingMicro != 400 {
		t.Fatalf("err = %v, want ExceededError with 400 remaining", err)
	}
	if got, _ := mr.Get("spend:{t1}:2026-03"); got != "600" {
		t.Fatalf("spend = %q; a rejection must not change it", got)
	}
	mustReserve(t, b, "t1", 1_000, 400) // exactly the budget is allowed
	if _, err := b.Reserve(context.Background(), "t1", 1_000, 1); !errors.As(err, &ex) || ex.RemainingMicro != 0 {
		t.Fatalf("err = %v, want exceeded with 0 remaining", err)
	}
}

func TestZeroBudgetBlocksWithoutRedis(t *testing.T) {
	sum := &fakeSummer{}
	b, mr := newTestBudget(t, sum, at("2026-03-15T10:00:00Z"))
	mr.Close() // any Redis call would now fail with a connection error
	_, err := b.Reserve(context.Background(), "t1", 0, 0)
	var ex *ExceededError
	if !errors.As(err, &ex) {
		t.Fatalf("err = %v, want ExceededError", err)
	}
	if sum.calls.Load() != 0 {
		t.Fatal("blocked team must not touch Postgres")
	}
}

func TestSettle(t *testing.T) {
	tests := []struct {
		name      string
		estimate  int64
		actual    int64
		wantSpend string
	}{
		{"cost less than estimate refunds", 1_000, 300, "300"},
		{"cost more than estimate charges the difference", 1_000, 1_800, "1800"},
		{"exact", 1_000, 1_000, "1000"},
		{"release on failure", 1_000, 0, "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, mr := newTestBudget(t, &fakeSummer{}, at("2026-03-15T10:00:00Z"))
			r := mustReserve(t, b, "t1", 1_000_000, tt.estimate)
			if err := b.Settle(context.Background(), r, tt.actual); err != nil {
				t.Fatal(err)
			}
			if got, _ := mr.Get("spend:{t1}:2026-03"); got != tt.wantSpend {
				t.Fatalf("spend = %q, want %q", got, tt.wantSpend)
			}
		})
	}
}

func TestSettleDoesNotRecreateMissingKey(t *testing.T) {
	b, mr := newTestBudget(t, &fakeSummer{}, at("2026-03-15T10:00:00Z"))
	r := mustReserve(t, b, "t1", 1_000_000, 1_000)
	mr.Del("spend:{t1}:2026-03") // Redis flushed mid-request
	if err := b.Settle(context.Background(), r, 0); err != nil {
		t.Fatal(err)
	}
	if mr.Exists("spend:{t1}:2026-03") {
		t.Fatal("settle must not recreate a flushed counter without a TTL")
	}
}

func TestSettleKeepsTTL(t *testing.T) {
	b, mr := newTestBudget(t, &fakeSummer{}, at("2026-03-15T10:00:00Z"))
	r := mustReserve(t, b, "t1", 1_000_000, 1_000)
	if err := b.Settle(context.Background(), r, 10); err != nil {
		t.Fatal(err)
	}
	if mr.TTL("spend:{t1}:2026-03") <= 0 {
		t.Fatal("settle dropped the TTL")
	}
}

func TestMonthKeyIsUTCAndSettleUsesReservationMonth(t *testing.T) {
	// 23:59:59 UTC on Mar 31 is already April 1 in UTC+2 and still March 31 in UTC-5.
	clk := at("2026-03-31T23:59:59Z")
	b, mr := newTestBudget(t, &fakeSummer{}, clk)
	r := mustReserve(t, b, "t1", 1_000_000, 500)
	if !mr.Exists("spend:{t1}:2026-03") || mr.Exists("spend:{t1}:2026-04") {
		t.Fatalf("keys = %v, want only the March key", mr.Keys())
	}
	clk.t = clk.t.Add(2 * time.Second) // the request ends in April
	if err := b.Settle(context.Background(), r, 100); err != nil {
		t.Fatal(err)
	}
	if got, _ := mr.Get("spend:{t1}:2026-03"); got != "100" {
		t.Fatalf("March spend = %q; settlement must hit the reservation's month", got)
	}
	mustReserve(t, b, "t1", 1_000_000, 7)
	if got, _ := mr.Get("spend:{t1}:2026-04"); got != "7" {
		t.Fatalf("April spend = %q, want a fresh counter", got)
	}
}

func TestMonthKeyNonUTCClock(t *testing.T) {
	loc := time.FixedZone("UTC+14", 14*3600)
	clk := &clock{time.Date(2026, 4, 1, 3, 0, 0, 0, loc)} // still March 31 in UTC
	b, mr := newTestBudget(t, &fakeSummer{}, clk)
	mustReserve(t, b, "t1", 1_000, 1)
	if !mr.Exists("spend:{t1}:2026-03") {
		t.Fatalf("keys = %v, want the UTC month", mr.Keys())
	}
}

func TestSeedErrorsAreReturned(t *testing.T) {
	sum := &fakeSummer{err: errors.New("postgres down")}
	b, _ := newTestBudget(t, sum, at("2026-03-15T10:00:00Z"))
	_, err := b.Reserve(context.Background(), "t1", 1_000, 1)
	var ex *ExceededError
	if err == nil || errors.As(err, &ex) {
		t.Fatalf("err = %v, want a non-ExceededError failure", err)
	}
}

func TestRedisDownIsAnError(t *testing.T) {
	b, mr := newTestBudget(t, &fakeSummer{}, at("2026-03-15T10:00:00Z"))
	mr.Close()
	_, err := b.Reserve(context.Background(), "t1", 1_000, 1)
	var ex *ExceededError
	if err == nil || errors.As(err, &ex) {
		t.Fatalf("err = %v, want a connection failure", err)
	}
}

func TestSaturatedEstimateIsRejected(t *testing.T) {
	b, mr := newTestBudget(t, &fakeSummer{}, at("2026-03-15T10:00:00Z"))
	_, err := b.Reserve(context.Background(), "t1", 1_000_000, 1<<63-1)
	var ex *ExceededError
	if !errors.As(err, &ex) {
		t.Fatalf("err = %v, want ExceededError", err)
	}
	if got, _ := mr.Get("spend:{t1}:2026-03"); got != "0" {
		t.Fatalf("spend = %q", got)
	}
}
