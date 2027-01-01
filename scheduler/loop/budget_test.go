package loop

// W12 budget guardrail tests (§9.4, G-BUDGET): the precheck gate, the
// monthly cap, the consecutive-failure auto-disable, the per-run
// turn-boundary budget stop (never mid-turn), and the §9.4 cost
// math/breakdown.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/trysolti/solti/internal/cost"
	"github.com/trysolti/solti/internal/provider/compute"
)

// --- §9.4 cost math ---

func TestRunCostBreakdownMath(t *testing.T) {
	store := newMemStore()
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Cost = cost.NewEstimator("bundled") // real §11 model price table
	now := time.Now()
	sess := SessionRow{
		ID: "sess-cost", ProjectID: "p", State: StateRunning,
		Template:     json.RawMessage(`{"prompt":"p","model_provider":"anthropic","model":"claude-sonnet-4-5"}`),
		CostEstimate: json.RawMessage(`{"usd_per_hour":0.02,"source":"bundled"}`),
		Usage:        json.RawMessage(`{"input":1000000,"output":500000,"cache_read":0,"cache_write":0,"total_tokens":1500000,"provenance":"measured","turns_completed":2}`),
		StartedAt:    ptrTime(now.Add(-2 * time.Hour)),
	}
	got := l.estimateRunCost(context.Background(), sess, 2*time.Hour)
	// VM: 2h × $0.02 = 0.04; tokens: 1M×3/1M + 0.5M×15/1M = 10.5 (real table).
	if got.VMUSD < 0.0399 || got.VMUSD > 0.0401 {
		t.Fatalf("vm_usd = %v, want 0.04", got.VMUSD)
	}
	if got.TokensUSD < 10.49 || got.TokensUSD > 10.51 {
		t.Fatalf("tokens_usd = %v, want 10.5", got.TokensUSD)
	}
	if got.TotalUSD != got.VMUSD+got.TokensUSD {
		t.Fatalf("total mismatch: %+v", got)
	}
	if got.TokensProvenance != "measured" {
		t.Fatalf("provenance = %q, want measured (estimation honesty)", got.TokensProvenance)
	}
	if !got.TokensMatched {
		t.Fatal("known model must be matched")
	}

	// No usage → tokens zero, provenance "none".
	noUsage := l.estimateRunCost(context.Background(), SessionRow{
		Template: json.RawMessage(`{}`), CostEstimate: json.RawMessage(`{"usd_per_hour":0.02}`),
	}, time.Hour)
	if noUsage.TokensUSD != 0 || noUsage.TokensProvenance != "none" {
		t.Fatalf("no-usage breakdown = %+v", noUsage)
	}
}

// --- per-run budget_usd at turn boundaries (§9.4, G-BUDGET) ---

func budgetSession(state string, usage string) SessionRow {
	return SessionRow{
		ID: "sess-budget-1", ProjectID: "p", State: state,
		Template:     json.RawMessage(`{"prompt":"p","budget_usd":0.05,"model_provider":"openai","model":"gpt-4o"}`),
		CostEstimate: json.RawMessage(`{"usd_per_hour":0.02,"source":"bundled"}`),
		Usage:        json.RawMessage(usage),
		StartedAt:    ptrTime(time.Now().Add(-2 * time.Hour)),
	}
}

func TestBudgetExceededStopsAtTurnBoundary(t *testing.T) {
	// 2h × 0.02 = 0.04 VM + 1.5M tokens ≈ 14 → far over the 0.05 cap.
	store := newMemStore(budgetSession(StateRunning,
		`{"input":1000000,"output":500000,"total_tokens":1500000,"provenance":"measured","turns_completed":2}`))
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))

	l.SupervisePass(context.Background())

	got, _ := store.Get(context.Background(), "sess-budget-1")
	if got.State != StateTearingDown {
		t.Fatalf("state = %q, want tearing_down (turn-boundary stop, §9.4)", got.State)
	}
	if got.Error == nil || *got.Error != ReasonBudgetExceeded {
		t.Fatalf("error = %v, want %q", got.Error, ReasonBudgetExceeded)
	}
	if !contains(store.eventKinds("sess-budget-1"), ReasonBudgetExceeded) {
		t.Fatalf("events = %v, want budget_exceeded with cost breakdown", store.eventKinds("sess-budget-1"))
	}
	// The post-turn teardown path completes it as FAILED (exitReason
	// budget_exceeded), not completed.
	l.SupervisePass(context.Background())
	got, _ = store.Get(context.Background(), "sess-budget-1")
	if got.State != StateFailed {
		t.Fatalf("state = %q, want failed (§9.4: exitState failed)", got.State)
	}
}

func TestMidTurnSessionNeverKilled(t *testing.T) {
	// turn_running + far over budget: enforcement waits for the turn to
	// end (§9.4: never mid-turn).
	store := newMemStore(budgetSession(StateTurnRunning,
		`{"input":50000000,"output":50000000,"total_tokens":100000000,"provenance":"measured"}`))
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))

	l.SupervisePass(context.Background())

	got, _ := store.Get(context.Background(), "sess-budget-1")
	if got.State != StateTurnRunning {
		t.Fatalf("state = %q, want turn_running preserved (never mid-turn)", got.State)
	}
	if contains(store.eventKinds("sess-budget-1"), ReasonBudgetExceeded) {
		t.Fatal("mid-turn budget event emitted")
	}
}

func TestBudgetCheckedAtSpawn(t *testing.T) {
	// A booting session already over budget fails before any turn runs
	// (§9.4 "checked at spawn": refuse to provision when already over).
	store := newMemStore(SessionRow{
		ID: "sess-spawn", ProjectID: "p", State: StateBooting,
		Template:     json.RawMessage(`{"prompt":"p","budget_usd":0.001}`),
		CostEstimate: json.RawMessage(`{"usd_per_hour":0.02}`),
		DispatchedAt: ptrTime(time.Now().Add(-10 * time.Minute)), // 600s × 0.02/h > 0.001
	})
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.SupervisePass(context.Background())
	got, _ := store.Get(context.Background(), "sess-spawn")
	if got.State != StateFailed || got.Error == nil || *got.Error != ReasonBudgetExceeded {
		t.Fatalf("state = %q err = %v, want failed/budget_exceeded", got.State, got.Error)
	}
}

func TestUnderBudgetSessionUntouched(t *testing.T) {
	store := newMemStore(budgetSession(StateRunning,
		`{"input":100,"output":100,"total_tokens":200,"provenance":"measured"}`))
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.SupervisePass(context.Background())
	got, _ := store.Get(context.Background(), "sess-budget-1")
	if got.State != StateRunning {
		t.Fatalf("state = %q, want running (under budget)", got.State)
	}
}

func TestNoBudgetTemplateSkipsGuardrail(t *testing.T) {
	sess := budgetSession(StateRunning, `{"input":50000000,"total_tokens":50000000,"provenance":"estimated"}`)
	sess.Template = json.RawMessage(`{"prompt":"p"}`) // no budget_usd
	store := newMemStore(sess)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.SupervisePass(context.Background())
	got, _ := store.Get(context.Background(), "sess-budget-1")
	if got.State != StateRunning {
		t.Fatalf("state = %q, want running (no budget configured)", got.State)
	}
}

// --- §9.4 precheck gate ---

func TestPrecheckGateGating(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantRun bool
	}{
		{"2xx with body proceeds", http.StatusOK, "ok", true},
		{"2xx empty body blocks", http.StatusOK, "", false},
		{"500 blocks", http.StatusInternalServerError, "boom", false},
		{"404 blocks", http.StatusNotFound, "nope", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("precheck method = %s, want GET", r.Method)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			def := dueCronDef("forbid", "ephemeral")
			def.PrecheckURL = srv.URL
			store := newMemStore()
			registerDef(store, def)
			l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))

			l.CronPass(context.Background())

			store.mu.Lock()
			spawned, skipped := 0, 0
			for _, r := range store.cronRuns {
				if r.State == "skipped" {
					skipped++
				} else {
					spawned++
				}
			}
			store.mu.Unlock()
			if tc.wantRun && spawned != 1 {
				t.Fatalf("spawned = %d, want 1 (precheck passed)", spawned)
			}
			if !tc.wantRun && (spawned != 0 || skipped != 1) {
				t.Fatalf("spawned = %d skipped = %d, want 0/1 (precheck blocked)", spawned, skipped)
			}
			stored := defPtr(store, def.ID)
			if !tc.wantRun {
				if stored.SkippedCount != 1 {
					t.Fatalf("skipped_count = %d, want 1", stored.SkippedCount)
				}
				store.mu.Lock()
				reasons := map[string]bool{}
				for id, reason := range store.skipReasons {
					reasons[reason] = true
					_ = id
				}
				store.mu.Unlock()
				if !reasons["precheck"] {
					t.Fatalf("skip reasons = %v, want precheck", reasons)
				}
			}
		})
	}
}

func TestPrecheckUnreachableBlocks(t *testing.T) {
	def := dueCronDef("forbid", "ephemeral")
	// Port 1 is closed in test sandboxes; connection refused = blocked.
	def.PrecheckURL = "http://127.0.0.1:1/precheck"
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.CronPass(context.Background())
	store.mu.Lock()
	spawned := len(store.cronRuns) - len(store.skipReasons)
	store.mu.Unlock()
	if spawned != 0 {
		t.Fatalf("spawned = %d, want 0 (unreachable precheck blocks)", spawned)
	}
}

// --- §9.4 monthly cap ---

func monthlyCronDef(t *testing.T, capUSD float64) CronDefRow {
	t.Helper()
	def := dueCronDef("forbid", "ephemeral")
	def.MonthlyBudgetUSD = capUSD
	def.Template = json.RawMessage(`{"prompt":"p","model_provider":"openai","model":"gpt-4o"}`)
	return def
}

func TestMonthlyCapSkipsTickWhenOver(t *testing.T) {
	def := monthlyCronDef(t, 0.01)
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))

	// A completed run from this month whose VM estimate alone exceeds
	// the cap (1h × 0.02 = 0.02 > 0.01).
	now := time.Now()
	past := SessionRow{
		ID: "sess-past", ProjectID: "p", State: StateCompleted,
		Template:     def.Template,
		CostEstimate: json.RawMessage(`{"usd_per_hour":0.02}`),
		StartedAt:    ptrTime(now.Add(-2 * time.Hour)), FinishedAt: ptrTime(now.Add(-time.Hour)),
	}
	store.mu.Lock()
	store.sessions["sess-past"] = past
	runAt := now.Add(-90 * time.Minute)
	store.cronRuns["crun-past"] = &CronRunRow{ID: "crun-past", CronSessionID: def.ID, AgentSessionID: "sess-past", Trigger: "scheduled", State: StateCompleted, StartedAt: &runAt}
	store.cronRunOrder = append(store.cronRunOrder, "crun-past")
	store.mu.Unlock()

	l.CronPass(context.Background())

	// The past run seeded above is not a spawn of this tick: count the
	// delta.
	store.mu.Lock()
	spawned, skipped := 0, 0
	reasons := map[string]int{}
	for id, r := range store.cronRuns {
		if r.State == "skipped" {
			skipped++
			reasons[store.skipReasons[id]]++
		} else if id != "crun-past" {
			spawned++
		}
	}
	store.mu.Unlock()
	if spawned != 0 || skipped != 1 || reasons["budget"] != 1 {
		t.Fatalf("spawned=%d skipped=%d reasons=%v, want 0/1/budget", spawned, skipped, reasons)
	}
	if defPtr(store, def.ID).SkippedCount != 1 {
		t.Fatalf("skipped_count = %d, want 1", defPtr(store, def.ID).SkippedCount)
	}
}

func TestMonthlyCapUnderBudgetSpawns(t *testing.T) {
	def := monthlyCronDef(t, 100.0)
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.CronPass(context.Background())
	store.mu.Lock()
	spawned := len(store.cronRuns) - len(store.skipReasons)
	store.mu.Unlock()
	if spawned != 1 {
		t.Fatalf("spawned = %d, want 1 (under the monthly cap)", spawned)
	}
}

func TestMonthToDateExcludesPreviousMonth(t *testing.T) {
	def := monthlyCronDef(t, 100.0)
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))

	now := time.Now().UTC()
	monthStart := cost.MonthStartUTC(now)
	lastMonth := monthStart.Add(-time.Hour)
	thisMonth := now.Add(-time.Minute) // always inside the current month and in the past
	if thisMonth.Before(monthStart.Add(time.Minute)) {
		// Running within ~2 min of the month boundary — pin the sample to
		// just inside the new month instead of just before now.
		thisMonth = monthStart.Add(time.Second)
	}
	if !lastMonth.Before(thisMonth) {
		t.Skip("date arithmetic degenerate around month boundaries")
	}
	mk := func(id string, at time.Time) {
		sess := SessionRow{
			ID: id, ProjectID: "p", State: StateCompleted,
			Template:     def.Template,
			CostEstimate: json.RawMessage(`{"usd_per_hour":0.02}`),
			StartedAt:    ptrTime(at), FinishedAt: ptrTime(at.Add(time.Hour)),
		}
		store.mu.Lock()
		store.sessions[id] = sess
		started := at
		store.cronRuns["crun-"+id] = &CronRunRow{ID: "crun-" + id, CronSessionID: def.ID, AgentSessionID: id, Trigger: "scheduled", State: StateCompleted, StartedAt: &started}
		store.cronRunOrder = append(store.cronRunOrder, "crun-"+id)
		store.mu.Unlock()
	}
	mk("sess-old", lastMonth)
	mk("sess-new", thisMonth)

	from := cost.MonthStartUTC(now)
	rows, err := store.MonthToDateSpend(context.Background(), def.ID, from, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("MonthToDateSpend error = %v", err)
	}
	if len(rows) != 1 || rows[0].CostEstimate == nil {
		t.Fatalf("rows = %+v, want only this month's run with its cost inputs", rows)
	}
	spend, err := l.monthToDateSpend(context.Background(), def)
	if err != nil {
		t.Fatalf("monthToDateSpend error = %v", err)
	}
	if spend < 0.019 || spend > 0.021 {
		t.Fatalf("month-to-date spend = %v, want one 1h×0.02 run", spend)
	}
}

// --- §9.4 disable_after_failures ---

func TestDisableAfterConsecutiveFailures(t *testing.T) {
	type sink struct {
		mu     sync.Mutex
		bodies []map[string]any
	}
	captured := &sink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev map[string]any
		_ = json.Unmarshal(body, &ev)
		captured.mu.Lock()
		captured.bodies = append(captured.bodies, ev)
		captured.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sealer := mustTestSealer(t)
	def := monthlyCronDef(t, 0)
	def.DisableAfterFailures = 2
	def = defWithWebhook(def, srv.URL, []byte("disable-secret-0123456789abcdef"), sealer)
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.Sealer = sealer

	// Failure #1: spawns, fails → streak 1, still enabled.
	l.CronPass(context.Background())
	_, sessID := spawnedRun(t, store)
	l.failSession(context.Background(), mustSession(t, store, sessID), "agent crashed")
	if d := defPtr(store, def.ID); d.FailureStreak != 1 || !d.Enabled {
		t.Fatalf("after failure 1: streak=%d enabled=%v", d.FailureStreak, d.Enabled)
	}

	// Failure #2: streak 2 → auto-disable + cron_disabled_failures event.
	defPtr(store, def.ID).NextRunAt = time.Now().Add(-time.Second)
	l.CronPass(context.Background())
	_, sessID = spawnedRun(t, store)
	l.failSession(context.Background(), mustSession(t, store, sessID), "agent crashed again")

	stored := defPtr(store, def.ID)
	if stored.Enabled {
		t.Fatal("definition still enabled after 2 consecutive failures")
	}
	if stored.FailureStreak != 2 {
		t.Fatalf("failure_streak = %d, want 2", stored.FailureStreak)
	}

	// A success resets the streak (before/after disable semantics).
	stored.Enabled = true
	stored.FailureStreak = 1
	if _, disabled, _ := store.RecordCronRunOutcome(context.Background(), def.ID, false); disabled {
		t.Fatal("success must not disable")
	}
	if d := defPtr(store, def.ID); d.FailureStreak != 0 {
		t.Fatalf("failure_streak = %d after success, want 0", d.FailureStreak)
	}

	// The cron_disabled_failures policy event was delivered (alongside
	// the two failed-run webhooks — scan, don't take the last).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		captured.mu.Lock()
		events := []string{}
		for _, ev := range captured.bodies {
			events = append(events, ev["event"].(string))
		}
		captured.mu.Unlock()
		for _, kind := range events {
			if kind == "cron_disabled_failures" {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("cron_disabled_failures webhook not delivered")
}

// Skip rows don't count toward the streak (no spawn, no outcome).
func TestSkippedTickRunRowHasNoSession(t *testing.T) {
	def := dueCronDef("forbid", "ephemeral")
	def.PrecheckURL = "http://127.0.0.1:1/precheck" // unreachable → skip
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.CronPass(context.Background())

	store.mu.Lock()
	var skippedRun *CronRunRow
	for _, r := range store.cronRuns {
		if r.State == "skipped" {
			skippedRun = r
		}
	}
	store.mu.Unlock()
	if skippedRun == nil || skippedRun.AgentSessionID != "" {
		t.Fatalf("skipped run row = %+v, want state=skipped with no linked session", skippedRun)
	}
	if store.skipReasons[skippedRun.ID] != "precheck" {
		t.Fatalf("skip_reason = %q, want precheck", store.skipReasons[skippedRun.ID])
	}
	if d := defPtr(store, def.ID); d.FailureStreak != 0 {
		t.Fatalf("failure_streak = %d, want 0 (skips are not failures — no run outcome recorded)", d.FailureStreak)
	}
}

// The budget-exceeded run webhook carries exitReason + the §9.4 cost
// breakdown.
func TestBudgetExceededWebhookPayload(t *testing.T) {
	type capture struct {
		mu   sync.Mutex
		body []byte
	}
	captured := &capture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.mu.Lock()
		captured.body = body
		captured.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sealer := mustTestSealer(t)
	def := defWithWebhook(monthlyCronDef(t, 0), srv.URL, []byte("budget-webhook-secret-0123"), sealer)
	store := newMemStore()
	registerDef(store, def)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.Sealer = sealer

	l.CronPass(context.Background())
	_, sessID := spawnedRun(t, store)
	sess := mustSession(t, store, sessID)
	sess.Usage = json.RawMessage(`{"input":1000000,"output":0,"total_tokens":1000000,"provenance":"measured","turns_completed":1}`)
	sess.State = StateTearingDown
	sessErr := ReasonBudgetExceeded
	sess.Error = &sessErr
	l.completeTeardown(context.Background(), sess, StateFailed)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		captured.mu.Lock()
		body := captured.body
		captured.mu.Unlock()
		if len(body) > 0 {
			var ev map[string]any
			if err := json.Unmarshal(body, &ev); err != nil {
				t.Fatalf("webhook body: %v", err)
			}
			if ev["event"] != "failed" || ev["exitState"] != StateFailed {
				t.Fatalf("payload = %v", ev)
			}
			if ev["exitReason"] != ReasonBudgetExceeded {
				t.Fatalf("exitReason = %v, want budget_exceeded (§9.4)", ev["exitReason"])
			}
			costMap, ok := ev["cost"].(map[string]any)
			if !ok {
				t.Fatalf("cost breakdown missing: %v", ev)
			}
			for _, key := range []string{"vm_usd", "tokens_usd", "total_usd"} {
				if _, present := costMap[key]; !present {
					t.Fatalf("cost.%s missing: %v", key, costMap)
				}
			}
			if costMap["tokens_usd"].(float64) <= 0 {
				t.Fatalf("tokens_usd = %v, want > 0", costMap["tokens_usd"])
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("budget webhook not delivered")
}

// token pricing flows through the estimator into the budget decision.
func TestBudgetUsesTokenCostFromEstimator(t *testing.T) {
	// $1 per 1M tokens (fake estimator): 1M tokens + ~0 VM → over a
	// $0.50 budget from tokens alone; 100k tokens stays under.
	over := budgetSession(StateRunning, `{"input":1000000,"total_tokens":1000000,"provenance":"measured"}`)
	over.Template = json.RawMessage(`{"prompt":"p","budget_usd":0.5}`)
	store := newMemStore(over)
	l := newCronTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.SupervisePass(context.Background())
	got, _ := store.Get(context.Background(), "sess-budget-1")
	if got.State != StateTearingDown {
		t.Fatalf("state = %q, want tearing_down (token cost over budget)", got.State)
	}

	under := budgetSession(StateRunning, `{"input":100000,"total_tokens":100000,"provenance":"measured"}`)
	under.ID = "sess-budget-2"
	under.Template = json.RawMessage(`{"prompt":"p","budget_usd":0.5}`)
	store2 := newMemStore(under)
	l2 := newCronTestLoop(store2, compute.NewFakeProvider(compute.GCP))
	l2.SupervisePass(context.Background())
	got2, _ := store2.Get(context.Background(), "sess-budget-2")
	if got2.State != StateRunning {
		t.Fatalf("state = %q, want running (token cost under budget)", got2.State)
	}
}

var _ = cost.Estimate{} // keep the §11 import anchored
