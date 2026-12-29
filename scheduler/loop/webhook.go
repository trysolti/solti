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

	"github.com/solti-oss/solti/internal/auth"
)

// webhookRetries is the §9.1 backoff ladder (1s/10s/60s).
var webhookRetries = []time.Duration{time.Second, 10 * time.Second, 60 * time.Second}

// webhookAttempts bounds the total: initial + 3 retries.
var webhookAttempts = 1 + len(webhookRetries)

// cronWebhookEvent is the §9.1 payload, extended by W12 (§9.4):
// exitReason (e.g. budget_exceeded) whenever an exitState is reported,
// and the estimated {vm_usd, tokens_usd, total_usd} cost breakdown.
type cronWebhookEvent struct {
	Event          string          `json:"event"` // completed | failed
	CronSessionID  string          `json:"cronSessionId"`
	RunID          string          `json:"runId"`
	AgentSessionID string          `json:"agentSessionId"`
	ExitState      string          `json:"exitState"`
	ExitReason     string          `json:"exitReason,omitempty"`
	StartedAt      *time.Time      `json:"startedAt"`
	FinishedAt     *time.Time      `json:"finishedAt"`
	DurationS      float64         `json:"durationS"`
	CostEstimate   json.RawMessage `json:"costEstimate"`
	Cost           *runCost        `json:"cost,omitempty"`
}

// cronPolicyEvent is the W12 §9.4 policy-event payload: ticks skipped
// before spawn (precheck gate, monthly cap) and the consecutive-failure
// auto-disable. Delivered to webhook_url with the same HMAC ladder as
// run events.
type cronPolicyEvent struct {
	Event                string    `json:"event"` // cron_precheck_blocked | cron_budget_exceeded | cron_disabled_failures
	CronSessionID        string    `json:"cronSessionId"`
	SkipReason           string    `json:"skipReason,omitempty"` // precheck | budget
	MonthToDateUSD       float64   `json:"monthToDateUsd,omitempty"`
	MonthlyBudgetUSD     float64   `json:"monthlyBudgetUsd,omitempty"`
	FailureStreak        int       `json:"failureStreak,omitempty"`
	DisableAfterFailures int       `json:"disableAfterFailures,omitempty"`
	At                   time.Time `json:"at"`
}

// exitReasonOf is the §9.4 exitReason carried next to exitState: the
// session's stored error (budget_exceeded for guardrail stops).
func exitReasonOf(sess SessionRow) string {
	if sess.Error != nil {
		return *sess.Error
	}
	return ""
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
// §9.1 ladder. Synchronous; finishCronRun runs it in a goroutine. The
// body is any JSON-marshalable payload (run events + §9.4 policy
// events share the ladder).
func (l *Loop) notifyCronWebhook(ctx context.Context, url string, secret []byte, body any) {
	runID := ""
	if ev, ok := body.(cronWebhookEvent); ok {
		runID = ev.RunID
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		l.Metrics.CronWebhooks.WithLabelValues("error").Inc()
		return
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(bodyBytes)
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
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
		if err != nil {
			break
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(auth.WebhookSignatureHeaderName, signature)
		resp, err := webhookHTTPClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				l.Metrics.CronWebhooks.WithLabelValues("ok").Inc()
				l.Log.Info("cron webhook delivered", "url_host", hostOnly(url), "run", runID, "event", eventKind(body), "attempt", attempt+1)
				return
			}
			err = fmt.Errorf("webhook status %d", resp.StatusCode)
		}
		l.Log.Warn("cron webhook attempt failed", "url_host", hostOnly(url), "run", runID, "attempt", attempt+1, "of", webhookAttempts, "err", err)
	}
	l.Metrics.CronWebhooks.WithLabelValues("abandoned").Inc()
	l.Log.Warn("cron webhook abandoned after retries", "url_host", hostOnly(url), "run", runID)
}

// notifyCronPolicyEvent unseals the definition's webhook secret and
// delivers a §9.4 policy event (best-effort; silently skipped when no
// webhook is configured or sealing is unavailable).
func (l *Loop) notifyCronPolicyEvent(ctx context.Context, def CronDefRow, ev cronPolicyEvent) {
	if def.WebhookURL == "" || len(def.WebhookSecret) == 0 {
		return
	}
	if l.Sealer == nil {
		l.Log.Warn("cron policy webhook skipped: SOLTI_SECRETS_KEY not configured on the scheduler", "cron_session", def.ID, "event", ev.Event)
		l.Metrics.CronWebhooks.WithLabelValues("skipped").Inc()
		return
	}
	clear, err := l.Sealer.Open(string(def.WebhookSecret))
	if err != nil {
		l.Log.Error("cron policy webhook secret unseal failed", "cron_session", def.ID, "event", ev.Event, "err", err)
		l.Metrics.CronWebhooks.WithLabelValues("error").Inc()
		return
	}
	l.Metrics.CronWebhooks.WithLabelValues("firing").Inc()
	go l.notifyCronWebhook(context.WithoutCancel(ctx), def.WebhookURL, clear, ev)
}

// eventKind names the webhook payload for logs/metrics.
func eventKind(body any) string {
	switch ev := body.(type) {
	case cronWebhookEvent:
		return ev.Event
	case cronPolicyEvent:
		return ev.Event
	}
	return "unknown"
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
