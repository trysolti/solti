// Tier-2 interactive chat tests: the §7.5 record contract end-to-end
// against a fake in-container host (scripted stdout frames + recorded
// stdin records) and a wire-faithful fake gateway — handshake,
// message flow, sync replay, usage/turn-boundary behavior, chat.jsonl
// v2 parity with the tier 0/1 writer, and the auto step-down.
package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeHost is a scripted in-container tier-2 host: the harness writes
// JSONL records to its stdin (drained into InFrames), the test pushes
// host frames through Emit (lines → harness onLine).
type fakeHost struct {
	stdinHostW *os.File // harness writes records here (Container.Stdin)
	stdinHostR *os.File // the test drains records from here
	outW       *os.File // the test writes host frames; the pump feeds onLine
	release    chan struct{}
	released   sync.Once

	inMu      sync.Mutex
	inRecords []json.RawMessage
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	stdinHostR, stdinHostW, err0 := os.Pipe()
	if err0 != nil {
		t.Fatal(err0)
	}
	outR, outW, err1 := os.Pipe()
	if err1 != nil {
		t.Fatal(err1)
	}
	t.Cleanup(func() {
		stdinHostR.Close()
		stdinHostW.Close()
		outR.Close()
		outW.Close()
	})
	h := &fakeHost{stdinHostW: stdinHostW, stdinHostR: stdinHostR, outW: outW, release: make(chan struct{})}
	// Drain harness→host records.
	go func() {
		sc := bufio.NewScanner(h.stdinHostR)
		for sc.Scan() {
			raw := []byte(strings.TrimSpace(sc.Text()))
			if len(raw) == 0 {
				continue
			}
			h.inMu.Lock()
			h.inRecords = append(h.inRecords, raw)
			h.inMu.Unlock()
		}
	}()
	// Pump scripted host frames → onLine (installed by start()).
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			if line := sc.Text(); currentOnLine != nil {
				currentOnLine(line)
			}
		}
	}()
	t.Cleanup(h.Release)
	return h
}

// currentOnLine carries the harness stdout sink to the pump goroutine
// (one fake host per test — fine for these tests).
var currentOnLine func(string)

// Emit pushes one host frame (JSON-marshalable record or raw bytes).
func (h *fakeHost) Emit(v any) {
	raw, ok := v.([]byte)
	if !ok {
		raw = mustJSON(v)
	}
	_, _ = h.outW.Write(append(raw, '\n'))
}

// InFrames returns the records the harness delivered to host stdin.
func (h *fakeHost) InFrames() []json.RawMessage {
	h.inMu.Lock()
	defer h.inMu.Unlock()
	return append([]json.RawMessage{}, h.inRecords...)
}

// Release unblocks the fake container's Wait (run loop exits).
func (h *fakeHost) Release() {
	h.released.Do(func() { close(h.release) })
}

// install swaps the container seam for the fake host runner.
func (h *fakeHost) install(t *testing.T) {
	t.Helper()
	prevOnLine := currentOnLine
	currentOnLine = nil
	prevStart := startContainerFn
	startContainerFn = func(ctx context.Context, cfg ContainerConfig, log *slog.Logger, onLine func(string)) (*Container, error) {
		currentOnLine = onLine
		return &Container{
			name:  cfg.Name,
			stdin: h.stdinHostW,
			waitFn: func() error {
				<-h.release
				return nil
			},
			killFn: func(context.Context) {},
		}, nil
	}
	t.Cleanup(func() {
		startContainerFn = prevStart
		currentOnLine = prevOnLine
	})
}

// newTier2Bundle writes a §7.2 bundle for tier-2 runs.
func newTier2Bundle(t *testing.T, apiURL, wsURL, tier string) string {
	t.Helper()
	bundle := map[string]any{
		"session": map[string]any{
			"prompt":          "start the work",
			"image":           "ghcr.io/solti-oss/agent-image:latest",
			"tier":            tier,
			"model":           "openai/gpt-4.1",
			"timeout_seconds": 120,
		},
		"workspace_put_url": apiURL + "/put/workspace",
		"chat_log_put_url":  apiURL + "/put/chat",
		"artifacts_prefix":  "ws/sess/artifacts",
		"tunnel":            map[string]any{"join_token": "join-tok", "ws_url": wsURL},
		"callback_token":    "cb",
	}
	raw, _ := json.Marshal(bundle)
	path := t.TempDir() + "/bundle.json"
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// viewerDial connects a viewer WS to the fake gateway.
func viewerDial(t *testing.T, gw *fakeGateway) *websocket.Conn {
	t.Helper()
	ws, _, err := (&websocket.Dialer{HandshakeTimeout: 5 * time.Second}).Dial(
		"ws"+strings.TrimPrefix(gw.srv.URL, "http")+"/view", nil)
	if err != nil {
		t.Fatalf("viewer dial: %v", err)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}

func runTier2(t *testing.T, tier string) (*fakeAPI, *fakeGateway, *fakeHost, *websocket.Conn, chan error, string) {
	t.Helper()
	api := newFakeAPI(t)
	gw := newFakeGateway(t)
	host := newFakeHost(t)
	host.install(t)
	// Viewer attaches before the run starts so early frames (the
	// initial prompt echo) are relayed deterministically.
	viewer := viewerDial(t, gw)
	wsURL := "ws" + strings.TrimPrefix(gw.srv.URL, "http") + "/tunnel"
	bundlePath := newTier2Bundle(t, api.srv.URL, wsURL, tier)
	workspace := t.TempDir()

	errCh := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), Options{
			BundlePath: bundlePath,
			APIURL:     api.srv.URL,
			Workspace:  workspace,
			SessionID:  "sess-tier2",
			Log:        slog.New(slog.DiscardHandler),
		})
		errCh <- err
	}()
	// Deterministic start: wait until the fake runner installed the
	// harness stdout sink (Run spawned the container).
	deadline := time.Now().Add(5 * time.Second)
	for currentOnLine == nil {
		if time.Now().After(deadline) {
			t.Fatalf("fake container never spawned")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return api, gw, host, viewer, errCh, workspace
}

// readFrame reads one JSON object frame from the viewer WS.
func readFrame(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	_ = ws.SetReadDeadline(deadline)
	for time.Now().Before(deadline) {
		_, payload, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("viewer read: %v", err)
		}
		var frame map[string]any
		if json.Unmarshal(payload, &frame) == nil {
			return frame
		}
	}
	t.Fatalf("no JSON frame within deadline")
	return nil
}

// waitFrame polls until a frame matching want (subset) arrives.
func waitFrame(t *testing.T, ws *websocket.Conn, want map[string]any) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var got []map[string]any
	for time.Now().Before(deadline) {
		_ = ws.SetReadDeadline(deadline)
		_, payload, err := ws.ReadMessage()
		if err != nil {
			break
		}
		var frame map[string]any
		if json.Unmarshal(payload, &frame) != nil {
			continue
		}
		if matches(frame, want) {
			return frame
		}
		got = append(got, frame)
	}
	t.Fatalf("frame %v never arrived; got %v", want, got)
	return nil
}

func matches(frame, want map[string]any) bool {
	for k, v := range want {
		got, ok := frame[k]
		if !ok {
			return false
		}
		switch wantVal := v.(type) {
		case string:
			s, _ := got.(string)
			if s != wantVal {
				return false
			}
		case float64:
			f, _ := got.(float64)
			if f != wantVal {
				return false
			}
		default:
			if fmt.Sprint(got) != fmt.Sprint(wantVal) {
				return false
			}
		}
	}
	return true
}

// --- the handshake + message flow roundtrip ---

func TestTier2HandshakeMessageFlow(t *testing.T) {
	api, _, host, viewer, errCh, workspace := runTier2(t, TierInteractive)

	// Host handshake: first frame carries protocol_version 2.
	host.Emit(map[string]any{"type": "session.state", "status": "ready", "turnState": "idle", "model": "openai/gpt-4.1"})
	state := waitFrame(t, viewer, map[string]any{"type": RecSessionState})
	if v, _ := state["protocol_version"].(float64); int(v) != ChatProtocolVersion {
		t.Fatalf("protocol_version = %v, want %d", state["protocol_version"], ChatProtocolVersion)
	}
	if v, _ := state["chat_format_version"].(float64); int(v) != FormatVersion {
		t.Fatalf("chat_format_version = %v, want %d", state["chat_format_version"], FormatVersion)
	}

	// Initial prompt rode the chat contract: host stdin got a send.
	deadline := time.Now().Add(5 * time.Second)
	for len(host.InFrames()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("host never received the initial send record")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var send map[string]any
	if err := json.Unmarshal(host.InFrames()[0], &send); err != nil || send["type"] != RecSend || send["text"] != "start the work" {
		t.Fatalf("initial host record = %s", host.InFrames()[0])
	}

	// Viewer message: send → accepted{seq 2} (seq 1 = the initial
	// prompt line; the assistant turn that follows lands as seq 3).
	// The host signals the turn start (turn_running) like real hosts.
	host.Emit(map[string]any{"type": "session.state", "status": "ready", "turnState": "turn_running"})
	if err := viewer.WriteMessage(websocket.TextMessage, mustJSON(map[string]any{"type": "send", "text": "add a test"})); err != nil {
		t.Fatalf("viewer send: %v", err)
	}
	waitFrame(t, viewer, map[string]any{"type": RecAccepted, "seq": float64(2)})

	// Host streams a delta then finalizes; completed carries the
	// authoritative seq + usage.
	host.Emit(map[string]any{"type": "message.delta", "delta": "work"})
	host.Emit(map[string]any{"type": "message.completed", "role": "assistant", "content": map[string]any{
		"blocks": []map[string]any{{"type": "text", "text": "did the work"}},
	}, "usage": map[string]any{"input": 10, "output": 5, "provenance": "measured"}})
	delta := waitFrame(t, viewer, map[string]any{"type": RecDelta})
	if seq, _ := delta["seq"].(float64); int(seq) != 3 {
		t.Fatalf("delta seq = %v, want 3 (the pending assistant line)", delta["seq"])
	}
	completed := waitFrame(t, viewer, map[string]any{"type": RecCompleted, "role": "assistant"})
	if seq, _ := completed["seq"].(float64); int(seq) != 3 {
		t.Fatalf("completed seq = %v, want 3", completed["seq"])
	}

	// Turn state corrected by the host's post-turn session.state.
	host.Emit(map[string]any{"type": "session.state", "status": "ready", "turnState": "idle"})

	// chat.jsonl (the harness's local writer output — the workspace
	// file is the sync source): seq 1 initial prompt, seq 2 viewer
	// send, seq 3 assistant; v2 parity with the tier 0/1 writer
	// (format_version 2, typed blocks). The chat_log_put upload rides
	// the 30s sync interval / terminal sync, so read locally.
	deadline = time.Now().Add(5 * time.Second)
	var lines []Line
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(workspace + "/chat.jsonl"); err == nil {
			lines = chatLines(t, raw)
		}
		if len(lines) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(lines) != 3 {
		t.Fatalf("chat.jsonl has %d lines, want 3: %+v", len(lines), lines)
	}
	if lines[0].Role != "user" || lines[1].Role != "user" || lines[2].Role != "assistant" || lines[2].Seq != 3 {
		t.Fatalf("unexpected lines: %+v", lines)
	}
	if lines[2].Usage == nil || lines[2].Usage.Provenance != ProvenanceMeasured || lines[2].Usage.TotalTokens != 15 {
		t.Fatalf("assistant usage = %+v", lines[2].Usage)
	}
	if lines[2].FormatVersion != FormatVersion || lines[2].Content.Blocks[0].Text != "did the work" {
		t.Fatalf("v2 parity broken: %+v", lines[2])
	}

	// §9.4 budget feed: a turn-boundary metrics report with measured
	// provenance and the completed-turn counter.
	deadline = time.Now().Add(5 * time.Second)
	var usage map[string]any
	for time.Now().Before(deadline) && usage == nil {
		for _, m := range api.metricsSnapshots() {
			p, _ := m["payload"].(map[string]any)
			if p != nil && p["kind"] == "usage" && numEq(p["turns_completed"], 1) {
				usage = p
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if usage == nil {
		t.Fatalf("no turn-boundary usage report; got %+v", api.metricsSnapshots())
	}
	if usage["provenance"] != ProvenanceMeasured {
		t.Fatalf("usage provenance = %v, want measured", usage["provenance"])
	}

	// Sync replay: catch-up from seq 0 replays both finalized lines
	// (with roles) and ends with a fresh session.state.
	if err := viewer.WriteMessage(websocket.TextMessage, mustJSON(map[string]any{"type": "sync", "fromSeq": 0})); err != nil {
		t.Fatalf("viewer sync: %v", err)
	}
	waitFrame(t, viewer, map[string]any{"type": RecCompleted, "seq": float64(1), "role": "user"})
	waitFrame(t, viewer, map[string]any{"type": RecCompleted, "seq": float64(2), "role": "user"})
	waitFrame(t, viewer, map[string]any{"type": RecCompleted, "seq": float64(3), "role": "assistant"})
	waitFrame(t, viewer, map[string]any{"type": RecSessionState})

	host.Release()
	if err := <-errCh; err != nil {
		t.Fatalf("RunTier2 failed: %v", err)
	}
}

func numEq(got any, want int) bool {
	f, ok := got.(float64)
	return ok && int(f) == want
}

// chatLines parses chat.jsonl bytes into v2 lines.
func chatLines(t *testing.T, raw []byte) []Line {
	t.Helper()
	var out []Line
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		var line Line
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("bad transcript line %q: %v", l, err)
		}
		out = append(out, line)
	}
	return out
}

// --- auto step-down: a tier 0/1 loop flips on the first session.state ---

func TestTier2AutoStepDown(t *testing.T) {
	_, _, host, viewer, errCh, _ := runTier2(t, TierAuto)

	// Banner noise first (parser territory), then the tier-2 frame.
	host.Emit([]byte("agent banner v1.2.3"))
	host.Emit(map[string]any{"type": "session.state", "status": "ready", "turnState": "idle", "model": "m"})
	waitFrame(t, viewer, map[string]any{"type": RecSessionState, "status": "ready"})

	// The auto step-down relayed the initial prompt as a raw stdin line
	// BEFORE detection (tier 0/1 contract); after detection viewer
	// sends route as records.
	deadline := time.Now().Add(5 * time.Second)
	sent := false
	for {
		if time.Now().After(deadline) {
			t.Fatalf("stepped-down host never received the viewer send; got %+v", host.InFrames())
		}
		frames := host.InFrames()
		if len(frames) >= 2 {
			var rec map[string]any
			if err := json.Unmarshal(frames[len(frames)-1], &rec); err == nil && rec["type"] == RecSend && rec["text"] == "viewer chat" {
				break
			}
		}
		if !sent {
			if err := viewer.WriteMessage(websocket.TextMessage, mustJSON(map[string]any{"type": "send", "text": "viewer chat"})); err != nil {
				t.Fatalf("viewer send: %v", err)
			}
			sent = true
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Host completion lands in chat.jsonl through the step-down tap.
	host.Emit(map[string]any{"type": "message.completed", "role": "assistant", "content": map[string]any{
		"blocks": []map[string]any{{"type": "text", "text": "stepped-down reply"}},
	}, "usage": map[string]any{"input": 3, "output": 4, "provenance": "measured"}})
	waitFrame(t, viewer, map[string]any{"type": RecCompleted, "role": "assistant"})

	host.Release()
	if err := <-errCh; err != nil {
		t.Fatalf("run failed: %v", err)
	}
}

// --- unit seams: record parse/build + replay ---

func TestChatRecordRoundtrip(t *testing.T) {
	// session.state parse + version stamping.
	frame := buildSessionState(hostState{Status: "ready", TurnState: "turn_running", Model: "m"})
	rec := parseHostRecord(string(frame))
	if rec == nil || rec.Type != RecSessionState || rec.State == nil {
		t.Fatalf("session.state parse: %+v", rec)
	}
	if rec.State.ProtocolVersion != ChatProtocolVersion || rec.State.ChatFormatVer != FormatVersion {
		t.Fatalf("versions not stamped: %+v", rec.State)
	}
	if !isSessionStateFrame(string(frame)) || isSessionStateFrame(`{"type":"message.delta","delta":"x"}`) {
		t.Fatalf("isSessionStateFrame misfires")
	}
	// Agent JSON that is NOT a chat record stays unrecognized (tier 0/1).
	if parseHostRecord(`{"type":"result","result":"ok"}`) != nil {
		t.Fatalf("non-chat agent JSON must not parse as a chat record")
	}
	if parseHostRecord("plain stdout") != nil {
		t.Fatalf("plain stdout must not parse")
	}

	// completed build: empty blocks normalized (never null).
	completed := buildCompleted(7, "assistant", nil, nil)
	var probe struct {
		Content struct {
			Blocks []Block `json:"blocks"`
		} `json:"content"`
	}
	if err := json.Unmarshal(completed, &probe); err != nil || probe.Content.Blocks == nil {
		t.Fatalf("completed blocks must never be null: %s", completed)
	}

	// viewer record parse.
	if r := parseViewerRecord([]byte(`{"type":"sync","fromSeq":4}`)); r == nil || r.Type != RecSync || r.FromSeq != 4 {
		t.Fatalf("sync parse: %+v", r)
	}
	if parseViewerRecord([]byte("raw stdin")) != nil {
		t.Fatalf("raw payload must not parse")
	}
}

func TestTranscriptReplay(t *testing.T) {
	path := t.TempDir() + "/chat.jsonl"
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	tr := NewTranscript(f)
	seq1, _ := tr.Append("user", []Block{TextBlock("hi")}, nil)
	seq2, _ := tr.Append("assistant", []Block{TextBlock("hello")}, &Usage{Input: 1, Output: 2, TotalTokens: 3, Provenance: ProvenanceMeasured})
	if seq1 != 1 || seq2 != 2 {
		t.Fatalf("seq assignment broken: %d/%d", seq1, seq2)
	}
	// Torn trailing line is skipped.
	a, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = a.WriteString(`{"seq":3,"role":"assis`)
	_ = a.Close()

	lines := transcriptReplay(path, 0)
	if len(lines) != 2 || lines[0].Seq != 1 || lines[1].Seq != 2 {
		t.Fatalf("replay = %+v", lines)
	}
	lines = transcriptReplay(path, 1)
	if len(lines) != 1 || lines[0].Seq != 2 || lines[0].Usage == nil || lines[0].Usage.Provenance != ProvenanceMeasured {
		t.Fatalf("replay after seq 1 = %+v", lines)
	}
	if transcriptReplay(path+"/missing", 0) != nil {
		t.Fatalf("missing transcript must replay empty")
	}
}

// --- staged artifact upload (stage: refs → object keys) ---

func TestTier2StagedArtifactUpload(t *testing.T) {
	api, _, host, viewer, errCh, workspace := runTier2(t, TierInteractive)
	// Prove the relay path is live before staging (early frames before
	// the tunnel attach are dropped by design — §7.3 live-only relay).
	host.Emit(map[string]any{"type": "session.state", "status": "ready", "turnState": "idle"})
	waitFrame(t, viewer, map[string]any{"type": RecSessionState})

	// The host cannot presign uploads (no VM-plane tokens inside the
	// container): it stages files in the workspace and references them
	// with the stage: prefix; the harness uploads + rewrites the ref.
	if err := os.MkdirAll(workspace+"/artifacts", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workspace+"/artifacts/shot.png", []byte("PNGDATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	host.Emit(map[string]any{"type": "message.completed", "role": "assistant", "content": map[string]any{
		"blocks": []map[string]any{
			{"type": "image", "ref": "stage:artifacts/shot.png", "mime": "image/png"},
			{"type": "text", "text": "screenshot attached"},
		},
	}})
	completed := waitFrame(t, viewer, map[string]any{"type": RecCompleted, "role": "assistant"})
	content, _ := completed["content"].(map[string]any)
	blocks, _ := content["blocks"].([]any)
	first, _ := blocks[0].(map[string]any)
	ref, _ := first["ref"].(string)
	if ref == "" || strings.HasPrefix(ref, stageRefPrefix) {
		t.Fatalf("staged ref not rewritten: %v", first)
	}
	api.mu.Lock()
	data := api.artifacts[ref]
	api.mu.Unlock()
	if string(data) != "PNGDATA" {
		t.Fatalf("artifact bytes = %q", data)
	}

	host.Release()
	if err := <-errCh; err != nil {
		t.Fatalf("run failed: %v", err)
	}
}
