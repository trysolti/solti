// Solti tier-2 chat protocol — record vocabulary shared by the
// in-container host and its agent adapters (solti-oss spec §7.5,
// contract ladder tier 2; protocol_version 2).
//
// The host process speaks JSONL over stdio with the harness:
//   stdin  (viewer→host): send {text} — unknown records are ignored
//                          (the harness answers ping and serves sync
//                          from the transcript; they never reach here)
//   stdout (host→viewer): session.state | message.delta | message.completed
//                         | tool.update | usage | error
//
// message.completed is AUTHORITATIVE: the harness persists it as the
// next chat.jsonl v2 line and stamps the authoritative seq. The host
// never assigns seqs and never writes chat.jsonl (single-writer
// invariant — the harness owns the §7.5 transcript).

export const PROTOCOL_VERSION = 2;
export const CHAT_FORMAT_VERSION = 2;

export const REC = {
  SESSION_STATE: "session.state",
  ACCEPTED: "message.accepted",
  DELTA: "message.delta",
  COMPLETED: "message.completed",
  TOOL_UPDATE: "tool.update",
  USAGE: "usage",
  ERROR: "error",
  PONG: "pong",
  SEND: "send",
  PING: "ping",
};

/** session.state frame (turnState drives §8 idle-kill suppression). */
export function sessionState({ status = "running", turnState, model } = {}) {
  return { type: REC.SESSION_STATE, status, turnState, model };
}

/** message.delta frame (advisory streaming hint; seq stamped by the harness). */
export function messageDelta(delta) {
  return { type: REC.DELTA, delta };
}

/**
 * message.completed frame — authoritative. blocks follow the chat.jsonl
 * v2 vocabulary (text/image/file); image/file blocks reference STAGED
 * workspace files with `ref: "stage:<workspace-relative path>"` (the
 * container cannot presign uploads; the harness uploads + rewrites).
 */
export function messageCompleted({ role = "assistant", blocks = [], usage = null }) {
  return { type: REC.COMPLETED, role, content: { blocks }, usage };
}

/** tool.update frame (ephemeral visibility, never persisted). */
export function toolUpdate({ tool, phase, summary = "" }) {
  return { type: REC.TOOL_UPDATE, tool, phase, summary };
}

/** usage frame at a turn boundary (pi Usage shape, §7.5). */
export function usageFrame({ usage, scope = "turn" }) {
  return { type: REC.USAGE, scope, ...usage };
}

/** error frame (fatal errors are followed by host exit). */
export function errorFrame(code, message) {
  return { type: REC.ERROR, code, message };
}

/**
 * Parse one stdin line into a record; null for non-JSON lines (banner
 * noise from agent CLIs is ignored by contract — the harness may relay
 * the initial prompt as a raw line in auto step-down mode).
 */
export function parseRecord(line) {
  const trimmed = line.trim();
  if (!trimmed.startsWith("{")) return null;
  try {
    const rec = JSON.parse(trimmed);
    return rec && typeof rec.type === "string" ? rec : null;
  } catch {
    return null;
  }
}

/**
 * Normalize a usage object onto the §7.5 pi Usage shape (numbers only;
 * totalTokens derived when the agent omitted it; provenance mandatory).
 */
export function normalizeUsage({
  input = 0,
  output = 0,
  cacheRead = 0,
  cacheWrite = 0,
  reasoning = 0,
  totalTokens = 0,
  cost = null,
  provenance,
} = {}) {
  const usage = {
    input: Number(input) || 0,
    output: Number(output) || 0,
    cacheRead: Number(cacheRead) || 0,
    cacheWrite: Number(cacheWrite) || 0,
    reasoning: Number(reasoning) || 0,
    totalTokens: Number(totalTokens) || 0,
    provenance: provenance === "estimated" ? "estimated" : "measured",
  };
  if (usage.totalTokens === 0) {
    usage.totalTokens =
      usage.input + usage.output + usage.cacheRead + usage.cacheWrite + usage.reasoning;
  }
  if (cost && typeof cost === "object") usage.cost = cost;
  return usage;
}

/** Text block (chat.jsonl v2 vocabulary). */
export function textBlock(text) {
  return { type: "text", text };
}

/** Staged image block — ref names a workspace-relative staged file. */
export function stagedImageBlock(stagePath, mime = "image/png") {
  return { type: "image", ref: `stage:${stagePath}`, mime };
}

/** Truncate a tool summary to bounded one-line visibility (v3 parity). */
export function summarize(value, max = 300) {
  if (value === undefined || value === null) return "";
  let text = typeof value === "string" ? value : (() => {
    try { return JSON.stringify(value) ?? String(value); } catch { return String(value); }
  })();
  text = text.replace(/\s+/g, " ").trim();
  if (text.length <= max) return text;
  return text.slice(0, Math.max(0, max - 1)) + "…";
}
