// Package notify delivers run digests and the daily project digest to
// the deployment's notification channels (solti-oss spec §9.5, W14):
// Slack incoming webhook, Discord webhook, and SMTP (deployment config,
// §3.1 notifications.smtp). The generic HMAC webhook channel is the
// scheduler's existing §9.1 delivery (scheduler/loop) and is NOT
// duplicated here.
//
// Secret hygiene: incoming-webhook URLs and SMTP credentials reach this
// package already RESOLVED — config names env vars (never inline), and
// resolved values are never logged by the senders (failures log the
// channel kind only).
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// httpClient is the outbound deliverer (tests point webhook URLs at
// httptest servers).
var httpClient = &http.Client{Timeout: 10 * time.Second}

// Message is one digest payload: a title line, 3-6 concrete stat
// lines, and an optional link. Lines are PLAIN text (no markup) — the
// per-channel renderers add Slack mrkdwn / Discord markdown around
// them.
type Message struct {
	Title string   // e.g. "acme/nightly-cleanup — failed"
	Lines []string // stat lines, mono-friendly
	Link  string   // optional dashboard URL
}

// Slack renders the message as Slack mrkdwn (incoming-webhook text).
func (m Message) Slack() string {
	var b strings.Builder
	b.WriteString("*" + m.Title + "*")
	for _, ln := range m.Lines {
		b.WriteString("\n" + ln)
	}
	if m.Link != "" {
		b.WriteString("\n<" + m.Link + "|open in dashboard>")
	}
	return b.String()
}

// Discord renders the message as Discord markdown. Discord caps
// message content at 2000 chars; content is truncated with an
// ellipsis marker to stay under the API limit.
func (m Message) Discord() string {
	var b strings.Builder
	b.WriteString("**" + m.Title + "**")
	for _, ln := range m.Lines {
		b.WriteString("\n" + ln)
	}
	if m.Link != "" {
		b.WriteString("\n" + m.Link)
	}
	out := b.String()
	const limit = 2000
	if len(out) > limit {
		out = out[:limit-1] + "…"
	}
	return out
}

// Plain renders the message for SMTP bodies (no markup).
func (m Message) Plain() string {
	var b strings.Builder
	b.WriteString(m.Title)
	for _, ln := range m.Lines {
		b.WriteString("\n" + ln)
	}
	if m.Link != "" {
		b.WriteString("\n" + m.Link)
	}
	return b.String()
}

// SMTP is one deployment-level relay config (§3.1 notifications.smtp).
type SMTP struct {
	Host     string
	Port     int
	Username string // resolved from username_env (optional)
	Password string // resolved from password_env
	From     string
	StartTLS bool
}

// Channels carries the RESOLVED delivery endpoints (empty endpoint =
// channel disabled). Send is best-effort across channels: one failing
// channel does not block the others.
type Channels struct {
	SlackURL   string
	DiscordURL string
	SMTP       SMTP
}

// Enabled reports whether any channel is configured.
func (c Channels) Enabled() bool {
	return c.SlackURL != "" || c.DiscordURL != "" || c.SMTP.Host != ""
}

// Send delivers the message to every configured channel (best-effort).
// Returns the per-channel errors; empty slice = all deliveries
// succeeded (or nothing is configured).
func (c Channels) Send(ctx context.Context, m Message) []error {
	var errs []error
	if c.SlackURL != "" {
		if err := postJSON(ctx, c.SlackURL, map[string]string{"text": m.Slack()}); err != nil {
			errs = append(errs, fmt.Errorf("notify: slack: %w", err))
		}
	}
	if c.DiscordURL != "" {
		if err := postJSON(ctx, c.DiscordURL, map[string]string{"content": m.Discord()}); err != nil {
			errs = append(errs, fmt.Errorf("notify: discord: %w", err))
		}
	}
	if c.SMTP.Host != "" {
		if err := c.SMTP.Send(m); err != nil {
			errs = append(errs, fmt.Errorf("notify: smtp: %w", err))
		}
	}
	return errs
}

// postJSON posts one incoming-webhook JSON body; 2xx = delivered.
func postJSON(ctx context.Context, url string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook status %d", resp.StatusCode)
	}
	return nil
}
