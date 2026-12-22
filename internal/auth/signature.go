// HMAC payload signatures shared by the control plane (§9): the
// session-gateway signs its tunnel auto-dispatch lookups with the
// shared SOLTI_JWT_SECRET and solti-api verifies; the scheduler signs
// cron completion webhooks with the per-definition secret (§9.1).
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
)

// reader is the entropy source (variable for tests).
var reader io.Reader = rand.Reader

// SignaturePrefix is the scheme tag of a signature header value.
const SignaturePrefix = "sha256="

// WebhookSignatureHeaderName carries the §9.1 cron completion webhook
// HMAC (the scheduler signs; receivers verify against the raw body).
const WebhookSignatureHeaderName = "X-Solti-Signature"

// SignPayload returns "sha256=<hex>" — HMAC-SHA256 over the raw body
// keyed by secret.
func SignPayload(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return SignaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// VerifyPayloadSignature checks a "sha256=<hex>" header value against
// the HMAC of body (constant-time). Empty header/mismatch = false.
func VerifyPayloadSignature(secret []byte, body []byte, signature string) bool {
	if signature == "" || !strings.HasPrefix(signature, SignaturePrefix) {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(signature, SignaturePrefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	want := mac.Sum(nil)
	if len(got) != len(want) {
		return false
	}
	return hmac.Equal(got, want)
}

// MintWebhookSecret returns a fresh per-definition webhook secret
// (§9.2: webhook_secret, generated server-side, returned to the caller
// exactly once at creation) with its hex form.
func MintWebhookSecret() (clear string, err error) {
	buf := make([]byte, 32)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return "", fmt.Errorf("auth: webhook secret: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
