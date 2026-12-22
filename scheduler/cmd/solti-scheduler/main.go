// solti-scheduler — session dispatch, cron agent session ticks,
// idle-kill, teardown (solti-oss spec §2, §8, §9). W3 implements the
// agent-session tick loop (§8: provision / supervise / idle-kill /
// orphan reaper) against the single-cloud provider layer (§3.2–3.5);
// W4 adds the Redis coordination layer (§8 locks/cooldowns via
// SOLTI_REDIS_ADDR) for multi-replica safety. Cron dispatch (§9) lands
// with its own pass (see scheduler/loop package comment).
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
	"github.com/solti-oss/solti/internal/provider"
	"github.com/solti-oss/solti/internal/redisx"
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
	l := &loop.Loop{
		Store:       loop.NewPGStore(pool),
		Compute:     prov,
		Router:      routerIface,
		Tokens:      vmtoken.NewStore(vmtoken.NewPGBackend(pool)),
		Baker:       baker,
		Cost:        cost.NewEstimator(cfg.Cost.PriceTable),
		Metrics:     metricsSet,
		Log:         logger,
		Coord:       rdb.Coordination(logger),
		Cloud:       cfg.Deployment.Cloud,
		Region:      cfg.Deployment.Region,
		ProjectID:   cfg.Deployment.ProjectID,
		DiskGB:      cfg.Deployment.VM.DiskGB,
		ImageMode:   cfg.Deployment.VM.Image,
		ImageFamily: cfg.Deployment.VM.ImageFamily,
		APIURL:      cfg.Server.PublicURL,
		Tick:        tick,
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
