// Package budget enforces per-team monthly spend limits in Redis and records usage
// events to Postgres.
package budget

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

//go:embed reserve.lua
var reserveSrc string

//go:embed settle.lua
var settleSrc string

var (
	reserveScript = redis.NewScript(reserveSrc)
	settleScript  = redis.NewScript(settleSrc)
)

// keyTTL keeps a month's counter past the month's end (for late settlements) and then
// lets it go; a missing key is simply re-seeded from Postgres.
const keyTTL = 35 * 24 * time.Hour

// Summer reports a team's recorded spend in a half-open time range, in micro-USD.
type Summer interface {
	SpendMicro(ctx context.Context, teamID string, from, to time.Time) (int64, error)
}

// ExceededError means the reservation was refused. RemainingMicro is the team's own
// unspent budget (never negative), which is safe to show to that team.
type ExceededError struct{ RemainingMicro int64 }

func (e *ExceededError) Error() string {
	return "monthly budget exceeded (remaining " + FormatUSD(e.RemainingMicro) + " USD)"
}

// Reservation is an amount held against a team's month. Settle it exactly once.
type Reservation struct {
	key      string
	Estimate int64
}

// Budget is the Redis-backed spend counter.
type Budget struct {
	rdb    *redis.Client
	summer Summer
	now    func() time.Time
}

// New connects to the Redis at url and pings it. now is injectable for tests; nil means
// time.Now.
func New(ctx context.Context, url string, summer Summer, now func() time.Time) (*Budget, error) {
	if url == "" {
		return nil, errors.New("REDIS_URL is not set (e.g. redis://localhost:6379/0)")
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parsing REDIS_URL: %w", err)
	}
	// Same reasoning as the rate limiter: fail fast on the hot path, and never retry an
	// INCRBY that may already have been applied.
	opt.DialTimeout = 2 * time.Second
	opt.ReadTimeout = 500 * time.Millisecond
	opt.WriteTimeout = 500 * time.Millisecond
	opt.MaxRetries = -1
	b := newBudget(redis.NewClient(opt), summer, now)
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := b.rdb.Ping(pctx).Err(); err != nil {
		_ = b.rdb.Close()
		return nil, fmt.Errorf("connecting to redis: %w", err)
	}
	return b, nil
}

func newBudget(rdb *redis.Client, summer Summer, now func() time.Time) *Budget {
	if now == nil {
		now = time.Now
	}
	return &Budget{rdb: rdb, summer: summer, now: now}
}

// Close releases the connection pool.
func (b *Budget) Close() error { return b.rdb.Close() }

// monthStart is the first instant of t's calendar month in UTC.
func monthStart(t time.Time) time.Time {
	y, m, _ := t.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
}

// The {team} hash tag mirrors the rate-limit keys, keeping a team's keys in one slot.
func spendKey(teamID string, month time.Time) string {
	return "spend:{" + teamID + "}:" + month.Format("2006-01")
}

// Reserve holds estimate micro-USD against the team's current month, or returns an
// *ExceededError. Any other error means the budget could not be checked (Redis or, while
// seeding a cold counter, Postgres is down) and the request must not proceed.
func (b *Budget) Reserve(ctx context.Context, teamID string, budgetMicro, estimate int64) (Reservation, error) {
	if budgetMicro <= 0 { // 0 means blocked; no need to ask Redis
		return Reservation{}, &ExceededError{}
	}
	month := monthStart(b.now())
	key := spendKey(teamID, month)
	for attempt := 0; ; attempt++ {
		status, spend, err := b.reserve(ctx, key, budgetMicro, estimate)
		if err != nil {
			return Reservation{}, err
		}
		switch status {
		case reserved:
			return Reservation{key: key, Estimate: estimate}, nil
		case overBudget:
			return Reservation{}, &ExceededError{RemainingMicro: max(budgetMicro-spend, 0)}
		}
		if attempt > 0 {
			// Seeded a moment ago and gone again: Redis was flushed in between.
			return Reservation{}, errors.New("spend counter vanished right after seeding")
		}
		if err := b.seed(ctx, teamID, key, month); err != nil {
			return Reservation{}, err
		}
	}
}

const (
	reserved   = 0
	overBudget = 1
	missing    = 2
)

func (b *Budget) reserve(ctx context.Context, key string, budgetMicro, estimate int64) (status, spend int64, err error) {
	raw, err := reserveScript.Run(ctx, b.rdb, []string{key}, budgetMicro, estimate).Int64Slice()
	if err != nil {
		return 0, 0, fmt.Errorf("reserve script: %w", err)
	}
	if len(raw) != 2 {
		return 0, 0, fmt.Errorf("reserve script: unexpected reply %v", raw)
	}
	return raw[0], raw[1], nil
}

// seed initialises a missing counter from the month's recorded spend (PLAN 6.3 step 3).
// Events still buffered in the ledger are not in Postgres yet, so after a Redis flush the
// counter undercounts by at most one flush interval of spend. SET NX makes concurrent
// seeders (several requests, several gateways) agree on one value.
func (b *Budget) seed(ctx context.Context, teamID, key string, month time.Time) error {
	sum, err := b.summer.SpendMicro(ctx, teamID, month, month.AddDate(0, 1, 0))
	if err != nil {
		return fmt.Errorf("seeding spend from postgres: %w", err)
	}
	if err := b.rdb.SetNX(ctx, key, strconv.FormatInt(sum, 10), keyTTL).Err(); err != nil {
		return fmt.Errorf("seeding spend counter: %w", err)
	}
	return nil
}

// Settle replaces the reservation with the actual cost: it adds actual-estimate, which
// is negative when the request cost less than reserved. Pass actual 0 to release a
// request that failed. It must run on a context that outlives the request's.
func (b *Budget) Settle(ctx context.Context, r Reservation, actual int64) error {
	delta := actual - r.Estimate
	if r.key == "" || delta == 0 {
		return nil
	}
	if err := settleScript.Run(ctx, b.rdb, []string{r.key}, delta).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("settle script: %w", err)
	}
	return nil
}
