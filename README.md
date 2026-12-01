# Idempotent Payment Ledger, Transactional Outbox & `go2ts` AST Generator

A backend engineering monorepo built in **Go** and **PostgreSQL**, demonstrating how modern payment systems handle **concurrent money movement**, **idempotent network retries**, **transactional outbox event delivery**, and **automated Go-to-TypeScript contract generation**.

The idea is to produce a demo version of how something like Stripe works as a fun project to practice and demonstrate my understanding of Go and its real life applications.

---

## Architecture Overview

```mermaid
sequenceDiagram
    autonumber
    participant TS as TypeScript Client<br/>(uses go2ts types)
    participant API as Go Ledger API<br/>(net/http + pgx/v5)
    participant DB as PostgreSQL 16<br/>(schema: ledger_demo)
    participant Worker as Go Webhook Pool<br/>(SKIP LOCKED + HMAC)
    participant Merchant as Merchant Receiver<br/>(httptest / external)

    Note over TS,API: Build-time: `go2ts` parses Go AST -> api.generated.ts
    TS->>API: POST /transfers (Idempotency-Key: uuid)
    API->>DB: INSERT idempotency_keys ON CONFLICT (claim lease + lease_version)

    rect rgb(235, 245, 255)
        Note over API,DB: Single ACID Transaction (tx.Commit)
        API->>DB: SELECT accounts FOR UPDATE (sorted UUID order)
        API->>DB: UPDATE accounts balances (int64 minor units)
        API->>DB: INSERT 2 balanced ledger_entries (SUM = 0)
        API->>DB: INSERT webhook_events (PENDING outbox row)
        API->>DB: UPDATE idempotency_keys -> COMPLETED (WHERE lease_version = N)
    end

    API-->>TS: 200 OK (TransferResponse)

    loop Background Outbox Poller
        Worker->>DB: SELECT ... FOR UPDATE SKIP LOCKED
        Worker->>Merchant: POST /webhook (X-Webhook-Signature: sha256=...)
        alt 5xx / Timeout
            Merchant-->>Worker: 503 Service Unavailable
            Worker->>DB: Reschedule with Exponential Backoff + Jitter (or DLQ)
        else 200 OK
            Merchant-->>Worker: 200 OK
            Worker->>DB: UPDATE webhook_events -> DELIVERED
        end
    end
```

---

## Core Engineering Highlights

### 1. `go2ts` AST Struct-to-TypeScript Parser (`cmd/go2ts`, `internal/go2ts`)

- Built with **zero external dependencies** using Go's standard library (`go/parser`, `go/ast`, `reflect`).
- Parses multiple comma-separated Go DTO files (`internal/ledger/models.go,internal/webhook/models.go`) into a single `client-demo/api.generated.ts` contract.
- Supports primitives, slices (`T[]`), nullable pointers (`T | null`), `omitempty` (`?`), `uuid.UUID`/`time.Time`, and `json:"-"` exclusions.
- Completely decoupled from business packages can be installed directly via:
  ```bash
  go install github.com/jacobhtkh/go-fintech-demo/cmd/go2ts@latest
  ```

### 2. Idempotent Double-Entry Ledger (`internal/ledger`)

- **Zero Floating-Point Money:** All amounts are stored and transmitted as `int64` in the currency's smallest minor unit (e.g., pence/cents) paired with an ISO 4217 currency code (`GBP`, `USD`, `EUR`, `JPY`), using `shopspring/decimal` strictly at string-parsing boundaries.
- **Deadlock Prevention:** Account rows are locked via `SELECT ... FOR UPDATE` in **deterministic lexicographical UUID order** (`firstID < secondID`), eliminating circular deadlocks during simultaneous bidirectional transfers (`Alice ↔ Bob`).
- **Self-Healing Idempotency & Fencing Tokens:** Uses atomic `INSERT ... ON CONFLICT ... DO UPDATE` with a `locked_until` expiration lease and a monotonic **`lease_version` fencing token**. In-flight duplicate requests receive `409 Conflict` (`Retry-After: 2`); crashed workers can be safely reclaimed after lease expiry without zombie workers overwriting newer state (`RowsAffected() == 0` triggers automatic rollback).
- **Immutable Audit Trail:** Every settled transfer writes two balanced `ledger_entries` rows (`-Amount` and `+Amount`) summing to `0`, enforced alongside a database-level `CHECK (balance >= 0)` constraint.

### 3. Transactional Outbox & Webhook Retry Engine (`internal/webhook`)

- **Atomic Event Publishing:** `transfer.settled` events are inserted into `webhook_events` inside the **exact same `pgx.Tx`** as the ledger entries—guaranteeing settled transfers never lose their downstream notification.
- **Concurrent Worker Pool:** Uses `SELECT ... FOR UPDATE SKIP LOCKED` to claim due events safely across a bounded Go worker pool over channels.
- **Cryptographic Signing, Backoff & DLQ:** Signs payloads with `HMAC-SHA256` (`X-Webhook-Signature`), retries `5xx`/timeout failures using exponential backoff + random jitter, moves exhausted events to a **Dead-Letter Queue (`DEAD_LETTERED`)**, and exposes `POST /webhooks/{id}/replay` for manual recovery.

---

## Quick Start (One-Command Demo & Tests)

**Prerequisites:** Go 1.22+, Docker, and Node.js 20+.

### Run the Full End-to-End Live Demo (`make demo`)

Runs `go2ts` code generation, spins up an isolated PostgreSQL 16 container on port **`5439`** inside a dedicated **`ledger_demo`** schema (safe alongside any existing local Postgres instance), starts the Go API on port **`8088`**, executes the TypeScript client demo, and tears everything down cleanly on exit:

```bash
make demo
```

**Sample Output:**

```text
$ make demo
go run ./cmd/go2ts -in ./internal/ledger/models.go,./internal/webhook/models.go -out ./client-demo/api.generated.ts
docker compose up -d --wait
Starting Go Ledger + Webhook Worker on :8088...
Running TypeScript Client Demo...
Seeded Alice (£100.00 GBP) & Bob (£0.00 GBP)
Idempotency Test: Fired 5 duplicate requests with key=8f9b... -> 1 executed, 4 safely deduplicated (409/200)
Concurrency Stress Test: Fired 20 parallel £10.00 transfers -> 10 settled, 10 rejected (422 insufficient_funds)
Webhook Delivery: Attempt 1 (503) -> Attempt 2 (503) -> Attempt 3 (200 OK, HMAC verified)
Reconciliation Check: Alice (£0.00) + Bob (£100.00) == SUM(ledger_entries) [PASS]
Tearing down demo container and schema...
```

### Run Concurrent Race & Integration Tests (`make test`)

Uses `testcontainers-go` and `httptest.NewServer` to spin up ephemeral PostgreSQL containers and execute tests with Go's built-in race detector (`-race`):

```bash
make test
```

---

## Key Architectural Trade-Offs

| Decision                    | Choice Made                                             | Why                                                                                                                                                                                   |
| :-------------------------- | :------------------------------------------------------ | :------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **Locking Strategy**        | Pessimistic (`SELECT ... FOR UPDATE`) with sorted UUIDs | High-contention wallet rows suffer heavy retry storms under optimistic locking (`version` retries). Deterministic row locking queues competing transfers cleanly with zero deadlocks. |
| **Database Access**         | `pgx/v5` with explicit SQL (no ORM)                     | ORMs obscure lock acquisition order and transaction boundaries. Explicit SQL makes `FOR UPDATE`, `SKIP LOCKED`, and `ON CONFLICT` transparent and auditable.                          |
| **Webhook Publishing**      | PostgreSQL Transactional Outbox (`SKIP LOCKED`)         | Avoids dual-write inconsistencies between PostgreSQL and an external message broker while keeping external HTTP latency completely outside database transactions.                     |
| **Schema & Port Isolation** | Host port `5439` + `ledger_demo` schema                 | Ensures `make demo` runs safely out-of-the-box without colliding with existing local PostgreSQL services on `5432` or `public` tables.                                                |

---

## Production CI/CD Integration (Multi-Repo Workflow)

While this portfolio repository uses a monorepo layout so reviewers can run `make demo` with a single command, in a multi-repo production setup `go2ts` integrates directly into GitHub Actions to update a client (e.g frontend, backend server) repo using it:

1. **Contract Sync Trigger:** Merging a PR that modifies `**/models.go` in the Go backend repository triggers a workflow running `go2ts`.
2. **Automated Cross-Repo PR:** The workflow opens an automated Pull Request in the TypeScript client repository updating `src/types/api.generated.ts` (or publishes a versioned package to GitHub Packages).
3. **Compile-Time Breaking-Change Gate:** The frontend repository's CI immediately runs `tsc --noEmit` against the PR—catching any renamed, removed, or incompatible API fields at compile time before deployment.

---

## Repository Structure

```text
go-fintech-demo/
├── cmd/
│   ├── api/                 # HTTP server, outbox worker pool & graceful shutdown
│   └── go2ts/               # Standalone CLI entrypoint for Go -> TypeScript AST generator
├── internal/
│   ├── go2ts/               # Pure stdlib AST parser & table-driven unit tests
│   ├── ledger/              # ACID transfer service, fencing-token idempotency, minor-unit math
│   └── webhook/             # SKIP LOCKED poller, worker pool, HMAC signing, backoff & DLQ
├── migrations/
│   └── 001_init.sql         # Isolated `ledger_demo` schema & 5 core tables
├── client-demo/
│   ├── api.generated.ts     # Generated by `go2ts`
│   ├── demo.ts              # End-to-end TypeScript client verification script
│   └── package.json
├── docker-compose.yml       # PostgreSQL 16 (port 5439) with healthcheck
├── Makefile                 # `make generate`, `make test`, `make demo`
├── CLAUDE.md                # Architectural context & coding conventions
└── README.md                # System overview, trade-offs & walkthrough
```
