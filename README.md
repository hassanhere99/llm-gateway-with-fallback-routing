# llm-gateway-with-fallback-routing

An OpenAI-compatible LLM gateway in Go. Teams get their own API keys, rate limits (RPM and
TPM) and a monthly USD budget; requests are routed through ordered provider targets (OpenAI,
Anthropic, any OpenAI-compatible server such as Ollama) and fail over when a provider is
down or slow, including for streaming responses. Everything runs with `docker compose up`,
and a Prometheus/Grafana stack shows who is spending, what is failing and how slow it is.

It is a single stateless Go service backed by Postgres (keys, usage ledger) and Redis (rate
limits, budget counters). The design, including what was deliberately left out, is in
[docs/PLAN.md](docs/PLAN.md).

## Architecture

```mermaid
flowchart LR
    C[Client / OpenAI SDK] -->|Bearer lgw_...| MW
    subgraph GW[gateway :8080]
      MW[request id, access log,<br/>recover, body limit] --> AU[auth<br/>key hash, 30s cache]
      AU --> RL[rate limit<br/>RPM + TPM]
      RL --> BU[budget<br/>reserve]
      BU --> RT[router<br/>alias to ordered targets,<br/>circuit breakers]
      RT --> ST[settle + usage event]
    end
    AU -.-> PG[(Postgres)]
    ST -.->|async batches| PG
    RL -.-> RD[(Redis)]
    BU -.-> RD
    ST -.-> RD
    RT -->|1st choice| P1[Provider A]
    RT -->|on retryable failure| P2[Provider B]
    GW -->|:9090 /metrics| PR[Prometheus] --> GR[Grafana]
```

| Component | Package | Job |
|---|---|---|
| HTTP, middleware, SSE writer, accounting | [`internal/server`](internal/server) | Handlers, request id, access log, body limit, per-request settle/usage |
| Wire types and errors | [`internal/api`](internal/api) | OpenAI request/response types, allow-list request decoding, error shape |
| Router and breaker | [`internal/router`](internal/router) | Alias resolution, failover loop, retry classification, per-provider circuit breaker |
| Provider adapters | [`internal/provider`](internal/provider) | OpenAI/Ollama adapter, Anthropic Messages translation, SSE reader |
| Auth | [`internal/auth`](internal/auth) | Key generation and hashing, lookup cache, middleware |
| Rate limits | [`internal/ratelimit`](internal/ratelimit) | Redis token buckets in Lua |
| Budget and ledger | [`internal/budget`](internal/budget) | Integer micro-USD pricing, reserve/settle in Lua, async usage writer |
| Store | [`internal/store`](internal/store) | Postgres pool, embedded migrations, queries |
| Metrics | [`internal/metrics`](internal/metrics) | Prometheus collectors on their own registry and port |
| Config | [`internal/config`](internal/config) | YAML loading and strict validation |
| Fake upstream | [`cmd/fakeprovider`](cmd/fakeprovider) | Deterministic OpenAI-compatible server with failure modes, used by tests, CI and the load test |

## Quickstart

Needs Docker with Compose. The default stack serves the alias `default` from two fake
providers, so no API keys are needed to try it.

```
make up                                                   # build and start everything
docker compose exec -T gateway /gateway teams create --name demo --budget-usd 50 --rpm 60 --tpm 100000
docker compose exec -T gateway /gateway keys create --team demo --name dev   # prints the key once
export KEY=lgw_...                                        # the printed key
curl localhost:8080/v1/chat/completions -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"default","messages":[{"role":"user","content":"hi"}]}'
```

With the OpenAI Python SDK, only `base_url` and the key change:

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="lgw_...")
r = client.chat.completions.create(
    model="default", messages=[{"role": "user", "content": "hi"}],)
print(r.choices[0].message.content)
```

`X-Gateway-Provider` and `X-Gateway-Attempts` on the response say which target answered and
after how many attempts. For real providers, copy [config.example.yaml](config.example.yaml),
set `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` and mount it as `GATEWAY_CONFIG`.

## Configuration

Non-secret settings live in YAML (path in `GATEWAY_CONFIG`); secrets come only from the
environment (`DATABASE_URL`, `REDIS_URL`, and the variable each provider names in
`api_key_env`). The file is validated at startup and the process refuses to start on any
error: unknown field, unknown provider in a route, a target without a price, an empty key
variable. [config.example.yaml](config.example.yaml) documents every setting;
[deploy/config.compose.yaml](deploy/config.compose.yaml) is the compose variant.

Ollama needs no adapter of its own: declare `{ type: openai, base_url: "http://ollama:11434/v1" }`
and an alias that points at it. `docker compose --profile ollama up -d ollama` starts one.

## Operations

```
gateway migrate                                   # apply pending migrations (serve never migrates)
gateway teams create --name T --budget-usd 50 --rpm 60 --tpm 100000   # 0 blocks a team
gateway teams list
gateway keys create --team T --name ci-bot        # shown once; only the SHA-256 is stored
gateway keys list --team T
gateway keys revoke --prefix lgw_abcd1234         # takes effect on every gateway within 30s
gateway usage --team T                            # month-to-date spend, requests, tokens
```

In compose, prefix each with `docker compose exec -T gateway /gateway`.

| What | Where |
|---|---|
| Liveness / readiness | `GET :8080/healthz`, `GET :8080/readyz` (readiness checks Postgres and Redis) |
| Raw metrics | http://127.0.0.1:9090/metrics (separate listener, loopback only in compose) |
| Prometheus | http://localhost:9091 |
| Grafana dashboard | http://localhost:3000/d/llm-gateway (local only: anonymous Viewer, admin password `admin`) |

Shutdown is drain (up to `server.shutdown_timeout`, 20s) then ledger flush (another
`shutdown_timeout`), so the worst case is about 42s. `compose.yaml` sets `stop_grace_period: 50s` on
the gateway for that reason; Docker's default 10s would SIGKILL it mid-drain and lose in-flight
requests and the ledger tail. If you raise `shutdown_timeout`, keep the grace period above twice its value.

Metrics label by team **name** only, never key ids or request ids. `gateway_requests_total{code}`
is the outcome recorded in the ledger, so a stream that died after its `200` status line is
counted as `502`. Prompts, completions and API keys are never logged; logs carry only the key prefix
(`lgw_` plus 8 characters). `scripts/metrics_check.sh` asserts metrics, the Prometheus target and the dashboard
in CI.

## How failover works

For each target of the requested alias, in order: skip it if its provider's circuit is open,
otherwise call it with that target's `first_byte_timeout`.

| Upstream outcome | Next step |
|---|---|
| Connection error, timeout | Fail over, counts against the provider's breaker |
| 500, 502, 503, 504, 529 | Fail over, counts against the breaker |
| 429 | Fail over, counts against the breaker |
| 401, 403 from the provider | Fail over and log loudly: it is our key for that provider that is wrong, not the client's |
| 408, 409 | Fail over, does not count against the breaker |
| 400, 404, 413, 422 | Return to the client; another provider would reject the same request |
| Client cancelled | Stop, no breaker verdict |
| Every target failed | 502 (504 if all timed out); 503 `all_providers_unavailable` if every circuit was open |

**Streaming rule.** The gateway reads from upstream until the first content-bearing chunk
(content, finish reason or usage; role-only preambles are buffered) before it writes any
header to the client. A failure before that point fails over like any other. After it
the response is committed: a mid-stream upstream failure ends the stream with a final
`data: {"error": ...}` event and the ledger records `502`. Two providers' output is never spliced.

**Circuit breaker.** Per provider: closed, open after `failure_threshold` consecutive failures,
half-open after `cooldown` with exactly one probe request. For a streamed probe the slot is
held until the stream finishes, so a provider that answers and then cuts every stream does
not close its breaker.

## Rate limits and budgets

Full details in [docs/PLAN.md §6.2-6.3](docs/PLAN.md).

**Rate limits (per team, Redis).**
- Two token buckets, RPM and TPM, checked and debited in one Lua script, so a request is admitted or rejected atomically.
- Buckets refill continuously at `limit / 60s`; there is no window boundary to game.
- RPM costs 1 per request. TPM costs an estimate of the prompt tokens (`ceil(bytes / 4) + 4` per message).
- Completion tokens are debited after the response without a check; the TPM bucket may go negative (floored at `-limit`), which throttles the next requests. That is intended.
- Rejections are 429 with `Retry-After` and a code: `rpm_exceeded`, `tpm_exceeded`, `request_too_large_for_tpm` (retrying cannot help), or `rate_limit_blocked` (limit of 0).
- Successful responses carry `x-ratelimit-*` headers.

**Budget (per team, calendar month UTC, Redis + Postgres).**
- All money is integer micro-USD; prices are parsed from decimal text, never floats.
- Before calling a provider the gateway reserves an estimate: prompt estimate plus the request's max tokens (default 4096), priced at the most expensive target of the alias.
- Reserving at the maximum price means failover can never push a team over budget. If `spend + estimate` exceeds the budget the answer is 402 `budget_exceeded`.
- After the response the reservation is settled to the actual cost from the usage the provider reported, at the answering target's price; if nothing answered it is released.
- If the Redis counter is missing (cold start, flush) it is re-seeded from `SUM(cost_usd)` in Postgres.
- Usage events go to Postgres through a bounded buffer and batched `CopyFrom`. A full buffer drops the event and increments `gateway_ledger_dropped_total`; a request never waits on Postgres.

## Failure modes

| Dependency down | Behaviour |
|---|---|
| Redis | **Fail closed**: 503 for proxied requests (`rate_limiter_unavailable` / `budget_unavailable`). A gateway that silently drops limits and budgets is worse than a short outage. `/readyz` goes red. |
| Postgres | Auth cache keeps serving known keys until its TTL; unknown keys get 503. The ledger buffers, then drops with a metric. |
| One provider | Its breaker opens and traffic goes to the next target. |
| All providers | 502/504 with the OpenAI error shape. |

## Results

Measured by the [`loadtest` workflow](.github/workflows/loadtest.yml) (`scripts/loadtest.sh`,
k6 2.1.0 inside compose) on a GitHub-hosted `ubuntu-latest` runner with 4 vCPUs. The
providers are **fake upstreams with a fixed 50 ms latency per request**; k6, the gateway,
Postgres, Redis and the fakes all share that one machine. The numbers therefore describe
gateway overhead and failover behaviour, not LLM speed, and they come from a single run
(the CI log of the PR that added them; a second run on the same PR gave the same picture: 0 errors, p95 52.5 ms under load, same chaos phase split), so read them as an order of magnitude, not a benchmark.
The teams used had limits high enough not to interfere, so these runs do not exercise 429 or 402.

**Steady load: 200 req/s held for 60 s after a 10 s ramp, 70% non-stream / 30% stream.**
13,100 requests in 70 s (187 req/s averaged over the whole run including the ramp), no
dropped iterations, 0 failed requests.

| Traffic | Requests | p50 ms | p95 ms | p99 ms | Errors |
|---|---:|---:|---:|---:|---:|
| non-stream | 9,159 | 51.3 | 51.8 | 52.3 | 0 |
| stream (to `[DONE]`) | 3,941 | 51.5 | 52.1 | 52.9 | 0 |
| all | 13,100 | 51.3 | 52.0 | 52.5 | 0 |

Against a 50 ms upstream that is roughly 1-2 ms of added latency at p50 and p95 at this
rate, measured from a client on the same host (so no network time is included).

**Chaos: `fakeprovider-a` returns 500 from t=20 s to t=50 s of a 90 s run at 100 req/s.**
The alias `default` is `fake-a` first, `fake-b` second; breaker settings are those of
[deploy/config.compose.yaml](deploy/config.compose.yaml) (3 consecutive failures, 10 s cooldown).

| Phase | Requests | Client-visible errors | Answered by fake-a | Answered by fake-b | p95 ms |
|---|---:|---:|---:|---:|---:|
| before (0-20 s) | 2,000 | 0 | 2,000 | 0 | 52.1 |
| outage (20-50 s) | 3,000 | **0 (0.000%)** | 1 | 2,999 | 52.3 |
| after (50-90 s) | 4,000 | 0 | 3,974 | 26 | 52.3 |

0 of 9,003 requests failed, streams included. The single outage-phase request that fake-a
answered was already in flight when the outage began. The gateway recorded 10 failovers in
total: the first failing attempts, then one probe per cooldown while the breaker was open.
After fake-a recovered, a probe closed the breaker within a fraction of a second in this run
(26 requests still went to fake-b); with the 10 s cooldown it can take up to 10 s.
The k6 thresholds (error rate under 1% overall and during the outage, p95 under 500 ms,
traffic really moved to fake-b and came back to fake-a) all passed.

Reproduce with `make loadtest` and `make chaos` (Docker required; the script starts the
services it needs), or re-run the workflow from the Actions tab with other `rate` / `duration` inputs.

## Design decisions and trade-offs

- **Fail closed on Redis.** Limits and budgets are the product; serving unmetered traffic during a Redis outage would be worse than a short 503 window. The cost is that Redis is a hard dependency of the request path, and a single Redis is a single point of failure (HA Redis is out of scope).
- **Reserve at the maximum price.** The answering provider is only known after failover, so the reservation uses the most expensive target. Budgets can therefore never be overshot by failover, at the price of temporarily over-reserving, which can reject a request slightly early near the budget limit.
- **Allow-list request decoding.** Unknown fields (`tools`, `response_format`, `logprobs`, ...) are rejected with a 400 rather than silently dropped, because dropping them would return a subtly wrong answer. The cost is that some OpenAI clients need to be configured not to send them.
- **No OpenTelemetry.** One service with one outbound hop; request-id-tagged JSON logs plus Prometheus metrics cover it. Add tracing when there is a second service of ours in the path.
- **Revocation is not instant.** Keys are cached for 30s (unknown keys for 5s) so known keys keep working through a Postgres outage. A revoked key can be used for up to 30s on each instance.
- **First-byte rule for streams.** Failing over is only safe before the first content-bearing chunk reaches the client; after that, errors are reported in-band. Clients see a `200` that ends in an error event, which is why metrics and the ledger record the real outcome.
- **Half-open probe held for the stream's duration.** A probe that streams slowly keeps the breaker half-open, so other requests skip that provider meanwhile. That is bounded by `request_timeout` and avoids closing a breaker on a provider that cuts streams.
- **Hand-written breaker, migration runner and token buckets** instead of libraries: each is under ~150 lines, tested, and avoids pulling dependencies for small jobs.

## Development

Requires Go 1.24+ and golangci-lint v2 (Docker only for the compose stack).

```
make lint                  # golangci-lint run
make test                  # go test -race ./... (stdlib testing, httptest fakes, miniredis)
make test-integration      # real Postgres and Redis; needs DATABASE_URL and REDIS_URL, skipped if unset
make up / make down        # compose stack
make smoke                 # auth, failover, breaker, rate limit, budget, ledger checks against the stack
make metrics-check         # metrics, Prometheus target and Grafana dashboard checks
make loadtest / make chaos # k6 against the stack, see Results
make run-fake run-fake-b migrate run   # run the gateway locally against two fake providers
```

CI ([ci.yml](.github/workflows/ci.yml)) runs lint, tests, integration tests with Postgres and
Redis service containers, and the compose smoke and metrics checks. The
[loadtest workflow](.github/workflows/loadtest.yml) runs on demand and on changes to the load
test files.

### Known advisories

CI runs `govulncheck` as an advisory step. The dependencies are pinned to versions that still
build with the `go 1.24.0` minimum, and at the time of writing it reports `pgx/v5` v5.8.0
(GO-2026-5004, fixed in 5.9.2) and `golang.org/x/text` v0.29.0 (GO-2026-6629 and GO-2026-5970,
fixed in 0.41.0 and 0.39.0). The pgx finding concerns client-side placeholder sanitisation; the
gateway uses pgx's default extended protocol with bound parameters and static SQL, but that
is not a substitute for upgrading. The fix is to bump dependencies and the `go` directive together.

## Project layout

```
cmd/gateway/          serve | migrate | teams | keys | usage | healthcheck
cmd/fakeprovider/     fake OpenAI-compatible upstream (FAKE_LATENCY, /control failure modes)
internal/             api, auth, budget, config, metrics, provider, ratelimit, redisx, router, server, store
deploy/               compose config, Prometheus config, Grafana provisioning and dashboard
loadtest/             k6 scripts (load.js, chaos.js, lib.js)
scripts/              smoke.sh, metrics_check.sh, loadtest.sh
docs/PLAN.md          design, API, algorithms, delivery plan
```

## What I'd do next

- Run the failover tests against real provider APIs on a schedule (the adapters are only tested against fixtures and fakes).
- Export the budget as a metric (or a small admin endpoint) so dashboards can show spend against budget.
- Limits per key as well as per team, and a configurable policy for Redis outages (fail open for selected teams).
- A reconciliation job that rebuilds the ledger from provider usage exports, since dropped usage events are only counted, not recovered.
- Support tool calling and `response_format`, which needs per-provider translation and tests before the allow-list can grow.
- Bump dependencies and the Go minimum together to clear the advisories above, and make `govulncheck` blocking.
