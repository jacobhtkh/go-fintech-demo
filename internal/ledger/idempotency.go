package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// leaseDuration is how long a claim on an Idempotency-Key is exclusive.
// Request timeouts are shorter, so a healthy worker finishes or gives up
// before anyone else can take the key over.
const leaseDuration = 30 * time.Second

var (
	// ErrIdempotencyInProgress: another request holds a live lease on the key.
	// Handlers map it to 409 idempotency_conflict with Retry-After.
	ErrIdempotencyInProgress = errors.New("idempotency key is being processed")

	// ErrIdempotencyKeyReused: the key was first used with a different request.
	// Retrying can never succeed, so handlers map it to 422.
	ErrIdempotencyKeyReused = errors.New("idempotency key reused with a different request")

	// ErrLeaseLost: someone re-claimed the key after our lease expired (the
	// fencing token no longer matches). The caller must roll back.
	ErrLeaseLost = errors.New("idempotency lease lost")
)

// lease is a successful claim: permission to run the operation once.
type lease struct {
	key     string
	version int64 // fencing token; must still match when completing
}

// savedResponse is a completed key's stored reply, replayed byte-for-byte.
type savedResponse struct {
	statusCode int
	body       []byte
}

// hashRequest fingerprints a request so a reused key with a different request
// can be detected. It hashes the decoded struct re-encoded as JSON (fixed
// field order), so whitespace or key order in the client's JSON don't matter.
func hashRequest(req any) (string, error) {
	canonicalJSON, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("hash request: %w", err)
	}
	sum := sha256.Sum256(canonicalJSON)
	return hex.EncodeToString(sum[:]), nil
}

// claimIdempotencyKey tries to take an exclusive lease on key. It runs on the
// pool, not in the caller's transaction, so the claim is committed at once and
// visible to concurrent requests. A brand-new key is inserted with
// lease_version 1; an IN_PROGRESS key whose lease has expired is taken over by
// bumping lease_version, which fences off the previous holder.
func (s *Service) claimIdempotencyKey(ctx context.Context, key, requestHash string) (lease, *savedResponse, error) {
	var version int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO idempotency_keys (key, request_hash, locked_until)
		VALUES ($1, $2, now() + make_interval(secs => $3))
		ON CONFLICT (key) DO UPDATE
			SET locked_until = EXCLUDED.locked_until,
			    lease_version = idempotency_keys.lease_version + 1
			WHERE idempotency_keys.status = 'IN_PROGRESS'
			  AND idempotency_keys.locked_until <= now()
			  AND idempotency_keys.request_hash = EXCLUDED.request_hash
		RETURNING lease_version`,
		key, requestHash, leaseDuration.Seconds(),
	).Scan(&version)

	if errors.Is(err, pgx.ErrNoRows) {
		return s.explainFailedClaim(ctx, key, requestHash)
	}
	if err != nil {
		return lease{}, nil, fmt.Errorf("claim idempotency key: %w", err)
	}
	return lease{key: key, version: version}, nil, nil
}

// explainFailedClaim reads the key that claimIdempotencyKey could not take and
// reports why: a different request reused it, it already finished (replay the
// saved response), or another request still holds a live lease.
func (s *Service) explainFailedClaim(ctx context.Context, key, requestHash string) (lease, *savedResponse, error) {
	var (
		storedHash   string
		status       string
		responseCode *int // NULL until COMPLETED
		responseBody []byte
	)
	err := s.pool.QueryRow(ctx, `
		SELECT request_hash, status, response_code, response_body
		FROM idempotency_keys WHERE key = $1`, key,
	).Scan(&storedHash, &status, &responseCode, &responseBody)
	if errors.Is(err, pgx.ErrNoRows) {
		// Keys are never deleted today, but a future cleanup job could remove
		// one between our two queries. The client's retry will claim it fresh.
		return lease{}, nil, ErrIdempotencyInProgress
	}
	if err != nil {
		return lease{}, nil, fmt.Errorf("read idempotency key: %w", err)
	}

	switch {
	case storedHash != requestHash:
		return lease{}, nil, ErrIdempotencyKeyReused
	case status == "COMPLETED":
		// The migration's CHECK guarantees COMPLETED rows have a response.
		return lease{}, &savedResponse{statusCode: *responseCode, body: responseBody}, nil
	default:
		return lease{}, nil, ErrIdempotencyInProgress
	}
}

// completeIdempotencyKey stores the response for claimed.key inside tx, the same
// transaction as the operation itself, so the result and the saved response
// commit together or not at all. The lease_version check is the fencing token:
// if another request has re-claimed the key since our lease expired, no row
// matches and ErrLeaseLost tells the caller to roll back its work.
func completeIdempotencyKey(ctx context.Context, tx pgx.Tx, claimed lease, statusCode int, body []byte) error {
	tag, err := tx.Exec(ctx, `
		UPDATE idempotency_keys
		SET status = 'COMPLETED', response_code = $2, response_body = $3
		WHERE key = $1 AND lease_version = $4`,
		claimed.key, statusCode, body, claimed.version)
	if err != nil {
		return fmt.Errorf("complete idempotency key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// releaseIdempotencyKey ends our lease early after the operation failed without
// completing, so the client's retry can claim the key at once instead of
// waiting out leaseDuration. If someone else already re-claimed the key, the
// version no longer matches and this harmlessly does nothing.
func (s *Service) releaseIdempotencyKey(ctx context.Context, claimed lease) error {
	// The request's ctx may already be cancelled (often the reason we failed),
	// so detach from it but keep a short timeout of our own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()

	_, err := s.pool.Exec(ctx, `
		UPDATE idempotency_keys SET locked_until = now()
		WHERE key = $1 AND lease_version = $2 AND status = 'IN_PROGRESS'`,
		claimed.key, claimed.version)
	if err != nil {
		return fmt.Errorf("release idempotency key: %w", err)
	}
	return nil
}

// saveRejection records a business rejection (e.g. insufficient funds) as the
// key's final response, so every retry with this key gets the same answer even
// if a later retry would now succeed: one key, one outcome. The operation's
// own transaction has already rolled back, so this commits in a fresh one.
func (s *Service) saveRejection(ctx context.Context, claimed lease, statusCode int, body []byte) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("save rejection: begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := completeIdempotencyKey(ctx, tx, claimed, statusCode, body); err != nil {
		return err // may be ErrLeaseLost: the new owner decides the outcome
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("save rejection: commit: %w", err)
	}
	return nil
}
