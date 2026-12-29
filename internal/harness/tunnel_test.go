package harness

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeGateway is a minimal session-gateway wire-protocol server for
// client tests (the real gateway covers the server side in its own
// package; the harness may not import another subtree's internal
// packages). It speaks exactly the §7.3 frames: Bearer join on
// /tunnel, Bearer/viewer on /view, verbatim relay both ways, and
// gateway-issued {"solti":…} control frames.
type fakeGateway struct {
	srv *httptest.Server

	mu      sync.Mutex
	workers []*websocket.Conn
	viewers []*websocket.Conn
	joined  bool // worker attached at least once
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	fg := &fakeGateway{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tunnel", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer join-tok" {
			http.Error(w, "bad join", http.StatusUnauthorized)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		fg.mu.Lock()
		fg.workers = append(fg.workers, ws)
		fg.joined = true
		viewers := append([]*websocket.Conn(nil), fg.viewers...)
		fg.mu.Unlock()
		// Viewer-count control frame on attach (the real gateway does
		// the same: pushViewerCount on attach).
		if len(viewers) > 0 {
			_ = ws.WriteMessage(websocket.TextMessage, marshalControl("viewers", len(viewers), ""))
		}
		fg.pump(ws, fg.relayToViewers)
	})
	mux.HandleFunc("GET /view", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		fg.mu.Lock()
		fg.viewers = append(fg.viewers, ws)
		workers := append([]*websocket.Conn(nil), fg.workers...)
		fg.mu.Unlock()
		for _, wk := range workers {
			_ = wk.WriteMessage(websocket.TextMessage, marshalControl("viewers", len(fg.viewers), ""))
		}
		fg.pump(ws, fg.relayToWorkers)
	})
	fg.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		fg.srv.Close()
		fg.mu.Lock()
		for _, ws := range append(append([]*websocket.Conn{}, fg.workers...), fg.viewers...) {
			_ = ws.Close()
		}
		fg.mu.Unlock()
	})
	return fg
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// marshalControl mirrors the real gateway's struct-ordered frames (the
// "solti" key MUST come first — the wire check is a 9-byte prefix test).
func marshalControl(kind string, count int, prompt string) []byte {
	if kind == "dispatch" {
		raw, _ := json.Marshal(struct {
			Solti  string `json:"solti"`
			Prompt string `json:"prompt"`
			RunID  string `json:"run_id"`
		}{Solti: "dispatch", Prompt: prompt, RunID: "r1"})
		return raw
	}
	raw, _ := json.Marshal(struct {
		Solti string `json:"solti"`
		Count int    `json:"count"`
	}{Solti: kind, Count: count})
	return raw
}

func (fg *fakeGateway) pump(ws *websocket.Conn, route func([]byte)) {
	for {
		msgType, payload, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if msgType == websocket.TextMessage && isControlShape(payload) {
			continue // server drops inbound control-shaped payloads
		}
		route(payload)
	}
}

func (fg *fakeGateway) relayToViewers(payload []byte) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	for _, v := range fg.viewers {
		_ = v.WriteMessage(websocket.TextMessage, payload)
	}
}

func (fg *fakeGateway) relayToWorkers(payload []byte) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	for _, wk := range fg.workers {
		_ = wk.WriteMessage(websocket.TextMessage, payload)
	}
}

// PushDispatch emits the §9.1 solti:dispatch control frame.
func (fg *fakeGateway) PushDispatch(prompt string) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	for _, wk := range fg.workers {
		_ = wk.WriteMessage(websocket.TextMessage, marshalControl("dispatch", 0, prompt))
	}
}

// isControlShape mirrors the gateway's isControl ({"solti": prefix).
func isControlShape(payload []byte) bool {
	return len(payload) >= 9 && payload[0] == '{' &&
		string(payload[1:8]) == `"solti"` && payload[8] == ':'
}

func (fg *fakeGateway) joined1() bool {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.joined
}

// The tunnel client against a wire-faithful gateway: worker payload →
// viewer, viewer payload → worker events, viewer-count mirror,
// solti:dispatch surfacing, and join-token header enforcement.
func TestTunnelRoundTrip(t *testing.T) {
	fg := newFakeGateway(t)
	wsURL := "ws" + strings.TrimPrefix(fg.srv.URL, "http") + "/tunnel"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log := slog.New(slog.DiscardHandler)
	tunnel := DialTunnel(ctx, wsURL, "join-tok", log)
	defer tunnel.Close()

	// Deterministic order: wait for the worker attach, then the viewer —
	// the gateway pushes the viewers control frame to already-attached
	// workers only.
	deadline := time.Now().Add(5 * time.Second)
	for !fg.joined1() {
		if time.Now().After(deadline) {
			t.Fatalf("worker never joined the fake gateway")
		}
		time.Sleep(20 * time.Millisecond)
	}

	viewWS, _, err := (&websocket.Dialer{HandshakeTimeout: 5 * time.Second}).Dial(
		"ws"+strings.TrimPrefix(fg.srv.URL, "http")+"/view", nil)
	if err != nil {
		t.Fatalf("viewer dial: %v", err)
	}
	defer viewWS.Close()

	// Worker attach + viewer attach → viewers control frame → mirror.
	waitViewers(t, tunnel, 1)

	// Worker → viewer relay.
	if !tunnel.SendText([]byte("hello from worker")) {
		t.Fatalf("worker send failed")
	}
	viewWS.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, got, err := viewWS.ReadMessage()
	if err != nil || string(got) != "hello from worker" {
		t.Fatalf("viewer got %q, err %v; want hello frame", got, err)
	}

	// Viewer → worker: payload event on the client.
	if err := viewWS.WriteMessage(websocket.TextMessage, []byte("hello from viewer")); err != nil {
		t.Fatalf("viewer send: %v", err)
	}
	waitEvent(t, tunnel, "payload", "hello from viewer")

	// solti:dispatch control frame → client dispatch event.
	fg.PushDispatch("run the cron job")
	waitDispatch(t, tunnel, "run the cron job")
}

// A rejected join token must fail the handshake (the client retries in
// the background; it must not surface garbage frames).
func TestTunnelRejectsBadJoin(t *testing.T) {
	fg := newFakeGateway(t)
	wsURL := "ws" + strings.TrimPrefix(fg.srv.URL, "http") + "/tunnel"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tunnel := DialTunnel(ctx, wsURL, "wrong-token", slog.New(slog.DiscardHandler))
	defer tunnel.Close()
	select {
	case ev, ok := <-tunnel.Events():
		if ok {
			t.Fatalf("no events expected before a good join; got %+v", ev)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

func waitViewers(t *testing.T, tunnel *Tunnel, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if tunnel.Viewers() == want {
			return
		}
		select {
		case ev, ok := <-tunnel.Events():
			if !ok {
				t.Fatalf("tunnel events closed waiting for viewers")
			}
			_ = ev
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("Viewers() never reached %d (have %d)", want, tunnel.Viewers())
}

func waitEvent(t *testing.T, tunnel *Tunnel, kind, wantPayload string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case ev, ok := <-tunnel.Events():
			if !ok {
				t.Fatalf("tunnel events closed waiting for %s", kind)
			}
			if ev.Kind == kind && string(ev.Payload) == wantPayload {
				return
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("never received %s event %q", kind, wantPayload)
}

func waitDispatch(t *testing.T, tunnel *Tunnel, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case ev, ok := <-tunnel.Events():
			if !ok {
				t.Fatalf("tunnel events closed waiting for dispatch")
			}
			if ev.Kind == "dispatch" && ev.Prompt == want && ev.RunID == "r1" {
				return
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("never received dispatch %q", want)
}

// Control-frame parser table: the gateway control frames and the
// control-lookalike payload that must stay a payload.
func TestParseControl(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		kind    string
		evKind  string // expected TunnelEvent.Kind (empty = ignored/dropped)
		viewers int
		prompt  string
	}{
		{"viewers", `{"solti":"viewers","count":3}`, "viewers", "viewers", 3, ""},
		{"dispatch", `{"solti":"dispatch","prompt":"run tests","run_id":"r1"}`, "dispatch", "dispatch", 0, "run tests"},
		{"worker_gone", `{"solti":"worker_gone"}`, "worker_gone", "", 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, ev, handled := parseControl([]byte(tc.payload))
			if !handled || kind != tc.kind || ev.Kind != tc.evKind || ev.Viewers != tc.viewers || ev.Prompt != tc.prompt {
				t.Fatalf("parseControl = %q %+v handled=%v", kind, ev, handled)
			}
		})
	}
	// "solti":"x" parses as JSON but is an unknown control kind: dropped
	// (never relayed), surfaced with an empty kind.
	kind, _, handled := parseControl([]byte(`{"solti":"x"}`))
	if !handled || kind != "" {
		t.Fatalf(`unknown control: handled=%v kind=%q`, handled, kind)
	}
	// A payload whose first bytes mimic the control shape but invalid
	// JSON must NOT be treated as control (relayed verbatim).
	if _, _, handled := parseControl([]byte(`{"solti":`)); handled {
		t.Fatalf("malformed control lookalike must stay payload")
	}
}

func TestTunnelURLConversion(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.example.com":  "wss://api.example.com/tunnel",
		"http://localhost:8080":    "ws://localhost:8080/tunnel",
		"https://api.example.com/": "wss://api.example.com/tunnel",
	} {
		if got := TunnelURL(in); got != want {
			t.Fatalf("TunnelURL(%q) = %q, want %q", in, got, want)
		}
	}
}
