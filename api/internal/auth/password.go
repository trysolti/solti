// Package auth implements solti's built-in authentication (solti-oss spec
// §4, decision B-2): argon2id email/password, hashed sk_ API keys, HS256
// JWT access/refresh tokens, and the CLI PKCE loopback flow. The external
// v3 Authorizer container does not exist in v4; this package replaces it.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/solti-oss/solti/internal/pkce"
)

// reader is the salt entropy source (overridden by tests).
var reader io.Reader = rand.Reader

// PKCE primitives are the shared RFC 7636 implementation
// (internal/pkce); re-exported here so the auth package keeps the
// single-surface API used by the server-side CLI flow.
var (
	NewCodeVerifier      = pkce.NewCodeVerifier
	CodeChallengeS256    = pkce.CodeChallengeS256
	ValidateCodeVerifier = pkce.ValidateCodeVerifier
	NewState             = pkce.NewState
)

// PHC encoding of an argon2id hash: $argon2id$v=19$m=...,t=...,p=...$salt$key
// with standard base64 (no padding, strict decode). Interactive password
// hashing defaults (RFC 9106 second recommendation): t=3, m=64 MiB, p=4.
const (
	phcVersion       = 19 // 0x13
	defaultTimeCost  = 3
	defaultMemoryKiB = 65536
	defaultThreads   = 4
	defaultKeyLen    = 32
	defaultSaltLen   = 16
)

// phcB64 is the PHC string encoding: standard base64 without padding,
// strict decode — a corrupted digest must never verify.
var phcB64 = base64.RawStdEncoding.Strict()

// PasswordHash mints an argon2id PHC string for users.password_hash with
// the package defaults.
func PasswordHash(password string) (string, error) {
	return passwordHashWithParams(password, Params{
		TimeCost:  defaultTimeCost,
		MemoryKiB: defaultMemoryKiB,
		Threads:   defaultThreads,
		KeyLen:    defaultKeyLen,
		SaltLen:   defaultSaltLen,
	})
}

// TestPasswordHash mints a hash with reduced cost for unit/integration
// tests only — never mint production password hashes with it.
func TestPasswordHash(password string) (string, error) {
	return passwordHashWithParams(password, Params{
		TimeCost: 1, MemoryKiB: 2048, Threads: 1, KeyLen: 32, SaltLen: 16,
	})
}

// Params are the explicit PHC parameters of one hash.
type Params struct {
	TimeCost  uint32
	MemoryKiB uint32
	Threads   uint8
	KeyLen    uint32
	SaltLen   uint32
}

func passwordHashWithParams(password string, p Params) (string, error) {
	if p.TimeCost == 0 || p.MemoryKiB == 0 || p.Threads == 0 || p.KeyLen == 0 || p.SaltLen == 0 {
		return "", errors.New("auth: zero argon2id parameter")
	}
	salt := make([]byte, p.SaltLen)
	if _, err := io.ReadFull(reader, salt); err != nil {
		return "", fmt.Errorf("auth: salt generation failed: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, p.TimeCost, p.MemoryKiB, p.Threads, p.KeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		phcVersion, p.MemoryKiB, p.TimeCost, p.Threads,
		phcB64.EncodeToString(salt), phcB64.EncodeToString(key)), nil
}

// VerifyPassword checks a password against a PHC string using the
// parameters encoded in the string. Malformed hashes and mismatches both
// return false — verification never panics or errors on hostile input.
// Only argon2id/argon2i strings decode (both minters produce argon2id).
func VerifyPassword(hash, password string) bool {
	p, salt, want, err := decodePHC(hash)
	if err != nil {
		return false
	}
	var got []byte
	switch p.variant {
	case "argon2id":
		got = argon2.IDKey([]byte(password), salt, p.TimeCost, p.MemoryKiB, p.Threads, uint32(len(want)))
	case "argon2i":
		got = argon2.Key([]byte(password), salt, p.TimeCost, p.MemoryKiB, p.Threads, uint32(len(want)))
	default:
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

type decodedPHC struct {
	variant   string
	TimeCost  uint32
	MemoryKiB uint32
	Threads   uint8
}

func decodePHC(hash string) (decodedPHC, []byte, []byte, error) {
	parts := strings.Split(hash, "$")
	// ["", variant, "v=19", "m=...,t=...,p=...", salt, key]
	if len(parts) != 6 || parts[0] != "" {
		return decodedPHC{}, nil, nil, errors.New("auth: not a PHC argon2 string")
	}
	variant := parts[1]
	if variant != "argon2id" && variant != "argon2i" {
		return decodedPHC{}, nil, nil, fmt.Errorf("auth: unsupported variant %q", variant)
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != phcVersion {
		return decodedPHC{}, nil, nil, fmt.Errorf("auth: unsupported version %q", parts[2])
	}
	var p decodedPHC
	p.variant = variant
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.MemoryKiB, &p.TimeCost, &p.Threads); err != nil {
		return decodedPHC{}, nil, nil, fmt.Errorf("auth: bad parameter segment %q", parts[3])
	}
	if p.MemoryKiB == 0 || p.TimeCost == 0 || p.Threads == 0 {
		return decodedPHC{}, nil, nil, errors.New("auth: zero parameter")
	}
	salt, err := phcB64.DecodeString(parts[4])
	if err != nil {
		return decodedPHC{}, nil, nil, fmt.Errorf("auth: bad salt: %w", err)
	}
	want, err := phcB64.DecodeString(parts[5])
	if err != nil {
		return decodedPHC{}, nil, nil, fmt.Errorf("auth: bad key: %w", err)
	}
	if len(salt) == 0 || len(want) == 0 {
		return decodedPHC{}, nil, nil, errors.New("auth: empty salt or key")
	}
	return p, salt, want, nil
}
