//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
)

// testPool returns a pool whose search_path is a fresh random schema, dropped on
// cleanup, so tests never touch tables in public.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	var b [6]byte
	_, _ = rand.Read(b[:])
	schema := "itest_" + hex.EncodeToString(b[:])

	admin, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	pool, err := Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func migrated(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool := testPool(t)
	if _, err := Migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	return New(pool), pool
}

func TestMigrateIdempotent(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	first, err := Migrate(ctx, pool)
	if err != nil || !slices.Equal(first, []int{1}) {
		t.Fatalf("first run: %v, %v", first, err)
	}
	second, err := Migrate(ctx, pool)
	if err != nil || len(second) != 0 {
		t.Fatalf("second run applied %v, %v", second, err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil || n != 1 {
		t.Fatalf("schema_migrations rows = %d, %v", n, err)
	}
}

func TestMigrateConcurrent(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	var wg sync.WaitGroup
	results := make([][]int, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = Migrate(ctx, pool)
		}()
	}
	wg.Wait()
	applied := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("migrator %d: %v", i, errs[i])
		}
		applied += len(results[i])
	}
	if applied != 1 {
		t.Fatalf("migration applied %d times across migrators, want exactly 1", applied)
	}
}

func TestMigrateRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES (9999, 'from_the_future')"); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(ctx, pool); err == nil {
		t.Fatal("expected refusal when the database is ahead of the binary")
	}
}

func TestMigrateRollsBackFailedMigration(t *testing.T) {
	// A failing statement must not leave a half-applied migration behind: verified by
	// running the same transaction shape applyOne uses against a bad statement.
	ctx := context.Background()
	pool := testPool(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "CREATE TABLE schema_migrations (version int primary key, name text, applied_at timestamptz default now())"); err != nil {
		t.Fatal(err)
	}
	err = applyOne(ctx, conn, migration{version: 7, name: "bad", sql: "CREATE TABLE half (id int); SELECT nope FROM nowhere;"})
	if err == nil {
		t.Fatal("expected error")
	}
	var n int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil || n != 0 {
		t.Fatalf("version recorded despite failure: %d %v", n, err)
	}
	if _, err := conn.Exec(ctx, "SELECT 1 FROM half"); err == nil {
		t.Fatal("table from failed migration survived")
	}
}

func TestTeamsAndKeysRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, _ := migrated(t)

	team, err := st.CreateTeam(ctx, "acme", "50", 60, 100000)
	if err != nil {
		t.Fatal(err)
	}
	if team.MonthlyBudgetUSD != "50.0000" || team.RPMLimit != 60 || team.TPMLimit != 100000 {
		t.Fatalf("team = %+v", team)
	}
	if _, err := st.CreateTeam(ctx, "acme", "1", 1, 1); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate team: %v", err)
	}
	if _, err := st.CreateTeam(ctx, "neg", "-1", 1, 1); err == nil {
		t.Fatal("negative budget should violate CHECK")
	}
	if _, err := st.CreateTeam(ctx, "negrpm", "1", -1, 1); err == nil {
		t.Fatal("negative rpm should violate CHECK")
	}
	if got, err := st.GetTeamByName(ctx, "acme"); err != nil || got.ID != team.ID {
		t.Fatalf("GetTeamByName: %+v %v", got, err)
	}
	if _, err := st.GetTeamByName(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing team: %v", err)
	}
	if teams, err := st.ListTeams(ctx); err != nil || len(teams) != 1 {
		t.Fatalf("ListTeams: %v %v", teams, err)
	}

	if _, err := st.CreateTeam(ctx, "frac", "12.3456", 5, 6); err != nil {
		t.Fatal(err)
	}

	key, prefix := auth.GenerateKey()
	hash := auth.Hash(key)
	k, err := st.CreateAPIKey(ctx, team.ID, "ci-bot", prefix, hash)
	if err != nil {
		t.Fatal(err)
	}
	if k.Prefix != prefix || k.RevokedAt != nil {
		t.Fatalf("key = %+v", k)
	}

	p, err := st.LookupKey(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	want := auth.Principal{TeamID: team.ID, TeamName: "acme", KeyID: k.ID, KeyPrefix: prefix,
		MonthlyBudgetMicroUSD: 50_000_000, RPMLimit: 60, TPMLimit: 100000}
	if p != want {
		t.Fatalf("principal = %+v, want %+v", p, want)
	}

	frac, _ := st.GetTeamByName(ctx, "frac")
	k2key, k2prefix := auth.GenerateKey()
	if _, err := st.CreateAPIKey(ctx, frac.ID, "x", k2prefix, auth.Hash(k2key)); err != nil {
		t.Fatal(err)
	}
	if p2, err := st.LookupKey(ctx, auth.Hash(k2key)); err != nil || p2.MonthlyBudgetMicroUSD != 12_345_600 {
		t.Fatalf("fractional budget: %+v %v", p2, err)
	}

	if _, err := st.LookupKey(ctx, auth.Hash("lgw_unknown")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := st.CreateAPIKey(ctx, team.ID, "dup", "lgw_dup00000", hash); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate hash: %v", err)
	}
	if _, err := st.CreateAPIKey(ctx, "00000000-0000-0000-0000-000000000000", "x", "lgw_xxxxxxxx", auth.Hash("z")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown team FK: %v", err)
	}

	if err := st.RevokeAPIKey(ctx, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LookupKey(ctx, hash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked key must not be found: %v", err)
	}
	if err := st.RevokeAPIKey(ctx, prefix); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	keys, err := st.ListAPIKeys(ctx, team.ID)
	if err != nil || len(keys) != 1 || keys[0].RevokedAt == nil {
		t.Fatalf("ListAPIKeys: %+v %v", keys, err)
	}
}

func TestUnlockOrDropClosesConnectionWhenUnlockFails(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)

	// Lock held: unlock succeeds and the connection goes back to the pool.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrateLockKey); err != nil {
		t.Fatal(err)
	}
	unlockOrDrop(conn)
	conn.Release()
	base := pool.Stat().TotalConns()

	// Lock not held: pg_advisory_unlock returns false, the same "still unsafe to reuse"
	// signal as an error, so the connection must be closed rather than pooled.
	conn, err = pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	unlockOrDrop(conn)
	conn.Release()
	if got := pool.Stat().TotalConns(); got >= base {
		t.Fatalf("total conns after failed unlock = %d, want fewer than %d (connection was pooled)", got, base)
	}
}
