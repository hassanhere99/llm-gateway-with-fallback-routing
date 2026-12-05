.PHONY: build run run-fake test test-integration lint fmt up down logs

build:
	go build -trimpath -o bin/gateway ./cmd/gateway
	go build -trimpath -o bin/fakeprovider ./cmd/fakeprovider

# Runs the gateway against a local fakeprovider (start it with `make run-fake`).
run:
	sed 's#http://fakeprovider:#http://127.0.0.1:#' deploy/config.compose.yaml > /tmp/gateway.local.yaml
	GATEWAY_CONFIG=/tmp/gateway.local.yaml go run ./cmd/gateway serve

run-fake:
	go run ./cmd/fakeprovider

test:
	go test -race ./...

test-integration:
	go test -race -tags integration ./...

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
