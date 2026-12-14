package ledger

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

// One key and two fingerprints, standing in for "the same request" and "a
// different request" sent with that key.
const (
	testKey      = "key-1"
	sameRequest  = "hash-of-request-a"
	otherRequest = "hash-of-request-b"
)

// mustClaim claims testKey for sameRequest and stops the test if it can't.
func mustClaim(t *testing.T, svc *Service) lease {
	t.Helper()
	claimed, saved, err := svc.claimIdempotencyKey(context.Background(), testKey, sameRequest)
	if err != nil || saved != nil {
		t.Fatalf("setup claim: lease=%+v saved=%+v err=%v", claimed, saved, err)
	}
	return claimed
}

// expireLease moves testKey's lease into the past, as if leaseDuration elapsed.
func expireLease(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`UPDATE idempotency_keys SET locked_until = now() - interval '1 second' WHERE key = $1`, testKey)
	if err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

// savedBody is the response every completing setup stores, so replays can be
// compared byte-for-byte.
const savedBody = `{"result":"saved"}`

// mustComplete finishes claimed with statusCode, as the transfer flow does.
func mustComplete(t *testing.T, svc *Service, claimed lease, statusCode int) {
	t.Helper()
	if err := svc.saveRejection(context.Background(), claimed, statusCode, []byte(savedBody)); err != nil {
		t.Fatalf("setup complete: %v", err)
	}
}

func TestClaimIdempotencyKey(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name          string
		setup         func(t *testing.T, svc *Service, pool *pgxpool.Pool) // puts testKey into a state
		hash          string                                               // the claiming request
		wantVersion   int64                                                // 0 = no lease granted
		wantSavedCode int                                                  // 0 = nothing to replay
		wantErr       error
	}{
		{name: "new key", hash: sameRequest, wantVersion: 1},
		{name: "live lease, same request", hash: sameRequest, wantErr: ErrIdempotencyInProgress,
			setup: func(t *testing.T, svc *Service, _ *pgxpool.Pool) { mustClaim(t, svc) }},
		{name: "live lease, different request", hash: otherRequest, wantErr: ErrIdempotencyKeyReused,
			setup: func(t *testing.T, svc *Service, _ *pgxpool.Pool) { mustClaim(t, svc) }},
		{name: "expired lease, same request: taken over", hash: sameRequest, wantVersion: 2,
			setup: func(t *testing.T, svc *Service, pool *pgxpool.Pool) { mustClaim(t, svc); expireLease(t, pool) }},
		{name: "expired lease, different request", hash: otherRequest, wantErr: ErrIdempotencyKeyReused,
			setup: func(t *testing.T, svc *Service, pool *pgxpool.Pool) { mustClaim(t, svc); expireLease(t, pool) }},
		{name: "released lease: claimable at once", hash: sameRequest, wantVersion: 2,
			setup: func(t *testing.T, svc *Service, _ *pgxpool.Pool) {
				if err := svc.releaseIdempotencyKey(ctx, mustClaim(t, svc)); err != nil {
					t.Fatalf("setup release: %v", err)
				}
			}},
		{name: "completed: response replayed", hash: sameRequest, wantSavedCode: 201,
			setup: func(t *testing.T, svc *Service, _ *pgxpool.Pool) { mustComplete(t, svc, mustClaim(t, svc), 201) }},
		{name: "saved rejection: replayed, not retried", hash: sameRequest, wantSavedCode: 422,
			setup: func(t *testing.T, svc *Service, _ *pgxpool.Pool) { mustComplete(t, svc, mustClaim(t, svc), 422) }},
		{name: "completed, different request", hash: otherRequest, wantErr: ErrIdempotencyKeyReused,
			setup: func(t *testing.T, svc *Service, _ *pgxpool.Pool) { mustComplete(t, svc, mustClaim(t, svc), 201) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			svc := NewService(pool)
			if tc.setup != nil {
				tc.setup(t, svc, pool)
			}

			claimed, saved, err := svc.claimIdempotencyKey(ctx, testKey, tc.hash)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("claim error = %v, want %v", err, tc.wantErr)
			}
			if claimed.version != tc.wantVersion {
				t.Errorf("lease version = %d, want %d", claimed.version, tc.wantVersion)
			}
			gotSavedCode := 0
			if saved != nil {
				gotSavedCode = saved.statusCode
				if string(saved.body) != savedBody {
					t.Errorf("replayed body = %s, want %s", saved.body, savedBody)
				}
			}
			if gotSavedCode != tc.wantSavedCode {
				t.Errorf("replayed status = %d, want %d", gotSavedCode, tc.wantSavedCode)
			}
		})
	}
}

// TestIdempotencyFencing plays out the zombie scenario: worker A claims the
// key, stalls past its lease, and worker B takes over. A's late actions must
// not disturb B, and only B's response may be stored.
func TestIdempotencyFencing(t *testing.T) {
	pool := testdb.New(t)
	svc := NewService(pool)
	ctx := context.Background()

	zombie := mustClaim(t, svc) // A: version 1
	expireLease(t, pool)
	takeover := mustClaim(t, svc) // B: version 2

	// A's late release must not unlock B's live lease.
	if err := svc.releaseIdempotencyKey(ctx, zombie); err != nil {
		t.Fatalf("stale release: %v", err)
	}
	if _, _, err := svc.claimIdempotencyKey(ctx, testKey, sameRequest); !errors.Is(err, ErrIdempotencyInProgress) {
		t.Fatalf("claim after stale release: error = %v, want %v", err, ErrIdempotencyInProgress)
	}

	// A's late completion is fenced off and its transaction rolled back.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = completeIdempotencyKey(ctx, tx, zombie, 201, []byte(`{"by":"zombie"}`))
	_ = tx.Rollback(ctx)
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("zombie complete: error = %v, want %v", err, ErrLeaseLost)
	}

	// B completes normally, and retries replay B's response, never A's.
	mustComplete(t, svc, takeover, 201)
	_, saved, err := svc.claimIdempotencyKey(ctx, testKey, sameRequest)
	if err != nil || saved == nil {
		t.Fatalf("claim after completion: saved=%+v err=%v, want a replay", saved, err)
	}
	if saved.statusCode != 201 || string(saved.body) != savedBody {
		t.Errorf("replayed %d %s, want 201 %s", saved.statusCode, saved.body, savedBody)
	}
}
