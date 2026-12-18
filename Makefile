# transcode-worker developer tasks. `make help` lists them.
#
# Variables you can override:
#   SEED=123 DURATION=2m   chaos run parameters (empty = the suite's defaults;
#                          an empty SEED means "pick a random one and print it").
#                          DURATION is the fault window of EACH experiment.
#   CHAOS_FLAGS="..."      extra suite flags, e.g. -chaos.artifacts=DIR -chaos.race
#   CHAOS_TIMEOUT=60m      go test timeout for the chaos suite
#   NAS=/path ADDR=:8080   fake orchestrator share directory and listen address
#   VERSION=v1.2.3         version stamped into binaries (default: git describe)

SHELL := /usr/bin/env bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO      ?= go
MODULE  := github.com/ArthurCRodrigues/transcode-worker
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X $(MODULE)/internal/version.Version=$(VERSION) \
	-X $(MODULE)/internal/version.Commit=$(COMMIT) \
	-X $(MODULE)/internal/version.Date=$(DATE)
EXE     := $(shell $(GO) env GOEXE)

SEED     ?=
DURATION ?=
CHAOS_FLAGS   ?=
CHAOS_TIMEOUT ?= 60m
NAS      ?= $(CURDIR)/tmp/nas
ADDR     ?= :8080
COMPOSE  := docker compose -f deploy/homelab/docker-compose.yml

# os/arch[/arm version] targets for `make cross`; keep in sync with CI and .goreleaser.yaml.
CROSS_TARGETS := linux/amd64 linux/arm64 linux/arm/7 linux/arm/6 \
	windows/amd64 windows/arm64 darwin/amd64 darwin/arm64 freebsd/amd64

CHAOS_ARGS := $(if $(SEED),-chaos.seed=$(SEED)) $(if $(DURATION),-chaos.duration=$(DURATION)) $(CHAOS_FLAGS)

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "; printf "Usage: make <target> [VAR=value]\n\n"} \
		/^[a-zA-Z0-9_-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build bin/transcode-worker and bin/fake-orchestrator for this machine
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/transcode-worker$(EXE) ./cmd/transcode-worker
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/fake-orchestrator$(EXE) ./cmd/fake-orchestrator

.PHONY: test
test: ## Unit tests with the race detector (ffmpeg tests skip if ffmpeg is missing)
	$(GO) test -race -shuffle=on -count=1 ./...

.PHONY: cover
cover: ## Unit tests with a coverage report (coverage.out, coverage.html)
	$(GO) test -race -count=1 -coverprofile=coverage.out ./...
	$(GO) tool cover -html=coverage.out -o coverage.html
	$(GO) tool cover -func=coverage.out | tail -n 1

.PHONY: integration
integration: ## End-to-end tests: real binary against the fake orchestrator (needs ffmpeg)
	$(GO) test -race -count=1 -tags integration ./test/e2e/...

.PHONY: chaos
chaos: ## Chaos suite (SEED=n to replay a run, DURATION=5m to run longer)
	@# Only ./test/chaos: its subpackages' test binaries do not know the -chaos.* flags.
	$(GO) test -tags chaos -count=1 -timeout $(CHAOS_TIMEOUT) -v ./test/chaos -args $(CHAOS_ARGS)

.PHONY: lint
lint: ## golangci-lint plus a gofmt check
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then echo "gofmt needed (run 'golangci-lint fmt'):"; echo "$$unformatted"; exit 1; fi
	golangci-lint run

.PHONY: fmt
fmt: ## Format code (gofmt + goimports via golangci-lint)
	golangci-lint fmt

.PHONY: vuln
vuln: ## Scan dependencies and the standard library for known vulnerabilities
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

.PHONY: tidy-check
tidy-check: ## Fail if go.mod/go.sum are not tidy (changes nothing)
	$(GO) mod tidy -diff

.PHONY: cross
cross: ## Cross-compile every release target into dist/
	@set -e; for t in $(CROSS_TARGETS); do \
		IFS=/ read -r os arch arm <<< "$$t"; \
		name="transcode-worker_$${os}_$${arch}$${arm:+v$$arm}"; \
		ext=""; [ "$$os" = windows ] && ext=".exe"; \
		echo "  $$name"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch GOARM=$$arm \
			$(GO) build -trimpath -ldflags '$(LDFLAGS)' -o "dist/$$name/transcode-worker$$ext" ./cmd/transcode-worker; \
	done
	@ls -lh dist/*/transcode-worker* | awk '{print $$5 "\t" $$9}'

.PHONY: run
run: ## Run the worker from source (uses ./config.yml if present)
	$(GO) run ./cmd/transcode-worker run $(if $(wildcard config.yml),--config config.yml)

.PHONY: fake-orchestrator
fake-orchestrator: ## Run the fake orchestrator on ADDR serving the share at NAS
	@mkdir -p "$(NAS)"
	$(GO) run ./cmd/fake-orchestrator --addr $(ADDR) --nas "$(NAS)"

.PHONY: homelab-up
homelab-up: ## Start the Docker home lab (fake NAS + orchestrator + workers)
	$(COMPOSE) up -d --build

.PHONY: homelab-down
homelab-down: ## Stop the Docker home lab and delete its volumes
	$(COMPOSE) down -v

.PHONY: homelab-chaos
homelab-chaos: ## Chaos against the Docker home lab (kills, pauses, network cuts)
	SEED="$(SEED)" DURATION="$(DURATION)" bash scripts/homelab-chaos.sh

.PHONY: clean
clean: ## Remove build output, coverage files and local scratch
	rm -rf bin dist tmp coverage.out coverage.html
