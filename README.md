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
        API->>DB: INSERT transfers row + 2 balanced ledger_entries (SUM = 0)
        API->>DB: INSERT webhook_events (PENDING outbox row)
        API->>DB: UPDATE idempotency_keys -> COMPLETED (WHERE lease_version = N)
    end

    API-->>TS: 201 Created (Transfer)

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
- Parses multiple comma-separated Go DTO files (`internal/httpapi/models.go,internal/ledger/models.go,internal/webhook/models.go`) into a single `client-demo/api.generated.ts` contract.
- Supports primitives, slices (`T[]`), nullable pointers (`T | null`), `omitempty` (`?`), `uuid.UUID`/`time.Time`, and `json:"-"` exclusions.
- Completely decoupled from business packages can be installed directly via:
  ```bash
  go install github.com/jacobhtkh/go-fintech-demo/cmd/go2ts@latest
  ```

#### Design Trade-Off: Parsing Source Text vs. Importing Packages

`go2ts` reads DTO files as **source text** via `go/parser` (building an AST) rather than importing the packages and inspecting compiled types with `reflect`. To the parser, `ID uuid.UUID` is just a `SelectorExpr` (`uuid` + `.` + `UUID`)—it never loads the `uuid` module.

| ✅ Benefits                                                                                    | ⚠️ Limitations                                                                                                           |
| :--------------------------------------------------------------------------------------------- | :----------------------------------------------------------------------------------------------------------------------- |
| Pure stdlib—zero dependency on `internal/ledger`, `uuid`, or any other package being generated | No real type information: `uuid.UUID` / `time.Time` → `string` are explicit **name-matching rules**, not type resolution |
| Works on any syntactically valid Go file without compiling it (or its dependencies)            | Type aliases (`type ID = uuid.UUID`) and named types need their own rules                                                |
| Installable via `go install` and reusable across any project, not just this repo               | Types declared in files that aren't passed via `-in` are not followed                                                    |
| Fast and deterministic: no build step, no network, alphabetical output yields stable diffs     | `int64` → `number` is exact only up to 2⁵³ (≈ £90 trillion in pence)—ample for balances, but a known boundary            |

Heavier tools (e.g. `tygo`) resolve full type information via `golang.org/x/tools/go/packages`; for a fixed set of DTO files, the stdlib-only approach keeps the generator dependency-free and trivially extractable.

### 2. Idempotent Double-Entry Ledger (`internal/ledger`)

- **Zero Floating-Point Money:** All amounts are stored and transmitted as `int64` in the currency's smallest minor unit (e.g., pence/cents) paired with an ISO 4217 currency code (`GBP`, `USD`, `EUR`, `JPY`), using `shopspring/decimal` strictly at string-parsing boundaries.
- **Deadlock Prevention:** Account rows are locked via `SELECT ... FOR UPDATE` in **deterministic lexicographical UUID order** (`firstID < secondID`), eliminating circular deadlocks during simultaneous bidirectional transfers (`Alice ↔ Bob`).
- **Self-Healing Idempotency & Fencing Tokens:** Uses atomic `INSERT ... ON CONFLICT ... DO UPDATE` with a `locked_until` expiration lease and a monotonic **`lease_version` fencing token**. In-flight duplicate requests receive `409 idempotency_conflict` (`Retry-After: 1`); crashed workers can be safely reclaimed after lease expiry without zombie workers overwriting newer state (`RowsAffected() == 0` triggers automatic rollback).
- **Immutable Audit Trail:** Every settled transfer writes one `transfers` header row and two balanced `ledger_entries` rows (`-Amount` and `+Amount`) summing to `0`, enforced alongside a database-level `CHECK (balance >= 0)` constraint.

### 3. Transactional Outbox & Webhook Retry Engine (`internal/webhook`)

- **Atomic Event Publishing:** `transfer.settled` events are inserted into `webhook_events` inside the **exact same `pgx.Tx`** as the ledger entries—guaranteeing settled transfers never lose their downstream notification.
- **Concurrent Worker Pool:** Uses `SELECT ... FOR UPDATE SKIP LOCKED` to claim due events safely across a bounded Go worker pool over channels.
- **Cryptographic Signing, Backoff & DLQ:** Signs payloads with `HMAC-SHA256` (`X-Webhook-Signature`), retries any non-`2xx` reply, timeout, or connection error using exponential backoff + random jitter, moves exhausted events to a **Dead-Letter Queue (`DEAD_LETTERED`)**, and exposes `POST /webhook-events/{id}/replay` for manual recovery.
- **No Transaction Held During HTTP:** One statement claims a batch (`attempts + 1`, `next_attempt_at` pushed forward as a visibility timeout) and commits; workers then deliver with no locks held. `attempts` doubles as a fencing token, so a worker whose claim expired can never overwrite a newer result.
- **Graceful Shutdown:** The engine joins the HTTP server in `main.go`'s `errgroup`. On `SIGINT`/`SIGTERM` it stops claiming, lets each worker finish its current delivery, and only then is the connection pool closed.

---

## Quick Start (One-Command Demo & Tests)

### Prerequisites

| Tool                 | Version                                               | Check                    |
| :------------------- | :---------------------------------------------------- | :----------------------- |
| Go                   | 1.22+ (tested on 1.27)                                | `go version`             |
| Node.js              | 24+ (tested on 24.5)                                  | `node --version`         |
| Docker + Compose v2+ | Docker Desktop **running**                            | `docker compose version` |
| make + bash          | any make (macOS ships 3.81: `xcode-select --install`) | `make --version`         |

Ports **`5439`** (PostgreSQL) and **`8088`** (API) must be free.

### Installing Docker

`make demo` (via `docker compose`) and `make test` (via testcontainers) both need a running Docker engine. Docker Desktop bundles the engine and the `docker compose` plugin (v2+; the legacy standalone `docker-compose` v1 is not supported).

| Platform | Install                                                                                                                                                     | Then                                                                                                                    |
| :------- | :---------------------------------------------------------------------------------------------------------------------------------------------------------- | :---------------------------------------------------------------------------------------------------------------------- |
| macOS    | `brew install --cask docker` or download [Docker Desktop for Mac](https://docs.docker.com/desktop/setup/install/mac-install/) (pick Apple Silicon or Intel) | Open **Docker.app** once to finish setup; wait for the whale icon in the menu bar to show "running".                    |
| Windows  | `winget install Docker.DockerDesktop` or download [Docker Desktop for Windows](https://docs.docker.com/desktop/setup/install/windows-install/)              | Choose the **WSL2 backend** during setup, then in **Settings → Resources → WSL integration** enable your Ubuntu distro. |
| Linux    | Install [Docker Engine](https://docs.docker.com/engine/install/) + the `docker-compose-plugin` package (Docker Desktop is optional)                         | Add yourself to the `docker` group (`sudo usermod -aG docker $USER`) and log out/in so Docker runs without `sudo`.      |

Verify with:

```bash
docker info              # should print server details, not "Cannot connect to the Docker daemon"
docker compose version   # should print v2.x or later
```

> **Licensing:** Docker Desktop is free for personal use, education, and small businesses; larger organisations need a paid subscription. Lightweight alternatives such as [OrbStack](https://orbstack.dev) (macOS) or [Colima](https://github.com/abiosoft/colima) also work, though testcontainers may need `DOCKER_HOST` pointed at their socket.

**Using [asdf](https://asdf-vm.com)?** Tested versions are pinned in `.tool-versions`:

```bash
asdf plugin add golang
asdf plugin add nodejs
asdf install
```

### Windows Users

The `Makefile` targets POSIX shells (macOS/Linux). Windows doesn't include `make`, and even with `make` installed, the recipes use bash features (`trap`, background `&` jobs, `/dev/tcp` port checks) that `cmd.exe` and PowerShell don't support.

| Option                                                               | Status         | Why                                                                                                                                                                                                                                                       |
| :------------------------------------------------------------------- | :------------- | :-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **[WSL2](https://learn.microsoft.com/windows/wsl/install)** (Ubuntu) | ✅ Recommended | A real Linux environment, so every command in this README works unchanged. Enable Docker Desktop's **WSL integration** and Docker, `docker compose`, and testcontainers all work inside WSL. Matches the Linux environment Go backends run in production. |
| Git Bash + `make` (`choco install make` / `scoop install make`)      | ⚠️ Partial     | Git Bash provides a POSIX shell, so simple targets (`make generate`, `make test`) work. Process cleanup in `make demo` (`trap`, background jobs) can be unreliable on Windows.                                                                            |
| Native PowerShell / `cmd.exe` + `make`                               | ❌ Unsupported | The recipes would need Windows-specific branches.                                                                                                                                                                                                         |
| Run the underlying commands manually                                 | ✅ Works       | Go, Docker, and Node all run natively on Windows. You lose the `make` shortcuts but can run e.g. `go run ./cmd/go2ts ...` and `go test ./...` directly (see `Makefile` for each target's commands).                                                       |

> **Why WSL2 matters for `make test`:** Go's race detector (`go test -race`) requires **cgo**, which needs a C compiler. On Linux/WSL2 that's a single `sudo apt install build-essential`; on native Windows it requires installing and configuring MinGW-w64 and setting `CGO_ENABLED=1`. Without it, `-race` fails to build—one more reason to use WSL2.

### Setup

```bash
git clone https://github.com/jacobhtkh/go-fintech-demo.git
cd go-fintech-demo
```

### Run the Full End-to-End Live Demo (`make demo`)

```bash
make demo
```

One command, in order:

1. Regenerates `client-demo/api.generated.ts` with `go2ts`.
2. Recreates the compose PostgreSQL 16 container on port **`5439`** (data lives in RAM, so every run starts empty and re-runs the migration into the **`ledger_demo`** schema). `docker compose down` only touches this project's containers.
3. Installs the client with `npm ci`, builds the API, and starts it on **`127.0.0.1:8088`** with a **random API key generated for this run** (never written to disk). Logs go to `bin/demo-api.log`.
4. Runs `client-demo/demo.ts`, which exits non-zero on the first unexpected response.
5. Checks in SQL that every account balance equals `SUM(ledger_entries)`.
6. Always stops the API gracefully and tears down the container, even if a step fails or you press Ctrl+C.

It refuses to start if port 8088 is already in use (for example, your own `go run ./cmd/api`).

**Sample Output:**

```text
$ make demo
go run ./cmd/go2ts -in ./internal/httpapi/models.go,./internal/ledger/models.go,./internal/webhook/models.go -out ./client-demo/api.generated.ts
INFO generated TypeScript out=./client-demo/api.generated.ts structs=12 types=3
 ✔ Container go-fintech-demo-postgres-1 Healthy
Starting Go Ledger + Webhook Worker on :8088 (logs: bin/demo-api.log)...
Running TypeScript Client Demo...
Auth Check: request without API key -> 401 unauthorized
Seeded Alice (£100.00 GBP) & Bob (£0.00 GBP)
Webhook Registered: http://127.0.0.1:62366/webhooks (signing secret received once)
Idempotency Test: Fired 5 duplicate requests with key=d9625d6a... -> 1 executed, 4 replayed (same transfer_id)
Key Reuse Check: same key, different amount -> 422 idempotency_key_reused
Concurrency Stress Test: Fired 20 parallel £10.00 transfers -> 7 settled, 13 rejected (422 insufficient_funds)
Balance Check: Alice £5.00 + Bob £95.00 = £100.00, same as the starting £100.00
Webhook Delivery: Attempt 1 (503) -> Attempt 2 (503) -> Attempt 3 (200 OK, HMAC verified)
Webhook Summary: 8/8 transfer.settled events delivered, every attempt HMAC verified
Reconciliation Check: every balance == SUM(ledger_entries) [PASS]
Tearing down demo container...
```

What each line proves:

| Line                       | Proves                                                                                                                                                                                      |
| :------------------------- | :------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Auth Check                 | Every route requires the API key.                                                                                                                                                           |
| Idempotency Test           | Five simultaneous requests with one `Idempotency-Key` move money once; the duplicates get the original response back (`Idempotent-Replayed: true`) after waiting out `409` + `Retry-After`. |
| Key Reuse Check            | A key can't be reused for a different request.                                                                                                                                              |
| Concurrency Stress Test    | Row locks serialise competing payments: £75 left buys exactly seven £10 payments, never an overdraft.                                                                                       |
| Balance / Reconciliation   | Money is only moved, never created or lost, checked through the API and directly in SQL.                                                                                                    |
| Webhook Delivery / Summary | Each committed transfer produced exactly one outbox event, retried with backoff after `503s`, and every attempt carried a valid HMAC signature.                                             |

### Run Concurrent Race & Integration Tests (`make test`)

Uses `testcontainers-go` and `httptest.NewServer` to spin up ephemeral PostgreSQL containers and execute tests with Go's built-in race detector (`-race`):

```bash
make test
```

The suite includes three 50-goroutine stress tests (`internal/ledger/stress_test.go`), each released at the same instant:

| Scenario                                         | Must hold                                                                             |
| :----------------------------------------------- | :------------------------------------------------------------------------------------ |
| 50 × £10 transfers against a £100 balance        | Exactly 10 succeed, 40 get `insufficient_funds`; the balance ends at £0, never below. |
| 25 transfers A→B and 25 B→A at once              | All 50 succeed: sorted-UUID lock order means no deadlock (`40P01`).                   |
| 50 identical requests with one `Idempotency-Key` | Exactly one transfer row; every other attempt is a byte-identical replay or a `409`.  |

### Regenerate TypeScript Types (`make generate`)

After editing any `models.go` DTO, regenerate the client contract:

```bash
make generate
```

### Run the API on Its Own (`go run ./cmd/api`)

The API needs two settings and refuses to start without them. For local development they come from a gitignored `.env` file; real environment variables always take precedence over it.

```bash
cp .env.example .env                      # DATABASE_URL already points at the compose Postgres
# set LEDGER_API_KEY in .env, e.g. to the output of: openssl rand -hex 32
docker compose up -d --wait
go run ./cmd/api                          # listens on 127.0.0.1:8088; Ctrl+C shuts down gracefully
```

```bash
curl -i -H "Authorization: Bearer $YOUR_KEY" \
     -d '{"owner_name":"Alice","currency":"GBP","initial_balance":10000}' \
     http://127.0.0.1:8088/accounts
```

Every response carries an `X-Request-ID` header (yours if you send a valid one, otherwise a generated UUID), and every log line for that request includes it as `request_id`.

To run the TypeScript demo against this API (it uses the same key from your `.env`):

```bash
cd client-demo && npm ci && npx tsx --env-file=../.env demo.ts
```

### Troubleshooting

| Symptom                                                | Fix                                                                        |
| :----------------------------------------------------- | :------------------------------------------------------------------------- |
| `Cannot connect to the Docker daemon`                  | Start Docker Desktop (`make test` and `make demo` both need it).           |
| `Port 8088 is in use (is your own API running?)`       | `make demo` found something on 8088: stop your own API (Ctrl+C) and retry. |
| `API failed to start:` during `make demo`              | The API's log is printed below the message (also in `bin/demo-api.log`).   |
| `fetch failed … ECONNREFUSED 127.0.0.1:8088`           | Running `demo.ts` by hand: start the API first (`go run ./cmd/api`).       |
| `port is already allocated` (`5439`/`8088`)            | Find the process with `lsof -i :5439` (or `:8088`) and stop it.            |
| `go: go.mod requires go >= 1.22`                       | Upgrade Go (`brew upgrade go`, or `asdf install` if using asdf).           |
| `docker-compose: command not found` / `--wait` unknown | Use the `docker compose` plugin (v2+, bundled with Docker Desktop).        |

---

## Key Architectural Trade-Offs

| Decision                    | Choice Made                                             | Why                                                                                                                                                                                                                                                                                                                                                                            |
| :-------------------------- | :------------------------------------------------------ | :----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Locking Strategy**        | Pessimistic (`SELECT ... FOR UPDATE`) with sorted UUIDs | High-contention wallet rows suffer heavy retry storms under optimistic locking (`version` retries). Deterministic row locking queues competing transfers cleanly with zero deadlocks.                                                                                                                                                                                          |
| **Database Access**         | `pgx/v5` with explicit SQL (no ORM)                     | ORMs obscure lock acquisition order and transaction boundaries. Explicit SQL makes `FOR UPDATE`, `SKIP LOCKED`, and `ON CONFLICT` transparent and auditable.                                                                                                                                                                                                                   |
| **Webhook Publishing**      | PostgreSQL Transactional Outbox (`SKIP LOCKED`)         | Avoids dual-write inconsistencies between PostgreSQL and an external message broker while keeping external HTTP latency completely outside database transactions.                                                                                                                                                                                                              |
| **Schema & Port Isolation** | Host port `5439` + `ledger_demo` schema                 | Ensures `make demo` runs safely out-of-the-box without colliding with existing local PostgreSQL services on `5432` or `public` tables.                                                                                                                                                                                                                                         |
| **Account Funding**         | One `FUNDING` system account per currency               | Initial balances are real transfers from a system account (allowed to go negative), so every balance equals `SUM(ledger_entries)` and each currency's balances sum to `0`. **Cost:** every funded account creation locks that one row, so funding is serialised per currency. Fine for a demo; at high volume, shard funding across several accounts per currency or batch it. |

---

## Client Retry Contract: Handling Unknown Outcomes

Every `POST /transfers` requires an `Idempotency-Key`. What the client should do next depends on the response:

| Response                                                                | Meaning                                                                                   | Client action                                                                                                                                              |
| :---------------------------------------------------------------------- | :---------------------------------------------------------------------------------------- | :--------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `201 Created`                                                           | Settled.                                                                                  | Done. A retry with the same key returns the identical body plus `Idempotent-Replayed: true`.                                                               |
| `404 account_not_found`, `422 insufficient_funds` / `currency_mismatch` | A definitive "no". Nothing moved, and the rejection is saved under the key.               | Don't retry with this key: it replays the same rejection. Once the cause is fixed (e.g. the account is topped up), start a **new** payment with a new key. |
| `400 invalid_request`, `422 idempotency_key_reused`                     | Rejected before running. Nothing moved, nothing saved.                                    | Fix the request. `key_reused` means the key already belongs to a _different_ request.                                                                      |
| `409 idempotency_conflict`                                              | A request with this key is still running.                                                 | Wait `Retry-After` seconds, then retry with the **same** key.                                                                                              |
| `503 service_unavailable`                                               | An account row stayed locked longer than `lock_timeout` (5s). Rolled back, nothing moved. | Wait `Retry-After` seconds, then retry with the **same** key.                                                                                              |
| Other `5xx`, timeout, or dropped connection                             | **Unknown outcome.** The transfer may or may not have committed.                          | Retry with the **same** key. If it committed, you get the original `201` replayed; if it didn't, it runs exactly once.                                     |

**Why "unknown" is possible.** The money movement and the saved `201` response commit in one transaction, but a failure can still happen _after_ that commit: the request's 15s timeout firing as the response is written, the connection dropping, or the server being killed. The client then sees an error even though the money moved. Server-side, this is safe. Releasing the key only affects keys still `IN_PROGRESS`, so a committed key stays `COMPLETED`, and the same-key retry replays the `201`.

**The one thing a client must never do** after an unknown outcome is retry with a **new** key. That makes it a new payment, so a transfer that already committed would be paid twice. This is why Stripe's SDKs generate the key once per logical payment and reuse it for every automatic retry.

**Why 5xx responses aren't saved under the key.** Stripe saves some 500s because a request may already have called external systems (card networks, banks), which can't be rolled back. Here, everything a transfer does happens inside one PostgreSQL transaction, so any failure before commit rolls back completely and the key is released for a clean retry.

**Asynchronous confirmation.** The `transfer.settled` webhook is written to the outbox inside the same transaction as the ledger entries. It exists if and only if the transfer committed, so a merchant that never retries still learns the true outcome.

**Timeouts are nested so a stuck request can't outlive its lease:**

```text
lock_timeout 5s < statement_timeout 10s < request timeout 15s (+2s key release) < shutdown drain 20s < idempotency lease 30s
```

On `SIGINT`/`SIGTERM` the server stops accepting connections and waits for in-flight requests to finish before closing the database pool, so a rolling deploy doesn't cut transfers off mid-transaction.

**In production this would be layered further:**

- a lookup endpoint (e.g. `GET /transfers?idempotency_key=…`) so a client can check an outcome without retrying
- a unique client reference per order, enforced by the database
- daily reconciliation of ledger balances against bank settlement files

---

## Receiving Webhooks: Merchant Guide

### 1. Register an Endpoint

```bash
curl -s -H "Authorization: Bearer $YOUR_KEY" \
     -d '{"url":"https://shop.example/hooks","event_types":["transfer.settled"]}' \
     http://127.0.0.1:8088/webhooks
```

The `201` response contains a 64-character hex `secret`. **It is shown only once**: store it now. The server generates it with `crypto/rand`; clients cannot choose their own. Plain `http://` URLs are accepted so the local demo can use a receiver on `localhost`; a production deployment would require `https://`.

### 2. What Each Delivery Looks Like

```http
POST /hooks HTTP/1.1
Content-Type: application/json
X-Webhook-Timestamp: 1766800000
X-Webhook-Signature: sha256=5f1c…
X-Webhook-Delivery-ID: a245bfa5-a8ec-42fd-a383-90ab645f8e42

{"id":"0b6e…","type":"transfer.settled","created_at":"…","data":{"transfer_id":"…","from_account_id":"…","to_account_id":"…","amount":250,"currency":"GBP","reference":null,"created_at":"…"}}
```

| Header                  | Meaning                                                                        |
| :---------------------- | :----------------------------------------------------------------------------- |
| `X-Webhook-Timestamp`   | Unix seconds when this attempt was signed (every retry is signed afresh).      |
| `X-Webhook-Signature`   | `sha256=` + hex `HMAC-SHA256(secret, timestamp + "." + raw body)`.             |
| `X-Webhook-Delivery-ID` | This delivery's ID (one per event per endpoint). Quote it to request a replay. |

### 3. Verify Before Trusting

1. Reject the request if the timestamp is more than **5 minutes** from your clock, in either direction (stops replays of captured requests).
2. Recompute the HMAC over the **raw body bytes** (before any JSON parsing) and compare in **constant time**.
3. Reply `2xx` only after you have stored the event. Reply `4xx` to a bad signature.

```ts
import { createHmac, timingSafeEqual } from 'node:crypto';

function verify(
  secret: string,
  timestamp: string,
  signature: string,
  rawBody: string,
): boolean {
  if (Math.abs(Date.now() / 1000 - Number(timestamp)) > 300) return false;
  const expected =
    'sha256=' +
    createHmac('sha256', secret)
      .update(`${timestamp}.${rawBody}`)
      .digest('hex');
  return (
    expected.length === signature.length &&
    timingSafeEqual(Buffer.from(expected), Buffer.from(signature))
  );
}
```

Go receivers can call `webhook.Verify(secret, timestampHeader, signatureHeader, body, time.Now())` directly.

### 4. Delivery Guarantees

- **At-least-once.** A delivery can arrive more than once (e.g. your `200` was lost in transit, or an operator replayed it). De-duplicate on the payload's `id`.
- **Retries.** Any non-`2xx` reply, timeout (10 s), or connection error is retried with exponential backoff and jitter (roughly 1 s, 2 s, 4 s …, capped at 10 min). Redirects are not followed.
- **Dead-letter queue.** After 8 failed attempts the event becomes `DEAD_LETTERED`, with the last failure saved in `last_error`.
- **Replay.** `POST /webhook-events/{delivery_id}/replay` puts a dead-lettered or delivered event back in the queue, due now, with a fresh retry budget. Replaying an event that is already pending changes nothing and returns its current schedule. An unknown ID gets `404 webhook_event_not_found`.
- **Ordering is not guaranteed.** Use `data.created_at` if order matters to you.

---

## Future Work: Cross-Currency (FX) Transfers

Transfers currently require both accounts to share a currency; mismatches are rejected with `422 currency_mismatch`. This is a deliberate scope decision—the core focuses on getting single-currency locking, idempotency, outbox delivery, and reconciliation fully correct first. Supporting FX would require:

**1. Per-currency double-entry via house FX accounts.** Amounts in different currencies can't be summed, so a GBP → USD transfer writes **four** entries through platform-owned FX accounts, and each currency balances to zero independently:

| Account           | Amount | Currency |
| :---------------- | -----: | :------- |
| Alice             |  -1000 | GBP      |
| FX_GBP (platform) |  +1000 | GBP      |
| FX_USD (platform) |  -1270 | USD      |
| Bob               |  +1270 | USD      |

Reconciliation becomes `SUM(amount) GROUP BY currency = 0`.

**2. Locked quotes.** Rates move, so the client first requests a short-lived quote, then executes against it:

```text
POST /fx/quotes   { "from": "GBP", "to": "USD", "amount": 1000 }
  → { "quote_id": "…", "rate": "1.2700", "target_amount": 1270, "expires_at": "…+30s" }

POST /transfers   { …, "quote_id": "…" }   → 422 quote_expired if past expires_at
```

A retried transfer (same `Idempotency-Key`) must reuse the same quote, never re-price.

**3. Exact rate arithmetic and explicit rounding.** Rates are stored as decimal strings (never `float64`) and applied with `shopspring/decimal`. Converting between currencies with different minor units (e.g. GBP has 2, JPY has 0) produces fractions that must be rounded with a documented mode (e.g. banker's rounding), with the remainder retained by the platform—every pair covered by table-driven tests.

**4. Lock ordering across four rows.** Customer and house FX account rows are all locked via `SELECT ... FOR UPDATE` in sorted UUID order, preserving the existing deadlock-free guarantee.

---

## Future Work: Multi-Tenancy (Multiple Merchants)

The demo is deliberately **single-tenant**: one operator owns every account and webhook endpoint, and the whole API shares a single API key. Every `transfer.settled` event is delivered to every active endpoint subscribed to it. Serving many merchants from one deployment would require:

**1. A `merchants` table and ownership columns.** `accounts`, `webhook_endpoints`, and `transfers` gain `merchant_id UUID NOT NULL REFERENCES merchants (id)`, so every row has exactly one owner.

**2. Tenant-scoped event routing (a security requirement, not a feature).** Events must go only to endpoints owned by the merchant whose accounts were involved, otherwise merchant X receives merchant Y's transfers:

```sql
SELECT id, url, secret FROM webhook_endpoints
WHERE merchant_id = $1 AND active AND 'transfer.settled' = ANY (event_types);
```

**3. Authentication and per-merchant idempotency.** Each merchant authenticates with its own API keys, and every query is filtered by the caller's `merchant_id`. Idempotency keys become unique per merchant—`PRIMARY KEY (merchant_id, key)`—so two merchants using the same key (e.g. `order-123`) never collide.

**4. Indexes driven by the new queries.** With thousands of tenants, lookups such as active endpoints per merchant need supporting indexes (e.g. `CREATE INDEX ON webhook_endpoints (merchant_id) WHERE active`), added alongside the queries that need them.

**5. Fair delivery across merchants.** All tenants share one webhook worker pool, so one merchant whose endpoint is slow or down could tie up every worker (a noisy neighbour). Fixes include a per-endpoint concurrency limit, claiming due events round-robin by endpoint, and a circuit breaker that pauses an endpoint after repeated failures.

---

## Future Work: Webhook Secret Encryption (KMS)

Webhook signatures use **HMAC-SHA256** (as Stripe, GitHub, and Shopify do), which is symmetric: the server needs the plaintext secret every time it signs a delivery, so secrets cannot be hashed like passwords. In the demo, `webhook_endpoints.secret` is stored as plaintext. It is never serialised to JSON (`json:"-"`) and is returned only once, in the create response. That is acceptable for a local, throwaway database, but in production a database leak (backup, replica, SQL injection) would let an attacker forge webhooks to every merchant. The production design:

**1. Store only ciphertext, encrypted by a KMS key.** The master key never leaves the KMS (AWS KMS, GCP KMS, Vault Transit):

```sql
secret_ciphertext BYTEA NOT NULL,  -- replaces `secret`
kms_key_id        TEXT  NOT NULL   -- key/version that encrypted it, for rotation
```

```text
Create endpoint:  generate 32 random bytes → KMS.Encrypt → store ciphertext → return plaintext once
Deliver event:    load ciphertext → KMS.Decrypt (cached) → HMAC-SHA256(secret, timestamp + "." + body)
```

A 32-byte secret is small enough to encrypt directly with the KMS; larger data would use envelope encryption (a KMS-encrypted data key).

**2. Least-privilege, audited decryption.** Only the delivery workers' service identity may call `Decrypt`, and every call is logged by the KMS.

**3. Short-lived in-memory cache.** Decrypted secrets are cached per endpoint for a few minutes, so deliveries don't pay KMS latency and cost on every request or stop entirely during a brief KMS outage.

**4. Key rotation without downtime.** The master key rotates inside the KMS. Old ciphertexts still decrypt via their recorded `kms_key_id`, and a background job re-encrypts them under the new version.

**5. A pluggable seam in Go.** The webhook engine would depend on a small interface rather than a vendor SDK, with a no-op implementation for local development and tests:

```go
type SecretCipher interface {
    Encrypt(ctx context.Context, plaintext []byte) ([]byte, error)
    Decrypt(ctx context.Context, ciphertext []byte) ([]byte, error)
}
```

An alternative is to keep secrets entirely in a secrets manager (Vault, AWS Secrets Manager) and store only a reference (`secret_ref`) in the table. Providers with very large numbers of less-trusted receivers sometimes avoid shared secrets altogether by signing with an **asymmetric** key (Ed25519, as Discord does), so receivers hold only a public key and have nothing to leak.

---

## Future Work: Authentication (Per-Merchant API Keys)

The demo protects the API with a **single static API key**: the server reads `LEDGER_API_KEY` from the environment (refusing to start if it is empty), every request must send `Authorization: Bearer <key>`, and the header is compared in constant time (`crypto/subtle`). Missing or wrong keys get `401 unauthorized` with a deliberately generic message. `make demo` generates a fresh random key per run, so no secret is written to disk. For manual runs the key lives in a gitignored `.env`; the committed `.env.example` leaves it blank, so a fresh checkout fails closed. The server listens on `127.0.0.1` only. That is enough for a single-tenant demo, but production needs:

**1. Hashed, per-merchant secret keys (Stripe-style).** Keys are issued per merchant, shown **once** at creation, and only a hash is stored:

```sql
CREATE TABLE api_keys (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id UUID        NOT NULL REFERENCES merchants (id),
    prefix      TEXT        NOT NULL UNIQUE,  -- e.g. "sk_live_ab12": safe to show in dashboards and logs
    key_hash    BYTEA       NOT NULL,         -- SHA-256 of the full key; the key itself is never stored
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ                   -- revoke without deleting, for audit
);
```

A fast hash (SHA-256) is appropriate here, unlike passwords: keys are 32 random bytes, so they cannot be guessed or brute-forced, and every request stays cheap to authenticate.

**2. Middleware supplies the trusted caller identity.** Authentication resolves the key to a `merchant_id` and attaches it to the request context. Handlers scope every query with it (`WHERE id = $1 AND merchant_id = $2`) and never accept a merchant ID from the URL or body, which prevents IDOR-style access to other merchants' data. Resources owned by someone else return `404`, not `403`, so their existence isn't revealed.

**3. Rotation and revocation.** Merchants can hold two active keys during rotation, revoke a leaked key instantly (`revoked_at`), and see each key's prefix and last-used time.

**Why not JWTs?** Short-lived signed tokens suit user-facing apps and delegated third-party access (OAuth). For server-to-server payment APIs, long-lived secret keys over TLS are the industry norm (Stripe, Adyen), optionally strengthened with request signing (HMAC over method, path, body, and timestamp) or mutual TLS for bank-grade integrations.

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
│   ├── httpapi/             # Shared error contract (ErrorCode, ErrorResponse) & JSON helpers
│   ├── ledger/              # ACID transfer service, fencing-token idempotency, minor-unit math
│   ├── testdb/              # Shared testcontainers Postgres for integration tests
│   └── webhook/             # SKIP LOCKED poller, worker pool, HMAC signing, backoff & DLQ
├── migrations/
│   └── 001_init.sql         # Isolated `ledger_demo` schema & 6 core tables
├── client-demo/
│   ├── api.generated.ts     # Generated by `go2ts`
│   ├── demo.ts              # End-to-end TypeScript client + HMAC-verifying webhook receiver
│   ├── package.json         # tsx + typescript (+ @types/node), exact versions
│   └── tsconfig.json        # strict type checking (`npm run typecheck`)
├── .env.example             # Template for local settings (copy to gitignored .env)
├── .tool-versions           # Pinned Go & Node versions for asdf users
├── docker-compose.yml       # PostgreSQL 16 (port 5439) with healthcheck
├── Makefile                 # `make generate`, `make test`, `make demo`
├── CLAUDE.md                # Architectural context & coding conventions
└── README.md                # System overview, trade-offs & walkthrough
```
