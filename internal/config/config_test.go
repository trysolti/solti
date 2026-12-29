package config

import (
	"os"
	"path/filepath"
	"strings"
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

func TestDeploymentBlockAndDefaults(t *testing.T) {
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	path := writeTemp(t, `
deployment:
  cloud: gcp
  region: us-central1
  project_id: my-gcp-project
  vm:
    image: baked
    image_family: solti-worker-1
    disk_gb: 50
    spot: true
storage:
  provider: builtin
registry:
  provider: builtin
router:
  kind: fixed_region_spot
cost:
  price_table: bundled
telemetry:
  prometheus: true
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if cfg.Deployment.Cloud != "gcp" || cfg.Deployment.Region != "us-central1" || cfg.Deployment.ProjectID != "my-gcp-project" {
		t.Fatalf("deployment block = %+v", cfg.Deployment)
	}
	if cfg.Deployment.VM.Image != ImageModeBaked || cfg.Deployment.VM.ImageFamily != "solti-worker-1" || cfg.Deployment.VM.DiskGB != 50 {
		t.Fatalf("deployment.vm = %+v", cfg.Deployment.VM)
	}
	if !cfg.Deployment.VM.SpotEnabled() {
		t.Fatal("spot should default to true (§3.1)")
	}
	if cfg.Storage.Provider != "builtin" || cfg.Storage.Prefix != "solti-workspaces" {
		t.Fatalf("storage defaults = %+v", cfg.Storage)
	}
	if cfg.Registry.Provider != "builtin" {
		t.Fatalf("registry default = %q", cfg.Registry.Provider)
	}
	if cfg.Router.Kind != "fixed_region_spot" {
		t.Fatalf("router default = %q", cfg.Router.Kind)
	}
	if cfg.Cost.PriceTable != "bundled" {
		t.Fatalf("cost default = %q", cfg.Cost.PriceTable)
	}
	if !cfg.Telemetry.Prometheus {
		t.Fatal("telemetry.prometheus should default to true")
	}
}

func TestVMUnsetDefaultsToStockSpot(t *testing.T) {
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if cfg.Deployment.VM.Image != ImageModeStock {
		t.Fatalf("default vm.image = %q, want stock", cfg.Deployment.VM.Image)
	}
	if !cfg.Deployment.VM.SpotEnabled() {
		t.Fatal("default spot should be true")
	}
}

func TestEnvOverridesProviderBlocks(t *testing.T) {
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	t.Setenv("SOLTI_DEPLOYMENT_CLOUD", "aws")
	t.Setenv("SOLTI_DEPLOYMENT_REGION", "us-east-1")
	t.Setenv("SOLTI_DEPLOYMENT_PROJECT_ID", "123456789012")
	t.Setenv("SOLTI_DEPLOYMENT_VM_DISK_GB", "100")
	t.Setenv("SOLTI_DEPLOYMENT_VM_SPOT", "false")
	t.Setenv("SOLTI_STORAGE_PROVIDER", "s3")
	t.Setenv("SOLTI_STORAGE_BUCKET", "my-bucket")
	t.Setenv("SOLTI_REGISTRY_PROVIDER", "ecr")
	t.Setenv("SOLTI_REGISTRY_REPOSITORY", "solti/sessions")
	t.Setenv("SOLTI_ROUTER_SCARCITY_BASE_URL", "https://api.scarcity.example")
	t.Setenv("SOLTI_ROUTER_SCARCITY_API_KEY_ENV", "SCARCITY_KEY")
	t.Setenv("SOLTI_COST_PRICE_TABLE", "url:https://example/prices.json")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if cfg.Deployment.Cloud != "aws" || cfg.Deployment.Region != "us-east-1" || cfg.Deployment.ProjectID != "123456789012" {
		t.Fatalf("deployment env overrides = %+v", cfg.Deployment)
	}
	if cfg.Deployment.VM.DiskGB != 100 || cfg.Deployment.VM.SpotEnabled() {
		t.Fatalf("vm env overrides = %+v", cfg.Deployment.VM)
	}
	if cfg.Storage.Provider != "s3" || cfg.Storage.Bucket != "my-bucket" {
		t.Fatalf("storage env overrides = %+v", cfg.Storage)
	}
	if cfg.Registry.Provider != "ecr" || cfg.Registry.Repository != "solti/sessions" {
		t.Fatalf("registry env overrides = %+v", cfg.Registry)
	}
	if cfg.Router.Scarcity.BaseURL != "https://api.scarcity.example" || cfg.Router.Scarcity.APIKeyEnv != "SCARCITY_KEY" {
		t.Fatalf("scarcity env overrides = %+v", cfg.Router.Scarcity)
	}
	if cfg.Cost.PriceTable != "url:https://example/prices.json" {
		t.Fatalf("cost env override = %q", cfg.Cost.PriceTable)
	}
}

func TestBootFailFastRules(t *testing.T) {
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	cases := []struct {
		yaml string
		want string
	}{
		{`deployment:
  cloud: kubernetes
`, "deployment.cloud must be gcp, aws or azure"},
		{`deployment:
  cloud: gcp
`, "deployment.region is required"},
		{`deployment:
  cloud: gcp
  region: us-central1
`, "deployment.project_id is required"},
		{`deployment:
  cloud: gcp
  region: us-central1
  project_id: p
  vm:
    image: golden
`, "deployment.vm.image must be baked or stock"},
		{`storage:
  provider: gcs
`, "storage.bucket is required"},
		{`storage:
  provider: dropbox
`, "storage.provider must be"},
		{`registry:
  provider: gar
`, "registry.repository is required"},
		{`router:
  kind: scarcity_intra_cloud
`, "router.scarcity.base_url and router.scarcity.api_key_env"},
		{`router:
  kind: least_cost
`, "router.kind must be"},
		{`cost:
  price_table: inline
`, "cost.price_table must be"},
	}
	for i, tc := range cases {
		path := writeTemp(t, tc.yaml)
		_, err := Load(path)
		if err == nil {
			t.Fatalf("case %d (%s): Load succeeded, want fail-fast", i, tc.want)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("case %d: error %q, want contains %q", i, err.Error(), tc.want)
		}
	}
}

func TestScarcityKeyResolvedFromEnvName(t *testing.T) {
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	path := writeTemp(t, "router:\n  kind: scarcity_intra_cloud\n  scarcity:\n    base_url: https://api.scarcity.example\n    api_key_env: MY_SCARCITY_KEY\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if _, err := cfg.ScarcityAPIKey(); err == nil {
		t.Fatal("ScarcityAPIKey with unset env succeeded, want error")
	}
	t.Setenv("MY_SCARCITY_KEY", "sk_testvalue")
	key, err := cfg.ScarcityAPIKey()
	if err != nil || key != "sk_testvalue" {
		t.Fatalf("ScarcityAPIKey = %q, %v", key, err)
	}
}

func TestSecretsKeyResolution(t *testing.T) {
	cfg := &Config{}
	cfg.Defaults()
	t.Setenv("SOLTI_SECRETS_KEY", "")
	if _, err := cfg.SecretsKey(); err == nil {
		t.Fatal("SecretsKey with unset env succeeded, want error")
	}
	t.Setenv("SOLTI_SECRETS_KEY", "0123456789abcdef0123456789abcdef")
	key, err := cfg.SecretsKey()
	if err != nil || string(key) != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("SecretsKey = %q, %v", key, err)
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

func TestBrokerDefaultsAndValidation(t *testing.T) {
	cfg := &Config{Server: ServerConfig{DB: "postgres://test/solti"}}
	cfg.Defaults()
	if cfg.Broker.Mode != BrokerModeNone {
		t.Fatalf("default broker.mode = %q, want none", cfg.Broker.Mode)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default broker config invalid: %v", err)
	}

	// host_iam requires the deployment cloud + the matching identity.
	cfg.Broker.Mode = BrokerModeHostIAM
	if err := cfg.Validate(); err == nil {
		t.Fatal("host_iam without deployment.cloud accepted")
	}
	cfg.Deployment.Cloud = "aws"
	cfg.Deployment.Region = "us-east-1"
	cfg.Deployment.ProjectID = "123456789"
	if err := cfg.Validate(); err == nil {
		t.Fatal("host_iam + cloud=aws without aws_role_arn accepted")
	}
	cfg.Broker.AWSRoleARN = "arn:aws:iam::123456789:role/solti-runs"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid aws host_iam rejected: %v", err)
	}

	cfg.Broker.AWSRoleARN = ""
	cfg.Deployment.Cloud = "gcp"
	if err := cfg.Validate(); err == nil {
		t.Fatal("host_iam + cloud=gcp without gcp_service_account accepted")
	}
	cfg.Broker.GCPServiceAccount = "runs@proj.iam.gserviceaccount.com"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid gcp host_iam rejected: %v", err)
	}

	// Azure host_iam is accepted (§7.6 asymmetry: passthrough only).
	cfg.Broker.GCPServiceAccount = ""
	cfg.Deployment.Cloud = "azure"
	cfg.Deployment.VM.SubnetID = "/subscriptions/s/resourceGroups/g/providers/Microsoft.Network/virtualNetworks/v/subnets/n"
	cfg.Deployment.VM.AzureResourceGroup = "g"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("azure host_iam (passthrough) rejected: %v", err)
	}

	// Unknown mode fails fast.
	cfg.Broker.Mode = "borrowed"
	if err := cfg.Validate(); err == nil {
		t.Fatal("unknown broker.mode accepted")
	}
}

func TestBrokerSourcesValidation(t *testing.T) {
	cfg := &Config{Server: ServerConfig{DB: "postgres://test/solti"}}
	cfg.Defaults()
	cfg.Broker.Sources.Vault.Addr = "https://vault.example.com"
	if err := cfg.Validate(); err == nil {
		t.Fatal("vault addr without path_prefix/token_env accepted")
	}
	cfg.Broker.Sources.Vault.PathPrefix = "secret/data/solti"
	cfg.Broker.Sources.Vault.TokenEnv = "VAULT_TOKEN"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("complete vault source rejected: %v", err)
	}

	cfg.Broker.Sources.AzureKeyVault.VaultURL = "https://solti.vault.azure.net"
	if err := cfg.Validate(); err == nil {
		t.Fatal("azure_keyvault without token_env accepted")
	}
	cfg.Broker.Sources.AzureKeyVault.TokenEnv = "AZURE_KV_TOKEN"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("complete azure_keyvault source rejected: %v", err)
	}
}

func TestNotificationsDefaultsAndEnvSecretIndirection(t *testing.T) {
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if cfg.Notifications.DigestHour != DefaultDigestHour || cfg.Notifications.DigestEnabled {
		t.Fatalf("digest defaults = hour %d enabled %v, want %d/false", cfg.Notifications.DigestHour, cfg.Notifications.DigestEnabled, DefaultDigestHour)
	}
	if cfg.Notifications.SMTP.Port != 587 || !cfg.StartTLSEnabled() {
		t.Fatalf("smtp defaults = port %d starttls %v, want 587/true", cfg.Notifications.SMTP.Port, cfg.StartTLSEnabled())
	}
	// Empty channel names = disabled channels (no error).
	if v, err := cfg.SlackWebhook(); v != "" || err != nil {
		t.Fatalf("unconfigured slack = %q %v, want disabled", v, err)
	}

	// Env overrides for the whole block; the webhook config values are
	// ENV-VAR NAMES, resolved at send time.
	t.Setenv("SOLTI_NOTIFICATIONS_SLACK_WEBHOOK_URL", "SOLTI_TEST_SLACK_URL")
	t.Setenv("SOLTI_NOTIFICATIONS_DISCORD_WEBHOOK_URL", "SOLTI_TEST_DISCORD_URL")
	t.Setenv("SOLTI_NOTIFICATIONS_DIGEST_ENABLED", "true")
	t.Setenv("SOLTI_NOTIFICATIONS_DIGEST_HOUR", "6")
	t.Setenv("SOLTI_NOTIFICATIONS_SMTP_HOST", "smtp.example.com")
	t.Setenv("SOLTI_NOTIFICATIONS_SMTP_FROM", "digests@example.com")
	t.Setenv("SOLTI_TEST_SLACK_URL", "https://hooks.slack.com/services/T/B/X")
	t.Setenv("SOLTI_TEST_DISCORD_URL", "https://discord.com/api/webhooks/1/x")
	cfg, err = Load("")
	if err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if !cfg.Notifications.DigestEnabled || cfg.Notifications.DigestHour != 6 {
		t.Fatalf("digest env = %+v", cfg.Notifications)
	}
	if cfg.Notifications.SlackWebhookURL != "SOLTI_TEST_SLACK_URL" {
		t.Fatalf("slack config = %q, want the env-var NAME", cfg.Notifications.SlackWebhookURL)
	}
	if slack, err := cfg.SlackWebhook(); err != nil || slack != "https://hooks.slack.com/services/T/B/X" {
		t.Fatalf("slack resolve = %q %v", slack, err)
	}
	if discord, err := cfg.DiscordWebhook(); err != nil || discord != "https://discord.com/api/webhooks/1/x" {
		t.Fatalf("discord resolve = %q %v", discord, err)
	}
	// A named-but-unset env var fails the channel (the scheduler warns
	// and disables it).
	t.Setenv("SOLTI_TEST_DISCORD_URL", "")
	if _, err := cfg.DiscordWebhook(); err == nil {
		t.Fatal("unset discord env resolved without error")
	}
	// smtp host without from fails boot validation.
	t.Setenv("SOLTI_NOTIFICATIONS_SMTP_FROM", "")
	if _, err := Load(""); err == nil {
		t.Fatal("smtp host without from succeeded, want fail-fast")
	}
	// digest_hour bounds.
	t.Setenv("SOLTI_NOTIFICATIONS_SMTP_HOST", "")
	t.Setenv("SOLTI_NOTIFICATIONS_SMTP_FROM", "d@e.com")
	t.Setenv("SOLTI_NOTIFICATIONS_DIGEST_HOUR", "24")
	if _, err := Load(""); err == nil {
		t.Fatal("digest_hour 24 succeeded, want fail-fast")
	}
}
