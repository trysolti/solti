// The §7.3 tunnel WSS CLIENT (worker side). The session-gateway
// (session-gateway/internal/gateway) is the server: payload frames are
// relayed verbatim between worker and viewers; gateway→worker CONTROL
// frames are JSON objects carrying the "solti" key —
// {"solti":"viewers","count":N} (mirrored into the §7.3 heartbeat → §8
// idle-kill), {"solti":"dispatch","prompt","run_id"} (§9.1 cron prompt
// auto-dispatch), {"solti":"worker_gone"} (viewer-directed; ignored on
// the worker side). Inbound non-"solti" frames are viewer payloads →
// the session process stdin. Control frames are never relayed to
// viewers, and inbound control-shaped payloads from either side are
// dropped by the server, so the client never sees forgeries.

package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// TunnelEvent is one inbound tunnel delivery for the harness.
type TunnelEvent struct {
	Kind    string // "viewers" | "dispatch" | "payload"
	Viewers int
	Prompt  string
	RunID   string
	Payload []byte
	Binary  bool
}

// Tunnel is the worker-side tunnel connection with reconnect.
type Tunnel struct {
	url       string // wss:// or ws:// (gateway /tunnel)
	joinToken string
	log       *slog.Logger

	events  chan TunnelEvent
	viewers atomic.Int64
	ws      *websocket.Conn
	writeMu sync.Mutex
	dialMu  sync.Mutex
	closed  atomic.Bool
}

// DialTunnel connects the worker tunnel (Authorization: Bearer join
// token; the gateway also accepts ?token= for browser constraints — we
// send the header). Reconnects with backoff until ctx is done; a dead
// tunnel never fails the session (the worker plane degrades to
// callbacks only).
func DialTunnel(ctx context.Context, url, joinToken string, log *slog.Logger) *Tunnel {
	t := &Tunnel{
		url:       url,
		joinToken: joinToken,
		log:       log,
		events:    make(chan TunnelEvent, 64),
	}
	go t.loop(ctx)
	return t
}

// Events exposes the inbound event stream (closed when the tunnel stops).
func (t *Tunnel) Events() <-chan TunnelEvent { return t.events }

// Viewers is the last gateway-reported viewer count (0 before any
// control frame arrives).
func (t *Tunnel) Viewers() int64 { return t.viewers.Load() }

// SendText relays one worker→viewer payload frame (live-only: dropped
// when the tunnel is down — never blocks the session).
func (t *Tunnel) SendText(payload []byte) bool {
	t.dialMu.Lock()
	ws := t.ws
	t.dialMu.Unlock()
	if ws == nil {
		return false
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return ws.WriteMessage(websocket.TextMessage, payload) == nil
}

// Close stops the tunnel loops.
func (t *Tunnel) Close() {
	t.closed.Store(true)
	t.dialMu.Lock()
	ws := t.ws
	t.dialMu.Unlock()
	if ws != nil {
		_ = ws.Close()
	}
}

// loop dials + reads until ctx done or Close; reconnects with backoff.
func (t *Tunnel) loop(ctx context.Context) {
	defer close(t.events)
	backoff := time.Second
	for {
		if t.closed.Load() {
			return
		}
		ws, err := t.dial()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			t.log.Warn("tunnel dial failed; retrying", "err", err, "backoff", backoff.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		t.dialMu.Lock()
		t.ws = ws
		t.dialMu.Unlock()
		t.readLoop(ctx, ws)
		t.dialMu.Lock()
		if t.ws == ws {
			t.ws = nil
		}
		t.dialMu.Unlock()
		_ = ws.Close()
		if ctx.Err() != nil || t.closed.Load() {
			return
		}
	}
}

// dial performs the /tunnel upgrade (Bearer join token; the gateway
// also documents a ?token= fallback for browsers that cannot set
// headers — the harness uses the header).
func (t *Tunnel) dial() (*websocket.Conn, error) {
	dialer := &websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	ws, _, err := dialer.Dial(t.url, http.Header{"Authorization": []string{"Bearer " + t.joinToken}})
	if err != nil {
		return nil, err
	}
	return ws, nil
}

// readLoop pumps gateway frames into events (control frames parsed,
// viewer payloads forwarded verbatim). Pong/read deadlines mirror the
// gateway's ping period (25s ping, 60s pong window).
func (t *Tunnel) readLoop(ctx context.Context, ws *websocket.Conn) {
	_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	ws.SetPongHandler(func(string) error {
		return ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	})
	for {
		msgType, payload, err := ws.ReadMessage()
		if err != nil {
			return
		}
		_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		if kind, ev, handled := parseControl(payload); handled {
			switch kind {
			case "viewers":
				t.viewers.Store(int64(ev.Viewers))
			}
			select {
			case t.events <- ev:
			default: // never block the read loop on a slow consumer
			}
			continue
		}
		select {
		case t.events <- TunnelEvent{Kind: "payload", Payload: payload, Binary: msgType == websocket.BinaryMessage}:
		default:
		}
	}
}

// parseControl recognizes gateway control frames ({"solti":…} JSON).
func parseControl(payload []byte) (string, TunnelEvent, bool) {
	if len(payload) < 9 || payload[0] != '{' || string(payload[1:8]) != `"solti"` || payload[8] != ':' {
		return "", TunnelEvent{}, false
	}
	var ctrl struct {
		Solti  string `json:"solti"`
		Count  int    `json:"count"`
		Prompt string `json:"prompt"`
		RunID  string `json:"run_id"`
	}
	if err := json.Unmarshal(payload, &ctrl); err != nil {
		return "", TunnelEvent{}, false
	}
	switch ctrl.Solti {
	case "viewers":
		return "viewers", TunnelEvent{Kind: "viewers", Viewers: ctrl.Count}, true
	case "dispatch":
		return "dispatch", TunnelEvent{Kind: "dispatch", Prompt: ctrl.Prompt, RunID: ctrl.RunID}, true
	case "worker_gone":
		// Viewer-directed; the worker side ignores it.
		return "worker_gone", TunnelEvent{}, true
	}
	// Unknown future control kinds are dropped, never relayed into the
	// session's stdin (defense in depth; the gateway already drops
	// inbound control-shaped payloads).
	return "", TunnelEvent{}, true
}

// TunnelURL converts an http(s) base URL + path into the tunnel WSS URL
// when the bundle carries no explicit ws_url.
func TunnelURL(baseURL string) string {
	scheme := "wss"
	if len(baseURL) >= 7 && baseURL[:7] == "http://" {
		scheme, baseURL = "ws", baseURL[7:]
	} else if len(baseURL) >= 8 && baseURL[:8] == "https://" {
		baseURL = baseURL[8:]
	}
	return fmt.Sprintf("%s://%s/tunnel", scheme, strings.TrimRight(baseURL, "/"))
}
