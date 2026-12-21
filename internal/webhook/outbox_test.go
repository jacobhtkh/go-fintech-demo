package webhook

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

// TestMain starts one PostgreSQL container for every test in this package.
func TestMain(m *testing.M) { os.Exit(testdb.Run(m)) }

// testEventType is the event type every test here enqueues and subscribes to.
// It is a literal because this package must not import ledger.
const testEventType = "transfer.settled"

// testSecret satisfies the schema's 32-character minimum for HMAC keys.
var testSecret = strings.Repeat("s", 32)

// insertEndpoint adds a webhook endpoint directly in the database and returns
// its ID, so tests can set up subscriptions without going through the API.
func insertEndpoint(t *testing.T, pool *pgxpool.Pool, active bool, eventTypes ...string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(t.Context(), `
		INSERT INTO webhook_endpoints (url, secret, event_types, active)
		VALUES ('https://merchant.example/webhooks', $1, $2, $3)
		RETURNING id`,
		testSecret, eventTypes, active).Scan(&id)
	if err != nil {
		t.Fatalf("insert endpoint: %v", err)
	}
	return id
}

// assertOutbox checks that webhook_events holds exactly one row per endpoint
// in wantEndpoints, each a fresh PENDING testEventType event that is due now
// and carries payload byte for byte.
func assertOutbox(t *testing.T, pool *pgxpool.Pool, payload []byte, wantEndpoints []uuid.UUID) {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT endpoint_id, event_type, payload, status, attempts, next_attempt_at <= now()
		FROM webhook_events`)
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	defer rows.Close()

	var gotEndpoints []uuid.UUID
	for rows.Next() {
		var (
			endpointID uuid.UUID
			eventType  string
			stored     []byte
			status     EventStatus
			attempts   int
			due        bool
		)
		if err := rows.Scan(&endpointID, &eventType, &stored, &status, &attempts, &due); err != nil {
			t.Fatalf("scan outbox row: %v", err)
		}
		gotEndpoints = append(gotEndpoints, endpointID)
		if eventType != testEventType || status != EventPending || attempts != 0 || !due {
			t.Errorf("row for %s: type=%q status=%q attempts=%d due=%v, want %s PENDING 0 true",
				endpointID, eventType, status, attempts, due, testEventType)
		}
		if !bytes.Equal(stored, payload) {
			t.Errorf("row for %s: payload = %s, want %s", endpointID, stored, payload)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read outbox: %v", err)
	}

	if len(gotEndpoints) != len(wantEndpoints) {
		t.Fatalf("outbox has %d rows, want %d", len(gotEndpoints), len(wantEndpoints))
	}
	for _, id := range wantEndpoints {
		if !slices.Contains(gotEndpoints, id) {
			t.Errorf("no outbox row for endpoint %s", id)
		}
	}
}

// TestEnqueue checks that Enqueue writes one row per subscribed, active
// endpoint and that the rows share the result of the caller's transaction.
func TestEnqueue(t *testing.T) {
	payload := []byte(`{"id":"evt_1","type":"transfer.settled"}`)
	tests := []struct {
		name   string
		setup  func(t *testing.T, pool *pgxpool.Pool) (subscribed []uuid.UUID)
		commit bool // false: roll back instead, so no rows should remain
	}{
		{"subscribed endpoints each get a pending row", func(t *testing.T, pool *pgxpool.Pool) []uuid.UUID {
			return []uuid.UUID{
				insertEndpoint(t, pool, true, testEventType),
				insertEndpoint(t, pool, true, "account.created", testEventType),
			}
		}, true},
		{"inactive and unsubscribed endpoints are skipped", func(t *testing.T, pool *pgxpool.Pool) []uuid.UUID {
			insertEndpoint(t, pool, false, testEventType)
			insertEndpoint(t, pool, true, "account.created")
			return nil
		}, true},
		{"rollback leaves no rows", func(t *testing.T, pool *pgxpool.Pool) []uuid.UUID {
			return []uuid.UUID{insertEndpoint(t, pool, true, testEventType)}
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			subscribed := tc.setup(t, pool)

			tx, err := pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer tx.Rollback(t.Context()) // does nothing once committed
			enqueued, err := Enqueue(t.Context(), tx, testEventType, payload)
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			if enqueued != int64(len(subscribed)) {
				t.Errorf("Enqueue wrote %d rows, want %d", enqueued, len(subscribed))
			}
			if tc.commit {
				err = tx.Commit(t.Context())
			} else {
				err = tx.Rollback(t.Context())
			}
			if err != nil {
				t.Fatalf("end transaction: %v", err)
			}

			want := subscribed
			if !tc.commit {
				want = nil
			}
			assertOutbox(t, pool, payload, want)
		})
	}
}
