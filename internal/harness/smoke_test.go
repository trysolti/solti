// G-HARNESS smoke: the harness against a fake API (httptest) + a wire
// faithful fake gateway + a real alpine echo container. Runs when the
// local docker daemon is reachable and the alpine image is pullable;
// skips otherwise (prints the exact manual command).
package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// dockerAvailable probes the daemon.
func dockerAvailable(t *testing.T) bool {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		return false
	}
	return exec.Command("docker", "info").Run() == nil
}

// ensureAlpine pulls the alpine image (skip the test when offline).
func ensureAlpine(t *testing.T) {
	t.Helper()
	if exec.Command("docker", "image", "inspect", "alpine:latest").Run() == nil {
		return
	}
	pull := exec.Command("docker", "pull", "alpine:latest")
	out, err := pull.CombinedOutput()
	if err != nil {
		t.Skipf("alpine pull failed (run manually: docker pull alpine:latest): %v: %s", err, strings.TrimSpace(string(out)))
	}
}

// fakeAPI captures the §7.3 callbacks and the presigned upload channel.
type fakeAPI struct {
	srv *httptest.Server

	mu           sync.Mutex
	finish       map[string]string
	chatLog      []byte
	works        []byte
	artifactRefs []string
	starts       int
	metrics      []map[string]any
	heartbeats   []map[string]any
	artifacts    map[string][]byte // ref → uploaded bytes
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	fa := &fakeAPI{finish: map[string]string{}}
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.HandleFunc("POST /internal/vm/start", func(w http.ResponseWriter, _ *http.Request) {
		fa.mu.Lock()
		fa.starts++
		fa.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /internal/vm/metrics", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		fa.mu.Lock()
		fa.metrics = append(fa.metrics, body)
		fa.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /internal/vm/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		fa.mu.Lock()
		fa.heartbeats = append(fa.heartbeats, body)
		fa.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /internal/vm/artifact", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
			Mime string `json:"mime"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		ref := "ws/sess/artifacts/" + req.Name
		writeJSONMap(w, map[string]string{"put_url": fa.srv.URL + "/put/artifact?ref=" + ref, "ref": ref})
	})
	mux.HandleFunc("PUT /put/artifact", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fa.mu.Lock()
		if fa.artifacts == nil {
			fa.artifacts = map[string][]byte{}
		}
		fa.artifacts[r.URL.Query().Get("ref")] = body
		fa.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /internal/vm/logs", ok)
	mux.HandleFunc("POST /internal/vm/finish", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		fa.mu.Lock()
		for k, v := range body {
			fa.finish[k] = v
		}
		fa.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("PUT /put/chat", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fa.mu.Lock()
		fa.chatLog = body
		fa.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("PUT /put/workspace", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fa.mu.Lock()
		fa.works = body
		fa.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	fa.srv = httptest.NewServer(mux)
	t.Cleanup(fa.srv.Close)
	return fa
}

func (fa *fakeAPI) finishSnapshot() map[string]string {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return map[string]string{"exit_state": fa.finish["exit_state"], "error": fa.finish["error"]}
}

func (fa *fakeAPI) chatSnapshot() []byte {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return fa.chatLog
}

func (fa *fakeAPI) workspaceSnapshot() []byte {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return fa.works
}

// metricsSnapshots returns the posted §9.4 usage payloads.
func (fa *fakeAPI) metricsSnapshots() []map[string]any {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return append([]map[string]any{}, fa.metrics...)
}

// heartbeatBodies returns the posted heartbeat bodies (turn_running mirror).
func (fa *fakeAPI) heartbeatBodies() []map[string]any {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return append([]map[string]any{}, fa.heartbeats...)
}

// writeJSONMap is a tiny helper for the fake endpoints above.
func writeJSONMap(w http.ResponseWriter, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func TestHarnessSmokeE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: docker smoke skipped")
	}
	if !dockerAvailable(t) {
		t.Skip("docker daemon unavailable (run manually: go test ./internal/harness/ -run TestHarnessSmokeE2E)")
	}
	ensureAlpine(t)

	api := newFakeAPI(t)
	gw := newFakeGateway(t)
	wsURL := "ws" + strings.TrimPrefix(gw.srv.URL, "http") + "/tunnel"

	// Wire-faithful viewer: watch the live stdout relay.
	viewWS, _, err := (&websocket.Dialer{HandshakeTimeout: 5 * time.Second}).Dial(
		"ws"+strings.TrimPrefix(gw.srv.URL, "http")+"/view", nil)
	if err != nil {
		t.Fatalf("viewer dial: %v", err)
	}
	defer viewWS.Close()

	bundle := map[string]any{
		"session": map[string]any{
			"prompt":          "say the thing",
			"image":           "alpine:latest",
			"args":            []string{"echo", "hello from solti"},
			"timeout_seconds": 120,
			"env":             map[string]string{"SMOKE": "1"},
		},
		"workspace_put_url": api.srv.URL + "/put/workspace",
		"workspace_get_url": api.srv.URL + "/put/workspace-missing",
		"chat_log_put_url":  api.srv.URL + "/put/chat",
		"artifacts_prefix":  "ws/sess/artifacts",
		"tunnel":            map[string]any{"join_token": "join-tok", "ws_url": wsURL},
		"callback_token":    "cb",
	}
	raw, _ := json.Marshal(bundle)
	bundlePath := t.TempDir() + "/bundle.json"
	// 0600 like soltivm-init's write (§7.2).
	if err := os.WriteFile(bundlePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	state, err := Run(ctx, Options{
		BundlePath:        bundlePath,
		APIURL:            api.srv.URL,
		Workspace:         t.TempDir(),
		TunnelURLOverride: wsURL,
		ContainerName:     "solti-smoke-" + fmt.Sprint(time.Now().UnixNano()),
		SessionID:         "sess-smoke",
		Log:               slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err != nil {
		t.Fatalf("harness run failed: %v", err)
	}
	if state != "completed" {
		t.Fatalf("exit state = %q, want completed", state)
	}

	// §7.3 finish callback with exit_state.
	finish := api.finishSnapshot()
	if finish["exit_state"] != "completed" || finish["error"] != "" {
		t.Fatalf("finish = %v", finish)
	}

	// chat.jsonl v2 uploaded: user line + assistant line with estimated usage.
	chat := api.chatSnapshot()
	if len(chat) == 0 {
		t.Fatalf("chat.jsonl never uploaded")
	}
	lines := strings.Split(strings.TrimSpace(string(chat)), "\n")
	if len(lines) != 2 {
		t.Fatalf("chat lines = %d (%s), want 2", len(lines), chat)
	}
	var user struct {
		Seq           int    `json:"seq"`
		Role          string `json:"role"`
		FormatVersion int    `json:"format_version"`
		Content       struct {
			Blocks []map[string]any `json:"blocks"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &user); err != nil {
		t.Fatalf("user line: %v", err)
	}
	if user.Seq != 1 || user.Role != "user" || user.FormatVersion != 2 || user.Content.Blocks[0]["text"] != "say the thing" {
		t.Fatalf("user line wrong: %+v", user)
	}
	var assistant struct {
		Role  string `json:"role"`
		Usage *struct {
			Provenance string `json:"provenance"`
			Output     int64  `json:"output"`
		} `json:"usage"`
		Content struct {
			Blocks []map[string]any `json:"blocks"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &assistant); err != nil {
		t.Fatalf("assistant line: %v", err)
	}
	if assistant.Role != "assistant" || assistant.Content.Blocks[0]["text"] != "hello from solti" {
		t.Fatalf("assistant line wrong: %+v", assistant)
	}
	if assistant.Usage == nil || assistant.Usage.Provenance != ProvenanceEstimated || assistant.Usage.Output == 0 {
		t.Fatalf("assistant usage wrong: %+v", assistant.Usage)
	}

	// Live viewer saw the stdout frame (§7.3 relay).
	viewWS.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, got, err := viewWS.ReadMessage()
	if err != nil || !strings.Contains(string(got), "hello from solti") {
		t.Fatalf("viewer frame = %q, err %v", got, err)
	}

	// Workspace sync landed (§7.1).
	if len(api.workspaceSnapshot()) == 0 {
		t.Fatalf("workspace.tgz never uploaded")
	}
}
