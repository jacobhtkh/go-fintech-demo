package webhook

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/httpapi"
)

// Handler serves the webhook routes: registering endpoints and replaying events.
type Handler struct {
	pool       *pgxpool.Pool
	eventTypes []string // event types merchants may subscribe to
}

// NewHandler returns the webhook handlers. eventTypes lists the events the
// API emits; main.go passes them in because webhook can't import ledger,
// where they are defined.
func NewHandler(pool *pgxpool.Pool, eventTypes []string) *Handler {
	return &Handler{pool: pool, eventTypes: eventTypes}
}

// RegisterRoutes adds the webhook routes to mux, alongside the ledger's, so
// RequireAPIKey in main.go protects them too.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /webhooks", h.createEndpoint)
	mux.HandleFunc("POST /webhook-events/{id}/replay", h.replayEvent)
}

// validateEndpoint checks a registration and returns the URL in normalised
// form (e.g. "HTTPS://Shop.example" becomes "https://Shop.example"). Plain
// http is allowed so the local demo can use a receiver on localhost.
func (h *Handler) validateEndpoint(req CreateWebhookEndpointRequest) (string, error) {
	endpointURL, err := url.Parse(req.URL)
	if err != nil || (endpointURL.Scheme != "https" && endpointURL.Scheme != "http") || endpointURL.Host == "" {
		return "", fmt.Errorf("%w: url must be an absolute http or https URL", httpapi.ErrInvalidRequest)
	}
	if len(req.EventTypes) == 0 {
		return "", fmt.Errorf("%w: event_types must list at least one of %q", httpapi.ErrInvalidRequest, h.eventTypes)
	}
	for i, eventType := range req.EventTypes {
		if !slices.Contains(h.eventTypes, eventType) {
			return "", fmt.Errorf("%w: unknown event type %q; supported: %q", httpapi.ErrInvalidRequest, eventType, h.eventTypes)
		}
		if slices.Contains(req.EventTypes[:i], eventType) {
			return "", fmt.Errorf("%w: event type %q is listed twice", httpapi.ErrInvalidRequest, eventType)
		}
	}
	return endpointURL.String(), nil
}

// newSecret returns a random signing secret: 32 bytes (256 bits, the size of
// an HMAC-SHA256 key) as 64 hex characters. crypto/rand.Read never returns an
// error since Go 1.24; if the OS can't supply randomness it crashes instead.
func newSecret() string {
	secret := make([]byte, 32)
	rand.Read(secret)
	return hex.EncodeToString(secret)
}

// createEndpoint handles POST /webhooks: 201 with the new endpoint and its
// signing secret. This is the only response that ever contains the secret,
// so the merchant must store it now.
func (h *Handler) createEndpoint(w http.ResponseWriter, r *http.Request) {
	var req CreateWebhookEndpointRequest
	if err := httpapi.DecodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	endpointURL, err := h.validateEndpoint(req)
	if err != nil {
		writeError(w, r, err)
		return
	}

	endpoint := WebhookEndpoint{URL: endpointURL, Secret: newSecret(), EventTypes: req.EventTypes}
	if err := h.pool.QueryRow(r.Context(), `
		INSERT INTO webhook_endpoints (url, secret, event_types) VALUES ($1, $2, $3)
		RETURNING id, active, created_at`,
		endpoint.URL, endpoint.Secret, endpoint.EventTypes,
	).Scan(&endpoint.ID, &endpoint.Active, &endpoint.CreatedAt); err != nil {
		writeError(w, r, fmt.Errorf("insert webhook endpoint: %w", err))
		return
	}
	httpapi.WriteJSON(w, r, http.StatusCreated, CreateWebhookEndpointResponse{Endpoint: endpoint, Secret: endpoint.Secret})
}

// replayEvent handles POST /webhook-events/{id}/replay: 200 with when the
// event will next be sent, or 404 if there is no such event.
func (h *Handler) replayEvent(w http.ResponseWriter, r *http.Request) {
	eventID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, fmt.Errorf("%w: event id must be a UUID", httpapi.ErrInvalidRequest))
		return
	}
	response, err := h.replay(r.Context(), eventID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	httpapi.WriteJSON(w, r, http.StatusOK, response)
}

// replay makes an event due for delivery now. A DELIVERED or DEAD_LETTERED
// event goes back to PENDING with a fresh retry budget (attempts = 0); a
// PENDING one is already queued, so it is left alone and its schedule is
// returned. FOR UPDATE makes us wait if the engine is recording a result for
// this event at the same moment, so we decide on its latest status.
//
// Resetting attempts can't confuse the fencing token: only non-PENDING rows
// are reset, and no worker is still sending them, because a delivery (at most
// DeliveryTimeout) always ends long before its claim could expire.
func (h *Handler) replay(ctx context.Context, eventID uuid.UUID) (ReplayResponse, error) {
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return ReplayResponse{}, fmt.Errorf("begin replay: %w", err)
	}
	defer tx.Rollback(ctx) // no-op after Commit

	var status EventStatus
	var nextAttemptAt *time.Time // NULL unless PENDING
	err = tx.QueryRow(ctx, `SELECT status, next_attempt_at FROM webhook_events WHERE id = $1 FOR UPDATE`, eventID).
		Scan(&status, &nextAttemptAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReplayResponse{}, fmt.Errorf("%w: %s", ErrEventNotFound, eventID)
	}
	if err != nil {
		return ReplayResponse{}, fmt.Errorf("lock event %s: %w", eventID, err)
	}
	if status != EventPending {
		err = tx.QueryRow(ctx, `
			UPDATE webhook_events
			SET status = 'PENDING', attempts = 0, next_attempt_at = now(), last_error = NULL, delivered_at = NULL
			WHERE id = $1
			RETURNING next_attempt_at`, eventID).Scan(&nextAttemptAt)
		if err != nil {
			return ReplayResponse{}, fmt.Errorf("replay event %s: %w", eventID, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return ReplayResponse{}, fmt.Errorf("commit replay: %w", err)
	}
	return ReplayResponse{EventID: eventID, Status: EventPending, NextAttemptAt: *nextAttemptAt}, nil
}

// ErrEventNotFound: no webhook event has the requested ID.
// Handlers map it to 404 webhook_event_not_found.
var ErrEventNotFound = errors.New("webhook event not found")

// errorResponseFor maps an error from this package's handlers to its HTTP
// status and JSON body. Unknown errors become a generic 500 so internal
// details never reach the client; httpapi.WriteError logs the real error.
func errorResponseFor(err error) (statusCode int, response httpapi.ErrorResponse) {
	switch {
	case errors.Is(err, httpapi.ErrInvalidRequest):
		return http.StatusBadRequest, httpapi.ErrorResponse{Code: httpapi.ErrCodeInvalidRequest, Message: err.Error()}
	case errors.Is(err, ErrEventNotFound):
		return http.StatusNotFound, httpapi.ErrorResponse{Code: httpapi.ErrCodeEventNotFound, Message: err.Error()}
	default:
		return http.StatusInternalServerError, httpapi.ErrorResponse{Code: httpapi.ErrCodeInternal, Message: "internal server error"}
	}
}

// writeError maps err with errorResponseFor and sends it.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	statusCode, response := errorResponseFor(err)
	httpapi.WriteError(w, r, statusCode, response, err)
}
