package store

import (
	"context"
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrateLockKey is an arbitrary constant ("lgwm" in ASCII) shared by every gateway
// process so concurrent migrators serialize.
const migrateLockKey int64 = 0x6c67776d

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, fmt.Errorf("reading embedded migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		base := strings.TrimSuffix(e.Name(), ".sql")
		num, name, ok := strings.Cut(base, "_")
		v, convErr := strconv.Atoi(num)
		if !ok || convErr != nil {
			return nil, fmt.Errorf("migration %q: want NNNN_name.sql", e.Name())
		}
		b, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", e.Name(), err)
		}
		out = append(out, migration{version: v, name: name, sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// Migrate applies every pending migration in order, each in its own transaction, and
// returns the versions it applied. It is idempotent and safe to run concurrently: an
// advisory lock held on one dedicated connection serializes migrators. It refuses to
// run when the database is ahead of this binary.
func Migrate(ctx context.Context, pool *pgxpool.Pool) ([]int, error) {
	migs, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Release() // no-op once unlockOrDrop has hijacked the connection

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrateLockKey); err != nil {
		return nil, fmt.Errorf("taking migration lock: %w", err)
	}
	defer unlockOrDrop(conn)

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    int PRIMARY KEY,
		name       text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, fmt.Errorf("creating schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := conn.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("reading schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning schema_migrations: %w", err)
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading schema_migrations: %w", err)
	}

	known := make(map[int]bool, len(migs))
	for _, m := range migs {
		known[m.version] = true
	}
	for v := range applied {
		if !known[v] {
			return nil, fmt.Errorf("database has migration %d that this binary does not know; refusing to run an older binary against a newer schema", v)
		}
	}

	var done []int
	for _, m := range migs {
		if applied[m.version] {
			continue
		}
		if err := applyOne(ctx, conn, m); err != nil {
			return done, fmt.Errorf("migration %04d_%s: %w", m.version, m.name, err)
		}
		done = append(done, m.version)
	}
	return done, nil
}

// unlockOrDrop releases the session-level advisory lock. If that fails, Release would
// hand a connection that still holds the lock back to the pool, and the next migrator
// (or any later Acquire on it) would block or inherit the lock. Hijack takes the
// connection out of the pool without closing it, so we can close it ourselves: the
// server drops a session's advisory locks when the session ends. Release afterwards is a
// no-op. Background ctx because the lock must go even if the caller's ctx was canceled.
func unlockOrDrop(conn *pgxpool.Conn) {
	var unlocked bool
	err := conn.QueryRow(context.Background(), "SELECT pg_advisory_unlock($1)", migrateLockKey).Scan(&unlocked)
	if err == nil && unlocked {
		return
	}
	_ = conn.Hijack().Close(context.Background())
}

func applyOne(ctx context.Context, conn *pgxpool.Conn, m migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit
	if _, err := tx.Exec(ctx, m.sql); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", m.version, m.name); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
