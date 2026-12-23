package ledger

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jacobhtkh/go-fintech-demo/internal/httpapi"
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
			httpapi.WriteJSON(w, r, http.StatusUnauthorized, httpapi.ErrorResponse{
				Code: httpapi.ErrCodeUnauthorized, Message: "missing or invalid API key"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// createAccount handles POST /accounts: 201 with the new Account.
func (h *Handler) createAccount(w http.ResponseWriter, r *http.Request) {
	var req CreateAccountRequest
	if err := httpapi.DecodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	account, err := h.service.CreateAccount(r.Context(), req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	httpapi.WriteJSON(w, r, http.StatusCreated, account)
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
	httpapi.WriteJSON(w, r, http.StatusOK, account)
}

// createTransfer handles POST /transfers. The Idempotency-Key header is
// required. The result body is already JSON (fresh, or replayed from the
// first request with this key), so it is written byte-for-byte, not
// re-encoded. Replays carry Idempotent-Replayed: true, as Stripe does.
func (h *Handler) createTransfer(w http.ResponseWriter, r *http.Request) {
	var req TransferRequest
	if err := httpapi.DecodeJSON(w, r, &req); err != nil {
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

// writeError maps err with errorResponseFor and sends it; httpapi.WriteError
// does the shared parts (logging 500s and 503s, Retry-After on 409 and 503).
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	statusCode, response := errorResponseFor(err)
	httpapi.WriteError(w, r, statusCode, response, err)
}

// errorResponseFor maps an error to its HTTP status and JSON body. It is the
// single source of truth for error responses: handlers use it directly, and
// asBusinessRejection uses it for the responses saved against an
// Idempotency-Key. Unknown errors become a generic 500 so internal details
// (SQL, hostnames) never reach the client; the caller logs the real error.
func errorResponseFor(err error) (statusCode int, response httpapi.ErrorResponse) {
	switch {
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrInvalidAmount), errors.Is(err, ErrUnknownCurrency):
		return http.StatusBadRequest, httpapi.ErrorResponse{Code: httpapi.ErrCodeInvalidRequest, Message: err.Error()}
	case errors.Is(err, ErrAccountNotFound):
		return http.StatusNotFound, httpapi.ErrorResponse{Code: httpapi.ErrCodeAccountNotFound, Message: err.Error()}
	case errors.Is(err, ErrIdempotencyInProgress), errors.Is(err, ErrLeaseLost):
		return http.StatusConflict, httpapi.ErrorResponse{Code: httpapi.ErrCodeIdempotencyConflict,
			Message: "a request with this Idempotency-Key is still being processed; retry shortly"}
	case errors.Is(err, ErrIdempotencyKeyReused):
		return http.StatusUnprocessableEntity, httpapi.ErrorResponse{Code: httpapi.ErrCodeIdempotencyKeyReused, Message: err.Error()}
	case errors.Is(err, ErrCurrencyMismatch):
		return http.StatusUnprocessableEntity, httpapi.ErrorResponse{Code: httpapi.ErrCodeCurrencyMismatch, Message: err.Error()}
	case errors.Is(err, ErrInsufficientFunds):
		return http.StatusUnprocessableEntity, httpapi.ErrorResponse{Code: httpapi.ErrCodeInsufficientFunds, Message: err.Error()}
	case isLockTimeout(err):
		return http.StatusServiceUnavailable, httpapi.ErrorResponse{Code: httpapi.ErrCodeUnavailable,
			Message: "account is busy; retry shortly with the same Idempotency-Key"}
	default:
		return http.StatusInternalServerError, httpapi.ErrorResponse{Code: httpapi.ErrCodeInternal, Message: "internal server error"}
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
