//go:build integration

// PGStore integration tests against the disposable Postgres (§8 claim
// semantics, vm/cost updates, reaper lookup).
package loop

import (
	"context"
	"os"
	"testing"

	"github.com/solti-oss/solti/internal/db"
)

func newPGStore(t *testing.T) (*PGStore, func()) {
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
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("db.Migrate error = %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE agent_sessions, session_events, vm_tokens,
		workspace_volumes, cron_agent_sessions, cron_agent_session_runs,
		projects, org_members, orgs, users, api_keys, bootstrap_state CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	// A project row is required (FK).
	var projectID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email) VALUES ('sched@example.com') RETURNING id
	`).Scan(new(string)); err != nil {
		t.Fatalf("user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO orgs (slug, name) VALUES ('sched-org', 'Sched Org') RETURNING id
	`).Scan(new(string)); err != nil {
		t.Fatalf("org: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO org_members (org_id, user_id, role)
		VALUES ((SELECT id FROM orgs WHERE slug='sched-org'), (SELECT id FROM users WHERE email='sched@example.com'), 'org_admin')
		ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("member: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO projects (org_id, slug, name)
		VALUES ((SELECT id FROM orgs WHERE slug='sched-org'), 'default', 'Default') RETURNING id
	`).Scan(&projectID); err != nil {
		t.Fatalf("project: %v", err)
	}
	store := NewPGStore(pool)
	cleanup := func() { pool.Close() }
	_ = projectID
	return store, cleanup
}

func TestPGStoreClaimScheduledSkipLocked(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()

	insert := func() string {
		var id string
		if err := store.pool.QueryRow(ctx,
			`INSERT INTO agent_sessions (project_id, state, template)
			 SELECT id, 'scheduled', '{"prompt":"x"}' FROM projects LIMIT 1 RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("insert session: %v", err)
		}
		return id
	}
	a, b := insert(), insert()

	claimed, err := store.ClaimScheduled(ctx, 1)
	if err != nil {
		t.Fatalf("ClaimScheduled error = %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed %d sessions, want 1 (limit)", len(claimed))
	}
	if claimed[0].State != StateProvisioning || claimed[0].DispatchedAt == nil {
		t.Fatalf("claimed row = %+v", claimed[0])
	}
	// The unclaimed one stays scheduled.
	got, err := store.Get(ctx, b)
	if err != nil {
		t.Fatalf("Get error = %v", err)
	}
	if got.State != StateScheduled {
		t.Fatalf("unclaimed state = %q", got.State)
	}
	// Re-claim gets the second (claimed one is no longer scheduled).
	claimed2, err := store.ClaimScheduled(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimScheduled 2 error = %v", err)
	}
	if len(claimed2) != 1 || claimed2[0].ID == claimed[0].ID {
		t.Fatalf("second claim = %+v", claimed2)
	}
	_ = a
}

func TestPGStoreTransitionsAndEvents(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()
	var id string
	if err := store.pool.QueryRow(ctx,
		`INSERT INTO agent_sessions (project_id, state, template)
		 SELECT id, 'scheduled', '{"prompt":"x","timeout_seconds":3600}' FROM projects LIMIT 1 RETURNING id`).Scan(&id); err != nil {
		t.Fatalf("insert: %v", err)
	}
	claimed, err := store.ClaimScheduled(ctx, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %d", err, len(claimed))
	}
	vm := VMRefJSON{Provider: "gcp", ProviderID: "vm-1", Zone: "us-central1-a", Region: "us-central1", Spot: true}
	if err := store.UpdateVM(ctx, id, vm); err != nil {
		t.Fatalf("UpdateVM error = %v", err)
	}
	ok, err := store.Transition(ctx, id, []string{StateProvisioning}, StateBooting, "")
	if err != nil || !ok {
		t.Fatalf("Transition = %v %v", ok, err)
	}
	// Wrong from-state → no-op.
	ok, err = store.Transition(ctx, id, []string{StateProvisioning}, StateRunning, "")
	if err != nil || ok {
		t.Fatalf("invalid Transition = %v %v", ok, err)
	}
	if err := store.AppendEvent(ctx, id, "provisioned", map[string]any{"provider_id": "vm-1"}); err != nil {
		t.Fatalf("AppendEvent error = %v", err)
	}
	// Reaper lookup by provider id.
	rows, err := store.SessionsByVMIDs(ctx, []string{"vm-1", "vm-none"})
	if err != nil {
		t.Fatalf("SessionsByVMIDs error = %v", err)
	}
	if len(rows) != 1 || rows["vm-1"].ID != id {
		t.Fatalf("rows = %+v", rows)
	}
}
