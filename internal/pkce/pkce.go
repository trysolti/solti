// Package pkce implements the RFC 7636 PKCE primitives shared by
// solti-api (server-side CLI flow, solti-oss spec §4) and the solti CLI
// (client-side loopback login). Module-root internal: importable by all
// components in the monorepo.
package pkce

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
)

// verifierRe enforces the RFC 7636 code_verifier charset:
// [A-Za-z0-9-._~]{43,128}.
var verifierRe = regexp.MustCompile(`^[A-Za-z0-9\-._~]{43,128}$`)

// verifierEntropy is the number of random bytes drawn per verifier
// (68 bytes → ~91 base64url chars, inside the 43..128 RFC window).
const verifierEntropy = 68

// reader is the entropy source (swapped by tests).
var reader io.Reader = rand.Reader

// NewCodeVerifier returns a fresh RFC 7636 code_verifier string.
func NewCodeVerifier() (string, error) {
	buf := make([]byte, verifierEntropy)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return "", fmt.Errorf("pkce: code verifier generation failed: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// CodeChallengeS256 derives the S256 code_challenge from a verifier:
// BASE64URL-ENCODE(SHA256(ASCII(code_verifier))) per RFC 7636 §4.2.
func CodeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ValidateCodeVerifier checks a verifier against the RFC 7636 charset and
// length constraints. The API rejects exchanges whose verifier does not
// satisfy this before hashing.
func ValidateCodeVerifier(verifier string) bool {
	return verifierRe.MatchString(verifier)
}

// NewState returns an unpredictable state token for CSRF protection of
// the CLI login round trip.
func NewState() (string, error) {
	buf := make([]byte, 24)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return "", fmt.Errorf("pkce: state generation failed: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
