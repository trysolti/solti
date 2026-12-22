package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// JWT contract (solti-oss spec §4): HS256 with SOLTI_JWT_SECRET (the env
// var name is carried by config; Helm/Compose generate a secret if unset),
// 15 minute access tokens, 30 day refresh tokens. VM session-scoped
// tokens (§7.2/§7.3: callback_token, tunnel join token) share the same
// secret + issuer but carry their own typ so they never cross-verify
// with access/refresh tokens.
const (
	AccessTokenTTL  = 15 * time.Minute
	RefreshTokenTTL = 30 * 24 * time.Hour

	issuer         = "solti-api"
	claimTyp       = "typ"
	typAccess      = "access"
	typRefresh     = "refresh"
	typVMCallback  = "vm_callback" // §7.3 outbound-only callbacks
	typTunnelJoin  = "tunnel_join" // §7.3 worker-side WSS join
	expectedAud    = "solti"
	clockSkewDrift = 5 * time.Second
)

// ErrBadToken marks any JWT that failed verification (expired, wrong
// signature, wrong type). Callers must not distinguish further.
var ErrBadToken = errors.New("auth: invalid token")

// AccessToken is a short-lived identity token for dashboard/SDK calls.
type AccessToken struct {
	Token   string
	Expires time.Time
	UserID  string
}

// RefreshToken is a long-lived token exchangeable at /v1/auth/refresh.
type RefreshToken struct {
	Token   string
	Expires time.Time
	UserID  string
}

// TokenIssuer signs and verifies the v4 HS256 token pair with one secret.
type TokenIssuer struct {
	secret []byte
	now    func() time.Time
}

// NewTokenIssuer builds an issuer over the raw secret (decoded from the
// SOLTI_JWT_SECRET env by config). Empty secrets are rejected — a silent
// default secret would be a cross-installation forgery vector.
func NewTokenIssuer(secret []byte) (*TokenIssuer, error) {
	if len(secret) < 32 {
		return nil, fmt.Errorf("auth: jwt secret must be at least 32 bytes, got %d", len(secret))
	}
	return &TokenIssuer{secret: secret, now: time.Now}, nil
}

// IssueAccess issues a 15 minute access token for the user.
func (ti *TokenIssuer) IssueAccess(userID string) (AccessToken, error) {
	return ti.issue(userID, typAccess, AccessTokenTTL)
}

// IssueRefresh issues a 30 day refresh token for the user.
func (ti *TokenIssuer) IssueRefresh(userID string) (RefreshToken, error) {
	tok, err := ti.issue(userID, typRefresh, RefreshTokenTTL)
	return RefreshToken{Token: tok.Token, Expires: tok.Expires, UserID: tok.UserID}, err
}

func (ti *TokenIssuer) issue(userID, typ string, ttl time.Duration) (AccessToken, error) {
	now := ti.now()
	claims := jwt.MapClaims{
		"sub":    userID,
		"iss":    issuer,
		"aud":    expectedAud,
		"iat":    now.Unix(),
		"exp":    now.Add(ttl).Unix(),
		claimTyp: typ,
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(ti.secret)
	if err != nil {
		return AccessToken{}, fmt.Errorf("auth: sign token: %w", err)
	}
	return AccessToken{Token: signed, Expires: now.Add(ttl), UserID: userID}, nil
}

// VerifyAccess verifies a signed access token and returns its subject.
func (ti *TokenIssuer) VerifyAccess(token string) (string, error) {
	return ti.verify(token, typAccess)
}

// VerifyRefresh verifies a signed refresh token and returns its subject.
func (ti *TokenIssuer) VerifyRefresh(token string) (string, error) {
	return ti.verify(token, typRefresh)
}

// IssueSessionScoped issues a VM session-scoped token (typ is one of
// VMCallbackTokenType / TunnelJoinTokenType) whose subject is the
// agent-session id. Used for the §7.2 bootstrap bundle.
func (ti *TokenIssuer) IssueSessionScoped(typ, sessionID string, ttl time.Duration) (AccessToken, error) {
	switch typ {
	case VMCallbackTokenType, TunnelJoinTokenType:
	default:
		return AccessToken{}, fmt.Errorf("auth: session-scoped token type %q not allowed", typ)
	}
	return ti.issue(sessionID, typ, ttl)
}

// Token types for session-scoped VM tokens (exported for the §7.2/§7.3
// handlers and the future session-gateway).
const (
	VMCallbackTokenType = typVMCallback
	TunnelJoinTokenType = typTunnelJoin
)

// VerifySessionScoped verifies a session-scoped VM token and returns its
// subject (the agent-session id).
func (ti *TokenIssuer) VerifySessionScoped(token, wantTyp string) (string, error) {
	switch wantTyp {
	case VMCallbackTokenType, TunnelJoinTokenType:
	default:
		return "", ErrBadToken
	}
	return ti.verify(token, wantTyp)
}

func (ti *TokenIssuer) verify(token, wantTyp string) (string, error) {
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("auth: unexpected signing method %v", t.Header["alg"])
		}
		return ti.secret, nil
	}, jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithIssuer(issuer),
		jwt.WithAudience(expectedAud),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(clockSkewDrift),
		jwt.WithTimeFunc(ti.now))
	if err != nil || !parsed.Valid {
		return "", ErrBadToken
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return "", ErrBadToken
	}
	if typ, _ := claims[claimTyp].(string); typ != wantTyp {
		return "", ErrBadToken
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return "", ErrBadToken
	}
	return sub, nil
}
