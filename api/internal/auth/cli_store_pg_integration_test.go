//go:build integration

// PGCLIAuthStore integration tests (solti-oss spec §4 CLI PKCE flow):
// full start → approve → exchange against real Postgres, single-use
// replay rejection, PKCE mismatch, TTL expiry, and a two-replica
// simulation (separate store instances sharing the pool).
// Run via `make test-integration`.
package auth

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/solti-oss/solti/internal/db"
)

func cliTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SOLTI_TEST_BOOTSTRAP_DSN")
	if dsn == "" {
		t.Fatal("SOLTI_TEST_BOOTSTRAP_DSN not set; run via make test-integration")
	}
	pool, err := db.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("db.Open error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(context.Background(), pool); err != nil {
		t.Fatalf("migrate error = %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM cli_auth_codes`)
		_, _ = pool.Exec(context.Background(), `DELETE FROM cli_auth_starts`)
	})
	return pool
}

// cliTestUser inserts a throwaway user and returns its id (the
// cli_auth_codes FK targets users.id, §6.2).
func cliTestUser(t *testing.T, pool *pgxpool.Pool, email string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name) VALUES ($1, 'cli-test') RETURNING id
	`, email).Scan(&id); err != nil {
		t.Fatalf("insert test user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM cli_auth_codes WHERE user_id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id)
	})
	return id
}

func TestPGCLIAuthStoreFullFlow(t *testing.T) {
	pool := cliTestPool(t)
	ctx := context.Background()
	store := NewPGCLIAuthStore(pool)
	tokens := newTestIssuer(t)

	verifier, err := NewCodeVerifier()
	if err != nil {
		t.Fatal(err)
	}
	challenge := CodeChallengeS256(verifier)

	// Replica A registers the start; replica B (fresh instance, same
	// DB) serves approval + exchange — the multi-pod contract.
	start := CLIStart{
		State:         "state-pg-1",
		CodeChallenge: challenge,
		RedirectURI:   "http://127.0.0.1:0/callback",
		CreatedAt:     time.Now(),
	}
	if err := store.SaveCLIStart(ctx, start); err != nil {
		t.Fatalf("SaveCLIStart: %v", err)
	}
	replicaB := NewPGCLIAuthStore(pool)
	got, err := replicaB.TakeCLIStart(ctx, start.State)
	if err != nil {
		t.Fatalf("TakeCLIStart on second replica: %v", err)
	}
	if got.CodeChallenge != challenge || got.RedirectURI != start.RedirectURI {
		t.Fatalf("start payload mismatch: %+v", got)
	}
	// Pop is single-use.
	if _, err := store.TakeCLIStart(ctx, start.State); err != ErrCLIAuthUnknown {
		t.Fatalf("second TakeCLIStart = %v, want ErrCLIAuthUnknown", err)
	}

	uid := cliTestUser(t, pool, "cli-pg-1@test.local")
	code, err := NewCLIAuthCode(uid, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := replicaB.SaveCLICode(ctx, code, challenge); err != nil {
		t.Fatalf("SaveCLICode: %v", err)
	}
	res, err := store.ConsumeCLICode(ctx, code.Code, verifier, tokens)
	if err != nil {
		t.Fatalf("ConsumeCLICode: %v", err)
	}
	if _, err := tokens.VerifyAccess(res.Access.Token); err != nil {
		t.Fatalf("issued access token invalid: %v", err)
	}
	// Replay (any replica) must fail.
	if _, err := replicaB.ConsumeCLICode(ctx, code.Code, verifier, tokens); err != ErrCLIAuthUsed {
		t.Fatalf("replay = %v, want ErrCLIAuthUsed", err)
	}
}

func TestPGCLIAuthStoreVerifierMismatchAndExpiry(t *testing.T) {
	pool := cliTestPool(t)
	ctx := context.Background()
	store := NewPGCLIAuthStore(pool)
	tokens := newTestIssuer(t)

	verifier, err := NewCodeVerifier()
	if err != nil {
		t.Fatal(err)
	}
	challenge := CodeChallengeS256(verifier)

	uid := cliTestUser(t, pool, "cli-pg-2@test.local")
	code, err := NewCLIAuthCode(uid, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCLICode(ctx, code, challenge); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConsumeCLICode(ctx, code.Code, "wrong-verifier-0123456789abcdef", tokens); err != ErrCLIVerifierMismatch {
		t.Fatalf("bad verifier = %v, want ErrCLIVerifierMismatch", err)
	}
	if _, err := store.ConsumeCLICode(ctx, "no-such-code-value-000000000000", verifier, tokens); err != ErrCLIAuthUnknown {
		t.Fatalf("unknown code = %v, want ErrCLIAuthUnknown", err)
	}

	// Expired codes are rejected even before being burned.
	uid = cliTestUser(t, pool, "cli-pg-3@test.local")
	expired, err := NewCLIAuthCode(uid, time.Now().Add(-cliCodeTTL-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCLICode(ctx, expired, challenge); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConsumeCLICode(ctx, expired.Code, verifier, tokens); err != ErrCLIAuthUnknown {
		t.Fatalf("expired code = %v, want ErrCLIAuthUnknown", err)
	}
}

func TestPGCLIAuthStoreStartTTL(t *testing.T) {
	pool := cliTestPool(t)
	ctx := context.Background()
	store := NewPGCLIAuthStore(pool)
	verifier, err := NewCodeVerifier()
	if err != nil {
		t.Fatal(err)
	}
	start := CLIStart{
		State:         "state-pg-expired",
		CodeChallenge: CodeChallengeS256(verifier),
		RedirectURI:   "solti://login",
		CreatedAt:     time.Now().Add(-cliPendingTTL - time.Minute),
	}
	if err := store.SaveCLIStart(ctx, start); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TakeCLIStart(ctx, start.State); err != ErrCLIAuthUnknown {
		t.Fatalf("expired start = %v, want ErrCLIAuthUnknown", err)
	}
}
