//go:build integration

// W3 integration tests against the disposable Postgres (make
// test-integration): §4 sk_ middleware on /v1/*, §7.1 agent-session
// endpoints, and the §7.2/§7.3 VM token bootstrap + outbound callback
// flow end-to-end.
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/internal/secretsbox"
	"github.com/solti-oss/solti/internal/vmtoken"
)

// mustSealer builds the test sealer (§12).
func mustSealer(t *testing.T) *secretsbox.Sealer {
	t.Helper()
	s, err := secretsbox.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	return s
}

// orgProjectIDs returns the fixture org/project ids.
func orgProjectIDs(t *testing.T, pool *pgxpool.Pool) (string, string) {
	t.Helper()
	var orgID, projectID string
	if err := pool.QueryRow(context.Background(),
		`SELECT o.id, p.id FROM orgs o JOIN projects p ON p.org_id = o.id LIMIT 1`).Scan(&orgID, &projectID); err != nil {
		t.Fatalf("fixture org/project: %v", err)
	}
	return orgID, projectID
}

// mintAPIKeyRow mints an sk_ key and inserts it for the fixture org.
func mintAPIKeyRow(t *testing.T, pool *pgxpool.Pool, orgID string, revoke bool) string {
	t.Helper()
	token, hash, err := auth.MintAPIKey()
	if err != nil {
		t.Fatalf("MintAPIKey: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO api_keys (org_id, user_id, name, prefix, key_hash, revoked_at)
		 SELECT $1, (SELECT id FROM users LIMIT 1), 'test-key', $2, $3,
		        CASE WHEN $4 THEN now() ELSE NULL END`,
		orgID, auth.APIKeyPrefix(token), hash, revoke); err != nil {
		t.Fatalf("insert api key: %v", err)
	}
	return token
}

func doJSON(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	return sendJSON(t, method, url, body, headers)
}

func TestIntegrationSkKeyAuthOnV1(t *testing.T) {
	ts, _, pool := newTestServerWithOpts(t, nil, nil, WithSealer(mustSealer(t)))
	orgID, projectID := orgProjectIDs(t, pool)

	validKey := mintAPIKeyRow(t, pool, orgID, false)
	revokedKey := mintAPIKeyRow(t, pool, orgID, true)

	t.Run("sk_ key creates an agent session", func(t *testing.T) {
		resp, out := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
			map[string]any{"prompt": "hello", "image": "agent:1", "env": map[string]string{"K": "v"}},
			map[string]string{"Authorization": "Bearer " + validKey})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d (%v)", resp.StatusCode, out)
		}
		if out["state"] != "scheduled" {
			t.Fatalf("state = %v", out["state"])
		}
	})

	t.Run("revoked key is rejected", func(t *testing.T) {
		resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
			map[string]any{"prompt": "x"},
			map[string]string{"Authorization": "Bearer " + revokedKey})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("revoked key status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("wrong key is rejected", func(t *testing.T) {
		resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
			map[string]any{"prompt": "x"},
			map[string]string{"Authorization": "Bearer sk_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong key status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("last_used_at is touched (§4)", func(t *testing.T) {
		var used *time.Time
		if err := pool.QueryRow(context.Background(),
			`SELECT last_used_at FROM api_keys WHERE prefix = $1`,
			auth.APIKeyPrefix(validKey)).Scan(&used); err != nil {
			t.Fatalf("query last_used_at: %v", err)
		}
		if used == nil {
			t.Fatal("last_used_at not touched on successful sk_ auth")
		}
	})

	t.Run("no auth is rejected", func(t *testing.T) {
		resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
			map[string]any{"prompt": "x"}, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("no-auth status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("project-scoped key cannot touch another project", func(t *testing.T) {
		// Create a second project in the same org and scope a key to the
		// first project only.
		var otherProject string
		if err := pool.QueryRow(context.Background(),
			`INSERT INTO projects (org_id, slug, name) VALUES ($1, 'other', 'Other') RETURNING id`,
			orgID).Scan(&otherProject); err != nil {
			t.Fatalf("insert other project: %v", err)
		}
		scopedKey := mintAPIKeyRow(t, pool, orgID, false)
		var projectScope string
		if err := pool.QueryRow(context.Background(), `SELECT id FROM projects WHERE slug = 'default' LIMIT 1`).Scan(&projectScope); err != nil {
			t.Fatalf("default project: %v", err)
		}
		if _, err := pool.Exec(context.Background(),
			`UPDATE api_keys SET project_id = $2 WHERE prefix = $1`,
			auth.APIKeyPrefix(scopedKey), projectScope); err != nil {
			t.Fatalf("scope key: %v", err)
		}
		resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+otherProject+"/agent-sessions",
			map[string]any{"prompt": "x"},
			map[string]string{"Authorization": "Bearer " + scopedKey})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-project key status = %d, want 403", resp.StatusCode)
		}
	})
}

func TestIntegrationAgentSessionLifecycleViaAPI(t *testing.T) {
	ts, _, pool := newTestServerWithOpts(t, nil, nil, WithSealer(mustSealer(t)))
	orgID, projectID := orgProjectIDs(t, pool)

	// JWT path: login → create session.
	_, login := postJSON(t, ts.URL+"/v1/auth/login",
		map[string]string{"email": "admin@example.com", "password": "login-test-password"}, nil)
	access, _ := login["access_token"].(string)
	if access == "" {
		t.Fatalf("login failed: %v", login)
	}
	headers := map[string]string{"Authorization": "Bearer " + access}

	_, created := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
		map[string]any{
			"prompt":          "run diagnostics",
			"image":           "agent:2",
			"env":             map[string]string{"API_KEY_ENV": "secret-value"},
			"timeout_seconds": 7200,
		}, headers)
	if created["state"] != "scheduled" {
		t.Fatalf("create = %v", created)
	}
	sessionID, _ := created["id"].(string)

	// Env is SEALED at rest (§12): the plaintext must never be stored.
	var tmplRaw []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT template FROM agent_sessions WHERE id = $1`, sessionID).Scan(&tmplRaw); err != nil {
		t.Fatalf("load template: %v", err)
	}
	if strings.Contains(string(tmplRaw), "secret-value") {
		t.Fatal("session env stored unsealed (§12 violation)")
	}
	var tmpl struct {
		Env struct {
			Sealed bool `json:"sealed"`
		} `json:"env"`
	}
	_ = json.Unmarshal(tmplRaw, &tmpl)
	if !tmpl.Env.Sealed {
		t.Fatalf("env not marked sealed: %s", tmplRaw)
	}

	// List + get + events.
	if resp, _ := doJSON(t, http.MethodGet, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions", nil, headers); resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions/"+sessionID, nil, headers); resp.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions/"+sessionID+"/events", nil, headers); resp.StatusCode != http.StatusOK {
		t.Fatalf("events status = %d", resp.StatusCode)
	}

	// Validation: timeout bounds.
	if resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
		map[string]any{"prompt": "x", "timeout_seconds": 10}, headers); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("timeout<60 accepted: %d", resp.StatusCode)
	}
}

func TestIntegrationVMBootstrapAndCallbacks(t *testing.T) {
	ts, _, pool := newTestServerWithOpts(t, nil, nil, WithSealer(mustSealer(t)))
	ctx := context.Background()
	orgID, projectID := orgProjectIDs(t, pool)

	_, login := postJSON(t, ts.URL+"/v1/auth/login",
		map[string]string{"email": "admin@example.com", "password": "login-test-password"}, nil)
	access, _ := login["access_token"].(string)
	headers := map[string]string{"Authorization": "Bearer " + access}

	// provisionSessionFixture simulates the scheduler for a fresh
	// session: provisioning state + vm record + minted single-use token.
	provisionFixture := func(vmID string) (sessionID, clearToken string) {
		t.Helper()
		_, created := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
			map[string]any{"prompt": "bootstrap me"}, headers)
		sess, _ := created["id"].(string)
		store := vmtoken.NewStore(vmtoken.NewPGBackend(pool))
		tok, err := store.Mint(ctx, sess, vmtoken.DefaultTTL)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		vmJSON := `{"provider":"gcp","provider_id":"` + vmID + `","zone":"us-central1-a","region":"us-central1"}`
		if _, err := pool.Exec(ctx,
			`UPDATE agent_sessions SET state = 'provisioning', vm = $2 WHERE id = $1`, sess, vmJSON); err != nil {
			t.Fatalf("set vm: %v", err)
		}
		return sess, tok
	}

	t.Run("bootstrap returns the bundle (§7.2)", func(t *testing.T) {
		sess, clearToken := provisionFixture("vm-observed-1")
		resp, bundle := postJSON(t, ts.URL+"/internal/vm/bootstrap",
			map[string]any{"provider_vm_id": "vm-observed-1", "region": "us-central1"},
			map[string]string{"Authorization": "Bearer " + clearToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("bootstrap status = %d (%v)", resp.StatusCode, bundle)
		}
		if bundle["callback_token"] == "" {
			t.Fatal("bundle missing callback_token")
		}
		if bundle["tunnel"] == nil {
			t.Fatal("bundle missing tunnel join token")
		}
		if bundle["session"] == nil {
			t.Fatal("bundle missing session payload")
		}
		// Session advanced provisioning → booting.
		var state string
		if err := pool.QueryRow(ctx, `SELECT state FROM agent_sessions WHERE id = $1`, sess).Scan(&state); err != nil {
			t.Fatalf("state: %v", err)
		}
		if state != "booting" {
			t.Fatalf("state = %q, want booting", state)
		}
		// Token burned + bound to the OBSERVED id.
		var bound []byte
		if err := pool.QueryRow(ctx, `SELECT bound_vm FROM vm_tokens WHERE session_id = $1`, sess).Scan(&bound); err != nil {
			t.Fatalf("bound_vm: %v", err)
		}
		if !strings.Contains(string(bound), "vm-observed-1") {
			t.Fatalf("bound_vm = %s", bound)
		}
		// Token replay is rejected (single-use, §7.2).
		if resp, _ := postJSON(t, ts.URL+"/internal/vm/bootstrap",
			map[string]any{"provider_vm_id": "vm-observed-1"},
			map[string]string{"Authorization": "Bearer " + clearToken}); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("replay status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("identity mismatch fails the session (§7.2)", func(t *testing.T) {
		sess, clearToken := provisionFixture("vm-real-7")
		resp, _ := postJSON(t, ts.URL+"/internal/vm/bootstrap",
			map[string]any{"provider_vm_id": "vm-attacker-9"},
			map[string]string{"Authorization": "Bearer " + clearToken})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("mismatch status = %d, want 403", resp.StatusCode)
		}
		var state, sessErr string
		if err := pool.QueryRow(ctx, `SELECT state, error FROM agent_sessions WHERE id = $1`, sess).Scan(&state, &sessErr); err != nil {
			t.Fatalf("state: %v", err)
		}
		if state != "failed" || sessErr != "vm_identity_mismatch" {
			t.Fatalf("session = %s/%s, want failed/vm_identity_mismatch", state, sessErr)
		}
	})

	t.Run("expired token is rejected", func(t *testing.T) {
		_, created := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
			map[string]any{"prompt": "late"}, headers)
		sess, _ := created["id"].(string)
		store := vmtoken.NewStore(vmtoken.NewPGBackend(pool))
		tok, _ := store.Mint(ctx, sess, -time.Second)
		if _, err := pool.Exec(ctx, `UPDATE agent_sessions SET state = 'provisioning',
			vm = '{"provider":"gcp","provider_id":"vm-late","zone":"z","region":"r"}' WHERE id = $1`, sess); err != nil {
			t.Fatalf("set vm: %v", err)
		}
		resp, _ := postJSON(t, ts.URL+"/internal/vm/bootstrap",
			map[string]any{"provider_vm_id": "vm-late"},
			map[string]string{"Authorization": "Bearer " + tok})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expired status = %d, want 401", resp.StatusCode)
		}
	})

	// §7.3 outbound callbacks with the bundle's callback token.
	sess, clearToken := provisionFixture("vm-callbacks-1")
	_, bundle := postJSON(t, ts.URL+"/internal/vm/bootstrap",
		map[string]any{"provider_vm_id": "vm-callbacks-1"},
		map[string]string{"Authorization": "Bearer " + clearToken})
	callbackToken, _ := bundle["callback_token"].(string)
	cbHeaders := map[string]string{"Authorization": "Bearer " + callbackToken}

	t.Run("start + heartbeat + logs + metrics + finish (§7.3)", func(t *testing.T) {
		resp, out := postJSON(t, ts.URL+"/internal/vm/start", map[string]int{"viewers": 0}, cbHeaders)
		if resp.StatusCode != http.StatusOK || out["state"] != "running" {
			t.Fatalf("start = %d %v", resp.StatusCode, out)
		}
		var state string
		var idle *time.Time
		if err := pool.QueryRow(ctx, `SELECT state, idle_since FROM agent_sessions WHERE id = $1`, sess).Scan(&state, &idle); err != nil {
			t.Fatalf("state: %v", err)
		}
		if state != "running" || idle == nil {
			t.Fatalf("after start: state=%s idle=%v, want running + idle set (viewers=0)", state, idle)
		}

		// Heartbeat with viewers: idle_since cleared, turn_running set.
		resp, out = postJSON(t, ts.URL+"/internal/vm/heartbeat",
			map[string]any{"viewers": 2, "turn_running": true}, cbHeaders)
		if resp.StatusCode != http.StatusOK || out["state"] != "turn_running" {
			t.Fatalf("heartbeat = %d %v", resp.StatusCode, out)
		}
		if err := pool.QueryRow(ctx, `SELECT state, idle_since FROM agent_sessions WHERE id = $1`, sess).Scan(&state, &idle); err != nil {
			t.Fatalf("state: %v", err)
		}
		if state != "turn_running" || idle != nil {
			t.Fatalf("after viewer heartbeat: state=%s idle=%v", state, idle)
		}

		// Viewer leaves → idle_since set again.
		resp, _ = postJSON(t, ts.URL+"/internal/vm/heartbeat", map[string]int{"viewers": 0}, cbHeaders)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("heartbeat(viewers=0) = %d", resp.StatusCode)
		}
		if err := pool.QueryRow(ctx, `SELECT idle_since FROM agent_sessions WHERE id = $1`, sess).Scan(&idle); err != nil {
			t.Fatalf("idle: %v", err)
		}
		if idle == nil {
			t.Fatal("idle_since not set after viewers=0 heartbeat")
		}

		// Logs + metrics append to the transcript.
		if resp, _ := postJSON(t, ts.URL+"/internal/vm/logs",
			map[string][]string{"lines": {"boot ok", "agent up"}}, cbHeaders); resp.StatusCode != http.StatusOK {
			t.Fatalf("logs status = %d", resp.StatusCode)
		}
		if resp, _ := postJSON(t, ts.URL+"/internal/vm/metrics",
			map[string]any{"payload": map[string]any{"cpu": 0.4}}, cbHeaders); resp.StatusCode != http.StatusOK {
			t.Fatalf("metrics status = %d", resp.StatusCode)
		}
		// W12 (§7.5/§9.4): a usage-kind metrics payload persists onto
		// agent_sessions.usage for the scheduler's budget enforcement.
		usage := map[string]any{"kind": "usage", "input": 10, "output": 20, "cache_read": 0, "cache_write": 0,
			"total_tokens": 30, "provenance": "measured", "turns_completed": 1}
		if resp, _ := postJSON(t, ts.URL+"/internal/vm/metrics", map[string]any{"payload": usage}, cbHeaders); resp.StatusCode != http.StatusOK {
			t.Fatalf("usage metrics status = %d", resp.StatusCode)
		}
		var usageRaw []byte
		if err := pool.QueryRow(ctx, `SELECT usage FROM agent_sessions WHERE id = $1`, sess).Scan(&usageRaw); err != nil {
			t.Fatalf("usage read: %v", err)
		}
		var persisted map[string]any
		if err := json.Unmarshal(usageRaw, &persisted); err != nil || persisted["kind"] != "usage" || persisted["total_tokens"] != float64(30) {
			t.Fatalf("usage persisted = %s (%v)", string(usageRaw), err)
		}

		// Finish → tearing_down (scheduler completes teardown, §8).
		resp, out = postJSON(t, ts.URL+"/internal/vm/finish", map[string]any{"exit_state": "completed"}, cbHeaders)
		if resp.StatusCode != http.StatusOK || out["state"] != "tearing_down" {
			t.Fatalf("finish = %d %v", resp.StatusCode, out)
		}

		// Transcript contains the audit trail.
		var kinds []string
		rows, err := pool.Query(ctx, `SELECT kind FROM session_events WHERE session_id = $1 ORDER BY id`, sess)
		if err != nil {
			t.Fatalf("events query: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			_ = rows.Scan(&k)
			kinds = append(kinds, k)
		}
		for _, want := range []string{"vm_bootstrap", "start", "heartbeat", "log", "vm_metrics", "finish"} {
			if !containsKind(kinds, want) {
				t.Fatalf("transcript missing %q; kinds = %v", want, kinds)
			}
		}
	})

	t.Run("callbacks require the session token", func(t *testing.T) {
		if resp, _ := postJSON(t, ts.URL+"/internal/vm/heartbeat", map[string]int{"viewers": 0}, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth heartbeat = %d, want 401", resp.StatusCode)
		}
		// An access JWT is not a callback token (typ separation).
		if resp, _ := postJSON(t, ts.URL+"/internal/vm/heartbeat", map[string]int{"viewers": 0},
			map[string]string{"Authorization": "Bearer " + access}); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("jwt-as-callback = %d, want 401", resp.StatusCode)
		}
	})
}

func containsKind(list []string, want string) bool {
	for _, k := range list {
		if k == want {
			return true
		}
	}
	return false
}
