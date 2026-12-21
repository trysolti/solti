package auth

import (
	"strings"
	"testing"
	"time"
)

func newTestIssuer(t *testing.T) *TokenIssuer {
	t.Helper()
	ti, err := NewTokenIssuer(bytes32Secret())
	if err != nil {
		t.Fatalf("NewTokenIssuer error = %v", err)
	}
	return ti
}

func TestJWTIssueVerifyAccess(t *testing.T) {
	ti := newTestIssuer(t)
	tok, err := ti.IssueAccess("user-123")
	if err != nil {
		t.Fatalf("IssueAccess error = %v", err)
	}
	if tok.Expires.Sub(time.Now()) <= 0 {
		t.Fatalf("access expiry %v is not in the future", tok.Expires)
	}
	sub, err := ti.VerifyAccess(tok.Token)
	if err != nil {
		t.Fatalf("VerifyAccess error = %v", err)
	}
	if sub != "user-123" {
		t.Fatalf("VerifyAccess sub = %q, want user-123", sub)
	}
}

func TestJWTHS256AlgInHeader(t *testing.T) {
	ti := newTestIssuer(t)
	tok, err := ti.IssueAccess("u")
	if err != nil {
		t.Fatalf("IssueAccess error = %v", err)
	}
	// HS256 token shape: header segment decodes to {"alg":"HS256","typ":"JWT"}.
	head := strings.SplitN(tok.Token, ".", 2)[0]
	if !strings.Contains(head, "HS256") && !strings.Contains(b64JSON(head), "HS256") {
		t.Fatalf("token header %q does not declare HS256", head)
	}
}

func b64JSON(seg string) string {
	// helper only used to decode the header segment
	dec, err := base64Decode(seg)
	if err != nil {
		return ""
	}
	return dec
}

func TestJWTRefreshTTLAndTypeSeparation(t *testing.T) {
	ti := newTestIssuer(t)
	ref, err := ti.IssueRefresh("user-7")
	if err != nil {
		t.Fatalf("IssueRefresh error = %v", err)
	}
	if ref.Expires.Sub(time.Now()) < 29*24*time.Hour {
		t.Fatalf("refresh TTL too short: %v", ref.Expires.Sub(time.Now()))
	}
	if _, err := ti.VerifyAccess(ref.Token); err == nil {
		t.Fatal("VerifyAccess(refresh token) succeeded; token types must not cross-verify")
	}
	got, err := ti.VerifyRefresh(ref.Token)
	if err != nil || got != "user-7" {
		t.Fatalf("VerifyRefresh = (%q, %v), want (user-7, nil)", got, err)
	}
	access, err := ti.IssueAccess("user-7")
	if err != nil {
		t.Fatalf("IssueAccess error = %v", err)
	}
	if _, err := ti.VerifyRefresh(access.Token); err == nil {
		t.Fatal("VerifyRefresh(access token) succeeded; token types must not cross-verify")
	}
}

func TestJWTRejectsTamperedAndForeignTokens(t *testing.T) {
	ti := newTestIssuer(t)
	other, err := NewTokenIssuer([]byte("this-is-a-different-32-byte-secret!!"))
	if err != nil {
		t.Fatalf("NewTokenIssuer(other) error = %v", err)
	}

	tok, err := ti.IssueAccess("u1")
	if err != nil {
		t.Fatalf("IssueAccess error = %v", err)
	}
	// Signature stripping / tampering
	tampered := tamperLastSegment(tok.Token)
	if _, err := ti.VerifyAccess(tampered); err == nil {
		t.Fatal("VerifyAccess(tampered) succeeded, want error")
	}
	// Different secret (foreign issuer)
	if _, err := other.VerifyAccess(tok.Token); err == nil {
		t.Fatal("VerifyAccess(token of other secret) succeeded, want error")
	}
	// Garbage
	if _, err := ti.VerifyAccess("not.a.jwt"); err == nil {
		t.Fatal("VerifyAccess(garbage) succeeded, want error")
	}
}

func TestJWTRoundTripAcrossIssuerInstances(t *testing.T) {
	secret := bytes32Secret()
	a, err := NewTokenIssuer(secret)
	if err != nil {
		t.Fatalf("NewTokenIssuer error = %v", err)
	}
	b, err := NewTokenIssuer(secret)
	if err != nil {
		t.Fatalf("NewTokenIssuer error = %v", err)
	}
	tok, err := a.IssueRefresh("same-secret")
	if err != nil {
		t.Fatalf("IssueRefresh error = %v", err)
	}
	if got, err := b.VerifyRefresh(tok.Token); err != nil || got != "same-secret" {
		t.Fatalf("cross-instance VerifyRefresh = (%q, %v)", got, err)
	}
}

func TestJWTSecretTooShortRejected(t *testing.T) {
	if _, err := NewTokenIssuer([]byte("short")); err == nil {
		t.Fatal("NewTokenIssuer(9-byte secret) succeeded, want error")
	}
}
