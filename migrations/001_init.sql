-- 001_init.sql: schema and tables for the go-fintech-demo ledger.
-- Runs once against an empty database (docker-entrypoint-initdb.d locally,
-- testcontainers in tests). All-or-nothing: one transaction.

BEGIN;

CREATE SCHEMA IF NOT EXISTS ledger_demo;
SET LOCAL search_path TO ledger_demo; -- unqualified names below go into ledger_demo

-- One wallet per row, in exactly one currency.
-- Money is BIGINT minor units (pence/cents), never a float.
-- type: CUSTOMER wallets can never go negative. A FUNDING account (one per
-- currency) represents money entering from outside the ledger, so it goes
-- negative as customers are funded; per currency, all balances sum to zero.
CREATE TABLE accounts (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    type       TEXT        NOT NULL DEFAULT 'CUSTOMER' CHECK (type IN ('CUSTOMER', 'FUNDING')),
    owner_name TEXT        NOT NULL CHECK (owner_name <> ''),
    currency   TEXT        NOT NULL CHECK (currency IN ('GBP', 'USD', 'EUR', 'JPY')),
    balance    BIGINT      NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT accounts_no_overdraft CHECK (balance >= 0 OR type = 'FUNDING')
);

-- Exactly one funding account per currency, found by Go via this index.
CREATE UNIQUE INDEX accounts_one_funding_per_currency ON accounts (currency) WHERE type = 'FUNDING';

INSERT INTO accounts (type, owner_name, currency) VALUES
    ('FUNDING', 'Platform funding (GBP)', 'GBP'),
    ('FUNDING', 'Platform funding (USD)', 'USD'),
    ('FUNDING', 'Platform funding (EUR)', 'EUR'),
    ('FUNDING', 'Platform funding (JPY)', 'JPY');

-- One row per settled transfer: the "header" whose two ledger_entries are the
-- line items. Maps 1:1 to TransferResponse. Append-only, like ledger_entries.
CREATE TABLE transfers (
    id              UUID        PRIMARY KEY, -- generated in Go before the insert
    from_account_id UUID        NOT NULL REFERENCES accounts (id),
    to_account_id   UUID        NOT NULL REFERENCES accounts (id),
    amount          BIGINT      NOT NULL CHECK (amount > 0), -- unsigned; entries carry the sign
    currency        TEXT        NOT NULL CHECK (currency IN ('GBP', 'USD', 'EUR', 'JPY')),
    reference       TEXT,                                    -- NULL = none (*string in Go)
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT transfers_not_self CHECK (from_account_id <> to_account_id)
);

-- Double-entry audit trail. Every transfer writes exactly two rows sharing one
-- transfer_id: a debit (-amount) and a credit (+amount), so they sum to zero.
-- Rows are append-only: never updated or deleted.
CREATE TABLE ledger_entries (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    transfer_id UUID        NOT NULL REFERENCES transfers (id),
    account_id  UUID        NOT NULL REFERENCES accounts (id),
    amount      BIGINT      NOT NULL CHECK (amount <> 0), -- signed: negative = debit
    currency    TEXT        NOT NULL CHECK (currency IN ('GBP', 'USD', 'EUR', 'JPY')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (transfer_id, account_id) -- one leg per account per transfer
);

-- An account's statement, newest first.
CREATE INDEX ledger_entries_account_idx ON ledger_entries (account_id, created_at DESC);

-- One row per client-supplied Idempotency-Key. A request "claims" the key with
-- a lease (locked_until); lease_version is a fencing token bumped on every
-- re-claim, so a stale worker whose lease expired can never complete the key.
CREATE TABLE idempotency_keys (
    key           TEXT        PRIMARY KEY CHECK (char_length(key) BETWEEN 1 AND 255),
    request_hash  TEXT        NOT NULL, -- SHA-256 of the body: same key + different body = 422
    status        TEXT        NOT NULL DEFAULT 'IN_PROGRESS'
                              CHECK (status IN ('IN_PROGRESS', 'COMPLETED')),
    lease_version BIGINT      NOT NULL DEFAULT 1,
    locked_until  TIMESTAMPTZ NOT NULL,
    response_code INT,                  -- set on COMPLETED, replayed verbatim
    response_body BYTEA,                -- exact bytes sent, so replays are byte-identical
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT idempotency_completed_has_response
        CHECK ((status = 'COMPLETED') = (response_code IS NOT NULL AND response_body IS NOT NULL))
);

-- Merchant URLs that receive HMAC-signed event deliveries.
CREATE TABLE webhook_endpoints (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    url         TEXT        NOT NULL CHECK (url ~ '^https?://'),
    secret      TEXT        NOT NULL CHECK (char_length(secret) >= 32), -- HMAC key; shown once, at creation
    event_types TEXT[]      NOT NULL CHECK (cardinality(event_types) > 0), -- e.g. {transfer.settled}
    active      BOOLEAN     NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Transactional outbox: one row per (event, endpoint), written in the SAME
-- transaction as the transfer, then delivered asynchronously by the poller.
CREATE TABLE webhook_events (
    id              UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    endpoint_id     UUID        NOT NULL REFERENCES webhook_endpoints (id),
    event_type      TEXT        NOT NULL,                -- e.g. transfer.settled
    payload         BYTEA       NOT NULL,                -- exact bytes signed and sent
    status          TEXT        NOT NULL DEFAULT 'PENDING'
                                CHECK (status IN ('PENDING', 'DELIVERED', 'DEAD_LETTERED')),
    attempts        INT         NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ DEFAULT now(),           -- NULL once delivered or dead-lettered
    last_error      TEXT,
    delivered_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT webhook_events_pending_has_next
        CHECK ((status = 'PENDING') = (next_attempt_at IS NOT NULL)),
    CONSTRAINT webhook_events_delivered_has_time
        CHECK ((status = 'DELIVERED') = (delivered_at IS NOT NULL))
);

-- The poller's queue: only PENDING rows, ordered by when they are due.
CREATE INDEX webhook_events_due_idx ON webhook_events (next_attempt_at) WHERE status = 'PENDING';

COMMIT;
