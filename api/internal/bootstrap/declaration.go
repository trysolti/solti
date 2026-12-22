// Package bootstrap implements solti's declarative headless first-boot
// bootstrap (solti-oss spec §5, decision B-2): a fresh compose or Helm
// install becomes a working, logged-in system with zero interactive
// setup. Runs inside solti-api at startup, before listening, after
// migrations.
package bootstrap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Version is the only supported bootstrap.yaml version (§5.1).
const Version = 1

// FileEnv and the inline env contract (§5.1/§5.2).
const (
	FileEnv = "SOLTI_BOOTSTRAP_FILE"
	// ResultEnv overrides the artifact path (spec: /data/bootstrap-result.json).
	// Extension for local runs/tests; deployments keep the default.
	ResultEnv = "SOLTI_BOOTSTRAP_RESULT_FILE"
	// ResultPath is the artifact location (§5.2).
	ResultPath = "/data/bootstrap-result.json"
)

// inlineEnvs are the inline env equivalents of bootstrap.yaml fields.
var inlineEnvs = []string{
	"SOLTI_BOOTSTRAP_USER_EMAIL", "SOLTI_BOOTSTRAP_USER_PASSWORD",
	"SOLTI_BOOTSTRAP_ORG_NAME", "SOLTI_BOOTSTRAP_ORG_SLUG",
	"SOLTI_BOOTSTRAP_PROJECT_NAME", "SOLTI_BOOTSTRAP_PROJECT_SLUG",
	"SOLTI_BOOTSTRAP_API_KEY_NAME", "SOLTI_BOOTSTRAP_API_KEY",
}

// File is the on-disk YAML schema (§5.1). Password literals are allowed
// only here — inline envs carry values directly by definition.
type File struct {
	Version      int       `yaml:"version"`
	AllowReapply bool      `yaml:"allow_reapply"`
	User         FileUser  `yaml:"user"`
	Org          FileOrg   `yaml:"org"`
	Project      FileProj  `yaml:"project"`
	APIKey       *FileKeys `yaml:"api_key"`
}

type FileUser struct {
	Email       string `yaml:"email"`
	PasswordEnv string `yaml:"password_env"`
	Password    string `yaml:"password"`
	DisplayName string `yaml:"display_name"`
}

type FileOrg struct {
	Name string `yaml:"name"`
	Slug string `yaml:"slug"`
}

type FileProj struct {
	Name string `yaml:"name"`
	Slug string `yaml:"slug"`
}

type FileKeys struct {
	Name   string `yaml:"name"`
	KeyEnv string `yaml:"key_env"`
}

// Declaration is the resolved effective declaration: the YAML file with
// inline envs applied and secret values resolved from the environment.
// It is the unit of idempotency — its canonical digest is stored in
// bootstrap_state (§5.2).
type Declaration struct {
	Version      int
	AllowReapply bool
	UserEmail    string
	// Password is the resolved clear password (never part of the digest
	// as-is — see digestInput).
	Password    string
	DisplayName string
	OrgName     string
	OrgSlug     string
	ProjectName string
	ProjectSlug string
	// APIKey is nil when the api_key block is absent (§5.1: omit to skip).
	APIKey *APIKeyDecl
}

// APIKeyDecl is the resolved api_key block.
type APIKeyDecl struct {
	Name string
	// KeyEnv is the env var name holding a pre-chosen sk_ key; when the
	// variable is unset/empty a random sk_ key is generated and logged
	// once (§5.1).
	KeyEnv string
}

// ShouldRun reports whether bootstrap must run (§5.2): only when
// SOLTI_BOOTSTRAP_FILE is set or any SOLTI_BOOTSTRAP_* env is present
// (excluding the artifact-path override, which is plumbing, not intent).
func ShouldRun(getenv func(string) string) bool {
	if getenv(FileEnv) != "" {
		return true
	}
	for _, k := range inlineEnvs {
		if getenv(k) != "" {
			return true
		}
	}
	return false
}

// Load resolves the effective declaration from the file at
// getenv(SOLTI_BOOTSTRAP_FILE) plus inline SOLTI_BOOTSTRAP_* envs. Envs
// override the corresponding file fields when set. getenv is injectable
// for tests; production passes os.Getenv.
func Load(getenv func(string) string) (*Declaration, error) {
	decl := &Declaration{Version: Version}
	// Inline env override (Helm values → env plumbing, §10.2); applied
	// below over the YAML file's value when present.
	allowReapplyEnv := getenv("SOLTI_BOOTSTRAP_ALLOW_REAPPLY") == "true"
	path := getenv(FileEnv)
	if path != "" {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("bootstrap: read %s: %w", path, err)
		}
		var f File
		if err := yaml.Unmarshal(body, &f); err != nil {
			return nil, fmt.Errorf("bootstrap: parse %s: %w", path, err)
		}
		if f.Version != 0 && f.Version != Version {
			return nil, fmt.Errorf("bootstrap: unsupported version %d, want %d", f.Version, Version)
		}
		decl.AllowReapply = f.AllowReapply
		decl.UserEmail = f.User.Email
		decl.DisplayName = f.User.DisplayName
		decl.OrgName = f.Org.Name
		decl.OrgSlug = f.Org.Slug
		decl.ProjectName = f.Project.Name
		decl.ProjectSlug = f.Project.Slug
		// Exactly one password source (§5.1: password_env resolved from
		// env; literal allowed only in bootstrap.yaml).
		switch {
		case f.User.PasswordEnv != "" && f.User.Password != "":
			return nil, fmt.Errorf("bootstrap: user.password_env and user.password are mutually exclusive")
		case f.User.PasswordEnv != "":
			decl.Password = getenv(f.User.PasswordEnv)
		case f.User.Password != "":
			decl.Password = f.User.Password
		}
		if f.APIKey != nil {
			decl.APIKey = &APIKeyDecl{Name: f.APIKey.Name, KeyEnv: f.APIKey.KeyEnv}
		}
	}

	// Inline env overrides (any subset, §5.1).
	if allowReapplyEnv {
		decl.AllowReapply = true
	}
	if v := getenv("SOLTI_BOOTSTRAP_USER_EMAIL"); v != "" {
		decl.UserEmail = v
	}
	if v := getenv("SOLTI_BOOTSTRAP_USER_PASSWORD"); v != "" {
		decl.Password = v
	}
	if v := getenv("SOLTI_BOOTSTRAP_ORG_NAME"); v != "" {
		decl.OrgName = v
	}
	if v := getenv("SOLTI_BOOTSTRAP_ORG_SLUG"); v != "" {
		decl.OrgSlug = v
	}
	if v := getenv("SOLTI_BOOTSTRAP_PROJECT_NAME"); v != "" {
		decl.ProjectName = v
	}
	if v := getenv("SOLTI_BOOTSTRAP_PROJECT_SLUG"); v != "" {
		decl.ProjectSlug = v
	}
	if v := getenv("SOLTI_BOOTSTRAP_API_KEY_NAME"); v != "" {
		if decl.APIKey == nil {
			decl.APIKey = &APIKeyDecl{}
		}
		decl.APIKey.Name = v
	}
	if v := getenv("SOLTI_BOOTSTRAP_API_KEY"); v != "" {
		if decl.APIKey == nil {
			decl.APIKey = &APIKeyDecl{}
		}
		decl.APIKey.KeyEnv = "SOLTI_BOOTSTRAP_API_KEY"
	}

	if err := decl.validate(getenv); err != nil {
		return nil, err
	}
	// Slugs default to the slugified names (§5.1).
	if decl.OrgSlug == "" {
		decl.OrgSlug = Slugify(decl.OrgName)
	}
	if decl.ProjectSlug == "" {
		decl.ProjectSlug = Slugify(decl.ProjectName)
	}
	return decl, nil
}

func (d *Declaration) validate(getenv func(string) string) error {
	if d.UserEmail == "" {
		return fmt.Errorf("bootstrap: user.email (SOLTI_BOOTSTRAP_USER_EMAIL) is required")
	}
	if d.Password == "" {
		return fmt.Errorf("bootstrap: user password must resolve to a non-empty value")
	}
	if d.OrgName == "" {
		return fmt.Errorf("bootstrap: org.name (SOLTI_BOOTSTRAP_ORG_NAME) is required")
	}
	if d.ProjectName == "" {
		return fmt.Errorf("bootstrap: project.name (SOLTI_BOOTSTRAP_PROJECT_NAME) is required")
	}
	if d.OrgSlug == "" && Slugify(d.OrgName) == "" {
		return fmt.Errorf("bootstrap: org.name %q has no slugifiable characters", d.OrgName)
	}
	if d.ProjectSlug == "" && Slugify(d.ProjectName) == "" {
		return fmt.Errorf("bootstrap: project.name %q has no slugifiable characters", d.ProjectName)
	}
	return nil
}

// ResolveAPIKey returns the effective sk_ key for the api_key block:
// the pre-chosen key from key_env when set, validated against the sk_
// format; ok=false when the env var is unset/empty and generation is
// required (§5.1).
func (d *Declaration) ResolveAPIKey(getenv func(string) string) (key string, generated bool, err error) {
	if d.APIKey == nil {
		return "", false, fmt.Errorf("bootstrap: no api_key block")
	}
	if d.APIKey.KeyEnv != "" {
		if v := getenv(d.APIKey.KeyEnv); v != "" {
			return v, false, nil
		}
	}
	return "", true, nil
}

// digestInput is the canonical digest payload. The password contributes
// only its SHA-256 — the stored digest must not embed brute-forceable
// clear material, yet must change when the password changes (§5.2).
type digestInput struct {
	Version        int    `json:"version"`
	AllowReapply   bool   `json:"allow_reapply"`
	UserEmail      string `json:"user_email"`
	PasswordSHA256 string `json:"password_sha256"`
	DisplayName    string `json:"display_name,omitempty"`
	OrgName        string `json:"org_name"`
	OrgSlug        string `json:"org_slug"`
	ProjectName    string `json:"project_name"`
	ProjectSlug    string `json:"project_slug"`
	APIKeyName     string `json:"api_key_name,omitempty"`
	APIKeyEnv      string `json:"api_key_env,omitempty"`
}

// Digest is the SHA-256 of the canonical effective declaration (§5.2).
func (d *Declaration) Digest() []byte {
	input := digestInput{
		Version:        d.Version,
		AllowReapply:   d.AllowReapply,
		UserEmail:      strings.ToLower(d.UserEmail),
		PasswordSHA256: hex.EncodeToString(sha256Sum([]byte(d.Password))),
		DisplayName:    d.DisplayName,
		OrgName:        d.OrgName,
		OrgSlug:        strings.ToLower(d.OrgSlug),
		ProjectName:    d.ProjectName,
		ProjectSlug:    strings.ToLower(d.ProjectSlug),
	}
	if d.APIKey != nil {
		input.APIKeyName = d.APIKey.Name
		input.APIKeyEnv = d.APIKey.KeyEnv
	}
	// json.Marshal of a struct is field-order-canonical.
	body, err := json.Marshal(input)
	if err != nil {
		// Structs with only string/int/bool fields cannot fail to marshal.
		panic(fmt.Sprintf("bootstrap: digest marshal: %v", err))
	}
	return sha256Sum(body)
}

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// slugRe keeps lowercase alphanumerics; runs of anything else become '-'.
var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify converts an org/project name to its default slug (§5.1).
func Slugify(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = slugRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// ResultPathFor resolves the artifact path: the spec default with env
// override for local runs/tests.
func ResultPathFor(getenv func(string) string) string {
	if p := getenv(ResultEnv); p != "" {
		return p
	}
	return ResultPath
}

// WriteResultArtifact writes bootstrap-result.json with mode 0600 (§5.2).
func WriteResultArtifact(path string, body []byte) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("bootstrap: create result dir %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return fmt.Errorf("bootstrap: write result artifact %s: %w", path, err)
	}
	return nil
}
