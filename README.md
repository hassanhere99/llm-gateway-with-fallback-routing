# llm-gateway-with-fallback-routing

An OpenAI-compatible LLM gateway in Go: per-team API keys, rate limits and budgets,
with provider failover across OpenAI, Anthropic and Ollama.

Work in progress — see [docs/PLAN.md](docs/PLAN.md) for the design and delivery plan.

## Quickstart

```
make up                          # build and start via Docker Compose
curl localhost:8080/healthz      # {"status":"ok"}
docker compose exec -T gateway /gateway teams create --name demo --budget-usd 50 --rpm 60 --tpm 100000
docker compose exec -T gateway /gateway keys create --team demo --name dev   # prints the key once
curl localhost:8080/v1/chat/completions -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"model":"default","messages":[{"role":"user","content":"hi"}]}'
docker compose exec -T gateway /gateway usage --team demo   # month-to-date spend and request count
make logs                        # JSON access logs
make down
```

## Ollama (local models)

Ollama speaks the OpenAI API, so it uses the `openai` adapter; there is no Ollama-specific
code. The compose service is opt-in and the default stack does not depend on it:

```
docker compose --profile ollama up -d ollama
docker compose exec ollama ollama pull llama3.2
```

Then point a provider and an alias at it in the gateway config (inside compose the host
is `ollama`; no API key is needed):

```yaml
providers:
  ollama: { type: openai, base_url: "http://ollama:11434/v1" }
models:
  local:
    - { provider: ollama, model: llama3.2 }
```

## Observability

`make up` also starts Prometheus and Grafana (local development only: Grafana allows
anonymous Viewer access and its admin password defaults to `admin`, override with
`GRAFANA_ADMIN_PASSWORD`).

| What | URL |
| --- | --- |
| Grafana dashboard "LLM Gateway" | http://localhost:3000/d/llm-gateway |
| Prometheus | http://localhost:9091 (9091 because 9090 is the gateway's own metrics port) |
| Raw gateway metrics | http://127.0.0.1:9090/metrics (loopback only; never on the public port 8080) |

Metrics are served by a separate listener (`server.metrics_addr`), use a dedicated
registry, and label by team **name** only: never key ids, key prefixes or request ids.
`gateway_requests_total{code}` is the outcome recorded in the usage ledger, so a stream
that failed after the client already got its `200` status line counts as `502`, and a
client that left mid-stream as `499`. Requests refused before reaching a provider (429, 402)
are counted by `gateway_ratelimited_total` and `gateway_budget_rejected_total` instead.

What each dashboard panel answers:

- **Request rate by status code**: is traffic healthy, and where do errors come from?
- **Latency p50/p95/p99 by provider** and **TTFT p95**: which provider is slow?
- **Failovers per second by reason**: why are we leaving a provider (5xx, 429, timeout, network, auth)?
- **Circuit breaker state**: which providers are currently skipped?
- **Spend rate** and **month-to-date cost by team**: who is spending, and how fast?
- **Rejections**: which teams hit rate limits or their budget?
- **Ledger dropped / usage estimated**: is spend accounting complete? Both should stay 0.

Useful queries:

```promql
# error ratio over 5m (provider failures and mid-stream cuts)
sum(rate(gateway_requests_total{code=~"5.."}[5m])) / sum(rate(gateway_requests_total[5m]))

# p95 latency per provider
histogram_quantile(0.95, sum by (le, provider) (rate(gateway_request_duration_seconds_bucket[5m])))

# USD spent per team this month (Prometheus keeps 35 days in compose)
sum by (team) (increase(gateway_cost_usd_total[30d]))

# providers whose breaker is open right now
gateway_breaker_state == 2
```

`scripts/metrics_check.sh` (also run in CI after the smoke test) asserts the metrics, the
Prometheus target and the provisioned dashboard.

## Development

```
make lint test                   # golangci-lint + go test -race ./...
make run-fake                    # fake OpenAI-compatible upstream on :8081
make run-fake-b                  # a second one on :8082 (the failover target)
make migrate                     # needs DATABASE_URL; `serve` never migrates by itself
make run                         # gateway on :8080 (needs DATABASE_URL and REDIS_URL) pointing at both (deploy/config.compose.yaml)
make smoke                       # failover + breaker checks; against `make up` or the local setup
                                 # (locally: FAKE_A=http://localhost:8081 GATEWAY_CLI="go run ./cmd/gateway" make smoke)
```

Requires Go 1.24+ and golangci-lint v2.
