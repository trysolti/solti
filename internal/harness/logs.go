// logBatcher batches stderr/harness diagnostic lines into §7.3 logs
// callbacks (handleVMLogs caps batches at 1000 lines server-side).

package harness

import (
	"context"
	"log/slog"
	"sync"
)

// logBatcher accumulates log lines and posts them as one callback.
type logBatcher struct {
	cb    *Callbacks
	log   *slog.Logger
	mu    sync.Mutex
	lines []string
}

func newLogBatcher(cb *Callbacks, log *slog.Logger) *logBatcher {
	return &logBatcher{cb: cb, log: log}
}

// Add queues one line (bounded: the batcher drops beyond 500 pending
// lines — the logs callback is diagnostics, not the transcript).
func (l *logBatcher) Add(line string) {
	if line == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) >= 500 {
		return
	}
	l.lines = append(l.lines, line)
}

// Flush posts the pending batch (best-effort).
func (l *logBatcher) Flush() {
	l.mu.Lock()
	if len(l.lines) == 0 {
		l.mu.Unlock()
		return
	}
	lines := l.lines
	l.lines = nil
	l.mu.Unlock()
	if err := l.cb.Logs(context.Background(), lines); err != nil {
		l.log.Debug("logs callback failed", "err", err)
	}
}
