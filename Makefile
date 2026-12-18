# Sindri build targets. Run `make help` for a list.

BINARY      := sindri
PKG         := github.com/spj/sindri
BIN_DIR     := bin
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE        ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS     := -s -w \
	-X $(PKG)/internal/version.Version=$(VERSION) \
	-X $(PKG)/internal/version.Commit=$(COMMIT) \
	-X $(PKG)/internal/version.Date=$(DATE)

GOLANGCI_VERSION := v2.15.0
SQLC_VERSION     := v1.30.0
GORELEASER_VERSION := v2.18.3
COMPOSE_FILE     := deploy/compose/docker-compose.yml

# `make tools` installs into GOBIN, which is often not on PATH. Prefer that
# pinned copy, fall back to PATH, and let the target fail if neither exists:
# a lint step that skips itself makes `make ci` green when CI is not.
TOOLS_BIN     := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)
GOLANGCI_LINT := $(or $(wildcard $(TOOLS_BIN)/golangci-lint),$(shell command -v golangci-lint 2>/dev/null))
SQLC          := $(or $(wildcard $(TOOLS_BIN)/sqlc),$(shell command -v sqlc 2>/dev/null))
MDBOOK        := $(or $(wildcard $(TOOLS_BIN)/mdbook),$(shell command -v mdbook 2>/dev/null))
LYCHEE        := $(or $(wildcard $(TOOLS_BIN)/lychee),$(shell command -v lychee 2>/dev/null))

.DEFAULT_GOAL := help

## help: List available targets.
.PHONY: help
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /' | sort

## build: Compile the sindri binary into ./bin.
.PHONY: build
build:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(BINARY) ./cmd/sindri

## test: Run unit tests with the race detector.
.PHONY: test
test:
	go test -race -count=1 ./...

## test-integration: Run tests tagged `integration` (needs Docker for testcontainers).
# CI splits the packages across jobs with scripts/integration_shard.py, setting
# INTEGRATION_PKGS and INTEGRATION_COVERPROFILE for each.
INTEGRATION_PKGS ?= ./...
INTEGRATION_COVERPROFILE ?= coverage-integration.out
.PHONY: test-integration
test-integration:
	go test -race -count=1 -tags=integration -timeout=20m -coverprofile=$(INTEGRATION_COVERPROFILE) $(INTEGRATION_PKGS)

## cover: Run tests and write an HTML coverage report.
.PHONY: cover
cover:
	go test -count=1 -coverprofile=coverage.out ./...
	python3 scripts/coverage_gate.py coverage.out --aggregate=0
	go tool cover -html=coverage.out -o coverage.html
	@echo "report: coverage.html"

## coverage-gate: Fail unless aggregate statement coverage reaches 64 percent.
.PHONY: coverage-gate
coverage-gate:
	python3 scripts/coverage_gate.py coverage.out coverage-integration.out --aggregate=64 --exclude=github.com/spj/sindri/internal/db --output=coverage.merged.out

## cover-html: Write HTML coverage from an existing coverage profile.
.PHONY: cover-html
cover-html:
	go tool cover -html=coverage.out -o coverage.html
	@echo "report: coverage.html"

## lint: Run go vet and golangci-lint. Fails if golangci-lint is not installed.
.PHONY: lint
lint: fmt-check lint-chart
	go vet ./...
	@test -n "$(GOLANGCI_LINT)" || { echo "golangci-lint not found in $(TOOLS_BIN) or PATH. Install it with: make tools"; exit 1; }
	$(GOLANGCI_LINT) run

## lint-chart: Lint the Helm chart, with the values it refuses to render without.
.PHONY: lint-chart
lint-chart:
	helm lint --strict charts/sindri --set config.database=x --set config.storage=s3://b --set config.auth.static_token=y

## fmt: Format all Go source.
.PHONY: fmt
fmt:
	gofmt -s -w .

## fmt-check: Fail if any Go source is not gofmt-clean.
.PHONY: fmt-check
fmt-check:
	@out=$$(gofmt -s -l .); \
	if [ -n "$$out" ]; then echo "not gofmt-clean:"; echo "$$out"; exit 1; fi

## tidy: Tidy and verify the module graph.
.PHONY: tidy
tidy:
	go mod tidy
	go mod verify

## generate: Regenerate sqlc typed queries under internal/db.
.PHONY: generate
generate:
	@test -n "$(SQLC)" || { echo "sqlc not found in $(TOOLS_BIN) or PATH. Install it with: make tools"; exit 1; }
	$(SQLC) generate

## tools: Install developer tooling into GOBIN.
# golangci-lint is built with the Go version CI pins (.github/workflows/ci.yml),
# because a linter built with an older Go cannot read a newer standard library's
# export data. Bump the two together.
.PHONY: tools
tools:
	GOTOOLCHAIN=go1.27.4 go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	go install github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION)
	./scripts/install-docs-tools.sh $(TOOLS_BIN)

## ha-gate: Run the high-availability gate on a kind cluster (needs Docker, kind, kubectl, helm).
.PHONY: ha-gate
ha-gate:
	./scripts/ha-gate.sh

## admission-gate: Run the admission webhook gate on a kind cluster (needs Docker, kind, kubectl, helm).
.PHONY: admission-gate
admission-gate:
	./scripts/admission-gate.sh

## gitops-gate: Run the GitOps gate (Argo CD and CI) on a kind cluster (needs Docker, kind, kubectl, helm, git).
.PHONY: gitops-gate
gitops-gate:
	./scripts/gitops-gate.sh

## clients-gate: Run podman, crane, uv and poetry against a fresh server (needs make up, make build, uv, poetry).
.PHONY: clients-gate
clients-gate:
	./scripts/clients-gate.sh

## reference: Regenerate the server settings tables of docs/configuration.md from internal/config.
.PHONY: reference
reference:
	go test ./internal/config -run TestReference_PageMatchesStructs -update -count=1

## docs: Build the docs site into ./site and fail on a broken internal link or anchor.
# Offline, so the gate does not depend on other people's servers; docs-links-external
# checks those. 404.html is excluded because its <base> is the deployed /sindri/ path.
.PHONY: docs
docs:
	@test -n "$(MDBOOK)" || { echo "mdbook not found in $(TOOLS_BIN) or PATH. Install it with: make tools"; exit 1; }
	@test -n "$(LYCHEE)" || { echo "lychee not found in $(TOOLS_BIN) or PATH. Install it with: make tools"; exit 1; }
	rm -rf site
	$(MDBOOK) build docs
	$(LYCHEE) --offline --include-fragments --no-progress --root-dir "$(CURDIR)/site" --exclude-path site/404.html 'site/**/*.html'

## docs-links-external: Check the docs' links to other sites. Not part of the gate.
.PHONY: docs-links-external
docs-links-external: docs
	$(LYCHEE) --no-progress --exclude-path site/404.html --exclude '^https://github\.com/SPJDevOps/sindri/edit/' 'site/**/*.html'

## run: Build and serve against the `make up` stack, with UI sign-in through Dex.
.PHONY: run
run: build
	$(BIN_DIR)/$(BINARY) serve --config deploy/compose/sindri.yaml

## ui-preview: Serve the UI's golden pages with the real stylesheet at http://127.0.0.1:8089.
.PHONY: ui-preview
ui-preview:
	go run ./internal/ui/preview

## ui-seed: Seed the `make up` database with 500 repositories and 50,000 packages, to look at the UI at volume.
.PHONY: ui-seed
ui-seed:
	SINDRI_SEED_DATABASE_URL='postgres://sindri:sindri@127.0.0.1:$(or $(SINDRI_PG_PORT),55432)/sindri?sslmode=disable' \
		go test -tags=integration -count=1 -run '^TestSeedDevelopmentDatabase$$' -v ./internal/testsupport

## up: Start local Postgres, MinIO, and Dex for development.
.PHONY: up
up:
	docker compose -f $(COMPOSE_FILE) up -d

## down: Stop local dependencies and remove their volumes.
.PHONY: down
down:
	docker compose -f $(COMPOSE_FILE) down -v

## logs: Follow local dependency logs.
.PHONY: logs
logs:
	docker compose -f $(COMPOSE_FILE) logs -f

## clean: Remove build and coverage output.
.PHONY: clean
clean:
	rm -rf $(BIN_DIR) dist site coverage.out coverage.html

## tidy-check: Fail if go.mod or go.sum is not tidy, as CI does.
.PHONY: tidy-check
tidy-check:
	go mod tidy -diff

## ci: Everything CI runs, in order.
.PHONY: ci
ci: tidy-check lint test build
