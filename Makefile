.PHONY: build run run-fake run-fake-b test test-integration migrate lint fmt up down logs smoke metrics-check loadtest chaos

build:
	go build -trimpath -o bin/gateway ./cmd/gateway
	go build -trimpath -o bin/fakeprovider ./cmd/fakeprovider

# Runs the gateway against a local fakeprovider (start two with `make run-fake` and `make run-fake-b`).
# Needs DATABASE_URL and REDIS_URL (see .env.example) with the schema applied via `make migrate`.
run:
	sed -e 's#http://fakeprovider-a:8081#http://127.0.0.1:8081#' -e 's#http://fakeprovider-b:8081#http://127.0.0.1:8082#' deploy/config.compose.yaml > /tmp/gateway.local.yaml
	GATEWAY_CONFIG=/tmp/gateway.local.yaml go run ./cmd/gateway serve

run-fake:
	go run ./cmd/fakeprovider

run-fake-b:
	FAKE_ADDR=:8082 go run ./cmd/fakeprovider

test:
	go test -race ./...

test-integration:
	go test -race -tags integration ./...

migrate:
	go run ./cmd/gateway migrate

lint:
	golangci-lint run

fmt:
	gofmt -w .
	golangci-lint fmt

up:
	docker compose up -d --build

down:
	docker compose down

logs:
	docker compose logs -f

smoke:
	scripts/smoke.sh

metrics-check:
	scripts/metrics_check.sh

# k6 against the compose stack with 50ms fake upstreams; see README "Results". Tunables are
# documented at the top of scripts/loadtest.sh (RATE, DURATION, FAKE_LATENCY, ...).
loadtest:
	scripts/loadtest.sh load

chaos:
	scripts/loadtest.sh chaos
