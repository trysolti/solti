// pi tier-2 adapter: wraps one in-process pi SDK AgentSession
// (@earendil-works/pi-coding-agent, the version pinned in the
// reference image). Ported from the v3 solti-agent-image pi-host
// (verified SDK surface): SessionManager.continueRecent for
// full-context resume across container restarts, prompt() when idle /
// followUp() while a run is active, and the agent event mapping:
//
//   message_start(assistant)   → reserve (deltas may follow)
//   message_update text_delta  → message.delta (advisory)
//   tool_execution_*           → tool.update {start|update|end}
//   message_end(assistant)     → message.completed (authoritative)
//                                with the pi Usage shape incl. cost
//   agent_settled              → session.state {turnState: "idle"}
//                                (§8 idle-kill mirror)
//
// The SDK import is dynamic so the pure mapping layer is testable
// without the SDK installed (CI runs the mapping fixtures).

import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import {
  REC,
  messageCompleted,
  messageDelta,
  normalizeUsage,
  sessionState,
  summarize,
  textBlock,
  toolUpdate,
} from "../protocol.mjs";

/**
 * Import the pi SDK. The reference image installs pi globally (npm -g);
 * ESM specifier resolution ignores NODE_PATH / the global root, so the
 * adapter resolves the absolute package path via `npm root -g` first
 * and falls back to the bare specifier (local node_modules in dev).
 */
export async function importPi(env = process.env) {
  try {
    // Global-install layout: resolve the package entry from its
    // exports map (directory URLs bypass package.json resolution).
    const root = execFileSync("npm", ["root", "-g"], { encoding: "utf8", env }).trim();
    const pkgDir = join(root, "@earendil-works", "pi-coding-agent");
    const pkg = JSON.parse(readFileSync(join(pkgDir, "package.json"), "utf8"));
    const dot = pkg.exports?.["."];
    const entry = (dot && (dot.import ?? dot.default)) || pkg.main || "dist/index.js";
    return await import(pathToFileURL(join(pkgDir, entry)).href);
  } catch {
    return await import("@earendil-works/pi-coding-agent"); // local node_modules (dev/test)
  }
}

/**
 * Map one pi AgentSessionEvent onto host frames (pure; fixture-tested
 * against v3-verified event shapes). state carries the cross-event
 * bits (pending assistant flag, tool summaries).
 */
export function mapPiEvent(ev, state, { emit } = {}) {
  switch (ev.type) {
    case "message_start":
      if (ev.message?.role === "assistant") state.pendingAssistant = true;
      return [];
    case "message_update":
      if (ev.assistantMessageEvent?.type === "text_delta" && state.pendingAssistant) {
        return [messageDelta(ev.assistantMessageEvent.delta)];
      }
      return [];
    case "message_end":
      if (ev.message?.role !== "assistant") return [];
      state.pendingAssistant = false;
      return [assistantCompleted(ev.message)];
    case "tool_execution_start":
      state.openTool = ev.toolName;
      return [
        toolUpdate({ tool: ev.toolName, phase: "start", summary: summarize(ev.args) }),
      ];
    case "tool_execution_update":
      return [
        toolUpdate({ tool: ev.toolName, phase: "update", summary: summarize(ev.partialResult) }),
      ];
    case "tool_execution_end": {
      const summary = ev.isError
        ? summarize(`error after ${ev.durationMs ?? "?"}ms: ${ev.result}`)
        : summarize(ev.result);
      return [toolUpdate({ tool: ev.toolName, phase: "end", summary })];
    }
    case "agent_settled":
      // pi settled: no run, queued continuation, retry or compaction
      // pending — the tier-2 turn boundary (§9.1 suppression ends).
      return [sessionState({ status: "ready", turnState: "idle" })];
    default:
      return [];
  }
}

/** Finalize one pi assistant message into the authoritative record. */
export function assistantCompleted(message) {
  let text = "";
  for (const part of message.content ?? []) {
    if (part.type === "text" && part.text) text += part.text;
  }
  if (!text) {
    // Error/no-text messages: surface the error note as the text (v3
    // parity — stopReason error carries errorMessage).
    if (message.stopReason === "error" && message.errorMessage) {
      text = `Error: ${message.errorMessage}`;
    } else {
      for (const part of message.content ?? []) {
        if (part.type === "thinking" && typeof part.thinking === "string") text += part.thinking;
      }
    }
  }
  const usage = piUsage(message);
  return messageCompleted({ role: "assistant", blocks: [textBlock(text)], usage });
}

/** pi reports the §7.5 Usage shape (input/output/cacheRead/…+cost). */
export function piUsage(message) {
  if (message.stopReason === "aborted") return null;
  const u = message.usage;
  if (!u || typeof u !== "object") return null;
  const cost =
    u.cost && typeof u.cost === "object"
      ? {
          input: Number(u.cost.input) || 0,
          output: Number(u.cost.output) || 0,
          cacheRead: Number(u.cost.cacheRead) || 0,
          cacheWrite: Number(u.cost.cacheWrite) || 0,
          total: Number(u.cost.total) || 0,
          totalFromProvider: !!u.cost.totalFromProvider,
        }
      : null;
  return normalizeUsage({
    input: u.input ?? 0,
    output: u.output ?? 0,
    cacheRead: u.cacheRead ?? 0,
    cacheWrite: u.cacheWrite ?? 0,
    reasoning: u.reasoning ?? 0,
    totalTokens: u.totalTokens ?? 0,
    cost,
    provenance: "measured",
  });
}

/** PiAdapter config (env-driven; the harness sets these in the container). */
export class PiAdapter {
  constructor({ cwd = process.cwd(), env = process.env, log = () => {} } = {}) {
    this.cwd = cwd;
    this.env = env;
    this.log = log;
    this.session = null;
    this.pending = []; // sends received before the session is ready
    this.ready = false;
    this.busy = false;
    this.state = { pendingAssistant: false, openTool: null };
    this.settleWaiters = [];
  }

  /** Load the SDK, resume-or-create the session, subscribe events. */
  async start() {
    if (this.ready) return;
    const pi = await importPi(this.env);
    const stateDir = this.env.SOLTI_PI_STATE_DIR || `${this.cwd}/.solti/pi-state`;
    // Full-context resume: continueRecent opens the most recent pi
    // session file in stateDir (pi-state persisted alongside
    // chat.jsonl in the workspace volume), or creates a fresh one.
    const manager = pi.SessionManager.continueRecent(this.cwd, stateDir);
    const { session } = await pi.createAgentSession({ cwd: this.cwd, sessionManager: manager });
    this.session = session;
    session.subscribe((event) => this.onEvent(event));
    // Model scope (SOLTI_SESSION_MODEL = "provider/id", best-effort —
    // the first prompt surfaces a clear error if unresolvable).
    const scope = this.env.SOLTI_SESSION_MODEL;
    if (scope && scope.includes("/")) {
      const [provider, id] = [scope.slice(0, scope.indexOf("/")), scope.slice(scope.indexOf("/") + 1)];
      try {
        const resolved = session.modelRuntime.getModel(provider, id);
        if (resolved) await session.setModel(resolved);
      } catch (err) {
        this.log(`model selection failed for ${scope}: ${err?.message ?? err}`);
      }
    }
    this.ready = true;
    for (const text of this.pending.splice(0)) await this.submit(text);
  }

  onEvent(event) {
    const emit = this.emit;
    if (!emit) return;
    for (const frame of mapPiEvent(event, this.state, { emit })) {
      emit(frame);
      if (frame.type === REC.SESSION_STATE && frame.turnState === "idle") {
        this.busy = false;
        const waiters = this.settleWaiters.splice(0);
        for (const w of waiters) w();
      }
    }
  }

  /** Drive pi: prompt() when idle, followUp() while a run is active. */
  async submit(text) {
    if (!this.ready) {
      this.pending.push(text);
      return;
    }
    if (this.busy) {
      await this.session.followUp(text);
      return;
    }
    this.busy = true;
    this.emit?.(sessionState({ status: "running", turnState: "turn_running" }));
    try {
      await this.session.prompt(text);
    } catch (err) {
      // Prompt-time failures (missing creds, no model) surface into
      // the chat as an assistant error message (v3 §8.2 item 9 parity).
      this.emit?.(
        messageCompleted({ role: "assistant", blocks: [textBlock(`Error: ${err?.message ?? err}`)], usage: null }),
      );
      this.emit?.(sessionState({ status: "ready", turnState: "idle" }));
      this.busy = false;
    }
  }

  /** Run one turn to settlement (host loop uses this; emits frames). */
  turn(text, { emit, signal } = {}) {
    this.emit = emit;
    this.signal = signal;
    const settled = new Promise((resolve) => {
      this.settleWaiters.push(resolve);
    });
    const run = this.submit(text).then(() => settled);
    return run;
  }

  async dispose() {
    try {
      this.session?.dispose();
    } catch {
      // drain path: dispose failures never block exit
    }
    this.session = null;
  }
}
