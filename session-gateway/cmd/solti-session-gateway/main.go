// solti-session-gateway — outbound-only worker tunnel (WSS) + live human
// viewer relay with Redis Pub/Sub cross-pod bridging (solti-oss spec §2,
// §7.3, §10.2). W3/W4 implement the tunnel; this main provides the W2
// process skeleton with the standard health surface (§12).
package main

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	addr := os.Getenv("SOLTI_GATEWAY_LISTEN")
	if addr == "" {
		addr = ":8090"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	logger.Info("solti-session-gateway skeleton listening (tunnel lands in W3)", "addr", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		logger.Error("gateway exited", "err", err)
		os.Exit(1)
	}
}
