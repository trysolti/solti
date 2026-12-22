package auth

import (
	"testing"
)

// newTestIssuer builds the deterministic §4 issuer for api-internal
// tests (the core helper lives with the moved JWT tests in
// internal/auth).
func newTestIssuer(t *testing.T) *TokenIssuer {
	t.Helper()
	ti, err := NewTokenIssuer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewTokenIssuer error = %v", err)
	}
	return ti
}
