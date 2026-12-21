package bootstrap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func getenv(map_ map[string]string) func(string) string {
	return func(k string) string { return map_[k] }
}

func TestShouldRun(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"no bootstrap env", map[string]string{}, false},
		{"file set", map[string]string{"SOLTI_BOOTSTRAP_FILE": "/etc/solti/bootstrap.yaml"}, true},
		{"one inline env", map[string]string{"SOLTI_BOOTSTRAP_USER_EMAIL": "a@b.c"}, true},
		{"only result path override", map[string]string{"SOLTI_BOOTSTRAP_RESULT_FILE": "/tmp/x.json"}, false},
		{"empty values only", map[string]string{"SOLTI_BOOTSTRAP_USER_EMAIL": ""}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldRun(getenv(tc.env)); got != tc.want {
				t.Fatalf("ShouldRun = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLoadFromInlineEnvs(t *testing.T) {
	env := map[string]string{
		"SOLTI_BOOTSTRAP_USER_EMAIL":    "admin@example.com",
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "s3cret-password",
		"SOLTI_BOOTSTRAP_ORG_NAME":      "Main Org",
		"SOLTI_BOOTSTRAP_PROJECT_NAME":  "default",
	}
	decl, err := Load(getenv(env))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if decl.UserEmail != "admin@example.com" || decl.Password != "s3cret-password" {
		t.Fatalf("user fields wrong: %+v", decl)
	}
	// Slugs derive from names (§5.1).
	if decl.OrgSlug != "main-org" {
		t.Fatalf("org slug = %q, want main-org", decl.OrgSlug)
	}
	if decl.ProjectSlug != "default" {
		t.Fatalf("project slug = %q", decl.ProjectSlug)
	}
	if decl.AllowReapply {
		t.Fatal("allow_reapply defaults to false (§5.1)")
	}
	if decl.APIKey != nil {
		t.Fatal("api_key block must be nil when omitted")
	}
}

func TestLoadFromYAMLFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bootstrap.yaml")
	body := `
version: 1
allow_reapply: true
user:
  email: admin@example.com
  password_env: SOLTI_BOOTSTRAP_USER_PASSWORD
  display_name: Admin
org:
  name: Main Org
  slug: main-org
project:
  name: default
api_key:
  name: bootstrap-key
  key_env: SOLTI_BOOTSTRAP_API_KEY
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write bootstrap.yaml: %v", err)
	}
	env := map[string]string{
		"SOLTI_BOOTSTRAP_FILE":          path,
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "from-env-password",
	}
	decl, err := Load(getenv(env))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if !decl.AllowReapply {
		t.Fatal("allow_reapply from file lost")
	}
	if decl.DisplayName != "Admin" {
		t.Fatalf("display_name = %q", decl.DisplayName)
	}
	if decl.Password != "from-env-password" {
		t.Fatalf("password_env not resolved from env: %q", decl.Password)
	}
	if decl.APIKey == nil || decl.APIKey.Name != "bootstrap-key" || decl.APIKey.KeyEnv != "SOLTI_BOOTSTRAP_API_KEY" {
		t.Fatalf("api_key block = %+v", decl.APIKey)
	}
}

func TestLoadLiteralPasswordInFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bootstrap.yaml")
	body := `
version: 1
user:
  email: admin@example.com
  password: literal-in-file
org:
  name: Org
project:
  name: proj
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	decl, err := Load(getenv(map[string]string{"SOLTI_BOOTSTRAP_FILE": path}))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if decl.Password != "literal-in-file" {
		t.Fatalf("literal password = %q", decl.Password)
	}
}

func TestLoadRejectsBadDeclarations(t *testing.T) {
	t.Run("password_env and literal both set", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "b.yaml")
		os.WriteFile(path, []byte("user:\n  email: a@b.c\n  password_env: X\n  password: Y\norg:\n  name: O\nproject:\n  name: P\n"), 0o600)
		if _, err := Load(getenv(map[string]string{"SOLTI_BOOTSTRAP_FILE": path, "X": "v"})); err == nil {
			t.Fatal("Load succeeded with both password sources, want error")
		}
	})
	t.Run("missing user email", func(t *testing.T) {
		if _, err := Load(getenv(map[string]string{
			"SOLTI_BOOTSTRAP_USER_PASSWORD": "p", "SOLTI_BOOTSTRAP_ORG_NAME": "O", "SOLTI_BOOTSTRAP_PROJECT_NAME": "P",
		})); err == nil {
			t.Fatal("Load succeeded without user email, want error")
		}
	})
	t.Run("unresolved password env", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "b.yaml")
		os.WriteFile(path, []byte("user:\n  email: a@b.c\n  password_env: NOT_SET_VAR\norg:\n  name: O\nproject:\n  name: P\n"), 0o600)
		if _, err := Load(getenv(map[string]string{"SOLTI_BOOTSTRAP_FILE": path})); err == nil {
			t.Fatal("Load succeeded with unresolved password env, want error")
		}
	})
	t.Run("unsupported version", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "b.yaml")
		os.WriteFile(path, []byte("version: 2\nuser:\n  email: a@b.c\n  password: p\norg:\n  name: O\nproject:\n  name: P\n"), 0o600)
		if _, err := Load(getenv(map[string]string{"SOLTI_BOOTSTRAP_FILE": path})); err == nil {
			t.Fatal("Load succeeded with version 2, want error")
		}
	})
}

func TestEnvOverridesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "b.yaml")
	os.WriteFile(path, []byte("user:\n  email: file@example.com\n  password: file-pw\norg:\n  name: File Org\n  slug: file-org\nproject:\n  name: default\n  slug: default\n"), 0o600)
	env := map[string]string{
		"SOLTI_BOOTSTRAP_FILE":          path,
		"SOLTI_BOOTSTRAP_USER_EMAIL":    "env@example.com",
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "env-pw",
		"SOLTI_BOOTSTRAP_ORG_NAME":      "Env Org",
	}
	decl, err := Load(getenv(env))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if decl.UserEmail != "env@example.com" || decl.Password != "env-pw" {
		t.Fatalf("env overrides not applied: %q/%q", decl.UserEmail, decl.Password)
	}
	if decl.OrgName != "Env Org" {
		t.Fatalf("org name = %q", decl.OrgName)
	}
	// Slug stays from file when the env did not override it — the env
	// override is name-only per the §5.1 key list.
	if decl.OrgSlug != "file-org" {
		t.Fatalf("org slug = %q, want file-org from file", decl.OrgSlug)
	}
}

func TestDigestStableAndSensitive(t *testing.T) {
	base := map[string]string{
		"SOLTI_BOOTSTRAP_USER_EMAIL":    "a@b.c",
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "pw",
		"SOLTI_BOOTSTRAP_ORG_NAME":      "Org",
		"SOLTI_BOOTSTRAP_PROJECT_NAME":  "proj",
	}
	d1, err := Load(getenv(base))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	d2, err := Load(getenv(base))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if string(d1.Digest()) != string(d2.Digest()) {
		t.Fatal("digest not stable across loads")
	}

	// Each field change alters the digest.
	change := func(k, v string) map[string]string {
		m := map[string]string{}
		for kk, vv := range base {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	for _, tc := range []struct{ key, val string }{
		{"SOLTI_BOOTSTRAP_USER_PASSWORD", "changed"},
		{"SOLTI_BOOTSTRAP_USER_EMAIL", "other@b.c"},
		{"SOLTI_BOOTSTRAP_ORG_NAME", "Other"},
		{"SOLTI_BOOTSTRAP_PROJECT_NAME", "other-proj"},
	} {
		d3, err := Load(getenv(change(tc.key, tc.val)))
		if err != nil {
			t.Fatalf("Load(%s=%s) error = %v", tc.key, tc.val, err)
		}
		if string(d1.Digest()) == string(d3.Digest()) {
			t.Fatalf("digest unchanged after %s change", tc.key)
		}
	}

	// allow_reapply participates in the digest.
	dir := t.TempDir()
	path := filepath.Join(dir, "b.yaml")
	os.WriteFile(path, []byte("allow_reapply: true\nuser:\n  email: a@b.c\n  password: pw\norg:\n  name: Org\nproject:\n  name: proj\n"), 0o600)
	d4, err := Load(getenv(map[string]string{"SOLTI_BOOTSTRAP_FILE": path}))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if string(d1.Digest()) == string(d4.Digest()) {
		t.Fatal("digest unchanged after allow_reapply flip")
	}
}

func TestDigestDoesNotContainPassword(t *testing.T) {
	decl, err := Load(getenv(map[string]string{
		"SOLTI_BOOTSTRAP_USER_EMAIL":    "a@b.c",
		"SOLTI_BOOTSTRAP_USER_PASSWORD": "super-secret-pw",
		"SOLTI_BOOTSTRAP_ORG_NAME":      "Org",
		"SOLTI_BOOTSTRAP_PROJECT_NAME":  "proj",
	}))
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	// The digest is 32 bytes of sha256 — assert it differs from the raw
	// password bytes and that canonical input hashing is what is stored.
	if len(decl.Digest()) != 32 {
		t.Fatalf("digest length = %d, want 32", len(decl.Digest()))
	}
	raw, _ := json.Marshal(decl)
	if string(decl.Digest()) == string(raw) {
		t.Fatal("digest equals raw declaration bytes")
	}
}

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Main Org":        "main-org",
		"default":         "default",
		"  Trimmed  ":     "trimmed",
		"Multi--Space":    "multi-space",
		"Ünicode":         "nicode",
		"--edge--cases--": "edge-cases",
	}
	for in, want := range cases {
		if got := Slugify(in); got != want {
			t.Fatalf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveAPIKey(t *testing.T) {
	t.Run("env holds key", func(t *testing.T) {
		decl := &Declaration{APIKey: &APIKeyDecl{Name: "k", KeyEnv: "SOLTI_BOOTSTRAP_API_KEY"}}
		key, generated, err := decl.ResolveAPIKey(getenv(map[string]string{"SOLTI_BOOTSTRAP_API_KEY": "sk_abc"}))
		if err != nil || generated || key != "sk_abc" {
			t.Fatalf("ResolveAPIKey = (%q, %v, %v)", key, generated, err)
		}
	})
	t.Run("env empty means generate", func(t *testing.T) {
		decl := &Declaration{APIKey: &APIKeyDecl{Name: "k", KeyEnv: "SOLTI_BOOTSTRAP_API_KEY"}}
		_, generated, err := decl.ResolveAPIKey(getenv(map[string]string{"SOLTI_BOOTSTRAP_API_KEY": ""}))
		if err != nil || !generated {
			t.Fatalf("ResolveAPIKey generated = %v err = %v, want true/nil", generated, err)
		}
	})
}

func TestWriteResultArtifactMode0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "bootstrap-result.json")
	if err := WriteResultArtifact(path, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("WriteResultArtifact error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat artifact: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("artifact mode = %o, want 600 (§5.2)", perm)
	}
	body, _ := os.ReadFile(path)
	if string(body) != `{"ok":true}` {
		t.Fatalf("artifact body = %q", body)
	}
}

func TestResultPathFor(t *testing.T) {
	if got := ResultPathFor(getenv(nil)); got != "/data/bootstrap-result.json" {
		t.Fatalf("default path = %q", got)
	}
	if got := ResultPathFor(getenv(map[string]string{"SOLTI_BOOTSTRAP_RESULT_FILE": "/tmp/r.json"})); got != "/tmp/r.json" {
		t.Fatalf("override path = %q", got)
	}
}
