// §7.2 bootstrap bundle (written 0600 by soltivm-init at
// /run/solti/bootstrap-bundle.json). The harness is its sibling: it
// consumes the bundle and speaks the rest of the worker plane.

package harness

import (
	"encoding/json"
	"fmt"
	"os"
)

// BundlePath is the default bundle location (matches soltivm-init).
const BundlePath = "/run/solti/bootstrap-bundle.json"

// RegistryPullCreds mirrors api/internal/server.RegistryCreds (§3.4,
// short-lived pull credentials inside the bundle).
type RegistryPullCreds struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Registry string `json:"registry"` // empty = Docker Hub
}

// SessionSpec is the session template projection the harness needs
// (§6.2/§6.3 shape incl. the W11 entrypoint/args overrides). Env values
// are plaintext in the bundle only once resolved (W13 credential
// broker); today a stored template's sealed env box cannot be opened on
// the VM (no SOLTI_SECRETS_KEY) and is skipped, not failed.
type SessionSpec struct {
	Prompt         string
	SystemPrompt   string
	ModelProvider  string
	Model          string
	Image          string
	Entrypoint     []string // §6.3 docker ENTRYPOINT override
	Args           []string // §6.3 docker CMD override
	Env            map[string]string
	TimeoutSeconds int
	Tier           string // §7.5 contract ladder: ""/auto (tier 0/1) | interactive (tier 2)
	CronLinked     bool   // cron-linked session: prompt arrives via solti:dispatch (§9.1)
}

// Bundle is the §7.2 step-3 payload (mirror of the API's
// BootstrapBundle).
type Bundle struct {
	Session         json.RawMessage `json:"session,omitempty"`
	WorkspacePut    string          `json:"workspace_put_url,omitempty"`
	WorkspaceGet    string          `json:"workspace_get_url,omitempty"`
	ChatLogPut      string          `json:"chat_log_put_url,omitempty"`
	ArtifactsPrefix string          `json:"artifacts_prefix,omitempty"` // §7.5 artifact object-key prefix
	RegistryCreds   json.RawMessage `json:"registry_pull_creds,omitempty"`
	Tunnel          struct {
		JoinToken string `json:"join_token"`
		WSURL     string `json:"ws_url,omitempty"`
	} `json:"tunnel,omitempty"`
	CallbackToken string          `json:"callback_token"`
	CostEstimate  json.RawMessage `json:"cost_estimate,omitempty"`
}

// LoadBundle reads and parses the bundle at path.
func LoadBundle(path string) (*Bundle, error) {
	raw, err := os.ReadFile(path) // os.ReadFile honors the 0600 mode set by soltivm-init
	if err != nil {
		return nil, fmt.Errorf("harness: read bundle: %w", err)
	}
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("harness: parse bundle: %w", err)
	}
	return &b, nil
}

// Session parses the session template projection (tolerant: unknown
// template keys are ignored, missing fields stay zero).
func (b *Bundle) SessionSpec() (SessionSpec, error) {
	var spec SessionSpec
	if len(b.Session) == 0 {
		return spec, nil
	}
	var wire struct {
		Prompt         string          `json:"prompt"`
		SystemPrompt   string          `json:"system_prompt"`
		ModelProvider  string          `json:"model_provider"`
		Model          string          `json:"model"`
		Image          string          `json:"image"`
		Entrypoint     []string        `json:"entrypoint"`
		Args           []string        `json:"args"`
		Env            json.RawMessage `json:"env"`
		TimeoutSeconds int             `json:"timeout_seconds"`
		Tier           string          `json:"tier"`
		Cron           *struct {
			SessionID string `json:"session_id"`
			RunID     string `json:"run_id"`
		} `json:"cron"`
	}
	if err := json.Unmarshal(b.Session, &wire); err != nil {
		return spec, fmt.Errorf("harness: parse session payload: %w", err)
	}
	spec = SessionSpec{
		Prompt:         wire.Prompt,
		SystemPrompt:   wire.SystemPrompt,
		ModelProvider:  wire.ModelProvider,
		Model:          wire.Model,
		Image:          wire.Image,
		Entrypoint:     wire.Entrypoint,
		Args:           wire.Args,
		Env:            resolveEnv(wire.Env),
		TimeoutSeconds: wire.TimeoutSeconds,
		Tier:           wire.Tier,
		CronLinked:     wire.Cron != nil && wire.Cron.SessionID != "" && wire.Cron.RunID != "",
	}
	return spec, nil
}

// resolveEnv extracts plaintext env values. The stored template seals
// env at rest (§12: {"sealed":true,"value":...}) — the sealed box
// cannot be opened on the VM and resolves to no env (W13 replaces the
// sealed box with per-run minted credentials at dispatch time).
func resolveEnv(raw json.RawMessage) map[string]string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var plain map[string]string
	if err := json.Unmarshal(raw, &plain); err == nil {
		return plain
	}
	return nil // sealed box (or unexpected shape): nothing injectable here
}

// Registry parses the bundle's pull credentials when present.
func (b *Bundle) Registry() *RegistryPullCreds {
	if len(b.RegistryCreds) == 0 {
		return nil
	}
	var creds RegistryPullCreds
	if err := json.Unmarshal(b.RegistryCreds, &creds); err != nil || creds.Username == "" {
		return nil
	}
	return &creds
}
