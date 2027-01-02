package broker

import "testing"

func TestParseValueRefsRegistryAndStores(t *testing.T) {
	env := map[string]string{
		"TOKEN":        "${secrets.api_token}",
		"DB_URL":       "postgres://u:${vault:db-pass}@h/db",
		"OAI":          "${aws_sm:openai_key}",
		"GCP":          "${gcp_sm:gemini_key}",
		"AZ":           "${azure_keyvault:az_key}",
		"SHELL_VAR":    "echo ${HOME} is not a reference",
		"MIXED":        "prefix-${secrets.a_b_1}-suffix",
		"UNKNOWN":      "${not_a_store:x}",
		"BAD_REGISTRY": "${secrets.Upper}",
	}
	refs := References(env)
	got := map[string]bool{}
	for _, ref := range refs {
		got[ref.String()] = true
	}
	want := []string{
		"secrets.api_token", "vault:db-pass", "aws_sm:openai_key",
		"gcp_sm:gemini_key", "azure_keyvault:az_key", "secrets.a_b_1",
	}
	if len(refs) != len(want) {
		t.Fatalf("References = %v, want exactly %v", got, want)
	}
	for _, ref := range want {
		if !got[ref] {
			t.Fatalf("missing reference %s in %v", ref, got)
		}
	}
}

func TestRegistryRefsOfFiltersRegistryOnly(t *testing.T) {
	env := map[string]string{"A": "${secrets.one}", "B": "${vault:two}"}
	refs := RegistryRefsOf(env)
	if len(refs) != 1 || refs[0].String() != "secrets.one" {
		t.Fatalf("RegistryRefsOf = %v", refs)
	}
}

func TestSubstituteReplacesOnlyReferences(t *testing.T) {
	env := map[string]string{
		"TOKEN":     "${secrets.api_token}",
		"DB_URL":    "postgres://u:${vault:db-pass}@h/db",
		"SHELL_VAR": "echo ${HOME}",
	}
	resolved, err := Substitute(env, map[string]string{
		"secrets.api_token": "tok-123",
		"vault:db-pass":     "pg-pass",
	})
	if err != nil {
		t.Fatalf("Substitute: %v", err)
	}
	if resolved["TOKEN"] != "tok-123" {
		t.Fatalf("TOKEN = %q", resolved["TOKEN"])
	}
	if resolved["DB_URL"] != "postgres://u:pg-pass@h/db" {
		t.Fatalf("DB_URL = %q", resolved["DB_URL"])
	}
	if resolved["SHELL_VAR"] != "echo ${HOME}" {
		t.Fatalf("shell expansion must stay untouched, got %q", resolved["SHELL_VAR"])
	}
}

func TestValidRegistryName(t *testing.T) {
	for _, name := range []string{"a", "api_token", "a1_b2", strings_repeat("a", 128)} {
		if !ValidRegistryName(name) {
			t.Fatalf("ValidRegistryName(%q) = false", name)
		}
	}
	for _, name := range []string{"", "UPPER", "has-dash", "has space", "dot.name", strings_repeat("a", 129)} {
		if ValidRegistryName(name) {
			t.Fatalf("ValidRegistryName(%q) = true", name)
		}
	}
}

func strings_repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}

func TestMalformedRefsCatchesUnparseableRefSpellings(t *testing.T) {
	env := map[string]string{
		"OK":       "${secrets.good_name}",
		"VAULT":    "${vault:path-ok}",
		"SHELL":    "echo ${HOME}",
		"SUBSTR":   "${VAR:0:3}",
		"TYPED":    "${not_a_store:x}",
		"UPPER":    "${secrets.UPPER}",
		"EMPTY_NS": "${:x}",
	}
	got := MalformedRefs(env)
	// MalformedRefs sorts its result (map iteration order is randomized);
	// lexicographic order of the malformed tokens below:
	want := []string{"${:x}", "${not_a_store:x}", "${secrets.UPPER}"}
	if len(got) != len(want) {
		t.Fatalf("MalformedRefs = %v, want %v", got, want)
	}
	for i, token := range want {
		if got[i] != token {
			t.Fatalf("MalformedRefs[%d] = %q, want %q", i, got[i], token)
		}
	}
}
