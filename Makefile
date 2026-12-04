.PHONY: gen fix lint test test-prop bench demo-ledger demo-core run up down

gen:
	go tool sqlc generate
	go tool buf generate
	go tool templ generate

# Everything a tool can repair by itself. CI fails when it leaves a diff.
fix:
	go fix ./...
	go tool golangci-lint run --fix
	go tool buf format -w
	go tool templ fmt .
	go mod tidy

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

# Needs `make up`. Starts the Ledger, Core, the relay and the console with a new tenant
# and prints the console's URL. Ctrl-C stops them.
run:
	go run ./console/cmd/console-dev

up:
	docker compose up -d --wait

down:
	docker compose down -v
