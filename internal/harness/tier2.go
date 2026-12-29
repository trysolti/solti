// Tier-2 interactive chat loop (solti-oss §7.5 contract ladder tier 2):
// the harness steps down from stdio driving and becomes the transport +
// transcript plane for an in-container Solti chat host. The host (a
// sibling process INSIDE the session container, shipped in the
// reference agent image) owns the agent adapters (pi / Claude Code /
// codex); the harness keeps every VM-plane duty — §7.2 callbacks,
// §7.3 tunnel client, heartbeats, workspace + chat.jsonl sync, teardown
// supervision — and additionally:
//
//   - routes viewer records end-to-end (send → host, deltas/completed →
//     viewers) over the SAME tunnel payload frames,
//   - stays the single chat.jsonl writer: message.completed records are
//     authoritative and become the next transcript line with the
//     harness-assigned seq (the host never persists),
//   - serves sync {fromSeq} replays from the local transcript,
//   - mirrors host turnState into the heartbeat (§8 idle-kill
//     suppression during turns, §9.1) and folds host usage into the
//     §9.4 turn-boundary budget reports exactly as tier 0/1 does.
//
// Detection (one documented path, two triggers): template
// `tier: "interactive"` switches before spawn (the harness sets
// SOLTI_TIER2=1 in the container env and keeps stdin open); otherwise
// the FIRST session.state frame from the container process flips the
// running tier 0/1 loop into tier-2 frame routing (auto step-down).

package harness

import (
	"bufio"
	"context"
	"encoding/json"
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

// Tier2DetectWindow bounds the auto-mode stdin hold: the print-mode
// stdin close is deferred this long so a container that self-upgrades
// (first session.state frame) keeps a usable stdin for viewer sends.
// Tier 0/1 agents already received the prompt bytes; the deferred EOF
// only postpones their processing start by at most this window.
const Tier2DetectWindow = 1500 * time.Millisecond

// Tier2HostInvocation is the reference agent image's tier-2 host
// (deploy/agent-image/host); the documented default invocation when a
// tier=interactive session omits entrypoint and uses the reference
// image (or any solti-* variant).
var Tier2HostInvocation = []string{"node", "/opt/solti/host/host.mjs"}

// Tier values for the template `tier` field (§6.2/§7.5).
const (
	TierAuto        = "auto"        // default: tier 0/1 stdio, tier-2 auto step-down armed
	TierInteractive = "interactive" // tier-2 from spawn: SOLTI_TIER2=1, stdin stays open
)

// stageRefPrefix marks tier-2 host blocks whose Ref names a
// workspace-relative staged file (the container cannot presign
// uploads; the harness uploads staged files via the §7.5 artifact
// channel and rewrites the ref to the object key).
const stageRefPrefix = "stage:"

// usage frame scope values.
const (
	usageScopeTurn       = "turn"
	usageScopeCumulative = "cumulative"
)

// Tier2Requested reports whether the template opts into tier 2 before
// spawn. Empty/unknown values mean auto (tier 0/1 semantics).
func Tier2Requested(spec SessionSpec) bool {
	return strings.ToLower(strings.TrimSpace(spec.Tier)) == TierInteractive
}

// BuildTier2Invocation composes the tier-2 container command: a §6.3
// entrypoint override wins verbatim (the image owns its host); the
// reference agent image defaults to the shipped host; any other image
// keeps its own ENTRYPOINT (its convention must react to
// SOLTI_TIER2=1 — documented in the interactive-sessions docs page).
func BuildTier2Invocation(preset string, spec SessionSpec) Invocation {
	if len(spec.Entrypoint) > 0 {
		return Invocation{Entrypoint: spec.Entrypoint, Args: spec.Args, PrintMode: false}
	}
	if preset == PresetPi {
		// Reference image (or solti-* variant): the shipped tier-2 host.
		return Invocation{Entrypoint: Tier2HostInvocation, Args: spec.Args, PrintMode: false}
	}
	return Invocation{Entrypoint: nil, Args: spec.Args, PrintMode: false}
}

// tier2Tap routes one direction of the tier-2 stream per side:
//   - OnHostLine (host stdout → viewer relay + transcript + usage),
//   - RouteViewerPayload (viewer tunnel frames → host stdin or sync
//     replay),
//   - Send (persist user line + echo accepted + forward to host).
//
// All operations share one mutex so transcript seq assignment and
// viewer frame order stay consistent (single-writer invariant).
type tier2Tap struct {
	tr          *Transcript
	arts        *Artifacts
	usage       *usageReporter
	tunnel      *Tunnel
	turnRun     *atomic.Bool
	log         *slog.Logger
	workspace   string
	chatLogPath string
	model       string

	// toHost forwards one record to the host stdin; replaced by the
	// real writer after spawn (nil-safe no-op before).
	toHost func(v any)

	mu            sync.Mutex
	deltaSeq      int64 // advisory seq stamped on the open message's deltas
	deltaSeqSet   bool
	prevTurnState string
	uploaded      map[string]string // staged ref → object key (idempotent rewrite)
}

func newTier2Tap(tr *Transcript, arts *Artifacts, usage *usageReporter, tunnel *Tunnel, turnRun *atomic.Bool, workspace string, chatLogPath, model string, log *slog.Logger) *tier2Tap {
	return &tier2Tap{
		tr: tr, arts: arts, usage: usage, tunnel: tunnel, turnRun: turnRun,
		log: log, workspace: workspace, chatLogPath: chatLogPath, model: model,
		toHost:   func(any) {},
		uploaded: map[string]string{},
	}
}

// setHost wires the host stdin writer (called once after spawn).
func (t *tier2Tap) setHost(w io.Writer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.toHost = func(v any) {
		_, _ = fmt.Fprintf(w, "%s\n", mustJSON(v))
	}
}

// relay pushes one frame to every live viewer (single worker tunnel →
// the gateway room broadcast).
func (t *tier2Tap) relay(payload []byte) {
	tunnelSend(t.tunnel, string(payload))
}

// Send persists one user message (seq = chat.jsonl line), echoes
// message.accepted to viewers, optimistically suppresses idle-kill
// (§9.1: a forwarded send starts a turn; the host's session.state
// corrects the flag), and hands the record to the host.
func (t *tier2Tap) Send(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		t.relay(buildError("empty_send", "text must be non-empty"))
		return
	}
	t.mu.Lock()
	seq, err := t.tr.Append("user", []Block{TextBlock(text)}, nil)
	if err != nil {
		t.log.Warn("tier-2 user line append failed", "err", err)
		t.relay(buildError("transcript_write_failed", "chat.jsonl append failed"))
		t.mu.Unlock()
		return
	}
	t.turnRun.Store(true)
	t.relay(marshalFrame(frameAccepted{Type: RecAccepted, Seq: seq}))
	t.mu.Unlock()
	t.toHost(map[string]any{"type": RecSend, "text": text})
}

// RouteViewerPayload handles one viewer payload frame. send → Send;
// sync → replay from the local transcript + fresh session.state;
// ping → pong; everything else → forwarded verbatim (forward-compat:
// unknown records are the host's to interpret).
func (t *tier2Tap) RouteViewerPayload(payload []byte) {
	rec := parseViewerRecord(payload)
	if rec == nil {
		// Non-JSON viewer payload (tier-0 style raw stdin): forward
		// verbatim — the host contract says ignore non-record lines.
		t.mu.Lock()
		t.toHost(json.RawMessage(payload))
		t.mu.Unlock()
		return
	}
	switch rec.Type {
	case RecSend:
		t.Send(rec.Text)
	case RecSync:
		t.mu.Lock()
		for _, line := range transcriptReplay(t.chatLogPath, rec.FromSeq) {
			t.relay(buildCompleted(line.Seq, line.Role, line.Content.Blocks, line.Usage))
		}
		t.relay(buildSessionState(hostState{Model: t.model}))
		t.mu.Unlock()
	case RecPing:
		t.relay(marshalFrame(map[string]string{"type": RecPong}))
	default:
		t.mu.Lock()
		t.toHost(json.RawMessage(payload))
		t.mu.Unlock()
	}
}

// OnHostLine consumes one host stdout line (JSONL record or stray
// noise). This is the ONLY path that persists transcript lines in
// tier-2 mode.
func (t *tier2Tap) OnHostLine(line string) {
	rec := parseHostRecord(line)
	if rec == nil {
		// Not a chat record: relay raw (viewer parity with the tier
		// 0/1 stdout stream) — a well-behaved host emits records only.
		t.relay([]byte(line))
		return
	}
	switch rec.Type {
	case RecSessionState:
		st := hostState{}
		if rec.State != nil {
			st = *rec.State
		}
		if st.TurnState != "" {
			t.mu.Lock()
			was := t.prevTurnState
			t.prevTurnState = st.TurnState
			t.mu.Unlock()
			t.turnRun.Store(st.TurnState == "turn_running")
			// turn_running → idle is the tier-2 turn boundary (§9.1):
			// count the turn and post the cumulative §9.4 snapshot.
			if was == "turn_running" && st.TurnState != "turn_running" {
				t.usage.observeTurnCompleted()
				t.usage.reportBoundary(context.Background())
			}
		}
		t.mu.Lock()
		t.relay(buildSessionState(st))
		t.mu.Unlock()
	case RecDelta:
		t.mu.Lock()
		if !t.deltaSeqSet {
			t.deltaSeq = t.tr.Seq() + 1 // advisory: the likely next line
			t.deltaSeqSet = true
		}
		t.relay(marshalFrame(frameDelta{Type: RecDelta, Seq: t.deltaSeq, Delta: rec.Delta}))
		t.mu.Unlock()
	case RecCompleted:
		blocks := t.materializeBlocks(rec.Content)
		var usage *Usage
		if rec.Usage != nil {
			usage = normalizeUsage(rec.Usage)
		}
		t.mu.Lock()
		seq, err := t.tr.Append(rec.Role, blocks, usage)
		if err != nil {
			t.log.Warn("tier-2 transcript append failed", "err", err)
			t.relay(buildError("transcript_write_failed", "chat.jsonl append failed"))
			t.mu.Unlock()
			return
		}
		t.deltaSeqSet = false
		t.relay(buildCompleted(seq, rec.Role, blocks, usage))
		t.mu.Unlock()
		if rec.Role == "assistant" {
			t.usage.observeMessageUsage(usage)
		}
	case RecToolUpdate:
		t.mu.Lock()
		t.relay(marshalFrame(frameToolUpdate{Type: RecToolUpdate, Seq: rec.Seq, Tool: rec.Tool, Phase: rec.Phase, Summary: rec.Summary}))
		t.mu.Unlock()
	case RecUsage:
		// Turn-boundary usage snapshot from the host; folds into the
		// cumulative §9.4 report exactly like parser usage. Scope
		// "turn" also closes the turn (hosts that signal boundaries
		// via usage instead of session.state).
		t.usage.observeMessageUsage(hostUsageFrameToUsage(rec))
		if rec.Scope == usageScopeTurn {
			t.usage.observeTurnCompleted()
			t.usage.reportBoundary(context.Background())
		}
	case RecError:
		t.mu.Lock()
		t.relay(buildError(rec.Err.Code, rec.Err.Message))
		t.mu.Unlock()
	case RecPong, RecAccepted:
		t.mu.Lock()
		t.relay(rec.Raw)
		t.mu.Unlock()
	}
}

// materializeBlocks uploads staged image/file blocks (stage: refs into
// the workspace) via the §7.5 artifact channel and returns the
// persisted blocks (object-key refs, never inline base64 — §7.5).
func (t *tier2Tap) materializeBlocks(content *hostContent) []Block {
	if content == nil || len(content.Blocks) == 0 {
		return []Block{}
	}
	out := make([]Block, 0, len(content.Blocks))
	for _, b := range content.Blocks {
		if (b.Type != "image" && b.Type != "file") || !strings.HasPrefix(b.Ref, stageRefPrefix) {
			out = append(out, b)
			continue
		}
		if key, ok := t.uploaded[b.Ref]; ok {
			b.Ref = key
			out = append(out, b)
			continue
		}
		rel := strings.TrimPrefix(b.Ref, stageRefPrefix)
		data, err := os.ReadFile(filepath.Join(t.workspace, filepath.FromSlash(rel)))
		if err != nil {
			t.log.Warn("staged artifact missing; substituting placeholder", "ref", b.Ref, "err", err)
			out = append(out, TextBlock("[attachment omitted: "+rel+" not found]"))
			continue
		}
		ref, err := t.arts.Upload(context.Background(), filepath.Base(rel), b.Mime, data)
		if err != nil {
			t.log.Warn("artifact upload failed; substituting text placeholder", "err", err)
			out = append(out, TextBlock("[image omitted: upload failed]"))
			continue
		}
		t.uploaded[b.Ref] = ref
		b.Ref = ref
		out = append(out, b)
	}
	return out
}

// normalizeUsage clamps a host-reported usage to the §7.5 shape
// (totalTokens derived when the host omitted it; hosts report measured
// usage — the harness never invents estimates for tier-2 records).
func normalizeUsage(u *Usage) *Usage {
	if u == nil {
		return nil
	}
	out := *u
	if out.Provenance != ProvenanceMeasured && out.Provenance != ProvenanceEstimated {
		out.Provenance = ProvenanceMeasured
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.Input + out.Output + out.CacheRead + out.CacheWrite + out.Reasoning
	}
	return &out
}

// hostUsageFrameToUsage converts a usage record into the §7.5 shape.
func hostUsageFrameToUsage(rec *hostRecord) *Usage {
	if rec == nil || rec.Usage == nil {
		return nil
	}
	return normalizeUsage(rec.Usage)
}

// transcriptReplay reads the local chat.jsonl (the harness's own
// writer output — seq == line number) and returns finalized lines with
// seq > fromSeq, in order. A torn trailing line is skipped.
func transcriptReplay(path string, fromSeq int64) []Line {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Line
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var line Line
		if err := json.Unmarshal([]byte(raw), &line); err != nil || line.Seq <= fromSeq {
			continue
		}
		if line.Content.Blocks == nil {
			line.Content.Blocks = []Block{}
		}
		out = append(out, line)
	}
	return out
}

// tier2Resources bundles what Run already built and RunTier2 reuses.
type tier2Resources struct {
	Bundle     *Bundle
	CB         *Callbacks
	Tunnel     *Tunnel
	Transcript *Transcript
	TF         *os.File // chat.jsonl handle (periodic + final sync)
	Workspace  string
	Arts       *Artifacts
}

// RunTier2 executes the tier-2 harness lifecycle. It shares the tier
// 0/1 skeleton's worker plane (bundle, callbacks, tunnel, workspace,
// transcript, sync) and swaps the driving layer for record routing.
func RunTier2(ctx context.Context, opts Options, spec SessionSpec, res tier2Resources, log *slog.Logger) (string, error) {
	preset := DetectPreset(spec.Image, spec.Entrypoint)
	invocation := BuildTier2Invocation(preset, spec)

	turnRunning := atomic.Bool{}
	usage := newUsageReporter(res.CB, log)
	chatLogPath := filepath.Join(res.Workspace, transcriptFileName)
	tap := newTier2Tap(res.Transcript, res.Arts, usage, res.Tunnel, &turnRunning, res.Workspace, chatLogPath, spec.Model, log)

	// The initial prompt (§6.2 keeps prompt required) rides the chat
	// contract as the first send; cron-linked sessions (§9.1) get
	// theirs via solti:dispatch, forwarded the same way afterwards.
	prompt := spec.Prompt

	name := opts.ContainerName
	if name == "" {
		name = "solti-" + shortID(sessionIDOr(opts))
	}
	cfg := ContainerConfig{
		Name:         name,
		Image:        spec.Image,
		Entrypoint:   invocation.Entrypoint,
		Args:         invocation.Args,
		Env:          tier2ContainerEnv(spec, prompt),
		WorkspaceDir: res.Workspace,
	}
	DockerLogin(ctx, res.Bundle.Registry(), log)
	log.Info("starting tier-2 session container", "image", cfg.Image, "preset", preset, "host", strings.Join(invocation.Entrypoint, " "))

	onLine := tap.OnHostLine
	container, spawnErr := startContainerFn(ctx, cfg, log, onLine)
	exitState, exitErr := "completed", ""
	if spawnErr != nil {
		exitState, exitErr = "failed", spawnErr.Error()
		log.Error("tier-2 container spawn failed", "err", spawnErr)
	} else {
		tap.setHost(container.Stdin())
		if prompt != "" {
			tap.Send(prompt)
		}

		hbCtx, hbCancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		logs := newLogBatcher(res.CB, log)
		wg.Add(3)
		go pumpHeartbeats(hbCtx, res.CB, res.Tunnel, &turnRunning, log, &wg)
		go pumpTranscriptSync(hbCtx, res.CB, res.TF, res.Bundle.ChatLogPut, log, &wg)
		go pumpLogs(hbCtx, logs, LogFlushInterval, &wg)
		go pumpTier2TunnelEvents(hbCtx, res.Tunnel, tap, logs, log)

		waitErr := container.Wait()
		turnRunning.Store(false)
		hbCancel()
		wg.Wait()
		logs.Flush()
		usage.reportFinal(ctx)

		switch {
		case waitErr != nil:
			exitState, exitErr = "failed", "container exit: "+waitErr.Error()
		case ctx.Err() != nil:
			container.Kill(context.Background())
			exitState, exitErr = "failed", "session timeout"
		}
	}

	finishErr := res.CB.Finish(context.Background(), exitState, exitErr)
	if finishErr != nil {
		log.Warn("vm/finish callback failed", "err", finishErr)
	}
	syncWorkspace(ctx, res.CB, res.Bundle, res.TF, res.Workspace, log)
	if res.Tunnel != nil {
		res.Tunnel.Close()
	}
	if exitErr != "" {
		return exitState, fmt.Errorf("harness: %s", exitErr)
	}
	return exitState, nil
}

// pumpTier2TunnelEvents routes inbound tunnel frames in tier-2 mode:
// solti:dispatch → Send (§9.1 cron prompt auto-dispatch), viewer
// payloads → record routing.
func pumpTier2TunnelEvents(ctx context.Context, tunnel *Tunnel, tap *tier2Tap, logs *logBatcher, log *slog.Logger) {
	if tunnel == nil || tap == nil {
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
			if ev.Prompt == "" {
				continue
			}
			tap.Send(ev.Prompt)
			logs.Add("solti:dispatch prompt delivered to tier-2 host (run " + ev.RunID + ")")
		case "payload":
			tap.RouteViewerPayload(ev.Payload)
		}
	}
}

// tier2ContainerEnv assembles the container env for tier-2 runs: the
// SOLTI_TIER2 convention (the image entrypoint starts its chat host),
// the model scope, template env, and the initial prompt (§7.5).
func tier2ContainerEnv(spec SessionSpec, prompt string) []string {
	env := make([]string, 0, len(spec.Env)+4)
	for k, v := range spec.Env {
		if k == "" || strings.ContainsAny(k, " \t=") {
			continue
		}
		env = append(env, k+"="+v)
	}
	env = append(env, "SOLTI_TIER2=1")
	if spec.Model != "" {
		model := spec.Model
		if spec.ModelProvider != "" {
			model = spec.ModelProvider + "/" + spec.Model
		}
		env = append(env, "SOLTI_SESSION_MODEL="+model)
	}
	env = append(env, "SOLTI_PROMPT="+prompt)
	return env
}

// sessionIDOr mirrors Run's session-id fallback (container name seeds
// the room subject when the caller did not pass SessionID).
func sessionIDOr(opts Options) string {
	if opts.SessionID != "" {
		return opts.SessionID
	}
	return opts.ContainerName
}
