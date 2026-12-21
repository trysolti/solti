package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestLoadYAMLDefaults(t *testing.T) {
	path := writeTemp(t, `
server:
  listen: ":9090"
  db: postgres://localhost/solti
auth:
  password_login: true
  jwt_secret_env: MY_JWT_SECRET
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if cfg.Server.Listen != ":9090" {
		t.Fatalf("listen = %q", cfg.Server.Listen)
	}
	if cfg.Auth.JWTSecretEnv != "MY_JWT_SECRET" {
		t.Fatalf("jwt_secret_env = %q", cfg.Auth.JWTSecretEnv)
	}
}

func TestLoadDefaultsEmptyFile(t *testing.T) {
	// Defaults resolve; boot still fails fast on the required DB DSN.
	_, err := Load("")
	if err == nil {
		t.Fatal("Load(\"\") without SOLTI_DATABASE_URL succeeded, want fail-fast")
	}
	t.Setenv("SOLTI_DATABASE_URL", "postgres://localhost/solti")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if cfg.Server.Listen != ":8080" {
		t.Fatalf("default listen = %q, want :8080", cfg.Server.Listen)
	}
	if cfg.Auth.JWTSecretEnv != "SOLTI_JWT_SECRET" {
		t.Fatalf("default jwt env = %q", cfg.Auth.JWTSecretEnv)
	}
	if !cfg.Auth.PasswordLoginEnabled() {
		t.Fatal("password_login defaults to false, want true (spec §3.1)")
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("SOLTI_SERVER_LISTEN", ":7070")
	t.Setenv("SOLTI_DATABASE_URL", "postgres://env/solti")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if cfg.Server.Listen != ":7070" {
		t.Fatalf("listen = %q, want env override :7070", cfg.Server.Listen)
	}
	if cfg.Server.DB != "postgres://env/solti" {
		t.Fatalf("db = %q, want env override", cfg.Server.DB)
	}
}

func TestPasswordLoginExplicitFalse(t *testing.T) {
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	t.Setenv("SOLTI_AUTH_PASSWORD_LOGIN", "false")
	if _, err := Load(""); err == nil {
		t.Fatal("password_login=false with oidc disabled succeeded, want fail-fast")
	}
}

func TestJWTSecretResolution(t *testing.T) {
	cfg := &Config{}
	cfg.Defaults()
	t.Setenv("SOLTI_JWT_SECRET", "")
	if _, err := cfg.JWTSecret(); err == nil {
		t.Fatal("JWTSecret with unset env succeeded, want error")
	}
	t.Setenv("SOLTI_JWT_SECRET", "0123456789abcdef0123456789abcdef")
	secret, err := cfg.JWTSecret()
	if err != nil {
		t.Fatalf("JWTSecret error = %v", err)
	}
	if string(secret) != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("secret = %q", secret)
	}
}
