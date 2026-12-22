// Package vmtoken implements the SOLTI_VM_TOKEN lifecycle (solti-oss
// spec §7.2): one-time, TTL-bounded (15 min), pre-bound to the agent
// session, stored hashed (SHA-256 in vm_tokens.token_hash), rotated only
// while unused, and bound to the OBSERVED provider VM id at first use
// (mismatch → 403 + session failed:vm_identity_mismatch).
package vmtoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// DefaultTTL is the §7.2 token time-to-live.
const DefaultTTL = 15 * time.Minute

// Errors surfaced by verification; callers map them to HTTP codes:
// ErrUnknown/ErrUsed/ErrExpired → 401, ErrSessionTerminal → 409.
var (
	ErrUnknown = errors.New("vmtoken: unknown token")
	ErrUsed    = errors.New("vmtoken: token already used (single-use, §7.2)")
	ErrExpired = errors.New("vmtoken: token expired")
	// ErrAlreadyBound marks a rotation attempt after first use — the VM
	// identity is already bound; rotating now would orphan a live VM.
	ErrAlreadyBound = errors.New("vmtoken: token already bound to a VM")
)

// Record is a stored vm_tokens row.
type Record struct {
	ID        string
	SessionID string
	ExpiresAt time.Time
	UsedAt    *time.Time
	BoundVM   json.RawMessage

	// tokenHash backs the in-memory backend (unexported: never leaves
	// the package).
	tokenHash []byte
}

// Backend persists vm_tokens rows. PGBackend (production, the §6.2
// vm_tokens table) and MemoryBackend (tests) implement it.
type Backend interface {
	// Upsert inserts (or ROTATES: replaces the session's token) unless
	// the current token is already used — the SQL-level
	// `WHERE used_at IS NULL` guard keeps rotate-before-use semantics
	// race-safe across replicas.
	Upsert(ctx context.Context, sessionID string, tokenHash []byte, expiresAt time.Time) error
	// Get resolves a stored hash to its record; not found → ErrUnknown.
	Get(ctx context.Context, tokenHash []byte) (Record, error)
	// Burn marks the record used + binds the provider VM id; succeeds
	// only if the row is still unused (single-use, §7.2).
	Burn(ctx context.Context, tokenID string, usedAt time.Time, boundVM []byte) error
}

// Store implements mint/verify/burn over a Backend.
type Store struct {
	backend Backend
	now     func() time.Time
}

// NewStore builds the store.
func NewStore(backend Backend) *Store { return &Store{backend: backend, now: time.Now} }

// Mint creates (or rotates — replacing any prior UNUSED token for the
// session) a fresh single-use token. The clear token is returned exactly
// once and goes into the VM user-data payload (§7.2); only its SHA-256
// is stored.
func (s *Store) Mint(ctx context.Context, sessionID string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	clear, hash, err := newToken()
	if err != nil {
		return "", err
	}
	if err := s.backend.Upsert(ctx, sessionID, hash, s.now().Add(ttl)); err != nil {
		return "", fmt.Errorf("vmtoken: mint: %w", err)
	}
	return clear, nil
}

// Verify resolves a clear token to its record, enforcing unused +
// unexpired (§7.2 step 3). Replay of a used token returns ErrUsed.
func (s *Store) Verify(ctx context.Context, clear string) (Record, error) {
	rec, err := s.backend.Get(ctx, TokenHash(clear))
	if err != nil {
		return Record{}, err
	}
	if rec.UsedAt != nil {
		return Record{}, ErrUsed
	}
	if s.now().After(rec.ExpiresAt) {
		return Record{}, ErrExpired
	}
	return rec, nil
}

// Burn marks the token used and binds it to the observed provider VM id
// (§7.2 step 3). Binding must happen exactly once; backends enforce the
// used_at IS NULL guard so concurrent bootstrap attempts race-safe.
func (s *Store) Burn(ctx context.Context, tokenID string, boundVM map[string]any) error {
	bound, err := json.Marshal(boundVM)
	if err != nil {
		return fmt.Errorf("vmtoken: bind: %w", err)
	}
	if err := s.backend.Burn(ctx, tokenID, s.now(), bound); err != nil {
		return err
	}
	return nil
}

// newToken draws 32 random bytes → clear token; only the SHA-256 digest
// is stored (mirrors api_keys hygiene, §4/§12).
func newToken() (clear string, hash []byte, err error) {
	buf := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", nil, fmt.Errorf("vmtoken: generation failed: %w", err)
	}
	clear = "soltivm_" + fmt.Sprintf("%x", buf)
	return clear, TokenHash(clear), nil
}

// TokenHash is the stored digest of a clear token.
func TokenHash(clear string) []byte {
	sum := sha256.Sum256([]byte(clear))
	return sum[:]
}

// VerifyHash is a constant-time digest comparison (defense in depth).
func VerifyHash(clear string, stored []byte) bool {
	return subtle.ConstantTimeCompare(TokenHash(clear), stored) == 1
}
