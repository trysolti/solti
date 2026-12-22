//go:build integration

// Cron agent session API integration tests (§9.3): CRUD + validation,
// manual trigger + concurrency policy, runs, transcript 302, the
// webhook secret lifecycle, and the §9.1 tunnel dispatch lookup
// (HMAC auth, idempotency) + prompt strip in the §7.2 bundle.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/internal/cronsched"
	"github.com/solti-oss/solti/internal/provider/s3compat"
	"github.com/solti-oss/solti/internal/vmtoken"
)

// cronFixture bundles the shared test server + scope ids.
type cronFixture struct {
	ts        *httptest.Server
	pool      *pgxpool.Pool
	access    string
	orgID     string
	projectID string
}

func newCronFixture(t *testing.T, opts ...Option) *cronFixture {
	t.Helper()
	defaults := []Option{WithSealer(mustSealer(t)), WithSigningSecret([]byte("0123456789abcdef0123456789abcdef"))}
	ts, _, pool := newTestServerWithOpts(t, nil, nil, append(defaults, opts...)...)
	orgID, projectID := orgProjectIDs(t, pool)
	_, login := postJSON(t, ts.URL+"/v1/auth/login",
		map[string]string{"email": "admin@example.com", "password": "login-test-password"}, nil)
	access, _ := login["access_token"].(string)
	if access == "" {
		t.Fatal("fixture login failed")
	}
	return &cronFixture{ts: ts, pool: pool, access: access, orgID: orgID, projectID: projectID}
}

func (f *cronFixture) url(suffix string) string {
	return fmt.Sprintf("%s/v1/orgs/%s/projects/%s/cron-agent-sessions%s",
		f.ts.URL, f.orgID, f.projectID, suffix)
}

func (f *cronFixture) auth() map[string]string {
	return map[string]string{"Authorization": "Bearer " + f.access}
}

// getList fetches a JSON array endpoint (sendJSON tolerates but drops
// non-object bodies).
func (f *cronFixture) getList(t *testing.T, url string) (*http.Response, []any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+f.access)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var out []any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

// provisionCronSession simulates the scheduler claim for a spawned cron
// session (provisioning state + vm record), like provisionFixture in
// the vm tests.
func (f *cronFixture) provisionCronSession(t *testing.T, sessionID string) string {
	t.Helper()
	store := vmtoken.NewStore(vmtoken.NewPGBackend(f.pool))
	tok, err := store.Mint(context.Background(), sessionID, vmtoken.DefaultTTL)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	vmJSON := `{"provider":"gcp","provider_id":"vm-cron-1","zone":"us-central1-a","region":"us-central1"}`
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE agent_sessions SET state = 'provisioning', dispatched_at = now(), vm = $2 WHERE id = $1`,
		sessionID, vmJSON); err != nil {
		t.Fatalf("set vm: %v", err)
	}
	return tok
}

func TestIntegrationCronCRUDAndValidation(t *testing.T) {
	f := newCronFixture(t)

	t.Run("create returns the webhook secret exactly once", func(t *testing.T) {
		resp, out := postJSON(t, f.url(""), map[string]any{
			"name":          "nightly",
			"schedule_cron": "0 9 * * *",
			"schedule_tz":   "America/New_York",
			"template":      map[string]any{"prompt": "do the thing", "image": "agent:1", "timeout_seconds": 600},
			"webhook_url":   "https://hooks.example.test/solti",
		}, f.auth())
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d (%v)", resp.StatusCode, out)
		}
		secret, _ := out["webhook_secret"].(string)
		if len(secret) != 64 {
			t.Fatalf("webhook_secret missing/short: %q", secret)
		}
		// The stored form is sealed (not the clear value), §12.
		var stored []byte
		if err := f.pool.QueryRow(context.Background(),
			`SELECT webhook_secret FROM cron_agent_sessions WHERE id = $1`, out["id"]).Scan(&stored); err != nil {
			t.Fatalf("read secret: %v", err)
		}
		if string(stored) == secret || len(stored) == 0 {
			t.Fatalf("webhook secret not sealed at rest")
		}
		// next_run_at is aligned to 9am America/New_York (§9.2).
		var next time.Time
		if err := f.pool.QueryRow(context.Background(),
			`SELECT next_run_at AT TIME ZONE 'America/New_York' FROM cron_agent_sessions WHERE id = $1`,
			out["id"]).Scan(&next); err != nil {
			t.Fatalf("read next_run_at: %v", err)
		}
		if next.Hour() != 9 || next.Minute() != 0 {
			t.Fatalf("next_run_at not tz-aligned: %s", next)
		}
		// Subsequent reads never carry the secret.
		resp2, out2 := sendJSON(t, "GET", f.url("/"+out["id"].(string)), nil, f.auth())
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("get status = %d", resp2.StatusCode)
		}
		if _, has := out2["webhook_secret"]; has {
			t.Fatal("webhook_secret leaked on GET")
		}
	})

	t.Run("validation rejects bad schedules and policy combos", func(t *testing.T) {
		cases := []struct {
			name   string
			body   map[string]any
			status int
		}{
			{"bad cron", map[string]any{"name": "v1", "schedule_cron": "not-a-cron", "template": map[string]any{"prompt": "p"}}, 400},
			{"bad tz", map[string]any{"name": "v2", "schedule_cron": "* * * * *", "schedule_tz": "Mars/Olympus", "template": map[string]any{"prompt": "p"}}, 400},
			{"replace+ephemeral", map[string]any{"name": "v3", "schedule_cron": "* * * * *", "concurrency_policy": "replace", "workspace_mode": "ephemeral", "template": map[string]any{"prompt": "p"}}, 400},
			{"bad policy", map[string]any{"name": "v4", "schedule_cron": "* * * * *", "concurrency_policy": "sometimes", "template": map[string]any{"prompt": "p"}}, 400},
			{"low timeout", map[string]any{"name": "v5", "schedule_cron": "* * * * *", "template": map[string]any{"prompt": "p", "timeout_seconds": 30}}, 400},
			{"high timeout", map[string]any{"name": "v6", "schedule_cron": "* * * * *", "template": map[string]any{"prompt": "p", "timeout_seconds": 90000}}, 400},
			{"bad webhook url", map[string]any{"name": "v7", "schedule_cron": "* * * * *", "webhook_url": "ftp://x", "template": map[string]any{"prompt": "p"}}, 400},
			{"missing prompt", map[string]any{"name": "v8", "schedule_cron": "* * * * *", "template": map[string]any{}}, 400},
			{"missing name", map[string]any{"schedule_cron": "* * * * *", "template": map[string]any{"prompt": "p"}}, 400},
		}
		for _, tc := range cases {
			resp, out := postJSON(t, f.url(""), tc.body, f.auth())
			if resp.StatusCode != tc.status {
				t.Fatalf("%s: status = %d (%v), want %d", tc.name, resp.StatusCode, out, tc.status)
			}
		}
		// Unauthenticated create is rejected (§4/§9.3 auth surface).
		if resp, _ := postJSON(t, f.url(""), map[string]any{"name": "anon", "schedule_cron": "* * * * *", "template": map[string]any{"prompt": "p"}}, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated create = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("duplicate name conflicts", func(t *testing.T) {
		body := map[string]any{"name": "dupe", "schedule_cron": "* * * * *", "template": map[string]any{"prompt": "p"}}
		if resp, _ := postJSON(t, f.url(""), body, f.auth()); resp.StatusCode != http.StatusCreated {
			t.Fatal("first create failed")
		}
		if resp, _ := postJSON(t, f.url(""), body, f.auth()); resp.StatusCode != http.StatusConflict {
			t.Fatalf("duplicate status, want 409")
		}
	})

	t.Run("pause/resume via PATCH enabled + schedule recompute", func(t *testing.T) {
		_, out := postJSON(t, f.url(""), map[string]any{
			"name": "patchme", "schedule_cron": "0 9 * * *", "template": map[string]any{"prompt": "p"},
		}, f.auth())
		id := out["id"].(string)
		resp2, out2 := sendJSON(t, "PATCH", f.url("/"+id), map[string]any{"enabled": false}, f.auth())
		if resp2.StatusCode != http.StatusOK || out2["enabled"] != false {
			t.Fatalf("pause failed: %d %v", resp2.StatusCode, out2)
		}
		var enabled bool
		if err := f.pool.QueryRow(context.Background(),
			`SELECT enabled FROM cron_agent_sessions WHERE id = $1`, id).Scan(&enabled); err != nil {
			t.Fatalf("read enabled: %v", err)
		}
		if enabled {
			t.Fatal("definition still enabled after pause")
		}
		// Schedule change recomputes next_run_at (§9.3 validation chain).
		resp3, out3 := sendJSON(t, "PATCH", f.url("/"+id), map[string]any{
			"schedule_cron": "30 4 * * *", "schedule_tz": "UTC", "enabled": true,
		}, f.auth())
		if resp3.StatusCode != http.StatusOK {
			t.Fatalf("schedule patch failed: %d (%v)", resp3.StatusCode, out3)
		}
		var nextUTC time.Time
		if err := f.pool.QueryRow(context.Background(),
			`SELECT next_run_at AT TIME ZONE 'UTC' FROM cron_agent_sessions WHERE id = $1`, id).Scan(&nextUTC); err != nil {
			t.Fatalf("read next: %v", err)
		}
		if nextUTC.Hour() != 4 || nextUTC.Minute() != 30 {
			t.Fatalf("next_run_at not recomputed: %s", nextUTC)
		}
		// replace+ephemeral on PATCH is rejected (§9.3).
		if resp4, _ := sendJSON(t, "PATCH", f.url("/"+id), map[string]any{"concurrency_policy": "replace"}, f.auth()); resp4.StatusCode != http.StatusBadRequest {
			t.Fatalf("replace+ephemeral patch accepted: %d", resp4.StatusCode)
		}
	})

	t.Run("delete disables and cancels active runs", func(t *testing.T) {
		_, out := postJSON(t, f.url(""), map[string]any{
			"name": "deleteme", "schedule_cron": "* * * * *", "template": map[string]any{"prompt": "p"},
		}, f.auth())
		id := out["id"].(string)
		_, trig := postJSON(t, f.url("/"+id+"/trigger"), nil, f.auth())
		resp3, out3 := sendJSON(t, "DELETE", f.url("/"+id), nil, f.auth())
		if resp3.StatusCode != http.StatusOK {
			t.Fatalf("delete status = %d (%v)", resp3.StatusCode, out3)
		}
		if out3["enabled"] != false || out3["canceled_runs"].(float64) != 1 {
			t.Fatalf("delete result = %v", out3)
		}
		var sessState string
		if err := f.pool.QueryRow(context.Background(),
			`SELECT s.state FROM agent_sessions s
			 JOIN cron_agent_session_runs r ON r.agent_session_id = s.id
			 WHERE r.id = $1`, trig["run_id"]).Scan(&sessState); err != nil {
			t.Fatalf("read session: %v", err)
		}
		if sessState != "canceled" {
			t.Fatalf("active run session = %s, want canceled", sessState)
		}
	})
}

func TestIntegrationCronTriggerPolicyAndRuns(t *testing.T) {
	f := newCronFixture(t)

	mkDef := func(t *testing.T, name, policy string) string {
		t.Helper()
		// replace requires workspace_mode=persistent (§9.3).
		mode := "ephemeral"
		if policy == "replace" {
			mode = "persistent"
		}
		resp, out := postJSON(t, f.url(""), map[string]any{
			"name": name, "schedule_cron": "0 3 * * *",
			"concurrency_policy": policy, "workspace_mode": mode,
			"template": map[string]any{"prompt": "policy probe"},
		}, f.auth())
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s: %d", name, resp.StatusCode)
		}
		return out["id"].(string)
	}
	landActive := func(t *testing.T, runID string) string {
		t.Helper()
		var sessID string
		if err := f.pool.QueryRow(context.Background(),
			`SELECT agent_session_id FROM cron_agent_session_runs WHERE id = $1`, runID).Scan(&sessID); err != nil {
			t.Fatalf("run lookup: %v", err)
		}
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE agent_sessions SET state = 'running', started_at = now() WHERE id = $1`, sessID); err != nil {
			t.Fatalf("activate session: %v", err)
		}
		return sessID
	}

	t.Run("forbid conflicts while active", func(t *testing.T) {
		id := mkDef(t, "trig-forbid", "forbid")
		resp, first := postJSON(t, f.url("/"+id+"/trigger"), nil, f.auth())
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("first trigger: %d (%v)", resp.StatusCode, first)
		}
		landActive(t, first["run_id"].(string))
		if resp2, _ := postJSON(t, f.url("/"+id+"/trigger"), nil, f.auth()); resp2.StatusCode != http.StatusConflict {
			t.Fatalf("forbid trigger = %d, want 409", resp2.StatusCode)
		}
		// Runs list shows the manual run with live session state.
		resp3, list := f.getList(t, f.url("/"+id+"/runs"))
		if resp3.StatusCode != http.StatusOK {
			t.Fatalf("runs list: %d", resp3.StatusCode)
		}
		if len(list) != 1 {
			t.Fatalf("runs = %d, want 1", len(list))
		}
		run0 := list[0].(map[string]any)
		if run0["trigger"] != "manual" || run0["agent_session_state"] != "running" {
			t.Fatalf("run shape = %v", run0)
		}
		// Single-run GET.
		resp4, one := sendJSON(t, "GET", f.url("/"+id+"/runs/"+first["run_id"].(string)), nil, f.auth())
		if resp4.StatusCode != http.StatusOK || one["id"] != first["run_id"] {
			t.Fatalf("run get = %d %v", resp4.StatusCode, one)
		}
	})

	t.Run("replace cancels the active run and spawns a fresh one", func(t *testing.T) {
		id := mkDef(t, "trig-replace", "replace")
		_, first := postJSON(t, f.url("/"+id+"/trigger"), nil, f.auth())
		oldSess := landActive(t, first["run_id"].(string))
		resp, second := postJSON(t, f.url("/"+id+"/trigger"), nil, f.auth())
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("replace trigger = %d", resp.StatusCode)
		}
		var oldState string
		if err := f.pool.QueryRow(context.Background(),
			`SELECT state FROM agent_sessions WHERE id = $1`, oldSess).Scan(&oldState); err != nil {
			t.Fatalf("old read: %v", err)
		}
		if oldState != "canceled" {
			t.Fatalf("replaced session = %s, want canceled", oldState)
		}
		if second["agent_session_id"] == oldSess {
			t.Fatal("replace did not spawn a fresh session")
		}
		// The spawned session template carries the §9.1 cron linkage.
		var template json.RawMessage
		if err := f.pool.QueryRow(context.Background(),
			`SELECT template FROM agent_sessions WHERE id = $1`, second["agent_session_id"]).Scan(&template); err != nil {
			t.Fatalf("template read: %v", err)
		}
		refs, ok := cronsched.ParseCronRefs(template)
		if !ok || refs.SessionID != id {
			t.Fatalf("spawned template linkage = %+v ok=%v", refs, ok)
		}
	})
}

func TestIntegrationCronTranscript302(t *testing.T) {
	endpoint := os.Getenv("SOLTI_TEST_STORE_ENDPOINT")
	if endpoint == "" {
		t.Skip("SOLTI_TEST_STORE_ENDPOINT not set (run via tools/run-integration.sh)")
	}
	store, err := s3compat.New(s3compat.Config{
		Endpoint: endpoint, Bucket: "solti-cron-transcript-test",
		Prefix: "solti-workspaces", AccessKey: "solti-store-admin", SecretKey: "solti-store-secret",
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatalf("s3compat: %v", err)
	}
	f := newCronFixture(t, WithStorage(store))

	resp, def := postJSON(t, f.url(""), map[string]any{
		"name": "transcript", "schedule_cron": "0 3 * * *",
		"template": map[string]any{"prompt": "write the transcript"},
	}, f.auth())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d (%v)", resp.StatusCode, def)
	}
	_, trig := postJSON(t, f.url("/"+def["id"].(string)+"/trigger"), nil, f.auth())
	runID := trig["run_id"].(string)

	// The §9.1 transcript path: {workspace}/cron-runs/{runId}/chat.jsonl.
	loc, err := store.EnsureWorkspace(context.Background(), f.projectID)
	if err != nil {
		t.Fatalf("ensure workspace: %v", err)
	}
	key := loc.Prefix + "/" + cronsched.CronTranscriptKey(runID)
	putURL, err := store.PresignPut(context.Background(), loc, key, 600)
	if err != nil {
		t.Fatalf("presign put: %v", err)
	}
	body := []byte(`{"role":"user","content":"cron transcript round-trip"}`)
	putReq, _ := http.NewRequest(http.MethodPut, putURL, bytes.NewReader(body))
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("chat.jsonl PUT: %v", err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != 200 {
		t.Fatalf("chat.jsonl PUT status = %d", putResp.StatusCode)
	}

	// 302 → presigned GET → content round-trip.
	trURL := f.url("/" + def["id"].(string) + "/runs/" + runID + "/transcript")
	req, _ := http.NewRequest(http.MethodGet, trURL, nil)
	req.Header.Set("Authorization", "Bearer "+f.access)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	trResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("transcript GET: %v", err)
	}
	defer trResp.Body.Close()
	if trResp.StatusCode != http.StatusFound {
		raw, _ := io.ReadAll(trResp.Body)
		t.Fatalf("transcript status = %d, want 302 (%s)", trResp.StatusCode, raw)
	}
	locURL := trResp.Header.Get("Location")
	if !strings.Contains(locURL, cronsched.CronTranscriptKey(runID)) {
		t.Fatalf("302 Location missing the transcript key: %s", locURL)
	}
	got, err := http.Get(locURL)
	if err != nil {
		t.Fatalf("presigned fetch: %v", err)
	}
	defer got.Body.Close()
	gotBody, _ := io.ReadAll(got.Body)
	if got.StatusCode != 200 || !bytes.Equal(gotBody, body) {
		t.Fatalf("transcript round-trip = %d %q", got.StatusCode, gotBody)
	}
}

func TestIntegrationCronTunnelDispatch(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	f := newCronFixture(t)

	resp, def := postJSON(t, f.url(""), map[string]any{
		"name": "dispatch", "schedule_cron": "0 3 * * *",
		"template": map[string]any{"prompt": "auto-dispatch me", "env": map[string]string{"K": "v"}},
	}, f.auth())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d", resp.StatusCode)
	}
	_, trig := postJSON(t, f.url("/"+def["id"].(string)+"/trigger"), nil, f.auth())
	cronSess := trig["agent_session_id"].(string)

	plainResp, plainSess := postJSON(t,
		fmt.Sprintf("%s/v1/orgs/%s/projects/%s/agent-sessions", f.ts.URL, f.orgID, f.projectID),
		map[string]any{"prompt": "plain prompt"}, f.auth())
	if plainResp.StatusCode != http.StatusCreated {
		t.Fatalf("plain create: %d", plainResp.StatusCode)
	}

	call := func(t *testing.T, sessionID string, sign bool) (*http.Response, map[string]any) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"session_id": sessionID})
		req, _ := http.NewRequest(http.MethodPost, f.ts.URL+"/internal/tunnel/dispatch", bytes.NewReader(body))
		if sign {
			req.Header.Set("X-Solti-Gateway-Signature", auth.SignPayload(secret, body))
		}
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("dispatch call: %v", err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r, out
	}

	t.Run("signature required", func(t *testing.T) {
		r, _ := call(t, cronSess, false)
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unsigned dispatch = %d, want 401", r.StatusCode)
		}
	})

	t.Run("cron session dispatches once", func(t *testing.T) {
		// The dispatcher requires a live session (§9.1: the gateway calls
		// on tunnel connect; booting/running/turn_running dispatch).
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE agent_sessions SET state = 'booting' WHERE id = $1`, cronSess); err != nil {
			t.Fatalf("boot: %v", err)
		}
		r1, out1 := call(t, cronSess, true)
		if r1.StatusCode != http.StatusOK || out1["dispatched"] != true || out1["prompt"] != "auto-dispatch me" {
			t.Fatalf("dispatch = %d %v", r1.StatusCode, out1)
		}
		if out1["run_id"] != trig["run_id"] || out1["cron_session_id"] != def["id"] {
			t.Fatalf("dispatch ids = %v", out1)
		}
		// Idempotent: a reconnect never double-dispatches.
		if r2, out2 := call(t, cronSess, true); r2.StatusCode != http.StatusOK || out2["dispatched"] != false {
			t.Fatalf("second dispatch = %d %v", r2.StatusCode, out2)
		}
		// Exactly one marker in the transcript index (§6.2).
		var n int
		if err := f.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM session_events WHERE session_id = $1 AND kind = 'cron_dispatch'`, cronSess).Scan(&n); err != nil {
			t.Fatalf("events: %v", err)
		}
		if n != 1 {
			t.Fatalf("cron_dispatch events = %d, want 1", n)
		}
	})

	t.Run("plain sessions and non-live states do not dispatch", func(t *testing.T) {
		_, out := call(t, plainSess["id"].(string), true)
		if out["dispatched"] != false {
			t.Fatalf("plain session dispatched: %v", out)
		}
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE agent_sessions SET state = 'completed' WHERE id = $1`, cronSess); err != nil {
			t.Fatalf("terminal: %v", err)
		}
		_, out2 := call(t, cronSess, true)
		if out2["dispatched"] != false {
			t.Fatalf("terminal session dispatched: %v", out2)
		}
	})
}

func TestIntegrationCronBundleStripsPrompt(t *testing.T) {
	f := newCronFixture(t)

	resp, def := postJSON(t, f.url(""), map[string]any{
		"name": "bundle", "schedule_cron": "0 3 * * *",
		"template": map[string]any{"prompt": "via-dispatch-only", "image": "agent:1", "env": map[string]string{"K": "v"}},
	}, f.auth())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d", resp.StatusCode)
	}
	_, trig := postJSON(t, f.url("/"+def["id"].(string)+"/trigger"), nil, f.auth())
	sessID := trig["agent_session_id"].(string)
	clearToken := f.provisionCronSession(t, sessID)

	// §7.2 bootstrap pull — the bundle must NOT carry the prompt for
	// cron sessions (§9.1: dispatch on tunnel connect, not at spawn).
	bundleResp, bundle := postJSON(t, f.ts.URL+"/internal/vm/bootstrap",
		map[string]any{"provider_vm_id": "vm-cron-1", "region": "us-central1"},
		map[string]string{"Authorization": "Bearer " + clearToken})
	if bundleResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d (%v)", bundleResp.StatusCode, bundle)
	}
	sessionPayload, _ := bundle["session"].(map[string]any)
	if sessionPayload == nil {
		t.Fatal("bundle missing session payload")
	}
	if p, has := sessionPayload["prompt"]; has && p != "" {
		t.Fatalf("cron bundle leaked the prompt: %v", p)
	}
	// Sealed env still travels (the runtime needs it).
	env, _ := sessionPayload["env"].(map[string]any)
	if env == nil || env["sealed"] != true {
		t.Fatalf("cron bundle lost the sealed env: %v", sessionPayload["env"])
	}
}
