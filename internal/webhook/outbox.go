package webhook

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Enqueue writes one PENDING outbox row per active endpoint subscribed to
// eventType. It takes the caller's transaction, so the rows commit or roll
// back together with the change they describe: a settled transfer always has
// its notification, and a rolled-back one never does.
//
// payload is stored as opaque bytes and later signed and sent exactly as
// given; this package never looks inside it. It returns how many rows were
// written (0 if no endpoint is subscribed, which is not an error).
func Enqueue(ctx context.Context, tx pgx.Tx, eventType string, payload []byte) (int64, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO webhook_events (endpoint_id, event_type, payload)
		SELECT id, $1, $2
		FROM webhook_endpoints
		WHERE active AND $1 = ANY (event_types)`,
		eventType, payload)
	if err != nil {
		return 0, fmt.Errorf("enqueue %s: %w", eventType, err)
	}
	return tag.RowsAffected(), nil
}
