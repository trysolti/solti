// solti-scheduler — session dispatch, cron agent session ticks,
// idle-kill, teardown (solti-oss spec §2, §8, §9). W3 implements the
// tick loop (Postgres FOR UPDATE SKIP LOCKED claiming, Redis
// locks/cooldowns); this main provides the W2 process skeleton with the
// standard health surface (§12) so the binary and module graph exist.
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

	addr := os.Getenv("SOLTI_SCHEDULER_LISTEN")
	if addr == "" {
		addr = ":8091"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	logger.Info("solti-scheduler skeleton listening (tick loop lands in W3)", "addr", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		logger.Error("scheduler exited", "err", err)
		os.Exit(1)
	}
}
