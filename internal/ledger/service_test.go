package ledger

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

// TestMain starts one PostgreSQL container for every test in this package.
func TestMain(m *testing.M) { os.Exit(testdb.Run(m)) }

func TestCreateAccount(t *testing.T) {
	tests := []struct {
		name      string
		req       CreateAccountRequest
		wantOwner string // owner name as stored (trimmed)
		wantErr   error
	}{
		{name: "unfunded", req: CreateAccountRequest{OwnerName: "Alice", Currency: GBP}, wantOwner: "Alice"},
		{name: "funded JPY", req: CreateAccountRequest{OwnerName: "Bob", Currency: JPY, InitialBalance: 5000}, wantOwner: "Bob"},
		{name: "name is trimmed", req: CreateAccountRequest{OwnerName: "  Cara  ", Currency: USD}, wantOwner: "Cara"},

		{name: "empty name", req: CreateAccountRequest{OwnerName: "", Currency: GBP}, wantErr: ErrInvalidRequest},
		{name: "spaces-only name", req: CreateAccountRequest{OwnerName: "   ", Currency: GBP}, wantErr: ErrInvalidRequest},
		{name: "unknown currency", req: CreateAccountRequest{OwnerName: "Dan", Currency: "XYZ"}, wantErr: ErrUnknownCurrency},
		{name: "negative initial balance", req: CreateAccountRequest{OwnerName: "Eve", Currency: GBP, InitialBalance: -1}, wantErr: ErrInvalidAmount},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(testdb.New(t))
			got, err := svc.CreateAccount(context.Background(), tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateAccount(%+v) error = %v, want %v", tc.req, err, tc.wantErr)
			}
			if err != nil {
				return // error cases are fully checked above
			}
			if got.OwnerName != tc.wantOwner || got.Currency != tc.req.Currency || got.Balance != tc.req.InitialBalance {
				t.Errorf("CreateAccount(%+v) = %+v, want owner %q, currency %s, balance %d",
					tc.req, got, tc.wantOwner, tc.req.Currency, tc.req.InitialBalance)
			}
		})
	}
}

// assertReconciled checks the ledger's invariants directly in the database.
// Each query counts violations, so 0 means the rule holds. Transfer and stress
// tests reuse it.
func assertReconciled(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	checks := []struct{ rule, sql string }{
		{"every balance equals SUM(its ledger entries)", `
			SELECT count(*) FROM accounts a
			WHERE a.balance <> COALESCE((SELECT sum(e.amount) FROM ledger_entries e WHERE e.account_id = a.id), 0)`},
		{"every transfer's entries sum to zero", `
			SELECT count(*) FROM (
				SELECT transfer_id FROM ledger_entries GROUP BY transfer_id HAVING sum(amount) <> 0) bad`},
		{"every currency's balances sum to zero", `
			SELECT count(*) FROM (
				SELECT currency FROM accounts GROUP BY currency HAVING sum(balance) <> 0) bad`},
	}
	for _, check := range checks {
		var violations int
		if err := pool.QueryRow(context.Background(), check.sql).Scan(&violations); err != nil {
			t.Fatalf("reconcile %q: %v", check.rule, err)
		}
		if violations != 0 {
			t.Errorf("reconcile %q: %d violation(s)", check.rule, violations)
		}
	}
}

func TestCreateAccountReconciles(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	ctx := context.Background()
	for _, req := range []CreateAccountRequest{
		{OwnerName: "Alice", Currency: GBP, InitialBalance: 10000},
		{OwnerName: "Bob", Currency: GBP, InitialBalance: 2550},
		{OwnerName: "Cara", Currency: GBP}, // unfunded: no transfer
		{OwnerName: "Dan", Currency: JPY, InitialBalance: 700},
	} {
		if _, err := svc.CreateAccount(ctx, req); err != nil {
			t.Fatalf("CreateAccount(%+v): %v", req, err)
		}
	}

	assertReconciled(t, pool)

	var transfers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transfers`).Scan(&transfers); err != nil {
		t.Fatal(err)
	}
	if transfers != 3 {
		t.Errorf("transfers = %d, want 3 (one per funded account)", transfers)
	}
}

func TestGetAccount(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	ctx := context.Background()

	// Shared setup: the subtests only read, so they can reuse it.
	created, err := svc.CreateAccount(ctx, CreateAccountRequest{OwnerName: "Alice", Currency: EUR, InitialBalance: 1234})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	var fundingID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM accounts WHERE type = 'FUNDING' AND currency = 'EUR'`).Scan(&fundingID); err != nil {
		t.Fatalf("find funding account: %v", err)
	}

	tests := []struct {
		name    string
		id      uuid.UUID
		wantErr error
	}{
		{name: "existing customer", id: created.ID},
		{name: "unknown id", id: uuid.New(), wantErr: ErrAccountNotFound},
		{name: "funding account is hidden", id: fundingID, wantErr: ErrAccountNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := svc.GetAccount(ctx, tc.id)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("GetAccount(%s) error = %v, want %v", tc.id, err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if got.ID != created.ID || got.OwnerName != created.OwnerName || got.Currency != created.Currency ||
				got.Balance != created.Balance || !got.CreatedAt.Equal(created.CreatedAt) {
				t.Errorf("GetAccount(%s) = %+v, want %+v", tc.id, got, created)
			}
		})
	}
}
