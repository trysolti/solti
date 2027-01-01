// Claude Code tier-2 adapter: one `claude -p --output-format
// stream-json` process per viewer message, resuming claude's own
// session after the first turn (--resume <sessionId>; the session id
// comes from the first run's init/system event). No resume state
// beyond claude's session files in the workspace — claude owns its
// context. Usage comes from the result events (measured, §7.5);
// provider-reported total_cost_usd rides the cost block.
//
// The invocation mirrors the W11 print-mode preset (claude -p
// --output-format stream-json) so transcript parity holds across tiers.

import { spawn } from "node:child_process";
import {
  REC,
  messageCompleted,
  normalizeUsage,
  stagedImageBlock,
  summarize,
  textBlock,
  toolUpdate,
} from "../protocol.mjs";

/**
 * Map one stream-json line to host frames (pure; fixture-tested).
 * Assistant text accumulates across `assistant` events until the
 * `result` event closes the turn with one authoritative completed.
 */
export class ClaudeStreamMapper {
  constructor({ stageImage = null } = {}) {
    this.sb = "";
    this.sessionId = null;
    this.openTool = null;
    this.stageImage = stageImage;
  }

  feed(line) {
    let ev;
    try {
      ev = JSON.parse(line);
    } catch {
      return [];
    }
    switch (ev.type) {
      case "system":
        if (ev.subtype === "init" && typeof ev.session_id === "string") {
          this.sessionId = ev.session_id;
        }
        return [];
      case "assistant": {
        const content = ev.message?.content ?? [];
        const frames = [];
        for (const block of content) {
          if (block.type === "text" && block.text) {
            if (this.sb) this.sb += "\n";
            this.sb += block.text;
          } else if (block.type === "tool_use") {
            this.openTool = block.name ?? "tool";
            frames.push(
              toolUpdate({
                tool: this.openTool,
                phase: "start",
                summary: summarize(block.input),
              }),
            );
          } else if (block.type === "image" && block.source?.data && this.stageImage) {
            // Assistant-produced images arrive inline base64; the
            // container cannot presign, so stage to the workspace and
            // hand the harness a stage: ref (uploaded there).
            const path = this.stageImage(block.source.data, block.source.media_type);
            if (path) {
              frames.push(
                messageCompleted({ role: "assistant", blocks: [stagedImageBlock(path, block.source.media_type)], usage: null }),
              );
            }
          }
        }
        return frames;
      }
      case "user":
        // Tool results ride user messages in stream-json: close the
        // open tool chip (best-effort; tool.update is ephemeral).
        if (this.openTool) {
          const tool = this.openTool;
          this.openTool = null;
          return [toolUpdate({ tool, phase: "end", summary: "done" })];
        }
        return [];
      case "result": {
        const text = this.sb || ev.result || "";
        this.sb = "";
        const usage = claudeUsage(ev);
        const frames = [];
        if (text.trim()) {
          frames.push(messageCompleted({ role: "assistant", blocks: [textBlock(text)], usage }));
        }
        return frames;
      }
      default:
        return [];
    }
  }
}

/** Map a result event's usage onto the §7.5 shape (last-reported wins). */
export function claudeUsage(ev) {
  const u = ev?.usage ?? {};
  if (!ev || (u.input_tokens === undefined && !ev.total_cost_usd)) return null;
  const usage = normalizeUsage({
    input: u.input_tokens ?? 0,
    output: u.output_tokens ?? 0,
    cacheRead: u.cache_read_input_tokens ?? 0,
    cacheWrite: u.cache_creation_input_tokens ?? 0,
    provenance: "measured",
  });
  if (typeof ev.total_cost_usd === "number" && ev.total_cost_usd > 0) {
    usage.cost = { total: ev.total_cost_usd, totalFromProvider: true };
  }
  return usage;
}

/**
 * ClaudeAdapter — one claude process per viewer message.
 * deps.spawn lets tests inject a fake `claude` (fixture replay).
 */
export class ClaudeAdapter {
  constructor({ cwd = process.cwd(), env = process.env, spawnFn = spawn, stageImage = null } = {}) {
    this.cwd = cwd;
    this.env = env;
    this.spawnFn = spawnFn;
    this.stageImage = stageImage;
    this.sessionId = null; // claude's own session id (first-run init)
    this.mapper = null;
  }

  /**
   * Run one turn; sinks.emit receives host frames. Resolves with the
   * turn's usage (null when claude reported none).
   */
  turn(text, { emit, signal } = {}) {
    return new Promise((resolve, reject) => {
      // --verbose is mandatory with -p + stream-json (live leg finding,
      // G-HARNESS) — matches the tier-1 claude preset invocation.
      const args = ["-p", "--output-format", "stream-json", "--verbose"];
      if (this.sessionId) args.push("--resume", this.sessionId);
      if (this.env.SOLTI_SESSION_MODEL && !this.env.SOLTI_SESSION_MODEL.includes("/")) {
        args.push("--model", this.env.SOLTI_SESSION_MODEL);
      }
      this.mapper = new ClaudeStreamMapper({ stageImage: this.stageImage });
      const mapper = this.mapper;
      const child = this.spawnFn("claude", args, {
        cwd: this.cwd,
        env: this.env,
        stdio: ["pipe", "pipe", "pipe"],
        signal,
      });
      let usage = null;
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
        if (mapper.sessionId) this.sessionId = mapper.sessionId;
        if (code === 0 || usage !== null) {
          resolve(usage);
        } else {
          reject(new Error(`claude exited ${code}: ${stderr.join("").trim().slice(-400)}`));
        }
      });
      // Prompt via stdin (print mode reads stdin to EOF).
      child.stdin.write(text + "\n");
      child.stdin.end();
    });
  }

  async dispose() {}
}
