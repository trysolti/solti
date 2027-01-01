// Live agent legs (G-HARNESS tier 1, claude + codex): run only when
// SOLTI_LIVE_AGENT_IMAGE is set together with the provider key env
// (ANTHROPIC_API_KEY / OPENAI_API_KEY). Mirrors TestHarnessSmokeE2E —
// fake API + fake gateway — but the session container is a real agent
// CLI talking to the real provider, so chat.jsonl v2 must come back
// with **measured** usage (input/output > 0) and the agent's answer.
// Everything else stays on fakes.

package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLiveAgentClaude(t *testing.T) { runLiveAgent(t, "claude", "ANTHROPIC_API_KEY") }

func TestLiveAgentCodex(t *testing.T) { runLiveAgent(t, "codex", "OPENAI_API_KEY") }

func runLiveAgent(t *testing.T, agent, keyEnv string) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: live agent leg skipped")
	}
	image := os.Getenv("SOLTI_LIVE_AGENT_IMAGE")
	if image == "" {
		t.Skip("SOLTI_LIVE_AGENT_IMAGE not set; live agent leg skipped")
	}
	key := os.Getenv(keyEnv)
	if key == "" {
		t.Skipf("%s not set; live agent leg skipped", keyEnv)
	}
	if !dockerAvailable(t) {
		t.Skip("docker daemon unavailable")
	}

	api := newFakeAPI(t)
	gw := newFakeGateway(t)
	wsURL := "ws" + strings.TrimPrefix(gw.srv.URL, "http") + "/tunnel"

	// §6.3: an explicit template entrypoint runs verbatim (no preset
	// flag injection), so the leg must carry the full print-mode
	// invocation — exactly what a real multi-agent template writes.
	var entrypoint []string
	switch agent {
	case "claude":
		entrypoint = BuildInvocation(PresetClaude, SessionSpec{}).Entrypoint
	case "codex":
		entrypoint = BuildInvocation(PresetCodex, SessionSpec{}).Entrypoint
	default:
		t.Fatalf("unknown live agent %q", agent)
	}

	// Provider auth env: this codex build reads CODEX_API_KEY (live
	// leg finding); set both so either naming works.
	env := map[string]string{keyEnv: key}
	if agent == "codex" {
		env["CODEX_API_KEY"] = key
	}

	bundle := map[string]any{
		"session": map[string]any{
			"prompt":          "Reply with exactly: OK",
			"image":           image,
			"entrypoint":      entrypoint,
			"timeout_seconds": 360,
			"env":             env,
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
	if err := os.WriteFile(bundlePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	state, err := Run(ctx, Options{
		BundlePath:        bundlePath,
		APIURL:            api.srv.URL,
		Workspace:         t.TempDir(),
		TunnelURLOverride: wsURL,
		ContainerName:     "solti-live-" + agent + "-" + fmt.Sprint(time.Now().UnixNano()),
		SessionID:         "sess-live-" + agent,
		Log:               slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	if err != nil {
		t.Fatalf("harness run failed: %v", err)
	}
	if state != "completed" {
		t.Fatalf("exit state = %q, want completed", state)
	}
	chat := api.chatSnapshot()
	if len(chat) == 0 {
		t.Fatalf("chat.jsonl never uploaded")
	}
	lines := strings.Split(strings.TrimSpace(string(chat)), "\n")
	if len(lines) < 2 {
		t.Fatalf("chat lines = %d, want >= 2", len(lines))
	}

	// Last assistant line must carry measured usage with real token
	// counts, and the agent must have answered with OK.
	var last struct {
		Role    string `json:"role"`
		Usage   *struct {
			Provenance string `json:"provenance"`
			Input      int64  `json:"input"`
			Output     int64  `json:"output"`
		} `json:"usage"`
		Content struct {
			Blocks []struct {
				Text string `json:"text"`
			} `json:"blocks"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatalf("last chat line: %v (%s)", err, lines[len(lines)-1])
	}
	if last.Role != "assistant" {
		t.Fatalf("last line role = %q, want assistant", last.Role)
	}
	if last.Usage == nil || last.Usage.Provenance != "measured" {
		t.Fatalf("usage = %+v, want measured", last.Usage)
	}
	if last.Usage.Input <= 0 || last.Usage.Output <= 0 {
		t.Fatalf("measured usage token counts = %+v, want > 0", last.Usage)
	}
	joined := ""
	for _, b := range last.Content.Blocks {
		joined += b.Text + "\n"
	}
	if !strings.Contains(joined, "OK") {
		t.Fatalf("assistant answer = %q, want it to contain OK", joined)
	}
	t.Logf("live %s leg ok: %d chat lines, measured usage in=%d out=%d",
		agent, len(lines), last.Usage.Input, last.Usage.Output)
}
