// Package harness implements the W11 agent harness (solti-oss §7.5): a
// Solti-owned process on the worker VM that speaks the entire worker
// plane — §7.2 bootstrap-bundle consumption, §7.3 outbound-only tunnel
// WSS + solti:dispatch control frames, /internal/vm/* callbacks,
// chat.jsonl v2 writing + presigned uploads, workspace sync — and runs
// the USER's agent container as its child.
//
// Contract ladder (§7.5): tier 0 generic stdio (any image, prompt on
// stdin + SOLTI_PROMPT, stdout → viewer + transcript), tier 1 presets
// for known agents (pi / Claude Code / codex: print-mode invocation,
// stream-json parsing incl. token usage), tier 2 in-container chat
// servers (later workstream).
package harness

// chat.jsonl v2 transcript contract (§7.5, additive over the v3 v1
// format): format_version 2 on every line; content becomes typed blocks
// (text/image/file); usage events carry the pi Usage shape with a
// mandatory measured|estimated provenance. Images/files are stored as
// objects (uploaded via presigned PUTs mid-run) — never inline base64.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"
)

// FormatVersion is stamped on every chat.jsonl line this writer emits.
const FormatVersion = 2

// Provenance values for usage events (§7.5: mandatory).
const (
	ProvenanceMeasured  = "measured"  // the agent reported usage (pi/Claude Code/codex stream-json)
	ProvenanceEstimated = "estimated" // transcript-based estimate (generic stdio)
)

// Block is one typed content block inside a message. Text blocks carry
// Text; image/file blocks carry the uploaded object Ref (+ Mime/Name).
type Block struct {
	Type string `json:"type"`           // "text" | "image" | "file"
	Text string `json:"text,omitempty"` // text blocks
	Ref  string `json:"ref,omitempty"`  // image/file: object key
	Mime string `json:"mime,omitempty"` // image
	Name string `json:"name,omitempty"` // file
}

// Content is the v2 message content envelope.
type Content struct {
	Blocks []Block `json:"blocks"`
}

// Cost is the pi-reported cost shape (USD, §7.5). TotalFromProvider is
// true when the provider itself reported the cost.
type Cost struct {
	Input             float64 `json:"input"`
	Output            float64 `json:"output"`
	CacheRead         float64 `json:"cacheRead"`
	CacheWrite        float64 `json:"cacheWrite"`
	Total             float64 `json:"total"`
	TotalFromProvider bool    `json:"totalFromProvider,omitempty"`
}

// Usage is the pi Usage shape (§7.5) plus the mandatory provenance flag.
type Usage struct {
	Input       int64  `json:"input"`
	Output      int64  `json:"output"`
	CacheRead   int64  `json:"cacheRead"`
	CacheWrite  int64  `json:"cacheWrite"`
	Reasoning   int64  `json:"reasoning,omitempty"`
	TotalTokens int64  `json:"totalTokens"`
	Cost        *Cost  `json:"cost,omitempty"`
	Provenance  string `json:"provenance"`
}

// Line is one finalized chat.jsonl v2 message (the line envelope keeps
// the v1 shape: seq/role/content/usage/createdAt/format_version — v1
// readers skip unknown keys and still parse the envelope).
type Line struct {
	Seq           int64     `json:"seq"`
	Role          string    `json:"role"` // "user" | "assistant"
	Content       Content   `json:"content"`
	Usage         *Usage    `json:"usage"` // null on user lines
	CreatedAt     time.Time `json:"createdAt"`
	FormatVersion int       `json:"format_version"`
}

// Transcript is the single chat.jsonl writer (one JSON object per
// line, seq = the line number — the §6.2/§9.1 transcript contract).
type Transcript struct {
	w   *bufio.Writer
	mu  sync.Mutex
	seq int64
}

// NewTranscript wraps w (chat.jsonl).
func NewTranscript(w io.Writer) *Transcript {
	return &Transcript{w: bufio.NewWriter(w)}
}

// Append writes one finalized line and returns its seq. Role is the
// author ("user"/"assistant"); usage is nil on user lines.
func (t *Transcript) Append(role string, blocks []Block, usage *Usage) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	line := Line{
		Seq:           t.seq,
		Role:          role,
		Content:       Content{Blocks: blocks},
		Usage:         usage,
		CreatedAt:     time.Now().UTC(),
		FormatVersion: FormatVersion,
	}
	if _, err := fmt.Fprintf(t.w, "%s\n", marshalLine(line)); err != nil {
		return 0, err
	}
	return t.seq, t.w.Flush()
}

// Seq returns the last assigned sequence number (0 when empty).
func (t *Transcript) Seq() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seq
}

// marshalLine renders one line as compact JSON (single-line: chat.jsonl
// is one object per line).
func marshalLine(line Line) []byte {
	raw, err := json.Marshal(line)
	if err != nil {
		// Content blocks are plain strings/numbers; marshaling cannot
		// fail here. Guard anyway with a minimal valid envelope.
		raw = []byte(fmt.Sprintf(`{"seq":%d,"role":%q,"content":{"blocks":[]},"usage":null,"createdAt":%q,"format_version":%d}`,
			line.Seq, line.Role, line.CreatedAt.Format(time.RFC3339Nano), FormatVersion))
	}
	return raw
}

// TextBlock builds a text block.
func TextBlock(text string) Block { return Block{Type: "text", Text: text} }

// ImageBlock builds an image block pointing at an uploaded object.
func ImageBlock(ref, mime string) Block { return Block{Type: "image", Ref: ref, Mime: mime} }

// FileBlock builds a file block pointing at an uploaded object.
func FileBlock(ref, name string) Block { return Block{Type: "file", Ref: ref, Name: name} }

// EstimatedUsage derives the generic-stdio estimate (§7.5: transcript
// byte length, chars/4) with provenance "estimated".
func EstimatedUsage(promptChars, outputChars int64) *Usage {
	const charsPerToken = 4
	return &Usage{
		Input:       promptChars / charsPerToken,
		Output:      outputChars / charsPerToken,
		TotalTokens: promptChars/charsPerToken + outputChars/charsPerToken,
		Provenance:  ProvenanceEstimated,
	}
}
