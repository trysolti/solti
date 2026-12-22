// §9.1 completion/failure webhook: POST the run summary to the
// definition's webhook_url with HMAC header X-Solti-Signature
// (sha256=<hex> over the raw body, keyed by the per-definition secret,
// §12-sealed at rest), 3 retries (1s/10s/60s backoff), then abandoned.
package loop

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// webhookSignatureHeader carries the HMAC over the raw body (§9.1).
const webhookSignatureHeader = "X-Solti-Signature"

// webhookRetries is the §9.1 backoff ladder (1s/10s/60s).
var webhookRetries = []time.Duration{time.Second, 10 * time.Second, 60 * time.Second}

// webhookAttempts bounds the total: initial + 3 retries.
var webhookAttempts = 1 + len(webhookRetries)

// cronWebhookEvent is the §9.1 payload.
type cronWebhookEvent struct {
	Event          string          `json:"event"` // completed | failed
	CronSessionID  string          `json:"cronSessionId"`
	RunID          string          `json:"runId"`
	AgentSessionID string          `json:"agentSessionId"`
	ExitState      string          `json:"exitState"`
	StartedAt      *time.Time      `json:"startedAt"`
	FinishedAt     *time.Time      `json:"finishedAt"`
	DurationS      float64         `json:"durationS"`
	CostEstimate   json.RawMessage `json:"costEstimate"`
}

// webhookHTTPClient is the deliverer (tests point webhook URLs at
// httptest servers; production uses the default client bound below).
var webhookHTTPClient = &http.Client{Timeout: 10 * time.Second}

func (l *Loop) webhookLadder() []time.Duration {
	if l.WebhookBackoffs != nil {
		return l.WebhookBackoffs
	}
	return webhookRetries
}

// notifyCronWebhook signs and delivers the event, retrying per the
// §9.1 ladder. Synchronous; finishCronRun runs it in a goroutine.
func (l *Loop) notifyCronWebhook(ctx context.Context, url string, secret []byte, event cronWebhookEvent) {
	body, err := json.Marshal(event)
	if err != nil {
		l.Metrics.CronWebhooks.WithLabelValues("error").Inc()
		return
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	ladder := l.webhookLadder()
	for attempt := 0; attempt < webhookAttempts; attempt++ {
		if attempt > 0 {
			delay := ladder[attempt-1]
			if delay <= 0 {
				delay = webhookRetries[attempt-1]
			}
			select {
			case <-ctx.Done():
				l.Metrics.CronWebhooks.WithLabelValues("abandoned").Inc()
				return
			case <-time.After(delay):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			break
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(webhookSignatureHeader, signature)
		resp, err := webhookHTTPClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				l.Metrics.CronWebhooks.WithLabelValues("ok").Inc()
				l.Log.Info("cron webhook delivered", "url_host", hostOnly(url), "run", event.RunID, "event", event.Event, "attempt", attempt+1)
				return
			}
			err = fmt.Errorf("webhook status %d", resp.StatusCode)
		}
		l.Log.Warn("cron webhook attempt failed", "url_host", hostOnly(url), "run", event.RunID, "attempt", attempt+1, "of", webhookAttempts, "err", err)
	}
	l.Metrics.CronWebhooks.WithLabelValues("abandoned").Inc()
	l.Log.Warn("cron webhook abandoned after retries", "url_host", hostOnly(url), "run", event.RunID)
}

// hostOnly keeps webhook URLs out of logs (the path can carry tokens).
func hostOnly(url string) string {
	if i := bytes.Index([]byte(url), []byte("://")); i >= 0 {
		rest := url[i+3:]
		for j := 0; j < len(rest); j++ {
			if rest[j] == '/' {
				return rest[:j]
			}
		}
		return rest
	}
	return url
}
