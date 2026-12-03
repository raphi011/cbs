.PHONY: gen lint test test-prop bench demo-ledger demo-core up down

gen:
	go tool sqlc generate
	go tool buf generate

lint:
	go vet ./...
	go tool golangci-lint run
	go tool sqlc diff
	go tool buf lint

# Needs `make up`.
test:
	go test -race ./...

test-prop:
	go test -race -run '^TestProp' ./...

# B1: recorded in docs/status.md, not gated. Needs `make up`.
bench:
	go test -run '^$$' -bench . -benchtime 3s ./ledger/internal/api/

# Needs `make up`. Starts the Ledger and walks through its API over HTTP/JSON.
demo-ledger:
	go run ./ledger/cmd/ledger-demo

# Needs `make up`. Starts the Ledger and Core, opens a current account and
# posts to it through Core's API over HTTP/JSON.
demo-core:
	go run ./core/cmd/core-demo

up:
	docker compose up -d --wait

down:
	docker compose down -v
