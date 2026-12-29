package loop

// W14 run digest tests (§9.5): summary composition from a fixture
// chat.jsonl v2 (image/file blocks excluded — text only), the notify
// policy suppression matrix, the run message shape, skipped-tick
// artifacts, and the daily digest composition + dedupe.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/notify"
	"github.com/solti-oss/solti/internal/provider/storage"
)

// fixtureTranscript is a chat.jsonl v2 transcript with user text,
// assistant text + image + file blocks, and usage — the last assistant
// TEXT is the summary's last_assistant_message (§7.5, §9.5).
const fixtureTranscript = `{"seq":1,"role":"user","content":{"blocks":[{"type":"text","text":"scan the bucket"}]},"usage":null,"createdAt":"2026-12-29T10:00:00Z","format_version":2}
{"seq":2,"role":"assistant","content":{"blocks":[{"type":"text","text":"intermediate step"},{"type":"image","ref":"ws/img/1.png","mime":"image/png"}]},"usage":{"input":100,"output":10,"totalTokens":110,"provenance":"measured"},"createdAt":"2026-12-29T10:00:05Z","format_version":2}
{"seq":3,"role":"assistant","content":{"blocks":[{"type":"file","ref":"ws/out/report.pdf","name":"report.pdf"},{"type":"text","text":"all 42 objects cleaned"}]},"usage":{"input":100,"output":20,"totalTokens":120,"provenance":"measured"},"createdAt":"2026-12-29T10:01:00Z","format_version":2}
`

// TestLastAssistantFromTranscript proves the summary draws the LAST
// assistant message and TEXT blocks only (images/files never leak).
func TestLastAssistantFromTranscript(t *testing.T) {
	got := lastAssistantFromTranscript(strings.NewReader(fixtureTranscript))
	if got != "all 42 objects cleaned" {
		t.Fatalf("last assistant text = %q", got)
	}
	if strings.Contains(got, "report.pdf") || strings.Contains(got, "image") {
		t.Fatal("file/image blocks leaked into the summary")
	}
	// Truncation caps the artifact.
	long := strings.Repeat("x", summaryTextLimit+50)
	if got := truncateRunes(long, summaryTextLimit); len([]rune(got)) != summaryTextLimit || !strings.HasSuffix(got, "…") {
		t.Fatalf("truncate = %d runes, suffix %q", len([]rune(got)), got[len(got)-3:])
	}
	if got := truncateRunes("short", summaryTextLimit); got != "short" {
		t.Fatalf("truncate short = %q", got)
	}
	// Malformed lines are skipped, not fatal.
	if got := lastAssistantFromTranscript(strings.NewReader("{not json\n" + fixtureTranscript)); got != "all 42 objects cleaned" {
		t.Fatalf("malformed-line handling = %q", got)
	}
}

// TestNotifyPolicyMatrix is the §9.5 per-cron suppression matrix:
// always → every terminal event; failure_only → everything but a clean
// completion; off → nothing.
func TestNotifyPolicyMatrix(t *testing.T) {
	states := []string{StateCompleted, StateFailed, StateCanceled, "skipped", "disabled"}
	for _, policy := range []string{NotifyAlways, NotifyFailureOnly, NotifyOff, "", "bogus"} {
		for _, state := range states {
			got := notifyAllows(policy, state)
			var want bool
			switch policy {
			case NotifyOff:
				want = false
			case NotifyAlways:
				want = true
			default: // failure_only (+ any junk → the default)
				want = state != StateCompleted
			}
			if got != want {
				t.Fatalf("notifyAllows(%q, %q) = %v, want %v", policy, state, got, want)
			}
		}
	}
}

// TestRunNotifyMessageShape checks the compact message: title line
// (project + cron + state), 3-6 stat lines, one-line assistant snippet,
// and the failed-run exit reason.
func TestRunNotifyMessageShape(t *testing.T) {
	s := runSummary{
		ExitState:            StateFailed,
		ExitReason:           "budget_exceeded",
		DurationS:            91,
		LastAssistantMessage: "first line\nsecond line",
		Cost:                 &runCost{VMUSD: 0.01, TokensUSD: 0.0032, TotalUSD: 0.0132, TokensProvenance: "measured"},
	}
	m := runNotifyMessage("acme", "nightly", "https://dash/org/o/project/p/crons", s)
	if m.Title != "acme/nightly — failed" {
		t.Fatalf("title = %q", m.Title)
	}
	if len(m.Lines) < 3 || len(m.Lines) > 6 {
		t.Fatalf("stat lines = %d, want 3-6: %q", len(m.Lines), m.Lines)
	}
	joined := strings.Join(m.Lines, "\n")
	for _, want := range []string{"exit: budget_exceeded", "duration: 91s", "$0.0132", "tokens measured", "last: first line"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("lines %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "second line") {
		t.Fatal("the assistant snippet must be one line")
	}
	if m.Link != "https://dash/org/o/project/p/crons" {
		t.Fatalf("link = %q", m.Link)
	}
}

// TestSkippedRunSummaryAndNotify: a skipped tick stores its §9.5
// artifact on the skipped run row and the notify push fires for
// failure_only (skipped is not a clean completion).
func TestSkippedRunSummaryAndNotify(t *testing.T) {
	store, l, rec := newDigestTestLoop(t)
	def := store.seedCronDef(t, "budgeted", NotifyFailureOnly)

	l.skipCronTick(context.Background(), def, cronSkipBudget, cronPolicyEvent{Event: "cron_budget_exceeded"})

	runID, ok := store.lastSkippedRunID()
	if !ok {
		t.Fatal("no skipped run row")
	}
	summary := store.runSummaries[runID]
	if summary == nil {
		t.Fatal("skipped run has no §9.5 summary artifact")
	}
	var s runSummary
	if err := json.Unmarshal(summary, &s); err != nil {
		t.Fatalf("summary unmarshal: %v", err)
	}
	if s.ExitState != "skipped" || s.SkipReason != cronSkipBudget {
		t.Fatalf("skipped summary = %+v", s)
	}
	if s.Links.CronRun != runID {
		t.Fatalf("skipped summary links = %+v", s.Links)
	}
	if len(rec.sent) != 1 || rec.sent[0].Title != "acme/budgeted — skipped" {
		t.Fatalf("notify pushes = %+v", rec.sent)
	}
}

// TestFinishCronRunSummaryFromTranscript drives the terminal transition
// against a storage stub whose presigned transcript is the fixture —
// the stored artifact carries the last assistant text, cost breakdown,
// exit state/reason, agent session id and links.
func TestFinishCronRunSummaryFromTranscript(t *testing.T) {
	store, l, rec := newDigestTestLoop(t)
	def := store.seedCronDef(t, "cleaner", NotifyAlways)
	l.Storage = newTranscriptStorageStub(t, fixtureTranscript)

	runID, sessID := store.spawnRun(t, def.ID)
	store.finishSession(t, sessID, StateFailed, "budget_exceeded")
	l.finishCronRun(context.Background(), store.mustSession(sessID), StateFailed)

	summary := store.runSummaries[runID]
	if summary == nil {
		t.Fatal("terminal run has no §9.5 summary artifact")
	}
	var s runSummary
	if err := json.Unmarshal(summary, &s); err != nil {
		t.Fatalf("summary unmarshal: %v", err)
	}
	if s.ExitState != StateFailed || s.ExitReason != "budget_exceeded" || s.FailureReason != "budget_exceeded" {
		t.Fatalf("exit fields = %+v", s)
	}
	if s.AgentSessionID != sessID {
		t.Fatalf("agent session id = %q", s.AgentSessionID)
	}
	if s.LastAssistantMessage != "all 42 objects cleaned" {
		t.Fatalf("last assistant message = %q", s.LastAssistantMessage)
	}
	if s.Cost == nil || s.Cost.TotalUSD <= 0 {
		t.Fatalf("cost breakdown = %+v", s.Cost)
	}
	if s.Links.Transcript != "cron-runs/"+runID+"/chat.jsonl" || s.Links.CronRun != runID {
		t.Fatalf("links = %+v", s.Links)
	}
	// The runs API exposes the same jsonb — the artifact is valid JSON.
	if !json.Valid(summary) {
		t.Fatal("summary is not valid json")
	}
	// notify: always pushed the failure.
	if len(rec.sent) != 1 || rec.sent[0].Title != "acme/cleaner — failed" {
		t.Fatalf("notify pushes = %+v", rec.sent)
	}
}

// TestNotifySuppressionByPolicy proves completed runs notify only under
// `always` and nothing moves under `off`.
func TestNotifySuppressionByPolicy(t *testing.T) {
	for _, tc := range []struct {
		policy string
		state  string
		want   bool
	}{
		{NotifyAlways, StateCompleted, true},
		{NotifyFailureOnly, StateCompleted, false},
		{NotifyFailureOnly, StateFailed, true},
		{NotifyOff, StateFailed, false},
	} {
		store, l, rec := newDigestTestLoop(t)
		def := store.seedCronDef(t, "c", tc.policy)
		_, sessID := store.spawnRun(t, def.ID)
		store.finishSession(t, sessID, tc.state, "")
		l.finishCronRun(context.Background(), store.mustSession(sessID), tc.state)
		if tc.want && len(rec.sent) == 0 {
			t.Fatalf("policy %s state %s: no notify push", tc.policy, tc.state)
		}
		if !tc.want && len(rec.sent) > 0 {
			t.Fatalf("policy %s state %s: unexpected notify push %+v", tc.policy, tc.state, rec.sent)
		}
	}
}

// TestDigestPassDailyDedupe drives DigestPass twice for the same day:
// the first pass claims the day and sends one digest; the second is
// suppressed by the (project, day) marker.
func TestDigestPassDailyDedupe(t *testing.T) {
	store, l, rec := newDigestTestLoop(t)
	def := store.seedCronDef(t, "nightly", NotifyOff)
	_, sessID := store.spawnRun(t, def.ID)
	store.finishSession(t, sessID, StateCompleted, "")
	l.DigestEnabled = true
	l.DigestHour = 14

	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	l.Now = func() time.Time { return now }

	l.DigestPass(context.Background())
	if len(rec.sent) != 1 {
		t.Fatalf("digests sent = %d, want 1: %+v", len(rec.sent), rec.sent)
	}
	d := rec.sent[0]
	if !strings.HasPrefix(d.Title, "acme — daily digest") {
		t.Fatalf("digest title = %q", d.Title)
	}
	joined := strings.Join(d.Lines, "\n")
	for _, want := range []string{"runs (UTC day): 1", "  completed: 1", "est. cost: $"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("digest lines %q missing %q", joined, want)
		}
	}
	if d.Link == "" || !strings.Contains(d.Link, "/org/org-") || !strings.Contains(d.Link, digestProjectID+"/crons") {
		t.Fatalf("digest link = %q", d.Link)
	}

	// Same day again: the marker suppresses the second send.
	l.DigestPass(context.Background())
	if len(rec.sent) != 1 {
		t.Fatalf("digest re-sent for the same day: %+v", rec.sent)
	}

	// Before digest_hour nothing fires even on a fresh day.
	nextDay13 := time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC)
	l.Now = func() time.Time { return nextDay13 }
	l.DigestPass(context.Background())
	if len(rec.sent) != 1 {
		t.Fatalf("digest fired before digest_hour: %+v", rec.sent)
	}
	// A run lands in the new day's window; at digest_hour the digest
	// fires again for the next UTC day.
	_, sess2 := store.spawnRun(t, def.ID)
	store.pinRun(t, sess2, time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	l.Now = func() time.Time { return time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC) }
	l.DigestPass(context.Background())
	if len(rec.sent) != 2 {
		t.Fatalf("digests sent = %d, want 2 (next UTC day)", len(rec.sent))
	}
	if !strings.Contains(strings.Join(rec.sent[1].Lines, "\n"), "runs (UTC day): 1") {
		t.Fatalf("second-day digest lines = %q", rec.sent[1].Lines)
	}
}

// TestDigestDisabledOrNoChannels: digest_enabled=false or no channels →
// no sends.
func TestDigestDisabledOrNoChannels(t *testing.T) {
	store, l, rec := newDigestTestLoop(t)
	def := store.seedCronDef(t, "nightly", NotifyOff)
	_, sessID := store.spawnRun(t, def.ID)
	store.finishSession(t, sessID, StateCompleted, "")

	l.Now = func() time.Time { return time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC) }
	l.DigestEnabled = false
	l.DigestPass(context.Background())
	if len(rec.sent) != 0 {
		t.Fatalf("digest sent while disabled: %+v", rec.sent)
	}
	l.DigestEnabled = true
	l.Notifier = nil
	l.DigestPass(context.Background())
	if len(rec.sent) != 0 {
		t.Fatalf("digest sent without channels: %+v", rec.sent)
	}
}

// TestSkippedTickInDailyDigest: skipped ticks surface in the digest
// with their reasons.
func TestSkippedTickInDailyDigest(t *testing.T) {
	store, l, rec := newDigestTestLoop(t)
	def := store.seedCronDef(t, "nightly", NotifyOff)
	l.skipCronTick(context.Background(), def, cronSkipPrecheck, cronPolicyEvent{Event: "cron_precheck_blocked"})
	l.DigestEnabled = true
	l.DigestHour = 0
	l.Now = func() time.Time { return time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC) }
	l.DigestPass(context.Background())
	if len(rec.sent) != 1 {
		t.Fatalf("digests = %+v", rec.sent)
	}
	joined := strings.Join(rec.sent[0].Lines, "\n")
	if !strings.Contains(joined, "skipped: 1") || !strings.Contains(joined, "skip reasons: precheck ×1") {
		t.Fatalf("digest lines = %q", joined)
	}
}

// --- test helpers ---

// recordingChannels captures sent messages (the real Slack/Discord/SMTP
// senders are exercised by internal/notify tests).
type recordingChannels struct{ sent []notify.Message }

func (r *recordingChannels) Enabled() bool { return true }
func (r *recordingChannels) Send(_ context.Context, m notify.Message) []error {
	r.sent = append(r.sent, m)
	return nil
}

// digestTestStore is the memStore plus seed/probe helpers.
type digestTestStore struct {
	*memStore
}

func newDigestTestLoop(t *testing.T) (*digestTestStore, *Loop, *recordingChannels) {
	t.Helper()
	store := &digestTestStore{memStore: newMemStore()}
	store.projectNames = map[string]string{digestProjectID: "acme"}
	rec := &recordingChannels{}
	l := &Loop{
		Store:            store,
		Cost:             fakeEstimator{},
		Metrics:          metrics.New(),
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		Notifier:         rec,
		DigestEnabled:    true,
		DigestHour:       0,
		DashboardBaseURL: "https://dash.example.com",
		Now:              func() time.Time { return time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC) },
	}
	return store, l, rec
}

const digestProjectID = "11111111-1111-1111-1111-111111111111"

// seedCronDef inserts a definition owned by the digest project.
func (s *digestTestStore) seedCronDef(t *testing.T, name, policy string) CronDefRow {
	t.Helper()
	id := "cron-" + name
	now := time.Now().Add(time.Hour)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cronInit()
	s.cronDefs[id] = &CronDefRow{
		ID: id, ProjectID: digestProjectID, Name: name,
		ScheduleCron: "0 9 * * *", ScheduleTZ: "UTC",
		ConcurrencyPolicy: "forbid", WorkspaceMode: "ephemeral",
		Notify: policy, Enabled: true, NextRunAt: now,
	}
	return *s.cronDefs[id]
}

// spawnRun spawns one cron run through the store transaction.
func (s *digestTestStore) spawnRun(t *testing.T, cronID string) (runID, sessionID string) {
	t.Helper()
	runID, sessionID, err := s.SpawnCronRun(context.Background(), CronSpawn{
		CronSessionID: cronID, Trigger: "scheduled", ProjectID: digestProjectID,
		WorkspaceMode: "ephemeral", VolumeLocation: []byte(`{"bucket":"b","prefix":"p"}`),
		Build: func(_, _, _ string) (template, workspace json.RawMessage, err error) {
			return json.RawMessage(`{"prompt":"p","model_provider":"openai","model":"gpt-4o"}`), json.RawMessage(`{}`), nil
		},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	return runID, sessionID
}

// digestWindowTime pins every seeded run inside the fixed digest window
// ([2026-12-29, 2026-12-30) UTC) the W14 tests evaluate against.
var digestWindowTime = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

// finishSession lands a session in the terminal state (with the usage +
// cost inputs when it failed). Timestamps are pinned into the fixed
// digest window so the W14 tests never depend on wall clock.
func (s *digestTestStore) finishSession(t *testing.T, sessID, state, errMsg string) {
	t.Helper()
	fin := digestWindowTime.Add(time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessID]
	start := digestWindowTime
	sess.State = state
	sess.StartedAt = &start
	sess.FinishedAt = &fin
	if errMsg != "" {
		sess.Error = &errMsg
		sess.Usage = json.RawMessage(`{"input":1000000,"output":500000,"total_tokens":1500000,"provenance":"measured","turns_completed":2}`)
		sess.CostEstimate = json.RawMessage(`{"usd_per_hour":0.02}`)
	}
	s.sessions[sessID] = sess
	for _, r := range s.cronRuns {
		if r.AgentSessionID == sessID {
			r.StartedAt = &start
			r.FinishedAt = &fin
		}
	}
}

func (s *digestTestStore) mustSession(sessID string) SessionRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[sessID]
}

// InsertSkippedCronRun pins the skipped tick into the digest window
// (the memStore double stamps wall-clock times).
func (s *digestTestStore) InsertSkippedCronRun(ctx context.Context, cronSessionID, skipReason string) (string, error) {
	runID, err := s.memStore.InsertSkippedCronRun(ctx, cronSessionID, skipReason)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := digestWindowTime
	if r := s.cronRuns[runID]; r != nil {
		r.StartedAt = &t
		r.FinishedAt = &t
	}
	return runID, nil
}

// pinRun moves one run's session + run-row timestamps into the given
// day (deterministic second-day digest seeding).
func (s *digestTestStore) pinRun(t *testing.T, sessID string, day time.Time) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	start := time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, time.UTC)
	fin := start.Add(time.Minute)
	sess := s.sessions[sessID]
	sess.StartedAt = &start
	sess.FinishedAt = &fin
	s.sessions[sessID] = sess
	for _, r := range s.cronRuns {
		if r.AgentSessionID == sessID {
			r.StartedAt = &start
			r.FinishedAt = &fin
		}
	}
}

func (s *digestTestStore) lastSkippedRunID() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range s.cronRunOrder {
		if s.cronRuns[id].State == "skipped" {
			return id, true
		}
	}
	return "", false
}

// transcriptStorageStub serves the fixture transcript via PresignGet.
type transcriptStorageStub struct {
	srv  *httptest.Server
	body string
}

// newTranscriptStorageStub starts the inline transcript server (closed
// with the test).
func newTranscriptStorageStub(t *testing.T, body string) *transcriptStorageStub {
	t.Helper()
	s := &transcriptStorageStub{body: body}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(s.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *transcriptStorageStub) Name() string { return "stub" }
func (s *transcriptStorageStub) EnsureWorkspace(_ context.Context, _ string) (storage.Location, error) {
	return storage.Location{}, nil
}
func (s *transcriptStorageStub) PresignPut(_ context.Context, _ storage.Location, _ string, _ time.Duration) (string, error) {
	return "", nil
}
func (s *transcriptStorageStub) DeletePrefix(_ context.Context, _ storage.Location, _ string) error {
	return nil
}
func (s *transcriptStorageStub) PresignGet(_ context.Context, _ storage.Location, _ string, _ time.Duration) (string, error) {
	return s.srv.URL, nil
}
