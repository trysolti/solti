//go:build integration

// W13 credential-broker integration tests (solti-oss spec §7.6): the
// project secret registry CRUD (values never returned), create-time
// reference validation, and dispatch-time resolution/minting through
// the §7.2 bootstrap bundle with FAKE minters (no live cloud calls).
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/solti-oss/solti/internal/broker"
	"github.com/solti-oss/solti/internal/db"
	"github.com/solti-oss/solti/internal/vmtoken"
)

// fakeAWSMinter records the mint request (tag propagation assertions)
// and returns a deterministic credential set.
type fakeAWSMinter struct {
	calls []broker.AssumeRoleRequest
}

func (f *fakeAWSMinter) AssumeRole(_ context.Context, req broker.AssumeRoleRequest) (broker.AWSCreds, error) {
	f.calls = append(f.calls, req)
	return broker.AWSCreds{
		AccessKeyID:     "ASIA-minted-key",
		SecretAccessKey: "minted-secret-material",
		SessionToken:    "minted-session-token",
		Expiration:      time.Now().Add(15 * time.Minute),
	}, nil
}

// fakeVaultSource is a stand-in external store (dispatch-fetched,
// never persisted).
type fakeVaultSource struct {
	values  map[string][]byte
	fetched []string
}

func (f *fakeVaultSource) Name() string { return broker.StoreVault }

func (f *fakeVaultSource) Get(_ context.Context, name string) ([]byte, string, error) {
	f.fetched = append(f.fetched, name)
	v, ok := f.values[name]
	if !ok {
		return nil, "", broker.ErrMissingSecret
	}
	return v, "v1", nil
}

// loginHeaders logs the fixture admin in and returns auth headers.
func loginHeaders(t *testing.T, tsURL string) map[string]string {
	t.Helper()
	_, login := postJSON(t, tsURL+"/v1/auth/login",
		map[string]string{"email": "admin@example.com", "password": "login-test-password"}, nil)
	access, _ := login["access_token"].(string)
	if access == "" {
		t.Fatalf("login failed: %v", login)
	}
	return map[string]string{"Authorization": "Bearer " + access}
}

// getJSONArray decodes a JSON array response (the generic helpers
// decode objects only).
func getJSONArray(t *testing.T, url string, headers map[string]string) ([]map[string]any, *http.Response) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	var out []map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out, resp
}

// newBrokeredServer opens the fixture DB, wires a §7.6 broker over the
// SAME pool (real PG registry + configured fake vault, fake AWS minter
// — no live cloud) and starts the server with it.
func newBrokeredServer(t *testing.T, fake *fakeAWSMinter) (*httptest.Server, *pgxpool.Pool) {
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
	b := &broker.Broker{
		Mode:       broker.ModeHostIAM,
		Cloud:      "aws",
		AWSRoleARN: "arn:aws:iam::123456789:role/solti-runs",
		Registry:   broker.NewPGRegistry(pool),
		Sources: map[string]broker.SecretSource{
			broker.StoreVault: &fakeVaultSource{values: map[string][]byte{"db-pass": []byte("pg-pass")}},
		},
		AWS:    fake,
		Sealer: mustSealer(t),
	}
	ts, _, pool2 := newTestServerWithOpts(t, pool, nil, WithSealer(mustSealer(t)), WithBroker(b))
	return ts, pool2
}

// provisionFixture simulates the scheduler for one session: state
// provisioning + vm record + minted single-use bootstrap token.
func provisionFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sessionID, vmID string) string {
	t.Helper()
	store := vmtoken.NewStore(vmtoken.NewPGBackend(pool))
	tok, err := store.Mint(ctx, sessionID, vmtoken.DefaultTTL)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	vmJSON := `{"provider":"aws","provider_id":"` + vmID + `","region":"us-east-1"}`
	if _, err := pool.Exec(ctx,
		`UPDATE agent_sessions SET state = 'provisioning', vm = $2 WHERE id = $1`, sessionID, vmJSON); err != nil {
		t.Fatalf("set vm: %v", err)
	}
	return tok
}

func bootstrapBundle(t *testing.T, tsURL, clearToken, vmID string) (*http.Response, map[string]any) {
	t.Helper()
	return postJSON(t, tsURL+"/internal/vm/bootstrap",
		map[string]any{"provider_vm_id": vmID, "region": "us-east-1"},
		map[string]string{"Authorization": "Bearer " + clearToken})
}

func TestIntegrationProjectSecretsCRUD(t *testing.T) {
	ts, _, pool := newTestServerWithOpts(t, nil, nil, WithSealer(mustSealer(t)))
	orgID, projectID := orgProjectIDs(t, pool)
	headers := loginHeaders(t, ts.URL)
	base := ts.URL + "/v1/orgs/" + orgID + "/projects/" + projectID + "/secrets"

	// Create: value is sealed immediately and never echoed.
	resp, created := postJSON(t, base, map[string]string{
		"name": "api_token", "value": "tok-plain-123", "description": "upstream token",
	}, headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d (%v)", resp.StatusCode, created)
	}
	if created["name"] != "api_token" || created["value"] != nil {
		t.Fatalf("create response = %v (value must never be returned)", created)
	}

	// Invalid names are rejected.
	for _, name := range []string{"UPPER", "has-dash", "has space", ""} {
		resp, _ := postJSON(t, base, map[string]string{"name": name, "value": "v"}, headers)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("name %q status = %d, want 400", name, resp.StatusCode)
		}
	}

	// Duplicate names conflict.
	resp, _ = postJSON(t, base, map[string]string{"name": "api_token", "value": "v2"}, headers)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate status = %d, want 409", resp.StatusCode)
	}

	// List + get: metadata only, values never present.
	list, listResp := getJSONArray(t, base, headers)
	if listResp.StatusCode != http.StatusOK || len(list) != 1 || list[0]["name"] != "api_token" {
		t.Fatalf("list = %d %v", listResp.StatusCode, list)
	}
	if _, hasValue := list[0]["value"]; hasValue {
		t.Fatal("list response carried a value field")
	}
	resp, one := sendJSON(t, http.MethodGet, base+"/api_token", nil, headers)
	if resp.StatusCode != http.StatusOK || one["name"] != "api_token" || one["value"] != nil {
		t.Fatalf("get = %d %v", resp.StatusCode, one)
	}

	// The stored value is SEALED at rest (§12): plaintext never stored.
	var sealed []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT sealed_value FROM project_secrets WHERE name = 'api_token'`).Scan(&sealed); err != nil {
		t.Fatalf("load secret: %v", err)
	}
	if strings.Contains(string(sealed), "tok-plain-123") {
		t.Fatal("secret stored unsealed (§12 violation)")
	}

	// Update: re-seal + bump updated_at (the broker version marker).
	var beforeUpdatedAt time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT updated_at FROM project_secrets WHERE name = 'api_token'`).Scan(&beforeUpdatedAt); err != nil {
		t.Fatalf("load updated_at: %v", err)
	}
	resp, updated := sendJSON(t, http.MethodPatch, base+"/api_token",
		map[string]string{"value": "tok-rotated-456", "description": "rotated"}, headers)
	if resp.StatusCode != http.StatusOK || updated["value"] != nil {
		t.Fatalf("patch = %d %v", resp.StatusCode, updated)
	}
	var afterUpdatedAt time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT updated_at FROM project_secrets WHERE name = 'api_token'`).Scan(&afterUpdatedAt); err != nil {
		t.Fatalf("reload updated_at: %v", err)
	}
	if !afterUpdatedAt.After(beforeUpdatedAt) {
		t.Fatal("update did not bump updated_at (the broker version marker)")
	}

	// The rotated value resolves (the sealed box changed).
	var round []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT sealed_value FROM project_secrets WHERE name = 'api_token'`).Scan(&round); err != nil {
		t.Fatalf("reload sealed: %v", err)
	}
	opened, err := mustSealer(t).Open(string(round))
	if err != nil || string(opened) != "tok-rotated-456" {
		t.Fatalf("secretsbox round-trip after update: %q err=%v", opened, err)
	}

	// Delete + missing → 404.
	resp, _ = doJSON(t, http.MethodDelete, base+"/api_token", nil, headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodGet, base+"/api_token", nil, headers)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get-after-delete status = %d, want 404", resp.StatusCode)
	}
}

func TestIntegrationCreateValidatesSecretReferences(t *testing.T) {
	ts, _, pool := newTestServerWithOpts(t, nil, nil, WithSealer(mustSealer(t)))
	orgID, projectID := orgProjectIDs(t, pool)
	headers := loginHeaders(t, ts.URL)
	sessionsURL := ts.URL + "/v1/orgs/" + orgID + "/projects/" + projectID + "/agent-sessions"

	// Missing reference → 404-style error naming the reference.
	resp, body := postJSON(t, sessionsURL,
		map[string]any{"prompt": "x", "env": map[string]string{"T": "${secrets.no_such}"}}, headers)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing ref status = %d (%v), want 404", resp.StatusCode, body)
	}
	if !strings.Contains(body["error"].(string), "secrets.no_such") {
		t.Fatalf("error = %v, want the named reference", body["error"])
	}

	// Unknown store namespace → 400.
	resp, _ = postJSON(t, sessionsURL,
		map[string]any{"prompt": "x", "env": map[string]string{"T": "${not_a_store:x}"}}, headers)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown store status = %d, want 400", resp.StatusCode)
	}

	// Shell-style ${VAR} is NOT a reference and never blocks creation.
	resp, _ = postJSON(t, sessionsURL,
		map[string]any{"prompt": "x", "env": map[string]string{"GREET": "echo ${HOME}"}}, headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("shell-var env status = %d, want 201", resp.StatusCode)
	}

	// Existing reference → 201, template carries secret_refs (names only).
	if resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/secrets",
		map[string]string{"name": "api_token", "value": "tok-plain-123"}, headers); resp.StatusCode != http.StatusCreated {
		t.Fatalf("secret create status = %d", resp.StatusCode)
	}
	resp, created := postJSON(t, sessionsURL,
		map[string]any{"prompt": "x", "env": map[string]string{"T": "${secrets.api_token}"}}, headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d (%v)", resp.StatusCode, created)
	}
	var stored struct {
		SecretRefs []string `json:"secret_refs"`
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT template->'secret_refs' FROM agent_sessions WHERE id = $1`,
		created["id"]).Scan(&stored.SecretRefs); err != nil {
		t.Fatalf("load secret_refs: %v", err)
	}
	if len(stored.SecretRefs) != 1 || stored.SecretRefs[0] != "secrets.api_token" {
		t.Fatalf("secret_refs = %v", stored.SecretRefs)
	}
}

func TestIntegrationDispatchResolvesAndMints(t *testing.T) {
	fake := &fakeAWSMinter{}
	ts, pool := newBrokeredServer(t, fake)
	ctx := context.Background()
	orgID, projectID := orgProjectIDs(t, pool)
	headers := loginHeaders(t, ts.URL)

	// Registry: one referenced secret, one never referenced.
	if resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/secrets",
		map[string]string{"name": "api_token", "value": "tok-plain-123"}, headers); resp.StatusCode != http.StatusCreated {
		t.Fatalf("secret create status = %d", resp.StatusCode)
	}
	if resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/secrets",
		map[string]string{"name": "unused_secret", "value": "never-injected-material"}, headers); resp.StatusCode != http.StatusCreated {
		t.Fatalf("unused secret create status = %d", resp.StatusCode)
	}

	// Session with a registry ref + a vault ref + a shell expansion.
	resp, created := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
		map[string]any{
			"prompt":          "run with secrets",
			"env":             map[string]string{"API_TOKEN": "${secrets.api_token}", "DB_URL": "postgres://u:${vault:db-pass}@h/db", "GREET": "echo ${HOME}"},
			"timeout_seconds": 60,
		}, headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("session create status = %d (%v)", resp.StatusCode, created)
	}
	sessionID, _ := created["id"].(string)
	clearToken := provisionFixture(t, ctx, pool, sessionID, "vm-broker-1")

	resp, bundle := bootstrapBundle(t, ts.URL, clearToken, "vm-broker-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d (%v)", resp.StatusCode, bundle)
	}
	var sess struct {
		Env map[string]string `json:"env"`
	}
	rawSession, _ := json.Marshal(bundle["session"])
	if err := json.Unmarshal(rawSession, &sess); err != nil {
		t.Fatalf("parse bundle session: %v (%s)", err, rawSession)
	}
	// References resolved to plaintext (the harness passes this env to
	// the container); shell expansions untouched; minted AWS creds in.
	if sess.Env["API_TOKEN"] != "tok-plain-123" {
		t.Fatalf("API_TOKEN = %q", sess.Env["API_TOKEN"])
	}
	if sess.Env["DB_URL"] != "postgres://u:pg-pass@h/db" {
		t.Fatalf("DB_URL = %q", sess.Env["DB_URL"])
	}
	if sess.Env["GREET"] != "echo ${HOME}" {
		t.Fatalf("GREET = %q", sess.Env["GREET"])
	}
	if sess.Env["AWS_ACCESS_KEY_ID"] != "ASIA-minted-key" || sess.Env["AWS_SESSION_TOKEN"] != "minted-session-token" {
		t.Fatalf("minted env missing: %v", sess.Env)
	}
	// ONLY referenced secrets injected (G-BROKER): the unused secret
	// value appears NOWHERE in the bundle.
	rawBundle := rawSession
	if strings.Contains(string(rawBundle), "never-injected-material") {
		t.Fatal("non-referenced project secret leaked into the bundle")
	}

	// Tag propagation (G-BROKER): the STS mint carried the session tag
	// and the cron tag is absent on a plain session.
	if len(fake.calls) != 1 {
		t.Fatalf("mint calls = %d", len(fake.calls))
	}
	if fake.calls[0].Tags["solti:session_id"] != sessionID {
		t.Fatalf("session tag = %v", fake.calls[0].Tags)
	}
	if _, hasCron := fake.calls[0].Tags["solti:cron_session_id"]; hasCron {
		t.Fatal("cron tag present on a plain session")
	}
	if fake.calls[0].Duration != 900*time.Second {
		t.Fatalf("duration = %v, want STS-min clamp of the 60s template timeout", fake.calls[0].Duration)
	}

	// Session detail carries credential_refs (names/digests only).
	resp, detail := sendJSON(t, http.MethodGet,
		ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions/"+sessionID, nil, headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session detail status = %d", resp.StatusCode)
	}
	refs, _ := detail["credential_refs"].([]any)
	if len(refs) != 3 { // registry secret + vault secret + aws_sts
		t.Fatalf("credential_refs = %v", detail["credential_refs"])
	}
	respBody := new(strings.Builder)
	if err := json.NewEncoder(respBody).Encode(detail); err != nil {
		t.Fatalf("encode detail: %v", err)
	}
	for _, leak := range []string{"tok-plain-123", "pg-pass", "minted-secret-material", "minted-session-token"} {
		if strings.Contains(respBody.String(), leak) {
			t.Fatalf("session detail leaked %q", leak)
		}
	}

	// Missing-secret dispatch failure: reference validated at create,
	// then the secret is deleted before bootstrap.
	if resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/secrets",
		map[string]string{"name": "temp_secret", "value": "temp-value"}, headers); resp.StatusCode != http.StatusCreated {
		t.Fatalf("temp secret create status = %d", resp.StatusCode)
	}
	resp, doomed := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
		map[string]any{"prompt": "x", "env": map[string]string{"T": "${secrets.temp_secret}"}}, headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("doomed session create status = %d", resp.StatusCode)
	}
	doomedID, _ := doomed["id"].(string)
	if resp, _ := doJSON(t, http.MethodDelete,
		ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/secrets/temp_secret", nil, headers); resp.StatusCode != http.StatusOK {
		t.Fatalf("temp secret delete status = %d", resp.StatusCode)
	}
	clearToken = provisionFixture(t, ctx, pool, doomedID, "vm-broker-2")
	resp, _ = bootstrapBundle(t, ts.URL, clearToken, "vm-broker-2")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("missing-secret bootstrap status = %d, want 409", resp.StatusCode)
	}
	var state, sessErr string
	if err := pool.QueryRow(ctx, `SELECT state, COALESCE(error,'') FROM agent_sessions WHERE id = $1`, doomedID).
		Scan(&state, &sessErr); err != nil {
		t.Fatalf("load doomed session: %v", err)
	}
	if state != "failed" || !strings.Contains(sessErr, "secret_missing:temp_secret") {
		t.Fatalf("state=%q error=%q", state, sessErr)
	}
}

func TestIntegrationDispatchDeliversPlainEnvWithoutRefs(t *testing.T) {
	fake := &fakeAWSMinter{}
	ts, pool := newBrokeredServer(t, fake)
	ctx := context.Background()
	orgID, projectID := orgProjectIDs(t, pool)
	headers := loginHeaders(t, ts.URL)

	// Plain env, no references: with the broker wired, the sealed box is
	// resolved at dispatch regardless (the W11 harness gap — the VM
	// cannot open sealed boxes).
	resp, created := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/agent-sessions",
		map[string]any{"prompt": "plain env", "env": map[string]string{"STATIC": "plain-value"}}, headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("session create status = %d (%v)", resp.StatusCode, created)
	}
	sessionID, _ := created["id"].(string)
	clearToken := provisionFixture(t, ctx, pool, sessionID, "vm-plain-env")
	resp, bundle := bootstrapBundle(t, ts.URL, clearToken, "vm-plain-env")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d (%v)", resp.StatusCode, bundle)
	}
	rawSession, _ := json.Marshal(bundle["session"])
	if strings.Contains(string(rawSession), "sealed") {
		t.Fatalf("bundle env still sealed: %s", rawSession)
	}
	var sess struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(rawSession, &sess); err != nil {
		t.Fatalf("parse bundle session: %v", err)
	}
	if sess.Env["STATIC"] != "plain-value" {
		t.Fatalf("STATIC = %q", sess.Env["STATIC"])
	}
	// No mint on a mode-agnostic run? mode=host_iam here, so AWS creds
	// are present and audited.
	if sess.Env["AWS_ACCESS_KEY_ID"] != "ASIA-minted-key" {
		t.Fatalf("minted env missing: %v", sess.Env)
	}
}

func TestIntegrationCronRunInheritsCredentialRefs(t *testing.T) {
	fake := &fakeAWSMinter{}
	ts, pool := newBrokeredServer(t, fake)
	ctx := context.Background()
	orgID, projectID := orgProjectIDs(t, pool)
	headers := loginHeaders(t, ts.URL)

	if resp, _ := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/secrets",
		map[string]string{"name": "cron_tok", "value": "ctok-777"}, headers); resp.StatusCode != http.StatusCreated {
		t.Fatalf("secret create status = %d", resp.StatusCode)
	}
	// Cron definition referencing the secret (validated at create).
	resp, def := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/cron-agent-sessions",
		map[string]any{
			"name": "nightly", "schedule_cron": "0 2 * * *",
			"template": map[string]any{"prompt": "nightly run", "env": map[string]string{"CRON_TOK": "${secrets.cron_tok}"}},
		}, headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("cron create status = %d (%v)", resp.StatusCode, def)
	}
	cronID, _ := def["id"].(string)

	// Manual trigger spawns the linked session.
	resp, trig := postJSON(t, ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/cron-agent-sessions/"+cronID+"/trigger", nil, headers)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("trigger status = %d (%v)", resp.StatusCode, trig)
	}
	sessionID, _ := trig["agent_session_id"].(string)
	clearToken := provisionFixture(t, ctx, pool, sessionID, "vm-cron-broker")

	resp, _ = bootstrapBundle(t, ts.URL, clearToken, "vm-cron-broker")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", resp.StatusCode)
	}
	// The mint carried BOTH the session and the cron session tags.
	if len(fake.calls) != 1 {
		t.Fatalf("mint calls = %d", len(fake.calls))
	}
	if fake.calls[0].Tags["solti:session_id"] != sessionID || fake.calls[0].Tags["solti:cron_session_id"] == "" {
		t.Fatalf("session tags = %v", fake.calls[0].Tags)
	}
	// The run detail inherits credential_refs via the linked session.
	runs, runsResp := getJSONArray(t,
		ts.URL+"/v1/orgs/"+orgID+"/projects/"+projectID+"/cron-agent-sessions/"+cronID+"/runs", headers)
	if runsResp.StatusCode != http.StatusOK || len(runs) != 1 {
		t.Fatalf("runs = %d %v", runsResp.StatusCode, runs)
	}
	refs, _ := runs[0]["credential_refs"].([]any)
	if len(refs) == 0 {
		t.Fatalf("run detail credential_refs missing: %v", runs[0])
	}
	for _, ref := range refs {
		entry, _ := ref.(map[string]any)
		if entry["kind"] == "secret" && entry["name"] != "cron_tok" {
			t.Fatalf("unexpected secret ref: %v", entry)
		}
	}
}
