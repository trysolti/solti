package server

// Cron agent session resources (solti-oss spec §9.3) under /v1,
// guarded by requireAuth (JWT user or sk_ key, §4) + project scoping:
// CRUD, pause/resume (enabled), manual trigger, run listing and
// transcript browsing. The scheduler (§9.2) owns spawn/skip/replace
// (CronPass) and terminal sync/webhooks; these endpoints only create
// and mutate definitions and the manual-run spawn.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/internal/cost"
	"github.com/solti-oss/solti/internal/cronsched"
	"github.com/solti-oss/solti/internal/provider/storage"
)

// Cron concurrency policies + workspace modes (§9.2).
const (
	CronPolicyForbid    = "forbid"
	CronPolicyAllow     = "allow"
	CronPolicyReplace   = "replace"
	WorkspaceEphemeral  = "ephemeral"
	WorkspacePersistent = "persistent"
)

// cronSessionJSON is the definition response shape. webhook_secret is
// returned exactly once at creation (never again, never in lists).
// The W12 guardrail fields (§9.2, §9.4) are absent when unset;
// disabled_reason is set only when the scheduler auto-disabled the
// definition.
type cronSessionJSON struct {
	ID                   string          `json:"id"`
	ProjectID            string          `json:"project_id"`
	Name                 string          `json:"name"`
	ScheduleCron         string          `json:"schedule_cron"`
	ScheduleTZ           string          `json:"schedule_tz"`
	Template             json.RawMessage `json:"template"`
	ConcurrencyPolicy    string          `json:"concurrency_policy"`
	WorkspaceMode        string          `json:"workspace_mode"`
	WebhookURL           string          `json:"webhook_url,omitempty"`
	MonthlyBudgetUSD     *float64        `json:"monthly_budget_usd,omitempty"`
	DisableAfterFailures *int            `json:"disable_after_failures,omitempty"`
	FailureStreak        int             `json:"failure_streak"`
	PrecheckURL          string          `json:"precheck_url,omitempty"`
	DisabledReason       string          `json:"disabled_reason,omitempty"`
	// Notify is the §9.5 push policy; always present (the DB default
	// failure_only fills it).
	Notify       string     `json:"notify"`
	Enabled      bool       `json:"enabled"`
	NextRunAt    time.Time  `json:"next_run_at"`
	LastRunAt    *time.Time `json:"last_run_at,omitempty"`
	SkippedCount int        `json:"skipped_count"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    *time.Time `json:"updated_at,omitempty"`
}

// cronCreateRequest mirrors §9.3: schedule + tz + session template +
// policies + optional completion webhook + W12 guardrails (§9.4).
type cronCreateRequest struct {
	Name                 string               `json:"name"`
	ScheduleCron         string               `json:"schedule_cron"`
	ScheduleTZ           string               `json:"schedule_tz"`
	Template             agentSessionTemplate `json:"template"`
	ConcurrencyPolicy    string               `json:"concurrency_policy"`
	WorkspaceMode        string               `json:"workspace_mode"`
	WebhookURL           string               `json:"webhook_url"`
	MonthlyBudgetUSD     *float64             `json:"monthly_budget_usd"`
	DisableAfterFailures *int                 `json:"disable_after_failures"`
	PrecheckURL          string               `json:"precheck_url"`
	// Notify is the §9.5 push policy; empty = the failure_only default.
	Notify string `json:"notify"`
}

// cronUpdateRequest carries PATCH-able fields; nil = unchanged (§9.3:
// template/schedule/policy/enabled/webhook + W12 guardrails). Re-enabling
// (enabled=true) clears disabled_reason. The W12 guardrail fields use
// jsonOptional: absent = unchanged, explicit JSON null = clear (§9.3
// null-clearing), a value = set.
type cronUpdateRequest struct {
	ScheduleCron         *string               `json:"schedule_cron"`
	ScheduleTZ           *string               `json:"schedule_tz"`
	Template             *agentSessionTemplate `json:"template"`
	ConcurrencyPolicy    *string               `json:"concurrency_policy"`
	WorkspaceMode        *string               `json:"workspace_mode"`
	WebhookURL           *string               `json:"webhook_url"` // "" clears
	Enabled              *bool                 `json:"enabled"`
	MonthlyBudgetUSD     jsonOptional[float64] `json:"monthly_budget_usd"`
	DisableAfterFailures jsonOptional[int]     `json:"disable_after_failures"`
	PrecheckURL          jsonOptional[string]  `json:"precheck_url"` // null or "" clears
	Notify               *string               `json:"notify"`
}

// jsonOptional distinguishes a PATCH field's three states (§9.3
// null-clearing for the W12 guardrails): absent (Present=false,
// unchanged), explicit JSON null (Null=true, clear), and a value (set).
type jsonOptional[T any] struct {
	Present bool
	Null    bool
	Value   T
}

func (o *jsonOptional[T]) UnmarshalJSON(b []byte) error {
	o.Present = true
	if string(b) == "null" {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}

// clearableValue renders the PATCH three-state as (present, value):
// present=true with a nil value writes NULL (explicit null); present
// with a value writes it; absent keeps the CASE's ELSE branch.
func clearableValue[T any](o jsonOptional[T]) (bool, any) {
	if !o.Present {
		return false, nil
	}
	if o.Null {
		return true, nil
	}
	return true, o.Value
}

// cronRunJSON is the run row + the live linked-session state (the
// authoritative probe, §9.2 "state mirrors agent_sessions.state") + the
// W12 guardrail surfaces: skip_reason on skipped ticks and exit_reason
// (the linked session's error, e.g. budget_exceeded, §9.4) on finished
// runs.
type cronRunJSON struct {
	ID                string `json:"id"`
	CronSessionID     string `json:"cron_session_id"`
	AgentSessionID    string `json:"agent_session_id,omitempty"`
	Trigger           string `json:"trigger"`
	State             string `json:"state"`
	AgentSessionState string `json:"agent_session_state,omitempty"`
	SkipReason        string `json:"skip_reason,omitempty"`
	ExitReason        string `json:"exit_reason,omitempty"`
	// CredentialRefs is the linked session's §7.6 broker audit (runs
	// inherit via agent_sessions; names/digests only, never values).
	CredentialRefs json.RawMessage `json:"credential_refs,omitempty"`
	// Summary is the §9.5 run digest artifact (last assistant message,
	// exit state/reason, duration, cost breakdown, links); present once
	// the scheduler landed the run.
	Summary    json.RawMessage `json:"summary,omitempty"`
	StartedAt  *time.Time      `json:"started_at,omitempty"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

const cronDefCols = `id, project_id, name, schedule_cron, schedule_tz, template,
	concurrency_policy, workspace_mode, COALESCE(webhook_url, ''),
	monthly_budget_usd, disable_after_failures, failure_streak,
	COALESCE(precheck_url, ''), COALESCE(disabled_reason, ''),
	COALESCE(notify, 'failure_only'),
	enabled, next_run_at, last_run_at, skipped_count, created_at, updated_at`

func scanCronJSON(row pgx.Row) (cronSessionJSON, error) {
	var c cronSessionJSON
	var updatedAt pgtype.Timestamptz
	err := row.Scan(&c.ID, &c.ProjectID, &c.Name, &c.ScheduleCron, &c.ScheduleTZ, &c.Template,
		&c.ConcurrencyPolicy, &c.WorkspaceMode, &c.WebhookURL,
		&c.MonthlyBudgetUSD, &c.DisableAfterFailures, &c.FailureStreak,
		&c.PrecheckURL, &c.DisabledReason, &c.Notify,
		&c.Enabled, &c.NextRunAt, &c.LastRunAt, &c.SkippedCount, &c.CreatedAt, &updatedAt)
	if err == nil && updatedAt.Valid {
		t := updatedAt.Time
		c.UpdatedAt = &t
	}
	return c, err
}

// validateCronSchedule parses expr in tz (§9.3: "cron expr must parse
// in schedule_tz"); the parsed schedule also produces the first
// next_run_at at creation.
func validateCronSchedule(expr, tz string) (*cronsched.Schedule, error) {
	return cronsched.Parse(expr, tz)
}

// validateCronPolicies applies the §9.3 static rules: policy/mode
// enums and the replace+ephemeral rejection.
func validateCronPolicies(policy, workspaceMode string) error {
	switch policy {
	case CronPolicyForbid, CronPolicyAllow, CronPolicyReplace:
	default:
		return errors.New("concurrency_policy must be forbid|allow|replace")
	}
	switch workspaceMode {
	case WorkspaceEphemeral, WorkspacePersistent:
	default:
		return errors.New("workspace_mode must be ephemeral|persistent")
	}
	if policy == CronPolicyReplace && workspaceMode == WorkspaceEphemeral {
		return errors.New("concurrency_policy=replace requires workspace_mode=persistent (replacing mid-turn with a fresh workspace has no defined semantics)")
	}
	return nil
}

// validateCronWebhookURL checks the optional webhook URL (http/https).
func validateCronWebhookURL(raw string) error {
	if raw == "" {
		return nil
	}
	_, err := parseHTTPSTextURL(raw)
	if err != nil {
		return errors.New("webhook_url must be an http(s) URL")
	}
	return nil
}

// validateCronPrecheckURL checks the optional §9.4 precheck gate URL.
func validateCronPrecheckURL(raw string) error {
	if raw == "" {
		return nil
	}
	_, err := parseHTTPSTextURL(raw)
	if err != nil {
		return errors.New("precheck_url must be an http(s) URL")
	}
	return nil
}

// validNotify reports whether v is a §9.5 notify policy value.
func validNotify(v string) bool {
	switch v {
	case "always", "failure_only", "off":
		return true
	}
	return false
}

// effectiveNotify maps an omitted notify to the §9.5 default.
func effectiveNotify(v string) string {
	if v == "" {
		return "failure_only"
	}
	return v
}

// parseHTTPSTextURL validates one http(s) URL string.
func parseHTTPSTextURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("not an http(s) URL")
	}
	return u, nil
}

// validateCronGuardrails applies the §9.3 W12 rules: monthly_budget_usd
// > 0 when set; disable_after_failures >= 1 when set.
func validateCronGuardrails(monthlyBudget *float64, disableAfter *int) error {
	if monthlyBudget != nil && *monthlyBudget <= 0 {
		return errors.New("monthly_budget_usd must be > 0 when set")
	}
	if disableAfter != nil && *disableAfter < 1 {
		return errors.New("disable_after_failures must be >= 1 when set")
	}
	return nil
}

// handleCreateCronSession implements POST .../cron-agent-sessions (§9.3).
// The per-definition webhook secret is generated here, returned ONCE,
// and stored §12-sealed (HMAC signing needs the clear value at fire
// time — the scheduler unseals; plaintext never rests).
func (s *Server) handleCreateCronSession(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	var req cronCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("name is required"))
		return
	}
	if req.ScheduleCron == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("schedule_cron is required"))
		return
	}
	if req.ScheduleTZ == "" {
		req.ScheduleTZ = "UTC"
	}
	sched, err := validateCronSchedule(req.ScheduleCron, req.ScheduleTZ)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}
	if req.ConcurrencyPolicy == "" {
		req.ConcurrencyPolicy = CronPolicyForbid
	}
	if req.WorkspaceMode == "" {
		req.WorkspaceMode = WorkspaceEphemeral
	}
	if req.Notify != "" && !validNotify(req.Notify) {
		writeJSON(w, http.StatusBadRequest, errJSON("notify must be always|failure_only|off"))
		return
	}
	if err := validateCronPolicies(req.ConcurrencyPolicy, req.WorkspaceMode); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}
	if err := validateCronWebhookURL(req.WebhookURL); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}
	if err := validateCronPrecheckURL(req.PrecheckURL); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}
	if err := validateCronGuardrails(req.MonthlyBudgetUSD, req.DisableAfterFailures); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}
	if req.Template.Prompt == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("template.prompt is required"))
		return
	}
	if msg := validateTemplateBudget(req.Template); msg != "" {
		writeJSON(w, http.StatusBadRequest, errJSON(msg))
		return
	}
	// §7.6 reference validation: every ${secrets.NAME} must exist in
	// the project registry before the definition is accepted.
	if status, msg := s.validateSecretRefs(r.Context(), projectID, req.Template.Env); status != 0 {
		writeJSON(w, status, errJSON(msg))
		return
	}
	if req.Template.TimeoutSeconds == 0 {
		req.Template.TimeoutSeconds = defaultSessionTimeout
	}
	if req.Template.TimeoutSeconds < minSessionTimeout || req.Template.TimeoutSeconds > maxSessionTimeout {
		writeJSON(w, http.StatusBadRequest, errJSON("template.timeout_seconds must be within [60, 86400]"))
		return
	}
	if s.Sealer == nil {
		writeJSON(w, http.StatusServiceUnavailable, errJSON("secret sealing unavailable (SOLTI_SECRETS_KEY unset)"))
		return
	}
	stored, err := sealTemplate(r.Context(), s.Sealer, req.Template)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("template sealing failed"))
		return
	}
	var secretClear string
	var secretSealed []byte
	if req.WebhookURL != "" {
		secretClear, err = auth.MintWebhookSecret()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("webhook secret generation failed"))
			return
		}
		sealed, err := s.Sealer.Seal([]byte(secretClear))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("webhook secret sealing failed"))
			return
		}
		secretSealed = []byte(sealed)
	}
	var defID string
	err = s.pool.QueryRow(r.Context(), `
		INSERT INTO cron_agent_sessions
			(project_id, name, schedule_cron, schedule_tz, template,
			 concurrency_policy, workspace_mode, webhook_url, webhook_secret,
			 monthly_budget_usd, disable_after_failures, precheck_url, notify, next_run_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9,
			$10, $11, NULLIF($12, ''), COALESCE(NULLIF($13, ''), 'failure_only'), $14)
		RETURNING id
	`, projectID, req.Name, req.ScheduleCron, req.ScheduleTZ, stored,
		req.ConcurrencyPolicy, req.WorkspaceMode, req.WebhookURL, secretSealed,
		req.MonthlyBudgetUSD, req.DisableAfterFailures, req.PrecheckURL, req.Notify,
		sched.Next(time.Now())).Scan(&defID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			writeJSON(w, http.StatusConflict, errJSON("a cron session with this name already exists in the project"))
			return
		}
		slog.ErrorContext(r.Context(), "cron session create failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session create failed"))
		return
	}
	out := cronSessionJSON{
		ID:                   defID,
		ProjectID:            projectID,
		Name:                 req.Name,
		ScheduleCron:         req.ScheduleCron,
		ScheduleTZ:           req.ScheduleTZ,
		Template:             stored,
		ConcurrencyPolicy:    req.ConcurrencyPolicy,
		WorkspaceMode:        req.WorkspaceMode,
		WebhookURL:           req.WebhookURL,
		MonthlyBudgetUSD:     req.MonthlyBudgetUSD,
		DisableAfterFailures: req.DisableAfterFailures,
		PrecheckURL:          req.PrecheckURL,
		Notify:               effectiveNotify(req.Notify),
		Enabled:              true,
		NextRunAt:            sched.Next(time.Now()),
		CreatedAt:            time.Now(),
	}
	// The secret is shown exactly once (§9.2 secret hygiene).
	resp := map[string]any{}
	raw, _ := json.Marshal(out)
	_ = json.Unmarshal(raw, &resp)
	if secretClear != "" {
		resp["webhook_secret"] = secretClear
	}
	writeJSON(w, http.StatusCreated, resp)
}

// handleListCronSessions implements GET .../cron-agent-sessions.
func (s *Server) handleListCronSessions(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT `+cronDefCols+`
		FROM cron_agent_sessions WHERE project_id = $1
		ORDER BY created_at DESC, id LIMIT 100
	`, projectID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session list failed"))
		return
	}
	defer rows.Close()
	out := []cronSessionJSON{}
	for rows.Next() {
		c, err := scanCronJSON(rows)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("cron session scan failed"))
			return
		}
		out = append(out, c)
	}
	writeJSON(w, http.StatusOK, out)
}

// loadCronDef fetches one definition scoped to the project; 404-safe.
func (s *Server) loadCronDef(ctx contextT, projectID, cronID string) (cronSessionJSON, error) {
	return scanCronJSON(s.pool.QueryRow(ctx, `
		SELECT `+cronDefCols+`
		FROM cron_agent_sessions WHERE id = $1 AND project_id = $2
	`, cronID, projectID))
}

// handleGetCronSession implements GET .../cron-agent-sessions/{id}.
func (s *Server) handleGetCronSession(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	def, err := s.loadCronDef(r.Context(), projectID, r.PathValue("cronID"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("cron session not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session read failed"))
		return
	}
	writeJSON(w, http.StatusOK, def)
}

// cronSpendJSON is the §9.3 spend aggregate: one calendar-month window
// (UTC start) over the definition's runs. budget_usd is null when no
// monthly cap is configured; month_to_date_usd uses the §9.4 breakdown.
type cronSpendJSON struct {
	MonthStart     time.Time    `json:"month_start"`
	BudgetUSD      *float64     `json:"budget_usd"`
	MonthToDateUSD cost.RunCost `json:"month_to_date_usd"`
	RunsCount      int          `json:"runs_count"`
	SkippedCount   int          `json:"skipped_count"`
}

// handleGetCronSessionSpend implements GET .../cron-agent-sessions/{id}/spend
// (§9.3): the definition's month-to-date spend over the SAME UTC
// calendar-month window the §9.4 monthly-cap check uses, aggregated by
// the SHARED internal/cost math (not a reimplementation), plus the
// window's spawned-run and skipped-tick counts. Skipped ticks carry no
// session and contribute nothing to the spend.
func (s *Server) handleGetCronSessionSpend(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	def, err := s.loadCronDef(r.Context(), projectID, r.PathValue("cronID"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("cron session not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session read failed"))
		return
	}
	now := time.Now()
	from := cost.MonthStartUTC(now)
	to := now.Add(time.Minute)

	// One spend row per run with a linked session in the window (the
	// §9.4 cap-check inputs; skipped-tick rows have no session).
	rows, err := s.pool.Query(r.Context(), `
		SELECT s.started_at, s.finished_at,
		       COALESCE(s.cost_estimate, 'null'::jsonb),
		       COALESCE(s.usage, 'null'::jsonb), s.template
		FROM cron_agent_session_runs r
		JOIN agent_sessions s ON s.id = r.agent_session_id
		WHERE r.cron_session_id = $1
		  AND r.created_at >= $2 AND r.created_at < $3
		ORDER BY r.created_at, r.id
	`, def.ID, from, to)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron spend read failed"))
		return
	}
	defer rows.Close()
	spendRows := []cost.SpendRow{}
	for rows.Next() {
		var row cost.SpendRow
		if err := rows.Scan(&row.StartedAt, &row.FinishedAt, &row.CostEstimate, &row.Usage, &row.Template); err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("cron spend scan failed"))
			return
		}
		spendRows = append(spendRows, row)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron spend read failed"))
		return
	}

	var runsCount, skippedCount int
	if err := s.pool.QueryRow(r.Context(), `
		SELECT COUNT(*) FILTER (WHERE agent_session_id IS NOT NULL),
		       COUNT(*) FILTER (WHERE state = 'skipped')
		FROM cron_agent_session_runs
		WHERE cron_session_id = $1 AND created_at >= $2 AND created_at < $3
	`, def.ID, from, to).Scan(&runsCount, &skippedCount); err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron spend counts failed"))
		return
	}
	writeJSON(w, http.StatusOK, cronSpendJSON{
		MonthStart:     from,
		BudgetUSD:      def.MonthlyBudgetUSD,
		MonthToDateUSD: cost.MonthSpend(r.Context(), s.Cost, spendRows, now),
		RunsCount:      runsCount,
		SkippedCount:   skippedCount,
	})
}

// handlePatchCronSession implements PATCH .../cron-agent-sessions/{id}
// (§9.3): template/schedule/policy/enabled/webhook. Schedule or tz
// changes recompute next_run_at; template changes are re-sealed; the
// effective policy/mode pair is re-validated (replace+ephemeral).
func (s *Server) handlePatchCronSession(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	def, err := s.loadCronDef(r.Context(), projectID, r.PathValue("cronID"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("cron session not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session read failed"))
		return
	}
	var req cronUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}

	// Effective values after the patch.
	scheduleCron := def.ScheduleCron
	if req.ScheduleCron != nil {
		scheduleCron = *req.ScheduleCron
	}
	scheduleTZ := def.ScheduleTZ
	if req.ScheduleTZ != nil {
		scheduleTZ = *req.ScheduleTZ
	}
	policy := def.ConcurrencyPolicy
	if req.ConcurrencyPolicy != nil {
		policy = *req.ConcurrencyPolicy
	}
	mode := def.WorkspaceMode
	if req.WorkspaceMode != nil {
		mode = *req.WorkspaceMode
	}
	scheduleChanged := req.ScheduleCron != nil || req.ScheduleTZ != nil
	var sched *cronsched.Schedule
	if scheduleChanged {
		sched, err = validateCronSchedule(scheduleCron, scheduleTZ)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
			return
		}
	}
	if err := validateCronPolicies(policy, mode); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}
	webhookURL := def.WebhookURL
	if req.WebhookURL != nil {
		webhookURL = *req.WebhookURL
		if err := validateCronWebhookURL(webhookURL); err != nil {
			writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
			return
		}
	}
	precheckURL := def.PrecheckURL
	if req.PrecheckURL.Present {
		if req.PrecheckURL.Null {
			precheckURL = "" // §9.3 null-clear
		} else {
			precheckURL = req.PrecheckURL.Value
		}
		if err := validateCronPrecheckURL(precheckURL); err != nil {
			writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
			return
		}
	}
	if req.Notify != nil {
		if !validNotify(*req.Notify) {
			writeJSON(w, http.StatusBadRequest, errJSON("notify must be always|failure_only|off"))
			return
		}
	}
	// §9.3 null-clear: only a present VALUE validates (a value sets;
	// explicit null clears; absent is not re-validated).
	var setMonthlyBudget *float64
	var setDisableAfter *int
	if req.MonthlyBudgetUSD.Present && !req.MonthlyBudgetUSD.Null {
		v := req.MonthlyBudgetUSD.Value
		setMonthlyBudget = &v
	}
	if req.DisableAfterFailures.Present && !req.DisableAfterFailures.Null {
		v := req.DisableAfterFailures.Value
		setDisableAfter = &v
	}
	if err := validateCronGuardrails(setMonthlyBudget, setDisableAfter); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}

	// Template re-seal (also enforces the §9.3 timeout + budget bounds).
	template := def.Template
	if req.Template != nil {
		tpl := *req.Template
		if tpl.TimeoutSeconds == 0 {
			tpl.TimeoutSeconds = defaultSessionTimeout
		}
		if tpl.TimeoutSeconds < minSessionTimeout || tpl.TimeoutSeconds > maxSessionTimeout {
			writeJSON(w, http.StatusBadRequest, errJSON("template.timeout_seconds must be within [60, 86400]"))
			return
		}
		if msg := validateTemplateBudget(tpl); msg != "" {
			writeJSON(w, http.StatusBadRequest, errJSON(msg))
			return
		}
		// §7.6 reference validation on the new template.
		if status, msg := s.validateSecretRefs(r.Context(), projectID, tpl.Env); status != 0 {
			writeJSON(w, status, errJSON(msg))
			return
		}
		if s.Sealer == nil {
			writeJSON(w, http.StatusServiceUnavailable, errJSON("secret sealing unavailable (SOLTI_SECRETS_KEY unset)"))
			return
		}
		template, err = sealTemplate(r.Context(), s.Sealer, tpl)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("template sealing failed"))
			return
		}
	}

	// Webhook secret lifecycle: adding a URL generates a NEW secret
	// (returned once); clearing the URL drops the stored secret.
	nextRunAt := any(nil)
	if sched != nil {
		nextRunAt = sched.Next(time.Now())
	}
	var newSecretClear string
	var newSecretSealed []byte
	if req.WebhookURL != nil && webhookURL != "" && def.WebhookURL == "" {
		if s.Sealer == nil {
			writeJSON(w, http.StatusServiceUnavailable, errJSON("secret sealing unavailable (SOLTI_SECRETS_KEY unset)"))
			return
		}
		newSecretClear, err = auth.MintWebhookSecret()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("webhook secret generation failed"))
			return
		}
		sealed, err := s.Sealer.Seal([]byte(newSecretClear))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("webhook secret sealing failed"))
			return
		}
		newSecretSealed = []byte(sealed)
	}

	monthlyPresent, monthlyValue := clearableValue(req.MonthlyBudgetUSD)
	disablePresent, disableValue := clearableValue(req.DisableAfterFailures)
	precheckPresent, precheckValue := clearableValue(req.PrecheckURL)
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE cron_agent_sessions SET
			schedule_cron = $3, schedule_tz = $4,
			template = $5,
			concurrency_policy = $6, workspace_mode = $7,
			webhook_url = NULLIF($8, ''),
			webhook_secret = COALESCE($9, CASE WHEN $8 = '' THEN NULL ELSE webhook_secret END),
			next_run_at = CASE WHEN $10 THEN $11 ELSE next_run_at END,
			enabled = COALESCE($12, enabled),
			monthly_budget_usd = CASE WHEN $13 THEN $14 ELSE monthly_budget_usd END,
			disable_after_failures = CASE WHEN $15 THEN $16 ELSE disable_after_failures END,
			precheck_url = CASE WHEN $17 THEN NULLIF($18, '') ELSE precheck_url END,
			disabled_reason = CASE WHEN $19 THEN NULL ELSE disabled_reason END,
			notify = COALESCE($20, notify),
			updated_at = now()
		WHERE id = $1 AND project_id = $2
	`, def.ID, projectID, scheduleCron, scheduleTZ, template,
		policy, mode, webhookURL, newSecretSealed, scheduleChanged, nextRunAt, req.Enabled,
		monthlyPresent, monthlyValue, disablePresent, disableValue, precheckPresent, precheckValue,
		req.Enabled != nil && *req.Enabled, req.Notify)
	if err != nil || tag.RowsAffected() == 0 {
		slog.ErrorContext(r.Context(), "cron session patch failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session patch failed"))
		return
	}
	def, err = s.loadCronDef(r.Context(), projectID, def.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session reload failed"))
		return
	}
	resp := map[string]any{}
	raw, _ := json.Marshal(def)
	_ = json.Unmarshal(raw, &resp)
	if newSecretClear != "" {
		resp["webhook_secret"] = newSecretClear
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleDeleteCronSession implements DELETE .../cron-agent-sessions/{id}
// (§9.3): "disables; active runs torn down" — enabled=false and the
// active runs' linked sessions land canceled; the scheduler's supervise
// pass completes their VM teardown + sync.
func (s *Server) handleDeleteCronSession(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	def, err := s.loadCronDef(r.Context(), projectID, r.PathValue("cronID"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("cron session not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session read failed"))
		return
	}
	if _, err := s.pool.Exec(r.Context(), `
		UPDATE cron_agent_sessions SET enabled = false, updated_at = now()
		WHERE id = $1 AND project_id = $2
	`, def.ID, projectID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session disable failed"))
		return
	}
	// Active runs → canceled (scheduler completes teardown + sync), with
	// per-session transcript events.
	var canceledIDs []string
	rows, err := s.pool.Query(r.Context(), `
		UPDATE agent_sessions SET state = 'canceled', finished_at = now()
		WHERE id IN (
			SELECT r.agent_session_id
			FROM cron_agent_session_runs r
			JOIN agent_sessions s ON s.id = r.agent_session_id
			WHERE r.cron_session_id = $1
			  AND s.state NOT IN ('completed','failed','canceled')
		) RETURNING id
	`, def.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("active run cancel failed"))
		return
	}
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			writeJSON(w, http.StatusInternalServerError, errJSON("active run cancel scan failed"))
			return
		}
		canceledIDs = append(canceledIDs, sid)
	}
	rows.Close()
	for _, sid := range canceledIDs {
		s.appendEvent(r.Context(), sid, "cron_canceled", map[string]any{"cron_session_id": def.ID, "reason": "definition deleted"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": def.ID, "enabled": false, "canceled_runs": len(canceledIDs)})
}

// handleTriggerCronSession implements POST .../{id}/trigger (§9.3):
// manual run (trigger='manual'). The §9.1 concurrency policy applies:
// forbid + active run → 409; replace + active run → the old session
// lands canceled (the scheduler completes its teardown) and a fresh run
// spawns; allow → always spawns. Disabled definitions still honor an
// explicit manual trigger.
func (s *Server) handleTriggerCronSession(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	def, err := s.loadCronDef(r.Context(), projectID, r.PathValue("cronID"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("cron session not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session read failed"))
		return
	}
	// §9.1 policy probe (live session state is the authority).
	var activeSessID string
	err = s.pool.QueryRow(r.Context(), `
		SELECT r.agent_session_id
		FROM cron_agent_session_runs r
		JOIN agent_sessions s ON s.id = r.agent_session_id
		WHERE r.cron_session_id = $1
		  AND s.state NOT IN ('completed','failed','canceled')
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT 1
	`, def.ID).Scan(&activeSessID)
	active := !errors.Is(err, pgx.ErrNoRows)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusInternalServerError, errJSON("trigger policy probe failed"))
		return
	}
	if active {
		switch def.ConcurrencyPolicy {
		case CronPolicyForbid:
			writeJSON(w, http.StatusConflict, errJSON("a previous run is still active (concurrency_policy=forbid)"))
			return
		case CronPolicyReplace:
			tag, err := s.pool.Exec(r.Context(), `
				UPDATE agent_sessions SET state = 'canceled', finished_at = now()
				WHERE id = $1 AND state NOT IN ('completed','failed','canceled')
			`, activeSessID)
			if err != nil || tag.RowsAffected() == 0 {
				writeJSON(w, http.StatusConflict, errJSON("active run could not be replaced"))
				return
			}
			s.appendEvent(r.Context(), activeSessID, "cron_replaced", map[string]any{"cron_session_id": def.ID, "trigger": "manual"})
		case CronPolicyAllow:
			// Always spawn.
		}
	}
	if s.Sealer == nil {
		writeJSON(w, http.StatusServiceUnavailable, errJSON("secret sealing unavailable (SOLTI_SECRETS_KEY unset)"))
		return
	}
	runID, sessionID, err := s.spawnCronRunTx(r.Context(), def, "manual")
	if err != nil {
		slog.ErrorContext(r.Context(), "cron manual spawn failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errJSON("cron run spawn failed"))
		return
	}
	s.Metrics.SessionTransitions.WithLabelValues("", "scheduled").Inc()
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run_id":           runID,
		"agent_session_id": sessionID,
		"trigger":          "manual",
		"state":            "scheduled",
	})
}

// spawnCronRunTx is the API-side §9.1 spawn (one transaction): run row
// (started_at now) → ephemeral workspace volume → linked session with
// the cron linkage embedded in the template copy → linkage back-fill.
// The scheduler's SpawnCronRun is the scheduled-trigger twin.
func (s *Server) spawnCronRunTx(ctx contextT, def cronSessionJSON, trigger string) (runID, sessionID string, err error) {
	volLoc, err := s.workspaceLocation(ctx, def.ProjectID)
	if err != nil {
		return "", "", err
	}
	var persistentVolume string
	if def.WorkspaceMode == WorkspacePersistent {
		// §9.1 persistent: one workspace_volumes row per cron session,
		// located through the definition's runs' sessions.
		err = s.pool.QueryRow(ctx, `
			SELECT v.id
			FROM workspace_volumes v
			JOIN agent_sessions s ON s.id = v.last_session_id
			JOIN cron_agent_session_runs r ON r.agent_session_id = s.id
			WHERE v.mode = 'persistent' AND r.cron_session_id = $1
			ORDER BY v.created_at, v.id LIMIT 1
		`, def.ID).Scan(&persistentVolume)
		if errors.Is(err, pgx.ErrNoRows) {
			err = s.pool.QueryRow(ctx, `
				INSERT INTO workspace_volumes (project_id, mode, location)
				VALUES ($1, 'persistent', $2) RETURNING id
			`, def.ProjectID, volLoc).Scan(&persistentVolume)
		}
		if err != nil {
			return "", "", err
		}
	}
	rx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = rx.Rollback(ctx) }()
	if err := rx.QueryRow(ctx, `
		INSERT INTO cron_agent_session_runs (cron_session_id, trigger, state, started_at)
		VALUES ($1, $2, 'scheduled', now()) RETURNING id
	`, def.ID, trigger).Scan(&runID); err != nil {
		return "", "", err
	}
	volumeID := persistentVolume
	if volumeID == "" {
		if err := rx.QueryRow(ctx, `
			INSERT INTO workspace_volumes (project_id, mode, location)
			VALUES ($1, 'ephemeral', $2) RETURNING id
		`, def.ProjectID, volLoc).Scan(&volumeID); err != nil {
			return "", "", err
		}
	}
	var sessionID0 string
	if err := rx.QueryRow(ctx, `
		INSERT INTO agent_sessions (project_id, state, template, workspace)
		VALUES ($1, 'scheduled', '{}', '{}') RETURNING id
	`, def.ProjectID).Scan(&sessionID0); err != nil {
		return "", "", err
	}
	template, err := cronsched.EmbedCronRefs(def.Template, cronsched.CronRefs{SessionID: def.ID, RunID: runID})
	if err != nil {
		return "", "", err
	}
	workspace, err := json.Marshal(map[string]any{
		"mode": def.WorkspaceMode, "volume_id": volumeID,
		"location": volLoc, "cron_session_id": def.ID, "cron_run_id": runID,
	})
	if err != nil {
		return "", "", err
	}
	if _, err := rx.Exec(ctx, `UPDATE agent_sessions SET template = $2, workspace = $3 WHERE id = $1`, sessionID0, template, workspace); err != nil {
		return "", "", err
	}
	if _, err := rx.Exec(ctx, `UPDATE cron_agent_session_runs SET agent_session_id = $2 WHERE id = $1`, runID, sessionID0); err != nil {
		return "", "", err
	}
	if _, err := rx.Exec(ctx, `UPDATE workspace_volumes SET last_session_id = $2 WHERE id = $1`, volumeID, sessionID0); err != nil {
		return "", "", err
	}
	if _, err := rx.Exec(ctx, `
		INSERT INTO session_events (session_id, kind, payload)
		VALUES ($1, 'cron_spawned', $2)
	`, sessionID0, mustJSON(map[string]any{
		"cron_session_id": def.ID, "cron_run_id": runID, "name": def.Name,
		"trigger": trigger, "concurrency_policy": def.ConcurrencyPolicy, "workspace_mode": def.WorkspaceMode,
	})); err != nil {
		return "", "", err
	}
	if err := rx.Commit(ctx); err != nil {
		return "", "", err
	}
	return runID, sessionID0, nil
}

// workspaceLocation resolves the project workspace root (§3.3): the
// project's resolved storage location when set, else EnsureWorkspace.
func (s *Server) workspaceLocation(ctx contextT, projectID string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := s.pool.QueryRow(ctx, `SELECT storage FROM projects WHERE id = $1`, projectID).Scan(&raw)
	if err == nil && len(raw) > 0 && string(raw) != "null" {
		return raw, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if s.Storage == nil {
		return nil, nil
	}
	loc, err := s.Storage.EnsureWorkspace(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"bucket": loc.Bucket, "prefix": loc.Prefix})
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

// --- runs + transcript (§9.3) ---

const cronRunCols = `r.id, r.cron_session_id, COALESCE(r.agent_session_id::text, ''), r.trigger, r.state,
	COALESCE(s.state, ''), COALESCE(r.skip_reason, ''), COALESCE(s.error, ''),
	COALESCE(s.credential_refs::text, ''), COALESCE(r.summary::text, ''),
	r.started_at, r.finished_at, r.created_at`

func scanCronRun(row pgx.Row) (cronRunJSON, error) {
	var run cronRunJSON
	var credRefs []byte
	var summary []byte
	err := row.Scan(&run.ID, &run.CronSessionID, &run.AgentSessionID, &run.Trigger, &run.State,
		&run.AgentSessionState, &run.SkipReason, &run.ExitReason, &credRefs, &summary,
		&run.StartedAt, &run.FinishedAt, &run.CreatedAt)
	if len(credRefs) > 0 {
		run.CredentialRefs = credRefs
	}
	if len(summary) > 0 {
		run.Summary = summary
	}
	return run, err
}

// handleListCronRuns implements GET .../{id}/runs.
func (s *Server) handleListCronRuns(w http.ResponseWriter, r *http.Request) {
	s.listOrGetCronRun(w, r, false)
}

// handleGetCronRun implements GET .../{id}/runs/{runId}.
func (s *Server) handleGetCronRun(w http.ResponseWriter, r *http.Request) {
	s.listOrGetCronRun(w, r, true)
}

func (s *Server) listOrGetCronRun(w http.ResponseWriter, r *http.Request, single bool) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	def, err := s.loadCronDef(r.Context(), projectID, r.PathValue("cronID"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("cron session not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron session read failed"))
		return
	}
	q := `
		SELECT ` + cronRunCols + `
		FROM cron_agent_session_runs r
		LEFT JOIN agent_sessions s ON s.id = r.agent_session_id
		WHERE r.cron_session_id = $1`
	args := []any{def.ID}
	if single {
		q += ` AND r.id = $2`
		args = append(args, r.PathValue("runID"))
	} else {
		q += ` ORDER BY r.created_at DESC, r.id DESC LIMIT 100`
	}
	rows, err := s.pool.Query(r.Context(), q, args...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron runs query failed"))
		return
	}
	defer rows.Close()
	out := []cronRunJSON{}
	for rows.Next() {
		run, err := scanCronRun(rows)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("cron run scan failed"))
			return
		}
		out = append(out, run)
	}
	if single {
		if len(out) == 0 {
			writeJSON(w, http.StatusNotFound, errJSON("cron run not found"))
			return
		}
		writeJSON(w, http.StatusOK, out[0])
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCronRunTranscript implements GET .../{id}/runs/{runId}/transcript
// (§9.3): 302 → presigned chat.jsonl (§9.1 transcript layout,
// {workspace}/cron-runs/{runId}/chat.jsonl — outside the per-run
// workspace prefix, so ephemeral cleanup never deletes a transcript).
func (s *Server) handleCronRunTranscript(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	var runID string
	err = s.pool.QueryRow(r.Context(), `
		SELECT r.id
		FROM cron_agent_session_runs r
		JOIN cron_agent_sessions d ON d.id = r.cron_session_id
		WHERE r.id = $1 AND d.project_id = $2
	`, r.PathValue("runID"), projectID).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("cron run not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cron run read failed"))
		return
	}
	if s.Storage == nil {
		writeJSON(w, http.StatusServiceUnavailable, errJSON("no storage provider configured; transcript browsing unavailable"))
		return
	}
	loc, err := s.workspaceLocation(r.Context(), projectID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("workspace location failed"))
		return
	}
	var pl struct {
		Bucket string `json:"bucket"`
		Prefix string `json:"prefix"`
	}
	if err := json.Unmarshal(loc, &pl); err != nil || pl.Bucket == "" {
		writeJSON(w, http.StatusServiceUnavailable, errJSON("project workspace location unresolved"))
		return
	}
	stLoc := storage.Location{Bucket: pl.Bucket, Prefix: pl.Prefix}
	key := stLoc.Prefix + "/" + cronsched.CronTranscriptKey(runID)
	presigned, err := s.Storage.PresignGet(r.Context(), stLoc, key, workspacePresignTTL)
	if err != nil {
		slog.ErrorContext(r.Context(), "transcript presign failed", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, errJSON("transcript presigning unavailable"))
		return
	}
	http.Redirect(w, r, presigned, http.StatusFound)
}
