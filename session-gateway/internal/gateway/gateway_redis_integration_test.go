//go:build integration

// §10.2 cross-pod bridge over REAL Redis Pub/Sub: two Gateway
// instances (pods) connected through RedisBus — viewer WS on pod A
// reaches the worker tunnel on pod B via gw:tunnel:{sessionID}.
// Run via `make test-integration` (boots redis:8-alpine alongside
// postgres and points SOLTI_TEST_REDIS_ADDR at it).
package gateway

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	coreauth "github.com/solti-oss/solti/internal/auth"
	"github.com/solti-oss/solti/internal/redisx"
)

func redisBus(t *testing.T) redisx.Bus {
	t.Helper()
	addr := os.Getenv("SOLTI_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("SOLTI_TEST_REDIS_ADDR not set; run via make test-integration")
	}
	client, err := redisx.New(addr)
	if err != nil {
		t.Fatalf("redis connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client.RedisBus()
}

func TestGatewayCrossPodBridgeRealRedis(t *testing.T) {
	bus := redisBus(t)
	newPod := func(name string) (*Gateway, *httptest.Server) {
		gw, err := New(Config{
			JWTSecret: []byte(testSecret),
			Bus:       bus,
			Origin:    name,
			Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatalf("gateway.New(%s): %v", name, err)
		}
		t.Cleanup(gw.Close)
		srv := httptest.NewServer(gw.Mux())
		t.Cleanup(srv.Close)
		return gw, srv
	}
	_, srvA := newPod("pod-a")
	_, srvB := newPod("pod-b")
	ti, err := coreauth.NewTokenIssuer([]byte(testSecret))
	if err != nil {
		t.Fatal(err)
	}
	session := "sess-redis-bridge-0001"

	// Viewer lands on pod A and sends input before any worker exists.
	viewer := dial(t, wsURL(srvA, PathView, "session="+session), accessToken(t, ti, "user-1"))
	writeFrame(t, viewer, []byte("held-over-redis"), false)

	// Worker attaches on pod B (cross-pod by construction).
	worker := dial(t, wsURL(srvB, PathTunnel, ""), joinToken(t, ti, session))

	// Collect: held frame + viewer-count control must both arrive.
	sawHeld, sawCount := false, false
	deadline := time.Now().Add(5 * time.Second)
	for !(sawHeld && sawCount) && time.Now().Before(deadline) {
		_ = worker.SetReadDeadline(deadline)
		_, payload, err := worker.ReadMessage()
		if err != nil {
			break
		}
		if isControl(payload) {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["solti"] == "viewers" && m["count"].(float64) == 1 {
				sawCount = true
			}
			continue
		}
		if string(payload) == "held-over-redis" {
			sawHeld = true
		}
	}
	if !sawHeld || !sawCount {
		t.Fatalf("redis bridge incomplete: held=%v count1=%v", sawHeld, sawCount)
	}

	// Live bidirectional relay over Redis.
	writeFrame(t, viewer, []byte("vw-live"), false)
	if got, _ := readPayload(t, worker, 5*time.Second); string(got) != "vw-live" {
		t.Fatalf("worker got %q", got)
	}
	writeFrame(t, worker, []byte("wv-live"), false)
	if got, _ := readPayload(t, viewer, 5*time.Second); string(got) != "wv-live" {
		t.Fatalf("viewer got %q", got)
	}

	// Worker death on B reaches A's viewer via the bridge.
	_ = worker.Close()
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = viewer.SetReadDeadline(deadline)
		_, payload, err := viewer.ReadMessage()
		if err != nil {
			break
		}
		if isControl(payload) && string(payload) == `{"solti":"worker_gone"}` {
			return
		}
	}
	t.Fatal("viewer never received worker_gone over the redis bridge")
}
