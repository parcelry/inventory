BIN        := bin/inventory
IMAGE      := ghcr.io/parcelry/inventory
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
TEST_PG_DSN ?= postgres://inventory:inventory@localhost:5432/inventory_test?sslmode=disable

.PHONY: build test test-integration test-ci vet fmt lint docker migrate run run-worker clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o $(BIN) ./cmd/inventory

test:
	go test -race ./...

# Needs a Postgres the tests may wipe, see TEST_PG_DSN.
test-integration:
	INVENTORY_TEST_PG_DSN="$(TEST_PG_DSN)" go test -race -count=1 ./...

# Full suite the way CI runs it.
test-ci:
	docker compose -f docker-compose.ci.yml up --build --abort-on-container-exit --exit-code-from tests
	docker compose -f docker-compose.ci.yml down -v

vet:
	go vet ./...

fmt:
	gofmt -w .

lint: vet
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

docker:
	docker build --platform linux/amd64 --build-arg VERSION=$(VERSION) -t $(IMAGE):dev .

migrate: build
	$(BIN) migrate

run: build
	$(BIN) serve

run-worker: build
	$(BIN) worker

clean:
	rm -f $(BIN)
