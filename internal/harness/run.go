// The W11 harness run loop (§7.5): bundle → §7.3 start callback →
// tunnel WSS → session container (prompt via stdin AND SOLTI_PROMPT,
// stdout → live viewer + chat.jsonl v2) → heartbeat/logs callbacks →
// solti:dispatch handling → finish callback + workspace/chat.jsonl
// sync → exit.

package harness

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// tunables (test seams / documented defaults).
const (
	// HeartbeatInterval feeds §7.3 liveness + §8 idle-kill viewer mirrors.
	HeartbeatInterval = 20 * time.Second
	// TranscriptSyncInterval bounds mid-run chat.jsonl lag (v3 contract:
	// periodic sync while running).
	TranscriptSyncInterval = 30 * time.Second
	// DispatchWait bounds how long a cron-linked session waits for the
	// §9.1 solti:dispatch frame before spawning (the gateway delivers it
	// on worker attach; boot races get this grace window).
	DispatchWait = 90 * time.Second
	// LogFlushInterval batches stderr/log callback lines.
	LogFlushInterval = 2 * time.Second
)

// transcriptFileName is the local chat.jsonl name inside the workspace.
const transcriptFileName = "chat.jsonl"

// UsageReport is the cumulative §7.5 usage snapshot the harness posts
// via the §7.3 metrics channel on each turn boundary (W12 §9.4: budget
// enforcement consumes it AT turn boundaries — never mid-turn).
type UsageReport struct {
	Kind           string `json:"kind"` // "usage"
	Input          int64  `json:"input"`
	Output         int64  `json:"output"`
	CacheRead      int64  `json:"cache_read"`
	CacheWrite     int64  `json:"cache_write"`
	TotalTokens    int64  `json:"total_tokens"`
	Provenance     string `json:"provenance"` // measured | estimated (§7.5, mandatory)
	TurnsCompleted int    `json:"turns_completed"`
}

// usageReporter accumulates per-message §7.5 usage events into the
// cumulative snapshot and reports it on turn boundaries. Provenance is
// "measured" only when EVERY counted usage event was measured; any
// estimate degrades the whole snapshot to "estimated" (honesty rule,
// §7.5/§9.4).
type usageReporter struct {
	mu      sync.Mutex
	cb      *Callbacks
	log     *slog.Logger
	report  UsageReport
	counted bool // at least one usage event counted
}

func newUsageReporter(cb *Callbacks, log *slog.Logger) *usageReporter {
	return &usageReporter{cb: cb, log: log}
}

// observe folds parser events into the cumulative snapshot (usage from
// message events; turn_end bumps the completed-turn counter).
func (u *usageReporter) observe(events []AgentEvent) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, ev := range events {
		u.foldUsage(ev.Usage)
		if ev.Kind == "turn_end" {
			u.report.TurnsCompleted++
		}
	}
}

// observeMessageUsage folds one tier-2 host-reported per-message usage
// (§7.5 shape) into the cumulative snapshot — the same aggregation the
// tier 0/1 parser path uses, so §9.4 budgets behave identically.
func (u *usageReporter) observeMessageUsage(usage *Usage) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.foldUsage(usage)
}

// observeTurnCompleted bumps the completed-turn counter for a tier-2
// turn boundary signalled by the host's usage frame (scope "turn").
func (u *usageReporter) observeTurnCompleted() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.report.TurnsCompleted++
}

// foldUsage is the shared aggregation core (caller holds mu).
func (u *usageReporter) foldUsage(usage *Usage) {
	if usage == nil {
		return
	}
	u.report.Input += usage.Input
	u.report.Output += usage.Output
	u.report.CacheRead += usage.CacheRead
	u.report.CacheWrite += usage.CacheWrite
	if usage.TotalTokens == 0 {
		u.report.TotalTokens += usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
	} else {
		u.report.TotalTokens += usage.TotalTokens
	}
	if usage.Provenance != ProvenanceMeasured {
		u.report.Provenance = ProvenanceEstimated
	} else if !u.counted {
		u.report.Provenance = ProvenanceMeasured
	}
	u.counted = true
}

// snapshot returns the current cumulative report (zero-usage runs are
// reported with estimated provenance — a turn boundary with no usage
// data still bounds spend at zero measured tokens).
func (u *usageReporter) snapshot() UsageReport {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := u.report
	out.Kind = "usage"
	if out.Provenance == "" {
		out.Provenance = ProvenanceEstimated
	}
	return out
}

// reportBoundary posts the cumulative snapshot in the background (a
// slow API must never stall stdout processing; turn boundaries are
// rare and single-flight is enough).
func (u *usageReporter) reportBoundary(ctx context.Context) {
	snap := u.snapshot()
	go func() {
		if err := u.cb.Metrics(context.WithoutCancel(ctx), snap); err != nil {
			u.log.Debug("usage boundary report failed", "err", err)
		}
	}()
}

// reportFinal posts the cumulative snapshot synchronously (best-effort)
// as the run's last turn boundary, before the finish callback.
func (u *usageReporter) reportFinal(ctx context.Context) {
	if err := u.cb.Metrics(ctx, u.snapshot()); err != nil {
		u.log.Debug("usage final report failed", "err", err)
	}
}

// Options configures one harness run.
type Options struct {
	BundlePath string // default /run/solti/bootstrap-bundle.json
	APIURL     string // SOLTI_API_URL (§7.2 payload; callbacks + artifact presigns)
	Workspace  string // local workspace dir mounted into the container
	// TunnelURLOverride replaces bundle.tunnel.ws_url (tests).
	TunnelURLOverride string
	// ContainerName seeds the docker --name (default solti-<session>).
	ContainerName string
	// SessionID identifies the room/tunnel subject when the caller
	// already knows it (tests); otherwise the container name seeds it.
	SessionID string
	// Log receives structured harness events.
	Log *slog.Logger
}

// Run executes one full harness lifecycle. It returns the session exit
// state ("completed"/"failed"); the process exit code mirrors it.
func Run(ctx context.Context, opts Options) (string, error) {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	bundlePath := opts.BundlePath
	if bundlePath == "" {
		bundlePath = BundlePath
	}
	workspace := opts.Workspace
	if workspace == "" {
		workspace = "/run/solti/workspace"
	}

	bundle, err := LoadBundle(bundlePath)
	if err != nil {
		return "failed", err
	}
	spec, err := bundle.SessionSpec()
	if err != nil {
		return "failed", err
	}
	if opts.APIURL == "" {
		opts.APIURL = os.Getenv("SOLTI_API_URL")
	}
	if opts.APIURL == "" {
		return "failed", fmt.Errorf("harness: SOLTI_API_URL is required (§7.2 payload) for /internal/vm callbacks")
	}
	cb := NewCallbacks(opts.APIURL, bundle.CallbackToken, log)
	arts := NewArtifacts(cb, bundle.ArtifactsPrefix)

	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return "failed", fmt.Errorf("harness: workspace dir: %w", err)
	}

	// §7.1: booting → running (viewers unknown at boot; the gateway
	// corrects via control frames and the heartbeat mirrors it).
	if err := cb.Start(ctx, 0); err != nil {
		log.Warn("vm/start callback failed", "err", err)
	}

	sessionID := opts.SessionID
	if sessionID == "" {
		sessionID = opts.ContainerName
	}

	// Tunnel (non-fatal: callbacks alone keep the worker plane alive).
	var tunnel *Tunnel
	if bundle.Tunnel.JoinToken != "" {
		url := bundle.Tunnel.WSURL
		if opts.TunnelURLOverride != "" {
			url = opts.TunnelURLOverride
		}
		if url == "" && opts.APIURL != "" {
			url = TunnelURL(opts.APIURL)
		}
		if url != "" {
			tunnel = DialTunnel(ctx, url, bundle.Tunnel.JoinToken, log)
		}
	}

	// Restore the prior workspace (§7.1 volume persistence).
	if bundle.WorkspaceGet != "" {
		if data, err := GetObject(ctx, bundle.WorkspaceGet); err != nil {
			log.Warn("workspace restore failed", "err", err)
		} else if len(data) > 0 {
			if err := workspaceUntar(workspace, data); err != nil {
				log.Warn("workspace restore extract failed", "err", err)
			} else {
				log.Info("workspace restored", "bytes", len(data))
			}
		}
	}

	// chat.jsonl v2 (single writer).
	tf, err := os.Create(filepath.Join(workspace, transcriptFileName))
	if err != nil {
		return "failed", fmt.Errorf("harness: transcript open: %w", err)
	}
	defer tf.Close()
	tr := NewTranscript(tf)

	// Tier 2 (§7.5 interactive): template opted in via `tier:
	// "interactive"` → the harness steps down from stdio driving for
	// the whole run and routes the chat contract end-to-end (detection
	// trigger 1; trigger 2 — the runtime session.state frame — arms the
	// auto step-down below).
	if Tier2Requested(spec) {
		return RunTier2(ctx, opts, spec, tier2Resources{
			Bundle: bundle, CB: cb, Tunnel: tunnel, Transcript: tr,
			TF: tf, Workspace: workspace, Arts: arts,
		}, log)
	}

	// Preset + invocation (§6.3 override wins; presets need 0 config).
	preset := DetectPreset(spec.Image, spec.Entrypoint)
	invocation := BuildInvocation(preset, spec)

	// Prompt: bundle prompt, or the §9.1 dispatch for cron-linked
	// sessions (the bundle strips the prompt at spawn; §9.1).
	prompt := spec.Prompt
	if prompt == "" && spec.CronLinked {
		prompt = waitDispatchPrompt(ctx, tunnel, DispatchWait, log)
		if prompt == "" {
			const reason = "cron dispatch never arrived"
			log.Warn(reason)
			_ = cb.Finish(context.Background(), "failed", reason)
			return "failed", fmt.Errorf("harness: %s", reason)
		}
	}
	if prompt == "" {
		const reason = "session has no prompt (template.prompt empty and no dispatch)"
		_ = cb.Finish(context.Background(), "failed", reason)
		return "failed", fmt.Errorf("harness: %s", reason)
	}

	// seq 1: the user line.
	if _, err := tr.Append("user", []Block{TextBlock(prompt)}, nil); err != nil {
		log.Warn("transcript append failed", "err", err)
	}

	// Spawn the session container.
	name := opts.ContainerName
	if name == "" {
		name = "solti-" + shortID(sessionID)
	}
	cfg := ContainerConfig{
		Name:         name,
		Image:        spec.Image,
		Entrypoint:   invocation.Entrypoint,
		Args:         invocation.Args,
		Env:          containerEnv(spec, prompt),
		WorkspaceDir: workspace,
	}
	DockerLogin(ctx, bundle.Registry(), log)
	log.Info("starting session container", "image", cfg.Image, "preset", preset, "print_mode", invocation.PrintMode)

	// Parse stdout → transcript + relay raw lines to live viewers.
	var pendingMu sync.Mutex // guards parser event handling + uploads
	parser := NewParser(preset, prompt)
	// W12 (§7.5/§9.4): cumulative usage reported on turn boundaries.
	usage := newUsageReporter(cb, log)
	// Turn state mirrors into §7.3 heartbeats (§8 idle-kill): true from
	// spawn in tier 0/1 (one long turn); the tier-2 tap corrects it from
	// host session.state frames after an auto step-down.
	var turnRunning atomic.Bool
	turnRunning.Store(true)
	// Tier-2 auto step-down (§7.5 detection trigger 2): the FIRST
	// session.state frame from the container process flips the loop
	// into tier-2 frame routing. Until then (and for plain tier 0/1)
	// the parser owns stdout.
	var stepDown *tier2Tap // guarded by pendingMu; nil = tier 0/1 mode
	var stdinTimer *time.Timer
	var container *Container // set by StartContainer below (onLine closes over it)
	flush := func(events []AgentEvent) {
		applyEvents(ctx, tr, arts, log, events)
		usage.observe(events)
		for _, ev := range events {
			if ev.Kind == "turn_end" {
				usage.reportBoundary(ctx)
			}
		}
	}
	onLine := func(line string) {
		tunnelSend(tunnel, line)
		pendingMu.Lock()
		defer pendingMu.Unlock()
		if stepDown != nil {
			stepDown.OnHostLine(line)
			return
		}
		if isSessionStateFrame(line) {
			log.Info("tier-2 session.state frame detected; stepping down from stdio driving (auto)")
			if stdinTimer != nil {
				stdinTimer.Stop()
			}
			stepDown = newTier2Tap(tr, arts, usage, tunnel, &turnRunning, workspace, filepath.Join(workspace, transcriptFileName), spec.Model, log)
			if container != nil {
				stepDown.setHost(container.Stdin())
			}
			stepDown.OnHostLine(line)
			return
		}
		flush(parser.Feed(line))
	}

	container, spawnErr := startContainerFn(ctx, cfg, log, onLine)
	exitState, exitErr := "completed", ""
	if spawnErr != nil {
		exitState, exitErr = "failed", spawnErr.Error()
		log.Error("container spawn failed", "err", spawnErr)
	} else {
		// Prompt delivery: stdin AND env (§7.5).
		if _, err := fmt.Fprintf(container.Stdin(), "%s\n", prompt); err != nil {
			log.Warn("stdin prompt write failed", "err", err)
		}
		if invocation.PrintMode {
			// Print-mode stdin close, deferred by the tier-2 detection
			// window so an auto-mode container that self-upgrades keeps
			// a usable stdin (§7.5; tier 0/1 agents already have the
			// prompt bytes — the delayed EOF only postpones their start
			// by ≤ Tier2DetectWindow).
			timer := time.AfterFunc(Tier2DetectWindow, func() {
				pendingMu.Lock()
				stepped := stepDown != nil
				pendingMu.Unlock()
				if !stepped {
					if err := container.CloseStdin(); err != nil {
						log.Warn("stdin close failed", "err", err)
					}
				}
			})
			pendingMu.Lock()
			stdinTimer = timer
			pendingMu.Unlock()
		}
		// Background pumps: heartbeats, transcript sync, log batching,
		// tunnel event loop (dispatch → stdin or queued).
		hbCtx, hbCancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		logs := newLogBatcher(cb, log)
		wg.Add(3)
		go pumpHeartbeats(hbCtx, cb, tunnel, &turnRunning, log, &wg)
		go pumpTranscriptSync(hbCtx, cb, tf, bundle.ChatLogPut, log, &wg)
		go pumpLogs(hbCtx, logs, LogFlushInterval, &wg)
		go pumpTunnelEvents(hbCtx, tunnel, container, tr, logs, &pendingMu, &stepDown)

		waitErr := container.Wait()
		turnRunning.Store(false)
		hbCancel()
		wg.Wait()
		logs.Flush()
		pendingMu.Lock()
		stepped := stepDown != nil
		pendingMu.Unlock()
		if !stepped {
			// Tier 0/1 only: flush the parser's tail. After a tier-2
			// step-down the host owns finalization — parser-tail flush
			// would duplicate pre-detection noise as a transcript line.
			flush(parser.Finalize())
		}
		usage.reportFinal(ctx)

		switch {
		case waitErr != nil:
			exitErr = "container exit: " + waitErr.Error()
			if tail := strings.TrimSpace(container.StderrTail()); tail != "" {
				// Real docker CLI diagnostics beat a bare exit code
				// (live e2e finding: exit 125 with no visible cause).
				exitErr += "; stderr tail: " + tail
			}
			exitState = "failed"
		case ctx.Err() != nil:
			container.Kill(context.Background())
			exitState, exitErr = "failed", "session timeout"
		}
	}

	// Final transcript line cap + sync (§7.1: terminal states trigger
	// workspace sync — chat.jsonl + volume — before the row closes).
	finishErr := cb.Finish(context.Background(), exitState, exitErr)
	if finishErr != nil {
		log.Warn("vm/finish callback failed", "err", finishErr)
	}
	syncWorkspace(ctx, cb, bundle, tf, workspace, log)
	if tunnel != nil {
		tunnel.Close()
	}
	if exitErr != "" {
		return exitState, fmt.Errorf("harness: %s", exitErr)
	}
	return exitState, nil
}

// applyEvents turns parser events into transcript lines (images first
// uploaded via the §7.5 artifact channel).
func applyEvents(ctx context.Context, tr *Transcript, arts *Artifacts, log *slog.Logger, events []AgentEvent) {
	for _, ev := range events {
		switch ev.Kind {
		case "delta", "tool":
			// Live visibility rides the raw stdout relay; deltas/tool
			// events are ephemeral (§7.5: tool executions are never
			// persisted to chat.jsonl).
		case "message_end":
			blocks := make([]Block, 0, len(ev.Blocks))
			for _, pb := range ev.Blocks {
				if len(pb.Data) == 0 {
					blocks = append(blocks, pb.Block)
					continue
				}
				name := pb.Block.Name
				if name == "" {
					name = "image" + extForMime(pb.Block.Mime)
				}
				ref, err := arts.Upload(ctx, name, pb.Block.Mime, pb.Data)
				if err != nil {
					log.Warn("artifact upload failed; substituting text placeholder", "err", err)
					blocks = append(blocks, TextBlock("[image omitted: upload failed]"))
					continue
				}
				pb.Block.Ref = ref
				blocks = append(blocks, pb.Block)
			}
			if len(blocks) == 0 {
				continue
			}
			if _, err := tr.Append(ev.Role, blocks, ev.Usage); err != nil {
				log.Warn("transcript append failed", "err", err)
			}
		case "turn_end":
			// Turn boundary: heartbeat mirrors turn_running=false on its
			// next tick; the W12 usageReporter posts the cumulative §7.5
			// usage snapshot here (the scheduler enforces budget_usd at
			// these boundaries only — never mid-turn, §9.4).
		}
	}
}

// waitDispatchPrompt blocks for the §9.1 dispatch frame (cron-linked
// sessions) up to wait. Frames seen during the wait are logged (dispatch
// debugging: a silent wait otherwise hides path-vs-consumer bugs).
func waitDispatchPrompt(ctx context.Context, tunnel *Tunnel, wait time.Duration, log *slog.Logger) string {
	if tunnel == nil {
		return ""
	}
	deadline := time.After(wait)
	seen := 0
	log.Info("dispatch wait started", "wait", wait.String())
	for {
		select {
		case <-ctx.Done():
			log.Warn("dispatch wait aborted by context", "frames_seen", seen)
			return ""
		case <-deadline:
			log.Warn("dispatch wait expired", "frames_seen", seen)
			return ""
		case ev, ok := <-tunnel.Events():
			if !ok {
				log.Warn("dispatch wait ended: tunnel events closed", "frames_seen", seen)
				return ""
			}
			seen++
			log.Info("dispatch wait frame", "kind", ev.Kind)
			if ev.Kind == "dispatch" && ev.Prompt != "" {
				log.Info("dispatch received", "frames_seen", seen)
				return ev.Prompt
			}
		}
	}
}

// containerEnv assembles the container env: template env + SOLTI_PROMPT.
func containerEnv(spec SessionSpec, prompt string) []string {
	env := make([]string, 0, len(spec.Env)+1)
	for k, v := range spec.Env {
		if k == "" || strings.ContainsAny(k, " \t=") {
			continue // never inject a malformed env key
		}
		env = append(env, k+"="+v)
	}
	env = append(env, "SOLTI_PROMPT="+prompt)
	return env
}

// tunnelSend relays one raw stdout line to live viewers.
func tunnelSend(t *Tunnel, line string) {
	if t == nil {
		return
	}
	t.SendText([]byte(line))
}

// pumpHeartbeats mirrors tunnel viewer presence + turn state (§7.3 →
// §8 idle-kill) every HeartbeatInterval until ctx is done.
func pumpHeartbeats(ctx context.Context, cb *Callbacks, tunnel *Tunnel, turnRunning *atomic.Bool, log *slog.Logger, wg *sync.WaitGroup) {
	defer wg.Done()
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		viewers := 0
		if tunnel != nil {
			viewers = int(tunnel.Viewers())
		}
		if err := cb.Heartbeat(ctx, viewers, turnRunning.Load()); err != nil {
			log.Debug("heartbeat failed", "err", err)
		}
	}
}

// pumpTranscriptSync uploads chat.jsonl periodically mid-run (§7.1
// durability: volume reads may lag ≤ sync window while running).
func pumpTranscriptSync(ctx context.Context, cb *Callbacks, tf *os.File, chatLogPut string, log *slog.Logger, wg *sync.WaitGroup) {
	defer wg.Done()
	if chatLogPut == "" {
		return
	}
	ticker := time.NewTicker(TranscriptSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncTranscript(ctx, cb, tf, chatLogPut, log)
		}
	}
}

// pumpLogs flushes batched stderr/log lines on interval.
func pumpLogs(ctx context.Context, logs *logBatcher, interval time.Duration, wg *sync.WaitGroup) {
	defer wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			logs.Flush()
			return
		case <-ticker.C:
			logs.Flush()
		}
	}
}

// pumpTunnelEvents consumes inbound tunnel frames: viewer payloads →
// container stdin (tier-0 chat), solti:dispatch → stdin when open or a
// transcript user line when the run is print-mode (stdin closed). After
// an auto tier-2 step-down (*stepDown non-nil, guarded by pendingMu)
// frames route through the tap instead.
func pumpTunnelEvents(ctx context.Context, tunnel *Tunnel, c *Container, tr *Transcript, logs *logBatcher, pendingMu *sync.Mutex, stepDown **tier2Tap) {
	if tunnel == nil {
		return
	}
	for {
		var ev TunnelEvent
		var ok bool
		select {
		case <-ctx.Done():
			return
		case ev, ok = <-tunnel.Events():
		}
		if !ok {
			return
		}
		switch ev.Kind {
		case "dispatch":
			pendingMu.Lock()
			tap := *stepDown
			pendingMu.Unlock()
			if tap != nil {
				if ev.Prompt != "" {
					tap.Send(ev.Prompt)
					logs.Add("solti:dispatch prompt delivered to tier-2 host (run " + ev.RunID + ")")
				}
				continue
			}
			if c == nil || ev.Prompt == "" {
				continue
			}
			_, _ = fmt.Fprintf(c.Stdin(), "%s\n", ev.Prompt)
			logs.Add("solti:dispatch prompt written to container stdin (run " + ev.RunID + ")")
			if _, err := tr.Append("user", []Block{TextBlock(ev.Prompt)}, nil); err != nil {
				logs.Add("dispatch transcript append failed: " + err.Error())
			}
		case "payload":
			pendingMu.Lock()
			tap := *stepDown
			pendingMu.Unlock()
			if tap != nil {
				tap.RouteViewerPayload(ev.Payload)
				continue
			}
			if c == nil {
				continue
			}
			_, _ = c.Stdin().Write(ev.Payload)
		}
	}
}

// syncWorkspace does the terminal §7.1 sync: final chat.jsonl PUT +
// workspace.tgz PUT (best-effort; failures are logged, not fatal — the
// session row is already tearing_down).
func syncWorkspace(ctx context.Context, cb *Callbacks, b *Bundle, tf *os.File, workspace string, log *slog.Logger) {
	if tf != nil && b.ChatLogPut != "" {
		syncTranscript(ctx, cb, tf, b.ChatLogPut, log)
	}
	if b.WorkspacePut == "" {
		return
	}
	data, err := workspaceTar(workspace)
	if err != nil {
		log.Warn("workspace tar failed", "err", err)
		return
	}
	if err := cb.PutObject(ctx, b.WorkspacePut, data, "application/gzip"); err != nil {
		log.Warn("workspace sync failed", "err", err)
		return
	}
	log.Info("workspace synced", "bytes", len(data))
}

// syncTranscript PUTs the current chat.jsonl bytes.
func syncTranscript(ctx context.Context, cb *Callbacks, tf *os.File, chatLogPut string, log *slog.Logger) {
	if chatLogPut == "" || tf == nil {
		return
	}
	if _, err := tf.Seek(0, io.SeekStart); err != nil {
		log.Warn("transcript seek failed", "err", err)
		return
	}
	data, err := io.ReadAll(tf)
	if err != nil {
		log.Warn("transcript read failed", "err", err)
		return
	}
	if len(data) == 0 {
		return
	}
	if err := cb.PutObject(ctx, chatLogPut, data, "application/jsonl"); err != nil {
		log.Warn("chat.jsonl sync failed", "err", err)
	}
}

// shortID truncates a session id for the container name.
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
