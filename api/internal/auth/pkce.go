package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
)

// CLI PKCE flow (solti-oss spec §4): `solti login` opens the browser at
// GET /auth/cli/start (PKCE S256 + state); the API redirects back to the
// CLI's loopback callback (or the solti:// deep link) with an
// authorization code; the CLI exchanges code + code_verifier for the
// token pair. This file holds the RFC 7636 primitives shared by the API
// handlers and the CLI implementation (cli/cmd/solti).

// verifierRe enforces the RFC 7636 code_verifier charset:
// [A-Za-z0-9-._~]{43,128}.
var verifierRe = regexp.MustCompile(`^[A-Za-z0-9\-._~]{43,128}$`)

// verifierEntropy is the number of random bytes drawn per verifier
// (68 bytes → ~91 base64url chars, inside the 43..128 RFC window).
const verifierEntropy = 68

// reader-local alias so tests can swap entropy via auth.reader.
func readFull(b []byte) error {
	_, err := io.ReadFull(reader, b)
	return err
}

// NewCodeVerifier returns a fresh RFC 7636 code_verifier string.
func NewCodeVerifier() (string, error) {
	buf := make([]byte, verifierEntropy)
	if err := readFull(buf); err != nil {
		return "", fmt.Errorf("auth: code verifier generation failed: %w", err)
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
	if err := readFull(buf); err != nil {
		return "", fmt.Errorf("auth: state generation failed: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
