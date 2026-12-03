.PHONY: gen lint test test-prop up down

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

up:
	docker compose up -d --wait

down:
	docker compose down -v
