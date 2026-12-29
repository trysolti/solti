// Tier-2 chat protocol (solti-oss §7.5 contract ladder, tier 2; W11-W15
// program §5 item 7): the record vocabulary spoken END-TO-END between the
// dashboard viewer and the in-container tier-2 chat host, carried as §7.3
// tunnel payload frames (one JSON object per WS text frame). The harness
// keeps its VM-plane duties (§7.2 callbacks, heartbeats, workspace/chat
// sync, teardown supervision) and — because it owns the single chat.jsonl
// writer — taps the stream to assign seqs, persist finalized messages, and
// report §9.4 turn-boundary usage. protocol_version 2 rides the connect
// session.state; chat_format_version matches the chat.jsonl v2 writer.
//
// Wire (port of v3 solti-agent-image chat-protocol.md, bumped to v2):
//   viewer→host: send {text} | sync {fromSeq} | ping | protocol_version {version}
//                (unknown record types MUST be ignored — forward compat)
//   host→viewer: session.state {status, turnState, idleDeadlineAt, model,
//                protocol_version, chat_format_version}
//                message.accepted {seq}                     (sender echo)
//                message.delta  {seq, delta}                (advisory)
//                message.completed {seq, role, content{blocks}, usage}
//                                                           (authoritative
//                                                            = next chat.jsonl
//                                                            line)
//                tool.update {seq, tool, phase, summary}    (ephemeral)
//                usage {…pi Usage shape…, provenance, scope} (turn boundary)
//                error {code, message}

package harness

import (
	"encoding/json"
	"strings"
)

// ChatProtocolVersion is the tier-2 chat protocol version stamped on
// every session.state frame (v2: typed blocks, usage provenance,
// turnState + sync-over-tunnel; v3's v1 was {"text"}-only content).
const ChatProtocolVersion = 2

// Chat record type strings (the "type" field of every frame).
const (
	RecSend            = "send"
	RecSync            = "sync"
	RecPing            = "ping"
	RecProtocolVersion = "protocol_version"
	RecSessionState    = "session.state"
	RecAccepted        = "message.accepted"
	RecDelta           = "message.delta"
	RecCompleted       = "message.completed"
	RecToolUpdate      = "tool.update"
	RecUsage           = "usage"
	RecError           = "error"
	RecPong            = "pong"
)

// viewerRecord is one parsed viewer→host frame. Only the fields the
// harness routes on are typed; unknown records stay raw (forwarded
// verbatim per the forward-compat rule).
type viewerRecord struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	FromSeq int64  `json:"fromSeq"`
}

// hostContent is the message.completed content envelope (typed
// blocks, §7.5 chat.jsonl v2 vocabulary).
type hostContent struct {
	Blocks []Block `json:"blocks"`
}

// hostRecord is one parsed host→viewer frame (the host stdout tap).
// Seq is what the host knew — the harness overwrites it with the
// authoritative chat.jsonl line number on message.completed.
type hostRecord struct {
	Type    string          `json:"type"`
	Seq     int64           `json:"seq,omitempty"`
	Delta   string          `json:"delta,omitempty"`
	Role    string          `json:"role,omitempty"`
	Content *hostContent    `json:"content,omitempty"`
	Usage   *Usage          `json:"usage"`
	Tool    string          `json:"tool,omitempty"`
	Phase   string          `json:"phase,omitempty"`
	Summary string          `json:"summary,omitempty"`
	Scope   string          `json:"scope,omitempty"` // usage frames: turn | cumulative
	State   *hostState      `json:"-"`
	Err     *hostErr        `json:"-"`
	Raw     json.RawMessage `json:"-"`
}

// hostState is the session.state body (turnState drives the §8
// idle-kill suppression mirror; status is informational for viewers).
type hostState struct {
	Status          string `json:"status,omitempty"`
	TurnState       string `json:"turnState,omitempty"`
	IdleDeadlineAt  string `json:"idleDeadlineAt,omitempty"`
	Model           string `json:"model,omitempty"`
	ProtocolVersion int    `json:"protocol_version,omitempty"`
	ChatFormatVer   int    `json:"chat_format_version,omitempty"`
}

// hostErr is the error record body.
type hostErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// parseViewerRecord decodes one viewer payload frame (nil when not a
// JSON object — plain text payloads from non-chat viewers are still
// forwarded to the host verbatim, tier-0 compatibility).
func parseViewerRecord(payload []byte) *viewerRecord {
	var rec viewerRecord
	if err := json.Unmarshal(payload, &rec); err != nil || rec.Type == "" {
		return nil
	}
	return &rec
}

// parseHostRecord decodes one host stdout frame; nil = not a chat
// record (raw agent noise in auto mode keeps the tier 0/1 path).
func parseHostRecord(line string) *hostRecord {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "{") {
		return nil
	}
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(t), &probe); err != nil {
		return nil
	}
	switch probe.Type {
	case RecSessionState, RecAccepted, RecDelta, RecCompleted, RecToolUpdate, RecUsage, RecError, RecPong:
	default:
		return nil // agent JSON that is not a chat record (tier 1 parsers own it)
	}
	rec := &hostRecord{Raw: json.RawMessage(t)}
	if err := json.Unmarshal([]byte(t), rec); err != nil {
		return nil
	}
	switch rec.Type {
	case RecSessionState:
		rec.State = &hostState{}
		if err := json.Unmarshal([]byte(t), rec.State); err != nil {
			return nil
		}
	case RecError:
		rec.Err = &hostErr{}
		if err := json.Unmarshal([]byte(t), rec.Err); err != nil {
			rec.Err = &hostErr{Code: "bad_record"}
		}
	}
	return rec
}

// --- frame builders (harness-side records; field order matches the
// documented protocol) ---

type frameSessionState struct {
	Type            string `json:"type"`
	Status          string `json:"status"`
	TurnState       string `json:"turnState,omitempty"`
	IdleDeadlineAt  string `json:"idleDeadlineAt,omitempty"`
	Model           string `json:"model,omitempty"`
	ProtocolVersion int    `json:"protocol_version"`
	ChatFormatVer   int    `json:"chat_format_version"`
}

type frameAccepted struct {
	Type string `json:"type"`
	Seq  int64  `json:"seq"`
}

type frameDelta struct {
	Type  string `json:"type"`
	Seq   int64  `json:"seq"`
	Delta string `json:"delta"`
}

type frameCompleted struct {
	Type    string  `json:"type"`
	Seq     int64   `json:"seq"`
	Role    string  `json:"role"`
	Content Content `json:"content"`
	Usage   *Usage  `json:"usage"`
}

type frameToolUpdate struct {
	Type    string `json:"type"`
	Seq     int64  `json:"seq"`
	Tool    string `json:"tool"`
	Phase   string `json:"phase"`
	Summary string `json:"summary,omitempty"`
}

type frameUsage struct {
	Type        string `json:"type"`
	Input       int64  `json:"input"`
	Output      int64  `json:"output"`
	CacheRead   int64  `json:"cacheRead,omitempty"`
	CacheWrite  int64  `json:"cacheWrite,omitempty"`
	Reasoning   int64  `json:"reasoning,omitempty"`
	TotalTokens int64  `json:"totalTokens"`
	Cost        *Cost  `json:"cost,omitempty"`
	Provenance  string `json:"provenance"`
	Scope       string `json:"scope,omitempty"` // "turn" (per-turn delta) | "cumulative"
}

type frameError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func marshalFrame(v any) []byte { return mustJSON(v) }

// buildSessionState renders the connect/reconnect session.state frame
// (the FIRST frame a viewer sees; carries the negotiated versions).
func buildSessionState(st hostState) []byte {
	if st.Status == "" {
		st.Status = "running"
	}
	if st.ProtocolVersion == 0 {
		st.ProtocolVersion = ChatProtocolVersion
	}
	if st.ChatFormatVer == 0 {
		st.ChatFormatVer = FormatVersion
	}
	return marshalFrame(frameSessionState{
		Type:            RecSessionState,
		Status:          st.Status,
		TurnState:       st.TurnState,
		IdleDeadlineAt:  st.IdleDeadlineAt,
		Model:           st.Model,
		ProtocolVersion: st.ProtocolVersion,
		ChatFormatVer:   st.ChatFormatVer,
	})
}

// buildCompleted renders one authoritative message.completed record
// (seq = the chat.jsonl line it was persisted as).
func buildCompleted(seq int64, role string, blocks []Block, usage *Usage) []byte {
	if blocks == nil {
		blocks = []Block{}
	}
	return marshalFrame(frameCompleted{
		Type:    RecCompleted,
		Seq:     seq,
		Role:    role,
		Content: Content{Blocks: blocks},
		Usage:   usage,
	})
}

// buildError renders one error record.
func buildError(code, message string) []byte {
	return marshalFrame(frameError{Type: RecError, Code: code, Message: message})
}

// isSessionStateFrame reports whether a raw stdout line is a tier-2
// session.state record — THE runtime detection signal (§7.5 tier-2
// step-down: one detection path, shared by both triggers).
func isSessionStateFrame(line string) bool {
	rec := parseHostRecord(line)
	return rec != nil && rec.Type == RecSessionState
}
