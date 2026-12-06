package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
)

var (
	// ErrNotFound is returned when a row does not exist (or, for keys, is revoked).
	ErrNotFound = errors.New("store: not found")
	// ErrExists is returned when a unique constraint is violated.
	ErrExists = errors.New("store: already exists")
)

// Store runs the gateway's queries. It is a thin wrapper over a pool: no ORM.
type Store struct{ pool *pgxpool.Pool }

// New returns a Store backed by pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Ping checks that Postgres answers.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Team is a row of teams. IDs are text and the budget is the exact decimal string so no
// float or pgtype leaks out of this package.
type Team struct {
	ID               string
	Name             string
	MonthlyBudgetUSD string
	RPMLimit         int
	TPMLimit         int
	CreatedAt        time.Time
}

// APIKey is a row of api_keys, without the hash.
type APIKey struct {
	ID        string
	TeamID    string
	Name      string
	Prefix    string
	CreatedAt time.Time
	RevokedAt *time.Time
}

const teamCols = "id::text, name, monthly_budget_usd::text, rpm_limit, tpm_limit, created_at"

func scanTeam(row pgx.Row) (Team, error) {
	var t Team
	err := row.Scan(&t.ID, &t.Name, &t.MonthlyBudgetUSD, &t.RPMLimit, &t.TPMLimit, &t.CreatedAt)
	return t, err
}

// CreateTeam inserts a team. budgetUSD is a decimal string such as "50" or "12.5"; the
// caller validates its format.
func (s *Store) CreateTeam(ctx context.Context, name, budgetUSD string, rpm, tpm int) (Team, error) {
	t, err := scanTeam(s.pool.QueryRow(ctx,
		"INSERT INTO teams (name, monthly_budget_usd, rpm_limit, tpm_limit) VALUES ($1, $2::numeric, $3, $4) RETURNING "+teamCols,
		name, budgetUSD, rpm, tpm))
	if err != nil {
		return Team{}, mapErr("creating team", err)
	}
	return t, nil
}

// ListTeams returns all teams ordered by name.
func (s *Store) ListTeams(ctx context.Context) ([]Team, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+teamCols+" FROM teams ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("listing teams: %w", err)
	}
	defer rows.Close()
	var out []Team
	for rows.Next() {
		t, err := scanTeam(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning team: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetTeamByName returns ErrNotFound if no team has that name.
func (s *Store) GetTeamByName(ctx context.Context, name string) (Team, error) {
	t, err := scanTeam(s.pool.QueryRow(ctx, "SELECT "+teamCols+" FROM teams WHERE name = $1", name))
	if err != nil {
		return Team{}, mapErr("getting team", err)
	}
	return t, nil
}

// CreateAPIKey stores a key's hash (never the key itself).
func (s *Store) CreateAPIKey(ctx context.Context, teamID, name, prefix string, hash [32]byte) (APIKey, error) {
	var k APIKey
	err := s.pool.QueryRow(ctx,
		`INSERT INTO api_keys (team_id, name, prefix, key_hash) VALUES ($1::uuid, $2, $3, $4)
		 RETURNING id::text, team_id::text, name, prefix, created_at, revoked_at`,
		teamID, name, prefix, hash[:]).
		Scan(&k.ID, &k.TeamID, &k.Name, &k.Prefix, &k.CreatedAt, &k.RevokedAt)
	if err != nil {
		return APIKey{}, mapErr("creating api key", err)
	}
	return k, nil
}

// RevokeAPIKey revokes every active key with this prefix (8 random chars; a collision
// is astronomically unlikely) and returns ErrNotFound if none was active.
func (s *Store) RevokeAPIKey(ctx context.Context, prefix string) error {
	tag, err := s.pool.Exec(ctx,
		"UPDATE api_keys SET revoked_at = now() WHERE prefix = $1 AND revoked_at IS NULL", prefix)
	if err != nil {
		return fmt.Errorf("revoking api key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAPIKeys returns a team's keys, newest first, including revoked ones.
func (s *Store) ListAPIKeys(ctx context.Context, teamID string) ([]APIKey, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, team_id::text, name, prefix, created_at, revoked_at
		 FROM api_keys WHERE team_id = $1::uuid ORDER BY created_at DESC, id`, teamID)
	if err != nil {
		return nil, fmt.Errorf("listing api keys: %w", err)
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.TeamID, &k.Name, &k.Prefix, &k.CreatedAt, &k.RevokedAt); err != nil {
			return nil, fmt.Errorf("scanning api key: %w", err)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// LookupKey resolves a key hash to its principal. Revoked keys yield ErrNotFound.
// Lookup is by the indexed SHA-256 of a 256-bit random key, so no constant-time compare
// is needed: the timing of an index probe on a hash reveals nothing useful. The budget
// is converted to micro-USD in SQL so Go never handles a decimal or a float.
func (s *Store) LookupKey(ctx context.Context, hash [32]byte) (auth.Principal, error) {
	var p auth.Principal
	err := s.pool.QueryRow(ctx,
		`SELECT k.id::text, k.prefix, t.id::text, t.name,
		        (t.monthly_budget_usd * 1000000)::bigint, t.rpm_limit, t.tpm_limit
		 FROM api_keys k JOIN teams t ON t.id = k.team_id
		 WHERE k.key_hash = $1 AND k.revoked_at IS NULL`, hash[:]).
		Scan(&p.KeyID, &p.KeyPrefix, &p.TeamID, &p.TeamName, &p.MonthlyBudgetMicroUSD, &p.RPMLimit, &p.TPMLimit)
	if err != nil {
		return auth.Principal{}, mapErr("looking up key", err)
	}
	return p, nil
}

func mapErr(what string, err error) error {
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		return fmt.Errorf("%s: %w", what, ErrExists)
	case errors.As(err, &pgErr) && pgErr.Code == "23503":
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return fmt.Errorf("%s: %w", what, err)
}
