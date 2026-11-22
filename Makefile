SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

IMAGE    ?= media-api:local
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
SUB      ?= user-alice
COVERAGE ?= 80

# Disposable PostgreSQL for integration tests: trust auth, bound to
# 127.0.0.1, data on tmpfs, container removed when stopped. Never point
# tests at a real database.
POSTGRES_IMAGE    ?= postgres:18-alpine@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71
TEST_DB_NAME      ?= media-api-test-db
TEST_DB_PORT      ?= 55432
TEST_DATABASE_URL ?= postgres://postgres@127.0.0.1:$(TEST_DB_PORT)/media_api_test?sslmode=disable
COMPOSE_PG        := docker compose -f docker-compose.yaml -f docker-compose.postgres.yaml

GOVULNCHECK_VERSION ?= v1.10.0
GOSEC_VERSION       ?= v2.30.0
STATICCHECK_VERSION ?= v0.8.2

.PHONY: help
help: ## List targets
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  %-16s %s\n", $$1, $$2}'

.PHONY: fmt
fmt: ## Format code
	gofmt -w .

.PHONY: fmt-check
fmt-check: ## Fail if code is not gofmt-formatted
	@out="$$(gofmt -l .)"; if [[ -n "$$out" ]]; then echo "unformatted files:"; echo "$$out"; exit 1; fi

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: test
test: ## Unit and integration tests
	go test -count=1 ./...

.PHONY: race
race: ## Tests with the race detector
	go test -race -count=1 ./...

.PHONY: test-db-up
test-db-up: ## Start a disposable PostgreSQL for integration tests
	@if ! docker container inspect $(TEST_DB_NAME) >/dev/null 2>&1; then \
	  docker run -d --rm --name $(TEST_DB_NAME) -p 127.0.0.1:$(TEST_DB_PORT):5432 \
	    -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=media_api_test \
	    --tmpfs /var/lib/postgresql $(POSTGRES_IMAGE) >/dev/null; fi
	@for i in $$(seq 1 60); do \
	  docker exec $(TEST_DB_NAME) pg_isready -q -U postgres -d media_api_test -h 127.0.0.1 && exit 0; sleep 1; done; \
	  echo "test database did not become ready"; exit 1

.PHONY: test-db-down
test-db-down: ## Stop the disposable test PostgreSQL (its container and data are discarded)
	-docker stop $(TEST_DB_NAME) >/dev/null 2>&1

.PHONY: test-postgres
test-postgres: test-db-up ## PostgreSQL integration tests (starts a disposable DB)
	MEDIA_API_TEST_DATABASE_URL='$(TEST_DATABASE_URL)' go test -race -count=1 ./internal/repository/... ./cmd/... ./tests/...

.PHONY: cover-postgres
cover-postgres: test-db-up ## Coverage gate including the postgres adapter
	MEDIA_API_TEST_DATABASE_URL='$(TEST_DATABASE_URL)' $(MAKE) cover

.PHONY: cover
cover: ## Coverage report with threshold on critical packages
	go test -race -count=1 -covermode=atomic -coverpkg=./internal/...,./pkg/... -coverprofile=coverage.out ./...
	scripts/coverage.sh coverage.out $(COVERAGE)

.PHONY: lint
lint: ## staticcheck
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...

.PHONY: vuln
vuln: ## govulncheck
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

.PHONY: sec
sec: ## gosec static security analysis
	go run github.com/securego/gosec/v2/cmd/gosec@$(GOSEC_VERSION) -quiet -exclude-dir=tests ./...

.PHONY: check
check: fmt-check vet lint cover vuln sec ## Everything CI runs (except Docker)

.PHONY: build
build: ## Build the API binary into bin/
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o bin/media-api ./cmd/api

.PHONY: dev-keys
dev-keys: ## Generate throwaway local keys and JWKS in .local/
	go run ./cmd/devtoken keys -dir .local

.PHONY: token
token: ## Print a dev access token (SUB=user-alice)
	@go run ./cmd/devtoken mint -dir .local -sub $(SUB)

.PHONY: run
run: ## Run locally (source .env first: set -a; source .env; set +a)
	go run ./cmd/api

.PHONY: docker-build
docker-build: ## Build the production image
	docker build -f deployments/docker/Dockerfile --build-arg VERSION=$(VERSION) -t $(IMAGE) .

.PHONY: docker-verify
docker-verify: docker-build ## Assert the image runs as non-root and contains no key material
	scripts/verify-image.sh $(IMAGE)

.PHONY: up
up: ## docker compose up with in-memory storage (requires make dev-keys)
	docker compose up --build

.PHONY: db-env
db-env: ## Generate local PostgreSQL credentials in .local/ (git-ignored)
	scripts/dev-db-env.sh .local

.PHONY: up-postgres
up-postgres: db-env ## docker compose up with PostgreSQL (migrates, then starts the API)
	$(COMPOSE_PG) up --build

.PHONY: db-migrate
db-migrate: db-env ## Apply migrations to the local compose PostgreSQL
	$(COMPOSE_PG) run --rm --build migrate migrate up

.PHONY: db-seed
db-seed: db-env ## Load the sample dataset into the local compose PostgreSQL (opt-in)
	$(COMPOSE_PG) run --rm migrate migrate seed-dev

.PHONY: db-status
db-status: db-env ## Show migration status of the local compose PostgreSQL
	$(COMPOSE_PG) run --rm migrate migrate status

.PHONY: down
down: ## Stop compose services (keeps the PostgreSQL data volume)
	-$(COMPOSE_PG) down

.PHONY: clean
clean: ## Remove build artefacts
	rm -rf bin coverage.out coverage.html
