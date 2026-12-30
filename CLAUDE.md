# Project Context: `go-fintech-demo` (Go + PostgreSQL + TypeScript Monorepo)

## Module & Repository Identity

- **Go Module Path:** `github.com/jacobhtkh/go-fintech-demo` (declared in `go.mod`; all internal imports must use this exact prefix—never relative `../` imports).
- **CLI Distribution & Future Extraction (`cmd/go2ts`):** Keep the CLI entrypoint in `cmd/go2ts` (outside `internal/`) and keep `internal/go2ts` 100% pure Go standard library (`go/parser`, `go/ast`, `go/token`, `reflect`, `flag`, `strings`) with zero imports from `internal/ledger` or `internal/webhook`. This allows external users to install it directly via `go install github.com/jacobhtkh/go-fintech-demo/cmd/go2ts@latest` or `//go:generate`, and makes future extraction into a standalone module effortless.

## Overview

A production-grade portfolio monorepo demonstrating backend engineering in Go and PostgreSQL:

1. **`go2ts` CLI (`cmd/go2ts`, `internal/go2ts`):** Standard-library AST parser reading comma-separated Go DTO files (`internal/httpapi/models.go,internal/ledger/models.go,internal/webhook/models.go`) and outputting TypeScript interfaces (`client-demo/api.generated.ts`).
2. **Idempotent Double-Entry Ledger (`internal/ledger`):** ACID PostgreSQL ledger using `pgx/v5`, minor-unit `int64` money (zero floats), deterministic UUID lock ordering (`SELECT ... FOR UPDATE`), and atomic `Idempotency-Key` claiming with `locked_until` leases + monotonic `lease_version` fencing tokens.
3. **Transactional Outbox & Webhook Retry Engine (`internal/webhook`):** Outbox poller (`SELECT ... FOR UPDATE SKIP LOCKED`), bounded Go worker pool over channels, `HMAC-SHA256` payload signing (`X-Webhook-Signature`), exponential backoff + jitter, Dead-Letter Queue (DLQ), and `POST /webhook-events/{id}/replay`.
4. **One-Command Demo & Race Suite (`client-demo/` + `Makefile`):** Self-contained `make test` (`go test -race -v ./...`) and `make demo`.

## Strict Architectural & Coding Rules

- **Go Idioms & Dependencies:** `go.mod` is the source of truth for the minimum Go version (≥ 1.22). Use stdlib `net/http` method+path routing (`"POST /transfers"`) and `log/slog` structured logging—never third-party routers or loggers. Explicit error wrapping (`fmt.Errorf("...: %w", err)`) and `errors.Is`. Do not use ORMs or heavy web frameworks—use `github.com/jackc/pgx/v5/pgxpool` directly with explicit SQL.
- **Concurrency Tools:** `golang.org/x/sync/errgroup` (Go-team maintained) is used only to orchestrate long-lived components in `cmd/api/main.go` (HTTP server + webhook engine under `signal.NotifyContext`: first failure or SIGINT/SIGTERM cancels the shared context, then `g.Wait()` before closing the pool). The webhook worker pool stays hand-built with channels + `sync.WaitGroup.Go`, and tests (including the 50-goroutine stress suite) use `wg.Go` so every failure is reported rather than only the first. `internal/go2ts` stays pure stdlib.
- **Money Safety:** Store and transmit money strictly as `int64` in smallest minor units (e.g., pence/cents) + 3-letter ISO 4217 currency code (`GBP`, `USD`, `EUR`, `JPY`). Use `github.com/shopspring/decimal` only for parsing/formatting decimal strings. Never use `float64` for money.
- **Idempotency & Fencing Tokens:**
  - `claimIdempotencyKey` uses `INSERT ... ON CONFLICT (key) DO UPDATE SET locked_until = EXCLUDED.locked_until, lease_version = idempotency_keys.lease_version + 1 WHERE status = 'IN_PROGRESS' AND locked_until <= NOW() RETURNING ...`.
  - `completeIdempotencyKey` runs inside `tx` with `UPDATE idempotency_keys SET status = 'COMPLETED', response_code = $2, response_body = $3 WHERE key = $1 AND lease_version = $4`. If `tag.RowsAffected() == 0`, return `ErrLeaseLost` so `defer tx.Rollback(ctx)` aborts the zombie worker.
- **Database & Port Isolation:**
  - `docker-compose.yml` runs `postgres:16-alpine` on host port **`5439:5432`** (never `5432`) with a `pg_isready` healthcheck.
  - All 6 tables (`accounts`, `transfers`, `ledger_entries`, `idempotency_keys`, `webhook_endpoints`, `webhook_events`) live inside schema **`ledger_demo`** (`SET search_path TO ledger_demo`).
  - HTTP API runs on port **`8088`**.
  - Integration tests use `github.com/testcontainers/testcontainers-go/modules/postgres` and `net/http/httptest` so `make test` needs zero manual setup.
- **Monorepo Layout:** Keep `/client-demo` minimal (`api.generated.ts`, `demo.ts`, `package.json` with `tsx` + `typescript` + `@types/node`, `tsconfig.json`)—no React or Turborepo overhead.

## Build Sequence

Follow the 5-milestone order strictly, writing table-driven unit tests (`t.Run`) and `-race` integration tests alongside each milestone:

1. Milestone 1: `go2ts` AST parser + `parser_test.go`
2. Milestone 2: `docker-compose.yml`, `migrations/001_init.sql`, and `internal/ledger/money.go`
3. Milestone 3: `internal/ledger` ACID transfer service, fencing-token idempotency, and `net/http` handlers
4. Milestone 4: `internal/webhook` `SKIP LOCKED` poller, worker pool, HMAC signing, backoff/DLQ, replay endpoint, and graceful shutdown (webhook engine joins the HTTP server in `main.go`'s `errgroup`)
5. Milestone 5: 50-goroutine `go test -race` stress suite, `client-demo/demo.ts`, and `Makefile`
