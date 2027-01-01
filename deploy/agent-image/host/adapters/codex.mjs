// Codex tier-2 adapter (verified against the OpenAI codex CLI):
//
//   codex exec --json                    — first turn (JSONL events)
//   codex exec resume <SESSION_ID> --json <prompt>
//                                        — continuation turns
//
// `codex exec resume` exists in codex-rs exec (ResumeArgs with a
// positional session id and `--last`); `--json` prints events as JSONL
// (thread.started {thread_id} / session id, item.started/updated/
// completed with item types agent_message + command_execution, and
// turn.completed {usage} — the same shapes the W11 harness parser
// consumes). The session/thread id is captured from the first run's
// thread.started (newer) or session.created/session_id (older) event
// and resumed per viewer message.
//
// Usage comes from turn.completed (OpenAI token shape → §7.5, cached
// input counts as cacheRead; provenance measured).

import { spawn } from "node:child_process";
import {
  REC,
  messageCompleted,
  normalizeUsage,
  summarize,
  textBlock,
  toolUpdate,
} from "../protocol.mjs";

/**
 * Map one `codex exec --json` event line to host frames (pure;
 * fixture-tested). Agent messages accumulate until turn.completed /
 * turn.finalized closes the turn with one authoritative completed.
 */
export class CodexStreamMapper {
  constructor() {
    this.sb = "";
    this.threadId = null;
    this.lastUsage = null;
  }

  feed(line) {
    let ev;
    try {
      ev = JSON.parse(line);
    } catch {
      return [];
    }
    switch (ev.type) {
      case "thread.started":
        if (typeof ev.thread_id === "string") this.threadId = ev.thread_id;
        return [];
      case "session.created":
        // Older codex versions; same role as thread.started.
        if (typeof ev.session_id === "string") this.threadId = ev.session_id;
        return [];
      case "item.completed": {
        const item = ev.item ?? {};
        if (item.type === "agent_message" && item.text) {
          if (this.sb) this.sb += "\n";
          this.sb += item.text;
          return [];
        }
        if (item.type === "command_execution") {
          let summary = item.command ?? "";
          if (item.exit_code !== undefined && item.exit_code !== null) {
            summary += ` → exit ${item.exit_code}`;
          }
          return [toolUpdate({ tool: "shell", phase: "end", summary: summarize(summary) })];
        }
        return [];
      }
      case "turn.completed":
      case "turn.finalized": {
        this.lastUsage = codexUsage(ev.usage);
        const text = this.sb;
        this.sb = "";
        const frames = [];
        if (text.trim()) {
          frames.push(messageCompleted({ role: "assistant", blocks: [textBlock(text)], usage: this.lastUsage }));
        }
        frames.push({ type: REC.USAGE, scope: "turn", ...(this.lastUsage ?? {}) });
        return frames;
      }
      case "turn.failed":
        return []; // surfaced via process exit + host error handling
      default:
        return [];
    }
  }
}

/** Map codex turn usage (OpenAI snake_case) onto the §7.5 shape. */
export function codexUsage(u) {
  if (!u || typeof u !== "object") return null;
  const usage = normalizeUsage({
    input: u.input_tokens ?? 0,
    output: u.output_tokens ?? 0,
    cacheRead: u.cached_input_tokens ?? 0,
    reasoning: u.reasoning_output_tokens ?? 0,
    totalTokens: u.total_tokens ?? 0,
    provenance: "measured",
  });
  return usage;
}

/**
 * CodexAdapter — one codex exec process per viewer message.
 * deps.spawn lets tests inject a fake `codex` (fixture replay).
 */
export class CodexAdapter {
  constructor({ cwd = process.cwd(), env = process.env, spawnFn = spawn } = {}) {
    this.cwd = cwd;
    this.env = env;
    this.spawnFn = spawnFn;
    this.threadId = null; // codex thread/session id (first-run event)
    this.mapper = null;
  }

  /**
   * Run one turn; sinks.emit receives host frames. Resolves with the
   * turn's usage (null when codex reported none).
   */
  turn(text, { emit, signal } = {}) {
    return new Promise((resolve, reject) => {
      const args = this.threadId
        ? ["exec", "resume", this.threadId, "--json", "--skip-git-repo-check"]
        : ["exec", "--json", "--skip-git-repo-check"];
      if (this.env.SOLTI_SESSION_MODEL && !this.env.SOLTI_SESSION_MODEL.includes("/")) {
        args.push("-m", this.env.SOLTI_SESSION_MODEL);
      }
      args.push(text); // positional prompt
      this.mapper = new CodexStreamMapper();
      const mapper = this.mapper;
      const child = this.spawnFn("codex", args, {
        cwd: this.cwd,
        env: this.env,
        stdio: ["ignore", "pipe", "pipe"],
        signal,
      });
      let usage = null;
      let turnClosed = false;
      let stderr = [];
      child.stdout.setEncoding("utf8");
      let buffer = "";
      child.stdout.on("data", (chunk) => {
        buffer += chunk;
        let idx;
        while ((idx = buffer.indexOf("\n")) >= 0) {
          const line = buffer.slice(0, idx);
          buffer = buffer.slice(idx + 1);
          for (const frame of mapper.feed(line)) {
            if (frame.type === REC.USAGE && frame.scope === "turn") turnClosed = true;
            if (frame.type === REC.COMPLETED && frame.usage) usage = frame.usage;
            emit(frame);
          }
        }
      });
      child.stderr.setEncoding("utf8");
      child.stderr.on("data", (chunk) => {
        stderr.push(chunk);
        if (stderr.join("").length > 16 * 1024) stderr = [stderr.join("").slice(-8192)];
      });
      child.on("error", (err) => reject(err));
      child.on("close", (code) => {
        if (mapper.threadId) this.threadId = mapper.threadId;
        if (code === 0 || turnClosed) {
          resolve(usage);
        } else {
          reject(new Error(`codex exited ${code}: ${stderr.join("").trim().slice(-400)}`));
        }
      });
    });
  }

  async dispose() {}
}
