package loop

// Cron agent session tests (§9): the in-memory Store double's cron
// methods, the CronPass policy semantics (forbid/allow/replace), the
// spawn linkage, terminal teardown sync + run mirror + HMAC webhook,
// and the tz/DST next_run recompute.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/cronsched"
	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/storage"
	"github.com/solti-oss/solti/internal/secretsbox"
)

// --- memStore §9 additions (the double lives in loop_test.go) ---

func (m *memStore) cronInit() {
	if m.cronDefs == nil {
		m.cronDefs = map[string]*CronDefRow{}
		m.cronRunOrder = []string{}
		m.cronRuns = map[string]*CronRunRow{}
		m.volumes = map[string]VolumeRow{}
		m.volumeSessions = map[string]string{} // volume id → last_session_id
		m.volumeCron = map[string]string{}     // volume id → cron session id (persistent)
		m.workspaceOf = map[string]json.RawMessage{}
	}
}

func (m *memStore) ProjectStorage(_ context.Context, _ string) (json.RawMessage, bool, error) {
	return nil, false, nil
}

func (m *memStore) InsertSession(_ context.Context, projectID, state string, template, workspace json.RawMessage) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := "sess-ins-" + m.nextID()
	m.sessions[id] = SessionRow{ID: id, ProjectID: projectID, State: state, Template: template}
	m.workspaceOf[id] = workspace
	return id, nil
}

func (m *memStore) nextID() string {
	m.nextInsert++
	return string(rune('a'+m.nextInsert%26)) + time.Now().Format("150405.000000000")
}

func (m *memStore) ClaimDueCron(_ context.Context, limit int, recompute func(def CronDefRow, now time.Time) (time.Time, error)) ([]CronDefRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	now := time.Now()
	var due []*CronDefRow
	for _, d := range m.cronDefs {
		if d.Enabled && !d.NextRunAt.After(now) {
			due = append(due, d)
		}
	}
	for i := 1; i < len(due); i++ {
		for j := i; j > 0 && due[j].NextRunAt.Before(due[j-1].NextRunAt); j-- {
			due[j], due[j-1] = due[j-1], due[j]
		}
	}
	if len(due) > limit {
		due = due[:limit]
	}
	out := []CronDefRow{}
	for _, d := range due {
		next, err := recompute(*d, now)
		if err != nil || !next.After(now) {
			next = now.Add(cronReparseDelay)
		}
		d.NextRunAt = next
		last := now
		d.LastRunAt = &last
		out = append(out, *d)
	}
	return out, nil
}

func (m *memStore) IncrementSkipCount(_ context.Context, defID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.cronDefs[defID]; ok {
		d.SkippedCount++
	}
	return nil
}

func (m *memStore) ActiveCronRunSession(_ context.Context, cronSessionID string) (string, string, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	for i := len(m.cronRunOrder) - 1; i >= 0; i-- {
		r := m.cronRuns[m.cronRunOrder[i]]
		if r.CronSessionID != cronSessionID || r.AgentSessionID == "" {
			continue
		}
		s, ok := m.sessions[r.AgentSessionID]
		if !ok || terminal(s.State) {
			continue
		}
		return r.ID, r.AgentSessionID, s.State, true, nil
	}
	return "", "", "", false, nil
}

func (m *memStore) SpawnCronRun(_ context.Context, spawn CronSpawn) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	runID := "crun-" + m.nextID()
	sessionID := "sess-cron-" + m.nextID()
	volumeID := spawn.PersistentVolumeID
	if volumeID == "" {
		volumeID = "vol-" + m.nextID()
		m.volumes[volumeID] = VolumeRow{ID: volumeID, Mode: "ephemeral", Location: spawn.VolumeLocation}
		m.volumeSessions[volumeID] = "" // bound below once the session exists
	}
	template, workspace, err := spawn.Build(runID, sessionID, volumeID)
	if err != nil {
		return "", "", err
	}
	now := time.Now()
	m.cronRuns[runID] = &CronRunRow{ID: runID, CronSessionID: spawn.CronSessionID, AgentSessionID: sessionID, Trigger: spawn.Trigger, State: StateScheduled, StartedAt: &now}
	m.cronRunOrder = append(m.cronRunOrder, runID)
	m.sessions[sessionID] = SessionRow{ID: sessionID, ProjectID: spawn.ProjectID, State: StateScheduled, Template: template}
	m.workspaceOf[sessionID] = workspace
	m.volumeSessions[volumeID] = sessionID
	return runID, sessionID, nil
}

func (m *memStore) CronRunBySession(_ context.Context, agentSessionID string) (CronRunContext, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	for i := len(m.cronRunOrder) - 1; i >= 0; i-- {
		r := m.cronRuns[m.cronRunOrder[i]]
		if r.AgentSessionID == agentSessionID {
			cc := CronRunContext{CronRunRow: *r, Notify: NotifyFailureOnly}
			if def := m.cronDefs[r.CronSessionID]; def != nil {
				cc.ProjectID = def.ProjectID
				cc.CronName = def.Name
				if def.Notify != "" {
					cc.Notify = def.Notify
				}
				if def.WebhookURL != "" {
					cc.WebhookConfigured = true
					cc.WebhookURL = def.WebhookURL
					cc.WebhookSecret = def.WebhookSecret
				}
			}
			return cc, true, nil
		}
	}
	return CronRunContext{}, false, nil
}

func (m *memStore) MirrorCronRun(_ context.Context, agentSessionID, state string, finished bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	for _, r := range m.cronRuns {
		if r.AgentSessionID == agentSessionID {
			r.State = state
			if finished && r.FinishedAt == nil {
				now := time.Now()
				r.FinishedAt = &now
			}
		}
	}
	return nil
}

func (m *memStore) VolumeByLastSession(_ context.Context, sessionID string) (VolumeRow, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	for id, sess := range m.volumeSessions {
		if sess == sessionID {
			return m.volumes[id], true, nil
		}
	}
	return VolumeRow{}, false, nil
}

func (m *memStore) DeleteVolume(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.volumes, id)
	delete(m.volumeSessions, id)
	delete(m.volumeCron, id)
	return nil
}

func (m *memStore) EnsurePersistentVolumeID(_ context.Context, def CronDefRow, location json.RawMessage) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	for id, cronSession := range m.volumeCron {
		if cronSession == def.ID {
			return id, nil
		}
	}
	id := "vol-p-" + m.nextID()
	m.volumes[id] = VolumeRow{ID: id, Mode: "persistent", Location: location}
	m.volumeCron[id] = def.ID
	return id, nil
}

func (m *memStore) ClearVM(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return ErrNotFound
	}
	s.VM = nil
	m.sessions[id] = s
	return nil
}

// --- W12 budget guardrails (§9.4) doubles ---

// MonthToDateSpend filters runs by StartedAt (the double has no
// created_at column; tests seed StartedAt for month windows).
func (m *memStore) MonthToDateSpend(_ context.Context, cronSessionID string, from, to time.Time) ([]CronSpendRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	out := []CronSpendRow{}
	for _, id := range m.cronRunOrder {
		r := m.cronRuns[id]
		if r.CronSessionID != cronSessionID || r.AgentSessionID == "" || r.State == "skipped" {
			continue
		}
		if r.StartedAt == nil || r.StartedAt.Before(from) || !r.StartedAt.Before(to) {
			continue
		}
		s, ok := m.sessions[r.AgentSessionID]
		if !ok {
			continue
		}
		out = append(out, CronSpendRow{
			SessionID:    s.ID,
			StartedAt:    s.StartedAt,
			FinishedAt:   s.FinishedAt,
			CostEstimate: s.CostEstimate,
			Usage:        s.Usage,
			Template:     s.Template,
		})
	}
	return out, nil
}

func (m *memStore) InsertSkippedCronRun(_ context.Context, cronSessionID, skipReason string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	now := time.Now()
	id := "crun-skip-" + m.nextID()
	m.cronRuns[id] = &CronRunRow{ID: id, CronSessionID: cronSessionID, Trigger: "scheduled", State: "skipped", StartedAt: &now, FinishedAt: &now}
	m.cronRunOrder = append(m.cronRunOrder, id)
	if m.skipReasons == nil {
		m.skipReasons = map[string]string{}
	}
	m.skipReasons[id] = skipReason
	return id, nil
}

func (m *memStore) RecordCronRunOutcome(_ context.Context, cronSessionID string, failed bool) (int, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	d, ok := m.cronDefs[cronSessionID]
	if !ok {
		return 0, false, nil
	}
	if !failed {
		d.FailureStreak = 0
		return 0, false, nil
	}
	d.FailureStreak++
	if d.DisableAfterFailures > 0 && d.FailureStreak >= d.DisableAfterFailures && d.Enabled {
		d.Enabled = false
		return d.FailureStreak, true, nil
	}
	return d.FailureStreak, false, nil
}

// --- §9 fixtures ---

func newCronTestLoop(store *memStore, prov compute.ComputeProvider) *Loop {
	l, _ := newTestLoop(store, prov)
	l.WebhookBackoffs = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	return l
}

// dueCronDef is a due definition (next_run_at in the past, §9.2).
func dueCronDef(policy, workspaceMode string) CronDefRow {
	return CronDefRow{
		ID:                "cron-def-0001",
		ProjectID:         "p",
		Name:              "nightly",
		ScheduleCron:      "*/1 * * * *",
		ScheduleTZ:        "UTC",
		Template:          json.RawMessage(`{"prompt":"cron prompt","image":"agent:1","timeout_seconds":600}`),
		ConcurrencyPolicy: policy,
		WorkspaceMode:     workspaceMode,
		Enabled:           true,
		NextRunAt:         time.Now().Add(-time.Minute),
	}
}

func defWithWebhook(def CronDefRow, url string, secret []byte, sealer *secretsbox.Sealer) CronDefRow {
	def.WebhookURL = url
	sealed, err := sealer.Seal(secret)
	if err != nil {
		panic(err)
	}
	def.WebhookSecret = []byte(sealed)
	return def
}

func registerDef(store *memStore, def CronDefRow) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.cronInit()
	store.cronDefs[def.ID] = &def
}

// defPtr returns the STORE's definition row (mutations and reads go
// through it — the fixture copies are not updated by the loop).
func defPtr(store *memStore, id string) *CronDefRow {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.cronDefs[id]
}

func registerRun(store *memStore, run CronRunRow) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.cronInit()
	store.cronRuns[run.ID] = &run
	store.cronRunOrder = append(store.cronRunOrder, run.ID)
}

func spawnedRun(t *testing.T, store *memStore) (runID, sessionID string) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.cronRunOrder) == 0 {
		t.Fatal("no cron run spawned")
	}
	runID = store.cronRunOrder[len(store.cronRunOrder)-1]
	return runID, store.cronRuns[runID].AgentSessionID
}

// --- policy tests (§9.1) ---

func TestCronPassForbidSkipsWhenActive(t *testing.T) {
	def := dueCronDef("forbid", "ephemeral")
	store := newMemStore(SessionRow{ID: "sess-active", ProjectID: "p", State: StateRunning, Template: json.RawMessage(`{}`)})
	registerDef(store, def)
	registerRun(store, CronRunRow{ID: "crun-old", CronSessionID: def.ID, AgentSessionID: "sess-active", Trigger: "scheduled", State: StateRunning})
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))

	l.CronPass(context.Background())

	stored := defPtr(store, def.ID)
	if stored.SkippedCount != 1 {
		t.Fatalf("skipped_count = %d, want 1 (§9.1 forbid)", stored.SkippedCount)
	}
	store.mu.Lock()
	runs := len(store.cronRuns)
	next := stored.NextRunAt
	store.mu.Unlock()
	if runs != 1 {
		t.Fatalf("runs = %d, want 1 (no spawn)", runs)
	}
	if !next.After(time.Now()) {
		t.Fatalf("next_run_at = %v, want advanced at claim (§9.2)", next)
	}
}

func TestCronPassAllowSpawnsDespiteActive(t *testing.T) {
	def := dueCronDef("allow", "ephemeral")
	store := newMemStore(SessionRow{ID: "sess-active", ProjectID: "p", State: StateRunning, Template: json.RawMessage(`{}`)})
	registerDef(store, def)
	registerRun(store, CronRunRow{ID: "crun-old", CronSessionID: def.ID, AgentSessionID: "sess-active", Trigger: "scheduled", State: StateRunning})
	prov := compute.NewFakeProvider(compute.GCP)
	l := newCronTestLoop(store, prov)
	l.Baker = &stockBakerStub{}

	l.CronPass(context.Background())

	stored := defPtr(store, def.ID)
	store.mu.Lock()
	runs := len(store.cronRuns)
	skips := stored.SkippedCount
	store.mu.Unlock()
	if runs != 2 {
		t.Fatalf("runs = %d, want 2 (§9.1 allow always spawns)", runs)
	}
	if skips != 0 {
		t.Fatalf("skipped_count = %d, want 0", skips)
	}
	runID, sessionID := spawnedRun(t, store)
	if runID == "crun-old" {
		t.Fatal("spawn did not create a new run")
	}
	sess, err := store.Get(context.Background(), sessionID)
	if err != nil || sess.State != StateScheduled {
		t.Fatalf("spawned session state = %q err=%v", sess.State, err)
	}
	// §9.1 labels: the template carries the linkage marker.
	refs, ok := cronsched.ParseCronRefs(sess.Template)
	if !ok || refs.SessionID != def.ID {
		t.Fatalf("template linkage = %+v ok=%v", refs, ok)
	}
	// Ephemeral mode: a fresh volume row bound to the run's session.
	vol, found, err := store.VolumeByLastSession(context.Background(), sessionID)
	if err != nil || !found || vol.Mode != "ephemeral" {
		t.Fatalf("ephemeral volume = %+v found=%v err=%v", vol, found, err)
	}
}

func TestCronPassReplaceCancelsThenSpawns(t *testing.T) {
	def := dueCronDef("replace", "ephemeral")
	prov := compute.NewFakeProvider(compute.GCP)
	prov.AddVM("fake-repl-1", map[string]string{"solti_managed": "true"})
	store := newMemStore(SessionRow{ID: "sess-active", ProjectID: "p", State: StateRunning,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"fake-repl-1","zone":"us-central1-a","region":"us-central1"}`)})
	registerDef(store, def)
	registerRun(store, CronRunRow{ID: "crun-old", CronSessionID: def.ID, AgentSessionID: "sess-active", Trigger: "scheduled", State: StateRunning})
	l := newCronTestLoop(store, prov)
	l.Baker = &stockBakerStub{}

	l.CronPass(context.Background())

	old, _ := store.Get(context.Background(), "sess-active")
	if old.State != StateCanceled {
		t.Fatalf("replaced session state = %q, want canceled (§9.1 graceful-cancel)", old.State)
	}
	if prov.Count() != 0 {
		t.Fatalf("replaced session VM not torn down; count = %d", prov.Count())
	}
	store.mu.Lock()
	runs := len(store.cronRuns)
	oldRun := *store.cronRuns["crun-old"]
	store.mu.Unlock()
	if runs != 2 {
		t.Fatalf("runs = %d, want 2 (cancel + spawn)", runs)
	}
	if oldRun.State != StateCanceled || oldRun.FinishedAt == nil {
		t.Fatalf("old run not mirrored: %+v", oldRun)
	}
}

func TestCronPassPersistentVolumeReused(t *testing.T) {
	def := dueCronDef("forbid", "persistent")
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}

	l.CronPass(context.Background())
	_, sessionID := spawnedRun(t, store)

	// Hold the run "active", re-arm the schedule, run again.
	store.mu.Lock()
	s := store.sessions[sessionID]
	s.State = StateRunning
	store.sessions[sessionID] = s
	store.mu.Unlock()
	defPtr(store, def.ID).NextRunAt = time.Now().Add(-time.Second)
	l.CronPass(context.Background())

	stored := defPtr(store, def.ID)
	if stored.SkippedCount != 1 {
		t.Fatalf("second tick skipped_count = %d, want 1 (forbid)", stored.SkippedCount)
	}
	store.mu.Lock()
	persistent := 0
	for _, v := range store.volumes {
		if v.Mode == "persistent" {
			persistent++
		}
	}
	store.mu.Unlock()
	if persistent != 1 {
		t.Fatalf("persistent volumes = %d, want 1 (reused across runs, §9.1)", persistent)
	}
}

// --- teardown sync + webhook (§7.1, §9.1) ---

func TestCronWebhookFiresWithValidHMAC(t *testing.T) {
	secret := []byte("cron-webhook-secret-0123456789")
	type capture struct {
		mu    sync.Mutex
		body  []byte
		sig   string
		calls int
	}
	sink := &capture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sink.mu.Lock()
		sink.body, sink.sig = body, r.Header.Get("X-Solti-Signature")
		sink.calls++
		sink.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sealer := mustTestSealer(t)
	def := defWithWebhook(dueCronDef("forbid", "ephemeral"), srv.URL, secret, sealer)
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.Sealer = sealer

	l.CronPass(context.Background())
	runID, sessionID := spawnedRun(t, store)

	// Complete the run through the terminal teardown path.
	sess := mustSession(t, store, sessionID)
	sess.State = StateTearingDown
	l.completeTeardown(context.Background(), sess, StateCompleted)

	store.mu.Lock()
	run := *store.cronRuns[runID]
	store.mu.Unlock()
	if run.State != StateCompleted || run.FinishedAt == nil {
		t.Fatalf("run not mirrored: %+v", run)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		calls, body, sig := sink.calls, sink.body, sink.sig
		sink.mu.Unlock()
		if calls > 0 {
			mac := hmac.New(sha256.New, secret)
			mac.Write(body)
			want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
			if sig != want {
				t.Fatalf("signature = %q, want %q", sig, want)
			}
			var ev map[string]any
			if err := json.Unmarshal(body, &ev); err != nil {
				t.Fatalf("webhook body: %v", err)
			}
			if ev["event"] != "completed" || ev["cronSessionId"] != def.ID || ev["runId"] != runID || ev["agentSessionId"] != sessionID {
				t.Fatalf("webhook payload = %v", ev)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("webhook not delivered")
}

func TestCronWebhookFailureEvent(t *testing.T) {
	secret := []byte("fail-secret-0123456789abcdef012345")
	type capture struct {
		mu   sync.Mutex
		body []byte
	}
	sink := &capture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sink.mu.Lock()
		sink.body = body
		sink.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sealer := mustTestSealer(t)
	def := defWithWebhook(dueCronDef("forbid", "ephemeral"), srv.URL, secret, sealer)
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.Sealer = sealer

	l.CronPass(context.Background())
	_, sessionID := spawnedRun(t, store)

	// Provisioning failure path (§9.1 failure webhook).
	l.failSession(context.Background(), mustSession(t, store, sessionID), "routing failed: no zones")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		body := sink.body
		sink.mu.Unlock()
		if len(body) > 0 {
			var ev map[string]any
			if err := json.Unmarshal(body, &ev); err != nil {
				t.Fatalf("webhook body: %v", err)
			}
			if ev["event"] != "failed" || ev["exitState"] != StateFailed {
				t.Fatalf("failure payload = %v", ev)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("failure webhook not delivered")
}

func TestCompleteTeardownEphemeralSync(t *testing.T) {
	var deletedMu sync.Mutex
	deleted := map[string]int{}
	stub := &storageStub{deletePrefix: func(_ context.Context, _ string) error {
		deletedMu.Lock()
		deleted["last"]++
		deletedMu.Unlock()
		return nil
	}}
	store := newMemStore(SessionRow{ID: "sess-tear", ProjectID: "p", State: StateTearingDown,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"fake-tear-1","zone":"z","region":"r"}`)})
	store.mu.Lock()
	store.cronInit()
	def := dueCronDef("forbid", "ephemeral")
	store.cronDefs[def.ID] = &def
	now := time.Now()
	store.cronRuns["crun-t"] = &CronRunRow{ID: "crun-t", CronSessionID: def.ID, AgentSessionID: "sess-tear", Trigger: "scheduled", State: StateTearingDown, StartedAt: &now}
	store.cronRunOrder = append(store.cronRunOrder, "crun-t")
	store.volumes["vol-t"] = VolumeRow{ID: "vol-t", Mode: "ephemeral", Location: json.RawMessage(`{"bucket":"bkt","prefix":"ws/p"}`)}
	store.volumeSessions["vol-t"] = "sess-tear"
	store.mu.Unlock()
	prov := compute.NewFakeProvider(compute.GCP)
	prov.AddVM("fake-tear-1", nil)
	l := newCronTestLoop(store, prov)
	l.Baker = &stockBakerStub{}
	l.Storage = stub

	l.completeTeardown(context.Background(), mustSession(t, store, "sess-tear"), StateCompleted)

	got, _ := store.Get(context.Background(), "sess-tear")
	if got.State != StateCompleted {
		t.Fatalf("state = %q, want completed", got.State)
	}
	// §9.1 ephemeral: the run workspace objects deleted, volume row gone.
	deletedMu.Lock()
	last := deleted["last"]
	deletedMu.Unlock()
	if last != 1 {
		t.Fatalf("DeletePrefix calls = %d, want 1", last)
	}
	if _, found, _ := store.VolumeByLastSession(context.Background(), "sess-tear"); found {
		t.Fatal("ephemeral volume row survived the post-run sync")
	}
	if !contains(store.eventKinds("sess-tear"), "workspace_synced") {
		t.Fatalf("events = %v, want workspace_synced", store.eventKinds("sess-tear"))
	}
	if got.VM != nil {
		t.Fatalf("vm record not cleared after confirmed teardown: %s", string(got.VM))
	}
	store.mu.Lock()
	runState := store.cronRuns["crun-t"].State
	store.mu.Unlock()
	if runState != StateCompleted {
		t.Fatalf("cron run state = %q, want completed (§9.2 mirror)", runState)
	}
	// The supervise rescan no longer sees a VM record → no re-teardown.
	l.SupervisePass(context.Background())
	deletedMu.Lock()
	defer deletedMu.Unlock()
	if deleted["last"] != 1 {
		t.Fatalf("rescan re-deleted workspace: %d calls", deleted["last"])
	}
}

func TestCompleteTeardownSyncFailureStaysTearingDown(t *testing.T) {
	stub := &storageStub{deletePrefix: func(_ context.Context, _ string) error {
		return errors.New("store down")
	}}
	store := newMemStore(SessionRow{ID: "sess-syncfail", ProjectID: "p", State: StateTearingDown,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"fake-sf-1","zone":"z","region":"r"}`)})
	store.mu.Lock()
	store.cronInit()
	store.volumes["vol-sf"] = VolumeRow{ID: "vol-sf", Mode: "ephemeral", Location: json.RawMessage(`{"bucket":"bkt","prefix":"ws/p"}`)}
	store.volumeSessions["vol-sf"] = "sess-syncfail"
	store.mu.Unlock()
	prov := compute.NewFakeProvider(compute.GCP)
	prov.AddVM("fake-sf-1", nil)
	l := newCronTestLoop(store, prov)
	l.Baker = &stockBakerStub{}
	l.Storage = stub

	l.completeTeardown(context.Background(), mustSession(t, store, "sess-syncfail"), StateCompleted)
	got, _ := store.Get(context.Background(), "sess-syncfail")
	if got.State != StateTearingDown {
		t.Fatalf("state = %q, want tearing_down (sync retry, §7.1)", got.State)
	}
	// Repair the storage, retry, land completed.
	stub.deletePrefix = func(_ context.Context, _ string) error { return nil }
	l.completeTeardown(context.Background(), mustSession(t, store, "sess-syncfail"), StateCompleted)
	got, _ = store.Get(context.Background(), "sess-syncfail")
	if got.State != StateCompleted {
		t.Fatalf("state after repair = %q, want completed", got.State)
	}
}

func TestCronNextRunDSTRecompute(t *testing.T) {
	// The claim recompute parses the expression in schedule_tz (§9.2).
	def := dueCronDef("forbid", "ephemeral")
	def.ScheduleCron = "0 9 * * *"
	def.ScheduleTZ = "America/New_York"
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.CronPass(context.Background())
	ny, _ := time.LoadLocation("America/New_York")
	next := defPtr(store, def.ID).NextRunAt
	local := next.In(ny)
	if local.Hour() != 9 || local.Minute() != 0 {
		t.Fatalf("next_run_at = %v (%s local), want 09:00 America/New_York", next, local)
	}
}

func TestCronSpawnFailureIsolatedPerDefinition(t *testing.T) {
	// A corrupt expression is parked by the claim recompute; a healthy
	// definition in the same batch still spawns.
	bad := dueCronDef("forbid", "ephemeral")
	bad.ID = "cron-def-bad"
	bad.ScheduleCron = "999 broken"
	good := dueCronDef("forbid", "ephemeral")
	good.ID = "cron-def-good"
	store := newMemStore()
	registerDef(store, bad)
	registerDef(store, good)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.Log = slog.New(slog.NewTextHandler(io.Discard, nil))

	l.CronPass(context.Background())
	store.mu.Lock()
	runs := len(store.cronRuns)
	parkedNext := store.cronDefs[bad.ID].NextRunAt
	store.mu.Unlock()
	if runs != 1 {
		t.Fatalf("runs = %d, want 1 (bad definition parked)", runs)
	}
	if parkedNext.Sub(time.Now()) <= cronReparseDelay-2*time.Minute {
		t.Fatalf("bad definition not parked: next_run_at = %v", parkedNext)
	}
}

// --- helpers/shared doubles for the cron tests ---

func mustTestSealer(t *testing.T) *secretsbox.Sealer {
	t.Helper()
	s, err := secretsbox.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	return s
}

func mustSession(t *testing.T, store *memStore, id string) SessionRow {
	t.Helper()
	s, err := store.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return s
}

// storageStub is the §3.3 StorageProvider double for sync tests.
type storageStub struct {
	deletePrefix func(ctx context.Context, prefix string) error
}

func (s *storageStub) Name() string { return "stub" }
func (s *storageStub) EnsureWorkspace(_ context.Context, _ string) (storage.Location, error) {
	return storage.Location{}, nil
}
func (s *storageStub) PresignPut(_ context.Context, _ storage.Location, _ string, _ time.Duration) (string, error) {
	return "", nil
}
func (s *storageStub) PresignGet(_ context.Context, _ storage.Location, _ string, _ time.Duration) (string, error) {
	return "", nil
}
func (s *storageStub) DeletePrefix(ctx context.Context, _ storage.Location, prefix string) error {
	if s.deletePrefix == nil {
		return nil
	}
	return s.deletePrefix(ctx, prefix)
}

// --- W14 run digests (§9.5) doubles ---

func (m *memStore) SetCronRunSummary(_ context.Context, runID string, summary json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runSummaries == nil {
		m.runSummaries = map[string]json.RawMessage{}
	}
	m.runSummaries[runID] = summary
	return nil
}

func (m *memStore) ProjectIdentity(_ context.Context, projectID string) (string, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name, ok := m.projectNames[projectID]; ok {
		return name, "org-" + projectID, true, nil
	}
	return projectID, "org-" + projectID, true, nil
}

func (m *memStore) DigestRunRows(_ context.Context, projectID string, from, to time.Time) ([]DigestRunRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	out := []DigestRunRow{}
	for _, id := range m.cronRunOrder {
		r := m.cronRuns[id]
		def := m.cronDefs[r.CronSessionID]
		if def == nil || def.ProjectID != projectID {
			continue
		}
		inWindow := func(t *time.Time) bool { return t != nil && !t.Before(from) && t.Before(to) }
		if r.State == "skipped" {
			if !inWindow(r.StartedAt) {
				continue
			}
			out = append(out, DigestRunRow{RunID: r.ID, CronSessionID: r.CronSessionID, CronName: def.Name, Trigger: r.Trigger, State: r.State, SkipReason: m.skipReasons[r.ID], StartedAt: r.StartedAt, FinishedAt: r.FinishedAt})
			continue
		}
		if r.AgentSessionID == "" || !inWindow(r.StartedAt) {
			continue
		}
		s := m.sessions[r.AgentSessionID]
		out = append(out, DigestRunRow{
			RunID: r.ID, CronSessionID: r.CronSessionID, CronName: def.Name, Trigger: r.Trigger,
			State: s.State, ExitReason: m.exitReasonOf(s), StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
			CostEstimate: s.CostEstimate, Usage: s.Usage, Template: s.Template,
			Summary: m.runSummaries[r.ID], AgentSessionID: s.ID,
		})
	}
	return out, nil
}

func (m *memStore) exitReasonOf(s SessionRow) string {
	if s.Error != nil {
		return *s.Error
	}
	return ""
}

func (m *memStore) ClaimDigestDay(_ context.Context, projectID string, day time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := projectID + "|" + day.Format("2006-01-02")
	if m.digestDays == nil {
		m.digestDays = map[string]bool{}
	}
	if m.digestDays[key] {
		return false, nil
	}
	m.digestDays[key] = true
	return true, nil
}

func (m *memStore) DigestProjectsWithRuns(_ context.Context, from, to time.Time) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cronInit()
	seen := map[string]bool{}
	out := []string{}
	for _, id := range m.cronRunOrder {
		r := m.cronRuns[id]
		def := m.cronDefs[r.CronSessionID]
		if def == nil || r.StartedAt == nil || r.StartedAt.Before(from) || !r.StartedAt.Before(to) {
			continue
		}
		if !seen[def.ProjectID] {
			seen[def.ProjectID] = true
			out = append(out, def.ProjectID)
		}
	}
	return out, nil
}

var _ = metrics.New // keep the metrics import anchored (Loop wiring uses it)
