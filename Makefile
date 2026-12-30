# One-command workflows. Recipes need bash (macOS/Linux/WSL2); see README.
SHELL := /bin/bash
.DEFAULT_GOAL := help

GO2TS_INPUTS := ./internal/httpapi/models.go,./internal/ledger/models.go,./internal/webhook/models.go
# The docker-compose Postgres. ledger/ledger are local-only demo credentials.
DEMO_DATABASE_URL := postgres://ledger:ledger@localhost:5439/ledger?sslmode=disable&search_path=ledger_demo
# Every balance must equal the sum of its ledger entries; counts the accounts that don't.
RECONCILE_SQL := SELECT count(*) FROM ledger_demo.accounts a WHERE a.balance <> COALESCE((SELECT sum(e.amount) FROM ledger_demo.ledger_entries e WHERE e.account_id = a.id), 0)

.PHONY: help generate test demo

help: ## List the targets
	@grep -E '^[a-z]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  make %-9s %s\n", $$1, $$2}'

generate: ## Regenerate client-demo/api.generated.ts from the Go DTOs
	go run ./cmd/go2ts -in $(GO2TS_INPUTS) -out ./client-demo/api.generated.ts

test: ## Run every test with the race detector (needs Docker)
	go test -race -v ./...

# demo runs in one bash process (each line ends in "; \") so the EXIT trap
# can always stop the API and Postgres, even when a step fails.
demo: generate ## Fresh Postgres + API + TypeScript client demo, then tear down
	@set -euo pipefail; \
	if (exec 3<>/dev/tcp/127.0.0.1/8088) 2>/dev/null; then \
		echo "Port 8088 is in use (is your own API running?). Stop it and retry."; exit 1; \
	fi; \
	docker compose down --remove-orphans >/dev/null 2>&1; \
	docker compose up -d --wait; \
	npm ci --prefix client-demo --no-audit --no-fund --loglevel=error; \
	go build -o bin/api ./cmd/api; \
	export LEDGER_API_KEY="$$(openssl rand -hex 32)" DATABASE_URL='$(DEMO_DATABASE_URL)'; \
	echo "Starting Go Ledger + Webhook Worker on :8088 (logs: bin/demo-api.log)..."; \
	bin/api > bin/demo-api.log 2>&1 & API_PID=$$!; \
	trap 'kill -INT $$API_PID 2>/dev/null; wait $$API_PID 2>/dev/null; echo "Tearing down demo container..."; docker compose down >/dev/null 2>&1' EXIT; \
	for _ in $$(seq 50); do \
		(exec 3<>/dev/tcp/127.0.0.1/8088) 2>/dev/null && break; \
		kill -0 $$API_PID 2>/dev/null || { echo "API failed to start:"; cat bin/demo-api.log; exit 1; }; \
		sleep 0.2; \
	done; \
	echo "Running TypeScript Client Demo..."; \
	npm --prefix client-demo run --silent demo; \
	unreconciled=$$(docker compose exec -T postgres psql -U ledger -d ledger -tAc "$(RECONCILE_SQL)"); \
	if [ "$$unreconciled" != 0 ]; then echo "Reconciliation Check: $$unreconciled account(s) don't match their ledger entries [FAIL]"; exit 1; fi; \
	echo "Reconciliation Check: every balance == SUM(ledger_entries) [PASS]"
