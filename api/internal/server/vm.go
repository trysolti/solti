package server

// §7.2 one-time VM bootstrap pull + §7.3 outbound-only callbacks.
//
// POST /internal/vm/bootstrap  — Bearer SOLTI_VM_TOKEN (single-use,
//                                TTL 15 min, §7.2) → bootstrap bundle
// POST /internal/vm/start      — Bearer callback_token (§7.3)
// POST /internal/vm/heartbeat  — Bearer callback_token
// POST /internal/vm/finish     — Bearer callback_token
// POST /internal/vm/logs       — Bearer callback_token
// POST /internal/vm/metrics    — Bearer callback_token
//
// The paths live under /internal/ exactly as §7.2 prescribes
// (`POST {SOLTI_API_URL}/internal/vm/bootstrap`). No inbound ports are
// ever opened by Solti; these are ordinary HTTPS endpoints the VM calls
// outbound over the operator's TLS ingress.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/internal/cronsched"
	"github.com/solti-oss/solti/internal/provider/storage"
	"github.com/solti-oss/solti/internal/vmtoken"
)

// callbackTokenTTL bounds the §7.3 callback token issued in the bundle.
// 24h covers max session timeout (86400) plus boot slack.
const callbackTokenTTL = 24 * time.Hour

// bootstrapRequest is the pull body: the VM self-reports the provider VM
// id fetched from its metadata server (§7.2 step 3: the API binds the
// token to the OBSERVED provider VM id compared to the provisioning
// record).
type bootstrapRequest struct {
	ProviderVMID string `json:"provider_vm_id"`
	Region       string `json:"region"`
}

// BootstrapBundle is the §7.2 step-3 response.
type BootstrapBundle struct {
	Session      json.RawMessage `json:"session,omitempty"` // image ref, prompt/env/secrets, timeout
	WorkspacePut string          `json:"workspace_put_url,omitempty"`
	WorkspaceGet string          `json:"workspace_get_url,omitempty"`
	// ChatLogPut is the presigned chat.jsonl PUT (§7.1 transcript sync:
	// cron runs upload at cron-runs/{runId}/chat.jsonl, §9.1).
	ChatLogPut    string          `json:"chat_log_put_url,omitempty"`
	RegistryCreds json.RawMessage `json:"registry_pull_creds,omitempty"`
	Tunnel        json.RawMessage `json:"tunnel,omitempty"` // join token (+wss url when configured)
	CallbackToken string          `json:"callback_token"`   // §7.3 outbound callbacks
	CostEstimate  json.RawMessage `json:"cost_estimate,omitempty"`
}

// vmSessionRow is the agent_sessions projection the bootstrap needs.
type vmSessionRow struct {
	ID           string
	State        string
	Template     json.RawMessage
	VM           json.RawMessage
	CostEstimate json.RawMessage
}

func (s *Server) loadVMSession(ctx contextT, sessionID string) (vmSessionRow, error) {
	var row vmSessionRow
	err := s.pool.QueryRow(ctx, `
		SELECT id, state, template, vm, cost_estimate
		FROM agent_sessions WHERE id = $1
	`, sessionID).Scan(&row.ID, &row.State, &row.Template, &row.VM, &row.CostEstimate)
	return row, err
}

// handleVMBootstrap implements the one-time HTTPS pull (§7.2).
func (s *Server) handleVMBootstrap(w http.ResponseWriter, r *http.Request) {
	clear := bearerToken(r)
	rec, err := s.VM.Verify(r.Context(), clear)
	if err != nil {
		s.Metrics.VMBootstraps.WithLabelValues("rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid vm token"))
		return
	}
	var req bootstrapRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ProviderVMID == "" {
		s.Metrics.VMBootstraps.WithLabelValues("rejected").Inc()
		writeJSON(w, http.StatusBadRequest, errJSON("provider_vm_id is required (observed metadata-server instance id)"))
		return
	}

	sess, err := s.loadVMSession(r.Context(), rec.SessionID)
	if err != nil {
		s.Metrics.VMBootstraps.WithLabelValues("rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid vm token"))
		return
	}
	if sess.State == "completed" || sess.State == "failed" || sess.State == "canceled" || sess.State == "tearing_down" {
		s.Metrics.VMBootstraps.WithLabelValues("rejected").Inc()
		writeJSON(w, http.StatusConflict, errJSON("session is terminal"))
		return
	}

	// Token binding (§7.2 step 3): observed provider VM id must match the
	// provisioning record; mismatch → 403 + session failed:vm_identity_mismatch.
	boundProviderID := vmRefProviderID(sess.VM)
	if boundProviderID != "" && boundProviderID != req.ProviderVMID {
		_, _ = s.pool.Exec(r.Context(), `
			UPDATE agent_sessions SET state = 'failed', error = 'vm_identity_mismatch', finished_at = now()
			WHERE id = $1
		`, sess.ID)
		s.appendEvent(r.Context(), sess.ID, "vm_identity_mismatch", map[string]any{
			"expected": boundProviderID,
			"observed": req.ProviderVMID,
		})
		s.Metrics.VMBootstraps.WithLabelValues("mismatch").Inc()
		s.Metrics.SessionTransitions.WithLabelValues(sess.State, "failed").Inc()
		slog.WarnContext(r.Context(), "vm identity mismatch", "session", sess.ID, "expected", boundProviderID, "observed", req.ProviderVMID)
		writeJSON(w, http.StatusForbidden, errJSON("vm identity mismatch"))
		return
	}

	// Mark used + bind (single-use, race-safe in the backend).
	boundVM := map[string]any{"provider_id": req.ProviderVMID, "region": req.Region}
	if err := s.VM.Burn(r.Context(), rec.ID, boundVM); err != nil {
		if errors.Is(err, vmtoken.ErrUsed) {
			s.Metrics.VMBootstraps.WithLabelValues("rejected").Inc()
			writeJSON(w, http.StatusUnauthorized, errJSON("invalid vm token"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, errJSON("token binding failed"))
		return
	}

	bundle := s.buildBundle(r, sess)
	if bundle == nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("bundle build failed"))
		return
	}

	// provisioning → booting (§7.1: VM init + tunnel connect phase).
	if sess.State == "provisioning" || sess.State == "scheduled" {
		tag, err := s.pool.Exec(r.Context(), `
			UPDATE agent_sessions SET state = 'booting'
			WHERE id = $1 AND state IN ('provisioning','scheduled')
		`, sess.ID)
		if err == nil && tag.RowsAffected() > 0 {
			s.Metrics.SessionTransitions.WithLabelValues(sess.State, "booting").Inc()
		}
	}
	s.appendEvent(r.Context(), sess.ID, "vm_bootstrap", map[string]any{
		"provider_vm_id": req.ProviderVMID,
		"region":         req.Region,
	})
	s.Metrics.VMBootstraps.WithLabelValues("ok").Inc()
	slog.InfoContext(r.Context(), "vm bootstrap completed", "session", sess.ID)
	writeJSON(w, http.StatusOK, bundle)
}

// buildBundle assembles the §7.2 step-3 payload: session payload
// (image ref, prompt/env/secrets), short-lived registry pull creds,
// presigned workspace URLs, tunnel join token, callback token, cost
// estimate. Optional parts are omitted when the corresponding provider
// is not configured (builtin storage/registry land with W4 packaging).
// Cron-linked sessions (§9.1) get the prompt STRIPPED from the bundle
// (dispatch happens on tunnel connect via the gateway, not at spawn)
// and a chat.jsonl presigned PUT at the §9.1 transcript path; plain
// sessions get the chat.jsonl PUT under the session prefix.
func (s *Server) buildBundle(r *http.Request, sess vmSessionRow) *BootstrapBundle {
	sessionPayload := sess.Template
	transcriptKey := sess.ID + "/chat.jsonl"
	if refs, cronLinked := cronsched.ParseCronRefs(sess.Template); cronLinked {
		stripped, err := cronsched.StripPrompt(sess.Template)
		if err == nil {
			sessionPayload = stripped
		}
		// §9.1 transcript layout (survives ephemeral workspace cleanup).
		transcriptKey = cronsched.CronTranscriptKey(refs.RunID)
	}
	bundle := &BootstrapBundle{Session: sessionPayload, CostEstimate: sess.CostEstimate}

	callback, err := s.tokens.IssueSessionScoped(auth.VMCallbackTokenType, sess.ID, callbackTokenTTL)
	if err != nil {
		return nil
	}
	bundle.CallbackToken = callback.Token

	join, err := s.tokens.IssueSessionScoped(auth.TunnelJoinTokenType, sess.ID, callbackTokenTTL)
	if err != nil {
		return nil
	}
	tunnel := map[string]any{"join_token": join.Token}
	if s.GatewayWSURL != "" {
		tunnel["ws_url"] = s.GatewayWSURL
	}
	tunnelRaw, _ := json.Marshal(tunnel)
	bundle.Tunnel = tunnelRaw

	ctx := r.Context()
	if s.Storage != nil {
		var loc locationJSON
		// Prefer the project's resolved storage location (projects.storage).
		var raw json.RawMessage
		if err := s.pool.QueryRow(ctx, `SELECT storage FROM projects WHERE id = (SELECT project_id FROM agent_sessions WHERE id = $1)`, sess.ID).Scan(&raw); err == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &loc)
		}
		if loc.Bucket == "" {
			if l, err := s.Storage.EnsureWorkspace(ctx, sess.ID); err == nil {
				loc = locationJSON{Bucket: l.Bucket, Prefix: l.Prefix}
			}
		}
		if loc.Bucket != "" {
			key := loc.Prefix + "/" + sess.ID + "/workspace.tgz"
			stLoc := storage.Location{Bucket: loc.Bucket, Prefix: loc.Prefix}
			if put, err := s.Storage.PresignPut(ctx, stLoc, key, workspacePresignTTL); err == nil {
				bundle.WorkspacePut = put
			}
			if get, err := s.Storage.PresignGet(ctx, stLoc, key, workspacePresignTTL); err == nil {
				bundle.WorkspaceGet = get
			}
			if put, err := s.Storage.PresignPut(ctx, stLoc, loc.Prefix+"/"+transcriptKey, workspacePresignTTL); err == nil {
				bundle.ChatLogPut = put
			}
		}
	}
	if s.Registry != nil {
		var tpl struct {
			Image string `json:"image"`
		}
		_ = json.Unmarshal(sess.Template, &tpl)
		if creds, err := s.Registry.PullCredentials(ctx, tpl.Image); err == nil {
			raw, _ := json.Marshal(creds)
			bundle.RegistryCreds = raw
		}
	}
	return bundle
}

// locationJSON mirrors a stored projects.storage location.
type locationJSON struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
}

// workspacePresignTTL bounds workspace URLs in the bundle.
const workspacePresignTTL = time.Hour

func vmRefProviderID(vm json.RawMessage) string {
	if len(vm) == 0 {
		return ""
	}
	var ref struct {
		ProviderID string `json:"provider_id"`
		MetadataID string `json:"metadata_id"`
	}
	if err := json.Unmarshal(vm, &ref); err != nil {
		return ""
	}
	// §7.2: the VM self-reports the metadata-server instance id — compare
	// against the recorded metadata id when the provider carries one
	// (GCP numeric instance id), else the provider id.
	if ref.MetadataID != "" {
		return ref.MetadataID
	}
	return ref.ProviderID
}

// --- §7.3 callbacks ---

// callbackAuth verifies the §7.3 callback token and returns the session id.
func (s *Server) callbackAuth(r *http.Request) (string, bool) {
	clear := bearerToken(r)
	if clear == "" {
		return "", false
	}
	sessionID, err := s.tokens.VerifySessionScoped(clear, auth.VMCallbackTokenType)
	if err != nil {
		return "", false
	}
	return sessionID, true
}

type vmCallbackBody struct {
	Viewers     int             `json:"viewers"`
	TurnRunning bool            `json:"turn_running"`
	ExitState   string          `json:"exit_state"`
	Error       string          `json:"error"`
	Lines       []string        `json:"lines"`
	Payload     json.RawMessage `json:"payload"`
}

// handleVMStart marks the session running (§7.1) and seeds idle_since
// when no viewer is attached.
func (s *Server) handleVMStart(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := s.callbackAuth(r)
	if !ok {
		s.Metrics.VMCallbacks.WithLabelValues("start", "rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid callback token"))
		return
	}
	var body vmCallbackBody
	_ = json.NewDecoder(r.Body).Decode(&body)
	idleSince := any(nil)
	if body.Viewers == 0 {
		idleSince = time.Now()
	}
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE agent_sessions
		SET state = 'running', started_at = COALESCE(started_at, now()), idle_since = $2
		WHERE id = $1 AND state IN ('booting','provisioning','scheduled','turn_running')
	`, sessionID, idleSince)
	if err != nil || tag.RowsAffected() == 0 {
		s.Metrics.VMCallbacks.WithLabelValues("start", "rejected").Inc()
		writeJSON(w, http.StatusConflict, errJSON("session not in a startable state"))
		return
	}
	s.appendEvent(r.Context(), sessionID, "start", map[string]any{"viewers": body.Viewers})
	s.Metrics.VMCallbacks.WithLabelValues("start", "ok").Inc()
	s.Metrics.SessionTransitions.WithLabelValues("*", "running").Inc()
	writeJSON(w, http.StatusOK, map[string]string{"state": "running"})
}

// handleVMHeartbeat records liveness + viewer presence; idle_since
// drives the §8 15-min no-viewer idle kill.
func (s *Server) handleVMHeartbeat(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := s.callbackAuth(r)
	if !ok {
		s.Metrics.VMCallbacks.WithLabelValues("heartbeat", "rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid callback token"))
		return
	}
	var body vmCallbackBody
	_ = json.NewDecoder(r.Body).Decode(&body)
	idleSince := any(nil)
	if body.Viewers == 0 {
		idleSince = time.Now()
	}
	state := "running"
	if body.TurnRunning {
		state = "turn_running"
	}
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE agent_sessions SET state = $2, idle_since = $3
		WHERE id = $1 AND state IN ('running','booting','turn_running','idle')
	`, sessionID, state, idleSince)
	if err != nil || tag.RowsAffected() == 0 {
		s.Metrics.VMCallbacks.WithLabelValues("heartbeat", "rejected").Inc()
		writeJSON(w, http.StatusConflict, errJSON("session not heartbeating"))
		return
	}
	s.appendEvent(r.Context(), sessionID, "heartbeat", map[string]any{"viewers": body.Viewers, "turn_running": body.TurnRunning})
	s.Metrics.VMCallbacks.WithLabelValues("heartbeat", "ok").Inc()
	writeJSON(w, http.StatusOK, map[string]string{"state": state})
}

// handleVMFinish marks the session tearing_down; the scheduler (§8)
// completes teardown + terminal transition.
func (s *Server) handleVMFinish(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := s.callbackAuth(r)
	if !ok {
		s.Metrics.VMCallbacks.WithLabelValues("finish", "rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid callback token"))
		return
	}
	var body vmCallbackBody
	_ = json.NewDecoder(r.Body).Decode(&body)
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE agent_sessions
		SET state = 'tearing_down', finished_at = now(),
		    error = NULLIF($2, '')
		WHERE id = $1 AND state IN ('running','turn_running','idle','booting','provisioning')
	`, sessionID, body.Error)
	if err != nil || tag.RowsAffected() == 0 {
		s.Metrics.VMCallbacks.WithLabelValues("finish", "rejected").Inc()
		writeJSON(w, http.StatusConflict, errJSON("session not finishable"))
		return
	}
	payload := map[string]any{"exit_state": body.ExitState}
	if body.Error != "" {
		payload["error"] = body.Error
	}
	s.appendEvent(r.Context(), sessionID, "finish", payload)
	s.Metrics.VMCallbacks.WithLabelValues("finish", "ok").Inc()
	s.Metrics.SessionTransitions.WithLabelValues("*", "tearing_down").Inc()
	writeJSON(w, http.StatusOK, map[string]string{"state": "tearing_down"})
}

// handleVMLogs appends log lines to the session transcript (§7.3).
func (s *Server) handleVMLogs(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := s.callbackAuth(r)
	if !ok {
		s.Metrics.VMCallbacks.WithLabelValues("logs", "rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid callback token"))
		return
	}
	var body vmCallbackBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Lines) == 0 {
		writeJSON(w, http.StatusBadRequest, errJSON("lines are required"))
		return
	}
	if len(body.Lines) > 1000 {
		body.Lines = body.Lines[:1000]
	}
	s.appendEvent(r.Context(), sessionID, "log", map[string]any{"lines": body.Lines})
	s.Metrics.VMCallbacks.WithLabelValues("logs", "ok").Inc()
	writeJSON(w, http.StatusOK, map[string]int{"appended": len(body.Lines)})
}

// handleVMMetrics snapshots VM-level metrics into the transcript (§7.3).
func (s *Server) handleVMMetrics(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := s.callbackAuth(r)
	if !ok {
		s.Metrics.VMCallbacks.WithLabelValues("metrics", "rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid callback token"))
		return
	}
	var body vmCallbackBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Payload) == 0 {
		writeJSON(w, http.StatusBadRequest, errJSON("payload is required"))
		return
	}
	s.appendEvent(r.Context(), sessionID, "vm_metrics", body.Payload)
	s.Metrics.VMCallbacks.WithLabelValues("metrics", "ok").Inc()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
