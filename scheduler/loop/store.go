// Package loop implements the solti-scheduler tick loop (solti-oss spec
// §8): provision / supervise / teardown passes over agent_sessions,
// the 15-minute no-viewer idle kill, and the hourly orphan reaper.
// Cron agent sessions (§9) are a tick pass of their own: due
// definitions are claimed with next_run_at recomputed (§9.2), the
// concurrency policy (forbid/allow/replace) picks spawn or skip, and
// terminal teardowns sync the workspace and fire the completion
// webhook.
//
// Replication semantics: session claiming is atomic (Postgres
// FOR UPDATE SKIP LOCKED, §8) and the optional Redis coordination
// layer (see internal/redisx.Coordination — locks `SET NX PX` +
// cooldowns `SET EX`) guards the non-idempotent transitions
// (provisioning kickoff, teardown) and prevents provision thrash per
// session and per VM size. Without Redis the loop behaves
// single-replica; with Redis, multiple scheduler replicas are safe —
// the DB CAS transitions remain the correctness authority and Redis
// failures degrade to fail-open.
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Session states (§7.1).
const (
	StateScheduled    = "scheduled"
	StateProvisioning = "provisioning"
	StateBooting      = "booting"
	StateRunning      = "running"
	StateIdle         = "idle"
	StateTurnRunning  = "turn_running"
	StateTearingDown  = "tearing_down"
	StateCompleted    = "completed"
	StateFailed       = "failed"
	StateCanceled     = "canceled"
)

// SessionRow is the scheduler's projection of agent_sessions.
type SessionRow struct {
	ID           string
	ProjectID    string
	State        string
	Template     json.RawMessage
	VM           json.RawMessage
	CostEstimate json.RawMessage
	// Usage is the cumulative §7.5 usage snapshot the harness reports on
	// turn boundaries (W12 §9.4 budget enforcement input); nil = none.
	Usage          json.RawMessage
	Error          *string
	DispatchedAt   *time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
	IdleSince      *time.Time
	TimeoutSeconds int
	CreatedAt      time.Time
}

// sessionUsage is the scheduler's projection of agent_sessions.usage
// (the §7.5 usage snapshot posted by the harness on turn boundaries).
type sessionUsage struct {
	Input          int64  `json:"input"`
	Output         int64  `json:"output"`
	CacheRead      int64  `json:"cache_read"`
	CacheWrite     int64  `json:"cache_write"`
	TotalTokens    int64  `json:"total_tokens"`
	Provenance     string `json:"provenance"` // measured | estimated (§7.5, mandatory)
	TurnsCompleted int    `json:"turns_completed"`
}

// ReasonBudgetExceeded is the §9.4 exitReason stored on the session row
// (and surfaced as exitReason in webhooks / exit_reason in the runs API)
// when a run is stopped for exceeding budget_usd.
const ReasonBudgetExceeded = "budget_exceeded"

// VMRefJSON is the shape stored in agent_sessions.vm (§6.2): VMRef +
// size + spot + region/zone + PlacementDecision metadata.
type VMRefJSON struct {
	Provider   string `json:"provider"`
	ProviderID string `json:"provider_id"`
	// MetadataID is the §7.2 binding id (the metadata-server instance id
	// the VM self-reports); empty on single-identifier providers.
	MetadataID string          `json:"metadata_id,omitempty"`
	Zone       string          `json:"zone"`
	Region     string          `json:"region"`
	Size       json.RawMessage `json:"size,omitempty"`
	Spot       bool            `json:"spot"`
	Decision   json.RawMessage `json:"decision,omitempty"`
}

// CronDefRow is the scheduler's projection of cron_agent_sessions (§9.2).
type CronDefRow struct {
	ID                string
	ProjectID         string
	Name              string
	ScheduleCron      string
	ScheduleTZ        string
	Template          json.RawMessage
	ConcurrencyPolicy string // forbid | allow | replace
	WorkspaceMode     string // persistent | ephemeral
	WebhookURL        string // empty = no completion webhook
	// WebhookSecret is the SEALED per-definition secret (§12 sealing;
	// unsealed only at fire time). Empty = no webhook configured.
	WebhookSecret []byte
	// W12 guardrails (§9.2, §9.4): zero values = unset.
	MonthlyBudgetUSD     float64 // calendar-month cap, combined VM+tokens
	DisableAfterFailures int     // consecutive-failure auto-disable (0 = off)
	FailureStreak        int
	PrecheckURL          string // zero-cost GET gate before spawn
	// Notify is the W14 §9.5 push policy: always | failure_only | off
	// (default failure_only).
	Notify       string
	Enabled      bool
	NextRunAt    time.Time
	LastRunAt    *time.Time
	SkippedCount int
}

// CronRunRow is the projection of cron_agent_session_runs.
type CronRunRow struct {
	ID             string
	CronSessionID  string
	AgentSessionID string // set once spawned
	Trigger        string // scheduled | manual
	State          string // mirrors agent_sessions.state
	StartedAt      *time.Time
	FinishedAt     *time.Time
}

// CronRunContext is a run row joined with the fields its lifecycle
// (mirror + webhook + digest, §9.1/§9.5) needs from the definition.
type CronRunContext struct {
	CronRunRow
	ProjectID         string // the definition's project (§9.5 titles/links)
	CronName          string
	WebhookConfigured bool
	WebhookURL        string
	WebhookSecret     []byte // sealed form, §12
	// Notify is the definition's §9.5 push policy.
	Notify string
}

// CronSpendRow is one cron run's month-to-date cost inputs (§9.4
// monthly cap): the linked session's estimated VM cost jsonb, reported
// usage, and template (for model pricing).
type CronSpendRow struct {
	SessionID    string
	StartedAt    *time.Time
	FinishedAt   *time.Time
	CostEstimate json.RawMessage
	Usage        json.RawMessage
	Template     json.RawMessage
}

// VolumeRow is the projection of workspace_volumes bound to a session.
type VolumeRow struct {
	ID       string
	Mode     string // persistent | ephemeral
	Location json.RawMessage
}

// DigestRunRow is one run's contribution to the §9.5 daily project
// digest: identity + outcome + the cost inputs the loop prices in Go.
type DigestRunRow struct {
	RunID         string
	CronSessionID string // empty for manual runs
	CronName      string
	Trigger       string // scheduled | manual
	State         string
	SkipReason    string
	ExitReason    string
	StartedAt     *time.Time
	FinishedAt    *time.Time
	CostEstimate  json.RawMessage
	Usage         json.RawMessage
	Template      json.RawMessage
	Summary       json.RawMessage
	// AgentSessionID links the digest row to the run's session for
	// per-run cost estimation (empty on skipped ticks).
	AgentSessionID string
}

// CronSpawn carries one §9.1 spawn: the run row, the linked session
// and (ephemeral mode) a fresh workspace_volumes row are created in one
// transaction. Build assembles the session's template/workspace once
// the ids exist (the template embeds the §9.1 cron linkage via
// cronsched.EmbedCronRefs; the workspace binds the volume).
type CronSpawn struct {
	CronSessionID string
	Trigger       string // scheduled | manual
	ProjectID     string
	WorkspaceMode string // persistent | ephemeral
	// PersistentVolumeID is the reused workspace_volumes row in
	// persistent mode (empty = ephemeral: the row is created in-tx with
	// VolumeLocation).
	PersistentVolumeID string
	VolumeLocation     json.RawMessage
	Build              func(runID, sessionID, volumeID string) (template, workspace json.RawMessage, err error)
}

// Store is the scheduler's persistence seam (pgx implementation +
// in-memory test double).
type Store interface {
	// ClaimScheduled atomically moves up to limit scheduled sessions to
	// provisioning and returns them (SKIP LOCKED, §8).
	ClaimScheduled(ctx context.Context, limit int) ([]SessionRow, error)
	// ReleaseClaim returns a claimed-but-not-provisioned session (state
	// provisioning, no vm record) to the scheduled queue — used when the
	// §8 Redis cooldown/lock layer says another tick or replica should
	// take it. Returns false when the row moved on in the meantime.
	ReleaseClaim(ctx context.Context, id string) (bool, error)
	// ByState returns sessions in the given states (oldest first).
	ByState(ctx context.Context, states []string, limit int) ([]SessionRow, error)
	// Get loads one session.
	Get(ctx context.Context, id string) (SessionRow, error)
	// UpdateVM sets the vm jsonb.
	UpdateVM(ctx context.Context, id string, vm VMRefJSON) error
	// Transition moves a session from one of fromStates to to; returns
	// false when the row is no longer in a fromState.
	Transition(ctx context.Context, id string, from []string, to string, setErr string) (bool, error)
	// SetIdleSince overwrites idle_since (nil clears).
	SetIdleSince(ctx context.Context, id string, since *time.Time) error
	// SetCostEstimate stores the §11 estimate jsonb.
	SetCostEstimate(ctx context.Context, id string, estimate json.RawMessage) error
	// AppendEvent adds a session_events row (audit trail, §12).
	AppendEvent(ctx context.Context, id, kind string, payload any) error
	// SessionsByVMIDs maps provider VM ids to session rows (reaper).
	SessionsByVMIDs(ctx context.Context, providerIDs []string) (map[string]SessionRow, error)
	// ClearVM nulls the vm jsonb after a CONFIRMED teardown (the VMRef
	// stays in the teardown_complete event payload). Terminal sessions
	// stop rescanning and the reaper no longer maps the (gone) VM.
	ClearVM(ctx context.Context, id string) error

	// --- W12 budget guardrails (§9.4) ---

	// MonthToDateSpend returns one row per cron run created in [from, to)
	// with the cost inputs the loop prices in Go (estimated VM totals
	// from cost_estimate + the reported usage + the template for model
	// lookup). Skipped-tick run rows carry no session and are excluded.
	MonthToDateSpend(ctx context.Context, cronSessionID string, from, to time.Time) ([]CronSpendRow, error)
	// InsertSkippedCronRun records a tick skipped BEFORE spawn (§9.4
	// precheck gate / monthly cap): a run row with state='skipped' and
	// the skip_reason, so the runs API surfaces why nothing spawned.
	// Returns the new run row id (the §9.5 summary lands on it).
	InsertSkippedCronRun(ctx context.Context, cronSessionID, skipReason string) (string, error)
	// RecordCronRunOutcome maintains failure_streak (§9.2): reset on
	// success, incremented on failure; when the streak reaches the
	// definition's disable_after_failures the definition is auto-disabled
	// (enabled=false + disabled_reason='consecutive_failures'). Returns
	// the new streak and whether THIS call flipped the disable.
	RecordCronRunOutcome(ctx context.Context, cronSessionID string, failed bool) (streak int, disabled bool, err error)

	// --- cron agent sessions (§9) ---

	// ProjectStorage returns the resolved projects.storage location
	// jsonb ({bucket,prefix}, §3.3); found=false when unset.
	ProjectStorage(ctx context.Context, projectID string) (json.RawMessage, bool, error)
	// InsertSession inserts an agent_sessions row in the given state.
	InsertSession(ctx context.Context, projectID, state string, template, workspace json.RawMessage) (string, error)
	// ClaimDueCron claims enabled definitions with next_run_at <= now
	// (§9.2 SELECT … FOR UPDATE SKIP LOCKED): the recompute callback
	// produces the NEW next_run_at which is stored at claim time — the
	// advance IS the claim, so concurrent replicas never double-claim a
	// tick. A recompute error (corrupt expression) parks the definition
	// for cronReparseDelay and skips the tick.
	ClaimDueCron(ctx context.Context, limit int, recompute func(def CronDefRow, now time.Time) (time.Time, error)) ([]CronDefRow, error)
	// IncrementSkipCount bumps skipped_count on a skipped definition
	// (§9.1 forbid: "increment skipped_count, log cron_skipped").
	IncrementSkipCount(ctx context.Context, defID string) error
	// ActiveCronRunSession returns the most recent run of the definition
	// whose linked session is still non-terminal (the §9.1 concurrency
	// policy probe — joins live session state, the authority).
	ActiveCronRunSession(ctx context.Context, cronSessionID string) (runID, agentSessionID, sessionState string, found bool, err error)
	// SpawnCronRun implements the §9.1 spawn transaction (see CronSpawn).
	SpawnCronRun(ctx context.Context, spawn CronSpawn) (runID, sessionID string, err error)
	// CronRunBySession resolves a session's cron linkage (run + webhook
	// fields); found=false for plain sessions.
	CronRunBySession(ctx context.Context, agentSessionID string) (CronRunContext, bool, error)
	// MirrorCronRun mirrors a linked session's state into its run row
	// (§9.2 "state mirrors agent_sessions.state"); finished also sets
	// finished_at when not already set.
	MirrorCronRun(ctx context.Context, agentSessionID, state string, finished bool) error
	// VolumeByLastSession finds the workspace_volumes row whose
	// last_session_id points at the session (post-run sync, §9.1).
	VolumeByLastSession(ctx context.Context, sessionID string) (VolumeRow, bool, error)
	// DeleteVolume removes a finalized ephemeral volume row (§9.1:
	// "volume deleted after post-run sync" — the OBJECTS are deleted via
	// the StorageProvider first).
	DeleteVolume(ctx context.Context, id string) error
	// EnsurePersistentVolumeID returns the persistent workspace volume
	// row of one cron definition (§9.1: "one workspace_volumes row per
	// cron session; reused across runs"), creating it when missing. The
	// row is located through the definition's runs → their sessions →
	// last_session_id (the schema has no cron_session_id column).
	EnsurePersistentVolumeID(ctx context.Context, def CronDefRow, location json.RawMessage) (string, error)

	// --- W14 run digests (§9.5) ---

	// SetCronRunSummary stores the §9.5 summary artifact jsonb on a run
	// row (terminal transition or skipped tick).
	SetCronRunSummary(ctx context.Context, runID string, summary json.RawMessage) error
	// ProjectIdentity resolves a project's display name + org id (the
	// §9.5 digest title + dashboard link need both); found=false when
	// the row is gone.
	ProjectIdentity(ctx context.Context, projectID string) (name, orgID string, found bool, err error)
	// DigestRunRows returns one row per project run created in [from, to)
	// (manual + cron) with the fields the daily digest aggregates:
	// state, skip/exit reasons, cost inputs, and the composed summary.
	DigestRunRows(ctx context.Context, projectID string, from, to time.Time) ([]DigestRunRow, error)
	// ClaimDigestDay idempotently claims the daily digest for one
	// project for `day` (§9.5 digest_sent marker): the (project_id, day)
	// INSERT … ON CONFLICT DO NOTHING wins exactly once, so concurrent
	// ticks or replicas never double-send. true = this caller owns the
	// digest for that day.
	ClaimDigestDay(ctx context.Context, projectID string, day time.Time) (bool, error)
	// DigestProjectsWithRuns lists the project ids that had at least one
	// run created in [from, to) — the §9.5 daily digest audience (a
	// project with no runs gets no message).
	DigestProjectsWithRuns(ctx context.Context, from, to time.Time) ([]string, error)
}

// PGStore is the pgx-backed Store.
type PGStore struct{ pool *pgxpool.Pool }

// NewPGStore builds the production store.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool} }

// ClaimScheduled implements Store. Single statement: SELECT … FOR UPDATE
// SKIP LOCKED inside UPDATE … RETURNING keeps concurrent schedulers from
// double-claiming.
func (s *PGStore) ClaimScheduled(ctx context.Context, limit int) ([]SessionRow, error) {
	rows, err := s.pool.Query(ctx, `
		UPDATE agent_sessions
		SET state = 'provisioning', dispatched_at = now()
		WHERE id IN (
			SELECT id FROM agent_sessions
			WHERE state = 'scheduled'
			ORDER BY created_at, id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, project_id, state, template, vm, cost_estimate, usage, error,
		          dispatched_at, started_at, finished_at, idle_since,
		          COALESCE((template->>'timeout_seconds')::int, 3600), created_at
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRows(rows)
}

// ReleaseClaim implements Store: the claim is only reversible while the
// session is still provisioning with no vm record (a concurrent
// supervisor may have already failed or advanced it).
func (s *PGStore) ReleaseClaim(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_sessions
		SET state = 'scheduled', dispatched_at = NULL
		WHERE id = $1 AND state = 'provisioning' AND vm IS NULL
	`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ByState implements Store.
func (s *PGStore) ByState(ctx context.Context, states []string, limit int) ([]SessionRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, state, template, vm, cost_estimate, usage, error,
		       dispatched_at, started_at, finished_at, idle_since,
		       COALESCE((template->>'timeout_seconds')::int, 3600), created_at
		FROM agent_sessions
		WHERE state = ANY($1)
		ORDER BY created_at, id
		LIMIT $2
	`, states, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRows(rows)
}

func scanRows(rows pgx.Rows) ([]SessionRow, error) {
	out := []SessionRow{}
	for rows.Next() {
		var r SessionRow
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.State, &r.Template, &r.VM, &r.CostEstimate, &r.Usage, &r.Error,
			&r.DispatchedAt, &r.StartedAt, &r.FinishedAt, &r.IdleSince, &r.TimeoutSeconds, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get implements Store.
func (s *PGStore) Get(ctx context.Context, id string) (SessionRow, error) {
	var r SessionRow
	err := s.pool.QueryRow(ctx, `
		SELECT id, project_id, state, template, vm, cost_estimate, usage, error,
		       dispatched_at, started_at, finished_at, idle_since,
		       COALESCE((template->>'timeout_seconds')::int, 3600), created_at
		FROM agent_sessions WHERE id = $1
	`, id).Scan(&r.ID, &r.ProjectID, &r.State, &r.Template, &r.VM, &r.CostEstimate, &r.Usage, &r.Error,
		&r.DispatchedAt, &r.StartedAt, &r.FinishedAt, &r.IdleSince, &r.TimeoutSeconds, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionRow{}, ErrNotFound
	}
	return r, err
}

// ErrNotFound marks a missing session row.
var ErrNotFound = errors.New("loop: session not found")

// UpdateVM implements Store.
func (s *PGStore) UpdateVM(ctx context.Context, id string, vm VMRefJSON) error {
	raw, err := json.Marshal(vm)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE agent_sessions SET vm = $2 WHERE id = $1`, id, raw)
	return err
}

// Transition implements Store.
func (s *PGStore) Transition(ctx context.Context, id string, from []string, to string, setErr string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_sessions
		SET state = $2,
		    error = NULLIF($3, ''),
		    finished_at = CASE WHEN $2 IN ('completed','failed','canceled') THEN now() ELSE finished_at END
		WHERE id = $1 AND state = ANY($4)
	`, id, to, setErr, from)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// SetIdleSince implements Store.
func (s *PGStore) SetIdleSince(ctx context.Context, id string, since *time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET idle_since = $2 WHERE id = $1`, id, since)
	return err
}

// SetCostEstimate implements Store.
func (s *PGStore) SetCostEstimate(ctx context.Context, id string, estimate json.RawMessage) error {
	_, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET cost_estimate = $2 WHERE id = $1`, id, estimate)
	return err
}

// AppendEvent implements Store.
func (s *PGStore) AppendEvent(ctx context.Context, id, kind string, payload any) error {
	var raw []byte
	if payload != nil {
		raw, _ = json.Marshal(payload)
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO session_events (session_id, kind, payload) VALUES ($1, $2, $3)`, id, kind, raw)
	return err
}

// SessionsByVMIDs implements Store.
func (s *PGStore) SessionsByVMIDs(ctx context.Context, providerIDs []string) (map[string]SessionRow, error) {
	out := map[string]SessionRow{}
	if len(providerIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, state, template, vm, cost_estimate, usage, error,
		       dispatched_at, started_at, finished_at, idle_since,
		       COALESCE((template->>'timeout_seconds')::int, 3600), created_at
		FROM agent_sessions
		WHERE vm->>'provider_id' = ANY($1)
	`, providerIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r SessionRow
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.State, &r.Template, &r.VM, &r.CostEstimate, &r.Usage, &r.Error,
			&r.DispatchedAt, &r.StartedAt, &r.FinishedAt, &r.IdleSince, &r.TimeoutSeconds, &r.CreatedAt); err != nil {
			return nil, err
		}
		var vm VMRefJSON
		_ = json.Unmarshal(r.VM, &vm)
		out[vm.ProviderID] = r
	}
	return out, rows.Err()
}

// terminal returns true for §7.1 terminal states.
func terminal(state string) bool {
	switch state {
	case StateCompleted, StateFailed, StateCanceled:
		return true
	}
	return false
}

// shortSessionName builds the provider VM name for a session: the
// provider id doubles as the provisioning record for §7.2 token binding.
func shortSessionName(sessionID string) string {
	const max = 63 // GCP/AWS/Azure name limit
	name := "solti-s-" + sessionID
	if len(name) > max {
		name = name[:max]
	}
	name = sanitizeVMName(name)
	return name
}

// sanitizeVMName lowercases and strips characters providers reject.
func sanitizeVMName(name string) string {
	out := make([]rune, 0, len(name))
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			out = append(out, r)
		case r >= 'A' && r <= 'Z':
			out = append(out, r+'a'-'A')
		default:
			out = append(out, '-')
		}
	}
	return string(out)
}

// ClearVM implements Store.
func (s *PGStore) ClearVM(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET vm = NULL WHERE id = $1`, id)
	return err
}

// --- cron agent sessions (§9) ---

// cronDefCols is the shared column list of the cron definition
// projection (order matches scanCronDef).
const cronDefCols = `id, project_id, name, schedule_cron, schedule_tz, template,
	concurrency_policy, workspace_mode, COALESCE(webhook_url, ''),
	COALESCE(webhook_secret, ''::bytea),
	COALESCE(monthly_budget_usd, 0), COALESCE(disable_after_failures, 0),
	failure_streak, COALESCE(precheck_url, ''),
	COALESCE(notify, 'failure_only'),
	enabled, next_run_at, last_run_at, skipped_count`

func scanCronDef(row pgx.Row) (CronDefRow, error) {
	var d CronDefRow
	err := row.Scan(&d.ID, &d.ProjectID, &d.Name, &d.ScheduleCron, &d.ScheduleTZ, &d.Template,
		&d.ConcurrencyPolicy, &d.WorkspaceMode, &d.WebhookURL, &d.WebhookSecret,
		&d.MonthlyBudgetUSD, &d.DisableAfterFailures, &d.FailureStreak, &d.PrecheckURL,
		&d.Notify,
		&d.Enabled, &d.NextRunAt, &d.LastRunAt, &d.SkippedCount)
	return d, err
}

// ProjectStorage implements Store.
func (s *PGStore) ProjectStorage(ctx context.Context, projectID string) (json.RawMessage, bool, error) {
	var raw json.RawMessage
	err := s.pool.QueryRow(ctx, `SELECT storage FROM projects WHERE id = $1`, projectID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false, nil
	}
	return raw, true, nil
}

// InsertSession implements Store.
func (s *PGStore) InsertSession(ctx context.Context, projectID, state string, template, workspace json.RawMessage) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO agent_sessions (project_id, state, template, workspace)
		VALUES ($1, $2, $3, $4) RETURNING id
	`, projectID, state, template, workspace).Scan(&id)
	return id, err
}

// ClaimDueCron implements Store: one transaction holds the §9.2
// SELECT … FOR UPDATE SKIP LOCKED while the Go-side cron expression is
// evaluated; storing the recomputed next_run_at releases the claim.
func (s *PGStore) ClaimDueCron(ctx context.Context, limit int, recompute func(def CronDefRow, now time.Time) (time.Time, error)) ([]CronDefRow, error) {
	now := time.Now()
	rx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rx.Rollback(ctx) }()
	rows, err := rx.Query(ctx, `
		SELECT `+cronDefCols+`
		FROM cron_agent_sessions
		WHERE enabled AND next_run_at <= $1
		ORDER BY next_run_at, id
		LIMIT $2
		FOR UPDATE SKIP LOCKED
	`, now, limit)
	if err != nil {
		return nil, err
	}
	defs := []CronDefRow{}
	for rows.Next() {
		d, err := scanCronDef(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		defs = append(defs, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, d := range defs {
		next, err := recompute(d, now)
		if err != nil || next.IsZero() || !next.After(now) {
			// §9.2 recompute must always advance; a broken expression
			// parks the definition (skipping ticks) instead of spinning.
			next = now.Add(cronReparseDelay)
		}
		if _, err := rx.Exec(ctx, `
			UPDATE cron_agent_sessions
			SET next_run_at = $2, last_run_at = now(), updated_at = now()
			WHERE id = $1
		`, d.ID, next); err != nil {
			return nil, err
		}
	}
	if err := rx.Commit(ctx); err != nil {
		return nil, err
	}
	return defs, nil
}

// IncrementSkipCount implements Store.
func (s *PGStore) IncrementSkipCount(ctx context.Context, defID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE cron_agent_sessions SET skipped_count = skipped_count + 1, updated_at = now()
		WHERE id = $1
	`, defID)
	return err
}

// ActiveCronRunSession implements Store: the newest run whose linked
// session has not reached a §7.1 terminal state.
func (s *PGStore) ActiveCronRunSession(ctx context.Context, cronSessionID string) (string, string, string, bool, error) {
	var runID, sessID, state string
	err := s.pool.QueryRow(ctx, `
		SELECT r.id, r.agent_session_id, s.state
		FROM cron_agent_session_runs r
		JOIN agent_sessions s ON s.id = r.agent_session_id
		WHERE r.cron_session_id = $1
		  AND s.state NOT IN ('completed','failed','canceled')
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT 1
	`, cronSessionID).Scan(&runID, &sessID, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	return runID, sessID, state, true, nil
}

// SpawnCronRun implements Store (see CronSpawn for the transaction
// shape): run row → ephemeral volume row → linked session → back-fill
// the linkage, all in one tx.
func (s *PGStore) SpawnCronRun(ctx context.Context, spawn CronSpawn) (string, string, error) {
	rx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = rx.Rollback(ctx) }()
	var runID string
	if err := rx.QueryRow(ctx, `
		INSERT INTO cron_agent_session_runs (cron_session_id, trigger, state, started_at)
		VALUES ($1, $2, 'scheduled', now()) RETURNING id
	`, spawn.CronSessionID, spawn.Trigger).Scan(&runID); err != nil {
		return "", "", err
	}
	volumeID := spawn.PersistentVolumeID
	if spawn.WorkspaceMode != "persistent" || volumeID == "" {
		// §9.1 ephemeral: a fresh volume row per run (deleted after the
		// post-run sync); persistent rows are created by the caller.
		if err := rx.QueryRow(ctx, `
			INSERT INTO workspace_volumes (project_id, mode, location)
			VALUES ($1, 'ephemeral', $2) RETURNING id
		`, spawn.ProjectID, spawn.VolumeLocation).Scan(&volumeID); err != nil {
			return "", "", err
		}
	}
	// Placeholder shapes first (the build callback needs both ids);
	// the rebuilt values land before commit.
	var sessionID string
	if err := rx.QueryRow(ctx, `
		INSERT INTO agent_sessions (project_id, state, template, workspace)
		VALUES ($1, 'scheduled', '{}', '{}') RETURNING id
	`, spawn.ProjectID).Scan(&sessionID); err != nil {
		return "", "", err
	}
	if _, err := rx.Exec(ctx, `
		UPDATE cron_agent_session_runs SET agent_session_id = $2 WHERE id = $1
	`, runID, sessionID); err != nil {
		return "", "", err
	}
	if _, err := rx.Exec(ctx, `
		UPDATE workspace_volumes SET last_session_id = $2 WHERE id = $1
	`, volumeID, sessionID); err != nil {
		return "", "", err
	}
	template, workspace, err := spawn.Build(runID, sessionID, volumeID)
	if err != nil {
		return "", "", err
	}
	if _, err := rx.Exec(ctx, `
		UPDATE agent_sessions SET template = $2, workspace = $3 WHERE id = $1
	`, sessionID, template, workspace); err != nil {
		return "", "", err
	}
	if err := rx.Commit(ctx); err != nil {
		return "", "", err
	}
	return runID, sessionID, nil
}

// CronRunBySession implements Store.
func (s *PGStore) CronRunBySession(ctx context.Context, agentSessionID string) (CronRunContext, bool, error) {
	var cc CronRunContext
	err := s.pool.QueryRow(ctx, `
		SELECT r.id, r.cron_session_id, COALESCE(r.agent_session_id::text, ''), r.trigger, r.state,
		       r.started_at, r.finished_at,
		       d.project_id::text, d.name,
		       d.webhook_url IS NOT NULL, COALESCE(d.webhook_url, ''), COALESCE(d.webhook_secret, ''::bytea),
		       COALESCE(d.notify, 'failure_only')
		FROM cron_agent_session_runs r
		JOIN cron_agent_sessions d ON d.id = r.cron_session_id
		WHERE r.agent_session_id = $1
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT 1
	`, agentSessionID).Scan(&cc.ID, &cc.CronSessionID, &cc.AgentSessionID, &cc.Trigger, &cc.State,
		&cc.StartedAt, &cc.FinishedAt, &cc.ProjectID, &cc.CronName,
		&cc.WebhookConfigured, &cc.WebhookURL, &cc.WebhookSecret, &cc.Notify)
	if errors.Is(err, pgx.ErrNoRows) {
		return CronRunContext{}, false, nil
	}
	if err != nil {
		return CronRunContext{}, false, err
	}
	return cc, true, nil
}

// MirrorCronRun implements Store.
func (s *PGStore) MirrorCronRun(ctx context.Context, agentSessionID, state string, finished bool) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE cron_agent_session_runs
		SET state = $2,
		    finished_at = CASE WHEN $3 AND finished_at IS NULL THEN now() ELSE finished_at END
		WHERE agent_session_id = $1
	`, agentSessionID, state, finished)
	return err
}

// VolumeByLastSession implements Store.
func (s *PGStore) VolumeByLastSession(ctx context.Context, sessionID string) (VolumeRow, bool, error) {
	var v VolumeRow
	err := s.pool.QueryRow(ctx, `
		SELECT id, mode, COALESCE(location, 'null'::jsonb)
		FROM workspace_volumes WHERE last_session_id = $1
	`, sessionID).Scan(&v.ID, &v.Mode, &v.Location)
	if errors.Is(err, pgx.ErrNoRows) {
		return VolumeRow{}, false, nil
	}
	if err != nil {
		return VolumeRow{}, false, err
	}
	return v, true, nil
}

// DeleteVolume implements Store.
func (s *PGStore) DeleteVolume(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM workspace_volumes WHERE id = $1`, id)
	return err
}

// EnsurePersistentVolumeID implements Store (see interface doc): the
// definition's persistent volume is found through its runs' sessions.
func (s *PGStore) EnsurePersistentVolumeID(ctx context.Context, def CronDefRow, location json.RawMessage) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		SELECT v.id
		FROM workspace_volumes v
		JOIN agent_sessions s ON s.id = v.last_session_id
		JOIN cron_agent_session_runs r ON r.agent_session_id = s.id
		WHERE v.mode = 'persistent' AND r.cron_session_id = $1
		ORDER BY v.created_at, v.id
		LIMIT 1
	`, def.ID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO workspace_volumes (project_id, mode, location)
		VALUES ($1, 'persistent', $2) RETURNING id
	`, def.ProjectID, location).Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

// --- W12 budget guardrails (§9.4) ---

// MonthToDateSpend implements Store: one row per cron run created in
// [from, to) with its cost inputs (skipped-tick rows carry no session).
func (s *PGStore) MonthToDateSpend(ctx context.Context, cronSessionID string, from, to time.Time) ([]CronSpendRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT s.id, s.started_at, s.finished_at,
		       COALESCE(s.cost_estimate, 'null'::jsonb),
		       COALESCE(s.usage, 'null'::jsonb), s.template
		FROM cron_agent_session_runs r
		JOIN agent_sessions s ON s.id = r.agent_session_id
		WHERE r.cron_session_id = $1
		  AND r.created_at >= $2 AND r.created_at < $3
		ORDER BY r.created_at, r.id
	`, cronSessionID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CronSpendRow{}
	for rows.Next() {
		var r CronSpendRow
		if err := rows.Scan(&r.SessionID, &r.StartedAt, &r.FinishedAt,
			&r.CostEstimate, &r.Usage, &r.Template); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// InsertSkippedCronRun implements Store: a run row with state='skipped'
// carries the §9.4 skip_reason for the runs API; the §9.5 summary lands
// on the returned row.
func (s *PGStore) InsertSkippedCronRun(ctx context.Context, cronSessionID, skipReason string) (string, error) {
	var runID string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO cron_agent_session_runs (cron_session_id, trigger, state, skip_reason, started_at, finished_at)
		VALUES ($1, 'scheduled', 'skipped', $2, now(), now()) RETURNING id
	`, cronSessionID, skipReason).Scan(&runID)
	return runID, err
}

// RecordCronRunOutcome implements Store: failure_streak reset/increment
// plus the disable_after_failures auto-disable (CAS on enabled so a
// disable fires exactly once — §9.4).
func (s *PGStore) RecordCronRunOutcome(ctx context.Context, cronSessionID string, failed bool) (int, bool, error) {
	if !failed {
		var streak int
		err := s.pool.QueryRow(ctx, `
			UPDATE cron_agent_sessions SET failure_streak = 0, updated_at = now()
			WHERE id = $1 RETURNING failure_streak
		`, cronSessionID).Scan(&streak)
		return streak, false, err
	}
	var streak, disableAfter int
	var enabled bool
	err := s.pool.QueryRow(ctx, `
		UPDATE cron_agent_sessions SET failure_streak = failure_streak + 1, updated_at = now()
		WHERE id = $1
		RETURNING failure_streak, COALESCE(disable_after_failures, 0), enabled
	`, cronSessionID).Scan(&streak, &disableAfter, &enabled)
	if err != nil {
		return 0, false, err
	}
	if disableAfter < 1 || streak < disableAfter || !enabled {
		return streak, false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE cron_agent_sessions
		SET enabled = false, disabled_reason = 'consecutive_failures', updated_at = now()
		WHERE id = $1 AND enabled
	`, cronSessionID)
	if err != nil {
		return streak, false, err
	}
	return streak, tag.RowsAffected() > 0, nil
}

// --- W14 run digests (§9.5) ---

// SetCronRunSummary implements Store.
func (s *PGStore) SetCronRunSummary(ctx context.Context, runID string, summary json.RawMessage) error {
	_, err := s.pool.Exec(ctx, `UPDATE cron_agent_session_runs SET summary = $2 WHERE id = $1`, runID, summary)
	return err
}

// ProjectIdentity implements Store.
func (s *PGStore) ProjectIdentity(ctx context.Context, projectID string) (string, string, bool, error) {
	var name, orgID string
	err := s.pool.QueryRow(ctx, `SELECT name, org_id::text FROM projects WHERE id = $1`, projectID).Scan(&name, &orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return name, orgID, true, nil
}

// DigestRunRows implements Store: one row per run created in [from, to)
// — cron skipped ticks (no linked session) UNION ALL real sessions
// (manual runs carry no cron linkage) — the §9.5 daily digest inputs.
func (s *PGStore) DigestRunRows(ctx context.Context, projectID string, from, to time.Time) ([]DigestRunRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT r.id::text AS run_id, COALESCE(r.cron_session_id::text, '') AS cron_session_id,
		       COALESCE(d.name, '') AS cron_name,
		       r.trigger, r.state, COALESCE(r.skip_reason, '') AS skip_reason, '' AS exit_reason,
		       r.started_at, r.finished_at,
		       'null'::jsonb, 'null'::jsonb, '{}'::jsonb,
		       COALESCE(r.summary, 'null'::jsonb) AS summary, '' AS agent_session_id
		FROM cron_agent_session_runs r
		JOIN cron_agent_sessions d ON d.id = r.cron_session_id
		WHERE d.project_id = $1 AND r.state = 'skipped'
		  AND r.created_at >= $2 AND r.created_at < $3
		UNION ALL
		SELECT s.id::text, COALESCE(r.cron_session_id::text, ''), COALESCE(d.name, ''),
		       COALESCE(r.trigger, 'manual'), s.state, COALESCE(r.skip_reason, ''), COALESCE(s.error, ''),
		       s.started_at, s.finished_at,
		       COALESCE(s.cost_estimate, 'null'::jsonb), COALESCE(s.usage, 'null'::jsonb), s.template,
		       COALESCE(r.summary, 'null'::jsonb), s.id::text
		FROM agent_sessions s
		LEFT JOIN cron_agent_session_runs r ON r.agent_session_id = s.id
		LEFT JOIN cron_agent_sessions d ON d.id = r.cron_session_id
		WHERE s.project_id = $1 AND s.created_at >= $2 AND s.created_at < $3
		ORDER BY started_at NULLS LAST, run_id
	`, projectID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DigestRunRow{}
	for rows.Next() {
		var r DigestRunRow
		if err := rows.Scan(&r.RunID, &r.CronSessionID, &r.CronName, &r.Trigger, &r.State,
			&r.SkipReason, &r.ExitReason, &r.StartedAt, &r.FinishedAt,
			&r.CostEstimate, &r.Usage, &r.Template, &r.Summary, &r.AgentSessionID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimDigestDay implements Store: the (project_id, day) pair is the
// §9.5 digest_sent marker — INSERT … ON CONFLICT DO NOTHING wins once.
func (s *PGStore) ClaimDigestDay(ctx context.Context, projectID string, day time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO project_digests (project_id, day) VALUES ($1, $2)
		ON CONFLICT (project_id, day) DO NOTHING
	`, projectID, day)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// DigestProjectsWithRuns implements Store: the distinct projects with
// runs (cron skipped ticks or sessions) created in the window.
func (s *PGStore) DigestProjectsWithRuns(ctx context.Context, from, to time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT d.project_id::text
		FROM cron_agent_session_runs r
		JOIN cron_agent_sessions d ON d.id = r.cron_session_id
		WHERE r.created_at >= $1 AND r.created_at < $2
		UNION
		SELECT DISTINCT s.project_id::text
		FROM agent_sessions s
		WHERE s.created_at >= $1 AND s.created_at < $2
		ORDER BY 1
	`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
