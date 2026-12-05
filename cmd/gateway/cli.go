package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/auth"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/budget"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/store"
)

// budgetRE accepts what numeric(12,4) can hold. It also rejects "NaN", which Postgres
// would otherwise accept and which passes a >= 0 CHECK.
var budgetRE = regexp.MustCompile(`^\d{1,8}(\.\d{1,4})?$`)

func openPool(ctx context.Context) (*pgxpool.Pool, error) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return nil, errors.New("DATABASE_URL is not set (e.g. postgres://user:pass@host:5432/gateway?sslmode=disable)")
	}
	pool, err := store.Open(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connecting to postgres: %w", err)
	}
	return pool, nil
}

// withStore opens the pool for a CLI command and closes it afterwards.
func withStore(fn func(ctx context.Context, st *store.Store) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	return fn(ctx, store.New(pool))
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func runMigrate(args []string) error {
	if err := newFlags("migrate").Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	done, err := store.Migrate(ctx, pool)
	for _, v := range done {
		fmt.Printf("applied migration %04d\n", v)
	}
	if err != nil {
		return err
	}
	if len(done) == 0 {
		fmt.Println("database is up to date")
	}
	return nil
}

func runTeams(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: gateway teams create|list")
	}
	switch args[0] {
	case "create":
		fs := newFlags("teams create")
		name := fs.String("name", "", "team name (required)")
		budget := fs.String("budget-usd", "", "monthly budget in USD, e.g. 50 or 12.50 (required; 0 blocks the team)")
		rpm := fs.Int("rpm", 60, "requests per minute limit (0 blocks the team)")
		tpm := fs.Int("tpm", 100000, "tokens per minute limit (0 blocks the team)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *name == "" {
			return errors.New("--name is required")
		}
		if !budgetRE.MatchString(*budget) {
			return errors.New("--budget-usd is required and must be a non-negative decimal with at most 4 fractional digits")
		}
		if *rpm < 0 || *tpm < 0 {
			return errors.New("--rpm and --tpm must be >= 0")
		}
		return withStore(func(ctx context.Context, st *store.Store) error {
			t, err := st.CreateTeam(ctx, *name, *budget, *rpm, *tpm)
			if errors.Is(err, store.ErrExists) {
				return fmt.Errorf("team %q already exists", *name)
			}
			if err != nil {
				return err
			}
			fmt.Printf("created team %s (id %s)\n", t.Name, t.ID)
			return nil
		})
	case "list":
		if err := newFlags("teams list").Parse(args[1:]); err != nil {
			return err
		}
		return withStore(func(ctx context.Context, st *store.Store) error {
			teams, err := st.ListTeams(ctx)
			if err != nil {
				return err
			}
			tw := newTable(os.Stdout)
			_, _ = fmt.Fprintln(tw, "NAME\tBUDGET_USD\tRPM\tTPM\tCREATED")
			for _, t := range teams {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\n", t.Name, t.MonthlyBudgetUSD, t.RPMLimit, t.TPMLimit, t.CreatedAt.UTC().Format(time.RFC3339))
			}
			return tw.Flush()
		})
	}
	return fmt.Errorf("unknown teams command %q (want create or list)", args[0])
}

func runKeys(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: gateway keys create|list|revoke")
	}
	switch args[0] {
	case "create":
		fs := newFlags("keys create")
		team := fs.String("team", "", "team name (required)")
		name := fs.String("name", "", "label for the key, e.g. ci-bot (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *team == "" || *name == "" {
			return errors.New("--team and --name are required")
		}
		return withStore(func(ctx context.Context, st *store.Store) error {
			t, err := st.GetTeamByName(ctx, *team)
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("team %q not found", *team)
			}
			if err != nil {
				return err
			}
			key, prefix := auth.GenerateKey()
			if _, err := st.CreateAPIKey(ctx, t.ID, *name, prefix, auth.Hash(key)); err != nil {
				return err
			}
			fmt.Printf("key: %s\n", key)
			fmt.Fprintln(os.Stderr, "Store this key now. Only its hash is kept, so it cannot be shown again.")
			return nil
		})
	case "list":
		fs := newFlags("keys list")
		team := fs.String("team", "", "team name (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *team == "" {
			return errors.New("--team is required")
		}
		return withStore(func(ctx context.Context, st *store.Store) error {
			t, err := st.GetTeamByName(ctx, *team)
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("team %q not found", *team)
			}
			if err != nil {
				return err
			}
			keys, err := st.ListAPIKeys(ctx, t.ID)
			if err != nil {
				return err
			}
			tw := newTable(os.Stdout)
			_, _ = fmt.Fprintln(tw, "PREFIX\tNAME\tCREATED\tREVOKED")
			for _, k := range keys {
				revoked := "-"
				if k.RevokedAt != nil {
					revoked = k.RevokedAt.UTC().Format(time.RFC3339)
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k.Prefix, k.Name, k.CreatedAt.UTC().Format(time.RFC3339), revoked)
			}
			return tw.Flush()
		})
	case "revoke":
		fs := newFlags("keys revoke")
		prefix := fs.String("prefix", "", "key prefix as shown by keys list, e.g. lgw_abcd1234 (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if len(*prefix) != auth.PrefixLen {
			return fmt.Errorf("--prefix must be the full %d-character prefix", auth.PrefixLen)
		}
		return withStore(func(ctx context.Context, st *store.Store) error {
			err := st.RevokeAPIKey(ctx, *prefix)
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("no active key with prefix %q", *prefix)
			}
			if err != nil {
				return err
			}
			fmt.Printf("revoked %s (gateways stop accepting it within 30s)\n", *prefix)
			return nil
		})
	}
	return fmt.Errorf("unknown keys command %q (want create, list or revoke)", args[0])
}

func runUsage(args []string) error {
	fs := newFlags("usage")
	team := fs.String("team", "", "team name (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *team == "" {
		return errors.New("--team is required")
	}
	return withStore(func(ctx context.Context, st *store.Store) error {
		t, err := st.GetTeamByName(ctx, *team)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("team %q not found", *team)
		}
		if err != nil {
			return err
		}
		from := time.Now().UTC()
		from = time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC)
		u, err := st.Usage(ctx, t.ID, from, from.AddDate(0, 1, 0))
		if err != nil {
			return err
		}
		// Events still in a running gateway's buffer (about a second) are not counted yet.
		fmt.Printf("team:              %s\n", t.Name)
		fmt.Printf("month:             %s (UTC)\n", from.Format("2006-01"))
		fmt.Printf("budget_usd:        %s\n", t.MonthlyBudgetUSD)
		fmt.Printf("spend_usd:         %s\n", budget.FormatUSD(u.CostMicro))
		fmt.Printf("requests:          %d\n", u.Requests)
		fmt.Printf("prompt_tokens:     %d\n", u.PromptTokens)
		fmt.Printf("completion_tokens: %d\n", u.CompletionTokens)
		return nil
	})
}

func newTable(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
}
