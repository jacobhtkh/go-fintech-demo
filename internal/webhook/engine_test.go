package webhook

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

// attempt is one request the fake merchant received.
type attempt struct {
	header    http.Header
	body      []byte
	verifyErr error // result of checking the signature, as a real merchant would
}

// merchant is a fake webhook receiver: a real HTTP server that verifies each
// request's signature with testSecret and replies with scripted statuses.
type merchant struct {
	server   *httptest.Server
	statuses []int // reply to attempt 1, 2, ...; the last one repeats forever

	mu       sync.Mutex // the engine's workers call the handler concurrently
	attempts []attempt
}

func newMerchant(t *testing.T, statuses ...int) *merchant {
	t.Helper()
	m := &merchant{statuses: statuses}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		verifyErr := Verify(testSecret, r.Header.Get(TimestampHeader), r.Header.Get(SignatureHeader), body, time.Now())

		m.mu.Lock()
		status := m.statuses[min(len(m.attempts), len(m.statuses)-1)]
		m.attempts = append(m.attempts, attempt{header: r.Header.Clone(), body: body, verifyErr: verifyErr})
		m.mu.Unlock()

		w.WriteHeader(status)
	}))
	t.Cleanup(m.server.Close)
	return m
}

// received returns a copy of the attempts so far, safe to read while the
// engine is still running.
func (m *merchant) received() []attempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.attempts)
}

// fastConfig makes retries take milliseconds instead of seconds.
var fastConfig = Config{
	PollInterval:    10 * time.Millisecond,
	DeliveryTimeout: 2 * time.Second,
	MaxAttempts:     3,
	BaseBackoff:     time.Millisecond,
	MaxBackoff:      5 * time.Millisecond,
}

// enqueueTo subscribes an endpoint at url and enqueues one event for it
// through the real Enqueue, returning the outbox row's ID.
func enqueueTo(t *testing.T, pool *pgxpool.Pool, url string, payload []byte) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	var endpointID, eventID uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO webhook_endpoints (url, secret, event_types) VALUES ($1, $2, $3) RETURNING id`,
		url, testSecret, []string{testEventType}).Scan(&endpointID); err != nil {
		t.Fatalf("insert endpoint: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) // does nothing once committed
	if _, err := Enqueue(ctx, tx, testEventType, payload); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM webhook_events WHERE endpoint_id = $1`, endpointID).Scan(&eventID); err != nil {
		t.Fatalf("find event: %v", err)
	}
	return eventID
}

// startEngine runs the engine in the background for the rest of the test.
// Cleanup cancels it and checks Run returns promptly: graceful shutdown.
func startEngine(t *testing.T, pool *pgxpool.Pool, config Config) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewEngine(pool, config).Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Run did not return within 5s of cancel")
		}
	})
}

// eventState is the part of an outbox row the engine changes.
type eventState struct {
	status    EventStatus
	attempts  int
	lastError *string
	delivered bool // delivered_at is set
	scheduled bool // next_attempt_at is set
}

// waitForStatus re-reads the event until it reaches want, failing after 5s.
// The engine works in the background, so tests wait for its result.
func waitForStatus(t *testing.T, pool *pgxpool.Pool, eventID uuid.UUID, want EventStatus) eventState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var state eventState
		if err := pool.QueryRow(t.Context(), `
			SELECT status, attempts, last_error, delivered_at IS NOT NULL, next_attempt_at IS NOT NULL
			FROM webhook_events WHERE id = $1`, eventID).
			Scan(&state.status, &state.attempts, &state.lastError, &state.delivered, &state.scheduled); err != nil {
			t.Fatalf("read event: %v", err)
		}
		if state.status == want {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("event status = %s after 5s, want %s (state %+v)", state.status, want, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestEngineDelivers is the happy path: one event, a merchant that replies
// 200, and a signed request carrying the exact payload and our delivery ID.
func TestEngineDelivers(t *testing.T) {
	pool := testdb.New(t)
	shop := newMerchant(t, http.StatusOK)
	payload := []byte(`{"id":"evt_happy","type":"transfer.settled"}`)
	eventID := enqueueTo(t, pool, shop.server.URL, payload)
	startEngine(t, pool, fastConfig)

	state := waitForStatus(t, pool, eventID, EventDelivered)
	if want := (eventState{status: EventDelivered, attempts: 1, delivered: true}); state != want {
		t.Errorf("event = %+v, want %+v", state, want)
	}

	got := shop.received()
	if len(got) != 1 {
		t.Fatalf("merchant got %d requests, want 1", len(got))
	}
	if got[0].verifyErr != nil {
		t.Errorf("merchant rejected the signature: %v", got[0].verifyErr)
	}
	if !bytes.Equal(got[0].body, payload) {
		t.Errorf("body = %s, want %s", got[0].body, payload)
	}
	if id := got[0].header.Get(DeliveryIDHeader); id != eventID.String() {
		t.Errorf("%s = %q, want %q", DeliveryIDHeader, id, eventID)
	}
}

// TestEngineRetries covers failed attempts: a merchant that recovers gets the
// event on a later attempt, and one that never recovers sends it to the DLQ
// after MaxAttempts, with the last failure saved for whoever replays it.
func TestEngineRetries(t *testing.T) {
	tests := []struct {
		name          string
		statuses      []int // merchant's reply to attempt 1, 2, ...
		wantStatus    EventStatus
		wantLastError string // "" means last_error is NULL
	}{
		{"recovers on attempt 3", []int{503, 503, 200}, EventDelivered, ""},
		{"never recovers", []int{500}, EventDeadLettered, "500 Internal Server Error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			shop := newMerchant(t, tc.statuses...)
			eventID := enqueueTo(t, pool, shop.server.URL, []byte(`{"id":"evt_retry"}`))
			startEngine(t, pool, fastConfig)

			state := waitForStatus(t, pool, eventID, tc.wantStatus)
			if state.attempts != fastConfig.MaxAttempts || state.scheduled {
				t.Errorf("attempts = %d, scheduled = %t; want %d, false", state.attempts, state.scheduled, fastConfig.MaxAttempts)
			}
			if state.delivered != (tc.wantStatus == EventDelivered) {
				t.Errorf("delivered = %t for status %s", state.delivered, state.status)
			}
			switch {
			case tc.wantLastError == "" && state.lastError != nil:
				t.Errorf("last_error = %q, want NULL", *state.lastError)
			case tc.wantLastError != "" && (state.lastError == nil || !strings.Contains(*state.lastError, tc.wantLastError)):
				t.Errorf("last_error = %v, want it to mention %q", state.lastError, tc.wantLastError)
			}

			got := shop.received()
			if len(got) != fastConfig.MaxAttempts {
				t.Errorf("merchant got %d requests, want %d", len(got), fastConfig.MaxAttempts)
			}
			for i, request := range got {
				if request.verifyErr != nil {
					t.Errorf("attempt %d: merchant rejected the signature: %v", i+1, request.verifyErr)
				}
			}
		})
	}
}
