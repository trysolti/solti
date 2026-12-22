package vmtoken

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGBackend persists vm_tokens in Postgres (§6.2).
type PGBackend struct{ pool *pgxpool.Pool }

// NewPGBackend builds the production backend.
func NewPGBackend(pool *pgxpool.Pool) *PGBackend { return &PGBackend{pool: pool} }

// Upsert implements Backend (rotate only while unused, §7.2).
func (p *PGBackend) Upsert(ctx context.Context, sessionID string, tokenHash []byte, expiresAt time.Time) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO vm_tokens (session_id, token_hash, expires_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (session_id) DO UPDATE
		  SET token_hash = EXCLUDED.token_hash,
		      expires_at = EXCLUDED.expires_at,
		      used_at = NULL,
		      bound_vm = NULL
		WHERE vm_tokens.used_at IS NULL
	`, sessionID, tokenHash, expiresAt)
	if err != nil {
		return err
	}
	return nil
}

// Get implements Backend.
func (p *PGBackend) Get(ctx context.Context, tokenHash []byte) (Record, error) {
	var rec Record
	var expires time.Time
	var used *time.Time
	var bound []byte
	err := p.pool.QueryRow(ctx, `
		SELECT id, session_id, expires_at, used_at, bound_vm
		FROM vm_tokens WHERE token_hash = $1
	`, tokenHash).Scan(&rec.ID, &rec.SessionID, &expires, &used, &bound)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrUnknown
	}
	if err != nil {
		return Record{}, err
	}
	rec.ExpiresAt = expires
	rec.UsedAt = used
	if bound != nil {
		rec.BoundVM = bound
	}
	return rec, nil
}

// Burn implements Backend (single-use guard, §7.2).
func (p *PGBackend) Burn(ctx context.Context, tokenID string, usedAt time.Time, boundVM []byte) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE vm_tokens SET used_at = $2, bound_vm = $3
		WHERE id = $1 AND used_at IS NULL
	`, tokenID, usedAt, boundVM)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrUsed // already burned concurrently
	}
	return nil
}

// MemoryBackend is an in-process Backend for unit tests (same rotate +
// single-use semantics as the SQL).
type MemoryBackend struct {
	mu     sync.Mutex
	byHash map[string]*Record
	seq    int
}

// NewMemoryBackend builds an empty backend.
func NewMemoryBackend() *MemoryBackend {
	return &MemoryBackend{byHash: map[string]*Record{}}
}

// Upsert implements Backend.
func (m *MemoryBackend) Upsert(_ context.Context, sessionID string, tokenHash []byte, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, rec := range m.byHash {
		if rec.SessionID == sessionID {
			if rec.UsedAt != nil {
				return ErrAlreadyBound
			}
			delete(m.byHash, key)
		}
	}
	m.seq++
	m.byHash[hashKey(tokenHash)] = &Record{
		ID:        fmt.Sprintf("vm-token-%d", m.seq),
		SessionID: sessionID,
		ExpiresAt: expiresAt,
		tokenHash: append([]byte(nil), tokenHash...),
	}
	return nil
}

// Get implements Backend.
func (m *MemoryBackend) Get(_ context.Context, tokenHash []byte) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byHash[hashKey(tokenHash)]
	if !ok {
		return Record{}, ErrUnknown
	}
	out := *rec
	if rec.UsedAt != nil {
		t := *rec.UsedAt
		out.UsedAt = &t
	}
	return out, nil
}

// Burn implements Backend.
func (m *MemoryBackend) Burn(_ context.Context, tokenID string, usedAt time.Time, boundVM []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.byHash {
		if rec.ID == tokenID {
			if rec.UsedAt != nil {
				return ErrUsed
			}
			t := usedAt
			rec.UsedAt = &t
			rec.BoundVM = append([]byte(nil), boundVM...)
			return nil
		}
	}
	return ErrUnknown
}

func hashKey(h []byte) string { return string(h) }
