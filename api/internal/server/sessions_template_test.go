// Unit tests for the W11 template invocation fields (§6.3): the
// entrypoint/args validation table and the seal/echo round trip (the
// list/get paths echo the stored template verbatim — only the create
// path validates).

package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/solti-oss/solti/internal/secretsbox"
)

func TestValidateInvocationOverride(t *testing.T) {
	cases := []struct {
		name       string
		entrypoint []string
		args       []string
		wantErr    bool
	}{
		{"both unset", nil, nil, false},
		{"entrypoint set", []string{"claude", "-p"}, nil, false},
		{"args set", nil, []string{"--verbose"}, false},
		{"both set", []string{"pi"}, []string{"--verbose"}, false},
		{"empty entrypoint element", []string{""}, nil, true},
		{"whitespace entrypoint element", []string{"pi", "   "}, nil, true},
		{"empty args element", nil, []string{""}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := validateInvocationOverride(agentSessionTemplate{Entrypoint: tc.entrypoint, Args: tc.args})
			if tc.wantErr && got == "" {
				t.Fatalf("want error, got none")
			}
			if !tc.wantErr && got != "" {
				t.Fatalf("want ok, got error %q", got)
			}
		})
	}
}

func TestSealTemplateCarriesEntrypointArgs(t *testing.T) {
	sealer, err := secretsbox.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	tpl := agentSessionTemplate{
		Prompt:     "hi",
		Image:      "agent:1",
		Entrypoint: []string{"claude", "-p"},
		Args:       []string{"--verbose"},
	}
	stored, err := sealTemplate(context.Background(), sealer, tpl)
	if err != nil {
		t.Fatalf("sealTemplate: %v", err)
	}
	var wire struct {
		Entrypoint []string `json:"entrypoint"`
		Args       []string `json:"args"`
		Env        struct {
			Sealed bool `json:"sealed"`
		} `json:"env"`
	}
	if err := json.Unmarshal(stored, &wire); err != nil {
		t.Fatalf("stored template: %v", err)
	}
	if len(wire.Entrypoint) != 2 || wire.Entrypoint[0] != "claude" || wire.Args[0] != "--verbose" {
		t.Fatalf("entrypoint/args lost in sealTemplate: %s", stored)
	}
	if !wire.Env.Sealed {
		t.Fatalf("env not sealed: %s", stored)
	}
	// The harness-facing projection reads them back out of the stored
	// template (same shape the §7.2 bundle carries).
	env, err := unsealTemplateEnv(sealer, stored)
	if err != nil {
		t.Fatalf("unseal: %v", err)
	}
	if len(env) != 0 {
		t.Fatalf("unsealed empty env = %v", env)
	}
}

func TestTemplateKeysInvocation(t *testing.T) {
	keys := templateKeys(agentSessionTemplate{Prompt: "p", Entrypoint: []string{"pi"}, Args: []string{"-v"}})
	want := map[string]bool{"prompt": false, "entrypoint": false, "args": false}
	for _, k := range keys {
		delete(want, k)
	}
	if len(want) != 0 {
		t.Fatalf("templateKeys missing %v; got %v", want, keys)
	}
}

// Tier-2 (§7.5 contract ladder, W16): the template `tier` field.

func TestValidateTemplateTier(t *testing.T) {
	for _, ok := range []string{"", "auto", "interactive", "Interactive"} {
		if msg := validateTemplateTier(agentSessionTemplate{Tier: ok}); msg != "" {
			t.Fatalf("tier %q rejected: %s", ok, msg)
		}
	}
	for _, bad := range []string{"tier2", "chat", "2"} {
		if msg := validateTemplateTier(agentSessionTemplate{Tier: bad}); msg == "" {
			t.Fatalf("tier %q accepted", bad)
		}
	}
}

func TestSealTemplateCarriesTier(t *testing.T) {
	sealer, err := secretsbox.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	stored, err := sealTemplate(context.Background(), sealer, agentSessionTemplate{Prompt: "hi", Tier: "interactive"})
	if err != nil {
		t.Fatalf("sealTemplate: %v", err)
	}
	var wire struct {
		Tier string `json:"tier"`
	}
	if err := json.Unmarshal(stored, &wire); err != nil {
		t.Fatalf("stored template: %v", err)
	}
	if wire.Tier != "interactive" {
		t.Fatalf("tier lost in sealTemplate: %s", stored)
	}
	// Unset tier stores as "" (the stored template carries all fields,
	// matching the StoredTemplate contract).
	stored, err = sealTemplate(context.Background(), sealer, agentSessionTemplate{Prompt: "hi"})
	if err != nil {
		t.Fatalf("sealTemplate: %v", err)
	}
	var unset struct {
		Tier string `json:"tier"`
	}
	if err := json.Unmarshal(stored, &unset); err != nil || unset.Tier != "" {
		t.Fatalf("unset tier = %q (%v)", unset.Tier, err)
	}
}

func TestTemplateKeysTier(t *testing.T) {
	keys := templateKeys(agentSessionTemplate{Prompt: "p", Tier: "interactive"})
	found := false
	for _, k := range keys {
		if k == "tier" {
			found = true
		}
	}
	if !found {
		t.Fatalf("tier missing from template keys: %v", keys)
	}
}
