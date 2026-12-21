// Package config loads the solti-api runtime configuration (solti-oss spec
// §3.1): a YAML file (--config), every key overridable by env
// `SOLTI_` + upper-snake path (e.g. SOLTI_DEPLOYMENT_CLOUD →
// deployment.cloud). W2 wires the server, auth, and database sections;
// deployment/storage/registry/router/cost arrive with the provider layer
// (W3) and are intentionally not parsed yet — parsing them now would
// accept config the binary cannot honor.
package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the W2 configuration surface of solti-api.
type Config struct {
	Server ServerConfig `yaml:"server"`
	Auth   AuthConfig   `yaml:"auth"`
}

// ServerConfig carries listen address and the Postgres DSN.
type ServerConfig struct {
	Listen string `yaml:"listen"` // default ":8080"
	DB     string `yaml:"db"`     // Postgres DSN; env SOLTI_DATABASE_URL
}

// AuthConfig mirrors the auth: block of spec §3.1.
type AuthConfig struct {
	// PasswordLogin is *bool: unset YAML/env defaults to true (spec §3.1);
	// only an explicit false disables it.
	PasswordLogin *bool      `yaml:"password_login"`
	OIDC          OIDCConfig `yaml:"oidc"`           // optional external OIDC (B-2)
	JWTSecretEnv  string     `yaml:"jwt_secret_env"` // default SOLTI_JWT_SECRET
}

// PasswordLoginEnabled reports the effective password_login value.
func (a AuthConfig) PasswordLoginEnabled() bool {
	return a.PasswordLogin == nil || *a.PasswordLogin
}

// OIDCConfig is the optional external IdP block; secrets come from env
// names, never inline values.
type OIDCConfig struct {
	Enabled         bool   `yaml:"enabled"`
	Issuer          string `yaml:"issuer"`
	ClientID        string `yaml:"client_id"`
	ClientSecretEnv string `yaml:"client_secret_env"`
}

// Defaults fills zero values with the spec defaults.
func (c *Config) Defaults() {
	if c.Server.Listen == "" {
		c.Server.Listen = ":8080"
	}
	if c.Auth.JWTSecretEnv == "" {
		c.Auth.JWTSecretEnv = "SOLTI_JWT_SECRET"
	}
}

// Validate fails fast on a config the API cannot honor (§3.1 boot rules).
func (c *Config) Validate() error {
	if c.Server.DB == "" {
		return fmt.Errorf("config: server.db (SOLTI_DATABASE_URL) is required")
	}
	if c.Auth.OIDC.Enabled {
		if c.Auth.OIDC.Issuer == "" || c.Auth.OIDC.ClientID == "" || c.Auth.OIDC.ClientSecretEnv == "" {
			return fmt.Errorf("config: auth.oidc.enabled requires issuer, client_id, client_secret_env")
		}
	}
	if !c.Auth.PasswordLoginEnabled() && !c.Auth.OIDC.Enabled {
		return fmt.Errorf("config: password_login=false requires auth.oidc.enabled=true")
	}
	return nil
}

// JWTSecret resolves the HS256 secret from the configured env var name.
func (c *Config) JWTSecret() ([]byte, error) {
	v := os.Getenv(c.Auth.JWTSecretEnv)
	if v == "" {
		return nil, fmt.Errorf("config: %s is not set (compose/helm generate one; local runs must export it)", c.Auth.JWTSecretEnv)
	}
	return []byte(v), nil
}

// Load reads the YAML file at path (optional), applies SOLTI_ env
// overrides, fills defaults, and validates.
func Load(path string) (*Config, error) {
	cfg := &Config{}
	if path != "" {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config: read %s: %w", path, err)
		}
		if err := yaml.Unmarshal(body, cfg); err != nil {
			return nil, fmt.Errorf("config: parse %s: %w", path, err)
		}
	}
	cfg.applyEnvOverrides()
	cfg.Defaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyEnvOverrides maps SOLTI_ + upper-snake keys onto the struct. Keys
// are resolved case-insensitively against the known field paths so that
// SOLTI_DATABASE_URL and SOLTI_AUTH_JWT_SECRET_ENV both work.
func (c *Config) applyEnvOverrides() {
	if v := os.Getenv("SOLTI_SERVER_LISTEN"); v != "" {
		c.Server.Listen = v
	}
	if v := os.Getenv("SOLTI_DATABASE_URL"); v != "" {
		c.Server.DB = v
	}
	if v := os.Getenv("SOLTI_SERVER_DB"); v != "" {
		c.Server.DB = v
	}
	if v := os.Getenv("SOLTI_AUTH_JWT_SECRET_ENV"); v != "" {
		c.Auth.JWTSecretEnv = v
	}
	if os.Getenv("SOLTI_AUTH_PASSWORD_LOGIN") != "" {
		v := truthy(os.Getenv("SOLTI_AUTH_PASSWORD_LOGIN"))
		c.Auth.PasswordLogin = &v
	}
	if os.Getenv("SOLTI_AUTH_OIDC_ENABLED") != "" {
		c.Auth.OIDC.Enabled = truthy(os.Getenv("SOLTI_AUTH_OIDC_ENABLED"))
	}
	if v := os.Getenv("SOLTI_AUTH_OIDC_ISSUER"); v != "" {
		c.Auth.OIDC.Issuer = v
	}
	if v := os.Getenv("SOLTI_AUTH_OIDC_CLIENT_ID"); v != "" {
		c.Auth.OIDC.ClientID = v
	}
	if v := os.Getenv("SOLTI_AUTH_OIDC_CLIENT_SECRET_ENV"); v != "" {
		c.Auth.OIDC.ClientSecretEnv = v
	}
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
