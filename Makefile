.PHONY: gen fix lint lint-vet lint-go lint-sql lint-proto test test-prop bench demo-ledger demo-core demo-gateway run stack stack-check up down

gen:
	go tool sqlc generate
	go tool buf generate
	go tool templ generate

# Everything a tool can repair by itself. CI fails when it leaves a diff.
# Issues no tool can repair are lint's to report, so they do not fail fix.
fix:
	go fix ./...
	go tool golangci-lint run --fix --issues-exit-code=0
	go tool buf format -w
	go tool templ fmt .
	go mod tidy

# One target per check, so `make -k lint` reports every check that fails.
lint: lint-vet lint-go lint-sql lint-proto
lint-vet:
	go vet ./...
lint-go:
	go tool golangci-lint run
lint-sql:
	go tool sqlc diff
lint-proto:
	go tool buf lint

# Needs `make up`.
test:
	go test -race ./...

test-prop:
	go test -race -run '^TestProp' ./...

# B1: recorded in docs/dev.md, not gated. Needs `make up`.
bench:
	go test -run '^$$' -bench . -benchtime 3s ./ledger/internal/api/

# Needs `make up`. Starts the Ledger and walks through its API over HTTP/JSON.
demo-ledger:
	go run ./ledger/cmd/ledger-demo

# Needs `make up`. Starts the Ledger and Core, opens a current account and
# posts to it through Core's API over HTTP/JSON.
demo-core:
	go run ./core/cmd/core-demo

# Needs `make up`. Starts the Ledger, Core and the Gateway's relay, simulated
# rail and webhook sender: a payment in on the rail arrives on a signed
# webhook, and the synthetic-tenant check runs a round.
demo-gateway:
	go run ./gateway/cmd/gateway-demo

# Needs `make up`. Starts the Ledger, Core, the relay and the console with a new tenant
# and prints the console's URL. Ctrl-C stops them.
run:
	go run ./console/cmd/console-dev

# Needs `make up`. Builds the images and starts the services as containers,
# with the synthetic-tenant check posting every minute. `make down` ends it.
stack:
	docker compose --profile stack up -d --build

# `make stack`, then waits for a round of the check that passed.
stack-check: stack
	@for i in $$(seq 90); do \
		docker compose logs synthetic 2>&1 | grep -q 'synthetic: round ok' && echo 'stack-check: ok' && exit 0; \
		sleep 2; \
	done; \
	docker compose --profile stack logs --tail 50; echo 'stack-check: FAILED: no round of the synthetic-tenant check passed'; exit 1

up:
	docker compose up -d --wait

down:
	docker compose --profile stack down -v
