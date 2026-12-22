package auth

import (
	coreauth "github.com/solti-oss/solti/internal/auth"
)

// JWT signing/verification lives at module-root internal/auth so the
// session-gateway can verify the §7.2 bundle's tunnel_join tokens and
// §4 viewer access JWTs without importing the api-only subtree (Go
// internal-package boundary: api/internal/… is importable only from
// api/…). These aliases keep every api-internal call site unchanged.

// TokenIssuer signs and verifies the v4 HS256 token pair (§4).
type TokenIssuer = coreauth.TokenIssuer

// AccessToken / RefreshToken mirror the §4 token pair.
type (
	AccessToken  = coreauth.AccessToken
	RefreshToken = coreauth.RefreshToken
)

// ErrBadToken marks any JWT that failed verification.
var ErrBadToken = coreauth.ErrBadToken

// NewTokenIssuer builds the HS256 issuer over the raw secret.
var NewTokenIssuer = coreauth.NewTokenIssuer

// Token TTLs (§4: 15 min access / 30 day refresh).
const (
	AccessTokenTTL  = coreauth.AccessTokenTTL
	RefreshTokenTTL = coreauth.RefreshTokenTTL
)

// Session-scoped VM token types (§7.2/§7.3 bundle).
const (
	VMCallbackTokenType = coreauth.VMCallbackTokenType
	TunnelJoinTokenType = coreauth.TunnelJoinTokenType
)

// Payload signature helpers (§9: gateway dispatch lookups + cron
// completion webhooks) and the webhook secret mint.
var (
	SignPayload            = coreauth.SignPayload
	VerifyPayloadSignature = coreauth.VerifyPayloadSignature
	MintWebhookSecret      = coreauth.MintWebhookSecret
)
