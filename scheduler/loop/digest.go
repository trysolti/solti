// W14 daily project digest (solti-oss spec §9.5): one message per
// project per day at the deployment's configured UTC hour
// (notifications.digest_hour), aggregating the previous UTC day's runs
// — counts by state incl. skipped ticks + reasons, total estimated
// cost, and one-line failure summaries — delivered to the configured
// notification channels. Idempotency: the (project_id, day) marker row
// is claimed exactly once (INSERT … ON CONFLICT DO NOTHING), so
// concurrent ticks or replicas never double-send.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/notify"
)

// DigestCheckEvery is the §9.5 low-frequency evaluation cadence: the
// tick loop checks hourly whether the digest hour has been reached.
const DigestCheckEvery = time.Hour

// digest is one project's daily aggregation (the message's data).
type digest struct {
	ProjectID   string
	ProjectName string
	Link        string
	Total       int
	ByState     map[string]int
	SkipReasons map[string]int
	TotalCost   runCost
	Failures    []string // one-line summaries, capped at digestFailureLines
}

// digestFailureLines caps the failure one-liners in one digest.
const digestFailureLines = 5

// DigestPass fires the §9.5 daily project digests that are due: when
// notifications.digest_enabled and now (UTC) has reached digest_hour,
// each project with runs yesterday gets yesterday's aggregation — once
// (the day is claimed per project before sending).
func (l *Loop) DigestPass(ctx context.Context) {
	l.runPass(ctx, "digest", func(ctx context.Context) {
		if l.Notifier == nil || !l.Notifier.Enabled() || !l.DigestEnabled || l.DigestHour < 0 || l.DigestHour > 23 {
			return
		}
		now := l.now().UTC()
		if now.Hour() < l.DigestHour {
			return
		}
		l.sendDailyDigests(ctx, now)
	})
}

// sendDailyDigests claims + sends one digest per project for `now`'s
// UTC day, covering the previous UTC day's runs.
func (l *Loop) sendDailyDigests(ctx context.Context, now time.Time) {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	from := day.AddDate(0, 0, -1)
	projectIDs, err := l.Store.DigestProjectsWithRuns(ctx, from, day)
	if err != nil {
		l.Log.Error("digest project scan", "err", err)
		return
	}
	for _, projectID := range projectIDs {
		won, err := l.Store.ClaimDigestDay(ctx, projectID, day)
		if err != nil {
			l.Log.Error("digest day claim", "project", projectID, "err", err)
			continue
		}
		if !won {
			continue // already sent today (restart/replica)
		}
		if err := l.sendProjectDigest(ctx, projectID, from, day); err != nil {
			l.Log.Error("daily digest", "project", projectID, "err", err)
		}
	}
}

// sendProjectDigest composes + delivers one project's daily digest.
func (l *Loop) sendProjectDigest(ctx context.Context, projectID string, from, to time.Time) error {
	rows, err := l.Store.DigestRunRows(ctx, projectID, from, to)
	if err != nil {
		return err
	}
	dg := digest{ProjectID: projectID, ByState: map[string]int{}, SkipReasons: map[string]int{}}
	if name, orgID, found, err := l.Store.ProjectIdentity(ctx, projectID); err == nil && found {
		dg.ProjectName = name
		if l.DashboardBaseURL != "" && orgID != "" {
			dg.Link = fmt.Sprintf("%s/org/%s/project/%s/crons", l.DashboardBaseURL, orgID, projectID)
		}
	}
	for _, r := range rows {
		dg.Total++
		dg.ByState[r.State]++
		if r.SkipReason != "" {
			dg.SkipReasons[r.SkipReason]++
		}
		if r.AgentSessionID != "" {
			sess := SessionRow{
				ID:           r.AgentSessionID,
				Template:     r.Template,
				CostEstimate: r.CostEstimate,
				Usage:        r.Usage,
				StartedAt:    r.StartedAt,
				FinishedAt:   r.FinishedAt,
			}
			elapsed := elapsedBetween(r.StartedAt, r.FinishedAt)
			c := l.estimateRunCost(ctx, sess, elapsed)
			dg.TotalCost.VMUSD += c.VMUSD
			dg.TotalCost.TokensUSD += c.TokensUSD
			dg.TotalCost.TotalUSD += c.TotalUSD
			if c.TokensProvenance != "none" {
				dg.TotalCost.TokensProvenance = c.TokensProvenance
			}
		}
		if r.State == StateFailed && len(dg.Failures) < digestFailureLines {
			dg.Failures = append(dg.Failures, digestFailureLine(r))
		}
	}
	msg := digestMessage(dg)
	for _, err := range l.Notifier.Send(ctx, msg) {
		l.Log.Warn("digest channel delivery failed", "project", projectID, "err", err)
	}
	l.Metrics.DigestsSent.Inc()
	l.Log.Info("daily digest sent", "project", projectID, "runs", dg.Total, "cost_usd", dg.TotalCost.TotalUSD)
	return nil
}

// digestFailureLine is one failed run's one-line summary: the cron name
// (or manual trigger) + exit reason + the artifact's last message
// snippet when present.
func digestFailureLine(r DigestRunRow) string {
	name := r.CronName
	if name == "" {
		name = "manual"
	}
	line := fmt.Sprintf("%s: %s", name, r.ExitReason)
	if len(r.Summary) > 0 {
		var s runSummary
		if json.Unmarshal(r.Summary, &s) == nil && s.LastAssistantMessage != "" {
			line += " — " + firstLine(s.LastAssistantMessage)
		}
	}
	return line
}

// digestMessage renders the daily digest (§9.5): title = project +
// window, stat lines = counts by state (incl. skipped + reasons),
// total estimated cost, failure one-liners, optional dashboard link.
func digestMessage(dg digest) notify.Message {
	title := fmt.Sprintf("%s — daily digest", dg.ProjectName)
	if title == " — daily digest" {
		title = "Daily digest"
	}
	m := notify.Message{Title: title, Link: dg.Link}
	m.Lines = append(m.Lines, fmt.Sprintf("runs (UTC day): %d", dg.Total))
	states := []string{StateCompleted, StateFailed, StateCanceled, "skipped"}
	for _, s := range states {
		if n := dg.ByState[s]; n > 0 {
			m.Lines = append(m.Lines, fmt.Sprintf("  %s: %d", s, n))
		}
	}
	for other := range dg.ByState {
		found := false
		for _, s := range states {
			if s == other {
				found = true
				break
			}
		}
		if !found {
			m.Lines = append(m.Lines, fmt.Sprintf("  %s: %d", other, dg.ByState[other]))
		}
	}
	if len(dg.SkipReasons) > 0 {
		parts := make([]string, 0, len(dg.SkipReasons))
		for reason, n := range dg.SkipReasons {
			parts = append(parts, fmt.Sprintf("%s ×%d", reason, n))
		}
		sort.Strings(parts)
		m.Lines = append(m.Lines, "  skip reasons: "+strings.Join(parts, ", "))
	}
	m.Lines = append(m.Lines, fmt.Sprintf("est. cost: $%.4f (vm $%.4f + tokens $%.4f)",
		dg.TotalCost.TotalUSD, dg.TotalCost.VMUSD, dg.TotalCost.TokensUSD))
	for _, f := range dg.Failures {
		m.Lines = append(m.Lines, "  failed: "+f)
	}
	return m
}

// elapsedBetween is the billed window of a finished run (0 when
// incomplete).
func elapsedBetween(start, end *time.Time) time.Duration {
	if start == nil {
		return 0
	}
	e := time.Now()
	if end != nil {
		e = *end
	}
	if !e.After(*start) {
		return 0
	}
	return e.Sub(*start)
}
