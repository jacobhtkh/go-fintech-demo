package ledger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jacobhtkh/go-fintech-demo/internal/httpapi"
	"github.com/jacobhtkh/go-fintech-demo/internal/testdb"
)

const testAPIKey = "test-key-0123456789abcdef"

// newTestServer starts the full API (every route behind RequireAPIKey) on a
// real local port, backed by a fresh database, exactly as main.go wires it.
func newTestServer(t *testing.T) (*httptest.Server, *Service) {
	t.Helper()
	svc := NewService(testdb.New(t))
	mux := http.NewServeMux()
	NewHandler(svc).RegisterRoutes(mux)
	server := httptest.NewServer(RequireAPIKey(testAPIKey, mux))
	t.Cleanup(server.Close)
	return server, svc
}

// doRequest sends body (raw JSON, so tests can send malformed JSON too) with
// the test API key and any extra headers, and returns the response and its
// fully read body.
func doRequest(t *testing.T, server *httptest.Server, method, path, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp, respBody
}

// TestRequireAPIKey checks the middleware on its own, in front of a stub
// route, so it needs no database: only the correct Bearer key gets through.
func TestRequireAPIKey(t *testing.T) {
	tests := []struct {
		name          string
		serverKey     string
		authorization string // "" means the header is not sent
		wantStatus    int
	}{
		{"correct key reaches the route", testAPIKey, "Bearer " + testAPIKey, http.StatusOK},
		{"no header", testAPIKey, "", http.StatusUnauthorized},
		{"wrong key", testAPIKey, "Bearer wrong-key", http.StatusUnauthorized},
		{"prefix of the key", testAPIKey, "Bearer " + testAPIKey[:8], http.StatusUnauthorized},
		{"empty token", testAPIKey, "Bearer ", http.StatusUnauthorized},
		{"wrong scheme", testAPIKey, "Basic " + testAPIKey, http.StatusUnauthorized},
		{"key without scheme", testAPIKey, testAPIKey, http.StatusUnauthorized},
		{"empty server key never matches", "", "Bearer ", http.StatusUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reached := false
			route := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "/accounts", nil)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			recorder := httptest.NewRecorder()

			RequireAPIKey(tc.serverKey, route).ServeHTTP(recorder, req)

			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tc.wantStatus)
			}
			if wantReached := tc.wantStatus == http.StatusOK; reached != wantReached {
				t.Fatalf("route reached = %v, want %v", reached, wantReached)
			}
			if tc.wantStatus != http.StatusUnauthorized {
				return
			}
			if got := recorder.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want %q", got, "Bearer")
			}
			var body httpapi.ErrorResponse
			if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.Code != httpapi.ErrCodeUnauthorized {
				t.Errorf("code = %q, want %q", body.Code, httpapi.ErrCodeUnauthorized)
			}
		})
	}
}

// TestAccountRoutesSucceed is the happy path through real HTTP: create an
// account, then fetch it and get the same account back.
func TestAccountRoutesSucceed(t *testing.T) {
	server, _ := newTestServer(t)

	resp, body := doRequest(t, server, http.MethodPost, "/accounts",
		`{"owner_name": "  Alice  ", "currency": "GBP", "initial_balance": 1050}`, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status = %d, want %d; body: %s", resp.StatusCode, http.StatusCreated, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	var created Account
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode created account: %v", err)
	}
	if created.ID == uuid.Nil || created.OwnerName != "Alice" || created.Currency != GBP ||
		created.Balance != 1050 || created.CreatedAt.IsZero() {
		t.Fatalf("created account = %+v, want trimmed owner Alice, GBP, balance 1050, ID and CreatedAt set", created)
	}

	resp, body = doRequest(t, server, http.MethodGet, "/accounts/"+created.ID.String(), "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want %d; body: %s", resp.StatusCode, http.StatusOK, body)
	}
	var fetched Account
	if err := json.Unmarshal(body, &fetched); err != nil {
		t.Fatalf("decode fetched account: %v", err)
	}
	// time.Time is compared with Equal (same instant): == also compares the
	// *time.Location, which two separately decoded times need not share.
	if fetched.ID != created.ID || fetched.OwnerName != created.OwnerName || fetched.Currency != created.Currency ||
		fetched.Balance != created.Balance || !fetched.CreatedAt.Equal(created.CreatedAt) {
		t.Errorf("GET = %+v, want %+v", fetched, created)
	}
}

// TestAccountRoutesRejected checks that bad requests get the right status and
// error code over real HTTP, and that none of them creates an account.
func TestAccountRoutesRejected(t *testing.T) {
	server, svc := newTestServer(t)

	tests := []struct {
		name, method, path, body string
		wantStatus               int
		wantCode                 httpapi.ErrorCode // "" when the mux itself replies (plain text, not our JSON)
		wantAllow                string            // Allow header, sent only with 405
	}{
		{"account id not a UUID", http.MethodGet, "/accounts/not-a-uuid", "", http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"unknown account", http.MethodGet, "/accounts/" + uuid.NewString(), "", http.StatusNotFound, httpapi.ErrCodeAccountNotFound, ""},
		{"unknown field", http.MethodPost, "/accounts", `{"owner_name": "Alice", "currency": "GBP", "ammount": 5}`, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"trailing data", http.MethodPost, "/accounts", `{"owner_name": "Alice", "currency": "GBP"} {}`, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"malformed JSON", http.MethodPost, "/accounts", `{"owner_name":`, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"empty body", http.MethodPost, "/accounts", "", http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"blank owner", http.MethodPost, "/accounts", `{"owner_name": "   ", "currency": "GBP"}`, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"unknown currency", http.MethodPost, "/accounts", `{"owner_name": "Alice", "currency": "XYZ"}`, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"negative initial balance", http.MethodPost, "/accounts", `{"owner_name": "Alice", "currency": "GBP", "initial_balance": -1}`, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest, ""},
		{"wrong method", http.MethodGet, "/transfers", "", http.StatusMethodNotAllowed, "", http.MethodPost},
		{"unknown route", http.MethodGet, "/nope", "", http.StatusNotFound, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := doRequest(t, server, tc.method, tc.path, tc.body, nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, tc.wantStatus, body)
			}
			if got := resp.Header.Get("Allow"); got != tc.wantAllow {
				t.Errorf("Allow = %q, want %q", got, tc.wantAllow)
			}
			if tc.wantCode == "" {
				return
			}
			var errorBody httpapi.ErrorResponse
			if err := json.Unmarshal(body, &errorBody); err != nil {
				t.Fatalf("decode error body %s: %v", body, err)
			}
			if errorBody.Code != tc.wantCode {
				t.Errorf("code = %q, want %q (message: %s)", errorBody.Code, tc.wantCode, errorBody.Message)
			}
		})
	}

	var accounts int
	err := svc.pool.QueryRow(t.Context(), `SELECT count(*) FROM accounts WHERE type = 'CUSTOMER'`).Scan(&accounts)
	if err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if accounts != 0 {
		t.Errorf("customer accounts = %d after only rejected requests, want 0", accounts)
	}
}

// TestTransferRouteSucceeds is the happy path through real HTTP: a transfer
// gets 201, and a retry with the same Idempotency-Key replays the stored
// response byte-for-byte without moving the money a second time.
func TestTransferRouteSucceeds(t *testing.T) {
	server, svc := newTestServer(t)
	alice := mustCreateAccount(t, svc, "Alice", GBP, 1000)
	bob := mustCreateAccount(t, svc, "Bob", GBP, 0)
	requestBody := fmt.Sprintf(`{"from_account_id": %q, "to_account_id": %q, "amount": 250, "currency": "GBP", "reference": "rent"}`,
		alice.ID, bob.ID)
	headers := map[string]string{"Idempotency-Key": "route-success-1"}

	first, firstBody := doRequest(t, server, http.MethodPost, "/transfers", requestBody, headers)
	if first.StatusCode != http.StatusCreated {
		t.Fatalf("first status = %d, want %d; body: %s", first.StatusCode, http.StatusCreated, firstBody)
	}
	if got := first.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := first.Header.Get("Idempotent-Replayed"); got != "" {
		t.Errorf("first response Idempotent-Replayed = %q, want no header", got)
	}
	var transfer Transfer
	if err := json.Unmarshal(firstBody, &transfer); err != nil {
		t.Fatalf("decode transfer: %v", err)
	}
	if transfer.TransferID == uuid.Nil || transfer.FromAccountID != alice.ID || transfer.ToAccountID != bob.ID ||
		transfer.Amount != 250 || transfer.Currency != GBP || referenceText(transfer.Reference) != `"rent"` {
		t.Fatalf("transfer = %+v, want Alice→Bob 250 GBP, reference \"rent\", ID set", transfer)
	}

	retry, retryBody := doRequest(t, server, http.MethodPost, "/transfers", requestBody, headers)
	if retry.StatusCode != http.StatusCreated {
		t.Fatalf("retry status = %d, want %d; body: %s", retry.StatusCode, http.StatusCreated, retryBody)
	}
	if got := retry.Header.Get("Idempotent-Replayed"); got != "true" {
		t.Errorf("retry Idempotent-Replayed = %q, want \"true\"", got)
	}
	if !bytes.Equal(retryBody, firstBody) {
		t.Errorf("retry body differs from first:\n got  %s\n want %s", retryBody, firstBody)
	}

	assertBalance(t, svc, alice, 750) // moved once, not twice
	assertBalance(t, svc, bob, 250)
	assertReconciled(t, svc.pool)
}

// TestTransferRouteRejected walks through every way POST /transfers says no,
// in order, against one server. Only the one setup transfer moves money.
func TestTransferRouteRejected(t *testing.T) {
	server, svc := newTestServer(t)
	alice := mustCreateAccount(t, svc, "Alice", GBP, 1000)
	bob := mustCreateAccount(t, svc, "Bob", GBP, 0)
	transferBody := func(amount int64) string {
		return fmt.Sprintf(`{"from_account_id": %q, "to_account_id": %q, "amount": %d, "currency": "GBP"}`,
			alice.ID, bob.ID, amount)
	}
	withKey := func(key string) map[string]string { return map[string]string{"Idempotency-Key": key} }

	// 1. No Idempotency-Key header: 400, and nothing is claimed.
	resp, body := doRequest(t, server, http.MethodPost, "/transfers", transferBody(100), nil)
	assertErrorResponse(t, resp, body, http.StatusBadRequest, httpapi.ErrCodeInvalidRequest)

	// 2. A key already used for a different request: 422.
	resp, body = doRequest(t, server, http.MethodPost, "/transfers", transferBody(100), withKey("route-k1"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup transfer status = %d, want %d; body: %s", resp.StatusCode, http.StatusCreated, body)
	}
	resp, body = doRequest(t, server, http.MethodPost, "/transfers", transferBody(999), withKey("route-k1"))
	assertErrorResponse(t, resp, body, http.StatusUnprocessableEntity, httpapi.ErrCodeIdempotencyKeyReused)

	// 3. Insufficient funds: a saved 422, replayed byte-for-byte on retry.
	first, firstBody := doRequest(t, server, http.MethodPost, "/transfers", transferBody(5000), withKey("route-k2"))
	assertErrorResponse(t, first, firstBody, http.StatusUnprocessableEntity, httpapi.ErrCodeInsufficientFunds)
	if got := first.Header.Get("Idempotent-Replayed"); got != "" {
		t.Errorf("first rejection Idempotent-Replayed = %q, want no header", got)
	}
	retry, retryBody := doRequest(t, server, http.MethodPost, "/transfers", transferBody(5000), withKey("route-k2"))
	assertErrorResponse(t, retry, retryBody, http.StatusUnprocessableEntity, httpapi.ErrCodeInsufficientFunds)
	if got := retry.Header.Get("Idempotent-Replayed"); got != "true" {
		t.Errorf("replayed rejection Idempotent-Replayed = %q, want \"true\"", got)
	}
	if !bytes.Equal(retryBody, firstBody) {
		t.Errorf("replayed rejection differs:\n got  %s\n want %s", retryBody, firstBody)
	}

	// 4. Key still held by another request: 409 with Retry-After. We hold it
	// by claiming it directly, with the same hash the HTTP request will have.
	requestHash, err := hashRequest(TransferRequest{FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: 100, Currency: GBP})
	if err != nil {
		t.Fatalf("hash request: %v", err)
	}
	if _, _, err = svc.claimIdempotencyKey(t.Context(), "route-k3", requestHash); err != nil {
		t.Fatalf("hold key: %v", err)
	}
	resp, body = doRequest(t, server, http.MethodPost, "/transfers", transferBody(100), withKey("route-k3"))
	assertErrorResponse(t, resp, body, http.StatusConflict, httpapi.ErrCodeIdempotencyConflict)
	if got := resp.Header.Get("Retry-After"); got != httpapi.RetryAfterSeconds {
		t.Errorf("Retry-After = %q, want %q", got, httpapi.RetryAfterSeconds)
	}

	assertBalance(t, svc, alice, 900) // only the setup transfer moved money
	assertBalance(t, svc, bob, 100)
	assertReconciled(t, svc.pool)
}

// assertErrorResponse fails the test unless resp has wantStatus and an
// httpapi.ErrorResponse body carrying wantCode.
func assertErrorResponse(t *testing.T, resp *http.Response, body []byte, wantStatus int, wantCode httpapi.ErrorCode) {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, wantStatus, body)
	}
	var errorBody httpapi.ErrorResponse
	if err := json.Unmarshal(body, &errorBody); err != nil {
		t.Fatalf("decode error body %s: %v", body, err)
	}
	if errorBody.Code != wantCode {
		t.Errorf("code = %q, want %q (message: %s)", errorBody.Code, wantCode, errorBody.Message)
	}
}

// TestWriteErrorLockTimeout checks that a Postgres lock timeout (wrapped, as
// the transfer code returns it) becomes a retryable 503 with Retry-After,
// while other database errors stay a generic 500.
func TestWriteErrorLockTimeout(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		wantStatus     int
		wantCode       httpapi.ErrorCode
		wantRetryAfter string
	}{
		{"lock timeout is 503", fmt.Errorf("lock account: %w", &pgconn.PgError{Code: lockNotAvailable}),
			http.StatusServiceUnavailable, httpapi.ErrCodeUnavailable, httpapi.RetryAfterSeconds},
		{"other database error is 500", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505"}),
			http.StatusInternalServerError, httpapi.ErrCodeInternal, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeError(recorder, httptest.NewRequest(http.MethodPost, "/transfers", nil), tc.err)

			resp := recorder.Result()
			assertErrorResponse(t, resp, recorder.Body.Bytes(), tc.wantStatus, tc.wantCode)
			if got := resp.Header.Get("Retry-After"); got != tc.wantRetryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
			}
		})
	}
}
