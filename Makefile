# PenguinDB developer tasks.
#   make        build, start storage node + gateway, open the CLI
#   make help   list all targets

SHELL := /bin/bash
.DEFAULT_GOAL := run

BIN_DIR      ?= bin
DATA_DIR     ?= ./data
CONFIG       ?= configs/config.json
STORAGE_PORT ?= 50051
PG_PORT      ?= 5433
DB           ?=

GEN_STAMP := gen/go/storage/v1/storage.pb.go
PROTO_SRC := $(shell find proto -name '*.proto') proto/buf.gen.yaml proto/buf.yaml

# wait_for PORT,PID,NAME: wait until PORT accepts connections; if process PID
# exits first, print the end of .run/NAME.log and fail.
wait_for = until (exec 3<>/dev/tcp/127.0.0.1/$(1)) 2>/dev/null; do \
		kill -0 $(2) 2>/dev/null || { echo "$(3) failed to start:"; tail -n 20 .run/$(3).log; exit 1; }; \
		sleep 0.1; \
	done

# Servers log to .run/ because the CLI takes over the terminal. When the CLI
# exits, both servers get SIGTERM; the storage node flushes to disk first.
.PHONY: run
run: build ## Start storage node + gateway in the background and open the CLI
	@mkdir -p .run; \
	trap 'kill $$gw $$st 2>/dev/null; wait' EXIT; \
	$(BIN_DIR)/penguin-storage -config $(CONFIG) -dir $(DATA_DIR) -port $(STORAGE_PORT) > .run/storage.log 2>&1 & st=$$!; \
	$(call wait_for,$(STORAGE_PORT),$$st,storage); \
	$(BIN_DIR)/penguin-gateway -port $(PG_PORT) -storage-addr 127.0.0.1:$(STORAGE_PORT) > .run/gateway.log 2>&1 & gw=$$!; \
	$(call wait_for,$(PG_PORT),$$gw,gateway); \
	$(BIN_DIR)/penguin-cli -port $(PG_PORT) $(if $(DB),-db $(DB)) || true

.PHONY: storage
storage: build ## Run only the storage node
	$(BIN_DIR)/penguin-storage -config $(CONFIG) -dir $(DATA_DIR) -port $(STORAGE_PORT)

.PHONY: gateway
gateway: build ## Run only the gateway (needs a running storage node)
	$(BIN_DIR)/penguin-gateway -port $(PG_PORT) -storage-addr 127.0.0.1:$(STORAGE_PORT)

.PHONY: cli
cli: build ## Run only the CLI (needs a running gateway)
	$(BIN_DIR)/penguin-cli -port $(PG_PORT) $(if $(DB),-db $(DB))

.PHONY: build
build: $(GEN_STAMP) ## Build all binaries into bin/
	go build -o $(BIN_DIR)/penguin-storage ./cmd/storage-node
	go build -o $(BIN_DIR)/penguin-gateway ./cmd/gateway
	go build -o $(BIN_DIR)/penguin-cli ./cmd/cli

.PHONY: gen
gen: $(GEN_STAMP) ## Generate gRPC stubs from proto/ (only when stale)

$(GEN_STAMP): $(PROTO_SRC)
	cd proto && buf generate
	@touch $@

.PHONY: test
test: gen ## Run all tests
	go test -race -count=1 ./...

.PHONY: lint
lint: gen ## Run golangci-lint
	golangci-lint run ./...

# Benchmarks. Raw output goes to bench/results/<date>-<commit>/; see
# docs/benchmarks.md. BENCH_DATA_DIR picks the disk the engines write to.
.PHONY: bench
bench: ## Microbenchmarks, -count=10 -benchmem, summarised with benchstat
	bash bench/scripts/bench.sh full

.PHONY: bench-quick
bench-quick: ## One short pass of every benchmark (smoke test)
	bash bench/scripts/bench.sh quick

.PHONY: bench-load
bench-load: build ## End-to-end load against real processes
	bash bench/scripts/bench.sh load

.PHONY: bench-compare
bench-compare: ## benchstat BASE vs HEAD in git worktrees (BASE=<ref>)
	@test -n "$(BASE)" || { echo "usage: make bench-compare BASE=<ref>"; exit 2; }
	bash bench/scripts/bench.sh compare $(BASE)

.PHONY: clean
clean: ## Remove bin/ and .run/ (keeps ./data)
	rm -rf $(BIN_DIR) .run

.PHONY: help
help: ## List targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "} {printf "  %-13s %s\n", $$1, $$2}'
	@echo "Variables: PG_PORT=$(PG_PORT) STORAGE_PORT=$(STORAGE_PORT) DATA_DIR=$(DATA_DIR) DB=$(DB)"
