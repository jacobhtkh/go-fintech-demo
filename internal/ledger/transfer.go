package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jacobhtkh/go-fintech-demo/internal/httpapi"
	"github.com/jacobhtkh/go-fintech-demo/internal/webhook"
)

var (
	// ErrInsufficientFunds: the sender's balance is below the amount.
	// Handlers map it to 422 insufficient_funds.
	ErrInsufficientFunds = errors.New("insufficient funds")

	// ErrCurrencyMismatch: an account's currency differs from the request's.
	// Handlers map it to 422 currency_mismatch.
	ErrCurrencyMismatch = errors.New("currency mismatch")
)

// validateTransfer checks req before any database work or idempotency claim,
// so a malformed request never uses up an Idempotency-Key.
func validateTransfer(req TransferRequest) error {
	if req.FromAccountID == uuid.Nil || req.ToAccountID == uuid.Nil {
		return fmt.Errorf("%w: from_account_id and to_account_id are required", ErrInvalidRequest)
	}
	if req.FromAccountID == req.ToAccountID {
		return fmt.Errorf("%w: cannot transfer to the same account", ErrInvalidRequest)
	}
	if req.Amount <= 0 {
		return fmt.Errorf("%w: amount must be positive", ErrInvalidAmount)
	}
	if _, err := req.Currency.Exponent(); err != nil {
		return err // ErrUnknownCurrency
	}
	return nil
}

// lockAccountsForTransfer locks the sender and receiver with SELECT ... FOR
// UPDATE and returns them. Locks are always taken in ascending UUID order, so
// opposite transfers (A→B and B→A) queue behind each other instead of each
// holding one lock while waiting for the other (a deadlock). FUNDING accounts
// are internal, so they are reported as not found.
func lockAccountsForTransfer(ctx context.Context, tx pgx.Tx, fromID, toID uuid.UUID) (from, to Account, err error) {
	first, second := fromID, toID
	if bytes.Compare(first[:], second[:]) > 0 {
		first, second = second, first
	}

	locked := make(map[uuid.UUID]Account, 2)
	for _, id := range []uuid.UUID{first, second} {
		var account Account
		err = tx.QueryRow(ctx, `
			SELECT id, owner_name, currency, balance, created_at
			FROM accounts
			WHERE id = $1 AND type = 'CUSTOMER'
			FOR UPDATE`, id,
		).Scan(&account.ID, &account.OwnerName, &account.Currency, &account.Balance, &account.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return Account{}, Account{}, fmt.Errorf("%w: %s", ErrAccountNotFound, id)
		}
		if err != nil {
			return Account{}, Account{}, fmt.Errorf("lock account %s: %w", id, err)
		}
		locked[id] = account
	}
	return locked[fromID], locked[toID], nil
}

// executeTransfer moves req.Amount between two customer accounts inside tx:
// lock both, apply the business rules, then write the transfer. A business
// rejection (ErrAccountNotFound, ErrCurrencyMismatch, ErrInsufficientFunds)
// is returned before anything is written; the caller rolls back either way.
func executeTransfer(ctx context.Context, tx pgx.Tx, req TransferRequest) (Transfer, error) {
	from, to, err := lockAccountsForTransfer(ctx, tx, req.FromAccountID, req.ToAccountID)
	if err != nil {
		return Transfer{}, err // ErrAccountNotFound or a database error
	}
	if from.Currency != req.Currency || to.Currency != req.Currency {
		return Transfer{}, fmt.Errorf("%w: transfer is in %s, accounts hold %s and %s",
			ErrCurrencyMismatch, req.Currency, from.Currency, to.Currency)
	}
	// Safe to compare: the FOR UPDATE lock means no one else can change the
	// balance until we commit.
	if from.Balance < req.Amount {
		return Transfer{}, fmt.Errorf("%w: account %s", ErrInsufficientFunds, from.ID)
	}

	var reference *string // nil -> NULL when the client sent none
	if trimmed := strings.TrimSpace(req.Reference); trimmed != "" {
		reference = &trimmed
	}
	return recordTransfer(ctx, tx, Transfer{
		TransferID:    uuid.New(),
		FromAccountID: from.ID,
		ToAccountID:   to.ID,
		Amount:        req.Amount,
		Currency:      req.Currency,
		Reference:     reference,
	})
}

// TransferResult is the HTTP response to a transfer request: produced now, or
// replayed from the first request that used the same Idempotency-Key. Body is
// JSON and is sent byte-for-byte as stored.
type TransferResult struct {
	StatusCode int
	Body       []byte
	Replayed   bool // true when served from a saved response
}

// asBusinessRejection reports whether err is a business rejection (a definitive
// "no" that is saved against the Idempotency-Key and replayed on every retry)
// and, if so, the response to send. Anything else (database errors, timeouts)
// is not saved, so a retry can run. The response itself comes from
// errorResponseFor, so saved and unsaved errors are formatted identically.
func asBusinessRejection(err error) (statusCode int, response httpapi.ErrorResponse, ok bool) {
	isRejection := errors.Is(err, ErrAccountNotFound) ||
		errors.Is(err, ErrCurrencyMismatch) ||
		errors.Is(err, ErrInsufficientFunds)
	if !isRejection {
		return 0, httpapi.ErrorResponse{}, false
	}
	statusCode, response = errorResponseFor(err)
	return statusCode, response, true
}

// enqueueTransferSettled writes the transfer.settled webhook event to the
// outbox inside tx, so merchants are notified if and only if the transfer
// commits. The payload is marshaled once here and stored as bytes, so every
// delivery attempt and replay sends (and signs) exactly the same body.
func enqueueTransferSettled(ctx context.Context, tx pgx.Tx, transfer Transfer) error {
	payload, err := json.Marshal(TransferSettledEvent{
		ID:        uuid.New(),
		Type:      EventTransferSettled,
		CreatedAt: transfer.CreatedAt,
		Data:      transfer,
	})
	if err != nil {
		return fmt.Errorf("encode %s event: %w", EventTransferSettled, err)
	}
	if _, err := webhook.Enqueue(ctx, tx, EventTransferSettled, payload); err != nil {
		return err
	}
	return nil
}

// runClaimedTransfer performs the transfer for a key we hold the lease on. The
// money movement and the saved 201 response commit in one transaction, so a
// retry can never see one without the other. If our lease was lost meanwhile,
// completeIdempotencyKey returns ErrLeaseLost and the deferred rollback undoes
// the whole transfer.
func (s *Service) runClaimedTransfer(ctx context.Context, claimed lease, req TransferRequest) (TransferResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return TransferResult{}, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) // no-op after Commit

	transfer, err := executeTransfer(ctx, tx, req)
	if err != nil {
		return TransferResult{}, err // business rejection or database error
	}
	if err := enqueueTransferSettled(ctx, tx, transfer); err != nil {
		return TransferResult{}, err
	}
	body, err := json.Marshal(transfer)
	if err != nil {
		return TransferResult{}, fmt.Errorf("encode transfer: %w", err)
	}
	if err := completeIdempotencyKey(ctx, tx, claimed, http.StatusCreated, body); err != nil {
		return TransferResult{}, err // may be ErrLeaseLost
	}
	if err := tx.Commit(ctx); err != nil {
		return TransferResult{}, fmt.Errorf("commit transfer: %w", err)
	}
	return TransferResult{StatusCode: http.StatusCreated, Body: body}, nil
}

// Transfer moves money between two customer accounts at most once per
// Idempotency-Key. A retry with the same key and request gets the first
// response replayed byte-for-byte, whether that was a success or a business
// rejection. Errors returned are for the handler to map: validation (400),
// ErrIdempotencyInProgress / ErrLeaseLost (409), ErrIdempotencyKeyReused
// (422), or a server failure (500) after which the key has been released.
func (s *Service) Transfer(ctx context.Context, idempotencyKey string, req TransferRequest) (TransferResult, error) {
	if idempotencyKey == "" || utf8.RuneCountInString(idempotencyKey) > 255 {
		return TransferResult{}, fmt.Errorf("%w: Idempotency-Key must be 1 to 255 characters", ErrInvalidRequest)
	}
	if err := validateTransfer(req); err != nil {
		return TransferResult{}, err
	}
	requestHash, err := hashRequest(req)
	if err != nil {
		return TransferResult{}, err
	}

	claimed, saved, err := s.claimIdempotencyKey(ctx, idempotencyKey, requestHash)
	if err != nil {
		return TransferResult{}, err
	}
	if saved != nil {
		return TransferResult{StatusCode: saved.statusCode, Body: saved.body, Replayed: true}, nil
	}

	result, err := s.runClaimedTransfer(ctx, claimed, req)
	if err != nil {
		return s.saveRejectionOrReleaseKey(ctx, claimed, err)
	}
	return result, nil
}

// saveRejectionOrReleaseKey settles a claimed key after the transfer failed.
// A business rejection is saved and returned as a result (not an error), so
// the first response and every replay are identical. Anything else is a
// server failure: the lease is released so the client's retry can run at once.
func (s *Service) saveRejectionOrReleaseKey(ctx context.Context, claimed lease, failure error) (TransferResult, error) {
	if statusCode, response, ok := asBusinessRejection(failure); ok {
		body, err := json.Marshal(response)
		if err == nil {
			err = s.saveRejection(ctx, claimed, statusCode, body)
		}
		if err == nil {
			return TransferResult{StatusCode: statusCode, Body: body}, nil
		}
		failure = err // couldn't save the rejection: treat it as a server failure
	}

	if err := s.releaseIdempotencyKey(ctx, claimed); err != nil {
		failure = errors.Join(failure, err) // report both; the lease still expires on its own
	}
	return TransferResult{}, failure
}
