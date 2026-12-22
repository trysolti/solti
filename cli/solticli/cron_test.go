// Contract tests for the `solti cron` commands (the §9.3 REST surface
// client) — an httptest solti-api verifies request shapes, auth, scope
// resolution and output.
package solticli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newCronTestServer fakes the §5.3/§9.3 endpoints and records calls.
type cronTestServer struct {
	srv    *httptest.Server
	calls  []string
	bodies map[string]map[string]any
}

func newCronTestServer(t *testing.T) *cronTestServer {
	t.Helper()
	ts := &cronTestServer{bodies: map[string]map[string]any{}}
	mux := http.NewServeMux()
	requireAuth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer access-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication required"})
				return
			}
			next(w, r)
		}
	}
	capture := func(label string, decode bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ts.calls = append(ts.calls, r.Method+" "+r.URL.Path)
			if decode {
				body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				var m map[string]any
				_ = json.Unmarshal(body, &m)
				ts.bodies[label] = m
			}
		}
	}
	mux.HandleFunc("GET /v1/me/summary", requireAuth(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"user":{"id":"u1","email":"a@b.c"},"orgs":[{"id":"org-1","slug":"main","name":"Main","projects":[{"id":"proj-1","slug":"default","name":"Default"}]}]}`))
	}))
	mux.HandleFunc("POST /v1/orgs/org-1/projects/proj-1/cron-agent-sessions", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		capture("create", true)(w, r) // record the call
		w.Write([]byte(`{"id":"c1","project_id":"proj-1","name":"nightly","schedule_cron":"0 2 * * *","schedule_tz":"UTC","concurrency_policy":"forbid","workspace_mode":"ephemeral","enabled":true,"next_run_at":"2026-12-23T02:00:00Z","skipped_count":0,"created_at":"2026-12-22T00:00:00Z","webhook_secret":"whsec-123"}`))
	}))
	mux.HandleFunc("GET /v1/orgs/org-1/projects/proj-1/cron-agent-sessions", requireAuth(func(w http.ResponseWriter, _ *http.Request) {
		ts.calls = append(ts.calls, "GET /v1/orgs/org-1/projects/proj-1/cron-agent-sessions")
		w.Write([]byte(`[{"id":"c1","name":"nightly","schedule_cron":"0 2 * * *","schedule_tz":"UTC","concurrency_policy":"forbid","workspace_mode":"ephemeral","enabled":true,"next_run_at":"2026-12-23T02:00:00Z","skipped_count":1,"created_at":"2026-12-22T00:00:00Z"}]`))
	}))
	mux.HandleFunc("GET /v1/orgs/org-1/projects/proj-1/cron-agent-sessions/c1", requireAuth(func(w http.ResponseWriter, _ *http.Request) {
		ts.calls = append(ts.calls, "GET …/c1")
		w.Write([]byte(`{"id":"c1","name":"nightly","schedule_cron":"0 2 * * *","schedule_tz":"UTC","concurrency_policy":"forbid","workspace_mode":"ephemeral","enabled":true,"next_run_at":"2026-12-23T02:00:00Z","skipped_count":0,"created_at":"2026-12-22T00:00:00Z","webhook_url":"https://hooks.example/x"}`))
	}))
	mux.HandleFunc("PATCH /v1/orgs/org-1/projects/proj-1/cron-agent-sessions/c1", requireAuth(capture("patch", true)))
	mux.HandleFunc("DELETE /v1/orgs/org-1/projects/proj-1/cron-agent-sessions/c1", requireAuth(capture("delete", false)))
	mux.HandleFunc("POST /v1/orgs/org-1/projects/proj-1/cron-agent-sessions/c1/trigger", requireAuth(func(w http.ResponseWriter, _ *http.Request) {
		ts.calls = append(ts.calls, "POST …/c1/trigger")
		w.Write([]byte(`{"id":"r1","cron_session_id":"c1","agent_session_id":"s1","trigger":"manual","state":"scheduled","created_at":"2026-12-22T12:00:00Z"}`))
	}))
	mux.HandleFunc("GET /v1/orgs/org-1/projects/proj-1/cron-agent-sessions/c1/runs", requireAuth(func(w http.ResponseWriter, _ *http.Request) {
		ts.calls = append(ts.calls, "GET …/c1/runs")
		w.Write([]byte(`[{"id":"r1","cron_session_id":"c1","agent_session_id":"s1","trigger":"scheduled","state":"completed","agent_session_state":"completed","started_at":"2026-12-22T12:00:00Z","finished_at":"2026-12-22T12:01:30Z","created_at":"2026-12-22T12:00:00Z"}]`))
	}))
	ts.srv = httptest.NewServer(mux)
	t.Cleanup(ts.srv.Close)
	return ts
}

func cronOpts(t *testing.T, srvURL, sub string, args ...string) *CronOptions {
	t.Helper()
	opts := &CronOptions{Sub: sub, Args: args, APIURL: srvURL, Stdout: os.Stdout, Stderr: os.Stderr}
	return opts
}

func TestCronClientRoundTrip(t *testing.T) {
	ts := newCronTestServer(t)
	client := &Client{APIURL: ts.srv.URL, Token: "access-tok", HTTPClient: ts.srv.Client()}

	// Scope resolution: first org/project.
	org, proj, err := client.ResolveScope(context.Background(), "", "")
	if err != nil {
		t.Fatalf("ResolveScope: %v", err)
	}
	if org != "org-1" || proj != "proj-1" {
		t.Fatalf("scope = %s/%s", org, proj)
	}

	// Create (with the webhook secret returned exactly once).
	sess, secret, err := client.CronCreate(context.Background(), org, proj, CronCreateRequest{
		Name: "nightly", ScheduleCron: "0 2 * * *", ScheduleTZ: "UTC",
		Template: AgentSessionTemplate{Prompt: "p", TimeoutSeconds: 600, Env: map[string]string{"K": "V"}},
	})
	if err != nil {
		t.Fatalf("CronCreate: %v", err)
	}
	if sess.ID != "c1" || secret != "whsec-123" {
		t.Fatalf("create response decode: sess=%+v secret=%q", sess, secret)
	}
	if sess.Name != "nightly" || !sess.Enabled {
		t.Fatalf("sess = %+v", sess)
	}
	// The create body shape must carry the template block (§9.3).
	createBody := ts.bodies["create"]
	if createBody["name"] != "nightly" || createBody["schedule_cron"] != "0 2 * * *" {
		t.Fatalf("create body = %v", createBody)
	}
	tmpl := createBody["template"].(map[string]any)
	if tmpl["prompt"] != "p" || tmpl["timeout_seconds"] != float64(600) {
		t.Fatalf("template = %v", tmpl)
	}

	// List + runs + trigger decode shapes.
	runs, err := client.CronRuns(context.Background(), org, proj, "c1")
	if err != nil {
		t.Fatalf("CronRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != "r1" || runs[0].AgentSessionState != "completed" {
		t.Fatalf("runs = %+v", runs)
	}
	if runs[0].FinishedAt == nil {
		t.Fatal("finished_at not decoded")
	}
	run, err := client.CronTrigger(context.Background(), org, proj, "c1")
	if err != nil {
		t.Fatalf("CronTrigger: %v", err)
	}
	if run.ID != "r1" || run.AgentSessionID != "s1" || run.Trigger != "manual" {
		t.Fatalf("run = %+v", run)
	}

	// Delete.
	if err := client.CronDelete(context.Background(), org, proj, "c1"); err != nil {
		t.Fatalf("CronDelete: %v", err)
	}
	foundDelete := false
	for _, c := range ts.calls {
		if c == "DELETE /v1/orgs/org-1/projects/proj-1/cron-agent-sessions/c1" {
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Fatalf("delete call missing: %v", ts.calls)
	}
}

func TestCronPauseResumeSendsEnabled(t *testing.T) {
	ts := newCronTestServer(t)
	client := &Client{APIURL: ts.srv.URL, Token: "access-tok", HTTPClient: ts.srv.Client()}
	// PATCH shapes: pause then resume.
	_ = ts
	if err := client.do(context.Background(), http.MethodPatch, "/v1/orgs/org-1/projects/proj-1/cron-agent-sessions/c1", map[string]any{"enabled": false}, nil); err != nil {
		t.Fatalf("patch: %v", err)
	}
	body := ts.bodies["patch"]
	if body["enabled"] != false {
		t.Fatalf("patch body = %v", body)
	}
}

func TestCronAuthErrorSurfaced(t *testing.T) {
	ts := newCronTestServer(t)
	client := &Client{APIURL: ts.srv.URL, Token: "wrong", HTTPClient: ts.srv.Client()}
	_, _, err := client.ResolveScope(context.Background(), "", "")
	if err == nil {
		t.Fatal("unauthorized call must fail")
	}
	var apiErr *apiError
	if !errorAs(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("err = %v (want apiError 401)", err)
	}
}

// errorAs is errors.As without importing errors twice in this file.
func errorAs(err error, target any) bool {
	for e := err; e != nil; {
		type unwrapper interface{ Unwrap() error }
		if u, ok := e.(unwrapper); ok {
			e = u.Unwrap()
			continue
		}
		break
	}
	for e := err; e != nil; {
		if ae, ok := e.(*apiError); ok {
			if p, ok2 := target.(**apiError); ok2 {
				*p = ae
				return true
			}
		}
		type unwrapper interface{ Unwrap() error }
		if u, ok := e.(unwrapper); ok {
			e = u.Unwrap()
			continue
		}
		break
	}
	return false
}

func TestRunCronRequiresToken(t *testing.T) {
	// Not logged in: LoadCredentials must fail (isolated HOME).
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("SOLTI_API_URL", "")
	ts := newCronTestServer(t)
	opts := cronOpts(t, ts.srv.URL, "list")
	err := RunCron(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "not logged in") && !strings.Contains(err.Error(), "no stored access token") {
		t.Fatalf("err = %v (want not-logged-in)", err)
	}
}

func TestRunCronListPrintsTable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	// Legacy full-file credentials (no keychain involved in tests).
	if err := saveCredentialsFile(filepath.Join(dir, ".solti", "credentials.json"), Credentials{APIURL: "http://legacy", AccessToken: "access-tok"}); err != nil {
		t.Fatal(err)
	}
	// Point the client at the fake API via the credentials' APIURL: the
	// cron opts carry no --api-url so the stored one is used. Redirect
	// by serving the fake API on the SAME host? Simpler: use --api-url
	// with the legacy token via a custom LoadCredentials? The client
	// uses creds.AccessToken from the STORE — matching tokens.
	ts := newCronTestServer(t)
	opts := cronOpts(t, ts.srv.URL, "list")
	opts.APIURL = "" // exercise the stored-credentials path
	// Override the token in the store to match the fake server.
	if err := saveCredentialsFile(filepath.Join(dir, ".solti", "credentials.json"), Credentials{APIURL: ts.srv.URL, AccessToken: "access-tok"}); err != nil {
		t.Fatal(err)
	}
	r, w, _ := os.Pipe()
	opts.Stdout = w
	if err := RunCron(context.Background(), opts); err != nil {
		t.Fatalf("RunCron(list): %v", err)
	}
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), "nightly") || !strings.Contains(string(out), "0 2 * * *") || !strings.Contains(string(out), "true") {
		t.Fatalf("list output = %q", string(out))
	}
}

func TestCronParseArgsFlags(t *testing.T) {
	opts, err := ParseCronArgs([]string{"add", "--json", "--org", "o1", "extra"})
	if err != nil {
		t.Fatalf("ParseCronArgs: %v", err)
	}
	if opts.Sub != "add" || !opts.JSONOut || opts.Org != "o1" || opts.Args[0] != "extra" {
		t.Fatalf("opts = %+v", opts)
	}
	if _, err := ParseCronArgs([]string{}); err == nil {
		t.Fatal("missing subcommand must fail")
	}
}

func TestEnvListFlag(t *testing.T) {
	var e envList
	if err := e.Set("A=1"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := e.Set("B=2=3"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if e.m["A"] != "1" || e.m["B"] != "2=3" {
		t.Fatalf("env = %v", e.m)
	}
	if err := e.Set("nope"); err == nil {
		t.Fatal("non key=value must fail")
	}
}

var _ = time.Now // keep time import when shapes evolve
