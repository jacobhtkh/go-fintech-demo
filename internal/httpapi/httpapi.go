package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
)

// ErrInvalidRequest marks a malformed request (bad JSON, a missing field).
// Each package's error mapping sends it as 400 invalid_request.
var ErrInvalidRequest = errors.New("invalid request")

// MaxBodyBytes caps request bodies at 1 MiB; our largest body is a few
// hundred bytes, so anything bigger is a mistake or an attack on memory.
const MaxBodyBytes = 1 << 20

// DecodeJSON reads exactly one JSON object from the request body into dst.
// Unknown fields are rejected so a typo ("ammount") fails loudly instead of
// being ignored. Every failure wraps ErrInvalidRequest, so it maps to 400.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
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

// WriteJSON sends value as JSON with statusCode. Content-Type must be set
// before WriteHeader. Once the status is sent it cannot change, so an encode
// failure can only be logged.
func WriteJSON(w http.ResponseWriter, r *http.Request, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.ErrorContext(r.Context(), "encode response", "path", r.URL.Path, "err", err)
	}
}

// RetryAfterSeconds is how long a client should wait before retrying a 409
// or 503.
const RetryAfterSeconds = "1"

// WriteError sends an error response that the caller's package has already
// chosen; err is the real cause, used only for logging. 500s are logged with
// err (the client only sees response). 409s and 503s get a Retry-After
// header; 503s are also logged as a warning, since frequent ones mean heavy
// contention.
func WriteError(w http.ResponseWriter, r *http.Request, statusCode int, response ErrorResponse, err error) {
	switch statusCode {
	case http.StatusInternalServerError:
		slog.ErrorContext(r.Context(), "request failed",
			"method", r.Method, "path", r.URL.Path, "err", err)
	case http.StatusServiceUnavailable:
		slog.WarnContext(r.Context(), "request temporarily unavailable",
			"method", r.Method, "path", r.URL.Path, "err", err)
		w.Header().Set("Retry-After", RetryAfterSeconds)
	case http.StatusConflict:
		w.Header().Set("Retry-After", RetryAfterSeconds)
	}
	WriteJSON(w, r, statusCode, response)
}
