package auth

import (
	"crypto/rand"
	"encoding/base64"
)

func bytes32Secret() []byte {
	// Deterministic 32-byte test secret (production secrets come from
	// SOLTI_JWT_SECRET via config).
	return []byte("0123456789abcdef0123456789abcdef")
}

func base64Decode(seg string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// tamperLastSegment replaces the signature with an equal-length forgery.
func tamperLastSegment(token string) string {
	i := len(token) - 1
	for i > 0 && token[i] != '.' {
		i--
	}
	head := token[:i+1]
	sig := make([]byte, 24)
	rand.Read(sig) //nolint:errcheck // test-only entropy
	return head + base64.RawURLEncoding.EncodeToString(sig)
}
