package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadBundleSessionSpec(t *testing.T) {
	bundle := map[string]any{
		"session": map[string]any{
			"prompt":          "summarize",
			"system_prompt":   "be terse",
			"model":           "gpt-4.1",
			"model_provider":  "openai",
			"image":           "ghcr.io/solti-oss/agent-image:1.5.2",
			"entrypoint":      []string{"pi"},
			"args":            []string{"--verbose"},
			"timeout_seconds": 3600,
			// W13 will resolve ${secrets.NAME} at dispatch; today a stored
			// template carries the §12 sealed box the VM cannot open.
			"env":  map[string]any{"sealed": true, "value": "box"},
			"cron": map[string]any{"session_id": "cron-1", "run_id": "run-1"},
		},
		"workspace_put_url":   "https://storage/put",
		"workspace_get_url":   "https://storage/get",
		"chat_log_put_url":    "https://storage/chat",
		"artifacts_prefix":    "ws/sess-1/artifacts",
		"tunnel":              map[string]any{"join_token": "join", "ws_url": "wss://gw/tunnel"},
		"callback_token":      "cb",
		"registry_pull_creds": map[string]any{"username": "u", "password": "p", "registry": "reg.example"},
	}
	raw, _ := json.Marshal(bundle)
	path := filepath.Join(t.TempDir(), "bundle.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := LoadBundle(path)
	if err != nil {
		t.Fatalf("LoadBundle: %v", err)
	}
	spec, err := b.SessionSpec()
	if err != nil {
		t.Fatalf("SessionSpec: %v", err)
	}
	if spec.Prompt != "summarize" || spec.SystemPrompt != "be terse" || spec.Model != "gpt-4.1" {
		t.Fatalf("spec wrong: %+v", spec)
	}
	if len(spec.Entrypoint) != 1 || spec.Entrypoint[0] != "pi" || len(spec.Args) != 1 {
		t.Fatalf("entrypoint/args wrong: %v %v", spec.Entrypoint, spec.Args)
	}
	if spec.Env != nil {
		t.Fatalf("sealed env must not resolve on the VM: %+v", spec.Env)
	}
	if !spec.CronLinked {
		t.Fatalf("cron-linked session not detected")
	}
	if b.Tunnel.JoinToken != "join" || b.Tunnel.WSURL != "wss://gw/tunnel" || b.CallbackToken != "cb" {
		t.Fatalf("tunnel/callback wrong: %+v", b.Tunnel)
	}
	if b.ArtifactsPrefix != "ws/sess-1/artifacts" {
		t.Fatalf("artifacts prefix wrong: %q", b.ArtifactsPrefix)
	}
	creds := b.Registry()
	if creds == nil || creds.Username != "u" || creds.Registry != "reg.example" {
		t.Fatalf("registry creds wrong: %+v", creds)
	}
}

func TestSessionSpecPlaintextEnv(t *testing.T) {
	// Templates without sealing (e.g. hand-built bundles/tests) resolve
	// plaintext env directly.
	raw, _ := json.Marshal(map[string]any{
		"session": map[string]any{
			"prompt": "p",
			"env":    map[string]string{"K": "V"},
		},
	})
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	spec, err := b.SessionSpec()
	if err != nil {
		t.Fatal(err)
	}
	if spec.Env["K"] != "V" {
		t.Fatalf("plaintext env wrong: %+v", spec.Env)
	}
	if spec.CronLinked {
		t.Fatalf("plain session must not be cron-linked")
	}
}

func TestLoadBundleMissing(t *testing.T) {
	if _, err := LoadBundle(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Fatalf("missing bundle must fail")
	}
}
