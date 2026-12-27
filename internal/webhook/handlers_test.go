package webhook

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/httpapi"
	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

// newAPI serves the webhook routes over real HTTP, as main.go will (minus
// the API key check, which ledger's tests cover).
func newAPI(t *testing.T, pool *pgxpool.Pool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	NewHandler(pool, []string{testEventType}).RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// post sends a JSON body and returns the response with its body read.
func post(t *testing.T, server *httptest.Server, path, body string) (*http.Response, []byte) {
	t.Helper()
	resp, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp, respBody
}

// TestCreateEndpoint is the happy path: 201, a fresh 64-hex-character secret
// that appears only at the top level of the response, a normalised URL, and
// a database row that matches what was returned.
func TestCreateEndpoint(t *testing.T) {
	pool := testdb.New(t)
	server := newAPI(t, pool)

	resp, body := post(t, server, "/webhooks", `{"url": "HTTPS://Shop.example/hooks", "event_types": ["transfer.settled"]}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", resp.StatusCode, body)
	}
	var created CreateWebhookEndpointResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if _, err := hex.DecodeString(created.Secret); err != nil || len(created.Secret) != 64 {
		t.Errorf("secret = %q, want 64 hex characters", created.Secret)
	}
	if count := bytes.Count(body, []byte(created.Secret)); count != 1 {
		t.Errorf("secret appears %d times in the response, want once (top level only)", count)
	}
	endpoint := created.Endpoint
	if endpoint.ID == uuid.Nil || endpoint.URL != "https://Shop.example/hooks" ||
		!slices.Equal(endpoint.EventTypes, []string{testEventType}) || !endpoint.Active || endpoint.CreatedAt.IsZero() {
		t.Errorf("endpoint = %+v, want an active endpoint at https://Shop.example/hooks for %s", endpoint, testEventType)
	}

	var stored WebhookEndpoint
	if err := pool.QueryRow(t.Context(), `
		SELECT url, secret, event_types, active FROM webhook_endpoints WHERE id = $1`, endpoint.ID).
		Scan(&stored.URL, &stored.Secret, &stored.EventTypes, &stored.Active); err != nil {
		t.Fatalf("read stored endpoint: %v", err)
	}
	if stored.URL != endpoint.URL || stored.Secret != created.Secret ||
		!slices.Equal(stored.EventTypes, endpoint.EventTypes) || !stored.Active {
		t.Errorf("stored = %+v, want it to match the response", stored)
	}
}

// assertError fails the test unless the response has wantStatus and an
// ErrorResponse body carrying wantCode.
func assertError(t *testing.T, resp *http.Response, body []byte, wantStatus int, wantCode httpapi.ErrorCode) {
	t.Helper()
	var errorBody httpapi.ErrorResponse
	if err := json.Unmarshal(body, &errorBody); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	if resp.StatusCode != wantStatus || errorBody.Code != wantCode {
		t.Errorf("got %d %s (%q), want %d %s", resp.StatusCode, errorBody.Code, errorBody.Message, wantStatus, wantCode)
	}
}

// TestCreateEndpointRejects checks that each invalid registration gets 400
// invalid_request and that nothing is stored.
func TestCreateEndpointRejects(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"relative url", `{"url": "shop.example/hooks", "event_types": ["transfer.settled"]}`},
		{"ftp url", `{"url": "ftp://shop.example/hooks", "event_types": ["transfer.settled"]}`},
		{"url without host", `{"url": "http://", "event_types": ["transfer.settled"]}`},
		{"no event types", `{"url": "https://shop.example/hooks", "event_types": []}`},
		{"unknown event type", `{"url": "https://shop.example/hooks", "event_types": ["transfer.setled"]}`},
		{"duplicate event type", `{"url": "https://shop.example/hooks", "event_types": ["transfer.settled", "transfer.settled"]}`},
		{"client-chosen secret", `{"url": "https://shop.example/hooks", "event_types": ["transfer.settled"], "secret": "mine"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			resp, body := post(t, newAPI(t, pool), "/webhooks", tc.body)
			assertError(t, resp, body, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest)

			var count int
			if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM webhook_endpoints`).Scan(&count); err != nil {
				t.Fatalf("count endpoints: %v", err)
			}
			if count != 0 {
				t.Errorf("%d endpoints stored, want 0", count)
			}
		})
	}
}

// insertEventIn adds one outbox event and then applies setColumns (an SQL
// SET list) to put it in the state a test starts from.
func insertEventIn(t *testing.T, pool *pgxpool.Pool, setColumns string) uuid.UUID {
	t.Helper()
	endpointID := insertEndpoint(t, pool, true, testEventType)
	var eventID uuid.UUID
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO webhook_events (endpoint_id, event_type, payload) VALUES ($1, $2, '{}')
		RETURNING id`, endpointID, testEventType).Scan(&eventID); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE webhook_events SET `+setColumns+` WHERE id = $1`, eventID); err != nil {
		t.Fatalf("set event state: %v", err)
	}
	return eventID
}

// nextAttemptAt reads an event's next_attempt_at (nil when NULL).
func nextAttemptAt(t *testing.T, pool *pgxpool.Pool, eventID uuid.UUID) *time.Time {
	t.Helper()
	var next *time.Time
	if err := pool.QueryRow(t.Context(), `SELECT next_attempt_at FROM webhook_events WHERE id = $1`, eventID).Scan(&next); err != nil {
		t.Fatalf("read next_attempt_at: %v", err)
	}
	return next
}

// TestReplay checks every starting status: a finished event (dead-lettered
// or delivered) is reset to PENDING, due now, with a fresh retry budget; a
// PENDING one is already queued, so it is left exactly as it was.
func TestReplay(t *testing.T) {
	tests := []struct {
		name         string
		setColumns   string // the event's starting state
		wantAttempts int
		wantReset    bool // false: the event must be unchanged
	}{
		{"dead-lettered", `status = 'DEAD_LETTERED', attempts = 3, next_attempt_at = NULL, last_error = 'merchant replied 500 Internal Server Error'`, 0, true},
		{"delivered", `status = 'DELIVERED', attempts = 1, next_attempt_at = NULL, delivered_at = now()`, 0, true},
		{"already pending", `attempts = 2, next_attempt_at = now() + interval '1 minute', last_error = 'merchant replied 503 Service Unavailable'`, 2, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			eventID := insertEventIn(t, pool, tc.setColumns)
			before := nextAttemptAt(t, pool, eventID)

			resp, body := post(t, newAPI(t, pool), "/webhook-events/"+eventID.String()+"/replay", "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", resp.StatusCode, body)
			}
			var replayed ReplayResponse
			if err := json.Unmarshal(body, &replayed); err != nil {
				t.Fatalf("decode response: %v", err)
			}

			after := waitForStatus(t, pool, eventID, EventPending) // already PENDING: returns at once
			next := nextAttemptAt(t, pool, eventID)
			if replayed.EventID != eventID || replayed.Status != EventPending || !replayed.NextAttemptAt.Equal(*next) {
				t.Errorf("response = %+v, want event %s PENDING at %s", replayed, eventID, next)
			}
			if after.attempts != tc.wantAttempts || after.delivered {
				t.Errorf("attempts = %d, delivered = %t; want %d, false", after.attempts, after.delivered, tc.wantAttempts)
			}
			if tc.wantReset && (after.lastError != nil || next.After(time.Now())) {
				t.Errorf("last_error = %v, next_attempt_at = %s; want NULL and due now", after.lastError, next)
			}
			if !tc.wantReset && (after.lastError == nil || !next.Equal(*before)) {
				t.Errorf("last_error = %v, next_attempt_at = %s; want both unchanged (next %s)", after.lastError, next, before)
			}
		})
	}
}

// TestReplayRejects covers event IDs that can't be replayed.
func TestReplayRejects(t *testing.T) {
	tests := []struct {
		name       string
		eventID    string
		wantStatus int
		wantCode   httpapi.ErrorCode
	}{
		{"unknown event", uuid.NewString(), http.StatusNotFound, httpapi.ErrCodeEventNotFound},
		{"id not a UUID", "not-a-uuid", http.StatusBadRequest, httpapi.ErrCodeInvalidRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := post(t, newAPI(t, testdb.New(t)), "/webhook-events/"+tc.eventID+"/replay", "")
			assertError(t, resp, body, tc.wantStatus, tc.wantCode)
		})
	}
}
