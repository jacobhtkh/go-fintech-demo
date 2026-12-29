package ledger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

// goroutines is how many transfers each stress scenario fires at once.
const goroutines = 50

// fireTogether runs attempt(i) for i in [0, goroutines) on separate
// goroutines, released at the same instant so they really contend, and
// returns every result once all have finished. Each goroutine writes only
// its own slot, so the slices need no lock.
func fireTogether(attempt func(i int) (TransferResult, error)) ([]TransferResult, []error) {
	results := make([]TransferResult, goroutines)
	errs := make([]error, goroutines)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Go(func() {
			<-start // wait for the starting gun
			results[i], errs[i] = attempt(i)
		})
	}
	close(start) // release all of them at once
	wg.Wait()
	return results, errs
}

// TestStressOverdraft: 50 transfers of £10 race to spend Alice's £100.
// Row locking must let exactly 10 through; the other 40 must be rejected
// with insufficient_funds, and her balance must never go below zero.
func TestStressOverdraft(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	alice := mustCreateAccount(t, svc, "Alice", GBP, 10_000) // £100.00
	bob := mustCreateAccount(t, svc, "Bob", GBP, 0)
	const payment = 1_000 // £10.00, so only 10 can succeed

	results, errs := fireTogether(func(i int) (TransferResult, error) {
		return svc.Transfer(context.Background(), fmt.Sprintf("overdraft-%d", i),
			TransferRequest{FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: payment, Currency: GBP})
	})

	statusCounts := map[int]int{}
	for i, result := range results {
		if errs[i] != nil {
			t.Errorf("transfer %d: unexpected error %v", i, errs[i])
			continue
		}
		statusCounts[result.StatusCode]++
	}
	if statusCounts[http.StatusCreated] != 10 || statusCounts[http.StatusUnprocessableEntity] != 40 {
		t.Errorf("status counts = %v, want 10 × 201 and 40 × 422", statusCounts)
	}
	assertBalance(t, svc, alice, 0)
	assertBalance(t, svc, bob, 10_000)
	assertReconciled(t, pool)
}

// TestStressOppositeDirections: 25 transfers Alice → Bob and 25 Bob → Alice,
// all at once. Each locks both accounts; if they locked in request order,
// A→B and B→A would each hold one lock and wait for the other (a deadlock,
// which Postgres breaks by failing one with SQLSTATE 40P01). Locking in
// sorted UUID order means every transfer must succeed.
func TestStressOppositeDirections(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	alice := mustCreateAccount(t, svc, "Alice", GBP, 10_000)
	bob := mustCreateAccount(t, svc, "Bob", GBP, 10_000)

	results, errs := fireTogether(func(i int) (TransferResult, error) {
		from, to := alice, bob
		if i%2 == 1 {
			from, to = bob, alice
		}
		return svc.Transfer(context.Background(), fmt.Sprintf("opposite-%d", i),
			TransferRequest{FromAccountID: from.ID, ToAccountID: to.ID, Amount: 100, Currency: GBP})
	})

	for i, result := range results {
		if errs[i] != nil || result.StatusCode != http.StatusCreated {
			t.Errorf("transfer %d = %d, err %v; want 201", i, result.StatusCode, errs[i])
		}
	}
	assertBalance(t, svc, alice, 10_000) // 25 out, 25 in
	assertBalance(t, svc, bob, 10_000)
	assertReconciled(t, pool)
}

// TestStressSameKey: 50 identical requests share one Idempotency-Key, as if
// a client retried furiously. Exactly one may run the transfer; every other
// attempt must either replay its saved response byte-for-byte or be told
// the first is still in progress (409). The money moves once.
func TestStressSameKey(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	alice := mustCreateAccount(t, svc, "Alice", GBP, 10_000)
	bob := mustCreateAccount(t, svc, "Bob", GBP, 0)
	req := TransferRequest{FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: 1_000, Currency: GBP}

	results, errs := fireTogether(func(int) (TransferResult, error) {
		return svc.Transfer(context.Background(), "same-key", req)
	})

	var fresh []TransferResult
	var replays []TransferResult
	inProgress := 0
	for i, result := range results {
		switch {
		case errors.Is(errs[i], ErrIdempotencyInProgress):
			inProgress++
		case errs[i] != nil || result.StatusCode != http.StatusCreated:
			t.Errorf("attempt %d = %d, err %v; want 201 or in-progress", i, result.StatusCode, errs[i])
		case result.Replayed:
			replays = append(replays, result)
		default:
			fresh = append(fresh, result)
		}
	}
	if len(fresh) != 1 {
		t.Fatalf("%d attempts ran the transfer, want exactly 1 (%d replays, %d in progress)", len(fresh), len(replays), inProgress)
	}
	// The burst usually finishes while the first is still running (all 409s),
	// so one late retry guarantees the replay path is checked too.
	late, err := svc.Transfer(context.Background(), "same-key", req)
	if err != nil || !late.Replayed {
		t.Errorf("late retry = %+v, err %v; want a replay", late, err)
	}
	for _, replay := range append(replays, late) {
		if !bytes.Equal(replay.Body, fresh[0].Body) {
			t.Errorf("replay body %s differs from the original %s", replay.Body, fresh[0].Body)
		}
	}
	t.Logf("1 ran, %d replayed, %d told in progress", len(replays), inProgress)

	var transfers int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM transfers WHERE from_account_id = $1`, alice.ID).Scan(&transfers); err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if transfers != 1 {
		t.Errorf("%d transfers recorded, want 1", transfers)
	}
	assertBalance(t, svc, alice, 9_000)
	assertBalance(t, svc, bob, 1_000)
	assertReconciled(t, pool)
}
