SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

IMAGE    ?= media-api:local
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
SUB      ?= user-alice
COVERAGE ?= 80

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
up: ## docker compose up (requires make dev-keys)
	docker compose up --build

.PHONY: clean
clean: ## Remove build artefacts
	rm -rf bin coverage.out coverage.html
