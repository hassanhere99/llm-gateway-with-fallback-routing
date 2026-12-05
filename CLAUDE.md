# Contributor rules (humans and AI agents)

Read `docs/PLAN.md` first. It is the source of truth for scope and design.

## Scope discipline

- Implement only the phase you were asked for. Do not start the next phase.
- No new dependency unless PLAN.md lists it or you justify it in the PR description.
- No speculative abstractions: no interfaces with one implementation unless a test needs
  the seam, no generic "manager"/"factory"/"service" layers, no plugin systems.
- Prefer deleting code to adding config flags.

## Go conventions

- Go 1.24 minimum (`go.mod`). stdlib first: `net/http`, `log/slog`, `context`, `errors`.
- Packages under `internal/`. `cmd/*/main.go` only wires dependencies.
- Pass `context.Context` as the first argument to anything doing I/O. Respect cancellation.
- Wrap errors with `fmt.Errorf("doing x: %w", err)`. Compare with `errors.Is/As`.
- No package-level mutable state except Prometheus collectors and compiled Lua scripts.
- Close every `resp.Body`. Every goroutine has a clear owner and exit path.
- Comments explain *why*, not what. No banner comments, no restating the code.
- Never log prompts, completions or API keys (log the 8-char key prefix only).

## Tests

- stdlib `testing` only (no testify, no gomock). Table-driven where there are cases.
- `httptest.Server` for fake upstreams, `miniredis` for Redis unit tests.
- Tests needing real Postgres/Redis use `//go:build integration` and read
  `DATABASE_URL` / `REDIS_URL`; they skip if unset.
- `go test -race ./...` must pass.

## Commands

```
make lint          # golangci-lint run
make test          # go test -race ./...
make test-integration
make up / make down
```

## Git

- One phase = one branch = one PR, based on the previous phase's branch.
- Conventional commit prefixes: `feat:`, `fix:`, `test:`, `chore:`, `docs:`.
- PR description: What / Why / How to verify / Deliberately left out.
