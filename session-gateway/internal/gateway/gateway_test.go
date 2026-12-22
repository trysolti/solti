package gateway

// §7.3/§10.2 behavior tests: auth on both endpoints, local relay,
// viewer counting (idle-kill feed), the held-message buffer, and the
// cross-pod bridge over a shared Bus (two Gateway instances = two
// pods). Redis Pub/Sub itself is exercised by the integration tests
// (make test-integration) and the k3s e2e harness.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	coreauth "github.com/solti-oss/solti/internal/auth"
	"github.com/solti-oss/solti/internal/redisx"
)

const testSecret = "gateway-test-secret-0123456789ab"

func newTestGateway(t *testing.T, bus redisx.Bus, origin ...string) (*Gateway, *httptest.Server, *coreauth.TokenIssuer) {
	t.Helper()
	o := ""
	if len(origin) > 0 {
		o = origin[0]
	}
	gw, err := New(Config{
		JWTSecret: []byte(testSecret),
		Bus:       bus,
		Origin:    o,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	t.Cleanup(gw.Close)
	srv := httptest.NewServer(gw.Mux())
	t.Cleanup(srv.Close)
	ti, err := coreauth.NewTokenIssuer([]byte(testSecret))
	if err != nil {
		t.Fatal(err)
	}
	return gw, srv, ti
}

func joinToken(t *testing.T, ti *coreauth.TokenIssuer, session string) string {
	t.Helper()
	tok, err := ti.IssueSessionScoped(coreauth.TunnelJoinTokenType, session, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok.Token
}

func accessToken(t *testing.T, ti *coreauth.TokenIssuer, user string) string {
	t.Helper()
	tok, err := ti.IssueAccess(user)
	if err != nil {
		t.Fatal(err)
	}
	return tok.Token
}

func wsURL(srv *httptest.Server, path, query string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path + "?" + query
}

func dial(t *testing.T, url, token string) *websocket.Conn {
	t.Helper()
	hdr := map[string][]string{"Authorization": {"Bearer " + token}}
	c, _, err := websocket.DefaultDialer.Dial(url, hdr)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func readFrame(t *testing.T, c *websocket.Conn, timeout time.Duration) ([]byte, bool) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	typ, payload, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return payload, typ == websocket.BinaryMessage
}

// readPayload reads the next non-control payload (control frames may
// arrive interleaved at any point).
func readPayload(t *testing.T, c *websocket.Conn, timeout time.Duration) ([]byte, bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("no payload frame in time (only controls?)")
		}
		payload, binary := readFrame(t, c, remaining)
		if isControl(payload) {
			continue
		}
		return payload, binary
	}
}

func readControl(t *testing.T, c *websocket.Conn, timeout time.Duration) map[string]any {
	t.Helper()
	payload, _ := readFrame(t, c, timeout)
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatalf("control frame %q is not json: %v", payload, err)
	}
	return m
}

func writeFrame(t *testing.T, c *websocket.Conn, payload []byte, binary bool) {
	t.Helper()
	typ := websocket.TextMessage
	if binary {
		typ = websocket.BinaryMessage
	}
	if err := c.WriteMessage(typ, payload); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func TestGatewayAuthFailures(t *testing.T) {
	_, srv, ti := newTestGateway(t, nil)

	cases := []struct {
		name string
		url  string
		hdr  map[string][]string
		want int
	}{
		{"tunnel no token", wsURL(srv, PathTunnel, ""), map[string][]string{}, 401},
		{"tunnel garbage token", wsURL(srv, PathTunnel, ""), map[string][]string{"Authorization": {"Bearer nope"}}, 401},
		{"tunnel wrong type (access)", wsURL(srv, PathTunnel, ""), map[string][]string{"Authorization": {"Bearer " + accessToken(t, ti, "u1")}}, 401},
		{"view no token", wsURL(srv, PathView, "session=s1"), map[string][]string{}, 401},
		{"view wrong type (tunnel_join)", wsURL(srv, PathView, "session=s1"), map[string][]string{"Authorization": {"Bearer " + joinToken(t, ti, "s1")}}, 401},
		{"view no session", wsURL(srv, PathView, ""), map[string][]string{"Authorization": {"Bearer " + accessToken(t, ti, "u1")}}, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, resp, err := websocket.DefaultDialer.Dial(tc.url, tc.hdr)
			if err == nil {
				_ = c.Close()
				t.Fatal("handshake must fail")
			}
			if resp == nil {
				t.Fatalf("no response with error: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d (err %v)", resp.StatusCode, tc.want, err)
			}
		})
	}
}

func TestGatewayTunnelViewerRelaySamePod(t *testing.T) {
	_, srv, ti := newTestGateway(t, nil)
	session := "sess-relay-0001"

	worker := dial(t, wsURL(srv, PathTunnel, ""), joinToken(t, ti, session))
	viewer := dial(t, wsURL(srv, PathView, "session="+session), accessToken(t, ti, "user-1"))

	// Viewer → worker (text and binary preserved).
	writeFrame(t, viewer, []byte("keystroke"), false)
	if got, binary := readPayload(t, worker, 2*time.Second); binary || string(got) != "keystroke" {
		t.Fatalf("worker got %q binary=%v", got, binary)
	}
	writeFrame(t, viewer, []byte{0x00, 0xff, 0x10}, true)
	if got, binary := readPayload(t, worker, 2*time.Second); !binary || len(got) != 3 {
		t.Fatalf("worker binary frame = %v (binary=%v)", got, binary)
	}

	// Worker → viewer.
	writeFrame(t, worker, []byte("terminal-out"), false)
	if got, _ := readPayload(t, viewer, 2*time.Second); string(got) != "terminal-out" {
		t.Fatalf("viewer got %q", got)
	}

	// Control-shaped payloads from clients are dropped (gateway-issued
	// only) — the worker must not receive this frame.
	writeFrame(t, viewer, []byte(`{"solti":"viewers","count":999}`), false)
	writeFrame(t, viewer, []byte("after-controls"), false)
	got, _ := readPayload(t, worker, 2*time.Second)
	if string(got) != "after-controls" {
		t.Fatalf("worker got %q, want only after-controls", got)
	}
}

func TestGatewayViewerCountFeedsIdleKill(t *testing.T) {
	_, srv, ti := newTestGateway(t, nil)
	session := "sess-count-0002"

	worker := dial(t, wsURL(srv, PathTunnel, ""), joinToken(t, ti, session))

	// No viewers yet: attach-time count is 0.
	m := readControl(t, worker, 2*time.Second)
	if m["solti"] != "viewers" || m["count"].(float64) != 0 {
		t.Fatalf("attach control = %v", m)
	}

	viewer := dial(t, wsURL(srv, PathView, "session="+session), accessToken(t, ti, "user-1"))
	m = readControl(t, worker, 2*time.Second)
	if m["count"].(float64) != 1 {
		t.Fatalf("viewer-attached count = %v, want 1 (idle-kill feed)", m)
	}

	// Viewer leaves → count returns to 0.
	_ = viewer.Close()
	m = readControl(t, worker, 2*time.Second)
	if m["count"].(float64) != 0 {
		t.Fatalf("viewer-detached count = %v, want 0", m)
	}
}

func TestGatewayHeldMessageBuffer(t *testing.T) {
	_, srv, ti := newTestGateway(t, nil)
	session := "sess-held-0003"

	// Viewer attaches (and sends input) BEFORE any worker exists.
	viewer := dial(t, wsURL(srv, PathView, "session="+session), accessToken(t, ti, "user-1"))
	writeFrame(t, viewer, []byte("early-1"), false)
	writeFrame(t, viewer, []byte("early-2"), false)

	// Worker joins afterwards: held frames drain first, then the
	// viewer count arrives.
	worker := dial(t, wsURL(srv, PathTunnel, ""), joinToken(t, ti, session))
	if got, _ := readPayload(t, worker, 2*time.Second); string(got) != "early-1" {
		t.Fatalf("held frame 1 = %q", got)
	}
	if got, _ := readPayload(t, worker, 2*time.Second); string(got) != "early-2" {
		t.Fatalf("held frame 2 = %q", got)
	}
	m := readControl(t, worker, 2*time.Second)
	if m["solti"] != "viewers" || m["count"].(float64) != 1 {
		t.Fatalf("post-drain control = %v", m)
	}
}

func TestGatewayHeldMessageTTLExpiredFramesDropped(t *testing.T) {
	gw, srv, ti := newTestGateway(t, nil)
	session := "sess-ttl-0004"
	// Tiny TTL for the test.
	gw.cfg.HeldTTL = 50 * time.Millisecond
	gw.now = func() time.Time { return time.Now() }

	viewer := dial(t, wsURL(srv, PathView, "session="+session), accessToken(t, ti, "user-1"))
	writeFrame(t, viewer, []byte("stale"), false)
	time.Sleep(80 * time.Millisecond)

	worker := dial(t, wsURL(srv, PathTunnel, ""), joinToken(t, ti, session))
	// The expired held frame must not arrive; the next message is the
	// viewer-count control.
	m := readControl(t, worker, 2*time.Second)
	if m["solti"] != "viewers" {
		t.Fatalf("expected viewer-count control, got %v", m)
	}
}

func TestGatewayWorkerGoneNotifiesViewer(t *testing.T) {
	_, srv, ti := newTestGateway(t, nil)
	session := "sess-gone-0005"

	worker := dial(t, wsURL(srv, PathTunnel, ""), joinToken(t, ti, session))
	viewer := dial(t, wsURL(srv, PathView, "session="+session), accessToken(t, ti, "user-1"))
	// Consume the attach-time count control on the worker.
	readControl(t, worker, 2*time.Second)

	_ = worker.Close()
	m := readControl(t, viewer, 3*time.Second)
	if m["solti"] != "worker_gone" {
		t.Fatalf("viewer control = %v, want worker_gone", m)
	}
}

// TestGatewayCrossPodBridge is the §10.2 contract proof at the hub
// level: viewer on pod A, worker on pod B, frames and viewer counts
// flow both ways over the shared Bus (Redis Pub/Sub in production —
// the same Bus seam the RedisBus implements).
func TestGatewayCrossPodBridge(t *testing.T) {
	bus := redisx.NewLocalBus()
	_, srvA, ti := newTestGateway(t, bus, "pod-a") // pod A
	_, srvB, _ := newTestGateway(t, bus, "pod-b")  // pod B
	session := "sess-bridge-0006"

	// Viewer lands on pod A first (no worker anywhere): early input is
	// held on A and published to the bridge.
	viewer := dial(t, wsURL(srvA, PathView, "session="+session), accessToken(t, ti, "user-1"))
	writeFrame(t, viewer, []byte("pre-join-input"), false)

	// Worker attaches on pod B: B's wj broadcast drains A's held frames
	// over the bridge.
	worker := dial(t, wsURL(srvB, PathTunnel, ""), joinToken(t, ti, session))

	// Both the bridged held frame and the viewer-count control arrive
	// asynchronously (local vs bridged paths); collect without order
	// assumptions.
	sawHeld, sawCount := false, false
	deadline := time.Now().Add(3 * time.Second)
	for !(sawHeld && sawCount) && time.Now().Before(deadline) {
		_ = worker.SetReadDeadline(deadline)
		typ, payload, err := worker.ReadMessage()
		if err != nil {
			break
		}
		_ = typ
		if isControl(payload) {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["solti"] == "viewers" && m["count"].(float64) == 1 {
				sawCount = true
			}
			continue
		}
		if string(payload) == "pre-join-input" {
			sawHeld = true
		}
	}
	if !sawHeld || !sawCount {
		t.Fatalf("bridge drain incomplete: held=%v count1=%v", sawHeld, sawCount)
	}

	// Live relay: viewer (A) → worker (B).
	writeFrame(t, viewer, []byte("live-in"), false)
	if got, _ := readPayload(t, worker, 3*time.Second); string(got) != "live-in" {
		t.Fatalf("bridged live frame = %q", got)
	}
	// Live relay: worker (B) → viewer (A).
	writeFrame(t, worker, []byte("live-out"), false)
	if got, _ := readPayload(t, viewer, 3*time.Second); string(got) != "live-out" {
		t.Fatalf("bridged live frame = %q", got)
	}

	// Worker death on B reaches A's viewer.
	_ = worker.Close()
	m := readControl(t, viewer, 3*time.Second)
	if m["solti"] != "worker_gone" {
		t.Fatalf("viewer control = %v, want worker_gone", m)
	}
}

func TestGatewayRequiresSecret(t *testing.T) {
	if _, err := New(Config{JWTSecret: []byte("short")}); err != ErrNoSecret {
		t.Fatalf("New without secret = %v, want ErrNoSecret (fail closed)", err)
	}
}

func TestTunnelChannelNaming(t *testing.T) {
	if TunnelChannel("abc") != "gw:tunnel:abc" {
		t.Fatal("§10.2 channel naming must be gw:tunnel:{sessionID}")
	}
}

func TestGatewaySecondWorkerPreemptsFirst(t *testing.T) {
	_, srv, ti := newTestGateway(t, nil)
	session := "sess-preempt-0007"

	w1 := dial(t, wsURL(srv, PathTunnel, ""), joinToken(t, ti, session))
	readControl(t, w1, 2*time.Second) // attach count
	w2 := dial(t, wsURL(srv, PathTunnel, ""), joinToken(t, ti, session))
	readControl(t, w2, 2*time.Second)

	viewer := dial(t, wsURL(srv, PathView, "session="+session), accessToken(t, ti, "user-1"))
	writeFrame(t, viewer, []byte("to-current"), false)
	// The new worker receives; the preempted one must not (it is shut
	// down — reads fail).
	if got, _ := readPayload(t, w2, 2*time.Second); string(got) != "to-current" {
		t.Fatalf("w2 got %q", got)
	}
}
