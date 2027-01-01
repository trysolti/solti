package harness

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// pi fixtures are verified against pi 1.5.2 `--mode json -p` (real
// captured shapes, text trimmed).

func TestPiParserTextDeltasAndUsage(t *testing.T) {
	p := NewParser(PresetPi, "hi")

	events := p.Feed(`{"type":"message_update","usage":{"input":1375,"output":2,"cacheRead":0,"cacheWrite":0,"reasoning":0,"totalTokens":1377,"cost":{"input":0.00275,"output":0.00002,"cacheRead":0,"cacheWrite":0,"total":0.00277,"totalFromProvider":false}},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"Hi"}}`)
	if len(events) != 1 || events[0].Kind != "delta" || events[0].Delta != "Hi" {
		t.Fatalf("delta events = %+v", events)
	}

	events = p.Feed(`{"type":"message_update","assistantMessageEvent":{"type":"tool_execution_start","toolName":"bash"}}`)
	if len(events) != 1 || events[0].Kind != "tool" || events[0].Tool != "bash" || events[0].ToolPhase != "start" {
		t.Fatalf("tool events = %+v", events)
	}

	events = p.Feed(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Hi! How can I help you with solti today?"}],"provider":"google","model":"gemini-4-carbon","usage":{"input":1375,"output":15,"cacheRead":0,"cacheWrite":0,"reasoning":0,"totalTokens":1390,"cost":{"input":0.00275,"output":0.00015,"cacheRead":0,"cacheWrite":0,"total":0.0029,"totalFromProvider":false}},"stopReason":"stop"}}`)
	if len(events) != 1 {
		t.Fatalf("message_end events = %+v", events)
	}
	ev := events[0]
	if ev.Kind != "message_end" || ev.Role != "assistant" || len(ev.Blocks) != 1 || ev.Blocks[0].Block.Text != "Hi! How can I help you with solti today?" {
		t.Fatalf("message_end wrong: %+v", ev)
	}
	if ev.Usage == nil || ev.Usage.Provenance != ProvenanceMeasured || ev.Usage.TotalTokens != 1390 {
		t.Fatalf("usage wrong: %+v", ev.Usage)
	}
	if ev.Usage.Cost == nil || ev.Usage.Cost.Total != 0.0029 || ev.Usage.Cost.TotalFromProvider {
		t.Fatalf("cost wrong: %+v", ev.Usage.Cost)
	}

	if events := p.Feed(`{"type":"turn_end","message":{"role":"assistant"},"toolResults":[]}`); len(events) != 1 || !events[0].TurnEnded {
		t.Fatalf("turn_end events = %+v", events)
	}
	if p.Finalize() != nil {
		t.Fatalf("pi Finalize should emit nothing")
	}
}

func TestPiParserThinkingAndToolCallEphemeral(t *testing.T) {
	p := &piParser{}
	events := p.Feed(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"toolCall","id":"t1","name":"bash"},{"type":"text","text":"done"}],"usage":{"input":1,"output":1,"totalTokens":2}}}`)
	if len(events) != 1 || len(events[0].Blocks) != 1 || events[0].Blocks[0].Block.Text != "done" {
		t.Fatalf("thinking/toolCall must stay ephemeral: %+v", events)
	}
}

func TestPiParserToolResultImageCapture(t *testing.T) {
	p := &piParser{}
	png := "iVBORw0KGgoAAAANSUhEUg=="
	events := p.Feed(`{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"console.log"},{"type":"image","data":"` + png + `","mimeType":"image/png"}]}}`)
	if len(events) != 1 || events[0].Role != "assistant" || len(events[0].Blocks) != 1 {
		t.Fatalf("toolResult image events = %+v", events)
	}
	b := events[0].Blocks[0]
	if b.Block.Type != "image" || b.Block.Mime != "image/png" || !bytes.HasPrefix(b.Data, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("captured image block wrong: %+v (data %x)", b.Block, b.Data)
	}
}

// claude fixtures follow `claude -p --output-format stream-json`.

func TestClaudeParserResultTurn(t *testing.T) {
	p := NewParser(PresetClaude, "say hi")
	if events := p.Feed(`{"type":"system","subtype":"init","session_id":"s1"}`); events != nil {
		t.Fatalf("init events = %+v", events)
	}
	if events := p.Feed(`{"type":"assistant","message":{"content":[{"type":"text","text":"Hello"},{"type":"tool_use","name":"bash"}],"usage":{"input_tokens":8123,"output_tokens":412}}}`); len(events) != 0 {
		t.Fatalf("assistant text must accumulate: %+v", events)
	}
	events := p.Feed(`{"type":"result","subtype":"success","is_error":false,"result":"Hello","usage":{"input_tokens":8123,"output_tokens":412,"cache_creation_input_tokens":100,"cache_read_input_tokens":50},"total_cost_usd":0.03}`)
	if len(events) != 2 {
		t.Fatalf("result events = %+v", events)
	}
	line := events[0]
	if line.Kind != "message_end" || line.Role != "assistant" || line.Blocks[0].Block.Text != "Hello" {
		t.Fatalf("assistant line wrong: %+v", line)
	}
	u := line.Usage
	if u.Provenance != ProvenanceMeasured || u.Input != 8123 || u.Output != 412 || u.CacheWrite != 100 || u.CacheRead != 50 {
		t.Fatalf("claude usage wrong: %+v", u)
	}
	if u.Cost == nil || u.Cost.Total != 0.03 || !u.Cost.TotalFromProvider {
		t.Fatalf("claude cost wrong: %+v", u.Cost)
	}
	if !events[1].TurnEnded {
		t.Fatalf("result must close the turn: %+v", events[1])
	}
}

func TestClaudeParserImageCapture(t *testing.T) {
	p := &claudeParser{}
	events := p.Feed(`{"type":"assistant","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]}}`)
	if len(events) != 1 || len(events[0].Blocks) != 1 {
		t.Fatalf("image events = %+v", events)
	}
	if string(events[0].Blocks[0].Data) != "hello" {
		t.Fatalf("image data = %q, want hello", events[0].Blocks[0].Data)
	}
}

// codex fixtures follow `codex exec --json`.

func TestCodexParserTurn(t *testing.T) {
	p := NewParser(PresetCodex, "hi")
	if events := p.Feed(`{"type":"thread.started","thread_id":"t1"}`); events != nil {
		t.Fatalf("thread.started events = %+v", events)
	}
	if events := p.Feed(`{"type":"item.completed","item":{"type":"command_execution","command":"ls -la","exit_code":0}}`); len(events) != 1 || events[0].Kind != "tool" {
		t.Fatalf("command events = %+v", events)
	}
	if events := p.Feed(`{"type":"item.completed","item":{"type":"agent_message","text":"All files present"}}`); events != nil {
		t.Fatalf("agent_message must accumulate: %+v", events)
	}
	events := p.Feed(`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":30,"reasoning_output_tokens":5}}`)
	if len(events) != 2 {
		t.Fatalf("turn.completed events = %+v", events)
	}
	u := events[0].Usage
	if u.Provenance != ProvenanceMeasured || u.Input != 100 || u.CacheRead != 20 || u.Output != 30 || u.Reasoning != 5 {
		t.Fatalf("codex usage wrong: %+v", u)
	}
	if u.TotalTokens != 155 {
		t.Fatalf("codex totalTokens = %d, want 155 (sum)", u.TotalTokens)
	}
	if !events[1].TurnEnded {
		t.Fatalf("turn boundary missing: %+v", events[1])
	}
}

// generic fallback: plain lines → single assistant line with estimated
// usage at process exit.

func TestGenericParserEstimates(t *testing.T) {
	p := NewParser(PresetGeneric, "list the files")
	if p.Feed("file1.txt") != nil {
		t.Fatalf("generic Feed should not emit")
	}
	if p.Feed("file2.txt") != nil {
		t.Fatalf("generic Feed should not emit")
	}
	events := p.Finalize()
	if len(events) != 1 {
		t.Fatalf("generic Finalize = %+v", events)
	}
	ev := events[0]
	if ev.Kind != "message_end" || ev.Role != "assistant" || ev.Blocks[0].Block.Text != "file1.txt\nfile2.txt" {
		t.Fatalf("generic line wrong: %+v", ev)
	}
	u := ev.Usage
	wantOutput := int64(len("file1.txt\nfile2.txt")) / 4
	if u.Provenance != ProvenanceEstimated || u.Output != wantOutput {
		t.Fatalf("generic estimate wrong: %+v", u)
	}
}

func TestGenericParserEmptySilence(t *testing.T) {
	p := newGenericParser("x")
	if events := p.Finalize(); events != nil {
		t.Fatalf("empty stdout must produce no line: %+v", events)
	}
}

// --- detection + invocation ---

func TestDetectPreset(t *testing.T) {
	cases := []struct {
		name       string
		image      string
		entrypoint []string
		want       string
	}{
		{"entrypoint pi", "alpine:3", []string{"pi"}, PresetPi},
		{"entrypoint claude", "node:22", []string{"/usr/local/bin/claude"}, PresetClaude},
		{"entrypoint codex", "", []string{"codex"}, PresetCodex},
		{"entrypoint other", "", []string{"python3", "serve.py"}, PresetGeneric},
		{"image pi token", "solti/pi:1.5", nil, PresetPi},
		{"image claude token", "anthropic/claude-code:2", nil, PresetClaude},
		{"image codex token", "openai/codex:latest", nil, PresetCodex},
		{"no pi inside pipeline", "myorg/pipeline:1", nil, PresetGeneric},
		{"no pi inside alpine", "alpine:latest", nil, PresetGeneric},
		{"empty image = reference default pi", "", nil, PresetPi},
		{"reference image", ReferenceAgentImage + ":1.5.2", nil, PresetPi},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectPreset(tc.image, tc.entrypoint); got != tc.want {
				t.Fatalf("DetectPreset(%q,%v) = %q, want %q", tc.image, tc.entrypoint, got, tc.want)
			}
		})
	}
}

func TestBuildInvocation(t *testing.T) {
	// Template override wins verbatim.
	inv := BuildInvocation(PresetGeneric, SessionSpec{
		Entrypoint: []string{"python3", "-u"}, Args: []string{"serve.py"},
	})
	if len(inv.Entrypoint) != 2 || inv.Args[0] != "serve.py" || !inv.PrintMode {
		t.Fatalf("override invocation = %+v", inv)
	}
	// pi preset: zero config — print mode + json stream.
	inv = BuildInvocation(PresetPi, SessionSpec{Model: "gpt-4o-mini", ModelProvider: "openai", SystemPrompt: "be terse"})
	want := []string{"pi", "--mode", "json", "--no-session", "-p", "--append-system-prompt", "be terse", "--model", "openai/gpt-4o-mini"}
	if strings.Join(inv.Entrypoint, " ") != strings.Join(want, " ") || !inv.PrintMode {
		t.Fatalf("pi invocation = %v, want %v", inv.Entrypoint, want)
	}
	// claude preset. --verbose is mandatory: claude-code rejects
	// `-p --output-format stream-json` without it (found by the live
	// claude leg, G-HARNESS).
	inv = BuildInvocation(PresetClaude, SessionSpec{Model: "sonnet"})
	if !strings.Contains(strings.Join(inv.Entrypoint, " "), "claude -p --output-format stream-json --verbose --model sonnet") {
		t.Fatalf("claude invocation = %v", inv.Entrypoint)
	}
	// codex preset (--skip-git-repo-check mandatory: the workspace is
	// never a git repo — live codex leg, G-HARNESS).
	inv = BuildInvocation(PresetCodex, SessionSpec{})
	if !strings.Contains(strings.Join(inv.Entrypoint, " "), "codex exec --json --skip-git-repo-check") {
		t.Fatalf("codex invocation = %v", inv.Entrypoint)
	}
	// generic preset: no entrypoint injection.
	inv = BuildInvocation(PresetGeneric, SessionSpec{Args: []string{"echo", "hi"}})
	if inv.Entrypoint != nil || !inv.PrintMode {
		t.Fatalf("generic invocation = %+v", inv)
	}
}

// the parser must never crash on non-JSON stdout noise.
func TestParsersIgnoreNoise(t *testing.T) {
	for _, preset := range []string{PresetPi, PresetClaude, PresetCodex} {
		p := NewParser(preset, "x")
		if events := p.Feed("E: connection reset by peer"); events != nil {
			t.Fatalf("%s parser must ignore noise: %+v", preset, events)
		}
	}
}

// guard: every fixture line is a single JSON object (chat protocol
// lines are one record per frame).
func TestFixturesAreJSONObjects(t *testing.T) {
	fixtures := []string{
		`{"type":"session","version":3,"id":"01a"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"x"}}`,
		`{"type":"result","subtype":"success"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"x"}}`,
	}
	for _, f := range fixtures {
		var v map[string]any
		if err := json.Unmarshal([]byte(f), &v); err != nil {
			t.Fatalf("fixture not json: %v", err)
		}
	}
}

// Tier-2 (§7.5 interactive): the host invocation + container env.

func TestBuildTier2Invocation(t *testing.T) {
	// §6.3 entrypoint override wins verbatim, never print-mode.
	inv := BuildTier2Invocation(PresetPi, SessionSpec{Entrypoint: []string{"node", "custom-host.mjs"}, Args: []string{"--x"}})
	if len(inv.Entrypoint) != 2 || inv.Entrypoint[1] != "custom-host.mjs" || inv.PrintMode {
		t.Fatalf("override invocation = %+v", inv)
	}
	// Reference image (pi preset) → the shipped tier-2 host.
	inv = BuildTier2Invocation(PresetPi, SessionSpec{})
	if inv.Entrypoint[0] != "node" || inv.Entrypoint[1] != "/opt/solti/host/host.mjs" || inv.PrintMode {
		t.Fatalf("reference host invocation = %+v", inv)
	}
	// Other images keep their own ENTRYPOINT (SOLTI_TIER2 convention).
	inv = BuildTier2Invocation(PresetGeneric, SessionSpec{})
	if inv.Entrypoint != nil || inv.PrintMode {
		t.Fatalf("generic invocation = %+v", inv)
	}
}

func TestTier2RequestedAndEnv(t *testing.T) {
	if Tier2Requested(SessionSpec{}) || Tier2Requested(SessionSpec{Tier: "auto"}) {
		t.Fatalf("auto must not request tier 2")
	}
	if !Tier2Requested(SessionSpec{Tier: "interactive"}) {
		t.Fatalf("interactive must request tier 2")
	}
	env := tier2ContainerEnv(SessionSpec{
		Env:           map[string]string{"K": "v"},
		ModelProvider: "openai",
		Model:         "gpt-4.1",
	}, "hello")
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "SOLTI_TIER2=1") ||
		!strings.Contains(joined, "SOLTI_SESSION_MODEL=openai/gpt-4.1") ||
		!strings.Contains(joined, "SOLTI_PROMPT=hello") ||
		!strings.Contains(joined, "K=v") {
		t.Fatalf("tier-2 env = %v", env)
	}
}
