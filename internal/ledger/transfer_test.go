package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jacobhtkh/go-fintech-demo/internal/httpapi"
	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

func TestTransferValidation(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	alice, bob := uuid.New(), uuid.New() // never looked up: validation runs first
	valid := TransferRequest{FromAccountID: alice, ToAccountID: bob, Amount: 100, Currency: GBP}
	// with returns a copy of valid with one field changed.
	with := func(change func(req *TransferRequest)) TransferRequest {
		req := valid
		change(&req)
		return req
	}

	tests := []struct {
		name    string
		key     string
		req     TransferRequest
		wantErr error
	}{
		{name: "missing key", key: "", req: valid, wantErr: ErrInvalidRequest},
		{name: "key too long", key: strings.Repeat("k", 256), req: valid, wantErr: ErrInvalidRequest},
		{name: "missing from account", key: "k", req: with(func(r *TransferRequest) { r.FromAccountID = uuid.Nil }), wantErr: ErrInvalidRequest},
		{name: "same account", key: "k", req: with(func(r *TransferRequest) { r.ToAccountID = alice }), wantErr: ErrInvalidRequest},
		{name: "zero amount", key: "k", req: with(func(r *TransferRequest) { r.Amount = 0 }), wantErr: ErrInvalidAmount},
		{name: "negative amount", key: "k", req: with(func(r *TransferRequest) { r.Amount = -5 }), wantErr: ErrInvalidAmount},
		{name: "unknown currency", key: "k", req: with(func(r *TransferRequest) { r.Currency = "XYZ" }), wantErr: ErrUnknownCurrency},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Transfer(context.Background(), tc.key, tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Transfer error = %v, want %v", err, tc.wantErr)
			}
		})
	}

	// Validation runs before the claim, so no failure may have used up a key.
	var keys int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM idempotency_keys`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys != 0 {
		t.Errorf("validation failures claimed %d key(s), want 0", keys)
	}
}

func TestTransferRejections(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	ctx := context.Background()

	// Shared setup: rejections never move money, so every row starts from it.
	alice := mustCreateAccount(t, svc, "Alice", GBP, 1000)
	bob := mustCreateAccount(t, svc, "Bob", GBP, 0)
	dan := mustCreateAccount(t, svc, "Dan", USD, 500)
	var fundingGBP uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM accounts WHERE type = 'FUNDING' AND currency = 'GBP'`).Scan(&fundingGBP); err != nil {
		t.Fatalf("find funding account: %v", err)
	}

	tests := []struct {
		name       string
		req        TransferRequest
		wantStatus int
		wantCode   httpapi.ErrorCode
	}{
		{name: "unknown sender", req: TransferRequest{FromAccountID: uuid.New(), ToAccountID: bob.ID, Amount: 1, Currency: GBP},
			wantStatus: http.StatusNotFound, wantCode: httpapi.ErrCodeAccountNotFound},
		{name: "unknown receiver", req: TransferRequest{FromAccountID: alice.ID, ToAccountID: uuid.New(), Amount: 1, Currency: GBP},
			wantStatus: http.StatusNotFound, wantCode: httpapi.ErrCodeAccountNotFound},
		{name: "FUNDING account cannot be a sender", req: TransferRequest{FromAccountID: fundingGBP, ToAccountID: bob.ID, Amount: 1, Currency: GBP},
			wantStatus: http.StatusNotFound, wantCode: httpapi.ErrCodeAccountNotFound},
		{name: "receiver holds another currency", req: TransferRequest{FromAccountID: alice.ID, ToAccountID: dan.ID, Amount: 1, Currency: GBP},
			wantStatus: http.StatusUnprocessableEntity, wantCode: httpapi.ErrCodeCurrencyMismatch},
		{name: "request in another currency", req: TransferRequest{FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: 1, Currency: USD},
			wantStatus: http.StatusUnprocessableEntity, wantCode: httpapi.ErrCodeCurrencyMismatch},
		{name: "one penny more than the balance", req: TransferRequest{FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: 1001, Currency: GBP},
			wantStatus: http.StatusUnprocessableEntity, wantCode: httpapi.ErrCodeInsufficientFunds},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := svc.Transfer(ctx, "key: "+tc.name, tc.req)
			if err != nil {
				t.Fatalf("Transfer error = %v, want a saved %d result", err, tc.wantStatus)
			}
			var body httpapi.ErrorResponse
			if err := json.Unmarshal(result.Body, &body); err != nil {
				t.Fatalf("decode body %s: %v", result.Body, err)
			}
			if result.StatusCode != tc.wantStatus || body.Code != tc.wantCode {
				t.Errorf("got %d %s, want %d %s (body %s)", result.StatusCode, body.Code, tc.wantStatus, tc.wantCode, result.Body)
			}
		})
	}

	// No rejection may move money.
	for _, want := range []Account{alice, bob, dan} {
		got, err := svc.GetAccount(ctx, want.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Balance != want.Balance {
			t.Errorf("%s balance = %d, want %d (unchanged)", want.OwnerName, got.Balance, want.Balance)
		}
	}
	assertReconciled(t, pool)
}

func TestTransferSucceeds(t *testing.T) {
	ctx := context.Background()
	rent := "rent"
	tests := []struct {
		name          string
		currency      Currency
		senderBalance int64
		amount        int64
		reference     string
		wantReference *string // nil = JSON null
	}{
		{name: "normal GBP transfer", currency: GBP, senderBalance: 1000, amount: 250},
		{name: "spend the exact balance", currency: GBP, senderBalance: 1000, amount: 1000},
		{name: "reference is trimmed", currency: GBP, senderBalance: 1000, amount: 1, reference: "  rent  ", wantReference: &rent},
		{name: "blank reference becomes null", currency: GBP, senderBalance: 1000, amount: 1, reference: "   "},
		{name: "JPY has no minor units", currency: JPY, senderBalance: 5000, amount: 1234},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t) // each row moves money, so each starts clean
			svc := NewService(pool)
			sender := mustCreateAccount(t, svc, "Sender", tc.currency, tc.senderBalance)
			receiver := mustCreateAccount(t, svc, "Receiver", tc.currency, 0)
			req := TransferRequest{FromAccountID: sender.ID, ToAccountID: receiver.ID,
				Amount: tc.amount, Currency: tc.currency, Reference: tc.reference}

			result, err := svc.Transfer(ctx, "key-1", req)
			if err != nil || result.StatusCode != http.StatusCreated || result.Replayed {
				t.Fatalf("Transfer = %d (replayed=%v), err %v; want a fresh 201", result.StatusCode, result.Replayed, err)
			}
			var got Transfer
			if err := json.Unmarshal(result.Body, &got); err != nil {
				t.Fatalf("decode body %s: %v", result.Body, err)
			}
			if got.TransferID == uuid.Nil || got.FromAccountID != sender.ID || got.ToAccountID != receiver.ID ||
				got.Amount != tc.amount || got.Currency != tc.currency {
				t.Errorf("transfer = %+v, want it to match request %+v", got, req)
			}
			if referenceText(got.Reference) != referenceText(tc.wantReference) {
				t.Errorf("reference = %s, want %s", referenceText(got.Reference), referenceText(tc.wantReference))
			}

			assertBalance(t, svc, sender, tc.senderBalance-tc.amount)
			assertBalance(t, svc, receiver, tc.amount)
			var entries int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM ledger_entries WHERE transfer_id = $1`, got.TransferID).Scan(&entries); err != nil {
				t.Fatal(err)
			}
			if entries != 2 {
				t.Errorf("ledger entries for transfer = %d, want 2 (debit + credit)", entries)
			}
			assertReconciled(t, pool)
		})
	}
}

// TestTransferIdempotentReplay plays out a client retrying with the same key:
// a rejection and a success are each replayed byte-for-byte, a top-up in
// between doesn't change a saved answer, and money moves exactly once.
func TestTransferIdempotentReplay(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	ctx := context.Background()
	const (
		aliceStart  = 1000  // £10.00
		bobStart    = 10000 // £100.00
		topUpAmount = 10000 // £100.00 from Bob to Alice
		payment     = 5000  // £50.00 from Alice to Bob
	)
	alice := mustCreateAccount(t, svc, "Alice", GBP, aliceStart)
	bob := mustCreateAccount(t, svc, "Bob", GBP, bobStart)
	pay50 := TransferRequest{FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: payment, Currency: GBP}

	transfer := func(key string, req TransferRequest) TransferResult {
		t.Helper()
		result, err := svc.Transfer(ctx, key, req)
		if err != nil {
			t.Fatalf("Transfer with key %s: %v", key, err)
		}
		return result
	}

	// 1. Alice can't afford £50: rejected, and the rejection is saved.
	rejected := transfer("K1", pay50)
	if rejected.StatusCode != http.StatusUnprocessableEntity || rejected.Replayed {
		t.Fatalf("first attempt = %d (replayed=%v), want a fresh 422", rejected.StatusCode, rejected.Replayed)
	}

	// 2. Bob tops Alice up to £110.
	topUp := TransferRequest{FromAccountID: bob.ID, ToAccountID: alice.ID, Amount: topUpAmount, Currency: GBP}
	if result := transfer("top-up", topUp); result.StatusCode != http.StatusCreated {
		t.Fatalf("top-up = %d, want 201", result.StatusCode)
	}

	// 3. Retrying K1 replays the saved rejection, even though Alice could pay now.
	assertReplayOf(t, transfer("K1", pay50), rejected)

	// 4. A new key is a new attempt, and it succeeds.
	paid := transfer("K2", pay50)
	if paid.StatusCode != http.StatusCreated || paid.Replayed {
		t.Fatalf("new key = %d (replayed=%v), want a fresh 201", paid.StatusCode, paid.Replayed)
	}

	// 5. Retrying K2 replays the success: same bytes, so the same transfer_id.
	assertReplayOf(t, transfer("K2", pay50), paid)

	// Money moved exactly once.
	var transfers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transfers WHERE amount = $1`, payment).Scan(&transfers); err != nil {
		t.Fatal(err)
	}
	if transfers != 1 {
		t.Errorf("£50 transfers = %d, want exactly 1", transfers)
	}
	assertBalance(t, svc, alice, aliceStart+topUpAmount-payment)
	assertBalance(t, svc, bob, bobStart-topUpAmount+payment)
	assertReconciled(t, pool)
}

// assertReplayOf checks that got replays the first response: flagged as a
// replay, same status, byte-identical body.
func assertReplayOf(t *testing.T, got, first TransferResult) {
	t.Helper()
	if !got.Replayed || got.StatusCode != first.StatusCode || !bytes.Equal(got.Body, first.Body) {
		t.Errorf("got %d (replayed=%v) %s\nwant a replay of %d %s",
			got.StatusCode, got.Replayed, got.Body, first.StatusCode, first.Body)
	}
}

// TestTransferConcurrentOppositeDirections sends transfers both ways between
// two accounts at the same time. Without sorted lock ordering, A→B and B→A
// can deadlock (Postgres aborts one with "deadlock detected"); with it, every
// transfer succeeds and the balances add up.
func TestTransferConcurrentOppositeDirections(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	ctx := context.Background()
	const (
		start   = 10000 // £100.00 each
		perSide = 20    // goroutines sending in each direction
		amount  = 100   // £1.00 per transfer
	)
	alice := mustCreateAccount(t, svc, "Alice", GBP, start)
	bob := mustCreateAccount(t, svc, "Bob", GBP, start)

	var wg sync.WaitGroup
	send := func(key string, from, to Account) {
		req := TransferRequest{FromAccountID: from.ID, ToAccountID: to.ID, Amount: amount, Currency: GBP}
		result, err := svc.Transfer(ctx, key, req)
		if err != nil {
			t.Errorf("%s: %v", key, err) // t.Errorf is safe from goroutines; t.Fatalf is not
			return
		}
		if result.StatusCode != http.StatusCreated {
			t.Errorf("%s: status %d %s, want 201", key, result.StatusCode, result.Body)
		}
	}
	for i := range perSide {
		// wg.Go (Go 1.25+) does Add(1), starts the goroutine, and calls Done
		// when it returns.
		wg.Go(func() { send(fmt.Sprintf("alice-to-bob-%d", i), alice, bob) })
		wg.Go(func() { send(fmt.Sprintf("bob-to-alice-%d", i), bob, alice) })
	}
	wg.Wait() // block until every goroutine has finished

	// Each sent and received the same total, so both end where they started.
	assertBalance(t, svc, alice, start)
	assertBalance(t, svc, bob, start)
	var transfers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transfers WHERE amount = $1`, amount).Scan(&transfers); err != nil {
		t.Fatal(err)
	}
	if transfers != 2*perSide {
		t.Errorf("transfers = %d, want %d", transfers, 2*perSide)
	}
	assertReconciled(t, pool)
}

// referenceText shows an optional reference for comparison and messages.
func referenceText(reference *string) string {
	if reference == nil {
		return "null"
	}
	return strconv.Quote(*reference)
}

// assertBalance checks an account's current balance in the database.
func assertBalance(t *testing.T, svc *Service, account Account, want int64) {
	t.Helper()
	got, err := svc.GetAccount(context.Background(), account.ID)
	if err != nil {
		t.Fatalf("get %s: %v", account.OwnerName, err)
	}
	if got.Balance != want {
		t.Errorf("%s balance = %d, want %d", account.OwnerName, got.Balance, want)
	}
}

// mustCreateAccount opens a funded account for test setup.
func mustCreateAccount(t *testing.T, svc *Service, owner string, currency Currency, balance int64) Account {
	t.Helper()
	account, err := svc.CreateAccount(context.Background(),
		CreateAccountRequest{OwnerName: owner, Currency: currency, InitialBalance: balance})
	if err != nil {
		t.Fatalf("create %s: %v", owner, err)
	}
	return account
}

// TestTransferEnqueuesSettledEvent checks the outbox side of a transfer: a
// settled transfer writes one transfer.settled event describing it, while a
// same-key replay and a rejected transfer write nothing more.
func TestTransferEnqueuesSettledEvent(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO webhook_endpoints (url, secret, event_types)
		VALUES ('https://merchant.example/webhooks', repeat('s', 32), ARRAY[$1])`,
		EventTransferSettled); err != nil {
		t.Fatalf("insert endpoint: %v", err)
	}
	alice := mustCreateAccount(t, svc, "Alice", GBP, 1000)
	bob := mustCreateAccount(t, svc, "Bob", GBP, 0)
	const payment = 250 // £2.50; Alice can afford it, unlike the 5000 overdraft below
	pay := func(key string, amount int64) TransferResult {
		t.Helper()
		result, err := svc.Transfer(ctx, key, TransferRequest{
			FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: amount, Currency: GBP})
		if err != nil {
			t.Fatalf("Transfer %s: %v", key, err)
		}
		return result
	}

	settled := pay("event-1", payment)
	pay("event-1", payment) // same-key replay: no second event
	if rejected := pay("event-2", 5000); rejected.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("overdraft status = %d, want 422", rejected.StatusCode)
	}

	rows, err := pool.Query(ctx, `SELECT payload FROM webhook_events WHERE event_type = $1`, EventTransferSettled)
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	payloads, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("outbox has %d events, want 1 (only the settled transfer)", len(payloads))
	}

	var transfer Transfer
	var event TransferSettledEvent
	if err := json.Unmarshal(settled.Body, &transfer); err != nil {
		t.Fatalf("decode transfer: %v", err)
	}
	if err := json.Unmarshal(payloads[0], &event); err != nil {
		t.Fatalf("decode event %s: %v", payloads[0], err)
	}
	if event.ID == uuid.Nil || event.Type != EventTransferSettled || !event.CreatedAt.Equal(transfer.CreatedAt) ||
		event.Data.TransferID != transfer.TransferID || event.Data.Amount != payment {
		t.Errorf("event = %+v, want a %s event for transfer %+v", event, EventTransferSettled, transfer)
	}
}
