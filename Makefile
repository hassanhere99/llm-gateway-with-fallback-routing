.PHONY: build run test test-integration lint fmt up down logs

build:
	go build -trimpath -o bin/gateway ./cmd/gateway

run:
	GATEWAY_CONFIG=config.example.yaml go run ./cmd/gateway serve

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
