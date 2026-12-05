// Package webhook implements the transactional outbox and webhook delivery
// engine: a SKIP LOCKED poller, a bounded worker pool, HMAC-SHA256 signing,
// exponential backoff with jitter, and a dead-letter queue.
//
// This file holds the webhook DTOs that go2ts turns into TypeScript.
package webhook

import (
	"time"

	"github.com/google/uuid"
)

// WebhookEndpoint is a merchant URL that receives signed event deliveries.
type WebhookEndpoint struct {
	ID         uuid.UUID `json:"id"`
	URL        string    `json:"url"`
	Secret     string    `json:"-"`           // HMAC key: never serialised to JSON
	EventTypes []string  `json:"event_types"` // e.g. ["transfer.settled"]
	Active     bool      `json:"active"`
	CreatedAt  time.Time `json:"created_at"`
}

// EventStatus is the lifecycle state of an outbox row.
type EventStatus string

const (
	EventPending      EventStatus = "PENDING"       // waiting for its next attempt
	EventDelivered    EventStatus = "DELIVERED"     // merchant replied 2xx
	EventDeadLettered EventStatus = "DEAD_LETTERED" // retries exhausted; needs replay
)

// WebhookEvent is one outbox row: a notification to deliver to an endpoint.
type WebhookEvent struct {
	ID            uuid.UUID   `json:"id"`
	EndpointID    uuid.UUID   `json:"endpoint_id"`
	EventType     string      `json:"event_type"` // e.g. "transfer.settled"
	Status        EventStatus `json:"status"`
	Attempts      int         `json:"attempts"`
	NextAttemptAt *time.Time  `json:"next_attempt_at"` // nil once delivered or dead-lettered
	LastError     *string     `json:"last_error"`      // nil if no attempt has failed
	DeliveredAt   *time.Time  `json:"delivered_at"`
	CreatedAt     time.Time   `json:"created_at"`
}

// CreateWebhookEndpointRequest is the body of POST /webhooks.
// The client never sends a secret; the server generates a random one.
type CreateWebhookEndpointRequest struct {
	URL        string   `json:"url"`
	EventTypes []string `json:"event_types"`
}

// CreateWebhookEndpointResponse is the ONLY response that ever contains the
// signing secret. The merchant must store it now; it is never shown again.
type CreateWebhookEndpointResponse struct {
	Endpoint WebhookEndpoint `json:"endpoint"`
	Secret   string          `json:"secret"`
}

// ReplayResponse is returned by POST /webhook-events/{id}/replay. The event is
// reset to PENDING and picked up by the poller on its next tick.
type ReplayResponse struct {
	EventID       uuid.UUID   `json:"event_id"`
	Status        EventStatus `json:"status"`
	NextAttemptAt time.Time   `json:"next_attempt_at"`
}
