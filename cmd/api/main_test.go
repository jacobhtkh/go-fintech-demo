package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestWithRequestID checks that every request gets an ID, that the same ID
// reaches the handler's context and the X-Request-ID response header, and
// that only valid client IDs are reused.
func TestWithRequestID(t *testing.T) {
	tests := []struct {
		name     string
		clientID string // "" means the header is not sent
		wantSame bool   // true: the client's ID is reused; false: a new UUID
	}{
		{"no header gets a new ID", "", false},
		{"valid client ID is reused", "demo-run-42", true},
		{"ID with a space is replaced", "bad id", false},
		{"ID with a newline is replaced", "bad\nid", false},
		{"ID over 64 characters is replaced", strings.Repeat("a", 65), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var seen string // the ID the handler finds in its context
			route := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen, _ = r.Context().Value(requestIDKey{}).(string)
			})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.clientID != "" {
				req.Header.Set("X-Request-ID", tc.clientID)
			}
			recorder := httptest.NewRecorder()

			withRequestID(route).ServeHTTP(recorder, req)

			got := recorder.Header().Get("X-Request-ID")
			if got != seen {
				t.Fatalf("response header %q differs from context ID %q", got, seen)
			}
			if tc.wantSame {
				if got != tc.clientID {
					t.Errorf("X-Request-ID = %q, want the client's %q", got, tc.clientID)
				}
			} else if _, err := uuid.Parse(got); err != nil {
				t.Errorf("X-Request-ID = %q, want a newly generated UUID", got)
			}
		})
	}
}

// TestRequestIDHandler checks that log lines written with a request's context
// carry its request_id, including through a logger made with With, and that
// lines without one don't get the field.
func TestRequestIDHandler(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(requestIDHandler{slog.NewJSONHandler(&output, nil)})
	requestCtx := context.WithValue(t.Context(), requestIDKey{}, "req-123")

	logger.ErrorContext(requestCtx, "plain logger")
	logger.With("component", "test").ErrorContext(requestCtx, "logger made with With")
	logger.ErrorContext(t.Context(), "no request in context")

	want := []string{"req-123", "req-123", ""}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d log lines, want %d:\n%s", len(lines), len(want), output.String())
	}
	for i, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("line %d is not JSON: %v\n%s", i, err, line)
		}
		got, _ := entry["request_id"].(string)
		if got != want[i] {
			t.Errorf("line %d (%s): request_id = %q, want %q", i, entry["msg"], got, want[i])
		}
	}
}
