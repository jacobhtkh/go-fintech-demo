package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/httpapi"
)

var (
	// ErrAccountNotFound is returned when an account ID does not exist.
	// Handlers map it to 404 account_not_found.
	ErrAccountNotFound = errors.New("account not found")

	// ErrInvalidRequest covers malformed input that isn't an amount or
	// currency problem, e.g. a blank owner name. Handlers map it to 400.
	ErrInvalidRequest = httpapi.ErrInvalidRequest // shared, so errors.Is matches either name
)

// Service runs ledger operations (accounts, transfers) against PostgreSQL.
// It is safe for concurrent use: the pool hands each call its own connection.
type Service struct {
	pool *pgxpool.Pool
}

// NewService returns a Service that runs every query through pool.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// validateCreateAccount checks req before any database work and returns the
// owner name with surrounding spaces removed.
func validateCreateAccount(req CreateAccountRequest) (ownerName string, err error) {
	ownerName = strings.TrimSpace(req.OwnerName)
	if ownerName == "" {
		return "", fmt.Errorf("%w: owner_name is required", ErrInvalidRequest)
	}
	if _, err = req.Currency.Exponent(); err != nil {
		return "", err // ErrUnknownCurrency
	}
	if req.InitialBalance < 0 {
		return "", fmt.Errorf("%w: initial_balance must not be negative", ErrInvalidAmount)
	}
	return ownerName, nil
}

// CreateAccount opens a customer account. A positive InitialBalance is paid
// in from the currency's FUNDING account as a normal transfer (next step), so
// every balance is backed by ledger entries.
func (s *Service) CreateAccount(ctx context.Context, req CreateAccountRequest) (Account, error) {
	ownerName, err := validateCreateAccount(req)
	if err != nil {
		return Account{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Account{}, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) // undoes everything on any early return; no-op after Commit

	var account Account
	err = tx.QueryRow(ctx, `
		INSERT INTO accounts (owner_name, currency) VALUES ($1, $2)
		RETURNING id, owner_name, currency, balance, created_at`,
		ownerName, req.Currency,
	).Scan(&account.ID, &account.OwnerName, &account.Currency, &account.Balance, &account.CreatedAt)
	if err != nil {
		return Account{}, fmt.Errorf("insert account: %w", err)
	}

	if req.InitialBalance > 0 {
		// Lock this currency's FUNDING account. The new customer account is
		// invisible to other transactions until Commit, so it needs no lock.
		var fundingID uuid.UUID
		err = tx.QueryRow(ctx, `
			SELECT id FROM accounts WHERE type = 'FUNDING' AND currency = $1
			FOR UPDATE`, req.Currency).Scan(&fundingID)
		if errors.Is(err, pgx.ErrNoRows) {
			return Account{}, fmt.Errorf("no FUNDING account for %s: is it seeded in the migration?", req.Currency)
		}
		if err != nil {
			return Account{}, fmt.Errorf("lock funding account: %w", err)
		}

		reference := "initial balance"
		_, err = recordTransfer(ctx, tx, Transfer{
			TransferID:    uuid.New(),
			FromAccountID: fundingID,
			ToAccountID:   account.ID,
			Amount:        req.InitialBalance,
			Currency:      req.Currency,
			Reference:     &reference,
		})
		if err != nil {
			return Account{}, fmt.Errorf("fund initial balance: %w", err)
		}
		account.Balance = req.InitialBalance
	}

	if err := tx.Commit(ctx); err != nil {
		return Account{}, fmt.Errorf("commit: %w", err)
	}
	return account, nil
}

// GetAccount returns a customer account by ID. FUNDING accounts are internal,
// so they are reported as not found rather than exposed through the API.
func (s *Service) GetAccount(ctx context.Context, id uuid.UUID) (Account, error) {
	var account Account
	err := s.pool.QueryRow(ctx, `
		SELECT id, owner_name, currency, balance, created_at
		FROM accounts
		WHERE id = $1 AND type = 'CUSTOMER'`, id,
	).Scan(&account.ID, &account.OwnerName, &account.Currency, &account.Balance, &account.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, fmt.Errorf("%w: %s", ErrAccountNotFound, id)
	}
	if err != nil {
		return Account{}, fmt.Errorf("get account %s: %w", id, err)
	}
	return account, nil
}

// recordTransfer writes one settled transfer inside tx: the transfers row, its
// two ledger entries (-amount debit, +amount credit), and both balance updates.
// The caller must already hold FOR UPDATE locks on both accounts and have
// checked funds; t.CreatedAt is filled in from the database.
func recordTransfer(ctx context.Context, tx pgx.Tx, t Transfer) (Transfer, error) {
	err := tx.QueryRow(ctx, `
		INSERT INTO transfers (id, from_account_id, to_account_id, amount, currency, reference)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING created_at`,
		t.TransferID, t.FromAccountID, t.ToAccountID, t.Amount, t.Currency, t.Reference,
	).Scan(&t.CreatedAt)
	if err != nil {
		return Transfer{}, fmt.Errorf("insert transfer: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO ledger_entries (transfer_id, account_id, amount, currency)
		VALUES ($1, $2, -$4::bigint, $5), ($1, $3, $4, $5)`,
		t.TransferID, t.FromAccountID, t.ToAccountID, t.Amount, t.Currency)
	if err != nil {
		return Transfer{}, fmt.Errorf("insert ledger entries: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE accounts
		SET balance = balance + CASE WHEN id = $1 THEN -$3::bigint ELSE $3::bigint END
		WHERE id IN ($1, $2)`,
		t.FromAccountID, t.ToAccountID, t.Amount)
	if err != nil {
		return Transfer{}, fmt.Errorf("update balances: %w", err)
	}
	if tag.RowsAffected() != 2 {
		return Transfer{}, fmt.Errorf("update balances: %d rows affected, want 2", tag.RowsAffected())
	}
	return t, nil
}
