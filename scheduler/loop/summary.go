// W14 run digests (solti-oss spec §9.5): the summary artifact composed
// at a cron run's terminal transition, the chat.jsonl read behind it,
// and the per-cron notification messages (Slack mrkdwn / Discord
// markdown / plain) derived from the artifact.
package loop

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/cronsched"
	"github.com/solti-oss/solti/internal/harness"
	"github.com/solti-oss/solti/internal/notify"
	"github.com/solti-oss/solti/internal/provider/storage"
)

// Notify policies (cron_agent_sessions.notify, §9.5).
const (
	NotifyAlways      = "always"
	NotifyFailureOnly = "failure_only"
	NotifyOff         = "off"
)

// summaryTextLimit keeps the stored artifact (and every message derived
// from it) compact: the last assistant message is truncated to this
// many runes.
const summaryTextLimit = 512

// runSummary is the §9.5 summary artifact stored on
// cron_agent_session_runs.summary (jsonb). Delivery payloads derive
// from it with camelCased keys, matching the §9.1 webhook style.
type runSummary struct {
	LastAssistantMessage string   `json:"last_assistant_message,omitempty"`
	ExitState            string   `json:"exit_state"`
	ExitReason           string   `json:"exit_reason,omitempty"`
	DurationS            float64  `json:"duration_s"`
	Cost                 *runCost `json:"cost,omitempty"`
	// AgentSessionID is the linked agent session (empty on skipped
	// ticks — nothing spawned).
	AgentSessionID string `json:"agent_session_id,omitempty"`
	// SkipReason is set only on §9.4 skipped ticks (precheck | budget).
	SkipReason string `json:"skip_reason,omitempty"`
	// FailureReason carries the terminal error text on failed runs
	// (§9.5 field parity with exit_reason).
	FailureReason string       `json:"failure_reason,omitempty"`
	Links         summaryLinks `json:"links"`
}

// summaryLinks points at the run's artifacts. Transcript is the
// chat.jsonl object key RELATIVE to the project workspace root (the
// same key the §9.3 transcript endpoint resolves; storage-neutral).
type summaryLinks struct {
	Transcript string `json:"transcript,omitempty"`
	CronRun    string `json:"cron_run,omitempty"`
}

// skippedSummary is the §9.5 artifact of a §9.4 skipped tick: no
// session, no cost — just why.
func skippedSummary(reason, runID string) json.RawMessage {
	raw, err := json.Marshal(runSummary{
		ExitState:  "skipped",
		SkipReason: reason,
		Links:      summaryLinks{CronRun: runID},
	})
	if err != nil {
		return nil
	}
	return raw
}

// composeCronRunSummary builds the terminal-transition artifact: last
// assistant text (chat.jsonl), exit state/reason, duration, cost
// breakdown + provenance, agent session id, and the artifact links.
func (l *Loop) composeCronRunSummary(ctx context.Context, projectID string, sess SessionRow, cc CronRunContext, terminalState string, cost *runCost) json.RawMessage {
	s := runSummary{
		ExitState:      terminalState,
		ExitReason:     exitReasonOf(sess),
		AgentSessionID: sess.ID,
		Links:          summaryLinks{Transcript: cronsched.CronTranscriptKey(cc.ID), CronRun: cc.ID},
	}
	if terminalState == StateFailed {
		s.FailureReason = s.ExitReason
	}
	if cc.StartedAt != nil && cc.FinishedAt != nil && cc.FinishedAt.After(*cc.StartedAt) {
		s.DurationS = cc.FinishedAt.Sub(*cc.StartedAt).Seconds()
	}
	s.Cost = cost
	s.LastAssistantMessage = l.lastAssistantText(ctx, projectID, cc.ID)
	raw, err := json.Marshal(s)
	if err != nil {
		l.Log.Warn("cron run summary marshal", "run", cc.ID, "err", err)
		return nil
	}
	return raw
}

// transcriptFetchTimeout bounds the chat.jsonl presigned GET.
const transcriptFetchTimeout = 10 * time.Second

// lastAssistantText reads the run transcript (the same chat.jsonl
// object the §9.3 transcript endpoint 302s to) and returns the LAST
// assistant message's TEXT blocks joined by newlines — image/file
// blocks never leak into the summary. Best-effort: any failure returns
// "" (the artifact simply omits the message).
func (l *Loop) lastAssistantText(ctx context.Context, projectID, runID string) string {
	if l.Storage == nil {
		return ""
	}
	loc, err := l.workspaceRoot(ctx, projectID)
	if err != nil {
		l.Log.Warn("cron run summary workspace resolve", "run", runID, "err", err)
		return ""
	}
	key := loc.Prefix + "/" + cronsched.CronTranscriptKey(runID)
	presigned, err := l.Storage.PresignGet(ctx, loc, key, transcriptPresignTTL)
	if err != nil || presigned == "" {
		l.Log.Warn("cron run summary transcript presign", "run", runID, "err", err)
		return ""
	}
	fetchCtx, cancel := context.WithTimeout(ctx, transcriptFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, presigned, nil)
	if err != nil {
		return ""
	}
	resp, err := transcriptHTTPClient.Do(req)
	if err != nil {
		l.Log.Warn("cron run summary transcript fetch", "run", runID, "err", err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		l.Log.Warn("cron run summary transcript fetch", "run", runID, "status", resp.StatusCode)
		return ""
	}
	return lastAssistantFromTranscript(resp.Body)
}

// workspacePresignTTL bounds the transcript presign (§9.3 parity).
const transcriptPresignTTL = 15 * time.Minute

// transcriptHTTPClient bounds the transcript GET (tests point it at
// httptest servers).
var transcriptHTTPClient = &http.Client{Timeout: transcriptFetchTimeout}

// workspaceRoot resolves the project workspace root the way the §9.3
// transcript endpoint does: the project's resolved storage location,
// else the StorageProvider's EnsureWorkspace.
func (l *Loop) workspaceRoot(ctx context.Context, projectID string) (storage.Location, error) {
	if raw, found, err := l.Store.ProjectStorage(ctx, projectID); err != nil {
		return storage.Location{}, err
	} else if found {
		var pl struct {
			Bucket string `json:"bucket"`
			Prefix string `json:"prefix"`
		}
		if err := json.Unmarshal(raw, &pl); err != nil {
			return storage.Location{}, err
		}
		return storage.Location{Bucket: pl.Bucket, Prefix: pl.Prefix}, nil
	}
	return l.Storage.EnsureWorkspace(ctx, projectID)
}

// lastAssistantFromTranscript scans chat.jsonl v2 lines and returns the
// last assistant message's text blocks (truncated to summaryTextLimit).
func lastAssistantFromTranscript(r io.Reader) string {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	last := ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg harness.Line
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		if msg.Role != "assistant" {
			continue
		}
		texts := make([]string, 0, len(msg.Content.Blocks))
		for _, b := range msg.Content.Blocks {
			if b.Type == "text" && b.Text != "" {
				texts = append(texts, b.Text)
			}
		}
		if len(texts) > 0 {
			last = strings.Join(texts, "\n")
		}
	}
	return truncateRunes(last, summaryTextLimit)
}

// truncateRunes caps s at max runes, appending an ellipsis marker.
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// notifyAllows is the §9.5 per-cron policy matrix for immediate push:
// always → every terminal event; failure_only → everything but a clean
// completion (failures, skipped ticks, auto-disable); off → nothing.
func notifyAllows(policy, state string) bool {
	switch policy {
	case NotifyOff:
		return false
	case NotifyAlways:
		return true
	default: // failure_only (the default)
		return state != StateCompleted
	}
}

// runNotifyMessage renders the compact run digest (§9.5): title line =
// project + cron name + state, 3-6 stat lines, optional dashboard link.
func runNotifyMessage(projectName, cronName string, link string, s runSummary) notify.Message {
	state := s.ExitState
	title := fmt.Sprintf("%s/%s — %s", projectName, cronName, state)
	m := notify.Message{Title: title, Link: link}
	if s.SkipReason != "" {
		m.Lines = append(m.Lines, fmt.Sprintf("skip reason: %s", s.SkipReason))
	}
	if s.ExitReason != "" {
		m.Lines = append(m.Lines, fmt.Sprintf("exit: %s", s.ExitReason))
	}
	if s.DurationS > 0 {
		m.Lines = append(m.Lines, fmt.Sprintf("duration: %ds", int(s.DurationS)))
	}
	if s.Cost != nil {
		line := fmt.Sprintf("est. cost: $%.4f (vm $%.4f + tokens $%.4f)", s.Cost.TotalUSD, s.Cost.VMUSD, s.Cost.TokensUSD)
		if s.Cost.TokensProvenance != "" && s.Cost.TokensProvenance != "none" {
			line += fmt.Sprintf(", tokens %s", s.Cost.TokensProvenance)
		}
		m.Lines = append(m.Lines, line)
	}
	if s.LastAssistantMessage != "" {
		m.Lines = append(m.Lines, "last: "+firstLine(s.LastAssistantMessage))
	}
	return m
}

// firstLine is the one-line digest snippet of the assistant message.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return truncateRunes(s, 120)
}

// notifyCronRun pushes the §9.5 digest message for one terminal run
// event to the deployment notification channels, gated by the
// definition's notify policy. Disabled/unconfigured channels and
// suppressed policies are silent no-ops; channel errors are logged
// (best-effort — never blocks the tick).
func (l *Loop) notifyCronRun(ctx context.Context, projectID, cronName, policy string, s runSummary) {
	if l.Notifier == nil || !l.Notifier.Enabled() || !notifyAllows(policy, s.ExitState) {
		return
	}
	projectName, orgID := projectID, ""
	if name, org, found, err := l.Store.ProjectIdentity(ctx, projectID); err == nil && found {
		projectName, orgID = name, org
	}
	link := ""
	if l.DashboardBaseURL != "" && orgID != "" {
		link = fmt.Sprintf("%s/org/%s/project/%s/crons", l.DashboardBaseURL, orgID, projectID)
	}
	msg := runNotifyMessage(projectName, cronName, link, s)
	for _, err := range l.Notifier.Send(ctx, msg) {
		l.Log.Warn("cron notify delivery failed", "cron_session", projectID, "state", s.ExitState, "err", err)
	}
}
