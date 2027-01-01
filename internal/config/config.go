// Package config loads the solti control-plane runtime configuration
// (trysolti spec §3.1): a YAML file (--config /etc/solti/config.yaml),
// every key overridable by env `SOLTI_` + upper-snake path (e.g.
// SOLTI_DEPLOYMENT_CLOUD → deployment.cloud).
//
// The package lives at module-root internal/ (not api/internal/) because
// solti-api, solti-scheduler and the CLI all consume the same §3.1
// blocks (deployment/storage/registry/router/cost). Boot fail-fast rules
// (§3.1): two clouds configured, router.kind=scarcity_intra_cloud
// without endpoint + key, external storage/registry missing required
// fields. The Scarcity *reachability* probe runs where the router is
// constructed (see internal/provider/router), since it needs network I/O.
package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the full §3.1 configuration surface of the solti control
// plane.
type Config struct {
	Server     ServerConfig     `yaml:"server"`
	Deployment DeploymentConfig `yaml:"deployment"`
	Storage    StorageConfig    `yaml:"storage"`
	Registry   RegistryConfig   `yaml:"registry"`
	Router     RouterConfig     `yaml:"router"`
	Auth       AuthConfig       `yaml:"auth"`
	Cost       CostConfig       `yaml:"cost"`
	Telemetry  TelemetryConfig  `yaml:"telemetry"`
	// Gateway is additive beyond §3.1 (the spec's config schema has no
	// gateway block): the public WSS URL handed to VMs inside the
	// bootstrap bundle (§7.2). Empty = bundle carries the join token
	// only.
	Gateway GatewayConfig `yaml:"gateway"`
	// Redis is additive beyond §3.1 (the spec's config schema has no
	// redis block): the coordination endpoint shared by api/scheduler/
	// gateway (§4 login throttle, §8 locks/cooldowns, §10.2 pub/sub
	// bridging). Empty = disabled (in-process fallbacks; single-node
	// deployments without Redis keep working).
	Redis RedisConfig `yaml:"redis"`
	// Security carries the env NAME of the AES-256-GCM key used to
	// seal session env values at rest (§12 names SOLTI_SECRETS_KEY).
	Security SecurityConfig `yaml:"security"`
	// Broker is additive beyond §3.1 (the spec's config schema has no
	// broker block): the credential broker (§7.6, W13). mode none keeps
	// deployments reference-resolution-only.
	Broker BrokerConfig `yaml:"broker"`
	// Notifications is the run-digest/notification channels block
	// (§9.5, W14). Secret values (webhook URLs, SMTP credentials) use
	// env-var-NAME indirection: the config value names the env var that
	// holds the secret; the secret itself is never inlined in config or
	// logs. The generic HMAC webhook channel is the per-cron §9.1
	// webhook (not configured here).
	Notifications NotificationsConfig `yaml:"notifications"`
}

// ServerConfig carries listen address and the Postgres DSN.
type ServerConfig struct {
	Listen string `yaml:"listen"` // default ":8080"
	DB     string `yaml:"db"`     // Postgres DSN; env SOLTI_DATABASE_URL
	// PublicURL is additive beyond §3.1: the API base URL reachable FROM
	// VMs (baked into the §7.2 user-data payload as SOLTI_API_URL).
	PublicURL string `yaml:"public_url"`
}

// DeploymentConfig is the §3.1 deployment block: exactly one cloud
// (Host VM / Cluster attached IAM, decision B-3 — host-attached identity only).
type DeploymentConfig struct {
	Cloud     string   `yaml:"cloud"`      // gcp | aws | azure
	Region    string   `yaml:"region"`     // FixedRegionSpotRouter home region
	ProjectID string   `yaml:"project_id"` // provider-specific host project id (AWS account / Azure tenant id)
	VM        VMConfig `yaml:"vm"`
}

// VMConfig mirrors deployment.vm (§3.1): worker image selection (§7.4).
type VMConfig struct {
	Image       string `yaml:"image"`        // baked | stock
	ImageFamily string `yaml:"image_family"` // baked family name; stock ignores this
	DiskGB      int    `yaml:"disk_gb"`
	// WorkerBinariesURL is additive beyond §3.1 (§7.4 stock path): a
	// base URL serving /soltivm-init and /solti-harness binaries that the
	// stock boot script installs on first boot when the harness is not
	// already present (empty = stock boots callbacks-only).
	WorkerBinariesURL string `yaml:"worker_binaries_url"`
	// Spot is *bool so unset keeps the §3.1 default (true).
	Spot *bool `yaml:"spot"`
	// SubnetID is additive beyond §3.1 (the spec's schema has no such
	// key): the Azure deployment's subnet resource ID — per-session NICs
	// attach here (the provider creates no VNet/NSG; default-deny inbound
	// stays the operator's). Required for azure (boot fail-fast).
	SubnetID string `yaml:"subnet_id"`
	// AzureResourceGroup is additive beyond §3.1: the resource group
	// scoping Azure VM/NIC resources. Required for azure (boot fail-fast).
	AzureResourceGroup string `yaml:"azure_resource_group"`
}

// ImageMode values for deployment.vm.image (§7.4).
const (
	ImageModeBaked = "baked"
	ImageModeStock = "stock"
)

// SpotEnabled reports the effective deployment.vm.spot value (default true).
func (v VMConfig) SpotEnabled() bool {
	return v.Spot == nil || *v.Spot
}

// Router kinds (§3.5).
const (
	RouterKindFixedRegionSpot = "fixed_region_spot"
	RouterKindScarcity        = "scarcity_intra_cloud"
)

// Broker modes (§7.6, W13).
const (
	BrokerModeNone    = "none"
	BrokerModeHostIAM = "host_iam"
)

// DefaultDigestHour is the notifications.digest_hour default (§9.5
// daily project digest, W14): 14:00 UTC.
const DefaultDigestHour = 14

// StorageConfig mirrors the storage: block (§3.1, §3.3). builtin = the
// Compose/Helm bundled MinIO exposed as s3compat; external providers use
// Host-IAM-derived credentials, never static user keys.
type StorageConfig struct {
	Provider string `yaml:"provider"` // builtin | gcs | s3 | azblob | s3compat
	Bucket   string `yaml:"bucket"`   // required when provider != builtin
	Prefix   string `yaml:"prefix"`   // default solti-workspaces
	Endpoint string `yaml:"endpoint"` // only for s3compat
}

// RegistryConfig mirrors the registry: block (§3.1, §3.4). builtin = the
// bundled registry:2 exposed as oci. Endpoint is additive (the §3.1
// schema has no such key): the INTERNAL registry:2 URL the API's /v2/
// pull proxy forwards to in builtin mode (e.g. http://registry:5000).
type RegistryConfig struct {
	Provider   string `yaml:"provider"`   // builtin | gar | ecr | acr | oci
	Repository string `yaml:"repository"` // required when provider != builtin
	Endpoint   string `yaml:"endpoint"`   // additive: internal registry:2 URL (builtin proxy)
}

// RouterConfig mirrors the router: block (§3.5).
type RouterConfig struct {
	Kind     string         `yaml:"kind"` // fixed_region_spot | scarcity_intra_cloud
	Scarcity ScarcityConfig `yaml:"scarcity"`
}

// ScarcityConfig points at the Standalone Scarcity REST API. The key is
// referenced by env-var NAME; the value is never inlined (§3.1).
type ScarcityConfig struct {
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
}

// CostConfig mirrors the cost: block (§3.1, §11): bundled static price
// table or "url:<json-url>" override of estimated cloud-cost data, plus
// the model token-price table (W12, §11/§9.4).
type CostConfig struct {
	PriceTable      string `yaml:"price_table"`       // bundled | url:<json-url>
	ModelPriceTable string `yaml:"model_price_table"` // bundled | url:<json-url>
}

// TelemetryConfig mirrors the telemetry: block (§3.1, §12).
type TelemetryConfig struct {
	Prometheus bool `yaml:"prometheus"`
}

// GatewayConfig is additive (see Config.Gateway).
type GatewayConfig struct {
	PublicWSURL string `yaml:"public_ws_url"` // e.g. wss://gw.example.com/tunnel
}

// RedisConfig is additive (see Config.Redis).
type RedisConfig struct {
	Addr string `yaml:"addr"` // redis://host:6379 or host:port
}

// SecurityConfig names the env var holding the session-secrets key (§12).
type SecurityConfig struct {
	SecretsKeyEnv string `yaml:"secrets_key_env"` // default SOLTI_SECRETS_KEY
}

// BrokerConfig is the credential-broker block (§7.6, W13). mode none
// (default) resolves ${...} references only; host_iam additionally
// mints per-run credentials from the deployment's host-attached IAM
// identity (decision B-3). Identity fields name ROLES/accounts — never
// key material (§3.1 secret hygiene).
type BrokerConfig struct {
	Mode              string              `yaml:"mode"` // none (default) | host_iam
	AWSRoleARN        string              `yaml:"aws_role_arn"`
	GCPServiceAccount string              `yaml:"gcp_service_account"`
	GCPScopes         []string            `yaml:"gcp_scopes"`
	Sources           BrokerSourcesConfig `yaml:"sources"`
}

// BrokerSourcesConfig enables the external secret stores (§7.6): read
// at dispatch for referenced names only, never persisted. A source is
// enabled when its required locator field is set.
type BrokerSourcesConfig struct {
	Vault         BrokerVaultSource         `yaml:"vault"`
	AWSSM         BrokerAWSSMSource         `yaml:"aws_sm"`
	GCPSM         BrokerGCPSMSource         `yaml:"gcp_sm"`
	AzureKeyVault BrokerAzureKeyVaultSource `yaml:"azure_keyvault"`
}

// BrokerVaultSource points at the Vault HTTP API (token VALUE comes
// from the env var NAMED by token_env — never inline).
type BrokerVaultSource struct {
	Addr       string `yaml:"addr"`
	TokenEnv   string `yaml:"token_env"`
	PathPrefix string `yaml:"path_prefix"`
}

// BrokerAWSSMSource points at AWS Secrets Manager (endpoint derives
// from region; credentials are the host identity's env contract).
type BrokerAWSSMSource struct {
	Region string `yaml:"region"`
}

// BrokerGCPSMSource points at GCP Secret Manager (token_env overrides
// the host metadata identity when set).
type BrokerGCPSMSource struct {
	Project  string `yaml:"project"`
	TokenEnv string `yaml:"token_env"`
}

// BrokerAzureKeyVaultSource points at Azure Key Vault (token_env names
// the env var holding a vault.azure.net-scoped bearer token).
type BrokerAzureKeyVaultSource struct {
	VaultURL string `yaml:"vault_url"`
	TokenEnv string `yaml:"token_env"`
}

// NotificationsConfig is the notifications block (§9.5, W14): the
// deployment-level channels for run digests and the daily project
// digest. slack_webhook_url / discord_webhook_url / smtp.username_env
// / smtp.password_env hold ENV-VAR NAMES (never the secret itself);
// an empty name leaves the channel disabled. digest runs once per UTC
// day at digest_hour (0-23) when digest_enabled.
type NotificationsConfig struct {
	SlackWebhookURL   string    `yaml:"slack_webhook_url"`   // env-var NAME of the Slack incoming-webhook URL
	DiscordWebhookURL string    `yaml:"discord_webhook_url"` // env-var NAME of the Discord webhook URL
	DashboardBaseURL  string    `yaml:"dashboard_base_url"`  // public dashboard origin for digest links (optional)
	DigestEnabled     bool      `yaml:"digest_enabled"`      // daily project digest on/off
	DigestHour        int       `yaml:"digest_hour"`         // UTC hour [0,23] the digest fires (default 14)
	SMTP              SMTPNotif `yaml:"smtp"`
}

// SMTPNotif is the notifications.smtp relay (§3.1). username_env /
// password_env are env-var NAMES; never inline credentials.
type SMTPNotif struct {
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"` // default 587
	UsernameEnv string `yaml:"username_env"`
	PasswordEnv string `yaml:"password_env"`
	From        string `yaml:"from"`
	StartTLS    *bool  `yaml:"starttls"` // unset = true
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

// Defaults fills zero values with the spec defaults (§3.1).
func (c *Config) Defaults() {
	if c.Server.Listen == "" {
		c.Server.Listen = ":8080"
	}
	if c.Auth.JWTSecretEnv == "" {
		c.Auth.JWTSecretEnv = "SOLTI_JWT_SECRET"
	}
	if c.Deployment.VM.Image == "" {
		c.Deployment.VM.Image = ImageModeStock
	}
	if c.Deployment.VM.ImageFamily == "" {
		c.Deployment.VM.ImageFamily = "solti-worker-1"
	}
	if c.Deployment.VM.DiskGB == 0 {
		c.Deployment.VM.DiskGB = 50
	}
	if c.Storage.Provider == "" {
		c.Storage.Provider = "builtin"
	}
	if c.Storage.Prefix == "" {
		c.Storage.Prefix = "solti-workspaces"
	}
	if c.Registry.Provider == "" {
		c.Registry.Provider = "builtin"
	}
	if c.Router.Kind == "" {
		c.Router.Kind = "fixed_region_spot"
	}
	if c.Cost.PriceTable == "" {
		c.Cost.PriceTable = "bundled"
	}
	if c.Cost.ModelPriceTable == "" {
		c.Cost.ModelPriceTable = "bundled"
	}
	if c.Security.SecretsKeyEnv == "" {
		c.Security.SecretsKeyEnv = "SOLTI_SECRETS_KEY"
	}
	if c.Broker.Mode == "" {
		c.Broker.Mode = BrokerModeNone
	}
	if c.Notifications.DigestHour == 0 {
		c.Notifications.DigestHour = DefaultDigestHour
	}
	if c.Notifications.SMTP.Port == 0 {
		c.Notifications.SMTP.Port = 587
	}
	if c.Notifications.SMTP.StartTLS == nil {
		v := true
		c.Notifications.SMTP.StartTLS = &v
	}
}

// Validate fails fast on a config the control plane cannot honor (§3.1
// boot rules). A deployment with deployment.cloud unset is accepted (the
// listed boot rules do not require it) but any provider-dependent
// operation will refuse to run without it.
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
	if c.Deployment.Cloud != "" {
		switch c.Deployment.Cloud {
		case "gcp", "aws", "azure":
		case "fake":
			// Scriptable in-memory provider — e2e/test deployments only
			// (G-PACK harness; never a production cloud).
		default:
			return fmt.Errorf("config: deployment.cloud must be gcp, aws or azure (exactly one; no cross-cloud)")
		}
		if c.Deployment.Region == "" {
			return fmt.Errorf("config: deployment.region is required when deployment.cloud is set")
		}
		if c.Deployment.ProjectID == "" {
			return fmt.Errorf("config: deployment.project_id is required when deployment.cloud is set")
		}
		if c.Deployment.Cloud == "azure" {
			if c.Deployment.VM.SubnetID == "" {
				return fmt.Errorf("config: deployment.vm.subnet_id is required when deployment.cloud is azure (per-session NICs attach to the deployment's subnet; no VNet/NSG is created)")
			}
			if c.Deployment.VM.AzureResourceGroup == "" {
				return fmt.Errorf("config: deployment.vm.azure_resource_group is required when deployment.cloud is azure")
			}
		}
		switch c.Deployment.VM.Image {
		case ImageModeBaked, ImageModeStock:
		default:
			return fmt.Errorf("config: deployment.vm.image must be baked or stock")
		}
	}
	switch c.Storage.Provider {
	case "", "builtin", "gcs", "s3", "azblob", "s3compat":
	default:
		return fmt.Errorf("config: storage.provider must be builtin, gcs, s3, azblob or s3compat")
	}
	if c.Storage.Provider != "" && c.Storage.Provider != "builtin" && c.Storage.Bucket == "" {
		return fmt.Errorf("config: storage.bucket is required when storage.provider is %q", c.Storage.Provider)
	}
	switch c.Registry.Provider {
	case "", "builtin", "gar", "ecr", "acr", "oci":
	default:
		return fmt.Errorf("config: registry.provider must be builtin, gar, ecr, acr or oci")
	}
	if c.Registry.Provider != "" && c.Registry.Provider != "builtin" && c.Registry.Repository == "" {
		return fmt.Errorf("config: registry.repository is required when registry.provider is %q", c.Registry.Provider)
	}
	switch c.Router.Kind {
	case "", RouterKindFixedRegionSpot, RouterKindScarcity:
	default:
		return fmt.Errorf("config: router.kind must be fixed_region_spot or scarcity_intra_cloud")
	}
	if c.Router.Kind == "scarcity_intra_cloud" {
		if c.Router.Scarcity.BaseURL == "" || c.Router.Scarcity.APIKeyEnv == "" {
			return fmt.Errorf("config: router.kind=scarcity_intra_cloud requires router.scarcity.base_url and router.scarcity.api_key_env")
		}
	}
	if c.Cost.PriceTable != "bundled" && !strings.HasPrefix(c.Cost.PriceTable, "url:") {
		return fmt.Errorf("config: cost.price_table must be bundled or url:<json-url>")
	}
	if c.Cost.ModelPriceTable != "bundled" && !strings.HasPrefix(c.Cost.ModelPriceTable, "url:") {
		return fmt.Errorf("config: cost.model_price_table must be bundled or url:<json-url>")
	}
	switch c.Broker.Mode {
	case "", BrokerModeNone, BrokerModeHostIAM:
	default:
		return fmt.Errorf("config: broker.mode must be none or host_iam")
	}
	if c.Broker.Mode == BrokerModeHostIAM {
		switch c.Deployment.Cloud {
		case "aws":
			if c.Broker.AWSRoleARN == "" {
				return fmt.Errorf("config: broker.mode=host_iam with deployment.cloud=aws requires broker.aws_role_arn")
			}
		case "gcp":
			if c.Broker.GCPServiceAccount == "" {
				return fmt.Errorf("config: broker.mode=host_iam with deployment.cloud=gcp requires broker.gcp_service_account")
			}
		case "azure":
			// §7.6 asymmetry (owner-accepted): Azure gets no per-session
			// mint; host_iam is accepted and minting is a no-op.
		case "":
			return fmt.Errorf("config: broker.mode=host_iam requires deployment.cloud")
		}
	}
	if src := c.Broker.Sources.Vault; src.Addr != "" {
		if src.PathPrefix == "" || src.TokenEnv == "" {
			return fmt.Errorf("config: broker.sources.vault.addr requires path_prefix and token_env")
		}
	}
	if src := c.Broker.Sources.AWSSM; src.Region != "" {
		// Credentials arrive via the host identity env contract.
		_ = src
	}
	if src := c.Broker.Sources.GCPSM; src.Project != "" {
		// token_env is optional (host metadata identity is the default).
		_ = src
	}
	if src := c.Broker.Sources.AzureKeyVault; src.VaultURL != "" {
		if src.TokenEnv == "" {
			return fmt.Errorf("config: broker.sources.azure_keyvault.vault_url requires token_env")
		}
	}
	if c.Notifications.DigestHour < 0 || c.Notifications.DigestHour > 23 {
		return fmt.Errorf("config: notifications.digest_hour must be within [0, 23] (UTC)")
	}
	if c.Notifications.SMTP.Host != "" && c.Notifications.SMTP.From == "" {
		return fmt.Errorf("config: notifications.smtp.host requires notifications.smtp.from")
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

// SecretsKey resolves the AES-256-GCM session-secrets key (§12) from the
// configured env var name.
func (c *Config) SecretsKey() ([]byte, error) {
	v := os.Getenv(c.Security.SecretsKeyEnv)
	if v == "" {
		return nil, fmt.Errorf("config: %s is not set (required to store session env values sealed at rest)", c.Security.SecretsKeyEnv)
	}
	return []byte(v), nil
}

// ScarcityAPIKey resolves the sk_ key VALUE from the configured env var
// NAME (§3.1: "name of env var holding the sk_ key; never inline").
func (c *Config) ScarcityAPIKey() (string, error) {
	v := os.Getenv(c.Router.Scarcity.APIKeyEnv)
	if v == "" {
		return "", fmt.Errorf("config: %s is not set (scarcity router key)", c.Router.Scarcity.APIKeyEnv)
	}
	return v, nil
}

// SlackWebhook resolves the Slack incoming-webhook URL from the env var
// NAMED by notifications.slack_webhook_url (§9.5; secret value never
// inlined in config). Empty name = channel disabled ("", nil).
func (c *Config) SlackWebhook() (string, error) {
	name := c.Notifications.SlackWebhookURL
	if name == "" {
		return "", nil
	}
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("config: %s is not set (notifications.slack_webhook_url names this env var)", name)
	}
	return v, nil
}

// DiscordWebhook resolves the Discord webhook URL from the env var
// NAMED by notifications.discord_webhook_url (§9.5). Empty name =
// channel disabled ("", nil).
func (c *Config) DiscordWebhook() (string, error) {
	name := c.Notifications.DiscordWebhookURL
	if name == "" {
		return "", nil
	}
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("config: %s is not set (notifications.discord_webhook_url names this env var)", name)
	}
	return v, nil
}

// StartTLSEnabled reports the effective notifications.smtp.starttls
// value (default true).
func (c *Config) StartTLSEnabled() bool {
	return c.Notifications.SMTP.StartTLS == nil || *c.Notifications.SMTP.StartTLS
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

// applyEnvOverrides maps SOLTI_ + upper-snake keys onto the struct.
// Keys are resolved against the known field paths so that
// SOLTI_DATABASE_URL and SOLTI_SERVER_DB both work.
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
	if v := os.Getenv("SOLTI_SERVER_PUBLIC_URL"); v != "" {
		c.Server.PublicURL = v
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
	if v := os.Getenv("SOLTI_DEPLOYMENT_CLOUD"); v != "" {
		c.Deployment.Cloud = v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_REGION"); v != "" {
		c.Deployment.Region = v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_PROJECT_ID"); v != "" {
		c.Deployment.ProjectID = v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_VM_IMAGE"); v != "" {
		c.Deployment.VM.Image = v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_VM_IMAGE_FAMILY"); v != "" {
		c.Deployment.VM.ImageFamily = v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_VM_WORKER_BINARIES_URL"); v != "" {
		// Env override added with the stock install hook itself (the
		// .env.example documents this name; only the YAML key worked
		// before — found by the dogfood cron live leg).
		c.Deployment.VM.WorkerBinariesURL = v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_VM_DISK_GB"); v != "" {
		if n := atoi(v); n > 0 {
			c.Deployment.VM.DiskGB = n
		}
	}
	if os.Getenv("SOLTI_DEPLOYMENT_VM_SPOT") != "" {
		v := truthy(os.Getenv("SOLTI_DEPLOYMENT_VM_SPOT"))
		c.Deployment.VM.Spot = &v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_VM_SUBNET_ID"); v != "" {
		c.Deployment.VM.SubnetID = v
	}
	if v := os.Getenv("SOLTI_DEPLOYMENT_AZURE_RESOURCE_GROUP"); v != "" {
		c.Deployment.VM.AzureResourceGroup = v
	}
	if v := os.Getenv("SOLTI_BROKER_MODE"); v != "" {
		c.Broker.Mode = v
	}
	if v := os.Getenv("SOLTI_BROKER_AWS_ROLE_ARN"); v != "" {
		c.Broker.AWSRoleARN = v
	}
	if v := os.Getenv("SOLTI_BROKER_GCP_SERVICE_ACCOUNT"); v != "" {
		c.Broker.GCPServiceAccount = v
	}
	if v := os.Getenv("SOLTI_STORAGE_PROVIDER"); v != "" {
		c.Storage.Provider = v
	}
	if v := os.Getenv("SOLTI_STORAGE_BUCKET"); v != "" {
		c.Storage.Bucket = v
	}
	if v := os.Getenv("SOLTI_STORAGE_PREFIX"); v != "" {
		c.Storage.Prefix = v
	}
	if v := os.Getenv("SOLTI_STORAGE_ENDPOINT"); v != "" {
		c.Storage.Endpoint = v
	}
	if v := os.Getenv("SOLTI_REGISTRY_PROVIDER"); v != "" {
		c.Registry.Provider = v
	}
	if v := os.Getenv("SOLTI_REGISTRY_REPOSITORY"); v != "" {
		c.Registry.Repository = v
	}
	if v := os.Getenv("SOLTI_REGISTRY_ENDPOINT"); v != "" {
		c.Registry.Endpoint = v
	}
	if v := os.Getenv("SOLTI_ROUTER_KIND"); v != "" {
		c.Router.Kind = v
	}
	if v := os.Getenv("SOLTI_ROUTER_SCARCITY_BASE_URL"); v != "" {
		c.Router.Scarcity.BaseURL = v
	}
	if v := os.Getenv("SOLTI_ROUTER_SCARCITY_API_KEY_ENV"); v != "" {
		c.Router.Scarcity.APIKeyEnv = v
	}
	if v := os.Getenv("SOLTI_COST_PRICE_TABLE"); v != "" {
		c.Cost.PriceTable = v
	}
	if v := os.Getenv("SOLTI_COST_MODEL_PRICE_TABLE"); v != "" {
		c.Cost.ModelPriceTable = v
	}
	if os.Getenv("SOLTI_TELEMETRY_PROMETHEUS") != "" {
		c.Telemetry.Prometheus = truthy(os.Getenv("SOLTI_TELEMETRY_PROMETHEUS"))
	}
	if v := os.Getenv("SOLTI_GATEWAY_PUBLIC_WS_URL"); v != "" {
		c.Gateway.PublicWSURL = v
	}
	if v := os.Getenv("SOLTI_REDIS_ADDR"); v != "" {
		c.Redis.Addr = v
	}
	if v := os.Getenv("SOLTI_SECURITY_SECRETS_KEY_ENV"); v != "" {
		c.Security.SecretsKeyEnv = v
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_SLACK_WEBHOOK_URL"); v != "" {
		c.Notifications.SlackWebhookURL = v
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_DISCORD_WEBHOOK_URL"); v != "" {
		c.Notifications.DiscordWebhookURL = v
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_DASHBOARD_BASE_URL"); v != "" {
		c.Notifications.DashboardBaseURL = v
	}
	if os.Getenv("SOLTI_NOTIFICATIONS_DIGEST_ENABLED") != "" {
		c.Notifications.DigestEnabled = truthy(os.Getenv("SOLTI_NOTIFICATIONS_DIGEST_ENABLED"))
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_DIGEST_HOUR"); v != "" {
		if n := atoi(v); n >= 0 {
			c.Notifications.DigestHour = n
		}
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_SMTP_HOST"); v != "" {
		c.Notifications.SMTP.Host = v
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_SMTP_PORT"); v != "" {
		if n := atoi(v); n > 0 {
			c.Notifications.SMTP.Port = n
		}
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_SMTP_USERNAME_ENV"); v != "" {
		c.Notifications.SMTP.UsernameEnv = v
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_SMTP_PASSWORD_ENV"); v != "" {
		c.Notifications.SMTP.PasswordEnv = v
	}
	if v := os.Getenv("SOLTI_NOTIFICATIONS_SMTP_FROM"); v != "" {
		c.Notifications.SMTP.From = v
	}
	if os.Getenv("SOLTI_NOTIFICATIONS_SMTP_STARTTLS") != "" {
		v := truthy(os.Getenv("SOLTI_NOTIFICATIONS_SMTP_STARTTLS"))
		c.Notifications.SMTP.StartTLS = &v
	}
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func atoi(v string) int {
	n := 0
	for _, r := range strings.TrimSpace(v) {
		if r < '0' || r > '9' {
			return -1
		}
		n = n*10 + int(r-'0')
	}
	return n
}
