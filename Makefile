# Common developer and CI entry points. Run `make help` for the list.
SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help
COMPOSE ?= docker compose

.PHONY: help env certs build up down logs ps migrate test test-unit test-go test-node test-python test-rust relay-client test-e2e test-backend test-ui schema-check reconcile clean

help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-14s %s\n", $$1, $$2}'

env: ## Generate .env with random secrets (no-op if it exists)
	@bash scripts/gen-env.sh

certs: ## Generate the gateway's throwaway demo TLS cert (no-op if present)
	@[ -f gateway/gateway-cert.pem ] || bash scripts/gen-cert.sh

build: env certs ## Build all container images
	$(COMPOSE) build

up: env certs ## Start the full stack and wait until every service is healthy
	$(COMPOSE) up -d --build --wait

down: ## Stop the stack (keeps the database volume)
	$(COMPOSE) down

logs: ## Follow logs of all services
	$(COMPOSE) logs -f

ps: ## Show service status
	$(COMPOSE) ps

migrate: ## Apply pending database migrations
	$(COMPOSE) run --rm migrate

test: test-unit ## Alias for test-unit

test-unit: test-go test-node test-python test-rust ## Run all unit tests (no running stack needed)

test-go:
	cd control-plane && go vet ./... && go test -race ./...
	cd gateway && go vet ./... && go test -race ./...

test-node:
	cd payout-engine && npm test

test-python:
	cd fraud-service && [ -f fraud_model.joblib ] || python3 train.py >/dev/null
	cd fraud-service && python3 -m pytest -q tests

test-rust:
	cd client/rust-relay && cargo test --locked

relay-client: ## Build the Rust reference node used by the backend suite
	cd client/rust-relay && cargo build --release --locked

test-e2e: test-backend test-ui ## Run both live suites against the running stack

test-backend: relay-client
	@set -a; source .env; set +a; bash scripts/preflight.sh && bash scripts/backend-test.sh

test-ui:
	@set -a; source .env; set +a; bash scripts/preflight.sh && mkdir -p /tmp/ui-test-screenshots && node frontend/tests/ui-test.js

reconcile: ## Check ledger, payout and session invariants on the running stack
	$(COMPOSE) run --rm --entrypoint control-plane migrate reconcile

schema-check: ## Fail if db/schema.sql drifts from what the migrations produce
	bash scripts/schema-check.sh

clean: ## Stop the stack and delete the database volume
	$(COMPOSE) down -v
