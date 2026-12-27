package webhook

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Config tunes the delivery engine. Zero fields take the defaults in
// NewEngine, so Config{} is a sensible production setup and tests override
// only what they need (e.g. a short PollInterval).
type Config struct {
	Workers         int           // concurrent deliveries (default 4)
	BatchSize       int           // events claimed per poll (default 10)
	PollInterval    time.Duration // wait between polls when the queue is empty (default 1s)
	DeliveryTimeout time.Duration // whole HTTP attempt, connect to last byte (default 10s)
	MaxAttempts     int           // attempts before an event is dead-lettered (default 8)
	BaseBackoff     time.Duration // delay after the first failure; doubles each time (default 1s)
	MaxBackoff      time.Duration // cap on the delay between attempts (default 10m)
}

// Engine polls the outbox and delivers due events to merchant endpoints.
type Engine struct {
	pool   *pgxpool.Pool
	client *http.Client
	config Config
}

// NewEngine fills in defaults and builds the HTTP client used for every
// delivery. Redirects are not followed: a 3xx counts as a failed attempt, so
// a merchant URL can't bounce our signed requests to another host.
func NewEngine(pool *pgxpool.Pool, config Config) *Engine {
	config.Workers = cmp.Or(config.Workers, 4)
	config.BatchSize = cmp.Or(config.BatchSize, 10)
	config.PollInterval = cmp.Or(config.PollInterval, time.Second)
	config.DeliveryTimeout = cmp.Or(config.DeliveryTimeout, 10*time.Second)
	config.MaxAttempts = cmp.Or(config.MaxAttempts, 8)
	config.BaseBackoff = cmp.Or(config.BaseBackoff, time.Second)
	config.MaxBackoff = cmp.Or(config.MaxBackoff, 10*time.Minute)
	return &Engine{
		pool: pool,
		client: &http.Client{
			Timeout: config.DeliveryTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		config: config,
	}
}

// delivery is one claimed event plus what a worker needs to send it.
type delivery struct {
	eventID uuid.UUID
	attempt int // this attempt's number (1 = first); also the claim's fencing token
	payload []byte
	url     string
	secret  string
}

// claimTimeout is how long a claimed event stays hidden from other pollers.
// It covers the worst case of one worker sending the whole batch alone, plus
// time to record results. If the process dies mid-delivery, the event simply
// becomes due again once this passes, so nothing is lost.
func (e *Engine) claimTimeout() time.Duration {
	return time.Duration(e.config.BatchSize)*e.config.DeliveryTimeout + 30*time.Second
}

// claimDue claims up to BatchSize due events in one statement. FOR UPDATE
// SKIP LOCKED lets several engines poll at once without blocking on, or
// double-claiming, each other's rows. Claiming pushes next_attempt_at forward
// and counts the attempt, then the statement commits: no transaction stays
// open while workers wait on merchants.
func (e *Engine) claimDue(ctx context.Context) ([]delivery, error) {
	rows, err := e.pool.Query(ctx, `
		WITH due AS (
			SELECT id FROM webhook_events
			WHERE status = 'PENDING' AND next_attempt_at <= now()
			ORDER BY next_attempt_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE webhook_events AS event
		SET attempts = event.attempts + 1, next_attempt_at = now() + $2::interval
		FROM due, webhook_endpoints AS endpoint
		WHERE event.id = due.id AND endpoint.id = event.endpoint_id
		RETURNING event.id, event.attempts, event.payload, endpoint.url, endpoint.secret`,
		e.config.BatchSize, e.claimTimeout())
	if err != nil {
		return nil, fmt.Errorf("claim due events: %w", err)
	}
	deliveries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (delivery, error) {
		var claimed delivery
		err := row.Scan(&claimed.eventID, &claimed.attempt, &claimed.payload, &claimed.url, &claimed.secret)
		return claimed, err
	})
	if err != nil {
		return nil, fmt.Errorf("read claimed events: %w", err)
	}
	return deliveries, nil
}

// maxResponseBytes caps how much of a merchant's response body we read. It
// is only kept for the failure reason, and a hostile or broken endpoint must
// not be able to make a worker read (or store) megabytes.
const maxResponseBytes = 1 << 10

// deliver signs and POSTs one event. Any 2xx is success; anything else (a
// 3xx, 4xx, 5xx, timeout, or connection error) is a failed attempt, returned
// as an error whose message becomes the event's last_error.
func (e *Engine) deliver(ctx context.Context, claimed delivery) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, claimed.url, bytes.NewReader(claimed.payload))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	signedAt := time.Now() // each attempt is signed afresh; the body never changes
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(TimestampHeader, strconv.FormatInt(signedAt.Unix(), 10))
	request.Header.Set(SignatureHeader, Sign(claimed.secret, signedAt, claimed.payload))
	request.Header.Set(DeliveryIDHeader, claimed.eventID.String())

	response, err := e.client.Do(request)
	if err != nil {
		return fmt.Errorf("send: %w", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes)) // best effort: only for the error message

	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	if reason := strings.TrimSpace(string(body)); reason != "" {
		return fmt.Errorf("merchant replied %s: %s", response.Status, reason)
	}
	return fmt.Errorf("merchant replied %s", response.Status)
}

// backoff returns how long to wait after a failed attempt: BaseBackoff
// doubled for each earlier attempt, capped at MaxBackoff, then "equal
// jitter" picks a random point between half and all of it. The randomness
// spreads retries out, so many events that failed together (a merchant
// outage) don't all retry at the same instant when it recovers.
func (e *Engine) backoff(attempt int) time.Duration {
	delay := e.config.BaseBackoff
	for range attempt - 1 {
		delay *= 2
		if delay >= e.config.MaxBackoff {
			delay = e.config.MaxBackoff
			break
		}
	}
	return delay/2 + rand.N(delay/2+1)
}

// errClaimSuperseded means our claim on an event expired and another worker
// re-claimed it (its attempts moved on), so our late result was not saved.
var errClaimSuperseded = errors.New("claim superseded by a newer attempt")

// recordResult saves the outcome of one attempt: DELIVERED on success,
// DEAD_LETTERED once MaxAttempts have failed, otherwise PENDING again after a
// backoff. "attempts = $2" is the fencing token: it only matches while our
// claim is the latest, like lease_version for idempotency keys.
func (e *Engine) recordResult(ctx context.Context, claimed delivery, deliveryErr error) error {
	var query string
	args := []any{claimed.eventID, claimed.attempt}
	switch {
	case deliveryErr == nil:
		query = `UPDATE webhook_events
			SET status = 'DELIVERED', delivered_at = now(), next_attempt_at = NULL, last_error = NULL
			WHERE id = $1 AND attempts = $2 AND status = 'PENDING'`
	case claimed.attempt >= e.config.MaxAttempts:
		query = `UPDATE webhook_events
			SET status = 'DEAD_LETTERED', next_attempt_at = NULL, last_error = $3
			WHERE id = $1 AND attempts = $2 AND status = 'PENDING'`
		args = append(args, lastErrorText(deliveryErr))
	default:
		query = `UPDATE webhook_events
			SET next_attempt_at = now() + $3::interval, last_error = $4
			WHERE id = $1 AND attempts = $2 AND status = 'PENDING'`
		args = append(args, e.backoff(claimed.attempt), lastErrorText(deliveryErr))
	}

	tag, err := e.pool.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("record result for event %s: %w", claimed.eventID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("event %s attempt %d: %w", claimed.eventID, claimed.attempt, errClaimSuperseded)
	}
	return nil
}

// lastErrorText makes a failure message safe to store in a TEXT column:
// Postgres rejects invalid UTF-8 and NUL bytes, which a merchant's response
// body (quoted in the message) may contain.
func lastErrorText(err error) string {
	return strings.ReplaceAll(strings.ToValidUTF8(err.Error(), "�"), "\x00", "")
}

// Run polls and delivers until ctx is cancelled, then shuts down gracefully:
// it stops claiming, lets each worker finish the delivery it is on, and
// returns nil. A temporary database outage is logged and retried rather than
// stopping the engine; the error result lets Run join main.go's errgroup.
func (e *Engine) Run(ctx context.Context) error {
	// Unbuffered: the poller hands an event over only when a worker is free,
	// so claimed events never sit waiting in a queue.
	jobs := make(chan delivery)

	// Workers finish their current attempt even after ctx is cancelled; the
	// HTTP client's DeliveryTimeout and Postgres's statement_timeout bound it.
	workCtx := context.WithoutCancel(ctx)
	var wg sync.WaitGroup
	for range e.config.Workers {
		wg.Go(func() {
			for claimed := range jobs {
				e.process(workCtx, claimed)
			}
		})
	}
	defer wg.Wait()   // runs second: wait for in-flight deliveries
	defer close(jobs) // runs first: workers' range loops end once idle

	slog.InfoContext(ctx, "webhook engine started", "workers", e.config.Workers)
	for {
		deliveries, err := e.claimDue(ctx)
		if err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "claim webhook events", "err", err)
		}
		for _, claimed := range deliveries {
			select {
			case jobs <- claimed:
			case <-ctx.Done():
				return nil // unsent claims become due again after claimTimeout
			}
		}
		if len(deliveries) == e.config.BatchSize {
			continue // a full batch: more may be due, so poll again at once
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.config.PollInterval):
		}
	}
}

// process makes one delivery attempt and records its outcome.
func (e *Engine) process(ctx context.Context, claimed delivery) {
	deliveryErr := e.deliver(ctx, claimed)
	if err := e.recordResult(ctx, claimed, deliveryErr); err != nil {
		slog.ErrorContext(ctx, "record webhook result", "event_id", claimed.eventID, "err", err)
		return
	}
	if deliveryErr != nil {
		slog.WarnContext(ctx, "webhook attempt failed",
			"event_id", claimed.eventID, "attempt", claimed.attempt, "err", deliveryErr)
		return
	}
	slog.InfoContext(ctx, "webhook delivered", "event_id", claimed.eventID, "attempt", claimed.attempt)
}
