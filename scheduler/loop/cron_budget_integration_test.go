//go:build integration

// W12 budget guardrail store integration tests (§9.2/§9.4): the new
// cron columns round-trip, skip rows land with skip_reason, the
// failure-streak/disable CAS fires exactly once, and month-to-date
// spend aggregation only covers the current month's runs.
package loop

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// claimByID loads one definition through the scheduler projection.
func claimByID(store *PGStore, id string) (CronDefRow, error) {
	return scanCronDef(store.pool.QueryRow(context.Background(),
		`SELECT `+cronDefCols+` FROM cron_agent_sessions WHERE id = $1`, id))
}

func TestPGCronBudgetGuardrailColumns(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()
	var projectID string
	if err := store.pool.QueryRow(ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projectID); err != nil {
		t.Fatalf("project: %v", err)
	}
	budget := 12.5
	daf := 3
	var defID string
	if err := store.pool.QueryRow(ctx, `
		INSERT INTO cron_agent_sessions
			(project_id, name, schedule_cron, schedule_tz, template, concurrency_policy, workspace_mode,
			 monthly_budget_usd, disable_after_failures, precheck_url, next_run_at)
		VALUES ($1, $2, '*/1 * * * *', 'UTC', '{"prompt":"p"}', 'forbid', 'ephemeral',
			$3, $4, 'https://ops.example.com/ready', $5)
		RETURNING id
	`, projectID, "budget-"+rand6(), budget, daf, time.Now().Add(time.Hour)).Scan(&defID); err != nil {
		t.Fatalf("insert cron def: %v", err)
	}

	// The scheduler projection carries the guardrail fields.
	def, err := claimByID(store, defID)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if def.MonthlyBudgetUSD != budget || def.DisableAfterFailures != daf || def.PrecheckURL != "https://ops.example.com/ready" {
		t.Fatalf("projection = %+v", def)
	}

	// failure_streak increments → disable at N (once) → success resets.
	streak, disabled, err := store.RecordCronRunOutcome(ctx, defID, true)
	if err != nil || streak != 1 || disabled {
		t.Fatalf("outcome 1: streak=%d disabled=%v err=%v", streak, disabled, err)
	}
	if _, disabled, _ = store.RecordCronRunOutcome(ctx, defID, true); disabled {
		t.Fatal("premature disable")
	}
	if _, disabled, _ = store.RecordCronRunOutcome(ctx, defID, true); !disabled {
		t.Fatal("streak 3 with disable_after_failures=3 must disable")
	}
	var enabled bool
	var reason *string
	if err := store.pool.QueryRow(ctx, `SELECT enabled, disabled_reason FROM cron_agent_sessions WHERE id = $1`, defID).
		Scan(&enabled, &reason); err != nil {
		t.Fatalf("read disable state: %v", err)
	}
	if enabled || reason == nil || *reason != "consecutive_failures" {
		t.Fatalf("disabled state: enabled=%v reason=%v", enabled, reason)
	}
	// The CAS means a further failure does not re-fire the disable.
	if _, disabled, _ = store.RecordCronRunOutcome(ctx, defID, true); disabled {
		t.Fatal("disable re-fired after already disabled")
	}
	if _, _, err := store.RecordCronRunOutcome(ctx, defID, false); err != nil {
		t.Fatalf("success outcome: %v", err)
	}
	var streak0 int
	if err := store.pool.QueryRow(ctx, `SELECT failure_streak FROM cron_agent_sessions WHERE id = $1`, defID).Scan(&streak0); err != nil || streak0 != 0 {
		t.Fatalf("failure_streak after success = %d err=%v, want 0", streak0, err)
	}

	// Skipped ticks land state='skipped' rows with the skip_reason.
	if _, err := store.InsertSkippedCronRun(ctx, defID, "precheck"); err != nil {
		t.Fatalf("InsertSkippedCronRun: %v", err)
	}
	var skipReason *string
	var runState string
	if err := store.pool.QueryRow(ctx, `
		SELECT state, skip_reason FROM cron_agent_session_runs
		WHERE cron_session_id = $1 AND state = 'skipped' LIMIT 1
	`, defID).Scan(&runState, &skipReason); err != nil || runState != "skipped" || skipReason == nil || *skipReason != "precheck" {
		t.Fatalf("skipped run row: state=%s reason=%v err=%v", runState, skipReason, err)
	}
}

func TestPGCronMonthToDateSpend(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()
	var projectID string
	if err := store.pool.QueryRow(ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projectID); err != nil {
		t.Fatalf("project: %v", err)
	}
	defID := insertCronDefRow(t, store, projectID, "*/1 * * * *", "UTC", "forbid", "ephemeral", false)

	// This month's run (with usage) + last month's run (must be
	// excluded) + a skipped row (no session, excluded).
	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	spawn := func(cron, template string, started, finished *time.Time, usage, costEstimate string) (string, string) {
		t.Helper()
		var runID, sessionID string
		loc := []byte(`{"bucket":"bkt","prefix":"ws/p"}`)
		runID, sessionID, err := store.SpawnCronRun(ctx, CronSpawn{
			CronSessionID: defID, Trigger: "scheduled", ProjectID: projectID, WorkspaceMode: "ephemeral",
			VolumeLocation: loc,
			Build: func(runID, sessionID, _ string) (template, workspace json.RawMessage, err error) {
				template = json.RawMessage(`{"prompt":"p"}`)
				workspace = json.RawMessage(`{}`)
				return template, workspace, nil
			},
		})
		if err != nil {
			t.Fatalf("spawn: %v", err)
		}
		_ = cron
		_ = template
		if _, err := store.pool.Exec(ctx, `
			UPDATE agent_sessions SET started_at = $2, finished_at = $3,
			       usage = COALESCE($4::jsonb, usage), cost_estimate = COALESCE($5::jsonb, cost_estimate)
			WHERE id = $1
		`, sessionID, started, finished, nullableJSON(usage), nullableJSON(costEstimate)); err != nil {
			t.Fatalf("session update: %v", err)
		}
		if _, err := store.pool.Exec(ctx, `
			UPDATE cron_agent_session_runs SET created_at = $2, started_at = $2, finished_at = $3
			WHERE id = $1
		`, runID, started, finished); err != nil {
			t.Fatalf("run update: %v", err)
		}
		return runID, sessionID
	}

	hourAgo := now.Add(-time.Hour)
	spawn("", "", &hourAgo, &now, `{"input":1000000,"output":0,"total_tokens":1000000,"provenance":"measured","turns_completed":1}`, `{"usd_per_hour":0.02}`)

	lastMonth := monthStart.AddDate(0, -1, -2)
	spawn("", "", &lastMonth, nil, "", "")

	if _, err := store.InsertSkippedCronRun(ctx, defID, "budget"); err != nil {
		t.Fatalf("InsertSkippedCronRun: %v", err)
	}

	rows, err := store.MonthToDateSpend(ctx, defID, monthStart, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("MonthToDateSpend: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want only this month's run (skipped + last month excluded)", len(rows))
	}
	if rows[0].Usage == nil || rows[0].CostEstimate == nil {
		t.Fatalf("row missing cost inputs: %+v", rows[0])
	}
}

func nullableJSON(raw string) *string {
	if raw == "" {
		return nil
	}
	return &raw
}
