# ParentBot developer entry points.
# Every target must work on a clean checkout with `make setup` run first.

# The original targets are PowerShell recipes. Linux and macOS use the
# portable default shell so the container-based targets work there too.
ifeq ($(OS),Windows_NT)
SHELL := powershell.exe
endif
.DEFAULT_GOAL := help

BIN_DIR := bin
API_BIN := $(BIN_DIR)\api.exe
WORKER_BIN := $(BIN_DIR)\worker.exe
VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: help
ifeq ($(OS),Windows_NT)
help: ## Show available targets
	@Select-String -Path Makefile -Pattern '^[a-zA-Z_-]+:.*?## .*$$' | ForEach-Object { $$_.Line -replace ':.*?## ', '  ' } | Sort-Object
else
help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*## ' Makefile | sed -E 's/:.*## /  /' | sort -u
endif

.PHONY: setup
setup: ## Install Go dependencies
	go mod download

.PHONY: tidy
tidy: ## Tidy and verify module dependencies
	go mod tidy

.PHONY: fmt
fmt: ## Format all Go files
	gofmt -s -w .

.PHONY: lint
lint: ## Run go vet
	go vet ./...

.PHONY: fmtcheck
fmtcheck: ## Fail if any file is unformatted (used in CI)
	$bad = gofmt -s -l . ; if ($bad) { Write-Output "Unformatted files:"; Write-Output $bad ; exit 1 }

.PHONY: test
test: ## Run unit tests with race detector and coverage
	go test -race "-coverprofile=coverage.out" "-covermode=atomic" ./...

.PHONY: test-integration
test-integration: ## Run integration tests against a real Postgres (database name must end in _test)
	if (-not $$env:TEST_DATABASE_URL) { $$env:TEST_DATABASE_URL = "postgres://parentbot:parentbot@127.0.0.1:5432/parentbot_test?sslmode=disable" }; go test -tags integration -race -p 1 -timeout 300s ./internal/...

.PHONY: test-linux
ifeq ($(OS),Windows_NT)
test-linux: ## Run the integration suite in the Linux parity container
	powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/test-integration-linux.ps1
else
test-linux: ## Run the integration suite in the Linux parity container
	sh scripts/test-integration-linux.sh
endif

.PHONY: migrate-up
migrate-up: ## Apply all pending migrations
	goose -dir migrations postgres "$(DATABASE_URL)" up

.PHONY: migrate-down
migrate-down: ## Roll back the last migration
	goose -dir migrations postgres "$(DATABASE_URL)" down

.PHONY: migrate-status
migrate-status: ## Show migration status
	goose -dir migrations postgres "$(DATABASE_URL)" status

.PHONY: migrate-reset
migrate-reset: ## Roll back all migrations (destructive)
	goose -dir migrations postgres "$(DATABASE_URL)" down-to 0

.PHONY: sqlc
sqlc: ## Regenerate sqlc code from SQL queries
	sqlc generate

.PHONY: cover
cover: test ## Open the coverage report in a browser
	go tool cover -html=coverage.out

.PHONY: build
build: $(API_BIN) $(WORKER_BIN) ## Build both binaries

$(API_BIN): $(shell go list -f '{{ join .GoFiles " " }}' ./cmd/api)
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(API_BIN) ./cmd/api

$(WORKER_BIN): $(shell go list -f '{{ join .GoFiles " " }}' ./cmd/worker)
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(WORKER_BIN) ./cmd/worker

.PHONY: run-api
run-api: ## Run the API server locally
	go run ./cmd/api

.PHONY: run-worker
run-worker: ## Run the worker locally
	go run ./cmd/worker

.PHONY: up
up: ## Start Postgres and Redis in Docker
	docker compose up -d

.PHONY: down
down: ## Stop local dependencies
	docker compose down

.PHONY: logs
logs: ## Tail dependency logs
	docker compose logs -f

.PHONY: psql
psql: ## Open a psql shell against the local database
	docker compose exec postgres psql -U parentbot -d parentbot

.PHONY: clean
clean: ## Remove build artifacts
	Remove-Item -Recurse -Force $(BIN_DIR) -ErrorAction SilentlyContinue ; Remove-Item -Force coverage.out -ErrorAction SilentlyContinue
