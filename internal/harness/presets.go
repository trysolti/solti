// Presets (§7.5 contract ladder, tier 1): known-agent detection by the
// effective entrypoint / agent CLI name, print-mode invocation when the
// template gives no entrypoint, and stream-json parsing into chat.jsonl
// v2 blocks + measured usage. The generic stdio fallback (tier 0)
// captures plain text lines with estimated usage.

package harness

import (
	"encoding/json"
	"path"
	"strings"
)

// Preset names (the agent CLI the parser understands).
const (
	PresetPi      = "pi"      // @earendil-works/pi-coding-agent, --mode json -p
	PresetClaude  = "claude"  // Claude Code, -p --output-format stream-json
	PresetCodex   = "codex"   // codex exec --json
	PresetGeneric = "generic" // plain stdio lines, estimated usage
)

// ReferenceAgentImage is the documented default session image (§7.5
// reference agent image, deploy/agent-image) which pins pi as its
// ENTRYPOINT. Templates that omit image/entrypoint land here.
const ReferenceAgentImage = "ghcr.io/trysolti/agent-image"

// DetectPreset resolves the parser preset from the §6.3 invocation
// override (entrypoint[0] basename wins) or the image name tokens.
// Empty/omitted image means the reference agent image → pi.
func DetectPreset(image string, entrypoint []string) string {
	if len(entrypoint) > 0 {
		switch strings.ToLower(path.Base(entrypoint[0])) {
		case PresetPi:
			return PresetPi
		case PresetClaude:
			return PresetClaude
		case PresetCodex:
			return PresetCodex
		}
		return PresetGeneric
	}
	tokens := imageTokens(image)
	switch {
	case containsToken(tokens, PresetPi):
		return PresetPi
	case containsToken(tokens, PresetClaude), containsToken(tokens, "claudecode"):
		return PresetClaude
	case containsToken(tokens, PresetCodex):
		return PresetCodex
	}
	if image == "" || containsToken(tokens, "solti") || containsToken(tokens, "trysolti") {
		// No image in the template → the documented default (reference
		// agent image, §7.5) which pins pi; a solti-*/trysolti-* image
		// variant too.
		return PresetPi
	}
	return PresetGeneric
}

// imageTokens splits an image ref into name tokens (solti/pi:1.5 →
// [solti pi 1 5]) so "pi" only matches as a standalone token — never
// inside "pipeline" or "alpine".
func imageTokens(image string) []string {
	split := func(r rune) bool {
		switch r {
		case '/', ':', '.', '-', '_', '@':
			return true
		}
		return false
	}
	tokens := strings.FieldsFunc(strings.ToLower(image), split)
	return tokens
}

func containsToken(tokens []string, want string) bool {
	for _, t := range tokens {
		if t == want {
			return true
		}
	}
	return false
}

// Invocation is the effective container command.
type Invocation struct {
	Entrypoint []string // full entrypoint (docker --entrypoint semantics: [0] wins, rest follow)
	Args       []string // docker CMD, appended after the entrypoint
	// PrintMode is true when the harness should close the container's
	// stdin right after writing the prompt (print-mode agents read
	// stdin to EOF — pi -p, claude -p, codex exec). Interactive presets
	// (tier 2) keep it open for solti:dispatch injections.
	PrintMode bool
}

// BuildInvocation composes the effective container command (§6.3): an
// explicit template entrypoint wins verbatim (users adapt the
// invocation); presets supply the zero-config print-mode invocation.
func BuildInvocation(preset string, spec SessionSpec) Invocation {
	if len(spec.Entrypoint) > 0 {
		return Invocation{Entrypoint: spec.Entrypoint, Args: spec.Args, PrintMode: true}
	}
	switch preset {
	case PresetPi:
		ep := []string{"pi", "--mode", "json", "--no-session", "-p"}
		if spec.SystemPrompt != "" {
			ep = append(ep, "--append-system-prompt", spec.SystemPrompt)
		}
		ep = append(ep, piModelFlags(spec)...)
		return Invocation{Entrypoint: ep, Args: spec.Args, PrintMode: true}
	case PresetClaude:
		ep := []string{"claude", "-p", "--output-format", "stream-json", "--verbose"}
		if spec.SystemPrompt != "" {
			ep = append(ep, "--append-system-prompt", spec.SystemPrompt)
		}
		if spec.Model != "" {
			ep = append(ep, "--model", spec.Model)
		}
		return Invocation{Entrypoint: ep, Args: spec.Args, PrintMode: true}
	case PresetCodex:
		// --skip-git-repo-check is mandatory for solti: the workspace is
		// a mounted volume, never a git repo (found by the live codex
		// leg, G-HARNESS).
		ep := []string{"codex", "exec", "--json", "--skip-git-repo-check"}
		if spec.Model != "" {
			ep = append(ep, "-m", spec.Model)
		}
		return Invocation{Entrypoint: ep, Args: spec.Args, PrintMode: true}
	}
	return Invocation{Entrypoint: nil, Args: spec.Args, PrintMode: true}
}

// piModelFlags maps template model_provider/model onto pi's --model
// pattern ("provider/id" or plain id).
func piModelFlags(spec SessionSpec) []string {
	switch {
	case spec.Model != "" && spec.ModelProvider != "":
		return []string{"--model", spec.ModelProvider + "/" + spec.Model}
	case spec.Model != "":
		return []string{"--model", spec.Model}
	}
	return nil
}

// AgentEvent is one parsed stdout event.
type AgentEvent struct {
	Kind  string // "delta" | "tool" | "message_end" | "turn_end"
	Delta string
	// Tool events (ephemeral, §7.5: never persisted).
	Tool        string
	ToolPhase   string // "start" | "update" | "end"
	ToolSummary string
	// Message end: finalized content for a chat.jsonl line. Blocks may
	// carry pending image blobs (DataB64) that the harness uploads via
	// the §7.5 artifact channel before appending.
	Role   string
	Blocks []PendingBlock
	Usage  *Usage
	// TurnEnded marks a turn boundary (heartbeat turn_running=false;
	// the W12 budget guardrail enforces at these boundaries).
	TurnEnded bool
}

// PendingBlock is a parser-produced block whose image/file payload is
// still in memory (uploaded before the transcript line lands).
type PendingBlock struct {
	Block Block // Type text/image/file; image/file carry Mime/Name, Ref set on upload
	Data  []byte
}

// StreamParser turns stdout lines into AgentEvents.
type StreamParser interface {
	Feed(line string) []AgentEvent
	// Finalize emits anything pending at process exit (the generic
	// fallback flushes its accumulated text here; stream parsers may
	// flush an unterminated turn).
	Finalize() []AgentEvent
}

// NewParser builds the parser for a preset. prompt feeds the generic
// estimator's input-token side.
func NewParser(preset string, prompt string) StreamParser {
	switch preset {
	case PresetPi:
		return &piParser{}
	case PresetClaude:
		return &claudeParser{}
	case PresetCodex:
		return &codexParser{}
	}
	return newGenericParser(prompt)
}

// --- generic stdio (tier 0) ---

// genericParser accumulates plain stdout lines; at process exit the
// accumulated text becomes one assistant line with estimated usage
// (chars/4, provenance "estimated" — §7.5).
type genericParser struct {
	prompt  string
	sb      strings.Builder
	unknown bool
}

func newGenericParser(prompt string) *genericParser { return &genericParser{prompt: prompt} }

func (p *genericParser) Feed(line string) []AgentEvent {
	if looksLikeJSON(line) {
		// Structured lines from an unknown agent: keep the raw text (the
		// transcript stays honest; the viewer sees the same frames).
		p.unknown = true
	}
	if p.sb.Len() > 0 {
		p.sb.WriteByte('\n')
	}
	p.sb.WriteString(line)
	return nil
}

func (p *genericParser) Finalize() []AgentEvent {
	text := p.sb.String()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []AgentEvent{{
		Kind:   "message_end",
		Role:   "assistant",
		Blocks: []PendingBlock{{Block: TextBlock(text)}},
		Usage:  EstimatedUsage(int64(len([]rune(p.prompt))), int64(len([]rune(text)))),
	}}
}

// looksLikeJSON reports whether a line starts as a JSON object/array —
// a signal the generic fallback uses to flag structured-but-unknown
// stdout in log lines.
func looksLikeJSON(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")
}

// --- pi (@earendil-works/pi-coding-agent, --mode json) ---

// piParser parses pi's stream JSON (verified against pi 1.5.2 --mode
// json): message_update carries assistantMessageEvent text deltas and
// tool-execution events; message_end carries the finalized message
// content array (typed blocks) + the Usage shape incl. provider cost.
type piParser struct{}

type piEvent struct {
	Type string `json:"type"`
	// message_update
	AssistantMessageEvent *struct {
		Type     string          `json:"type"`
		Delta    string          `json:"delta"`
		Content  string          `json:"content"`
		ToolName string          `json:"toolName"`
		Args     json.RawMessage `json:"args"`
	} `json:"assistantMessageEvent"`
	Usage *Usage `json:"usage"`
	// message_start/message_end/turn_end
	Message *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Usage   *Usage          `json:"usage"`
	} `json:"message"`
}

func (p *piParser) Feed(line string) []AgentEvent {
	var ev piEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return nil // non-JSON noise on stdout: relayed raw, not parsed
	}
	switch ev.Type {
	case "message_update":
		e := ev.AssistantMessageEvent
		if e == nil {
			return nil
		}
		switch e.Type {
		case "text_delta":
			if e.Delta == "" {
				return nil
			}
			return []AgentEvent{{Kind: "delta", Delta: e.Delta}}
		case "tool_execution_start", "tool_execution_update", "tool_execution_end":
			phase := strings.TrimPrefix(strings.TrimPrefix(e.Type, "tool_execution_"), "")
			return []AgentEvent{{Kind: "tool", Tool: e.ToolName, ToolPhase: phase, ToolSummary: toolSummary(e.Args)}}
		}
	case "message_end":
		if ev.Message == nil {
			return nil
		}
		blocks := piBlocks(ev.Message.Content)
		usage := piUsage(ev.Message.Usage)
		switch ev.Message.Role {
		case "assistant":
			if len(blocks) == 0 && usage == nil {
				return nil
			}
			return []AgentEvent{{Kind: "message_end", Role: "assistant", Blocks: blocks, Usage: usage}}
		case "toolResult", "tool_result":
			// Base64 image capture (§7.5 tier 1): images inside tool
			// results become assistant image lines; text stays ephemeral.
			var imgs []PendingBlock
			for _, b := range blocks {
				if b.Block.Type == "image" {
					imgs = append(imgs, b)
				}
			}
			if len(imgs) == 0 {
				return nil
			}
			return []AgentEvent{{Kind: "message_end", Role: "assistant", Blocks: imgs}}
		}
	case "turn_end":
		return []AgentEvent{{Kind: "turn_end", TurnEnded: true}}
	}
	return nil
}

func (p *piParser) Finalize() []AgentEvent { return nil }

// piBlocks converts pi's content array into pending v2 blocks: text is
// kept, thinking/toolCall stay ephemeral, images carry their base64
// payload for the artifact upload.
func piBlocks(raw json.RawMessage) []PendingBlock {
	var items []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	var out []PendingBlock
	for _, item := range items {
		switch item.Type {
		case "text":
			out = append(out, PendingBlock{Block: TextBlock(item.Text)})
		case "image":
			data, err := base64Data(item.Data)
			if err != nil {
				continue
			}
			out = append(out, PendingBlock{Block: ImageBlock("", item.MimeType), Data: data})
		}
	}
	return out
}

// piUsage normalizes the pi Usage shape (already the §7.5 contract:
// {input,output,cacheRead,cacheWrite,reasoning?,totalTokens,cost}).
func piUsage(u *Usage) *Usage {
	if u == nil {
		return nil
	}
	u.Provenance = ProvenanceMeasured
	if u.TotalTokens == 0 {
		u.TotalTokens = u.Input + u.Output + u.CacheRead + u.CacheWrite + u.Reasoning
	}
	return u
}

// --- Claude Code (claude -p --output-format stream-json) ---

// claudeParser accumulates assistant text until the per-invocation
// "result" event (the turn boundary in print mode) and maps Claude's
// snake_case usage + total_cost_usd onto the §7.5 shape.
type claudeParser struct {
	sb strings.Builder
}

type claudeEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Result  string `json:"result"`
	IsError bool   `json:"is_error"`
	Message *struct {
		Content json.RawMessage `json:"content"`
		Usage   *struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	Usage *struct {
		InputTokens              int64 `json:"input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	} `json:"usage"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

func (p *claudeParser) Feed(line string) []AgentEvent {
	var ev claudeEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return nil
	}
	switch ev.Type {
	case "assistant":
		// Assistant text accumulates; images inside assistant content
		// (tool_use results folded in) are captured immediately.
		var events []AgentEvent
		blocks := claudeBlocks(ev.Message.Content)
		for _, b := range blocks {
			if b.Block.Type == "image" {
				events = append(events, AgentEvent{Kind: "message_end", Role: "assistant", Blocks: []PendingBlock{b}})
			} else {
				if p.sb.Len() > 0 {
					p.sb.WriteByte('\n')
				}
				p.sb.WriteString(b.Block.Text)
			}
		}
		return events
	case "result":
		text := p.sb.String()
		p.sb.Reset()
		if ev.Result != "" && strings.TrimSpace(text) == "" {
			text = ev.Result
		}
		out := []AgentEvent{}
		if strings.TrimSpace(text) != "" {
			out = append(out, AgentEvent{
				Kind:   "message_end",
				Role:   "assistant",
				Blocks: []PendingBlock{{Block: TextBlock(text)}},
				Usage:  claudeUsage(ev.Usage, ev.TotalCostUSD),
			})
		}
		out = append(out, AgentEvent{Kind: "turn_end", TurnEnded: true})
		return out
	}
	return nil
}

func (p *claudeParser) Finalize() []AgentEvent {
	text := p.sb.String()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []AgentEvent{{
		Kind:   "message_end",
		Role:   "assistant",
		Blocks: []PendingBlock{{Block: TextBlock(text)}},
		Usage:  EstimatedUsage(0, int64(len([]rune(text)))),
	}}
}

// claudeBlocks converts Claude content items (text / image with a
// base64 source / thinking / tool_use) into pending blocks.
func claudeBlocks(raw json.RawMessage) []PendingBlock {
	if len(raw) == 0 {
		return nil
	}
	var items []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
		Source   *struct {
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	var out []PendingBlock
	for _, item := range items {
		switch item.Type {
		case "text":
			out = append(out, PendingBlock{Block: TextBlock(item.Text)})
		case "image":
			if item.Source == nil {
				continue
			}
			data, err := base64Data(item.Source.Data)
			if err != nil {
				continue
			}
			out = append(out, PendingBlock{Block: ImageBlock("", item.Source.MediaType), Data: data})
		}
	}
	return out
}

// claudeUsage maps Claude's snake_case usage (last-reported wins: the
// result event carries the invocation total) onto the §7.5 shape.
func claudeUsage(u *struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}, totalCostUSD float64) *Usage {
	if u == nil {
		return nil
	}
	usage := &Usage{
		Input:      u.InputTokens,
		Output:     u.OutputTokens,
		CacheRead:  u.CacheReadInputTokens,
		CacheWrite: u.CacheCreationInputTokens,
		Provenance: ProvenanceMeasured,
	}
	usage.TotalTokens = usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
	if totalCostUSD > 0 {
		usage.Cost = &Cost{Total: totalCostUSD, TotalFromProvider: true}
	}
	return usage
}

// --- codex (codex exec --json) ---

// codexParser accumulates agent messages until turn.completed (the
// exec turn boundary) with OpenAI-style token usage.
type codexParser struct {
	sb strings.Builder
}

type codexEvent struct {
	Type string `json:"type"`
	Item *struct {
		Type             string `json:"type"`
		Text             string `json:"text"`
		Command          string `json:"command"`
		AggregatedOutput string `json:"aggregated_output"`
		ExitCode         *int   `json:"exit_code"`
	} `json:"item"`
	Usage *struct {
		InputTokens           int64 `json:"input_tokens"`
		CachedInputTokens     int64 `json:"cached_input_tokens"`
		OutputTokens          int64 `json:"output_tokens"`
		ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
		TotalTokens           int64 `json:"total_tokens"`
	} `json:"usage"`
}

func (p *codexParser) Feed(line string) []AgentEvent {
	var ev codexEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return nil
	}
	switch ev.Type {
	case "item.completed":
		if ev.Item == nil {
			return nil
		}
		switch ev.Item.Type {
		case "agent_message":
			if p.sb.Len() > 0 {
				p.sb.WriteByte('\n')
			}
			p.sb.WriteString(ev.Item.Text)
		case "command_execution":
			summary := ev.Item.Command
			if ev.Item.ExitCode != nil {
				summary += " → exit " + itoa(*ev.Item.ExitCode)
			}
			return []AgentEvent{{Kind: "tool", Tool: "shell", ToolPhase: "end", ToolSummary: summary}}
		}
	case "turn.completed", "turn.finalized":
		text := p.sb.String()
		p.sb.Reset()
		out := []AgentEvent{}
		if strings.TrimSpace(text) != "" {
			out = append(out, AgentEvent{
				Kind:   "message_end",
				Role:   "assistant",
				Blocks: []PendingBlock{{Block: TextBlock(text)}},
				Usage:  codexUsage(ev.Usage),
			})
		}
		out = append(out, AgentEvent{Kind: "turn_end", TurnEnded: true})
		return out
	}
	return nil
}

func (p *codexParser) Finalize() []AgentEvent {
	text := p.sb.String()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []AgentEvent{{
		Kind:   "message_end",
		Role:   "assistant",
		Blocks: []PendingBlock{{Block: TextBlock(text)}},
		Usage:  EstimatedUsage(0, int64(len([]rune(text)))),
	}}
}

// codexUsage maps codex's turn usage onto the §7.5 shape (cached input
// counts as cacheRead; reasoning tokens ride their own field).
func codexUsage(u *struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}) *Usage {
	if u == nil {
		return nil
	}
	usage := &Usage{
		Input:      u.InputTokens,
		Output:     u.OutputTokens,
		CacheRead:  u.CachedInputTokens,
		Reasoning:  u.ReasoningOutputTokens,
		Provenance: ProvenanceMeasured,
	}
	if u.TotalTokens > 0 {
		usage.TotalTokens = u.TotalTokens
	} else {
		usage.TotalTokens = usage.Input + usage.Output + usage.CacheRead + usage.Reasoning
	}
	return usage
}
