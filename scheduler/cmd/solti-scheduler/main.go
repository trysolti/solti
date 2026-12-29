// solti-scheduler — session dispatch, cron agent session ticks,
// idle-kill, teardown (solti-oss spec §2, §8, §9). The tick loop
// (§8: provision / supervise / cron / idle-kill / orphan reaper) runs
// against the single-cloud provider layer (§3.2–3.5); the Redis
// coordination layer (§8 locks/cooldowns via SOLTI_REDIS_ADDR) makes it
// multi-replica safe. Cron dispatch (§9) is the CronPass: due
// definitions claimed with recomputed next_run_at, concurrency policy
// evaluated, linked sessions spawned, terminal runs synced + webhooks
// fired.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/solti-oss/solti/internal/config"
	"github.com/solti-oss/solti/internal/cost"
	"github.com/solti-oss/solti/internal/db"
	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/notify"
	"github.com/solti-oss/solti/internal/provider"
	"github.com/solti-oss/solti/internal/redisx"
	"github.com/solti-oss/solti/internal/secretsbox"
	"github.com/solti-oss/solti/internal/vmtoken"
	"github.com/solti-oss/solti/scheduler/loop"
)

func main() {
	configPath := flag.String("config", "", "path to config.yaml (env SOLTI_* overrides apply)")
	tick := flag.Duration("tick", 0, "tick interval (default from SOLTI_SCHEDULER_TICK, else 5s)")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(1)
	}
	if err := run(cfg, *tick, logger); err != nil {
		logger.Error("solti-scheduler exited with error", "err", err)
		os.Exit(1)
	}
}

func run(cfg *config.Config, tick time.Duration, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.Deployment.Cloud == "" {
		return errors.New("scheduler requires deployment.cloud (single cloud per deployment, §3)")
	}
	if cfg.Server.PublicURL == "" {
		return errors.New("scheduler requires server.public_url (the SOLTI_API_URL baked into the §7.2 user-data payload)")
	}

	pool, err := db.Open(ctx, cfg.Server.DB)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Providers (§3.2–3.5): single cloud, boot fail-fast (§3.1) — the
	// scarcity router probes reachability here via provider.Router.
	prov, err := provider.Compute(cfg)
	if err != nil {
		return err
	}
	routerIface, err := provider.Router(ctx, cfg, prov)
	if err != nil {
		return err
	}

	// Stock-image resolution (§7.4); baked mode uses the family ref.
	baker, err := provider.Baker(cfg)
	if err != nil {
		return err
	}

	metricsSet := metrics.New()
	// §8: the Redis coordination layer (locks + cooldowns). Empty addr
	// = disabled (single-replica in-process behavior).
	rdb, err := redisx.New(cfg.Redis.Addr)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()
	// §3.3 StorageProvider for the §7.1 terminal-state workspace sync +
	// §9.1 cron workspace volumes (nil = no endpoint; sync skips).
	storageProv, err := provider.Storage(cfg, provider.StorageDeps{
		AccessKey: os.Getenv("SOLTI_STORAGE_ACCESS_KEY"),
		SecretKey: os.Getenv("SOLTI_STORAGE_SECRET_KEY"),
	})
	if err != nil {
		return err
	}
	// §12 sealer: unseals §9.2 cron webhook secrets at fire time (the
	// same SOLTI_SECRETS_KEY the api seals them with). Absent = webhook
	// delivery is skipped with a warning.
	var sealer *secretsbox.Sealer
	if secretsKey := os.Getenv(cfg.Security.SecretsKeyEnv); secretsKey != "" {
		sealer, err = secretsbox.New([]byte(secretsKey))
		if err != nil {
			return err
		}
	} else {
		logger.Warn("session-secrets key unset on the scheduler; cron webhook delivery is disabled", "env", cfg.Security.SecretsKeyEnv)
	}
	// W14 §9.5 notification channels: Slack/Discord incoming webhooks +
	// SMTP. Webhook URLs and SMTP credentials resolve from the env vars
	// NAMED by the notifications config (never inline); resolution
	// failures disable that channel with a warning (the scheduler runs
	// fine without notifications).
	notifier := &notify.Channels{}
	if slackURL, err := cfg.SlackWebhook(); err != nil {
		logger.Warn("notifications: slack channel disabled", "err", err)
	} else {
		notifier.SlackURL = slackURL
	}
	if discordURL, err := cfg.DiscordWebhook(); err != nil {
		logger.Warn("notifications: discord channel disabled", "err", err)
	} else {
		notifier.DiscordURL = discordURL
	}
	if cfg.Notifications.SMTP.Host != "" {
		notifier.SMTP = notify.SMTP{
			Host:     cfg.Notifications.SMTP.Host,
			Port:     cfg.Notifications.SMTP.Port,
			Username: os.Getenv(cfg.Notifications.SMTP.UsernameEnv),
			Password: os.Getenv(cfg.Notifications.SMTP.PasswordEnv),
			From:     cfg.Notifications.SMTP.From,
			StartTLS: cfg.StartTLSEnabled(),
		}
	}
	if !notifier.Enabled() {
		logger.Info("notifications: no channels configured; run digests are stored but not pushed")
	}
	l := &loop.Loop{
		Store:             loop.NewPGStore(pool),
		Compute:           prov,
		Router:            routerIface,
		Tokens:            vmtoken.NewStore(vmtoken.NewPGBackend(pool)),
		Baker:             baker,
		Cost:              cost.NewEstimatorFor(cfg.Cost.PriceTable, cfg.Cost.ModelPriceTable),
		Metrics:           metricsSet,
		Log:               logger,
		Coord:             rdb.Coordination(logger),
		Storage:           storageProv,
		Sealer:            sealer,
		Notifier:          notifier,
		DigestEnabled:     cfg.Notifications.DigestEnabled,
		DigestHour:        cfg.Notifications.DigestHour,
		DashboardBaseURL:  cfg.Notifications.DashboardBaseURL,
		Cloud:             cfg.Deployment.Cloud,
		Region:            cfg.Deployment.Region,
		ProjectID:         cfg.Deployment.ProjectID,
		DiskGB:            cfg.Deployment.VM.DiskGB,
		ImageMode:         cfg.Deployment.VM.Image,
		ImageFamily:       cfg.Deployment.VM.ImageFamily,
		WorkerBinariesURL: cfg.Deployment.VM.WorkerBinariesURL,
		APIURL:            cfg.Server.PublicURL,
		Tick:              tick,
	}
	if t := os.Getenv("SOLTI_SCHEDULER_TICK"); t != "" && tick == 0 {
		if d, err := time.ParseDuration(t); err == nil && d > 0 {
			l.Tick = d
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.Handle("GET /metrics", metricsSet.Handler())
	health := &http.Server{Addr: listenAddr(), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := health.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Warn("health server stopped", "err", err)
		}
	}()
	defer func() { _ = health.Shutdown(context.Background()) }()

	return l.Run(ctx)
}

func listenAddr() string {
	if addr := os.Getenv("SOLTI_SCHEDULER_LISTEN"); addr != "" {
		return addr
	}
	return ":8091"
}
