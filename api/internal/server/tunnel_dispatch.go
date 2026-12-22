package server

// §9.1 prompt auto-dispatch: the session-gateway calls
// POST /internal/tunnel/dispatch when a WORKER attaches to a tunnel
// room. The API decides whether the session is a cron-linked one with
// a pending dispatch and, atomically + idempotently, hands back the
// prompt for the gateway to deliver as the solti:dispatch control
// frame. Auth is the shared §4 secret HMAC over the raw body
// (X-Solti-Gateway-Signature) — internal service traffic, not sk_/JWT.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/internal/cronsched"
)

// tunnelDispatchRequest is the gateway's lookup body.
type tunnelDispatchRequest struct {
	SessionID string `json:"session_id"`
}

// tunnelDispatchResponse tells the gateway what to deliver.
type tunnelDispatchResponse struct {
	Dispatched    bool   `json:"dispatched"`
	Prompt        string `json:"prompt,omitempty"`
	RunID         string `json:"run_id,omitempty"`
	CronSessionID string `json:"cron_session_id,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// dispatchableStates are the §7.1 live states a prompt may dispatch
// into (booting = VM init + tunnel connect phase).
var dispatchableStates = map[string]bool{
	"booting": true, "running": true, "turn_running": true, "idle": true,
}

// handleTunnelDispatch implements the gateway lookup (§9.1).
func (s *Server) handleTunnelDispatch(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("unreadable body"))
		return
	}
	if len(s.signingSecret) == 0 || !auth.VerifyPayloadSignature(s.signingSecret, body, r.Header.Get("X-Solti-Gateway-Signature")) {
		s.Metrics.VMCallbacks.WithLabelValues("dispatch", "rejected").Inc()
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid dispatch signature"))
		return
	}
	var req tunnelDispatchRequest
	if err := json.Unmarshal(body, &req); err != nil || req.SessionID == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("session_id is required"))
		return
	}
	no := func(reason string) {
		writeJSON(w, http.StatusOK, tunnelDispatchResponse{Dispatched: false, Reason: reason})
	}

	var state string
	var template json.RawMessage
	err = s.pool.QueryRow(r.Context(),
		`SELECT state, template FROM agent_sessions WHERE id = $1`, req.SessionID).Scan(&state, &template)
	if errors.Is(err, pgx.ErrNoRows) {
		no("unknown session")
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("session lookup failed"))
		return
	}
	refs, cronLinked := cronsched.ParseCronRefs(template)
	if !cronLinked {
		no("not a cron session")
		return
	}
	if !dispatchableStates[state] {
		no("session not live (" + state + ")")
		return
	}
	// Idempotency (a reconnect re-attempts; a double dispatch never
	// happens): the marker insert only lands once, race-safely.
	tag, err := s.pool.Exec(r.Context(), `
		INSERT INTO session_events (session_id, kind, payload)
		SELECT $1, 'cron_dispatch', $2
		WHERE NOT EXISTS (
			SELECT 1 FROM session_events WHERE session_id = $1 AND kind = 'cron_dispatch'
		)
	`, req.SessionID, mustJSON(map[string]any{"run_id": refs.RunID}))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("dispatch marker failed"))
		return
	}
	if tag.RowsAffected() == 0 {
		no("already dispatched")
		return
	}
	// The template prompt is plaintext (only env is sealed, §12).
	var tpl struct {
		Prompt string `json:"prompt"`
	}
	_ = json.Unmarshal(template, &tpl)
	if tpl.Prompt == "" {
		no("template prompt is empty")
		return
	}
	s.Metrics.VMCallbacks.WithLabelValues("dispatch", "ok").Inc()
	writeJSON(w, http.StatusOK, tunnelDispatchResponse{
		Dispatched:    true,
		Prompt:        tpl.Prompt,
		RunID:         refs.RunID,
		CronSessionID: refs.SessionID,
	})
}
