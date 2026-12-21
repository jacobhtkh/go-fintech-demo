package webhook

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestVerify signs one delivery, then checks that Verify accepts it as sent
// (including at the edges of the tolerance window) and rejects any change to
// the secret, body, timestamp, or signature.
func TestVerify(t *testing.T) {
	secret := strings.Repeat("k", 32)
	body := []byte(`{"id":"evt_1","type":"transfer.settled"}`)
	signedAt := time.Unix(1_766_300_000, 0)
	timestamp := strconv.FormatInt(signedAt.Unix(), 10)
	signature := Sign(secret, signedAt, body)

	tests := []struct {
		name      string
		secret    string
		timestamp string
		signature string
		body      string
		now       time.Time
		wantErr   bool
	}{
		{"valid delivery", secret, timestamp, signature, string(body), signedAt, false},
		{"exactly at tolerance, old side", secret, timestamp, signature, string(body), signedAt.Add(SignatureTolerance), false},
		{"exactly at tolerance, future side", secret, timestamp, signature, string(body), signedAt.Add(-SignatureTolerance), false},
		{"wrong secret", strings.Repeat("x", 32), timestamp, signature, string(body), signedAt, true},
		{"body changed", secret, timestamp, signature, strings.Replace(string(body), "evt_1", "evt_2", 1), signedAt, true},
		{"timestamp changed", secret, strconv.FormatInt(signedAt.Unix()+1, 10), signature, string(body), signedAt, true},
		{"too old", secret, timestamp, signature, string(body), signedAt.Add(SignatureTolerance + time.Second), true},
		{"too far in the future", secret, timestamp, signature, string(body), signedAt.Add(-SignatureTolerance - time.Second), true},
		{"missing timestamp", secret, "", signature, string(body), signedAt, true},
		{"timestamp not a number", secret, "yesterday", signature, string(body), signedAt, true},
		{"missing sha256= prefix", secret, timestamp, strings.TrimPrefix(signature, "sha256="), string(body), signedAt, true},
		{"missing signature", secret, timestamp, "", string(body), signedAt, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Verify(tc.secret, tc.timestamp, tc.signature, []byte(tc.body), tc.now)
			if tc.wantErr && !errors.Is(err, ErrInvalidSignature) {
				t.Errorf("Verify = %v, want ErrInvalidSignature", err)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Verify = %v, want success", err)
			}
		})
	}
}
