// Package ledger implements an idempotent, double-entry payment ledger.
//
// This file holds the DTOs (data transfer objects): the JSON shapes that cross
// the HTTP boundary. go2ts reads this file to generate TypeScript interfaces,
// so every exported struct here becomes part of the public API contract.
package ledger

import (
	"time"

	"github.com/google/uuid"
)

// Account is a single wallet holding money in exactly one currency.
// Balance is always in minor units (pence, cents); never a float.
type Account struct {
	ID        uuid.UUID `json:"id"`
	OwnerName string    `json:"owner_name"`
	Currency  Currency  `json:"currency"` // ISO 4217 code, e.g. "GBP"
	Balance   int64     `json:"balance"`  // minor units: 10050 = £100.50
	CreatedAt time.Time `json:"created_at"`
}

// Currency is a 3-letter ISO 4217 code. A named type (not plain string)
// lets the compiler stop us passing an arbitrary string where a currency
// is expected.
type Currency string

// Supported currencies. JPY has 0 minor units (no "pence"), the rest have 2.
const (
	GBP Currency = "GBP"
	USD Currency = "USD"
	EUR Currency = "EUR"
	JPY Currency = "JPY"
)

// CreateAccountRequest is the body of POST /accounts.
// The server generates ID and CreatedAt; the client never sends them.
type CreateAccountRequest struct {
	OwnerName      string   `json:"owner_name"`
	Currency       Currency `json:"currency"`
	InitialBalance int64    `json:"initial_balance,omitempty"` // minor units; defaults to 0
}

// TransferRequest is the body of POST /transfers. The Idempotency-Key is
// sent as an HTTP header, not in the body, so it is not part of this DTO.
type TransferRequest struct {
	FromAccountID uuid.UUID `json:"from_account_id"`
	ToAccountID   uuid.UUID `json:"to_account_id"`
	Amount        int64     `json:"amount"`   // minor units, must be > 0
	Currency      Currency  `json:"currency"` // must match both accounts
	Reference     string    `json:"reference,omitempty"`
}

// Transfer is a settled movement of money between two accounts: returned by
// POST /transfers and embedded as the data of a transfer.settled webhook.
type Transfer struct {
	TransferID    uuid.UUID `json:"transfer_id"`
	FromAccountID uuid.UUID `json:"from_account_id"`
	ToAccountID   uuid.UUID `json:"to_account_id"`
	Amount        int64     `json:"amount"`
	Currency      Currency  `json:"currency"`
	Reference     *string   `json:"reference"` // nil -> JSON null
	CreatedAt     time.Time `json:"created_at"`
}

// LedgerEntry is one immutable row of the double-entry audit trail. Every
// transfer writes exactly two: -Amount (debit) and +Amount (credit), so the
// entries for any transfer always sum to zero.
type LedgerEntry struct {
	ID         uuid.UUID `json:"id"`
	TransferID uuid.UUID `json:"transfer_id"`
	AccountID  uuid.UUID `json:"account_id"`
	Amount     int64     `json:"amount"` // signed minor units: negative = debit
	Currency   Currency  `json:"currency"`
	CreatedAt  time.Time `json:"created_at"`
}

// ErrorCode is a stable, machine-readable error identifier. Clients branch on
// Code; Message is for humans and may change wording at any time.
type ErrorCode string

const (
	ErrCodeInvalidRequest       ErrorCode = "invalid_request"        // 400
	ErrCodeUnauthorized         ErrorCode = "unauthorized"           // 401: missing or wrong API key
	ErrCodeAccountNotFound      ErrorCode = "account_not_found"      // 404
	ErrCodeIdempotencyConflict  ErrorCode = "idempotency_conflict"   // 409: retry after Retry-After
	ErrCodeIdempotencyKeyReused ErrorCode = "idempotency_key_reused" // 422: key sent with a different request
	ErrCodeInsufficientFunds    ErrorCode = "insufficient_funds"     // 422
	ErrCodeCurrencyMismatch     ErrorCode = "currency_mismatch"      // 422
	ErrCodeInternal             ErrorCode = "internal_error"         // 500: details are logged, never sent
	ErrCodeUnavailable          ErrorCode = "service_unavailable"    // 503: temporary (row lock busy); retry after Retry-After
)

// ErrorResponse is the JSON body for every non-2xx response.
type ErrorResponse struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

// EventTransferSettled is the webhook event type emitted after a transfer
// commits. Merchants subscribe to it via WebhookEndpoint.EventTypes.
const EventTransferSettled = "transfer.settled"

// TransferSettledEvent is the webhook payload (the HTTP request body) sent to
// merchants. The ledger owns this shape; the webhook engine only sees bytes.
type TransferSettledEvent struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"` // always EventTransferSettled
	CreatedAt time.Time `json:"created_at"`
	Data      Transfer  `json:"data"`
}
