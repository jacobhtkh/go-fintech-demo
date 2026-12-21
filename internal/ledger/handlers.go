package ledger

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Handler serves the ledger's HTTP API on top of a Service.
type Handler struct {
	service *Service
}

// NewHandler returns the ledger's HTTP handlers for service.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// RegisterRoutes adds the ledger routes to mux. main.go builds one mux for
// the ledger and (in Milestone 4) the webhook routes, then wraps the whole
// mux in RequireAPIKey so no route can be left unprotected by accident.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /accounts", h.createAccount)
	mux.HandleFunc("GET /accounts/{id}", h.getAccount)
	mux.HandleFunc("POST /transfers", h.createTransfer)
}

// RequireAPIKey rejects any request without "Authorization: Bearer <apiKey>"
// with 401 before it reaches next. The response doesn't say whether the
// header was missing or the key was wrong, so it gives an attacker no hints.
func RequireAPIKey(apiKey string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		// ConstantTimeCompare takes the same time however many leading
		// bytes match, so response timing can't reveal the key byte by byte.
		// The token == "" check stops an empty key matching an empty token.
		if !ok || token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(apiKey)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, r, http.StatusUnauthorized, ErrorResponse{
				Code: ErrCodeUnauthorized, Message: "missing or invalid API key"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// maxBodyBytes caps request bodies at 1 MiB; our largest body is a few hundred
// bytes, so anything bigger is a mistake or an attack on memory.
const maxBodyBytes = 1 << 20

// decodeJSON reads exactly one JSON object from the request body into dst.
// Unknown fields are rejected so a typo ("ammount") fails loudly instead of
// being ignored. Every failure wraps ErrInvalidRequest, so it maps to 400.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid JSON body: %v", ErrInvalidRequest, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: body must contain a single JSON object", ErrInvalidRequest)
	}
	return nil
}

// createAccount handles POST /accounts: 201 with the new Account.
func (h *Handler) createAccount(w http.ResponseWriter, r *http.Request) {
	var req CreateAccountRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	account, err := h.service.CreateAccount(r.Context(), req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, account)
}

// getAccount handles GET /accounts/{id}: 200 with the Account, or 404.
func (h *Handler) getAccount(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, fmt.Errorf("%w: account id must be a UUID", ErrInvalidRequest))
		return
	}
	account, err := h.service.GetAccount(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, account)
}

// createTransfer handles POST /transfers. The Idempotency-Key header is
// required. The result body is already JSON (fresh, or replayed from the
// first request with this key), so it is written byte-for-byte, not
// re-encoded. Replays carry Idempotent-Replayed: true, as Stripe does.
func (h *Handler) createTransfer(w http.ResponseWriter, r *http.Request) {
	var req TransferRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	result, err := h.service.Transfer(r.Context(), r.Header.Get("Idempotency-Key"), req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if result.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.StatusCode)
	if _, err = w.Write(result.Body); err != nil {
		slog.ErrorContext(r.Context(), "write response", "path", r.URL.Path, "err", err)
	}
}

// retryAfterSeconds is how long a client should wait before retrying a 409.
// Most in-progress requests finish well within a second.
const retryAfterSeconds = "1"

// writeJSON sends value as a JSON response with the given status. WriteHeader
// commits the status and headers (later changes are ignored), so Content-Type
// is set first. Once committed the status cannot change, so an encode failure
// can only be logged.
func writeJSON(w http.ResponseWriter, r *http.Request, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.ErrorContext(r.Context(), "encode response", "path", r.URL.Path, "err", err)
	}
}

// writeError sends the response errorResponseFor chooses. 500s are logged with
// the real error (the client only sees "internal server error"). 409s and
// 503s get a Retry-After header telling the client when to try the same key
// again; 503s are also logged as a warning, since frequent lock timeouts mean
// heavy contention on an account.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	statusCode, response := errorResponseFor(err)
	switch statusCode {
	case http.StatusInternalServerError:
		slog.ErrorContext(r.Context(), "request failed",
			"method", r.Method, "path", r.URL.Path, "err", err)
	case http.StatusServiceUnavailable:
		slog.WarnContext(r.Context(), "request temporarily unavailable",
			"method", r.Method, "path", r.URL.Path, "err", err)
		w.Header().Set("Retry-After", retryAfterSeconds)
	case http.StatusConflict:
		w.Header().Set("Retry-After", retryAfterSeconds)
	}
	writeJSON(w, r, statusCode, response)
}

// errorResponseFor maps an error to its HTTP status and JSON body. It is the
// single source of truth for error responses: handlers use it directly, and
// asBusinessRejection uses it for the responses saved against an
// Idempotency-Key. Unknown errors become a generic 500 so internal details
// (SQL, hostnames) never reach the client; the caller logs the real error.
func errorResponseFor(err error) (statusCode int, response ErrorResponse) {
	switch {
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrInvalidAmount), errors.Is(err, ErrUnknownCurrency):
		return http.StatusBadRequest, ErrorResponse{Code: ErrCodeInvalidRequest, Message: err.Error()}
	case errors.Is(err, ErrAccountNotFound):
		return http.StatusNotFound, ErrorResponse{Code: ErrCodeAccountNotFound, Message: err.Error()}
	case errors.Is(err, ErrIdempotencyInProgress), errors.Is(err, ErrLeaseLost):
		return http.StatusConflict, ErrorResponse{Code: ErrCodeIdempotencyConflict,
			Message: "a request with this Idempotency-Key is still being processed; retry shortly"}
	case errors.Is(err, ErrIdempotencyKeyReused):
		return http.StatusUnprocessableEntity, ErrorResponse{Code: ErrCodeIdempotencyKeyReused, Message: err.Error()}
	case errors.Is(err, ErrCurrencyMismatch):
		return http.StatusUnprocessableEntity, ErrorResponse{Code: ErrCodeCurrencyMismatch, Message: err.Error()}
	case errors.Is(err, ErrInsufficientFunds):
		return http.StatusUnprocessableEntity, ErrorResponse{Code: ErrCodeInsufficientFunds, Message: err.Error()}
	case isLockTimeout(err):
		return http.StatusServiceUnavailable, ErrorResponse{Code: ErrCodeUnavailable,
			Message: "account is busy; retry shortly with the same Idempotency-Key"}
	default:
		return http.StatusInternalServerError, ErrorResponse{Code: ErrCodeInternal, Message: "internal server error"}
	}
}

// lockNotAvailable is the Postgres error code for lock_timeout expiring while
// waiting for a row lock (e.g. SELECT ... FOR UPDATE on a busy account).
const lockNotAvailable = "55P03"

// isLockTimeout reports whether err is a Postgres lock timeout. The
// transaction has rolled back, so nothing moved and a retry is safe.
func isLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == lockNotAvailable
}
