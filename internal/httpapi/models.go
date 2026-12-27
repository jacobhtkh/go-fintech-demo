// Package httpapi holds what every part of the HTTP API shares: the error
// contract (ErrorCode, ErrorResponse) and the JSON read/write helpers. Both
// ledger and webhook import it, so each package's routes reply the same way,
// and webhook never has to import ledger (ledger already imports webhook).
//
// This file holds the shared DTOs that go2ts turns into TypeScript.
package httpapi

// ErrorCode is a stable, machine-readable error identifier. Clients branch on
// Code; Message is for humans and may change wording at any time. Every code
// the API can return is listed here, so the TypeScript union is complete.
type ErrorCode string

const (
	ErrCodeInvalidRequest       ErrorCode = "invalid_request"         // 400
	ErrCodeUnauthorized         ErrorCode = "unauthorized"            // 401: missing or wrong API key
	ErrCodeAccountNotFound      ErrorCode = "account_not_found"       // 404
	ErrCodeEventNotFound        ErrorCode = "webhook_event_not_found" // 404: replay of an unknown event ID
	ErrCodeIdempotencyConflict  ErrorCode = "idempotency_conflict"    // 409: retry after Retry-After
	ErrCodeIdempotencyKeyReused ErrorCode = "idempotency_key_reused"  // 422: key sent with a different request
	ErrCodeInsufficientFunds    ErrorCode = "insufficient_funds"      // 422
	ErrCodeCurrencyMismatch     ErrorCode = "currency_mismatch"       // 422
	ErrCodeInternal             ErrorCode = "internal_error"          // 500: details are logged, never sent
	ErrCodeUnavailable          ErrorCode = "service_unavailable"     // 503: temporary (row lock busy); retry after Retry-After
)

// ErrorResponse is the JSON body for every non-2xx response.
type ErrorResponse struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}
