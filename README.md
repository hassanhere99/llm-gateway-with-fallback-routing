# llm-gateway-with-fallback-routing

An OpenAI-compatible LLM gateway in Go: per-team API keys, rate limits and budgets,
with provider failover across OpenAI, Anthropic and Ollama.

Work in progress — see [docs/PLAN.md](docs/PLAN.md) for the design and delivery plan.

## Quickstart

```
make up                          # build and start via Docker Compose
curl localhost:8080/healthz      # {"status":"ok"}
curl localhost:8080/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"default","messages":[{"role":"user","content":"hi"}]}'
make logs                        # JSON access logs
make down
```

## Development

```
make lint test                   # golangci-lint + go test -race ./...
make run-fake                    # fake OpenAI-compatible upstream on :8081
make run                         # gateway on :8080 pointing at it (deploy/config.compose.yaml)
```

Requires Go 1.24+ and golangci-lint v2.
