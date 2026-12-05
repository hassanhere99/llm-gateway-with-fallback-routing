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
