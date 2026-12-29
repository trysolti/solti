// solti-harness — the W11 agent harness binary (solti-oss spec §7.5).
// Runs INSIDE the worker VM (shipped in baked and stock images, §7.4):
// reads the §7.2 bootstrap bundle (written 0600 by soltivm-init), fires
// the §7.3 outbound callbacks, connects the tunnel WSS, runs the USER's
// session container (prompt via stdin AND SOLTI_PROMPT, stdout → live
// viewer + chat.jsonl v2), syncs the workspace + transcript, and exits.
// All traffic is outbound; no inbound ports.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/solti-oss/solti/internal/harness"
)

func main() {
	bundlePath := flag.String("bundle", harness.BundlePath, "bootstrap bundle path (soltivm-init output)")
	apiURL := flag.String("api-url", os.Getenv("SOLTI_API_URL"), "solti-api base URL (§7.2 payload SOLTI_API_URL)")
	workspace := flag.String("workspace", envOr("SOLTI_WORKSPACE", "/run/solti/workspace"), "local workspace dir mounted into the session container")
	sessionID := flag.String("session", os.Getenv("SOLTI_SESSION_ID"), "session id (room subject; defaults to the container name)")
	tunnelURL := flag.String("tunnel-url", "", "tunnel WSS override (default bundle.tunnel.ws_url)")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	opts := harness.Options{
		BundlePath:        *bundlePath,
		APIURL:            *apiURL,
		Workspace:         *workspace,
		SessionID:         *sessionID,
		TunnelURLOverride: *tunnelURL,
		Log:               logger,
	}
	state, err := harness.Run(ctx, opts)
	if err != nil {
		logger.Error("harness run failed", "state", state, "err", err)
		os.Exit(1)
	}
	logger.Info("harness run finished", "state", state)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
