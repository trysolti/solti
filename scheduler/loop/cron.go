// Cron agent sessions (solti-oss spec §9): the tick pass that claims
// due definitions, evaluates the concurrency policy, spawns linked
// agent sessions, and the terminal-side wiring that mirrors run rows,
// syncs the workspace (§7.1) and fires the completion webhook.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/solti-oss/solti/internal/cronsched"
	"github.com/solti-oss/solti/internal/provider/storage"
)

// cronReparseDelay parks a definition whose cron expression stopped
// parsing (corrupt row) — the §9.2 recompute must always advance.
const cronReparseDelay = time.Hour

// spawnCronTemplateLabel carries the workspace binding stored in
// agent_sessions.workspace (§6.2).
type workspaceBinding struct {
	Mode     string          `json:"mode"` // persistent | ephemeral
	VolumeID string          `json:"volume_id,omitempty"`
	Location json.RawMessage `json:"location,omitempty"` // {bucket,prefix} when Storage is wired
	CronSess string          `json:"cron_session_id,omitempty"`
	CronRun  string          `json:"cron_run_id,omitempty"`
}

// CronPass implements the §9 tick (§9.2: SELECT … WHERE enabled AND
// next_run_at <= now() FOR UPDATE SKIP LOCKED): claim due definitions
// (the recomputed next_run_at IS the claim), evaluate the concurrency
// policy, spawn or skip.
func (l *Loop) CronPass(ctx context.Context) {
	l.runPass(ctx, "cron", func(ctx context.Context) {
		parked := map[string]error{}
		defs, err := l.Store.ClaimDueCron(ctx, ClaimBatchSize, func(def CronDefRow, now time.Time) (time.Time, error) {
			sched, err := cronsched.Parse(def.ScheduleCron, def.ScheduleTZ)
			if err != nil {
				// Recompute must advance; ClaimDueCron parks the
				// definition on error. Log here where the logger lives.
				parked[def.ID] = err
				l.Log.Error("cron schedule reparse failed; parking definition", "cron_session", def.ID, "err", err)
				return time.Time{}, err
			}
			return sched.Next(now), nil
		})
		if err != nil {
			l.Log.Error("claim due cron definitions", "err", err)
			return
		}
		for _, def := range defs {
			if _, broken := parked[def.ID]; broken {
				continue // parked: the tick is skipped, nothing spawns
			}
			l.dispatchCronDef(ctx, def)
		}
	})
}

// dispatchCronDef evaluates the §9.4 gates + §9.1 concurrency policy
// for one claimed definition and spawns or skips. Gate order: precheck
// URL (zero-cost) → concurrency policy → monthly budget cap → spawn.
func (l *Loop) dispatchCronDef(ctx context.Context, def CronDefRow) {
	// §9.4 precheck gate: GET must return 2xx + non-empty body, else
	// skip the tick without provisioning.
	if def.PrecheckURL != "" && !l.precheckOK(ctx, def.PrecheckURL) {
		l.skipCronTick(ctx, def, cronSkipPrecheck, cronPolicyEvent{Event: "cron_precheck_blocked"})
		return
	}
	_, sessID, sessState, active, err := l.Store.ActiveCronRunSession(ctx, def.ID)
	if err != nil {
		l.Log.Error("cron policy probe", "cron_session", def.ID, "err", err)
		return
	}
	if active {
		switch def.ConcurrencyPolicy {
		case "forbid":
			// §9.1: skip the tick, increment skipped_count, log
			// cron_skipped; the schedule already advanced at claim.
			if err := l.Store.IncrementSkipCount(ctx, def.ID); err != nil {
				l.Log.Warn("skip count bump failed", "cron_session", def.ID, "err", err)
			}
			l.Metrics.CronSkips.Inc()
			l.Log.Info("cron_skipped", "cron_session", def.ID, "name", def.Name, "active_session", sessID, "active_state", sessState)
			return
		case "replace":
			// §9.1: graceful-cancel the previous active run's session
			// (teardown + sync), then spawn.
			if !l.cancelActiveCronSession(ctx, sessID) {
				l.Log.Warn("cron replace aborted (previous run teardown incomplete)", "cron_session", def.ID, "session", sessID)
				return
			}
		case "allow":
			// Always spawn.
		}
	}
	// §9.4 monthly cap: month-to-date combined spend across the cron's
	// runs vs monthly_budget_usd.
	if def.MonthlyBudgetUSD > 0 {
		spend, err := l.monthToDateSpend(ctx, def)
		if err != nil {
			l.Log.Error("cron monthly spend aggregation", "cron_session", def.ID, "err", err)
			return
		}
		if spend > def.MonthlyBudgetUSD {
			l.skipCronTick(ctx, def, cronSkipBudget, cronPolicyEvent{
				Event:            "cron_budget_exceeded",
				MonthToDateUSD:   spend,
				MonthlyBudgetUSD: def.MonthlyBudgetUSD,
			})
			return
		}
	}
	l.spawnCronRun(ctx, def, "scheduled")
}

// Skip reasons recorded on state='skipped' run rows (§9.4).
const (
	cronSkipPrecheck = "precheck"
	cronSkipBudget   = "budget"
)

// skipCronTick records one tick skipped BEFORE spawn: a state='skipped'
// run row with the §9.4 skip_reason (plus its §9.5 summary artifact),
// skipped_count++, the policy webhook event, and the per-cron notify
// push (best-effort; skipped ticks are "not a clean completion" so
// failure_only policies receive them).
func (l *Loop) skipCronTick(ctx context.Context, def CronDefRow, reason string, ev cronPolicyEvent) {
	ev.CronSessionID = def.ID
	if ev.At.IsZero() {
		ev.At = l.now()
	}
	if reason != "" {
		ev.SkipReason = reason
		runID, err := l.Store.InsertSkippedCronRun(ctx, def.ID, reason)
		if err != nil {
			l.Log.Warn("skipped run row insert failed", "cron_session", def.ID, "err", err)
		} else if summary := skippedSummary(reason, runID); summary != nil {
			if err := l.Store.SetCronRunSummary(ctx, runID, summary); err != nil {
				l.Log.Warn("skipped run summary store failed", "cron_session", def.ID, "err", err)
			}
		}
	}
	if err := l.Store.IncrementSkipCount(ctx, def.ID); err != nil {
		l.Log.Warn("skip count bump failed", "cron_session", def.ID, "err", err)
	}
	l.Metrics.CronSkips.Inc()
	l.Log.Info("cron_skipped", "cron_session", def.ID, "name", def.Name, "reason", reason, "month_to_date_usd", ev.MonthToDateUSD)
	l.notifyCronPolicyEvent(ctx, def, ev)
	l.notifyCronRun(ctx, def.ProjectID, def.Name, def.Notify, runSummary{ExitState: "skipped", SkipReason: reason})
}

// precheckOK implements the §9.4 zero-cost gate: GET with a 10s
// timeout; proceed only on a 2xx response with a non-empty body. Any
// error, non-2xx, empty body, or unreadable body blocks the spawn.
func (l *Loop) precheckOK(ctx context.Context, rawURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		l.Log.Warn("cron precheck request build failed", "err", err)
		return false
	}
	resp, err := precheckHTTPClient.Do(req)
	if err != nil {
		l.Log.Info("cron precheck blocked (request failed)", "err", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		l.Log.Info("cron precheck blocked", "status", resp.StatusCode)
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		l.Log.Info("cron precheck blocked (body unreadable)", "err", err)
		return false
	}
	if len(body) == 0 {
		l.Log.Info("cron precheck blocked (empty body)")
		return false
	}
	return true
}

// precheckHTTPClient bounds the §9.4 gate at 10s (tests point it at
// httptest servers).
var precheckHTTPClient = &http.Client{Timeout: 10 * time.Second}

// monthToDateSpend sums the §9.4 month-to-date estimated spend for one
// cron definition's runs: per run, VM elapsed × hourly estimate +
// CostForTokens over the reported usage (the same estimateRunCost
// currency as the per-run guardrail).
func (l *Loop) monthToDateSpend(ctx context.Context, def CronDefRow) (float64, error) {
	now := l.now()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	rows, err := l.Store.MonthToDateSpend(ctx, def.ID, from, now.Add(time.Minute))
	if err != nil {
		return 0, err
	}
	total := 0.0
	for _, row := range rows {
		sess := SessionRow{
			ID:           row.SessionID,
			Template:     row.Template,
			CostEstimate: row.CostEstimate,
			Usage:        row.Usage,
			StartedAt:    row.StartedAt,
			FinishedAt:   row.FinishedAt,
		}
		elapsed := 0 * time.Second
		if sess.StartedAt != nil {
			end := now
			if sess.FinishedAt != nil {
				end = *sess.FinishedAt
			}
			if end.After(*sess.StartedAt) {
				elapsed = end.Sub(*sess.StartedAt)
			}
		}
		total += l.estimateRunCost(ctx, sess, elapsed).TotalUSD
	}
	return total, nil
}

// cancelActiveCronSession gracefully cancels one active cron run's
// session and completes its teardown + sync inline (§9.1 replace).
// false = the session could not be landed (spawn must not proceed).
func (l *Loop) cancelActiveCronSession(ctx context.Context, sessID string) bool {
	ok, err := l.Store.Transition(ctx, sessID, activeStates(), StateCanceled, "replaced by cron run")
	if err != nil {
		l.Log.Error("cron replace cancel", "session", sessID, "err", err)
		return false
	}
	if ok {
		l.Store.AppendEvent(ctx, sessID, "cron_replaced", nil)
		l.Metrics.SessionTransitions.WithLabelValues("*", StateCanceled).Inc()
		if err := l.Store.MirrorCronRun(ctx, sessID, StateCanceled, true); err != nil {
			l.Log.Warn("cron run mirror failed", "session", sessID, "err", err)
		}
	}
	sess, err := l.Store.Get(ctx, sessID)
	if err != nil {
		l.Log.Error("cron replace reload", "session", sessID, "err", err)
		return false
	}
	if terminal(sess.State) || sess.State == StateTearingDown {
		l.completeTeardown(ctx, sess, StateCanceled)
		reloaded, err := l.Store.Get(ctx, sessID)
		if err != nil {
			return false
		}
		return terminal(reloaded.State) // sync/teardown retry keeps it non-terminal
	}
	return false
}

// spawnCronRun implements the §9.1 spawn: linked agent_session created
// from the definition template (cron linkage embedded, §9.1 labels),
// run row + workspace volume per workspace_mode.
func (l *Loop) spawnCronRun(ctx context.Context, def CronDefRow, trigger string) {
	volLoc, err := l.workspaceLocation(ctx, def.ProjectID)
	if err != nil {
		l.Log.Error("cron workspace location", "cron_session", def.ID, "err", err)
		l.Metrics.CronSpawns.WithLabelValues(trigger, "error").Inc()
		return
	}
	var persistentVolume string
	if def.WorkspaceMode == "persistent" {
		// §9.1 persistent: one workspace_volumes row per cron session,
		// reused across runs.
		persistentVolume, err = l.Store.EnsurePersistentVolumeID(ctx, def, volLoc)
		if err != nil {
			l.Log.Error("cron persistent volume", "cron_session", def.ID, "err", err)
			l.Metrics.CronSpawns.WithLabelValues(trigger, "error").Inc()
			return
		}
	}
	runID, sessionID, err := l.Store.SpawnCronRun(ctx, CronSpawn{
		CronSessionID:      def.ID,
		Trigger:            trigger,
		ProjectID:          def.ProjectID,
		WorkspaceMode:      def.WorkspaceMode,
		PersistentVolumeID: persistentVolume,
		VolumeLocation:     volLoc,
		Build: func(runID, sessionID, volumeID string) (template, workspace json.RawMessage, err error) {
			template, err = cronsched.EmbedCronRefs(def.Template, cronsched.CronRefs{
				SessionID: def.ID,
				RunID:     runID,
			})
			if err != nil {
				return nil, nil, err
			}
			binding := workspaceBinding{
				Mode:     def.WorkspaceMode,
				VolumeID: volumeID,
				Location: volLoc,
				CronSess: def.ID,
				CronRun:  runID,
			}
			workspace, err = json.Marshal(binding)
			if err != nil {
				return nil, nil, err
			}
			return template, workspace, nil
		},
	})
	if err != nil {
		l.Log.Error("cron spawn", "cron_session", def.ID, "err", err)
		l.Metrics.CronSpawns.WithLabelValues(trigger, "error").Inc()
		return
	}
	l.Store.AppendEvent(ctx, sessionID, "cron_spawned", map[string]any{
		"cron_session_id":    def.ID,
		"cron_run_id":        runID,
		"name":               def.Name,
		"trigger":            trigger,
		"concurrency_policy": def.ConcurrencyPolicy,
		"workspace_mode":     def.WorkspaceMode,
	})
	l.Metrics.CronSpawns.WithLabelValues(trigger, "ok").Inc()
	l.Metrics.SessionTransitions.WithLabelValues("", StateScheduled).Inc()
	l.Log.Info("cron run spawned", "cron_session", def.ID, "name", def.Name, "run", runID, "session", sessionID, "trigger", trigger)
}

// cronVMLabels extracts the §9.1 cron_session_id/cron_run_id labels
// from a spawned session's template (mirrored onto the provider VM by
// ProvisionPass).
func cronVMLabels(template json.RawMessage) map[string]string {
	refs, ok := cronsched.ParseCronRefs(template)
	if !ok {
		return nil
	}
	return map[string]string{
		"solti_cron_session": refs.SessionID,
		"solti_cron_run":     refs.RunID,
	}
}

// workspaceLocation resolves the project workspace root (§3.3): the
// project's resolved storage location when set, else the
// StorageProvider's EnsureWorkspace. nil json when no Storage is wired
// (volume rows still track the runs; objects are simply absent).
func (l *Loop) workspaceLocation(ctx context.Context, projectID string) (json.RawMessage, error) {
	if l.Storage == nil {
		return nil, nil
	}
	if raw, found, err := l.Store.ProjectStorage(ctx, projectID); err != nil {
		return nil, err
	} else if found {
		return raw, nil
	}
	loc, err := l.Storage.EnsureWorkspace(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("loop: ensure workspace: %w", err)
	}
	raw, err := json.Marshal(map[string]string{"bucket": loc.Bucket, "prefix": loc.Prefix})
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// syncWorkspace is the §7.1 terminal-state sync: the VM uploaded
// chat.jsonl + workspace.tgz during the run via the bundle's presigned
// PUTs; teardown finalizes the volume bookkeeping — ephemeral volumes
// lose their objects and their row (§9.1 "volume deleted after post-run
// sync"), persistent volumes keep their objects with last_session_id
// updated at spawn. Errors keep the session in tearing_down for retry.
func (l *Loop) syncWorkspace(ctx context.Context, sess SessionRow) error {
	if l.Storage == nil {
		return nil
	}
	vol, found, err := l.Store.VolumeByLastSession(ctx, sess.ID)
	if err != nil {
		return err
	}
	if found && vol.Mode == "ephemeral" {
		var pl struct {
			Bucket string `json:"bucket"`
			Prefix string `json:"prefix"`
		}
		_ = json.Unmarshal(vol.Location, &pl)
		if pl.Bucket != "" {
			// Fresh-per-run workspace objects live at
			// {prefix}/{sessionID}/… (DeletePrefix takes the full key
			// prefix). The §9.1 transcript at cron-runs/{runID}/ is
			// outside this prefix and survives.
			if err := l.Storage.DeletePrefix(ctx, storage.Location{Bucket: pl.Bucket}, pl.Prefix+"/"+cronsched.SessionWorkspacePrefix(sess.ID)); err != nil {
				return fmt.Errorf("loop: ephemeral workspace cleanup: %w", err)
			}
		}
		if err := l.Store.DeleteVolume(ctx, vol.ID); err != nil {
			return err
		}
	}
	// The transcript marker lands in the session transcript (§6.2
	// append-only index) for browsing.
	payload := map[string]any{}
	if cc, found, err := l.Store.CronRunBySession(ctx, sess.ID); err == nil && found {
		payload["transcript_key"] = cronsched.CronTranscriptKey(cc.ID)
		payload["cron_run_id"] = cc.ID
	}
	l.Store.AppendEvent(ctx, sess.ID, "workspace_synced", payload)
	return nil
}

// finishCronRun mirrors the terminal state into the run row (§9.2),
// composes + stores the §9.5 summary artifact, maintains the §9.4
// failure_streak/auto-disable, and fires the completion webhook (§9.1)
// plus the per-cron notify push (§9.5) — async with the 1s/10s/60s
// retry backoff, best-effort (at-most-once after a crash; the spec
// prescribes "3 retries, then abandoned").
func (l *Loop) finishCronRun(ctx context.Context, sess SessionRow, terminalState string) {
	// Mirror FIRST (§9.2) so the webhook reads the final run row
	// (started/finished_at set) — the §9.1 payload carries the true
	// duration.
	if err := l.Store.MirrorCronRun(ctx, sess.ID, terminalState, true); err != nil {
		l.Log.Warn("cron run mirror", "session", sess.ID, "err", err)
	}
	cc, found, err := l.Store.CronRunBySession(ctx, sess.ID)
	if err != nil {
		l.Log.Warn("cron run lookup", "session", sess.ID, "err", err)
		return
	}
	if !found {
		return
	}
	// §9.4: the run's estimated cost as the {vm_usd, tokens_usd,
	// total_usd} breakdown (tokens provenance travels alongside).
	elapsed := 0 * time.Second
	if cc.StartedAt != nil {
		end := l.now()
		if cc.FinishedAt != nil {
			end = *cc.FinishedAt
		}
		if end.After(*cc.StartedAt) {
			elapsed = end.Sub(*cc.StartedAt)
		}
	}
	cost := l.estimateRunCost(ctx, sess, elapsed)
	// §9.5 summary artifact on the run row (best-effort: a transcript
	// read hiccup degrades the message, never the run).
	if summary := l.composeCronRunSummary(ctx, cc.ProjectID, sess, cc, terminalState, &cost); summary != nil {
		if err := l.Store.SetCronRunSummary(ctx, cc.ID, summary); err != nil {
			l.Log.Warn("cron run summary store", "run", cc.ID, "err", err)
		}
	}
	// §9.4: consecutive-failure accounting (manual + scheduled runs
	// both count); the auto-disable fires cron_disabled_failures once.
	streak, disabled, err := l.Store.RecordCronRunOutcome(ctx, cc.CronSessionID, terminalState == StateFailed)
	if err != nil {
		l.Log.Warn("cron failure streak update", "cron_session", cc.CronSessionID, "err", err)
	} else if disabled {
		l.Log.Warn("cron disabled after consecutive failures", "cron_session", cc.CronSessionID, "failure_streak", streak)
		l.notifyCronPolicyEvent(ctx, CronDefRow{
			ID: cc.CronSessionID, WebhookURL: cc.WebhookURL, WebhookSecret: cc.WebhookSecret,
		}, cronPolicyEvent{
			Event:         "cron_disabled_failures",
			CronSessionID: cc.CronSessionID,
			FailureStreak: streak,
			At:            l.now(),
		})
		// §9.5: the auto-disable is a terminal push event for the
		// definition's channels (suppressed by notify: off).
		l.notifyCronRun(ctx, cc.ProjectID, cc.CronName, cc.Notify, runSummary{
			ExitState:  "disabled",
			ExitReason: "consecutive_failures",
		})
	}
	if !cc.WebhookConfigured || cc.WebhookURL == "" {
		l.notifyCronRunTerminal(ctx, sess, cc, terminalState, &cost)
		return
	}
	if l.Sealer == nil {
		l.Log.Warn("cron webhook skipped: SOLTI_SECRETS_KEY not configured on the scheduler (secret unsealing unavailable)", "cron_session", cc.CronSessionID, "run", cc.ID)
		l.Metrics.CronWebhooks.WithLabelValues("skipped").Inc()
		l.notifyCronRunTerminal(ctx, sess, cc, terminalState, &cost)
		return
	}
	clear, err := l.Sealer.Open(string(cc.WebhookSecret))
	if err != nil {
		l.Log.Error("cron webhook secret unseal failed", "cron_session", cc.CronSessionID, "run", cc.ID, "err", err)
		l.Metrics.CronWebhooks.WithLabelValues("error").Inc()
		l.notifyCronRunTerminal(ctx, sess, cc, terminalState, &cost)
		return
	}
	event := cronWebhookEvent{
		Event:          "completed",
		CronSessionID:  cc.CronSessionID,
		RunID:          cc.ID,
		AgentSessionID: sess.ID,
		ExitState:      terminalState,
		ExitReason:     exitReasonOf(sess),
		StartedAt:      cc.StartedAt,
		FinishedAt:     cc.FinishedAt,
		CostEstimate:   sess.CostEstimate,
		Cost:           &cost,
	}
	if terminalState != StateCompleted {
		event.Event = "failed"
	}
	if event.StartedAt != nil && event.FinishedAt != nil {
		event.DurationS = event.FinishedAt.Sub(*event.StartedAt).Seconds()
	}
	l.Metrics.CronWebhooks.WithLabelValues("firing").Inc()
	// Async: the tick must not stall on the up-to-71s retry ladder.
	go l.notifyCronWebhook(context.WithoutCancel(ctx), cc.WebhookURL, clear, event)
	// §9.5: the per-cron notify push rides alongside the signed webhook
	// (async too — delivery is best-effort across channels).
	summary := runSummary{
		ExitState:  terminalState,
		ExitReason: exitReasonOf(sess),
		Cost:       &cost,
	}
	if cc.StartedAt != nil && cc.FinishedAt != nil && cc.FinishedAt.After(*cc.StartedAt) {
		summary.DurationS = cc.FinishedAt.Sub(*cc.StartedAt).Seconds()
	}
	go l.notifyCronRun(context.WithoutCancel(ctx), cc.ProjectID, cc.CronName, cc.Notify, summary)
}

// notifyCronRunTerminal is the §9.5 push on the no-signed-webhook
// paths of finishCronRun (synchronous — nothing else is pending).
func (l *Loop) notifyCronRunTerminal(ctx context.Context, sess SessionRow, cc CronRunContext, terminalState string, cost *runCost) {
	summary := runSummary{
		ExitState:  terminalState,
		ExitReason: exitReasonOf(sess),
		Cost:       cost,
	}
	if cc.StartedAt != nil && cc.FinishedAt != nil && cc.FinishedAt.After(*cc.StartedAt) {
		summary.DurationS = cc.FinishedAt.Sub(*cc.StartedAt).Seconds()
	}
	l.notifyCronRun(ctx, cc.ProjectID, cc.CronName, cc.Notify, summary)
}

// activeStates lists every §7.1 non-terminal, non-tearing-down state.
func activeStates() []string {
	return []string{StateScheduled, StateProvisioning, StateBooting, StateRunning, StateIdle, StateTurnRunning}
}
