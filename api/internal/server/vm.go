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
	"path"
	"strings"
	"time"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/internal/broker"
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
	ChatLogPut string `json:"chat_log_put_url,omitempty"`
	// ArtifactsPrefix is the W11 artifact object-key prefix (§7.5:
	// images/files are stored as objects, never inline base64). The
	// harness mints per-artifact PUT URLs via POST /internal/vm/artifact
	// (callback token); the prefix lets it render stable object refs.
	ArtifactsPrefix string          `json:"artifacts_prefix,omitempty"`
	RegistryCreds   json.RawMessage `json:"registry_pull_creds,omitempty"`
	Tunnel          json.RawMessage `json:"tunnel,omitempty"` // join token (+wss url when configured)
	CallbackToken   string          `json:"callback_token"`   // §7.3 outbound callbacks
	CostEstimate    json.RawMessage `json:"cost_estimate,omitempty"`
}

// brokerDispatchError marks a §7.6 dispatch resolution failure (missing
// reference, store error, mint failure). Reason is name-only — never a
// secret value.
type brokerDispatchError struct {
	Reason string
}

func (e *brokerDispatchError) Error() string { return e.Reason }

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

	bundle, err := s.buildBundle(r, sess)
	if err != nil {
		var brokerErr *brokerDispatchError
		if errors.As(err, &brokerErr) {
			// §7.6: a run without its referenced credentials must not
			// start — fail the session with a name-only reason.
			_, _ = s.pool.Exec(r.Context(), `
				UPDATE agent_sessions SET state = 'failed', error = $2, finished_at = now()
				WHERE id = $1 AND state NOT IN ('completed','failed','canceled','tearing_down')
			`, sess.ID, brokerErr.Reason)
			s.appendEvent(r.Context(), sess.ID, "broker_failed", map[string]any{"reason": brokerErr.Reason})
			s.Metrics.SessionTransitions.WithLabelValues(sess.State, "failed").Inc()
			slog.WarnContext(r.Context(), "credential broker dispatch failed", "session", sess.ID, "reason", brokerErr.Reason)
			writeJSON(w, http.StatusConflict, errJSON(brokerErr.Reason))
			return
		}
		slog.ErrorContext(r.Context(), "bundle build failed", "err", err)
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
//
// §7.6 dispatch-time credential broker (W13): when a Broker is wired,
// the sealed env is opened control-plane-side, every ${...} reference
// is resolved (registry values unsealed ONLY when referenced; external
// stores fetched at dispatch), per-run host-IAM credentials are minted,
// the bundle env carries the resolved PLAINTEXT map (the harness passes
// it to the container), and agent_sessions.credential_refs records the
// audit. Values never appear in logs or events. A resolution/mint
// failure returns a *brokerDispatchError (the caller fails the session
// — a run without its referenced credentials must not start).
func (s *Server) buildBundle(r *http.Request, sess vmSessionRow) (*BootstrapBundle, error) {
	sessionPayload := sess.Template
	transcriptKey := sess.ID + "/chat.jsonl"
	var cronSessionID string
	if refs, cronLinked := cronsched.ParseCronRefs(sess.Template); cronLinked {
		cronSessionID = refs.SessionID
		stripped, err := cronsched.StripPrompt(sess.Template)
		if err == nil {
			sessionPayload = stripped
		}
		// §9.1 transcript layout (survives ephemeral workspace cleanup).
		transcriptKey = cronsched.CronTranscriptKey(refs.RunID)
	}

	// §7.6 broker pass. Skipped entirely without a wired broker (the
	// stored template — sealed env box — is handed through unchanged,
	// which the harness skips, not fails). When wired, the sealed env is
	// ALWAYS resolved control-plane-side (plaintext replaces the sealed
	// box in the bundle — the harness passes bundle env to the
	// container), whether or not references or minting are in play.
	if s.Broker != nil {
		env, err := unsealTemplateEnv(s.Sealer, sess.Template)
		if err != nil {
			return nil, err
		}
		audit := []broker.CredentialRef{}
		if refs := broker.References(env); len(refs) > 0 {
			projectID, err := s.sessionProjectID(r.Context(), sess.ID)
			if err != nil {
				return nil, err
			}
			resolved, refAudit, err := s.Broker.Resolve(r.Context(), projectID, env)
			if err != nil {
				return nil, &brokerDispatchError{Reason: brokerFailureReason(err)}
			}
			env = resolved
			audit = append(audit, refAudit...)
		}
		if s.Broker.Mode == broker.ModeHostIAM && s.Broker.Cloud != "" {
			timeout := templateTimeoutSeconds(sessionPayload)
			mintedEnv, mintAudit, err := s.Broker.Mint(r.Context(), sess.ID, cronSessionID, timeout)
			if err != nil {
				return nil, &brokerDispatchError{Reason: brokerFailureReason(err)}
			}
			for key, value := range mintedEnv {
				env[key] = value // minted credentials override stale env
			}
			audit = append(audit, mintAudit...)
		}
		if sessionPayload, err = templateWithPlainEnv(sessionPayload, env); err != nil {
			return nil, err
		}
		if len(audit) > 0 {
			if raw, err := json.Marshal(audit); err == nil {
				// Audit write is part of the §7.6 contract; failure is
				// logged, not fatal (the bundle itself carries no state).
				if _, err := s.pool.Exec(r.Context(),
					`UPDATE agent_sessions SET credential_refs = $2 WHERE id = $1`, sess.ID, raw); err != nil {
					slog.WarnContext(r.Context(), "credential_refs write failed", "session", sess.ID, "err", err)
				}
			}
		}
	}

	bundle := &BootstrapBundle{Session: sessionPayload, CostEstimate: sess.CostEstimate}

	callback, err := s.tokens.IssueSessionScoped(auth.VMCallbackTokenType, sess.ID, callbackTokenTTL)
	if err != nil {
		return nil, err
	}
	bundle.CallbackToken = callback.Token

	join, err := s.tokens.IssueSessionScoped(auth.TunnelJoinTokenType, sess.ID, callbackTokenTTL)
	if err != nil {
		return nil, err
	}
	tunnel := map[string]any{"join_token": join.Token}
	if s.GatewayWSURL != "" {
		tunnel["ws_url"] = s.GatewayWSURL
	}
	tunnelRaw, _ := json.Marshal(tunnel)
	bundle.Tunnel = tunnelRaw

	ctx := r.Context()
	if s.Storage != nil {
		if loc, ok := s.sessionWorkspaceLocation(ctx, sess.ID); ok {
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
			// W11 artifact channel (§7.5): presigned per-artifact PUTs are
			// minted on demand by POST /internal/vm/artifact; the bundle
			// carries the prefix so refs are stable.
			bundle.ArtifactsPrefix = loc.Prefix + "/" + sess.ID + "/artifacts"
		}
	}
	// §3.4 image resolution: the session payload's image is stored
	// repo[:tag]-qualified by the user; the bundle must carry the
	// fully-qualified ref (gar -> AR ref, builtin -> the API's own /v2/
	// pull-through domain) so the VM-side docker pull never guesses a
	// registry. Resolve failures keep the raw ref (pull-through of
	// public images still works) — resolution is an upgrade, not a gate.
	if s.Registry != nil {
		var tpl struct {
			Image string `json:"image"`
		}
		_ = json.Unmarshal(bundle.Session, &tpl)
		if tpl.Image != "" {
			image, tag := splitImageRef(tpl.Image)
			if tag == "" {
				tag = "latest"
			}
			if resolved, err := s.Registry.Resolve(ctx, "", image, tag); err == nil {
				bundle.Session = rewriteTemplateImage(bundle.Session, resolved)
			} else {
				slog.WarnContext(ctx, "registry resolve failed; bundle carries raw image", "err", err)
			}
			if creds, err := s.Registry.PullCredentials(ctx, image); err == nil {
				raw, _ := json.Marshal(creds)
				bundle.RegistryCreds = raw
			}
		}
	}
	return bundle, nil
}

// splitImageRef splits repo[:tag] on the last colon that sits after the
// last slash (ports and digests never qualify here; digests are
// rejected downstream by the oci provider).
func splitImageRef(ref string) (string, string) {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}

// rewriteTemplateImage returns the session payload with its image field
// replaced by the resolved ref (best-effort: parse failures return the
// payload unchanged).
func rewriteTemplateImage(payload []byte, resolved string) []byte {
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return payload
	}
	m["image"] = resolved
	if out, err := json.Marshal(m); err == nil {
		return out
	}
	return payload
}

// brokerFailureReason renders a dispatch failure for the session error
// column + HTTP response. Missing references name the reference; every
// other failure collapses to a fixed code — err strings can carry
// underlying detail (e.g. store HTTP bodies), which must not leak.
func brokerFailureReason(err error) string {
	var missing *broker.MissingSecretError
	if errors.As(err, &missing) {
		return "secret_missing:" + missing.Name
	}
	return "broker_failed"
}

// sessionProjectID resolves the owning project of one session (the
// registry is per project).
func (s *Server) sessionProjectID(ctx contextT, sessionID string) (string, error) {
	var projectID string
	err := s.pool.QueryRow(ctx, `SELECT project_id FROM agent_sessions WHERE id = $1`, sessionID).Scan(&projectID)
	return projectID, err
}

// templateTimeoutSeconds reads the §6.3 timeout from the (possibly
// prompt-stripped) session payload; 0 when absent (mint clamps apply).
func templateTimeoutSeconds(payload json.RawMessage) time.Duration {
	var tpl struct {
		TimeoutSeconds int `json:"timeout_seconds"`
	}
	_ = json.Unmarshal(payload, &tpl)
	if tpl.TimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(tpl.TimeoutSeconds) * time.Second
}

// templateWithPlainEnv replaces the payload's sealed env box with the
// resolved plaintext env map (the §7.6 dispatch contract: the harness
// passes bundle env to the container as-is).
func templateWithPlainEnv(payload json.RawMessage, env map[string]string) (json.RawMessage, error) {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(payload, &wire); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	wire["env"] = raw
	return json.Marshal(wire)
}

// sessionWorkspaceLocation resolves the workspace location for one
// agent session (its project's workspace root, §3.3): the stored
// projects.storage location when set, else EnsureWorkspace. ok=false
// when storage presigning is unavailable; the bundle then omits the
// presigned URL fields.
func (s *Server) sessionWorkspaceLocation(ctx contextT, sessionID string) (locationJSON, bool) {
	var projectID string
	if err := s.pool.QueryRow(ctx, `SELECT project_id FROM agent_sessions WHERE id = $1`, sessionID).Scan(&projectID); err != nil {
		return locationJSON{}, false
	}
	raw, err := s.workspaceLocation(ctx, projectID)
	if err != nil || len(raw) == 0 {
		return locationJSON{}, false
	}
	var loc locationJSON
	if err := json.Unmarshal(raw, &loc); err != nil || loc.Bucket == "" {
		return locationJSON{}, false
	}
	return loc, true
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
// W12 (§7.5/§9.4): usage-kind payloads ({kind: "usage", ...} — cumulative
// token usage + provenance + turns completed, reported by the harness on
// each turn boundary) are ALSO persisted onto agent_sessions.usage for
// the scheduler's turn-boundary budget enforcement.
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
	var usage struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(body.Payload, &usage); err == nil && usage.Kind == "usage" {
		if _, err := s.pool.Exec(r.Context(),
			`UPDATE agent_sessions SET usage = $2 WHERE id = $1`, sessionID, body.Payload); err != nil {
			s.Metrics.VMCallbacks.WithLabelValues("metrics", "rejected").Inc()
			writeJSON(w, http.StatusInternalServerError, errJSON("usage persist failed"))
			return
		}
	}
	s.appendEvent(r.Context(), sessionID, "vm_metrics", body.Payload)
	s.Metrics.VMCallbacks.WithLabelValues("metrics", "ok").Inc()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// --- W11 artifact presign channel (§7.5) ---

// vmArtifactRequest asks for one presigned artifact PUT (§7.5: images and
// files captured by the session are uploaded mid-run as objects, never
// inline base64 in chat.jsonl).
type vmArtifactRequest struct {
	Name string `json:"name"`
	Mime string `json:"mime,omitempty"`
}

// handleVMArtifact mints one presigned artifact PUT under the session's
// artifacts prefix. Auth = §7.3 callback token. Artifacts are additive:
// when storage presigning is unavailable the endpoint reports 503 and
// the harness degrades to a text placeholder block.
func (s *Server) handleVMArtifact(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := s.callbackAuth(r)
	if !ok {
		s.Metrics.VMCallbacks.WithLabelValues("artifact", "rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid callback token"))
		return
	}
	var body vmArtifactRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	name, err := artifactObjectName(body.Name, body.Mime)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON(err.Error()))
		return
	}
	if s.Storage == nil {
		s.Metrics.VMCallbacks.WithLabelValues("artifact", "rejected").Inc()
		writeJSON(w, http.StatusServiceUnavailable, errJSON("artifact upload unavailable (no storage provider)"))
		return
	}
	loc, ok := s.sessionWorkspaceLocation(r.Context(), sessionID)
	if !ok {
		s.Metrics.VMCallbacks.WithLabelValues("artifact", "rejected").Inc()
		writeJSON(w, http.StatusServiceUnavailable, errJSON("artifact upload unavailable (no workspace location)"))
		return
	}
	key := loc.Prefix + "/" + sessionID + "/artifacts/" + name
	put, err := s.Storage.PresignPut(r.Context(), storage.Location{Bucket: loc.Bucket, Prefix: loc.Prefix}, key, workspacePresignTTL)
	if err != nil {
		s.Metrics.VMCallbacks.WithLabelValues("artifact", "rejected").Inc()
		writeJSON(w, http.StatusInternalServerError, errJSON("artifact presign failed"))
		return
	}
	s.Metrics.VMCallbacks.WithLabelValues("artifact", "ok").Inc()
	writeJSON(w, http.StatusOK, map[string]string{"put_url": put, "ref": key})
}

// artifactObjectName derives a safe object name from the requested
// artifact name (+ extension from the mime when missing): the base name
// only (no separators/traversal), non-empty, bounded.
func artifactObjectName(name, mime string) (string, error) {
	name = strings.TrimSpace(path.Base(strings.TrimSpace(name)))
	if name == "" || name == "." || name == "/" {
		return "", errors.New("artifact name is required")
	}
	if len(name) > 200 {
		return "", errors.New("artifact name too long")
	}
	if mime != "" && !strings.Contains(name, ".") {
		if ext, ok := mimeExtension(mime); ok {
			name += ext
		}
	}
	return name, nil
}

// mimeExtension maps the mime types the harness captures to file extensions.
func mimeExtension(mime string) (string, bool) {
	if base, _, ok := strings.Cut(mime, ";"); ok {
		mime = strings.TrimSpace(base)
	}
	switch strings.ToLower(mime) {
	case "image/png":
		return ".png", true
	case "image/jpeg", "image/jpg":
		return ".jpg", true
	case "image/gif":
		return ".gif", true
	case "image/webp":
		return ".webp", true
	case "image/svg+xml":
		return ".svg", true
	default:
		return "", false
	}
}
