// §9.1 prompt auto-dispatch: when a WORKER attaches to a tunnel room,
// the gateway asks the API whether the session is a cron-linked one
// with a pending dispatch and delivers the prompt as the gateway-issued
// solti:dispatch control frame (no human viewer required). The API
// side is idempotent, so a worker reconnect safely re-attempts.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	coreauth "github.com/trysolti/solti/internal/auth"
)

// Dispatcher resolves the §9.1 dispatch for one session. ok=false when
// the session is not cron-linked / already dispatched / not live.
type Dispatcher interface {
	Dispatch(ctx context.Context, sessionID string) (prompt, runID string, ok bool, err error)
}

// DefaultDispatchTimeout bounds one API lookup (the worker is live;
// a failed lookup re-attempts on its next reconnect).
const DefaultDispatchTimeout = 5 * time.Second

// APIDispatcher calls solti-api's POST /internal/tunnel/dispatch,
// HMAC-signed with the shared §4 JWT secret
// (X-Solti-Gateway-Signature: sha256=<hex> over the raw body).
type APIDispatcher struct {
	apiURL string
	secret []byte
	client *http.Client
}

// NewAPIDispatcher builds the production dispatcher.
func NewAPIDispatcher(apiURL string, secret []byte) *APIDispatcher {
	return &APIDispatcher{
		apiURL: apiURL,
		secret: secret,
		client: &http.Client{Timeout: DefaultDispatchTimeout},
	}
}

// Dispatch implements Dispatcher.
func (d *APIDispatcher) Dispatch(ctx context.Context, sessionID string) (string, string, bool, error) {
	body, err := json.Marshal(map[string]string{"session_id": sessionID})
	if err != nil {
		return "", "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.apiURL+"/internal/tunnel/dispatch", bytes.NewReader(body))
	if err != nil {
		return "", "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Solti-Gateway-Signature", coreauth.SignPayload(d.secret, body))
	resp, err := d.client.Do(req)
	if err != nil {
		return "", "", false, fmt.Errorf("gateway: dispatch lookup: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return "", "", false, fmt.Errorf("gateway: dispatch lookup status %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Dispatched bool   `json:"dispatched"`
		Prompt     string `json:"prompt"`
		RunID      string `json:"run_id"`
		Reason     string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", "", false, fmt.Errorf("gateway: dispatch response: %w", err)
	}
	if !out.Dispatched {
		if transientDispatchReason(out.Reason) {
			return "", "", false, &transientDispatchError{reason: out.Reason}
		}
		return "", "", false, nil
	}
	return out.Prompt, out.RunID, true, nil
}

// dispatchControlFrame is the gateway-issued §9.1 control frame the
// agent runtime consumes (non-"solti" frames relay; this one does not).
func dispatchControlFrame(prompt, runID string) []byte {
	// Struct, not map: the harness's control-frame fast path requires
	// "solti" to be the FIRST key (payload[1:8]), and map marshaling
	// orders keys alphabetically — a map silently produces a frame the
	// worker classifies as payload (found by the live cron leg; the
	// viewers frame was struct-built and always parsed).
	frame, _ := json.Marshal(struct {
		Solti  string `json:"solti"`
		Prompt string `json:"prompt"`
		RunID  string `json:"run_id"`
	}{Solti: "dispatch", Prompt: prompt, RunID: runID})
	return frame
}

// deliverCronDispatch resolves the dispatch for an attached worker and
// queues the control frame (best-effort: the worker may already be
// gone — deliver reports false and the frame is dropped; the API stays
// idempotent so a reconnect re-attempts).
//
// A worker can legitimately attach while the spawn transaction is
// still committing (or during an API hiccup): TRANSIENT lookup
// outcomes (unknown session, session not live) surface as a
// transientDispatchError and are retried within a short bounded window
// before giving up — a real VM agent also boots faster than a slow
// scheduler commit. Permanent outcomes (not cron-linked, already
// dispatched, empty prompt) return ok=false with a nil error and are
// never retried.
func (r *room) deliverCronDispatch(worker *conn) {
	for attempt := 0; attempt < dispatchAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), DefaultDispatchTimeout)
		prompt, runID, ok, err := r.gw.cfg.Dispatcher.Dispatch(ctx, r.id)
		cancel()
		if ok {
			if worker.deliver(outbound{payload: dispatchControlFrame(prompt, runID)}) {
				r.gw.met.GatewayDispatches.Inc()
				r.gw.log.Info("cron prompt dispatched", "session", r.id, "run", runID)
			}
			return
		}
		if err == nil {
			return // permanent: nothing to dispatch, never retry
		}
		r.gw.log.Warn("cron dispatch lookup not final; retrying",
			"session", r.id, "attempt", attempt+1, "of", dispatchAttempts, "err", err)
		time.Sleep(dispatchRetryBackoff)
	}
}

// dispatchAttempts bounds the transient-retry window at join time.
const dispatchAttempts = 4

// dispatchRetryBackoff spaces the transient retries.
const dispatchRetryBackoff = time.Second

// transientDispatchError marks a lookup outcome that may still be
// settling (spawn commit / boot transition) and is worth retrying.
type transientDispatchError struct{ reason string }

func (e *transientDispatchError) Error() string {
	return "gateway: dispatch outcome pending: " + e.reason
}

// transientDispatchReason reports whether the api's "dispatched:false"
// reason means the state may still be settling.
func transientDispatchReason(reason string) bool {
	return reason == "unknown session" || strings.HasPrefix(reason, "session not live")
}
