//go:build integration

// PGStore cron integration tests (§9): ClaimDueCron SKIP LOCKED claim
// semantics, the SpawnCronRun transaction, run mirroring, and the
// volume bookkeeping against the disposable Postgres.
package loop

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/cronsched"
)

func insertCronDefRow(t *testing.T, store *PGStore, projectID, cron, tz, policy, mode string, due bool) string {
	t.Helper()
	next := time.Now().Add(time.Hour)
	if due {
		next = time.Now().Add(-time.Minute)
	}
	var id string
	if err := store.pool.QueryRow(context.Background(), `
		INSERT INTO cron_agent_sessions
			(project_id, name, schedule_cron, schedule_tz, template, concurrency_policy, workspace_mode, next_run_at)
		VALUES ($1, $2, $3, $4, '{"prompt":"p"}', $5, $6, $7)
		RETURNING id
	`, projectID, "def-"+rand6(), cron, tz, policy, mode, next).Scan(&id); err != nil {
		t.Fatalf("insert cron def: %v", err)
	}
	return id
}

func rand6() string {
	return time.Now().Format("05.000000")
}

func TestPGCronClaimDueSkipLocked(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()
	var projectID string
	if err := store.pool.QueryRow(ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projectID); err != nil {
		t.Fatalf("project: %v", err)
	}
	due := insertCronDefRow(t, store, projectID, "*/1 * * * *", "UTC", "forbid", "ephemeral", true)
	later := insertCronDefRow(t, store, projectID, "*/1 * * * *", "UTC", "forbid", "ephemeral", false)

	defs, err := store.ClaimDueCron(ctx, 10, func(def CronDefRow, now time.Time) (time.Time, error) {
		sched, err := cronsched.Parse(def.ScheduleCron, def.ScheduleTZ)
		if err != nil {
			return time.Time{}, err
		}
		return sched.Next(now), nil
	})
	if err != nil {
		t.Fatalf("ClaimDueCron error = %v", err)
	}
	if len(defs) != 1 || defs[0].ID != due {
		t.Fatalf("claimed = %+v, want the due definition only", defs)
	}
	// The claim advanced next_run_at (§9.2: recomputed after every tick).
	var next time.Time
	if err := store.pool.QueryRow(ctx, `SELECT next_run_at FROM cron_agent_sessions WHERE id = $1`, due).Scan(&next); err != nil {
		t.Fatalf("read next_run_at: %v", err)
	}
	if !next.After(time.Now()) {
		t.Fatalf("next_run_at = %v, want advanced past now", next)
	}
	// The not-yet-due row is untouched.
	var laterNext time.Time
	if err := store.pool.QueryRow(ctx, `SELECT next_run_at FROM cron_agent_sessions WHERE id = $1`, later).Scan(&laterNext); err != nil {
		t.Fatalf("read later: %v", err)
	}
	if next.Equal(laterNext) {
		t.Fatal("later definition was claimed")
	}
	// Re-claim finds nothing (the advance IS the claim).
	again, err := store.ClaimDueCron(ctx, 10, func(CronDefRow, time.Time) (time.Time, error) { return time.Now().Add(time.Hour), nil })
	if err != nil || len(again) != 0 {
		t.Fatalf("re-claim = %v %v, want empty", again, err)
	}
}

func TestPGCronSpawnRunAndMirror(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()
	var projectID string
	if err := store.pool.QueryRow(ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projectID); err != nil {
		t.Fatalf("project: %v", err)
	}
	defID := insertCronDefRow(t, store, projectID, "*/1 * * * *", "UTC", "forbid", "ephemeral", false)
	loc := json.RawMessage(`{"bucket":"bkt","prefix":"ws/p"}`)

	runID, sessionID, err := store.SpawnCronRun(ctx, CronSpawn{
		CronSessionID:  defID,
		Trigger:        "scheduled",
		ProjectID:      projectID,
		WorkspaceMode:  "ephemeral",
		VolumeLocation: loc,
		Build: func(runID, sessionID, volumeID string) (template, workspace json.RawMessage, err error) {
			template, err = cronsched.EmbedCronRefs(json.RawMessage(`{"prompt":"p"}`), cronsched.CronRefs{SessionID: defID, RunID: runID})
			if err != nil {
				return nil, nil, err
			}
			workspace, _ = json.Marshal(map[string]any{"mode": "ephemeral", "volume_id": volumeID})
			return template, workspace, nil
		},
	})
	if err != nil {
		t.Fatalf("SpawnCronRun error = %v", err)
	}
	// The run links the session; the template carries the §9.1 markers.
	var linkedID string
	if err := store.pool.QueryRow(ctx,
		`SELECT agent_session_id FROM cron_agent_session_runs WHERE id = $1`, runID).Scan(&linkedID); err != nil {
		t.Fatalf("run read: %v", err)
	}
	if linkedID != sessionID {
		t.Fatalf("run.agent_session_id = %s, want %s", linkedID, sessionID)
	}
	var template json.RawMessage
	if err := store.pool.QueryRow(ctx, `SELECT template FROM agent_sessions WHERE id = $1`, sessionID).Scan(&template); err != nil {
		t.Fatalf("session read: %v", err)
	}
	refs, ok := cronsched.ParseCronRefs(template)
	if !ok || refs.RunID != runID || refs.SessionID != defID {
		t.Fatalf("template refs = %+v ok=%v", refs, ok)
	}
	// An ephemeral volume row was created and bound.
	vol, found, err := store.VolumeByLastSession(ctx, sessionID)
	if err != nil || !found || vol.Mode != "ephemeral" {
		t.Fatalf("volume = %+v found=%v err=%v", vol, found, err)
	}
	// Active-run probe sees it; a terminal mirror clears it.
	runID2, sessID2, state, found, err := store.ActiveCronRunSession(ctx, defID)
	if err != nil || !found || runID2 != runID || sessID2 != sessionID || state != StateScheduled {
		t.Fatalf("active = %v %s %s %v %v", found, runID2, state, sessID2 != sessionID, err)
	}
	if err := store.MirrorCronRun(ctx, sessionID, StateCompleted, true); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	// The policy probe joins the LIVE session state (the authority):
	// land the session terminal the way the loop does.
	if _, err := store.pool.Exec(ctx,
		`UPDATE agent_sessions SET state = 'completed' WHERE id = $1`, sessionID); err != nil {
		t.Fatalf("session terminal: %v", err)
	}
	var rstate string
	var finished *time.Time
	if err := store.pool.QueryRow(ctx,
		`SELECT state, finished_at FROM cron_agent_session_runs WHERE id = $1`, runID).Scan(&rstate, &finished); err != nil {
		t.Fatalf("run re-read: %v", err)
	}
	if rstate != StateCompleted || finished == nil {
		t.Fatalf("mirrored run = %s %v", rstate, finished)
	}
	if _, _, _, found, _ := store.ActiveCronRunSession(ctx, defID); found {
		t.Fatal("terminal run still reported active")
	}
	// CronRunBySession resolves the webhook-bearing definition context.
	cc, found, err := store.CronRunBySession(ctx, sessionID)
	if err != nil || !found || cc.ID != runID || cc.WebhookConfigured {
		t.Fatalf("CronRunBySession = %+v found=%v err=%v", cc, found, err)
	}
	// Post-run sync: ephemeral volume row deletes cleanly.
	if err := store.DeleteVolume(ctx, vol.ID); err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}
	if _, found, _ := store.VolumeByLastSession(ctx, sessionID); found {
		t.Fatal("volume row survived DeleteVolume")
	}
}

func TestPGCronPersistentVolumeReuse(t *testing.T) {
	store, done := newPGStore(t)
	defer done()
	ctx := context.Background()
	var projectID string
	if err := store.pool.QueryRow(ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projectID); err != nil {
		t.Fatalf("project: %v", err)
	}
	defID := insertCronDefRow(t, store, projectID, "*/1 * * * *", "UTC", "forbid", "persistent", false)
	def, err := store.claimOne(ctx, defID)
	if err != nil {
		t.Fatalf("load def: %v", err)
	}
	loc := json.RawMessage(`{"bucket":"bkt","prefix":"ws/p"}`)
	v1, err := store.EnsurePersistentVolumeID(ctx, def, loc)
	if err != nil {
		t.Fatalf("EnsurePersistentVolumeID: %v", err)
	}
	// The lookup locates the definition's volume through its runs'
	// sessions — spawn one run bound to it first (the loop's first
	// spawn creates the row; later spawns find it).
	_, _, err = store.SpawnCronRun(ctx, CronSpawn{
		CronSessionID:      defID,
		Trigger:            "scheduled",
		ProjectID:          projectID,
		WorkspaceMode:      "persistent",
		PersistentVolumeID: v1,
		VolumeLocation:     loc,
		Build: func(_, sessionID, volumeID string) (template, workspace json.RawMessage, err error) {
			template = json.RawMessage(`{"prompt":"p"}`)
			workspace, _ = json.Marshal(map[string]any{"mode": "persistent", "volume_id": volumeID, "session": sessionID})
			return template, workspace, nil
		},
	})
	if err != nil {
		t.Fatalf("SpawnCronRun: %v", err)
	}
	v2, err := store.EnsurePersistentVolumeID(ctx, def, loc)
	if err != nil {
		t.Fatalf("EnsurePersistentVolumeID 2: %v", err)
	}
	if v1 != v2 {
		t.Fatalf("persistent volume not reused: %s vs %s", v1, v2)
	}
	var mode string
	if err := store.pool.QueryRow(ctx, `SELECT mode FROM workspace_volumes WHERE id = $1`, v1).Scan(&mode); err != nil {
		t.Fatalf("volume read: %v", err)
	}
	if mode != "persistent" {
		t.Fatalf("volume mode = %s", mode)
	}
}

// claimOne reloads a definition row (test helper).
func (s *PGStore) claimOne(ctx context.Context, id string) (CronDefRow, error) {
	var d CronDefRow
	err := s.pool.QueryRow(ctx, `SELECT `+cronDefCols+` FROM cron_agent_sessions WHERE id = $1`, id).Scan(
		&d.ID, &d.ProjectID, &d.Name, &d.ScheduleCron, &d.ScheduleTZ, &d.Template,
		&d.ConcurrencyPolicy, &d.WorkspaceMode, &d.WebhookURL, &d.WebhookSecret,
		&d.Enabled, &d.NextRunAt, &d.LastRunAt, &d.SkippedCount)
	return d, err
}
