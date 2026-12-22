// solti-session-gateway — outbound-only worker tunnel (WSS) + live
// human viewer relay with Redis Pub/Sub cross-pod bridging (solti-oss
// spec §2, §7.3, §10.2). See session-gateway/internal/gateway for the
// wire protocol.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/redisx"
	"github.com/solti-oss/solti/session-gateway/internal/gateway"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	addr := os.Getenv("SOLTI_GATEWAY_LISTEN")
	if addr == "" {
		addr = ":8090"
	}
	secret := []byte(os.Getenv("SOLTI_JWT_SECRET"))

	rdb, err := redisx.New(os.Getenv("SOLTI_REDIS_ADDR"))
	if err != nil {
		logger.Error("redis connect failed (§10.2 bridge disabled would be safer via empty SOLTI_REDIS_ADDR)", "err", err)
		os.Exit(1)
	}
	defer func() { _ = rdb.Close() }()

	// §9.1 prompt auto-dispatch: requires the shared §4 secret (already
	// loaded) + the API base URL (SOLTI_API_URL). Empty URL = dispatch
	// disabled (cron prompts would never arrive — log loudly).
	var dispatcher gateway.Dispatcher
	if apiURL := os.Getenv("SOLTI_API_URL"); apiURL != "" {
		dispatcher = gateway.NewAPIDispatcher(apiURL, secret)
	} else {
		logger.Warn("SOLTI_API_URL unset; §9.1 cron prompt auto-dispatch is disabled")
	}

	gw, err := gateway.New(gateway.Config{
		JWTSecret:  secret,
		Bus:        rdb.RedisBus(),
		Dispatcher: dispatcher,
		Log:        logger,
		Metrics:    metrics.New(),
	})
	if err != nil {
		logger.Error("gateway build failed", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{Addr: addr, Handler: gw.Mux(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		gw.Close()
		_ = srv.Shutdown(shutdownCtx)
	}()

	logger.Info("solti-session-gateway listening",
		"addr", addr,
		"bridge", rdb.Enabled(),
		"origin", os.Getenv("HOSTNAME"))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		logger.Error("gateway exited", "err", err)
		os.Exit(1)
	}
}
