# LLM Gateway — Design & Delivery Plan

A single Go service that every LLM request passes through. It gives each team its own
API keys, rate limits and monthly budget, and fails over between providers
(OpenAI, Anthropic, Ollama) when one is down or slow.

This document is the source of truth. If code and this doc disagree, fix one of them in
the same PR.

---

## 1. Goals and non-goals

**Goals**

- OpenAI-compatible API: any OpenAI SDK works by changing `base_url` and the API key.
- Model aliases (`smart`, `fast`) that map to an ordered list of provider targets.
- Failover that is correct under streaming.
- Per-team API keys, RPM/TPM rate limits and a monthly USD budget.
- Accurate cost accounting from the usage the provider reports, not guesses.
- Prometheus metrics + a Grafana dashboard that answer: who is spending, what is failing,
  how slow is it.
- Everything runs with `docker compose up`.

**Non-goals (deliberately cut — do not add without updating this doc)**

- Admin web UI. Keys and teams are managed with a CLI subcommand.
- Embeddings, images, audio, tools/function-calling translation, the Responses API.
  Only `/v1/chat/completions` (text) and `/v1/models`.
- Response caching, prompt logging/storage (privacy + cost; revisit later).
- Kubernetes manifests, Helm, service mesh.
- Distributed tracing (OpenTelemetry). This is one service with one outbound hop;
  structured logs with a request ID plus Prometheus metrics cover it. Add OTel only when
  there is a second service of ours in the request path.
- Multi-region / HA Redis. A single Redis is fine; see failure modes below.

---

## 2. Architecture

```
client (OpenAI SDK)
   │  Authorization: Bearer lgw_...
   ▼
┌──────────────────────── gateway (Go) ────────────────────────┐
│ middleware: request-id → access log → recover → body limit   │
│ auth: key hash → team (in-memory cache, 30s TTL) ── Postgres │
│ ratelimit: RPM + TPM token buckets (Lua) ─────────── Redis   │
│ budget: reserve estimated cost (Lua) ─────────────── Redis   │
│ router: alias → [target1, target2, ...]                      │
│   for each target (skip if circuit open):                    │
│     call provider adapter; on retryable error → next target  │
│ settle: actual cost → Redis; usage event → async batch → PG  │
│ metrics: /metrics on a separate port                         │
└──────────────────────────────────────────────────────────────┘
   │            │              │
 OpenAI     Anthropic       Ollama (OpenAI-compatible API)
```

### Repo layout

```
cmd/gateway/          main: subcommands serve | migrate | teams | keys | usage
cmd/fakeprovider/     fake OpenAI-compatible upstream for tests, demos, chaos
internal/config/      YAML + env loading and validation
internal/api/         OpenAI wire types + error responses
internal/provider/    Provider interface, shared errors
internal/provider/openai/     OpenAI + Ollama adapter
internal/provider/anthropic/  Anthropic Messages API adapter (translation)
internal/router/      alias resolution, failover loop, circuit breaker
internal/auth/        key generation/hashing, lookup cache, middleware
internal/ratelimit/   Redis token buckets
internal/budget/      pricing, reserve/settle, usage ledger writer
internal/store/       Postgres pool, embedded migrations, queries
internal/metrics/     Prometheus collectors
internal/server/      HTTP handlers, middleware, SSE writer, lifecycle
deploy/               prometheus.yml, grafana provisioning + dashboard JSON
loadtest/             k6 load + chaos scripts (driver: scripts/loadtest.sh)
```

Rule: `cmd/` only wires things together. No business logic in `main.go`.

### Tech choices

| Concern | Choice | Why |
|---|---|---|
| HTTP | stdlib `net/http` (Go 1.22+ pattern routing) | No framework needed for ~6 routes |
| Logging | `log/slog` JSON | stdlib, structured |
| Postgres | `jackc/pgx/v5` + `pgxpool` | De-facto standard driver |
| Migrations | ~60-line embedded runner (`embed.FS` + `schema_migrations` + advisory lock) | Avoids a heavy dependency for 3 SQL files |
| Redis | `redis/go-redis/v9` | Standard client, supports Lua scripts |
| Metrics | `prometheus/client_golang` | Standard |
| Config | `go.yaml.in/yaml/v3` | Maintained YAML fork |
| Tests | stdlib `testing` + `httptest`; `alicebob/miniredis` for Redis/Lua unit tests; real Postgres/Redis for `//go:build integration` tests | No mocking frameworks, no testify |
| Container | multi-stage build → `gcr.io/distroless/static-debian12:nonroot` | Small, no shell, non-root |

Go: `go.mod` declares `go 1.24.0` as the minimum; Docker and CI build with the current
stable Go (1.27). Dependencies are pinned to versions that still support 1.24; bump them
together with the `go` directive later.

---

## 3. API surface

| Method | Path | Port | Notes |
|---|---|---|---|
| POST | `/v1/chat/completions` | 8080 | OpenAI-compatible, `stream: true` supported |
| GET | `/v1/models` | 8080 | Lists configured aliases |
| GET | `/healthz` | 8080 | Liveness: process is up |
| GET | `/readyz` | 8080 | Readiness: Postgres + Redis reachable |
| GET | `/metrics` | 9090 | Prometheus. Separate port so it is never public. |

Errors always use the OpenAI shape so SDKs surface them properly:

```json
{"error": {"message": "...", "type": "rate_limit_error", "code": "rpm_exceeded"}}
```

| Situation | Status | `type` |
|---|---|---|
| Missing/invalid/revoked key | 401 | `authentication_error` |
| Unknown model alias | 404 | `invalid_request_error` |
| Bad JSON / validation | 400 | `invalid_request_error` |
| Body too large | 413 | `invalid_request_error` |
| RPM/TPM exceeded | 429 + `Retry-After` | `rate_limit_error` |
| Monthly budget exhausted (or budget 0) | 402, code `budget_exceeded` | `insufficient_quota` |
| Budget cannot be checked (Redis, or Postgres while seeding) | 503, code `budget_unavailable` | `server_error` |
| Every target failed | 502 (504 if all timed out) | `upstream_error` |
| Every target's circuit breaker is open | 503, code `all_providers_unavailable` | `upstream_error` |

A client that disconnects before an answer exists is recorded as 499 in the access log,
ledger and metrics (nothing is written to the closed connection).

Response headers on proxied requests: `X-Request-ID`, `X-Gateway-Provider`
(the target that answered, e.g. `anthropic/claude-sonnet-4-5`), `X-Gateway-Attempts`,
and `x-ratelimit-{limit,remaining}-{requests,tokens}` after the rate limiter admitted it.

---

## 4. Configuration

Non-secret config is YAML (`config.yaml`, path from `GATEWAY_CONFIG`). Secrets and
connection strings come only from env: `DATABASE_URL`, `REDIS_URL`, and whatever each
provider names in `api_key_env`. Config is validated at startup; the process refuses to
start on any error (unknown provider in a route, missing price for a target, missing env
var for a key).

```yaml
server:
  addr: ":8080"
  metrics_addr: ":9090"
  max_body_bytes: 1048576
  request_timeout: 120s      # whole request incl. failover
  shutdown_timeout: 20s

providers:
  openai:    { type: openai,    base_url: "https://api.openai.com/v1", api_key_env: OPENAI_API_KEY }
  anthropic: { type: anthropic, base_url: "https://api.anthropic.com", api_key_env: ANTHROPIC_API_KEY }
  ollama:    { type: openai,    base_url: "http://ollama:11434/v1" }
  fake:      { type: openai,    base_url: "http://fakeprovider:8081/v1" }

models:              # alias -> ordered targets
  smart:
    - { provider: anthropic, model: claude-sonnet-4-5, first_byte_timeout: 15s }
    - { provider: openai,    model: gpt-4.1,           first_byte_timeout: 15s }
  fast:
    - { provider: openai, model: gpt-4.1-mini }
    - { provider: ollama, model: llama3.2 }

pricing:             # USD per 1M tokens, key = provider/model. EXAMPLE VALUES — verify.
                     # Parsed from the decimal text (max 6 fractional digits) into integer
                     # micro-USD per 1M tokens at load; every target in `models` needs an entry.
  anthropic/claude-sonnet-4-5: { input: 3.00, output: 15.00 }
  openai/gpt-4.1:              { input: 2.00, output: 8.00 }
  openai/gpt-4.1-mini:         { input: 0.40, output: 1.60 }
  ollama/llama3.2:             { input: 0, output: 0 }

breaker:
  failure_threshold: 5       # consecutive failures to open
  cooldown: 30s              # open -> half-open

ledger:
  batch_size: 200
  flush_interval: 1s
  buffer: 10000
```

---

## 5. Data model (Postgres)

```sql
CREATE TABLE teams (
  id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name               text NOT NULL UNIQUE,
  monthly_budget_usd numeric(12,4) NOT NULL,      -- 0 = blocked
  rpm_limit          integer NOT NULL,      -- 0 = blocked
  tpm_limit          integer NOT NULL,      -- 0 = blocked
  created_at         timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  team_id     uuid NOT NULL REFERENCES teams(id),
  name        text NOT NULL,
  prefix      text NOT NULL,                  -- first 12 chars incl. "lgw_", for humans/logs
  key_hash    bytea NOT NULL UNIQUE,          -- sha256(full key)
  created_at  timestamptz NOT NULL DEFAULT now(),
  revoked_at  timestamptz
);

CREATE TABLE usage_events (
  id                bigserial PRIMARY KEY,
  request_id        text NOT NULL,
  team_id           uuid NOT NULL REFERENCES teams(id),
  api_key_id        uuid NOT NULL REFERENCES api_keys(id),
  model_alias       text NOT NULL,
  provider          text NOT NULL,
  provider_model    text NOT NULL,
  prompt_tokens     integer NOT NULL,
  completion_tokens integer NOT NULL,
  cost_usd          numeric(14,8) NOT NULL,
  status_code       integer NOT NULL,
  attempts          integer NOT NULL,
  latency_ms        integer NOT NULL,
  created_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX usage_events_team_month ON usage_events (team_id, created_at);
```

API keys: `lgw_` + 32 random bytes base62/base64url. Shown once at creation, only the
SHA-256 is stored (a slow hash is unnecessary for 256-bit random secrets). Lookup is by
the indexed hash. No constant-time compare is needed: the key is 256 bits of randomness
and the timing of an index lookup on its hash leaks nothing useful.

Redis keys (all with TTL so nothing leaks forever):

| Key | Type | Purpose |
|---|---|---|
| `rl:{team}:rpm` / `rl:{team}:tpm` | hash {tokens, ts_ms} | token buckets; ~125s TTL refreshed on use. The TPM bucket floors at `-limit` after a post-response debit |
| `spend:{team}:{YYYY-MM}` | int (micro-USD) | month-to-date spend incl. open reservations |

---

## 6. Core algorithms

### 6.1 Failover (router)

```
for attempt, target in alias.targets:
    if breaker[target.provider].open(): record skip; continue
    ctx := request ctx with first_byte_timeout for this target
    resp/stream, err := adapter.call(ctx, translated request)
    if err == nil: breaker.success(); return
    breaker.failure() if err counts against provider
    if !retryable(err): return err to client unchanged
    metrics.failover(target, reason); continue
return 502 (or 504 if every attempt timed out)
```

Retryable: connection errors, timeouts, 408, 409, 429, 500, 502, 503, 504, 529
(Anthropic "overloaded"), and 401/403 from the provider (that is our misconfigured key,
not the client's fault — fail over and log loudly).
Not retryable: 400, 404, 413, 422 — the request itself is bad; another provider will
reject it too.

**Streaming rule:** the gateway reads from upstream until the first content-bearing chunk
(non-empty delta content, a finish reason, or usage) *before* writing any header to the
client. Role-only preamble chunks (Anthropic `message_start`, OpenAI's opening
`{"role":"assistant"}` delta) are buffered and replayed in order. Errors or EOF before
that point fail over, the first-byte timeout and TTFT are measured to it. Once that chunk
is sent we are committed: a mid-stream upstream failure is reported as a final SSE
`data: {"error": ...}` event and the stream is closed. Never silently splice two
providers' outputs together.

**Circuit breaker:** per provider, hand-written (~60 lines, mutex). Closed → open after
`failure_threshold` consecutive failures; open → half-open after `cooldown`; half-open
lets exactly one probe through; success closes, failure re-opens.

### 6.2 Rate limits (per team)

Two token buckets in one Lua script call (atomic): RPM (cost 1) and TPM (cost =
estimated prompt tokens, `ceil(message text bytes / 4) + 4 per message`). Bucket refill is
continuous (`rate = limit/60s`). On rejection return 429 with `Retry-After` = seconds until
enough tokens; the `code` says why: `rpm_exceeded`, `tpm_exceeded`,
`request_too_large_for_tpm` (the prompt alone exceeds the whole TPM limit; no
`Retry-After`, retrying cannot help) or `rate_limit_blocked` (a limit of 0). After the response, debit completion tokens from TPM without checking (bucket
may go negative, which throttles the next requests — this is intended).

### 6.3 Budget (per team, calendar month UTC)

All money is integer micro-USD. `cost = ceil(prompt * in / 1e6) + ceil(completion * out / 1e6)`
with prices in micro-USD per 1M tokens.

1. **Reserve** (Lua, atomic): `estimate = cost(prompt_est, max_completion_tokens | max_tokens | 4096)`,
   priced at the **most expensive target of the alias** (failover decides the answering
   target later, so reserving the maximum cannot let a team overshoot). If
   `spend + estimate > budget` → 402 `budget_exceeded` (the message shows the team's own
   remaining budget). Else `INCRBY spend estimate`. A budget of 0 is blocked without
   calling Redis. The reserve runs after the rate limiter, so a request refused here has
   already used its RPM/TPM slot.
2. **Settle** after the response (in `afterRequest`, together with the TPM debit and the
   usage event): `INCRBY spend (actual - estimate)` using the usage the provider reported
   and the **answering** target's price, applied to the month the reservation was made in.
   If no provider answered, release the full reservation.
3. **Cold start / Redis flush:** if the `spend` key is missing, the reserve script says so
   and Go seeds it with `SET NX` (35-day TTL) from `SUM(cost_usd)` in Postgres for the
   UTC month, then retries once. Events still buffered in the ledger are not in that sum,
   so a flush undercounts by at most about one flush interval of spend. Settlement never
   recreates a missing key. Redis or Postgres failing during this → 503 `budget_unavailable`.
4. **Ledger:** usage events go to a buffered channel; a goroutine batch-inserts
   (`CopyFrom`) every `flush_interval` or `batch_size`. If the buffer is full, drop the
   event, increment `gateway_ledger_dropped_total` and log (at most once per 10s) — never
   block a request on Postgres. A failed batch is retried once after a short backoff, then
   dropped and counted. An event is recorded for every request that reached the router,
   including failures (no provider, 0 tokens, 0 cost). On shutdown the ledger is flushed
   after the HTTP server has drained.

Streaming usage: OpenAI/Ollama are sent `stream_options: {include_usage: true}`;
Anthropic reports usage in `message_start` / `message_delta`. If a stream ends without
usage, fall back to the estimate (prompt estimate plus streamed text bytes / 4) and increment
`gateway_usage_estimated_total`.

### 6.4 Failure modes (decided, not accidental)

| Dependency down | Behaviour |
|---|---|
| Redis | **Fail closed**: 503 for proxied requests (`rate_limiter_unavailable` / `budget_unavailable`). A gateway that silently drops limits and budgets is worse than a short outage. `/readyz` goes red. |
| Postgres | Auth cache keeps serving known keys until TTL; unknown keys get 503. Ledger buffers, then drops with a metric. |
| One provider | Breaker opens, traffic goes to the next target. |
| All providers | 502/504 with the OpenAI error shape. |

---

## 7. Observability

Metrics (labels kept low-cardinality: never key IDs or request IDs):

- `gateway_requests_total{team,alias,provider,code}`
- `gateway_request_duration_seconds{alias,provider}` (histogram)
- `gateway_time_to_first_token_seconds{alias,provider}` (histogram, streaming)
- `gateway_tokens_total{team,provider,kind="prompt|completion"}`
- `gateway_cost_usd_total{team,provider}`
- `gateway_failovers_total{alias,from_provider,reason}`
- `gateway_breaker_state{provider}` (0 closed, 1 half-open, 2 open)
- `gateway_ratelimited_total{team,kind="rpm|tpm"}`, `gateway_budget_rejected_total{team}`
- `gateway_ledger_dropped_total`, `gateway_usage_estimated_total`

Every log line for a request carries `request_id`, `team`, `alias`. Prompts and
completions are never logged.

Grafana dashboard (provisioned from JSON in `deploy/`): request rate by code, p50/p95/p99
latency and TTFT by provider, failovers, breaker state, spend rate and month-to-date
cost by team, rate-limit and budget rejections, ledger drops. The budget itself is not a
metric (it lives in Postgres and Redis), so the dashboard shows spend, not spend against budget.

---

## 8. Delivery: stacked PRs

Each phase is one PR whose base is the previous phase's branch. Review bottom-up; merge
bottom-up. Every PR must leave `make lint test` green and CI passing.

| # | Branch | Scope | Done when | Status |
|---|---|---|---|---|
| 0 | `phase/00-skeleton` | go.mod, `gateway serve` with `/healthz`, slog, config skeleton, graceful shutdown, Dockerfile, compose, Makefile, golangci-lint, GitHub Actions (lint, test, docker build) | `docker compose up` serves `/healthz`; CI green | Done |
| 1 | `phase/01-proxy` | `internal/api` types, provider interface, OpenAI adapter (non-stream + stream), SSE writer, `/v1/chat/completions` routed to the first target of an alias, `/v1/models`, `cmd/fakeprovider` with failure modes | Streaming and non-streaming work end-to-end against fakeprovider in compose; CI smoke test | Done |
| 2 | `phase/02-anthropic` | Anthropic adapter: request/response + streaming event translation, usage extraction; Ollama via OpenAI adapter | Table-driven translation tests incl. streaming fixtures | Done |
| 3 | `phase/03-failover` | Router failover loop, retryable classification, per-target first-byte timeout, circuit breaker, response headers | Tests: 5xx → next target, 400 → no failover, stream fails before first byte → failover, mid-stream → SSE error, breaker transitions | Done |
| 4 | `phase/04-auth` | Postgres pool, migration runner, `gateway migrate`, `gateway teams create`, `gateway keys create/revoke`, auth middleware + cache, `/readyz` | Integration tests against real Postgres | Done |
| 5 | `phase/05-ratelimit` | Redis client, Lua token buckets, 429 + `Retry-After`, TPM post-debit | miniredis unit tests + one integration test with real Redis | Done |
| 6 | `phase/06-budget` | Pricing, reserve/settle Lua, cold-start seed, async ledger writer | Tests for reserve/settle/release, seeding, ledger flush on shutdown | Done |
| 7 | `phase/07-observability` | Metrics, Prometheus + Grafana in compose with provisioned dashboard | Dashboard loads in compose with data from fakeprovider traffic | Done |
| 8 | `phase/08-hardening` | k6 load test + chaos script (fail a provider mid-load), hardening audit (§9), README with architecture, quickstart and measured results | `make loadtest` / `make chaos` run locally and in the `loadtest` workflow; README is complete | Done |

### Definition of done for every PR

- `gofmt`, `golangci-lint run`, `go test -race ./...` pass.
- New behaviour has tests. Bug-prone logic (translation, failover, Lua) has table tests.
- No new dependency without a one-line justification in the PR description.
- PR description: what, why, how to verify locally, and anything deliberately left out.

---

## 9. Operational limits (hardening audit)

| Area | Decision |
|---|---|
| Public listener | `ReadHeaderTimeout` 5s, `ReadTimeout` 30s, `IdleTimeout` 120s, `MaxHeaderBytes` 32 KiB. No `WriteTimeout`: it would cut off SSE streams; `request_timeout` bounds the request instead |
| Metrics listener | Same idea with `WriteTimeout` 30s (responses are small), `MaxHeaderBytes` 16 KiB |
| Request bodies | One `bodyLimit` middleware wraps the whole mux, so every route is capped at `server.max_body_bytes` (413 `request_too_large`) |
| Upstream bodies | Non-stream provider responses are capped at 10 MiB (`provider.MaxResponseBytes`); exceeding it is a provider failure and fails over. SSE lines are capped at 4 MiB |
| Shutdown | SIGTERM: stop accepting and drain in-flight requests (bounded by `shutdown_timeout`, then connections are closed) → flush the usage ledger → close Redis and Postgres → stop the metrics listener |
| Containers | Non-root, read-only root filesystem, `no-new-privileges`, all capabilities dropped, CPU/memory limits (compose, local) |
| CI | `govulncheck` in the lint job via `go run ...@latest` (not a go.mod dependency) |
