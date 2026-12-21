//go:build integration

// Bootstrap integration tests (solti-oss spec §5.2) against a real
// Postgres. Run via `make test-integration`, which boots a disposable
// postgres:18 container, points SOLTI_TEST_BOOTSTRAP_DSN at it, and
// cleans the container up afterwards. Unit test runs skip this file.
package bootstrap

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/solti-oss/solti/api/internal/db"
)

// verifyHash checks a stored SHA-256 digest against a clear token.
func verifyHash(token string, stored []byte) bool {
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], stored) == 1
}

func testPool(t *testing.T) *pgxpool.Pool {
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
		t.Fatalf("db.Migrate error = %v", err)
	}
	return pool
}

func cleanSlate(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`TRUNCATE bootstrap_state, api_keys, projects, org_members, orgs, users CASCADE`)
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

func baseEnv() map[string]string {
	return map[string]string{
		"SOLTI_BOOTSTRAP_USER_EMAIL":    "admin@example.com",
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "first-boot-password",
		"SOLTI_BOOTSTRAP_ORG_NAME":      "Main Org",
		"SOLTI_BOOTSTRAP_PROJECT_NAME":  "default",
		"SOLTI_BOOTSTRAP_RESULT_FILE":   "", // set per-test
	}
}

func TestIntegrationFirstBootCreatesUserOrgProject(t *testing.T) {
	pool := testPool(t)
	cleanSlate(t, pool)
	ctx := context.Background()
	runner := NewRunner()

	env := baseEnv()
	resultDir := t.TempDir()
	env["SOLTI_BOOTSTRAP_RESULT_FILE"] = filepath.Join(resultDir, "bootstrap-result.json")
	env["SOLTI_BOOTSTRAP_API_KEY_NAME"] = "bootstrap-key"

	decl, err := Load(getenv(env))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	res, err := runner.Run(ctx, pool, decl, getenv(env), nil)
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if res.Status != StatusApplied {
		t.Fatalf("status = %q, want applied", res.Status)
	}
	if res.UserID == "" || res.OrgID == "" || res.ProjectID == "" {
		t.Fatalf("ids empty: %+v", res)
	}
	if res.APIKey == nil || !res.APIKey.Generated || res.APIKey.Token == "" {
		t.Fatalf("generated api key missing: %+v", res.APIKey)
	}

	// Rows exist with the expected shape.
	var role string
	if err := pool.QueryRow(ctx,
		`SELECT role FROM org_members WHERE org_id=$1 AND user_id=$2`, res.OrgID, res.UserID).Scan(&role); err != nil {
		t.Fatalf("org_members row missing: %v", err)
	}
	if role != "org_admin" {
		t.Fatalf("bootstrap member role = %q, want org_admin", role)
	}
	var keyHash []byte
	var keyPrefix string
	if err := pool.QueryRow(ctx,
		`SELECT key_hash, prefix FROM api_keys WHERE id=$1`, res.APIKey.ID).Scan(&keyHash, &keyPrefix); err != nil {
		t.Fatalf("api_keys row missing: %v", err)
	}
	if !verifyHash(res.APIKey.Token, keyHash) {
		t.Fatal("stored key_hash does not verify against the clear token")
	}
	if keyPrefix != res.APIKey.Token[:11] {
		t.Fatalf("stored prefix = %q, want first 11 chars", keyPrefix)
	}

	// Artifact written with mode 0600.
	artPath := env["SOLTI_BOOTSTRAP_RESULT_FILE"]
	info, err := os.Stat(artPath)
	if err != nil {
		t.Fatalf("artifact not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("artifact mode = %o, want 600", perm)
	}
}

func TestIntegrationUnchangedDigestIsNoOp(t *testing.T) {
	pool := testPool(t)
	cleanSlate(t, pool)
	ctx := context.Background()
	runner := NewRunner()

	env := baseEnv()
	env["SOLTI_BOOTSTRAP_RESULT_FILE"] = filepath.Join(t.TempDir(), "r.json")
	env["SOLTI_BOOTSTRAP_API_KEY_NAME"] = "bootstrap-key"

	decl, err := Load(getenv(env))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	first, err := runner.Run(ctx, pool, decl, getenv(env), nil)
	if err != nil {
		t.Fatalf("first Run error = %v", err)
	}

	second, err := runner.Run(ctx, pool, decl, getenv(env), nil)
	if err != nil {
		t.Fatalf("second Run error = %v", err)
	}
	if second.Status != StatusSkipped {
		t.Fatalf("second run status = %q, want skipped", second.Status)
	}
	if second.APIKey != nil {
		t.Fatal("skipped run must not mint another api key")
	}

	// Still exactly one of each object.
	var users, orgs, projects, keys int
	pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&users)
	pool.QueryRow(ctx, `SELECT count(*) FROM orgs`).Scan(&orgs)
	pool.QueryRow(ctx, `SELECT count(*) FROM projects`).Scan(&projects)
	pool.QueryRow(ctx, `SELECT count(*) FROM api_keys`).Scan(&keys)
	if users != 1 || orgs != 1 || projects != 1 || keys != 1 {
		t.Fatalf("counts users=%d orgs=%d projects=%d keys=%d, want 1/1/1/1", users, orgs, projects, keys)
	}
	_ = first
}

func TestIntegrationChangedDigestWithoutReapplyFailsFast(t *testing.T) {
	pool := testPool(t)
	cleanSlate(t, pool)
	ctx := context.Background()
	runner := NewRunner()

	env := baseEnv()
	env["SOLTI_BOOTSTRAP_RESULT_FILE"] = filepath.Join(t.TempDir(), "r.json")
	decl, err := Load(getenv(env))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if _, err := runner.Run(ctx, pool, decl, getenv(env), nil); err != nil {
		t.Fatalf("first Run error = %v", err)
	}

	env["SOLTI_BOOTSTRAP_PROJECT_NAME"] = "renamed-project"
	decl2, err := Load(getenv(env))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	_, err = runner.Run(ctx, pool, decl2, getenv(env), nil)
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("changed digest error = %v, want ErrDigestMismatch", err)
	}
	// Original project untouched.
	var count int
	pool.QueryRow(ctx, `SELECT count(*) FROM projects`).Scan(&count)
	if count != 1 {
		t.Fatalf("projects = %d, want 1", count)
	}
}

func TestIntegrationChangedDigestWithReapplyAppliesDelta(t *testing.T) {
	pool := testPool(t)
	cleanSlate(t, pool)
	ctx := context.Background()
	runner := NewRunner()

	env := baseEnv()
	env["SOLTI_BOOTSTRAP_RESULT_FILE"] = filepath.Join(t.TempDir(), "r.json")
	env["SOLTI_BOOTSTRAP_ORG_SLUG"] = "main-org"

	dir := t.TempDir()
	path := filepath.Join(dir, "bootstrap.yaml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write bootstrap.yaml: %v", err)
		}
	}
	envFile := map[string]string{
		"SOLTI_BOOTSTRAP_FILE":          path,
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "pw-one",
		"SOLTI_BOOTSTRAP_RESULT_FILE":   env["SOLTI_BOOTSTRAP_RESULT_FILE"],
	}

	write("version: 1\nallow_reapply: true\nuser:\n  email: admin@example.com\n  password_env: SOLTI_BOOTSTRAP_USER_PASSWORD\norg:\n  name: Main Org\n  slug: main-org\nproject:\n  name: default\n  slug: default\n")
	decl, err := Load(getenv(envFile))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	first, err := runner.Run(ctx, pool, decl, getenv(envFile), nil)
	if err != nil || first.Status != StatusApplied {
		t.Fatalf("first Run = (%+v, %v)", first, err)
	}

	// Changed digest: adds a second project; user/org stay untouched.
	write("version: 1\nallow_reapply: true\nuser:\n  email: admin@example.com\n  password_env: SOLTI_BOOTSTRAP_USER_PASSWORD\norg:\n  name: Main Org\n  slug: main-org\nproject:\n  name: second\n  slug: second\n")
	decl2, err := Load(getenv(envFile))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	second, err := runner.Run(ctx, pool, decl2, getenv(envFile), nil)
	if err != nil {
		t.Fatalf("second Run error = %v", err)
	}
	if second.Status != StatusReapplied {
		t.Fatalf("status = %q, want reapplied", second.Status)
	}
	if second.UserID != first.UserID || second.OrgID != first.OrgID {
		t.Fatal("reapply must reuse existing user/org ids, never overwrite")
	}
	if second.ProjectID == first.ProjectID {
		t.Fatal("delta did not create the new project")
	}
	var count int
	pool.QueryRow(ctx, `SELECT count(*) FROM projects`).Scan(&count)
	if count != 2 {
		t.Fatalf("projects = %d, want 2 (old kept + new created)", count)
	}
}
