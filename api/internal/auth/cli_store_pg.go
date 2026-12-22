package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGCLIAuthStore is the production CLIAuthStore (§4): pending CLI
// authorizations and single-use codes persist in Postgres so any API
// replica can serve /auth/cli/start, approval, and token exchange in a
// multi-pod deployment (the W2 memory store only worked within one
// process). Codes are stored SHA-256-hashed like api_keys.
type PGCLIAuthStore struct {
	pool *pgxpool.Pool
}

// NewPGCLIAuthStore builds the DB-backed store over pool.
func NewPGCLIAuthStore(pool *pgxpool.Pool) *PGCLIAuthStore {
	return &PGCLIAuthStore{pool: pool}
}

// SaveCLIStart implements CLIAuthStore (overwrite on state collision).
func (s *PGCLIAuthStore) SaveCLIStart(ctx context.Context, start CLIStart) error {
	if start.State == "" || start.CodeChallenge == "" || start.RedirectURI == "" {
		return errors.New("auth: cli start missing state/challenge/redirect")
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM cli_auth_starts WHERE created_at < now() - $1::interval
	`, cliPendingTTL); err != nil {
		return fmt.Errorf("auth: cli start gc: %w", err)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO cli_auth_starts (state, code_challenge, redirect_uri, created_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (state) DO UPDATE
		SET code_challenge = EXCLUDED.code_challenge,
		    redirect_uri   = EXCLUDED.redirect_uri,
		    created_at     = EXCLUDED.created_at
	`, start.State, start.CodeChallenge, start.RedirectURI, start.CreatedAt)
	if err != nil {
		return fmt.Errorf("auth: cli start save: %w", err)
	}
	return nil
}

// TakeCLIStart implements CLIAuthStore (single-use pop with TTL).
func (s *PGCLIAuthStore) TakeCLIStart(ctx context.Context, state string) (CLIStart, error) {
	var start CLIStart
	var createdAt time.Time
	err := s.pool.QueryRow(ctx, `
		DELETE FROM cli_auth_starts
		WHERE state = $1
		RETURNING state, code_challenge, redirect_uri, created_at
	`, state).Scan(&start.State, &start.CodeChallenge, &start.RedirectURI, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return CLIStart{}, ErrCLIAuthUnknown
	}
	if err != nil {
		return CLIStart{}, fmt.Errorf("auth: cli start take: %w", err)
	}
	if time.Since(createdAt) > cliPendingTTL {
		return CLIStart{}, ErrCLIAuthUnknown
	}
	return start, nil
}

// SaveCLICode implements CLIAuthStore (SHA-256-hashed, like api_keys).
func (s *PGCLIAuthStore) SaveCLICode(ctx context.Context, code CLIAuthCode, challenge string) error {
	if code.Code == "" {
		return errors.New("auth: empty cli code")
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM cli_auth_codes WHERE expires_at < now()
	`); err != nil {
		return fmt.Errorf("auth: cli code gc: %w", err)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO cli_auth_codes (code_hash, user_id, code_challenge, expires_at)
		VALUES ($1, $2, $3, $4)
	`, hashCLICode(code.Code), code.UserID, challenge, code.ExpiresAt)
	if err != nil {
		return fmt.Errorf("auth: cli code save: %w", err)
	}
	return nil
}

// ConsumeCLICode implements CLIAuthStore: hash lookup, race-safe
// single-use burn, expiry, and PKCE S256 verification; on success it
// issues the bound user's token pair.
func (s *PGCLIAuthStore) ConsumeCLICode(ctx context.Context, code, verifier string, ti *TokenIssuer) (CLIAuthResult, error) {
	if ti == nil {
		return CLIAuthResult{}, errors.New("auth: nil token issuer")
	}
	var userID, challenge string
	var expiresAt time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, code_challenge, expires_at
		FROM cli_auth_codes
		WHERE code_hash = $1 AND used_at IS NULL
	`, hashCLICode(code)).Scan(&userID, &challenge, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Distinguish replay (used) from unknown so the caller sees the
		// same errors the memory store produced.
		var used bool
		if e := s.pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM cli_auth_codes WHERE code_hash = $1 AND used_at IS NOT NULL)
		`, hashCLICode(code)).Scan(&used); e == nil && used {
			return CLIAuthResult{}, ErrCLIAuthUsed
		}
		return CLIAuthResult{}, ErrCLIAuthUnknown
	}
	if err != nil {
		return CLIAuthResult{}, fmt.Errorf("auth: cli code consume: %w", err)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE cli_auth_codes SET used_at = now()
		WHERE code_hash = $1 AND used_at IS NULL
	`, hashCLICode(code))
	if err != nil {
		return CLIAuthResult{}, fmt.Errorf("auth: cli code burn: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return CLIAuthResult{}, ErrCLIAuthUsed
	}
	if time.Now().After(expiresAt) {
		return CLIAuthResult{}, ErrCLIAuthUnknown
	}
	if !ValidateCodeVerifier(verifier) || CodeChallengeS256(verifier) != challenge {
		return CLIAuthResult{}, ErrCLIVerifierMismatch
	}
	access, err := ti.IssueAccess(userID)
	if err != nil {
		return CLIAuthResult{}, err
	}
	refresh, err := ti.IssueRefresh(userID)
	if err != nil {
		return CLIAuthResult{}, err
	}
	return CLIAuthResult{Access: access, Refresh: refresh}, nil
}

// hashCLICode derives the stored digest of a single-use code.
func hashCLICode(code string) []byte {
	sum := sha256.Sum256([]byte(code))
	return sum[:]
}
