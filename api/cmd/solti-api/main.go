// solti-api — REST API, built-in auth, first-boot bootstrap, provider
// orchestration (solti-oss spec §2). Startup order (§5): config → DB →
// migrations → bootstrap → listen.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/api/internal/bootstrap"
	"github.com/solti-oss/solti/api/internal/server"
	"github.com/solti-oss/solti/internal/broker"
	"github.com/solti-oss/solti/internal/cost"
	"github.com/solti-oss/solti/internal/config"
	"github.com/solti-oss/solti/internal/db"
	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/provider"
	"github.com/solti-oss/solti/internal/redisx"
	"github.com/solti-oss/solti/internal/secretsbox"
)

func main() {
	configPath := flag.String("config", "", "path to config.yaml (env SOLTI_* overrides apply)")
	// -bootstrap-only runs migrations + the declarative first-boot
	// bootstrap (§5) and exits — the Helm bootstrap Job (§10.2) uses it
	// to land 1 user/1 org/1 project BEFORE the API deploys roll out.
	bootstrapOnly := flag.Bool("bootstrap-only", false, "apply migrations + bootstrap then exit (§10.2 bootstrap Job)")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(1)
	}
	if err := run(cfg, *bootstrapOnly, logger); err != nil {
		logger.Error("solti-api exited with error", "err", err)
		os.Exit(1)
	}
}

func run(cfg *config.Config, bootstrapOnly bool, logger *slog.Logger) error {
	ctx := context.Background()

	secret, err := cfg.JWTSecret()
	if err != nil {
		return err
	}
	tokens, err := auth.NewTokenIssuer(secret)
	if err != nil {
		return fmt.Errorf("jwt issuer: %w", err)
	}

	// §12: session env values are sealed at rest with SOLTI_SECRETS_KEY.
	// The key is not in the §3.1 boot fail-fast list, so an unset key is
	// a warning: agent-session creation fails closed until it is set.
	var sealer *secretsbox.Sealer
	if secretsKey := os.Getenv(cfg.Security.SecretsKeyEnv); secretsKey != "" {
		sealer, err = secretsbox.New([]byte(secretsKey))
		if err != nil {
			return err
		}
	} else {
		logger.Warn("session-secrets key unset; agent-session creation is disabled", "env", cfg.Security.SecretsKeyEnv)
	}

	pool, err := db.Open(ctx, cfg.Server.DB)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	logger.Info("migrations applied")

	// Declarative headless first-boot bootstrap (§5.2): runs only when
	// SOLTI_BOOTSTRAP_FILE or any SOLTI_BOOTSTRAP_* env is present.
	if bootstrap.ShouldRun(os.Getenv) {
		decl, err := bootstrap.Load(os.Getenv)
		if err != nil {
			return fmt.Errorf("bootstrap declaration: %w", err)
		}
		runner := bootstrap.NewRunner()
		res, err := runner.Run(ctx, pool, decl, os.Getenv, logger)
		if err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
		logger.Info("bootstrap finished", "status", string(res.Status))
	} else if bootstrapOnly {
		logger.Info("bootstrap-only requested but no §5 declaration is configured (SOLTI_BOOTSTRAP_* envs or SOLTI_BOOTSTRAP_FILE)")
	}
	if bootstrapOnly {
		// §10.2 Helm bootstrap Job: migrations + bootstrap applied, the
		// single-run digest guard (§5.2) keeps API-pod startups no-op.
		logger.Info("bootstrap-only run complete")
		return nil
	}

	// External providers (§3.3/§3.4) for the §7.2 bundle. builtin = the
	// bundled MinIO (s3compat) and registry:2 (oci via the API's /v2/
	// pull proxy) — wired when their endpoints/credentials are
	// configured (compose/helm); a bare dev run keeps nil providers and
	// the bundle omits those parts.
	storageProv, err := provider.Storage(cfg, provider.StorageDeps{
		AccessKey: os.Getenv("SOLTI_STORAGE_ACCESS_KEY"),
		SecretKey: os.Getenv("SOLTI_STORAGE_SECRET_KEY"),
	})
	if err != nil {
		return err
	}
	registryProv, err := provider.Registry(cfg, provider.RegistryDeps{
		PublicURL: cfg.Server.PublicURL,
		Username:  os.Getenv("SOLTI_REGISTRY_USERNAME"),
		Password:  os.Getenv("SOLTI_REGISTRY_PASSWORD"),
	})
	if err != nil {
		return err
	}

	// §12: Prometheus instrumentation shared by the whole surface.
	metricsSet := metrics.New()

	// §7.6 credential broker (W13): dispatch-time reference resolution
	// (project registry + configured external stores) and per-run
	// host-IAM minting (broker.mode=host_iam). Minters are constructed
	// per-cloud so default deployments never touch cloud APIs.
	brokerSvc, err := buildBroker(cfg, pool, sealer, os.Getenv)
	if err != nil {
		return fmt.Errorf("broker: %w", err)
	}

	// §4/§8/§10.2: the Redis coordination layer (login token bucket;
	// pub/sub bridge consumers connect their own client). Empty addr =
	// disabled (in-process fixed-window throttle stays).
	rdb, err := redisx.New(cfg.Redis.Addr)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()

	// server.New installs the default login throttle (fixed window,
	// 10 failures/min); the Redis token bucket replaces it when Redis
	// is configured (§4).
	opts := []server.Option{
		server.WithSealer(sealer),
		server.WithStorage(storageProv),
		server.WithRegistry(registryProv),
		server.WithGatewayWSURL(cfg.Gateway.PublicWSURL),
		server.WithMetrics(metricsSet),
		server.WithBroker(brokerSvc),
		// §9.3 spend endpoint: the same §11 price-table sources as the
		// scheduler, so the dashboard sees the monthly cap's own numbers.
		server.WithCost(cost.NewEstimatorFor(cfg.Cost.PriceTable, cfg.Cost.ModelPriceTable)),
		// §9.1 tunnel auto-dispatch lookups are HMAC-signed with the
		// shared §4 secret (the session-gateway signs, the api verifies).
		server.WithSigningSecret(secret),
	}
	if rdb.Enabled() {
		opts = append(opts, server.WithLoginThrottle(server.NewRedisThrottle(rdb, 10, time.Minute)))
	}
	// §3.4 builtin pull proxy: /v2/* → internal registry:2 (creds
	// enforced at the proxy; the internal registry is never exposed).
	if cfg.Registry.Endpoint != "" {
		rp, err := server.NewRegistryProxy(cfg.Registry.Endpoint,
			os.Getenv("SOLTI_REGISTRY_USERNAME"), os.Getenv("SOLTI_REGISTRY_PASSWORD"))
		if err != nil {
			return fmt.Errorf("registry proxy: %w", err)
		}
		opts = append(opts, server.WithRegistryProxy(rp))
	}
	// CLI PKCE flow (§4): the DB-backed store shares pending starts and
	// single-use codes across replicas (§4 CLIAuthStore "production
	// backings persist across API replicas").
	handler := server.New(pool, tokens, auth.NewPGCLIAuthStore(pool), opts...)

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           handler.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	logger.Info("solti-api listening", "addr", cfg.Server.Listen)
	err = srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// buildBroker wires the §7.6 broker from config: the project registry
// source always; external stores and minters per broker.sources /
// broker.mode. Only host_iam + a matching deployment.cloud constructs
// the real minters (host-attached identity, decision B-3).
func buildBroker(cfg *config.Config, pool *pgxpool.Pool, sealer *secretsbox.Sealer, getenv func(string) string) (*broker.Broker, error) {
	b := broker.New()
	b.Mode = cfg.Broker.Mode
	b.Cloud = cfg.Deployment.Cloud
	b.AWSRoleARN = cfg.Broker.AWSRoleARN
	b.GCPServiceAccount = cfg.Broker.GCPServiceAccount
	b.GCPScopes = cfg.Broker.GCPScopes
	b.Sealer = sealer
	b.Registry = broker.NewPGRegistry(pool)
	sources := map[string]broker.SecretSource{}
	if src := cfg.Broker.Sources.Vault; src.Addr != "" {
		sources[broker.StoreVault] = &broker.VaultSource{Addr: src.Addr, TokenEnv: src.TokenEnv, PathPrefix: src.PathPrefix, Getenv: getenv}
	}
	if src := cfg.Broker.Sources.AWSSM; src.Region != "" {
		sources[broker.StoreAWSSM] = &broker.AWSSMSource{Region: src.Region}
	}
	if src := cfg.Broker.Sources.GCPSM; src.Project != "" {
		sources[broker.StoreGCPSM] = &broker.GCPSMSource{Project: src.Project, TokenEnv: src.TokenEnv}
	}
	if src := cfg.Broker.Sources.AzureKeyVault; src.VaultURL != "" {
		sources[broker.StoreAzureKV] = &broker.AzureKVSource{VaultURL: src.VaultURL, TokenEnv: src.TokenEnv}
	}
	b.Sources = sources
	if b.Mode == config.BrokerModeHostIAM {
		switch b.Cloud {
		case "aws":
			b.AWS = &broker.STSMinter{Creds: broker.AWSHostCredentials{
				AccessKeyID:     getenv("AWS_ACCESS_KEY_ID"),
				SecretAccessKey: getenv("AWS_SECRET_ACCESS_KEY"),
				SessionToken:    getenv("AWS_SESSION_TOKEN"),
				Region:          cfg.Deployment.Region,
			}}
		case "gcp":
			b.GCP = &broker.GCPTokenMinter{}
		case "azure":
			// §7.6 asymmetry (owner-accepted): no per-session mint; the
			// broker records azure:passthrough in credential_refs.
		}
	}
	return b, nil
}
