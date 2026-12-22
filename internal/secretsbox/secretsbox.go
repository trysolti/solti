// Package secretsbox seals session secret material (template env values,
// §12) at rest with AES-256-GCM keyed by SOLTI_SECRETS_KEY. Wire format:
// base64(nonce ‖ ciphertext‖tag); only the sealed form is ever stored.
package secretsbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// ErrNotSealed marks a value that is not a sealed box.
var ErrNotSealed = errors.New("secretsbox: value is not a sealed box")

// Sealer seals and opens secret values with one key.
type Sealer struct {
	aead cipher.AEAD
}

// New derives the AES-256 key from the configured SOLTI_SECRETS_KEY
// value (any non-empty byte string; SHA-256 gives the 32-byte key).
func New(key []byte) (*Sealer, error) {
	if len(key) == 0 {
		return nil, errors.New("secretsbox: empty key")
	}
	sum := sha256.Sum256(key)
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, fmt.Errorf("secretsbox: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secretsbox: %w", err)
	}
	return &Sealer{aead: aead}, nil
}

// Seal encrypts plaintext into the stored-at-rest form.
func (s *Sealer) Seal(plaintext []byte) (string, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("secretsbox: nonce: %w", err)
	}
	sealed := s.aead.Seal(nonce, nonce, plaintext, nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Open decrypts a value produced by Seal.
func (s *Sealer) Open(sealed string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return nil, ErrNotSealed
	}
	if len(raw) < s.aead.NonceSize() {
		return nil, ErrNotSealed
	}
	nonce, body := raw[:s.aead.NonceSize()], raw[s.aead.NonceSize():]
	plaintext, err := s.aead.Open(nil, nonce, body, nil)
	if err != nil {
		return nil, ErrNotSealed
	}
	return plaintext, nil
}
