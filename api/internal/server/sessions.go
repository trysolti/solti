package server

// Agent-session resource endpoints (solti-oss spec §7.1) under /v1,
// guarded by requireAuth (JWT user or sk_ key, §4/§9.3 pattern). The
// scheduler (§8) picks up `scheduled` sessions; VM lifecycle state lives
// in agent_sessions.vm.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/solti-oss/solti/internal/broker"
	"github.com/solti-oss/solti/internal/secretsbox"
)

// agentSessionTemplate mirrors the §6.2 template jsonb contract:
// prompt, system_prompt, model_provider, model, image, entrypoint, args,
// env, vm, timeout_seconds, budget_usd, tier. entrypoint/args (W11,
// §6.3) are docker-style overrides: users adapt the INVOCATION, not the
// image. budget_usd (W12, §6.3/§9.4) is the per-run combined VM+token
// spend cap, enforced at turn boundaries; applies to manual + cron
// runs. tier (§7.5 contract ladder, W16) opts into the tier-2
// interactive chat server; default auto keeps tier 0/1 stdio.
type agentSessionTemplate struct {
	Prompt         string            `json:"prompt"`
	SystemPrompt   string            `json:"system_prompt,omitempty"`
	ModelProvider  string            `json:"model_provider,omitempty"`
	Model          string            `json:"model,omitempty"`
	Image          string            `json:"image,omitempty"`      // container image for the session
	Entrypoint     []string          `json:"entrypoint,omitempty"` // docker ENTRYPOINT override (§6.3, W11)
	Args           []string          `json:"args,omitempty"`       // docker CMD appended after entrypoint (§6.3, W11)
	VM             *templateVM       `json:"vm,omitempty"`         // optional VM shape hint
	Env            map[string]string `json:"env,omitempty"`        // sealed at rest (§12)
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	BudgetUSD      float64           `json:"budget_usd,omitempty"` // per-run VM+token cap (§9.4); 0 = unset
	Tier           string            `json:"tier,omitempty"`       // §7.5: "" / auto | interactive (tier 2)
}

// templateVM is the optional VM shape hint inside the template.
type templateVM struct {
	Family   string `json:"family,omitempty"` // e.g. e2-standard-2
	GPUType  string `json:"gpu_type,omitempty"`
	GPUCount int    `json:"gpu_count,omitempty"`
}

// defaultSessionTimeout (§9.3 bounds apply: [60, 86400]).
const (
	defaultSessionTimeout = 3600
	minSessionTimeout     = 60
	maxSessionTimeout     = 86400
)

// Session json response shape.
type agentSessionJSON struct {
	ID           string          `json:"id"`
	ProjectID    string          `json:"project_id"`
	State        string          `json:"state"`
	Template     json.RawMessage `json:"template"`
	VM           json.RawMessage `json:"vm,omitempty"`
	CostEstimate json.RawMessage `json:"cost_estimate,omitempty"`
	// CredentialRefs is the §7.6 broker audit (names, versions, value
	// digests, mint scopes — never secret material).
	CredentialRefs json.RawMessage `json:"credential_refs,omitempty"`
	Error          string          `json:"error,omitempty"`
	DispatchedAt   *time.Time      `json:"dispatched_at,omitempty"`
	StartedAt      *time.Time      `json:"started_at,omitempty"`
	FinishedAt     *time.Time      `json:"finished_at,omitempty"`
	IdleSince      *time.Time      `json:"idle_since,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// resolveProjectScope resolves {orgID}/{projectID} path values (uuid or
// slug) and enforces caller access: JWT callers need an org_members row;
// sk_ keys must carry the matching org (and project when scoped).
func (s *Server) resolveProjectScope(ctx contextT, id Identity, orgRef, projectRef string) (orgID, projectID string, status int, err error) {
	if err := s.pool.QueryRow(ctx, `
		SELECT id FROM orgs WHERE id::text = $1 OR slug = $1
	`, orgRef).Scan(&orgID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", http.StatusNotFound, errors.New("org not found")
		}
		return "", "", http.StatusInternalServerError, err
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT id FROM projects WHERE org_id = $1 AND (id::text = $2 OR slug = $2)
	`, orgID, projectRef).Scan(&projectID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", http.StatusNotFound, errors.New("project not found")
		}
		return "", "", http.StatusInternalServerError, err
	}
	if id.IsAPIKey() {
		if id.OrgID != orgID {
			return "", "", http.StatusForbidden, errors.New("api key not scoped to this org")
		}
		if id.ProjectID != "" && id.ProjectID != projectID {
			return "", "", http.StatusForbidden, errors.New("api key not scoped to this project")
		}
		return orgID, projectID, 0, nil
	}
	var role string
	if err := s.pool.QueryRow(ctx, `
		SELECT role FROM org_members WHERE org_id = $1 AND user_id = $2
	`, orgID, id.UserID).Scan(&role); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", http.StatusForbidden, errors.New("not a member of this org")
		}
		return "", "", http.StatusInternalServerError, err
	}
	return orgID, projectID, 0, nil
}

// handleCreateAgentSession implements POST .../agent-sessions (§7.1):
// validates the template, seals env values at rest (§12), inserts the
// row in state `scheduled`, and appends the created event.
func (s *Server) handleCreateAgentSession(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	orgID, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	var tpl agentSessionTemplate
	if err := json.NewDecoder(r.Body).Decode(&tpl); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	if tpl.Prompt == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("template.prompt is required"))
		return
	}
	if msg := validateInvocationOverride(tpl); msg != "" {
		writeJSON(w, http.StatusBadRequest, errJSON(msg))
		return
	}
	if msg := validateTemplateBudget(tpl); msg != "" {
		writeJSON(w, http.StatusBadRequest, errJSON(msg))
		return
	}
	if msg := validateTemplateTier(tpl); msg != "" {
		writeJSON(w, http.StatusBadRequest, errJSON(msg))
		return
	}
	// §7.6 reference validation: every ${secrets.NAME} must exist in
	// the project registry before the session is accepted.
	if status, msg := s.validateSecretRefs(r.Context(), projectID, tpl.Env); status != 0 {
		writeJSON(w, status, errJSON(msg))
		return
	}
	if tpl.TimeoutSeconds == 0 {
		tpl.TimeoutSeconds = defaultSessionTimeout
	}
	if tpl.TimeoutSeconds < minSessionTimeout || tpl.TimeoutSeconds > maxSessionTimeout {
		writeJSON(w, http.StatusBadRequest, errJSON("template.timeout_seconds must be within [60, 86400]"))
		return
	}
	if s.Sealer == nil {
		writeJSON(w, http.StatusServiceUnavailable, errJSON("session env sealing unavailable (SOLTI_SECRETS_KEY unset)"))
		return
	}
	stored, err := sealTemplate(r.Context(), s.Sealer, tpl)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("template sealing failed"))
		return
	}
	var sessionID string
	if err := s.pool.QueryRow(r.Context(), `
		INSERT INTO agent_sessions (project_id, state, template)
		VALUES ($1, 'scheduled', $2)
		RETURNING id
	`, projectID, stored).Scan(&sessionID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("session create failed"))
		return
	}
	s.appendEvent(r.Context(), sessionID, "created", map[string]any{"template_keys": templateKeys(tpl)})
	s.Metrics.SessionTransitions.WithLabelValues("", "scheduled").Inc()
	writeJSON(w, http.StatusCreated, agentSessionJSON{
		ID:        sessionID,
		ProjectID: projectID,
		State:     "scheduled",
		Template:  stored,
		CreatedAt: time.Now(),
	})
	_ = orgID
}

// handleListAgentSessions implements GET .../agent-sessions.
func (s *Server) handleListAgentSessions(w http.ResponseWriter, r *http.Request) {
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
		SELECT id, state, template, vm, cost_estimate, credential_refs, error,
		       dispatched_at, started_at, finished_at, idle_since, created_at
		FROM agent_sessions WHERE project_id = $1
		ORDER BY created_at DESC, id LIMIT 100
	`, projectID)
	if err != nil {
		slog.ErrorContext(r.Context(), "session list query failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errJSON("session list failed"))
		return
	}
	defer rows.Close()
	out := []agentSessionJSON{}
	for rows.Next() {
		var sess agentSessionJSON
		var vm, costEstimate, tmpl, credRefs json.RawMessage
		var sessErr pgtype.Text
		if err := rows.Scan(&sess.ID, &sess.State, &tmpl, &vm, &costEstimate, &credRefs, &sessErr,
			&sess.DispatchedAt, &sess.StartedAt, &sess.FinishedAt, &sess.IdleSince, &sess.CreatedAt); err != nil {
			slog.ErrorContext(r.Context(), "session scan failed", "err", err)
			writeJSON(w, http.StatusInternalServerError, errJSON("session scan failed"))
			return
		}
		if sessErr.Valid {
			sess.Error = sessErr.String
		}
		sess.Template = tmpl
		sess.VM = vm
		sess.CostEstimate = costEstimate
		sess.CredentialRefs = credRefs
		out = append(out, sess)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetAgentSession implements GET .../agent-sessions/{id}.
func (s *Server) handleGetAgentSession(w http.ResponseWriter, r *http.Request) {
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
	var sess agentSessionJSON
	var vm, costEstimate, tmpl, credRefs json.RawMessage
	var sessErr pgtype.Text
	err = s.pool.QueryRow(r.Context(), `
		SELECT id, state, template, vm, cost_estimate, credential_refs, error,
		       dispatched_at, started_at, finished_at, idle_since, created_at
		FROM agent_sessions WHERE id = $1 AND project_id = $2
	`, r.PathValue("sessionID"), projectID).Scan(&sess.ID, &sess.State, &tmpl, &vm, &costEstimate, &credRefs, &sessErr,
		&sess.DispatchedAt, &sess.StartedAt, &sess.FinishedAt, &sess.IdleSince, &sess.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("session not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("session read failed"))
		return
	}
	if sessErr.Valid {
		sess.Error = sessErr.String
	}
	sess.Template = tmpl
	sess.VM = vm
	sess.CostEstimate = costEstimate
	sess.CredentialRefs = credRefs
	writeJSON(w, http.StatusOK, sess)
}

// handleSessionEvents serves the append-only transcript index (§6.2).
func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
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
		SELECT e.id, e.kind, e.payload, e.at
		FROM session_events e
		JOIN agent_sessions s ON s.id = e.session_id
		WHERE e.session_id = $1 AND s.project_id = $2
		ORDER BY e.id
	`, r.PathValue("sessionID"), projectID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("events query failed"))
		return
	}
	defer rows.Close()
	type eventJSON struct {
		ID      int64           `json:"id"`
		Kind    string          `json:"kind"`
		Payload json.RawMessage `json:"payload,omitempty"`
		At      time.Time       `json:"at"`
	}
	out := []eventJSON{}
	for rows.Next() {
		var ev eventJSON
		if err := rows.Scan(&ev.ID, &ev.Kind, &ev.Payload, &ev.At); err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("events scan failed"))
			return
		}
		out = append(out, ev)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCancelAgentSession implements POST .../agent-sessions/{id}/cancel:
// any non-terminal state → canceled; the scheduler tears down any
// provisioned VM for canceled sessions (§8 reaper/supervise covers it).
func (s *Server) handleCancelAgentSession(w http.ResponseWriter, r *http.Request) {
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
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE agent_sessions SET state = 'canceled', finished_at = now()
		WHERE id = $1 AND project_id = $2
		  AND state NOT IN ('completed','failed','canceled','tearing_down')
	`, r.PathValue("sessionID"), projectID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cancel failed"))
		return
	}
	if tag.RowsAffected() == 0 {
		writeJSON(w, http.StatusConflict, errJSON("session not cancelable in its current state"))
		return
	}
	s.appendEvent(r.Context(), r.PathValue("sessionID"), "canceled", nil)
	s.Metrics.SessionTransitions.WithLabelValues("*", "canceled").Inc()
	writeJSON(w, http.StatusOK, map[string]string{"id": r.PathValue("sessionID"), "state": "canceled"})
}

// appendEvent inserts a session_events row (append-only audit trail, §12).
func (s *Server) appendEvent(ctx contextT, sessionID, kind string, payload any) {
	var raw []byte
	if payload != nil {
		raw, _ = json.Marshal(payload)
	}
	_, _ = s.pool.Exec(ctx, `INSERT INTO session_events (session_id, kind, payload) VALUES ($1, $2, $3)`,
		sessionID, kind, raw)
}

// sealTemplate marshals the template and replaces env with the sealed
// box (§12: session env sealed at rest with AES-256-GCM). The parsed
// §7.6 reference list rides along as secret_refs (names only — the
// create path validated them against the project registry).
func sealTemplate(ctx contextT, sealer *secretsbox.Sealer, tpl agentSessionTemplate) (json.RawMessage, error) {
	if tpl.Env == nil {
		tpl.Env = map[string]string{}
	}
	envJSON, err := json.Marshal(tpl.Env)
	if err != nil {
		return nil, err
	}
	sealed, err := sealer.Seal(envJSON)
	if err != nil {
		return nil, err
	}
	secretRefs := []string{}
	for _, ref := range broker.References(tpl.Env) {
		secretRefs = append(secretRefs, ref.String())
	}
	wire := map[string]any{
		"prompt":          tpl.Prompt,
		"system_prompt":   tpl.SystemPrompt,
		"model_provider":  tpl.ModelProvider,
		"model":           tpl.Model,
		"image":           tpl.Image,
		"entrypoint":      tpl.Entrypoint,
		"args":            tpl.Args,
		"vm":              tpl.VM,
		"env":             map[string]any{"sealed": true, "value": sealed},
		"secret_refs":     secretRefs,
		"timeout_seconds": tpl.TimeoutSeconds,
		"budget_usd":      tpl.BudgetUSD,
		"tier":            tpl.Tier,
	}
	return json.Marshal(wire)
}

// validateTemplateBudget applies the §9.3 budget_usd rule: > 0 when set
// (0 = unset). Returns an empty string when valid; otherwise the API
// error message.
func validateTemplateBudget(tpl agentSessionTemplate) string {
	if tpl.BudgetUSD < 0 {
		return "template.budget_usd must be > 0 when set"
	}
	return ""
}

// validTemplateTiers are the §7.5 contract-ladder tier values: auto
// (default; tier 0/1 stdio with the tier-2 session.state step-down
// armed) and interactive (tier-2 chat host from spawn, SOLTI_TIER2=1).
var validTemplateTiers = map[string]bool{"": true, "auto": true, "interactive": true}

// validateTemplateTier applies the §7.5 tier rule: only "" (auto),
// "auto", or "interactive". Returns an empty string when valid;
// otherwise the API error message.
func validateTemplateTier(tpl agentSessionTemplate) string {
	if !validTemplateTiers[strings.ToLower(strings.TrimSpace(tpl.Tier))] {
		return "template.tier must be \"auto\" or \"interactive\""
	}
	return ""
}

// validateInvocationOverride checks the §6.3 entrypoint/args arrays:
// when present, every element must be a non-empty string (a docker-style
// override with empty fragments would produce a broken spawn command).
// Returns an empty string when valid; otherwise the API error message.
func validateInvocationOverride(tpl agentSessionTemplate) string {
	for _, table := range []struct {
		key   string
		value []string
	}{{"entrypoint", tpl.Entrypoint}, {"args", tpl.Args}} {
		for _, v := range table.value {
			if strings.TrimSpace(v) == "" {
				return "template." + table.key + " must be a non-empty string array"
			}
		}
	}
	return ""
}

// unsealTemplateEnv opens the sealed env box from a stored template.
func unsealTemplateEnv(sealer *secretsbox.Sealer, template json.RawMessage) (map[string]string, error) {
	var tpl struct {
		Env struct {
			Sealed bool   `json:"sealed"`
			Value  string `json:"value"`
		} `json:"env"`
	}
	if err := json.Unmarshal(template, &tpl); err != nil {
		return nil, err
	}
	if !tpl.Env.Sealed {
		return map[string]string{}, nil
	}
	opened, err := sealer.Open(tpl.Env.Value)
	if err != nil {
		return nil, err
	}
	var env map[string]string
	if err := json.Unmarshal(opened, &env); err != nil {
		return nil, err
	}
	return env, nil
}

func templateKeys(tpl agentSessionTemplate) []string {
	keys := []string{"prompt"}
	if tpl.Image != "" {
		keys = append(keys, "image")
	}
	if len(tpl.Entrypoint) > 0 {
		keys = append(keys, "entrypoint")
	}
	if len(tpl.Args) > 0 {
		keys = append(keys, "args")
	}
	if len(tpl.Env) > 0 {
		keys = append(keys, "env(sealed)")
	}
	if tpl.BudgetUSD > 0 {
		keys = append(keys, "budget_usd")
	}
	if tpl.Tier != "" {
		keys = append(keys, "tier")
	}
	return keys
}
