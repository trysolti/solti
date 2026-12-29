//go:build integration

// W14 run digest store integration tests (§9.5): the summary artifact
// lands on the run row, the per-day digest claim wins exactly once, and
// the digest aggregation sees skipped ticks + finished runs.
package loop

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestPGCronRunSummaryAndDigest(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()
	var projectID string
	if err := store.pool.QueryRow(ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projectID); err != nil {
		t.Fatalf("project: %v", err)
	}
	defID := insertCronDefRow(t, store, projectID, "*/1 * * * *", "UTC", "forbid", "ephemeral", false)
	// The §9.5 notify column defaults to failure_only.
	var notify string
	if err := store.pool.QueryRow(ctx, `SELECT notify FROM cron_agent_sessions WHERE id = $1`, defID).Scan(&notify); err != nil || notify != "failure_only" {
		t.Fatalf("notify default = %q err=%v, want failure_only", notify, err)
	}

	runID, sessionID, err := store.SpawnCronRun(ctx, CronSpawn{
		CronSessionID: defID, Trigger: "scheduled", ProjectID: projectID, WorkspaceMode: "ephemeral",
		VolumeLocation: []byte(`{"bucket":"bkt","prefix":"ws/p"}`),
		Build: func(_, _, _ string) (template, workspace json.RawMessage, err error) {
			return json.RawMessage(`{"prompt":"p"}`), json.RawMessage(`{}`), nil
		},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	// The §9.5 summary artifact round-trips on the run row.
	summary := json.RawMessage(`{"exit_state":"completed","cost":{"vm_usd":0.01,"tokens_usd":0.002,"total_usd":0.012},"links":{"transcript":"cron-runs/` + runID + `/chat.jsonl","cron_run":"` + runID + `"}}`)
	if err := store.SetCronRunSummary(ctx, runID, summary); err != nil {
		t.Fatalf("SetCronRunSummary: %v", err)
	}
	_ = sessionID

	// The digest aggregation covers the finished run (and a skipped
	// tick) in the window. The session row is the §9.2 state authority —
	// land it terminal the way the loop's Transition does.
	if _, err := store.pool.Exec(ctx, `UPDATE agent_sessions SET state = 'completed', started_at = now(), finished_at = now() WHERE id = $1`, sessionID); err != nil {
		t.Fatalf("session terminal: %v", err)
	}
	if err := store.MirrorCronRun(ctx, sessionID, "completed", true); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	skipRunID, err := store.InsertSkippedCronRun(ctx, defID, "precheck")
	if err != nil || skipRunID == "" {
		t.Fatalf("InsertSkippedCronRun = %q %v", skipRunID, err)
	}
	if err := store.SetCronRunSummary(ctx, skipRunID, skippedSummary("precheck", skipRunID)); err != nil {
		t.Fatalf("skipped summary: %v", err)
	}

	now := time.Now().UTC()
	rows, err := store.DigestRunRows(ctx, projectID, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("DigestRunRows: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("digest rows = %d, want 2 (finished + skipped): %+v", len(rows), rows)
	}
	states := map[string]DigestRunRow{}
	for _, r := range rows {
		states[r.State] = r
	}
	fin, ok := states["completed"]
	if !ok || fin.AgentSessionID == "" || fin.CronName == "" || len(fin.Summary) == 0 {
		t.Fatalf("finished digest row = %+v", fin)
	}
	skip, ok := states["skipped"]
	if !ok || skip.SkipReason != "precheck" || skip.AgentSessionID != "" {
		t.Fatalf("skipped digest row = %+v", skip)
	}
	var s runSummary
	if err := json.Unmarshal(skip.Summary, &s); err != nil || s.SkipReason != "precheck" {
		t.Fatalf("skipped summary = %s err=%v", skip.Summary, err)
	}

	// DigestProjectsWithRuns sees the project in the window.
	projects, err := store.DigestProjectsWithRuns(ctx, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || len(projects) != 1 || projects[0] != projectID {
		t.Fatalf("DigestProjectsWithRuns = %v err=%v", projects, err)
	}
	// Outside the window it sees nothing.
	if projects, _ := store.DigestProjectsWithRuns(ctx, now.AddDate(0, 0, -10), now.AddDate(0, 0, -9)); len(projects) != 0 {
		t.Fatalf("stale-window projects = %v", projects)
	}

	// The per-day digest claim wins exactly once (§9.5 marker).
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	won, err := store.ClaimDigestDay(ctx, projectID, day)
	if err != nil || !won {
		t.Fatalf("first claim = %v err=%v, want true", won, err)
	}
	if won, _ := store.ClaimDigestDay(ctx, projectID, day); won {
		t.Fatal("second claim won (marker not idempotent)")
	}
	// A different project/day claims fine.
	if won, _ := store.ClaimDigestDay(ctx, projectID, day.AddDate(0, 0, 1)); !won {
		t.Fatal("next-day claim lost")
	}
}
