package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Headers sent with every delivery. The receiver recomputes the signature
// from the timestamp header and the raw body, using its copy of the secret.
const (
	TimestampHeader  = "X-Webhook-Timestamp"   // Unix seconds when the attempt was signed
	SignatureHeader  = "X-Webhook-Signature"   // "sha256=" + hex HMAC of timestamp + "." + body
	DeliveryIDHeader = "X-Webhook-Delivery-ID" // our outbox row ID; quote it to request a replay
)

// Sign returns the X-Webhook-Signature value for one delivery attempt:
// HMAC-SHA256 over the timestamp, a dot, and the exact body bytes, keyed with
// the endpoint's secret. Signing the timestamp too means a captured request
// can't be resent later: the receiver rejects stale timestamps, and changing
// the timestamp breaks the signature.
func Sign(secret string, timestamp time.Time, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp.Unix(), 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// ErrInvalidSignature means a delivery failed verification: a missing or
// malformed header, a timestamp outside SignatureTolerance, or a wrong
// signature. The wrapped message says which; receivers should reply 4xx.
var ErrInvalidSignature = errors.New("invalid webhook signature")

// SignatureTolerance is how far a delivery's timestamp may be from the
// receiver's clock. Older requests are treated as replays of captured
// traffic; the small allowance either side covers clock differences.
const SignatureTolerance = 5 * time.Minute

// Verify is the receiver's check. It rejects timestamps outside
// SignatureTolerance of now, then recomputes the signature from the raw body
// and compares it in constant time, so response timing can't reveal how much
// of a forged signature was correct.
func Verify(secret, timestampHeader, signatureHeader string, body []byte, now time.Time) error {
	seconds, err := strconv.ParseInt(timestampHeader, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: timestamp %q is not Unix seconds", ErrInvalidSignature, timestampHeader)
	}
	signedAt := time.Unix(seconds, 0)
	if age := now.Sub(signedAt); age > SignatureTolerance || age < -SignatureTolerance {
		return fmt.Errorf("%w: timestamp is %s from now, outside %s", ErrInvalidSignature, age.Round(time.Second), SignatureTolerance)
	}
	if !hmac.Equal([]byte(Sign(secret, signedAt, body)), []byte(signatureHeader)) {
		return fmt.Errorf("%w: signature does not match", ErrInvalidSignature)
	}
	return nil
}
