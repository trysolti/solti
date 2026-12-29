package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/solti-oss/solti/internal/cost"
	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/notify"
	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/router"
	"github.com/solti-oss/solti/internal/provider/storage"
	"github.com/solti-oss/solti/internal/provider/userdata"
	"github.com/solti-oss/solti/internal/redisx"
	"github.com/solti-oss/solti/internal/secretsbox"
	"github.com/solti-oss/solti/internal/vmtoken"
)

// Tunables (§8).
const (
	// DefaultTick is the SOLTI_SCHEDULER_TICK default.
	DefaultTick = 5 * time.Second
	// IdleKillAfter is the 15-minute no-viewer idle kill (§8).
	IdleKillAfter = 15 * time.Minute
	// ReapEvery is the orphan reaper cadence (§8: hourly).
	ReapEvery = time.Hour
	// ProvisionTimeout bounds a provisioning attempt before failure.
	ProvisionTimeout = 5 * time.Minute
	// ClaimBatchSize bounds the per-tick claim.
	ClaimBatchSize = 10
	// DefaultVMFamily is the default VMSize family when the template
	// carries no vm hint (documented interpretation: §6.2's template
	// shape has no mandatory size field).
	DefaultVMFamily = "e2-small"

	// ProvisionLockTTL bounds the §8 provision lock (`lock:provision:{id}`);
	// a crashed replica's lease expires and the supervise path recovers.
	ProvisionLockTTL = ProvisionTimeout + time.Minute
	// TeardownLockTTL bounds the §8 teardown lock (`lock:teardown:{id}`).
	TeardownLockTTL = 5 * time.Minute
	// ProvisionCooldown is the §8 per-session cooldown after a provision
	// attempt (prevents provision/teardown thrash on the same session).
	ProvisionCooldown = time.Minute
	// SizeCooldown is the §8 per-VM-size cooldown (prevents a burst of
	// same-size provisions from thrashing the provider).
	SizeCooldown = 10 * time.Second
)

// Loop drives the §8 tick loop for a single cloud.
type Loop struct {
	Store   Store
	Compute compute.ComputeProvider
	Router  router.PlacementRouter
	Tokens  *vmtoken.Store
	Baker   compute.ImageBaker // stock-image resolution (§7.4); nil = baked only
	Cost    costEstimator
	Metrics *metrics.Set
	Log     *slog.Logger
	// Coord is the optional §8 Redis coordination layer (locks +
	// cooldowns; nil = single-replica in-process behavior).
	Coord *redisx.Coordination

	// Storage is the §3.3 StorageProvider (§7.1 terminal-state workspace
	// sync + §9.1 workspace volumes; nil = no object sync, volume rows
	// still track runs).
	Storage storage.StorageProvider
	// Sealer unseals §9.2 webhook secrets at fire time (§12). nil =
	// webhook delivery is skipped with a warning.
	Sealer *secretsbox.Sealer
	// WebhookBackoffs overrides the §9.1 retry ladder (tests); nil =
	// 1s/10s/60s.
	WebhookBackoffs []time.Duration

	// W14 run digests (§9.5): Notifier carries the RESOLVED notification
	// channels (nil = notifications disabled); DigestEnabled/DigestHour
	// drive the daily project digest; DashboardBaseURL is the optional
	// public dashboard origin for message links. *notify.Channels is
	// the production implementation.
	Notifier         digestNotifier
	DigestEnabled    bool
	DigestHour       int
	DashboardBaseURL string

	// Cooldown knobs (tests may shorten); zero values fall back to the
	// §8 defaults.
	ProvisionCooldown time.Duration
	SizeCooldown      time.Duration

	// Cloud/region/disk/image come from the §3.1 deployment config.
	Cloud       string
	Region      string
	ProjectID   string
	DiskGB      int
	ImageMode   string // baked | stock
	ImageFamily string
	// APIURL is the SOLTI_API_URL baked into the §7.2 user-data payload.
	APIURL string

	// Tick cadence + clock seams (tests).
	Tick time.Duration
	Now  func() time.Time
}

// costEstimator is the §11 seam (internal/cost.Estimator satisfies it):
// VM hourly estimates plus W12 token pricing for budget enforcement.
type costEstimator interface {
	EstimateFor(ctx context.Context, provider compute.ProviderName, family string, spot bool) (cost.Estimate, error)
	CostForTokens(ctx context.Context, provider, model string, usage cost.TokenUsage) (cost.TokenCost, error)
}

// digestNotifier is the §9.5 notification seam (*notify.Channels is
// the production implementation; tests record).
type digestNotifier interface {
	Enabled() bool
	Send(ctx context.Context, m notify.Message) []error
}

// runCost is the §9.4 estimated cost breakdown — the currency of the
// budget guardrails: VM elapsed time × estimate + token cost from the
// model price table. Every figure is an ESTIMATE except the token
// counts, whose provenance travels alongside.
type runCost struct {
	VMUSD            float64 `json:"vm_usd"`
	TokensUSD        float64 `json:"tokens_usd"`
	TotalUSD         float64 `json:"total_usd"`
	TokensProvenance string  `json:"tokens_provenance,omitempty"` // measured | estimated | none (§7.5)
	TokensMatched    bool    `json:"tokens_price_matched"`        // false = conservative fallback price
}

// Run executes the tick loop until ctx is canceled: provision →
// supervise → cron → teardown/idle-kill passes each tick, the orphan
// reaper hourly (§8, §9), and the §9.5 digest check hourly.
func (l *Loop) Run(ctx context.Context) error {
	tick := l.Tick
	if tick <= 0 {
		tick = DefaultTick
	}
	reap := time.NewTicker(ReapEvery)
	defer reap.Stop()
	digest := time.NewTicker(DigestCheckEvery)
	defer digest.Stop()
	l.Log.Info("scheduler loop started", "tick", tick.String())
	for {
		l.SupervisePass(ctx)
		l.IdleKillPass(ctx)
		l.ProvisionPass(ctx, ClaimBatchSize)
		l.CronPass(ctx)
		select {
		case <-ctx.Done():
			l.Log.Info("scheduler loop stopped")
			return nil
		case <-time.After(tick):
		case <-reap.C:
			l.ReapPass(ctx)
		case <-digest.C:
			l.DigestPass(ctx)
		}
	}
}

// runPass times a named pass into §12 metrics.
func (l *Loop) runPass(ctx context.Context, name string, body func(context.Context)) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			l.Log.Error("scheduler pass panicked", "pass", name, "panic", r)
		}
		l.Metrics.SchedulerTickHists.WithLabelValues(name).Observe(time.Since(start).Seconds())
	}()
	body(ctx)
	l.Metrics.SchedulerTicks.Inc()
}

// ProvisionPass claims scheduled sessions and provisions their VMs
// (§8): per-session/per-size cooldowns + the provision lock guard the
// non-idempotent kickoff (Coord nil = straight through); router
// decision → vm token mint → user-data payload → ComputeProvider.Provision.
func (l *Loop) ProvisionPass(ctx context.Context, limit int) {
	l.runPass(ctx, "provision", func(ctx context.Context) {
		claimed, err := l.Store.ClaimScheduled(ctx, limit)
		if err != nil {
			l.Log.Error("claim scheduled sessions", "err", err)
			return
		}
		for _, sess := range claimed {
			if !l.provisionCooldownOK(ctx, sess) {
				// §8 anti-thrash: give the session back to the queue;
				// another tick (or replica) picks it up when cool.
				if _, err := l.Store.ReleaseClaim(ctx, sess.ID); err != nil {
					l.Log.Warn("cooldown release failed", "session", sess.ID, "err", err)
				}
				continue
			}
			release, ok := l.Coord.Acquire(ctx, "provision/"+sess.ID, ProvisionLockTTL)
			if !ok {
				// Another replica is provisioning this session.
				if _, err := l.Store.ReleaseClaim(ctx, sess.ID); err != nil {
					l.Log.Warn("lock release failed", "session", sess.ID, "err", err)
				}
				continue
			}
			l.provisionSession(ctx, sess)
			release()
		}
	})
}

// provisionCooldownOK arms the §8 cooldowns: per session, then per
// (VM size, region). false → on cooldown → release the claim.
func (l *Loop) provisionCooldownOK(ctx context.Context, sess SessionRow) bool {
	provCD := l.ProvisionCooldown
	if provCD <= 0 {
		provCD = ProvisionCooldown
	}
	if !l.Coord.Cooldown(ctx, "provision/"+sess.ID, provCD) {
		return false
	}
	sizeCD := l.SizeCooldown
	if sizeCD <= 0 {
		sizeCD = SizeCooldown
	}
	size := sessionSize(sess)
	region := l.Region
	if region == "" {
		region = "default"
	}
	return l.Coord.Cooldown(ctx, fmt.Sprintf("provision/size/%s@%s", size.Family, region), sizeCD)
}

func (l *Loop) provisionSession(ctx context.Context, sess SessionRow) {
	dec, err := l.Router.Pick(ctx, router.PlacementRequest{
		ProjectID: sess.ProjectID,
		Size:      sessionSize(sess),
		Session:   "agent_session",
		Priority:  "cost",
	})
	if err != nil {
		l.failSession(ctx, sess, "routing failed: "+err.Error())
		return
	}
	// §7.2 step 1: mint the single-use token (TTL 15 min) pre-bound to
	// the session; it travels ONLY via the cloud user-data payload.
	clearToken, err := l.Tokens.Mint(ctx, sess.ID, vmtoken.DefaultTTL)
	if err != nil {
		l.failSession(ctx, sess, "vm token mint failed: "+err.Error())
		return
	}
	cloud := l.Cloud
	if cloud == "" {
		cloud = string(dec.Provider)
	}
	payload, shape, err := userdata.Build(cloud, userdata.Payload{
		APIURL:     l.APIURL,
		VMToken:    clearToken,
		RegionHint: dec.Region,
	})
	if err != nil {
		l.failSession(ctx, sess, "user-data build failed: "+err.Error())
		return
	}
	imageRef, err := l.imageRef(ctx, dec.Region)
	if err != nil {
		l.failSession(ctx, sess, "image resolution failed: "+err.Error())
		return
	}
	spec := compute.VMSpec{
		SessionID: sess.ID,
		Name:      shortSessionName(sess.ID),
		Region:    dec.Region,
		Zone:      dec.Zone,
		Size:      sessionSize(sess),
		Spot:      dec.Spot,
		DiskGB:    l.DiskGB,
		ImageRef:  imageRef,
		UserData:  payload,
		Labels:    sessionLabels(sess, dec.Source),
	}
	provCtx, cancel := context.WithTimeout(ctx, ProvisionTimeout)
	defer cancel()
	ref, err := l.Compute.Provision(provCtx, spec)
	_ = shape
	if err != nil {
		l.failSession(ctx, sess, "provision failed: "+err.Error())
		l.Metrics.VMProvision.WithLabelValues(string(l.Compute.Name()), "error").Inc()
		return
	}
	decNote := dec.Note
	if decNote == nil {
		decNote = json.RawMessage("null")
	}
	vm := VMRefJSON{
		Provider:   string(ref.Provider),
		ProviderID: ref.ProviderID,
		MetadataID: ref.MetadataID,
		Zone:       ref.Zone,
		Region:     ref.Region,
		Spot:       spec.Spot,
		Decision:   decNote,
	}
	if sizeRaw, err := json.Marshal(sessionSize(sess)); err == nil {
		vm.Size = sizeRaw
	}
	if err := l.Store.UpdateVM(ctx, sess.ID, vm); err != nil {
		l.failSession(ctx, sess, "vm record update failed: "+err.Error())
		return
	}
	// §11: estimated cloud cost attached to the session row.
	if l.Cost != nil {
		est, err := l.Cost.EstimateFor(ctx, compute.ProviderName(cloud), sessionSize(sess).Family, spec.Spot)
		if err == nil {
			raw, _ := json.Marshal(est)
			_ = l.Store.SetCostEstimate(ctx, sess.ID, raw)
		}
	}
	l.Store.AppendEvent(ctx, sess.ID, "provisioned", map[string]any{
		"provider": vm.Provider, "provider_id": vm.ProviderID,
		"zone": vm.Zone, "region": vm.Region, "spot": vm.Spot,
	})
	l.Metrics.VMProvision.WithLabelValues(string(ref.Provider), "ok").Inc()
	l.Metrics.VMTokensIssued.Inc()
	l.Log.Info("vm provisioned", "session", sess.ID, "provider_id", ref.ProviderID, "zone", ref.Zone)
}

// imageRef resolves the §7.4 image per deployment.vm.image.
func (l *Loop) imageRef(ctx context.Context, region string) (string, error) {
	if l.ImageMode == "baked" && l.ImageFamily != "" && l.ProjectID != "" {
		return fmt.Sprintf("projects/%s/global/images/family/%s", l.ProjectID, l.ImageFamily), nil
	}
	if l.Baker != nil {
		return l.Baker.StockImage(ctx, region)
	}
	return "", fmt.Errorf("stock image resolution requires an ImageBaker")
}

// sessionLabels builds the provider VM labels (§9.1: cron-spawned
// sessions carry the cron_session_id/cron_run_id labels from their
// template linkage marker).
func sessionLabels(sess SessionRow, source string) map[string]string {
	labels := map[string]string{
		"solti_session": sess.ID,
		"solti_source":  source,
	}
	for k, v := range cronVMLabels(sess.Template) {
		labels[k] = v
	}
	return labels
}

// SupervisePass advances in-flight sessions (§8): provisioning → booting
// on provider RUNNING; stalled provisions fail; tearing_down sessions
// get their idempotent teardown and land completed; canceled sessions
// with a VM record get their teardown + sync too (API cancel, cron
// replace/delete land them straight in canceled, §7.1/§9.1).
func (l *Loop) SupervisePass(ctx context.Context) {
	l.runPass(ctx, "supervise", func(ctx context.Context) {
		// Provisioning → booting/failed.
		provisioning, err := l.Store.ByState(ctx, []string{StateProvisioning}, 100)
		if err != nil {
			l.Log.Error("list provisioning sessions", "err", err)
			return
		}
		for _, sess := range provisioning {
			l.superviseProvisioning(ctx, sess)
		}
		// tearing_down → completed/canceled (idempotent teardown, §3.2).
		// Budget-exceeded runs (§9.4: the row carries the budget_exceeded
		// error marker) end FAILED instead.
		tearing, err := l.Store.ByState(ctx, []string{StateTearingDown}, 100)
		if err != nil {
			l.Log.Error("list tearing_down sessions", "err", err)
			return
		}
		for _, sess := range tearing {
			l.completeTeardown(ctx, sess, terminalStateFor(sess))
		}
		// canceled-with-VM cleanup (VM teardown + §7.1 sync; completeTeardown
		// clears the vm column after a confirmed teardown, bounding the scan).
		canceled, err := l.Store.ByState(ctx, []string{StateCanceled}, 100)
		if err != nil {
			l.Log.Error("list canceled sessions", "err", err)
			return
		}
		for _, sess := range canceled {
			if parseVMRef(sess.VM).ProviderID == "" {
				continue
			}
			l.completeTeardown(ctx, sess, terminalStateFor(sess))
		}
		// W12 (§9.4): budget guardrail at TURN BOUNDARIES. running/idle
		// sessions are between turns (turn_running is deliberately
		// excluded — never mid-turn); provisioning/booting sessions get
		// the spawn-side check (§9.4 "checked at spawn").
		guarded, err := l.Store.ByState(ctx, []string{StateRunning, StateIdle, StateProvisioning, StateBooting}, 200)
		if err != nil {
			l.Log.Error("list budget-guarded sessions", "err", err)
			return
		}
		for _, sess := range guarded {
			l.enforceRunBudget(ctx, sess)
		}
	})
}

func (l *Loop) superviseProvisioning(ctx context.Context, sess SessionRow) {
	vm := parseVMRef(sess.VM)
	if vm.ProviderID == "" {
		// No provider record yet — a provision crash between claim and
		// record write; fail the session (the reaper would catch a VM).
		l.failSession(ctx, sess, "provisioning session has no vm record")
		return
	}
	if sess.DispatchedAt != nil && time.Since(*sess.DispatchedAt) > ProvisionTimeout {
		ref := compute.VMRef{Provider: compute.ProviderName(vm.Provider), ProviderID: vm.ProviderID, Zone: vm.Zone, Region: vm.Region}
		_ = l.Compute.Teardown(ctx, ref)
		l.failSession(ctx, sess, "provision timed out")
		return
	}
	state, err := l.Compute.Status(ctx, compute.VMRef{
		Provider: compute.ProviderName(vm.Provider), ProviderID: vm.ProviderID, Zone: vm.Zone, Region: vm.Region,
	})
	if err != nil {
		if errIsNotFound(err) {
			l.failSession(ctx, sess, "provisioned vm vanished (status: not found)")
		}
		return // transient API error; retry next tick
	}
	if state == compute.StateRunning {
		ok, err := l.Store.Transition(ctx, sess.ID, []string{StateProvisioning}, StateBooting, "")
		if err == nil && ok {
			l.Store.AppendEvent(ctx, sess.ID, "vm_running", nil)
			l.Metrics.SessionTransitions.WithLabelValues(StateProvisioning, StateBooting).Inc()
		}
	}
}

// IdleKillPass implements the §8 idle kill: running (never turn_running,
// §9.1) with idle_since older than 15 min → tearing_down. Session
// timeout_seconds expiry lands here too.
func (l *Loop) IdleKillPass(ctx context.Context) {
	l.runPass(ctx, "idle-kill", func(ctx context.Context) {
		active, err := l.Store.ByState(ctx, []string{StateRunning, StateIdle, StateBooting}, 200)
		if err != nil {
			l.Log.Error("list active sessions", "err", err)
			return
		}
		now := l.now()
		for _, sess := range active {
			if sess.IdleSince != nil && now.Sub(*sess.IdleSince) >= IdleKillAfter {
				ok, err := l.Store.Transition(ctx, sess.ID, []string{StateRunning, StateIdle, StateBooting}, StateTearingDown, "")
				if err == nil && ok {
					l.Store.AppendEvent(ctx, sess.ID, "idle_kill", map[string]any{"idle_minutes": now.Sub(*sess.IdleSince).Minutes()})
					l.Metrics.SessionTransitions.WithLabelValues(sess.State, StateTearingDown).Inc()
					l.Log.Info("idle kill", "session", sess.ID)
				}
				continue
			}
			// Session timeout (§9.3 bounds): started + timeout exceeded.
			if sess.StartedAt != nil && sess.TimeoutSeconds > 0 &&
				now.Sub(*sess.StartedAt) > time.Duration(sess.TimeoutSeconds)*time.Second {
				ok, err := l.Store.Transition(ctx, sess.ID, []string{StateRunning, StateIdle, StateBooting, StateTurnRunning}, StateTearingDown, "session timeout")
				if err == nil && ok {
					l.Store.AppendEvent(ctx, sess.ID, "timeout", nil)
					l.Metrics.SessionTransitions.WithLabelValues(sess.State, StateTearingDown).Inc()
				}
			}
		}
	})
}

// ReapPass is the §8 orphan reaper: hourly ListOrphans sweep; VMs whose
// session row is terminal/missing (or points elsewhere) are torn down
// idempotently.
func (l *Loop) ReapPass(ctx context.Context) {
	l.runPass(ctx, "reap", func(ctx context.Context) {
		orphans, err := l.Compute.ListOrphans(ctx, map[string]string{})
		if err != nil {
			l.Log.Error("orphan sweep", "err", err)
			return
		}
		if len(orphans) == 0 {
			return
		}
		ids := make([]string, 0, len(orphans))
		for _, ref := range orphans {
			ids = append(ids, ref.ProviderID)
		}
		rows, err := l.Store.SessionsByVMIDs(ctx, ids)
		if err != nil {
			l.Log.Error("orphan sweep session lookup", "err", err)
			return
		}
		for _, ref := range orphans {
			sess, known := rows[ref.ProviderID]
			if known && !terminal(sess.State) && sess.State != StateTearingDown {
				continue // live session owns this VM
			}
			if err := l.Compute.Teardown(ctx, ref); err != nil {
				l.Log.Warn("orphan teardown failed", "provider_id", ref.ProviderID, "err", err)
				l.Metrics.VMTeardown.WithLabelValues(string(ref.Provider), "error").Inc()
				continue
			}
			l.Metrics.VMTeardown.WithLabelValues(string(ref.Provider), "ok").Inc()
			if known {
				l.Store.AppendEvent(ctx, sess.ID, "orphan_reaped", map[string]any{"provider_id": ref.ProviderID})
			}
			l.Log.Info("orphan reaped", "provider_id", ref.ProviderID)
		}
	})
}

// completeTeardown tears the VM down (idempotent), syncs the workspace
// (§7.1: chat.jsonl + volume — objects were uploaded by the VM via the
// bundle presigned PUTs; teardown finalizes the volume bookkeeping),
// and lands the session in the terminal state (§7.1). The §8 teardown
// lock serializes the teardown across replicas (CAS state guard remains
// the correctness authority). For cron-linked sessions the run row is
// mirrored (§9.2) and the completion webhook fires (§9.1).
func (l *Loop) completeTeardown(ctx context.Context, sess SessionRow, terminalState string) {
	release, ok := l.Coord.Acquire(ctx, "teardown/"+sess.ID, TeardownLockTTL)
	if !ok {
		return // another replica is tearing this session down
	}
	defer release()
	vm := parseVMRef(sess.VM)
	if vm.ProviderID != "" {
		ref := compute.VMRef{Provider: compute.ProviderName(vm.Provider), ProviderID: vm.ProviderID, Zone: vm.Zone, Region: vm.Region}
		if err := l.Compute.Teardown(ctx, ref); err != nil && !errIsNotFound(err) {
			l.Log.Warn("teardown failed; will retry next tick", "session", sess.ID, "err", err)
			l.Metrics.VMTeardown.WithLabelValues(string(ref.Provider), "error").Inc()
			return
		}
		l.Metrics.VMTeardown.WithLabelValues(string(ref.Provider), "ok").Inc()
	}
	// §7.1: workspace sync BEFORE the row closes. Failure keeps the
	// session in tearing_down (or canceled-with-VM) for the next tick.
	if err := l.syncWorkspace(ctx, sess); err != nil {
		l.Log.Warn("workspace sync failed; teardown retries next tick", "session", sess.ID, "err", err)
		return
	}
	ok, err := l.Store.Transition(ctx, sess.ID, []string{StateTearingDown}, terminalState, "")
	if err == nil && ok {
		l.Store.AppendEvent(ctx, sess.ID, "teardown_complete", map[string]any{"terminal": terminalState})
		l.Metrics.SessionTransitions.WithLabelValues(StateTearingDown, terminalState).Inc()
	}
	if vm.ProviderID != "" {
		// The VMRef is preserved in the event payload; clearing the column
		// bounds the canceled-with-VM rescan and unmaps the (gone) VM from
		// the reaper.
		l.Store.AppendEvent(ctx, sess.ID, "vm_record_released", map[string]any{
			"provider": vm.Provider, "provider_id": vm.ProviderID, "zone": vm.Zone,
		})
		if err := l.Store.ClearVM(ctx, sess.ID); err != nil {
			l.Log.Warn("vm record clear failed", "session", sess.ID, "err", err)
		}
	}
	l.finishCronRun(ctx, sess, terminalState)
}

// failSession lands a session in failed with a reason (§7.1).
func (l *Loop) failSession(ctx context.Context, sess SessionRow, reason string) {
	ok, err := l.Store.Transition(ctx, sess.ID, []string{StateScheduled, StateProvisioning, StateBooting, StateRunning, StateIdle}, StateFailed, reason)
	if err == nil && ok {
		l.Store.AppendEvent(ctx, sess.ID, "failed", map[string]any{"reason": reason})
		l.Metrics.SessionTransitions.WithLabelValues(sess.State, StateFailed).Inc()
		l.Log.Warn("session failed", "session", sess.ID, "reason", reason)
		// §9: cron runs mirror the failure and fire the failure webhook
		// (no-op for plain sessions).
		l.finishCronRun(ctx, sess, StateFailed)
	}
}

func (l *Loop) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// enforceRunBudget stops one session whose estimated VM+token spend
// already exceeds the template's budget_usd (§9.4). Boundary states
// (running/idle) land tearing_down — the existing post-turn teardown
// path completes them as failed with exitReason budget_exceeded;
// pre-running states fail directly (nothing to tear down yet).
func (l *Loop) enforceRunBudget(ctx context.Context, sess SessionRow) {
	budget := templateBudgetUSD(sess.Template)
	if budget <= 0 {
		return
	}
	spend := l.estimateRunCost(ctx, sess, l.runElapsed(sess))
	if spend.TotalUSD <= budget {
		return
	}
	payload := map[string]any{
		"budget_usd": budget,
		"cost":       spend,
		"usage":      json.RawMessage(orNullJSON(sess.Usage)),
	}
	switch sess.State {
	case StateRunning, StateIdle:
		ok, err := l.Store.Transition(ctx, sess.ID, []string{StateRunning, StateIdle}, StateTearingDown, ReasonBudgetExceeded)
		if err == nil && ok {
			l.Store.AppendEvent(ctx, sess.ID, ReasonBudgetExceeded, payload)
			l.Metrics.BudgetStops.Inc()
			l.Metrics.SessionTransitions.WithLabelValues(sess.State, StateTearingDown).Inc()
			l.Log.Warn("budget exceeded at turn boundary; tearing down", "session", sess.ID, "budget_usd", budget, "spend_usd", spend.TotalUSD)
		}
	default:
		// provisioning/booting: refuse before the VM does work (§9.4
		// "checked at spawn").
		l.failSession(ctx, sess, ReasonBudgetExceeded)
		l.Store.AppendEvent(ctx, sess.ID, ReasonBudgetExceeded, payload)
		l.Metrics.BudgetStops.Inc()
	}
}

// templateBudgetUSD reads the §6.3 budget_usd from a stored template.
func templateBudgetUSD(template json.RawMessage) float64 {
	var tpl struct {
		BudgetUSD float64 `json:"budget_usd"`
	}
	_ = json.Unmarshal(template, &tpl)
	return tpl.BudgetUSD
}

// templateModel reads the §6.3 model_provider/model pair used for
// token pricing.
func templateModel(template json.RawMessage) (provider, model string) {
	var tpl struct {
		ModelProvider string `json:"model_provider"`
		Model         string `json:"model"`
	}
	_ = json.Unmarshal(template, &tpl)
	return tpl.ModelProvider, tpl.Model
}

// runElapsed is the billed VM time so far (started_at → now; the
// dispatched_at fallback covers sessions stuck pre-start).
func (l *Loop) runElapsed(sess SessionRow) time.Duration {
	start := sess.StartedAt
	if start == nil {
		start = sess.DispatchedAt
	}
	if start == nil {
		return 0
	}
	d := l.now().Sub(*start)
	if d < 0 {
		return 0
	}
	return d
}

// estimateRunCost computes the §9.4 {vm_usd, tokens_usd, total_usd}
// estimate: VM elapsed × the §11 hourly estimate + CostForTokens over
// the reported §7.5 usage. Estimation honesty: provenance + the
// price-table match flag travel with the number.
func (l *Loop) estimateRunCost(ctx context.Context, sess SessionRow, elapsed time.Duration) runCost {
	var est struct {
		USDPerHour float64 `json:"usd_per_hour"`
	}
	_ = json.Unmarshal(sess.CostEstimate, &est)
	out := runCost{VMUSD: est.USDPerHour * elapsed.Hours(), TokensProvenance: "none"}
	var usage sessionUsage
	if l.Cost != nil && len(sess.Usage) > 0 && json.Unmarshal(sess.Usage, &usage) == nil && usage.TotalTokens > 0 {
		provider, model := templateModel(sess.Template)
		tc, err := l.Cost.CostForTokens(ctx, provider, model, cost.TokenUsage{
			Input:      usage.Input,
			Output:     usage.Output,
			CacheRead:  usage.CacheRead,
			CacheWrite: usage.CacheWrite,
		})
		if err == nil {
			out.TokensUSD = tc.Total
			out.TokensMatched = tc.Matched
		}
		out.TokensProvenance = usage.Provenance
	}
	out.TotalUSD = out.VMUSD + out.TokensUSD
	return out
}

// terminalStateFor maps a tearing_down (or canceled-with-VM) session to
// its terminal state: failed when the row carries a failure marker
// (W12 §9.4 budget_exceeded), completed otherwise.
func terminalStateFor(sess SessionRow) string {
	if sess.Error != nil && *sess.Error == ReasonBudgetExceeded {
		return StateFailed
	}
	return StateCompleted
}

// orNullJSON renders empty json as the JSON null literal.
func orNullJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "null"
	}
	return string(raw)
}

// sessionSize derives the VMSize from the template hint (default
// family, DefaultVMFamily).
func sessionSize(sess SessionRow) compute.VMSize {
	var tpl struct {
		VM *struct {
			Family   string `json:"family"`
			GPUType  string `json:"gpu_type"`
			GPUCount int    `json:"gpu_count"`
		} `json:"vm"`
	}
	_ = json.Unmarshal(sess.Template, &tpl)
	family := DefaultVMFamily
	if tpl.VM != nil && tpl.VM.Family != "" {
		family = tpl.VM.Family
	}
	size := compute.VMSize{Family: family}
	if tpl.VM != nil {
		size.GPUType = tpl.VM.GPUType
		size.GPUCount = tpl.VM.GPUCount
	}
	return size
}

func parseVMRef(vm json.RawMessage) VMRefJSON {
	var out VMRefJSON
	if len(vm) > 0 {
		_ = json.Unmarshal(vm, &out)
	}
	return out
}

// errIsNotFound matches compute.ErrVMNotFound (kept as a helper so tests
// can script wrapped errors).
func errIsNotFound(err error) bool {
	return err != nil && errors.Is(err, compute.ErrVMNotFound)
}
