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

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/api/internal/bootstrap"
	"github.com/solti-oss/solti/api/internal/config"
	"github.com/solti-oss/solti/api/internal/db"
	"github.com/solti-oss/solti/api/internal/server"
)

func main() {
	configPath := flag.String("config", "", "path to config.yaml (env SOLTI_* overrides apply)")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(1)
	}
	if err := run(cfg, logger); err != nil {
		logger.Error("solti-api exited with error", "err", err)
		os.Exit(1)
	}
}

func run(cfg *config.Config, logger *slog.Logger) error {
	ctx := context.Background()

	secret, err := cfg.JWTSecret()
	if err != nil {
		return err
	}
	tokens, err := auth.NewTokenIssuer(secret)
	if err != nil {
		return fmt.Errorf("jwt issuer: %w", err)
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
	}

	// server.New installs the default login throttle (fixed window,
	// 10 failures/min; Redis token bucket lands in W3).
	handler := server.New(pool, tokens, auth.NewMemoryCLIAuthStore())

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
