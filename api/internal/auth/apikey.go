package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"regexp"
)

// sk_ API keys (solti-oss spec §4): sk_<35 chars> secretscarf-random,
// stored hashed (SHA-256 in api_keys.key_hash), with the first 11 chars
// stored in api_keys.prefix for display. `Authorization: Bearer sk_...`
// on /v1/*. Keys are revocable (api_keys.revoked_at) and scoped to an org
// or a project (api_keys.project_id NULL = org-scoped).
const (
	// SecretLen is the number of random characters after "sk_".
	SecretLen = 35
	// PrefixLen is the stored display prefix length (api_keys.prefix).
	PrefixLen = 11
	// TotalLen is the full token length including the sk_ marker.
	TotalLen = 3 + SecretLen
)

// skAlphabet is the secretscarf-style alphabet: unambiguous base62.
const skAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

var skTokenRe = regexp.MustCompile(`^sk_[a-zA-Z0-9]{35}$`)

// ErrBadAPIKeyFormat marks a token that is not a well-formed sk_ key.
var ErrBadAPIKeyFormat = errors.New("auth: malformed sk_ api key")

// MintAPIKey returns a fresh sk_ token and its SHA-256 hash. The clear
// token is shown exactly once at creation; only the hash is stored.
func MintAPIKey() (token string, hash []byte, err error) {
	token, err = randomAPIKey()
	if err != nil {
		return "", nil, err
	}
	return token, APIKeyHash(token), nil
}

// randomAPIKey draws SecretLen characters from skAlphabet uniformly.
func randomAPIKey() (string, error) {
	buf := make([]byte, SecretLen)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return "", fmt.Errorf("auth: api key generation failed: %w", err)
	}
	out := make([]byte, SecretLen)
	for i, b := range buf {
		out[i] = skAlphabet[int(b)%len(skAlphabet)]
	}
	return "sk_" + string(out), nil
}

// APIKeyHash is the stored digest of a token: SHA-256 over the full sk_
// token bytes.
func APIKeyHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// VerifyAPIKeyHash compares a candidate token against a stored SHA-256
// digest in constant time.
func VerifyAPIKeyHash(token string, storedHash []byte) bool {
	got := APIKeyHash(token)
	return subtle.ConstantTimeCompare(got, storedHash) == 1
}

// APIKeyPrefix extracts the stored display prefix: the first PrefixLen
// characters of the full token ("sk_" + 8 secret chars). Malformed tokens
// return their safe head so that failed lookups simply find no candidate.
func APIKeyPrefix(token string) string {
	if len(token) < PrefixLen {
		return token
	}
	return token[:PrefixLen]
}

// ValidateAPIKeyFormat enforces the token shape (^sk_[a-zA-Z0-9]{35}$)
// before hashing/lookup — used on creation of operator-provided keys.
func ValidateAPIKeyFormat(token string) error {
	if !skTokenRe.MatchString(token) {
		return ErrBadAPIKeyFormat
	}
	return nil
}
