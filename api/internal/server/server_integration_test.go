//go:build integration

// HTTP-level integration tests for the W2 auth surface: login/refresh,
// /v1/me/summary (the §5.3 redirect payload), and the CLI PKCE loopback
// flow — exercised against the same disposable Postgres as the bootstrap
// integration tests (make test-integration).
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/api/internal/bootstrap"
	"github.com/solti-oss/solti/internal/db"
)

// applyBootstrapFixture runs the §5 declarative bootstrap env fixture
// (1 user/1 org/1 project, §5.2).
func applyBootstrapFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	env := map[string]string{
		"SOLTI_BOOTSTRAP_USER_EMAIL":    "admin@example.com",
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "login-test-password",
		"SOLTI_BOOTSTRAP_ORG_NAME":      "Main Org",
		"SOLTI_BOOTSTRAP_PROJECT_NAME":  "default",
	}
	decl, err := bootstrap.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("bootstrap.Load error = %v", err)
	}
	runner := bootstrap.NewRunner()
	if _, err := runner.Run(ctx, pool, decl, func(k string) string { return env[k] }, nil); err != nil {
		t.Fatalf("bootstrap.Run error = %v", err)
	}
}

func newTestServer(t *testing.T) (*httptest.Server, *auth.TokenIssuer, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("SOLTI_TEST_BOOTSTRAP_DSN")
	if dsn == "" {
		t.Fatal("SOLTI_TEST_BOOTSTRAP_DSN not set; run via make test-integration")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("db.Open error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("db.Migrate error = %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE bootstrap_state, api_keys, agent_sessions, session_events,
		workspace_volumes, cron_agent_sessions, cron_agent_session_runs, vm_tokens,
		project_secrets, projects, org_members, orgs, users CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	applyBootstrapFixture(t, ctx, pool)

	tokens, err := auth.NewTokenIssuer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewTokenIssuer error = %v", err)
	}
	return newTestServerWithOpts(t, nil, tokens)
}

// newTestServerWithOpts builds the fixture server; a nil pool opens a
// fresh one from SOLTI_TEST_BOOTSTRAP_DSN (with migrations + truncate +
// bootstrap).
func newTestServerWithOpts(t *testing.T, pool *pgxpool.Pool, tokens *auth.TokenIssuer, opts ...Option) (*httptest.Server, *auth.TokenIssuer, *pgxpool.Pool) {
	t.Helper()
	if pool == nil {
		dsn := os.Getenv("SOLTI_TEST_BOOTSTRAP_DSN")
		if dsn == "" {
			t.Fatal("SOLTI_TEST_BOOTSTRAP_DSN not set; run via make test-integration")
		}
		ctx := context.Background()
		var err error
		pool, err = db.Open(ctx, dsn)
		if err != nil {
			t.Fatalf("db.Open error = %v", err)
		}
		t.Cleanup(pool.Close)
		if err := db.Migrate(ctx, pool); err != nil {
			t.Fatalf("db.Migrate error = %v", err)
		}
		if _, err := pool.Exec(ctx, `TRUNCATE bootstrap_state, api_keys, agent_sessions, session_events,
			workspace_volumes, cron_agent_sessions, cron_agent_session_runs, vm_tokens,
			project_secrets, projects, org_members, orgs, users CASCADE`); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		applyBootstrapFixture(t, ctx, pool)
	}
	if tokens == nil {
		var err error
		tokens, err = auth.NewTokenIssuer([]byte("0123456789abcdef0123456789abcdef"))
		if err != nil {
			t.Fatalf("NewTokenIssuer error = %v", err)
		}
	}
	srv := New(pool, tokens, auth.NewMemoryCLIAuthStore(), opts...)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, tokens, pool
}

func postJSON(t *testing.T, url string, body any, headers map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp, out
}

// sendJSON is the generic request helper behind postJSON/doJSON.
func sendJSON(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		// Tolerate non-object bodies (array list responses, empty bodies).
		out = nil
	}
	return resp, out
}

func TestIntegrationLoginRefreshSummary(t *testing.T) {
	ts, _, _ := newTestServer(t)

	t.Run("wrong password rejected", func(t *testing.T) {
		resp, _ := postJSON(t, ts.URL+"/v1/auth/login",
			map[string]string{"email": "admin@example.com", "password": "wrong"}, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong password status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("unknown email indistinguishable", func(t *testing.T) {
		resp, _ := postJSON(t, ts.URL+"/v1/auth/login",
			map[string]string{"email": "ghost@example.com", "password": "wrong"}, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unknown email status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("login issues pair", func(t *testing.T) {
		resp, out := postJSON(t, ts.URL+"/v1/auth/login",
			map[string]string{"email": "admin@example.com", "password": "login-test-password"}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login status = %d, want 200 (%v)", resp.StatusCode, out)
		}
		access, _ := out["access_token"].(string)
		refresh, _ := out["refresh_token"].(string)
		if access == "" || refresh == "" {
			t.Fatalf("missing tokens in response: %v", out)
		}

		// §5.3 payload: bootstrap left exactly 1 org with exactly 1 project.
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/me/summary", nil)
		req.Header.Set("Authorization", "Bearer "+access)
		sresp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("summary request: %v", err)
		}
		defer sresp.Body.Close()
		if sresp.StatusCode != http.StatusOK {
			t.Fatalf("summary status = %d, want 200", sresp.StatusCode)
		}
		var summary struct {
			User struct {
				Email string `json:"email"`
			} `json:"user"`
			Orgs []struct {
				ID       string `json:"id"`
				Projects []any  `json:"projects"`
			} `json:"orgs"`
		}
		if err := json.NewDecoder(sresp.Body).Decode(&summary); err != nil {
			t.Fatalf("decode summary: %v", err)
		}
		if summary.User.Email != "admin@example.com" {
			t.Fatalf("summary email = %q", summary.User.Email)
		}
		if len(summary.Orgs) != 1 || len(summary.Orgs[0].Projects) != 1 {
			t.Fatalf("summary must show exactly 1 org / 1 project for the redirect rule, got %+v", summary)
		}

		// Refresh rotates the pair.
		resp2, out2 := postJSON(t, ts.URL+"/v1/auth/refresh",
			map[string]string{"refresh_token": refresh}, nil)
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("refresh status = %d (%v)", resp2.StatusCode, out2)
		}
		if out2["access_token"] == "" || out2["refresh_token"] == "" {
			t.Fatalf("refresh response missing tokens: %v", out2)
		}
	})

	t.Run("summary requires auth", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/me/summary", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated summary status = %d, want 401", resp.StatusCode)
		}
	})
}

func TestIntegrationCLIPKCELoopbackFlow(t *testing.T) {
	ts, tokens, _ := newTestServer(t)

	// Login to get an approver token.
	_, out := postJSON(t, ts.URL+"/v1/auth/login",
		map[string]string{"email": "admin@example.com", "password": "login-test-password"}, nil)
	access, _ := out["access_token"].(string)
	if access == "" {
		t.Fatalf("login failed: %v", out)
	}

	// CLI side: verifier + challenge + state.
	verifier, err := auth.NewCodeVerifier()
	if err != nil {
		t.Fatalf("NewCodeVerifier error = %v", err)
	}
	challenge := auth.CodeChallengeS256(verifier)
	state, err := auth.NewState()
	if err != nil {
		t.Fatalf("NewState error = %v", err)
	}
	loopback := "http://127.0.0.1:53901/callback"

	// GET /auth/cli/start registers the pending login.
	startURL := ts.URL + "/auth/cli/start?code_challenge=" + challenge + "&state=" + state + "&redirect_uri=" + loopback
	sresp, err := http.Get(startURL)
	if err != nil {
		t.Fatalf("cli start: %v", err)
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("cli start status = %d, want 200", sresp.StatusCode)
	}

	// Authenticated user approves; API returns the loopback redirect.
	resp, approveOut := postJSON(t, ts.URL+"/v1/auth/cli/approve",
		map[string]string{"state": state}, map[string]string{"Authorization": "Bearer " + access})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve status = %d (%v)", resp.StatusCode, approveOut)
	}
	redirectTo, _ := approveOut["redirect_to"].(string)
	if !strings.HasPrefix(redirectTo, loopback+"?code=") {
		t.Fatalf("redirect_to = %q, want loopback with code", redirectTo)
	}

	// Extract code from the redirect (what the loopback server would see).
	code := redirectBetween(redirectTo, "code=", "&")
	if code == "" {
		t.Fatalf("no code in redirect %q", redirectTo)
	}

	// POST /auth/cli/token exchanges code+verifier.
	resp2, tokenOut := postJSON(t, ts.URL+"/auth/cli/token",
		map[string]string{"code": code, "code_verifier": verifier}, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("token exchange status = %d (%v)", resp2.StatusCode, tokenOut)
	}
	pairAccess, _ := tokenOut["access_token"].(string)
	if pairAccess == "" {
		t.Fatalf("no access token from exchange: %v", tokenOut)
	}

	// The exchanged access token identifies the approving user.
	userID, err := tokens.VerifyAccess(pairAccess)
	if err != nil {
		t.Fatalf("exchanged token fails verification: %v", err)
	}
	if userID == "" {
		t.Fatal("empty subject in exchanged token")
	}

	// Code replay rejected.
	resp3, _ := postJSON(t, ts.URL+"/auth/cli/token",
		map[string]string{"code": code, "code_verifier": verifier}, nil)
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed exchange status = %d, want 401", resp3.StatusCode)
	}
}

func redirectBetween(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	rest := s[i+len(start):]
	if j := strings.Index(rest, end); j >= 0 {
		return rest[:j]
	}
	return rest
}

func TestIntegrationReplayThrottled(t *testing.T) {
	ts, _, _ := newTestServer(t)
	// Hammer wrong-password logins past the fixed window limit.
	for i := 0; i < 12; i++ {
		resp, _ := postJSON(t, ts.URL+"/v1/auth/login",
			map[string]string{"email": "throttle@example.com", "password": "nope"}, nil)
		if i >= 10 && resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("attempt %d status = %d, want 429 after limit", i, resp.StatusCode)
		}
	}
}
