// Solti tier-2 chat host (solti-oss §7.5 contract ladder tier 2) —
// the in-container sibling process the W11/W16 harness routes viewer
// chat records to. Runs INSIDE the session container (the reference
// agent image starts it via its SOLTI_TIER2=1 entrypoint convention;
// the harness sets the env when the template opts in with
// `tier: "interactive"` and keeps stdin open for the run).
//
// Contract (JSONL over stdio, one record per line):
//   stdin  : send {text}  — viewer messages (initial prompt included)
//            (ping/sync/protocol_version are answered by the harness;
//             unknown records and non-JSON lines are ignored)
//   stdout : session.state | message.delta | message.completed |
//            tool.update | usage | error
//
// The host NEVER writes chat.jsonl and never assigns seqs: the harness
// remains the single transcript writer; message.completed records are
// authoritative and become the next transcript line (§7.5).
//
// Adapter selection (first match wins):
//   1. SOLTI_TIER2_AGENT env (pi | claude | codex) — explicit override
//   2. pi SDK present (@earendil-works/pi-coding-agent) — the
//      reference image default (npm -g install)
//   3. claude CLI on PATH
//   4. codex CLI on PATH
//   5. none → clean error record + exit 3 (never a fake turn)

import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import {
  REC,
  errorFrame,
  messageCompleted,
  parseRecord,
  sessionState,
  textBlock,
} from "./protocol.mjs";
import { PiAdapter } from "./adapters/pi.mjs";
import { ClaudeAdapter } from "./adapters/claude.mjs";
import { CodexAdapter } from "./adapters/codex.mjs";

// The container workspace mount (§7.5) — staged artifacts and pi
// session state live under here; the harness resolves stage: refs
// against the same workspace root.
export const WORKSPACE = "/workspace";
const MAX_QUEUED_SENDS = 100;

export function log(msg) {
  // Diagnostics go to stderr (stdout is the protocol channel).
  process.stderr.write(`[solti-host] ${msg}\n`);
}

/** Which agent adapter should drive turns. */
export function selectAdapter(env = process.env) {
  const override = (env.SOLTI_TIER2_AGENT || "").toLowerCase();
  if (override === "pi" || override === "claude" || override === "codex") return override;
  if (piSdkAvailable()) return "pi";
  if (commandOnPath("claude")) return "claude";
  if (commandOnPath("codex")) return "codex";
  return null;
}

/** pi SDK presence: the reference image installs it globally (npm -g). */
export function piSdkAvailable(env = process.env) {
  try {
    const root = execFileSync("npm", ["root", "-g"], { encoding: "utf8", env }).trim();
    return existsSync(join(root, "@earendil-works", "pi-coding-agent"));
  } catch {
    return false;
  }
}

function commandOnPath(cmd, env = process.env) {
  try {
    execFileSync("which", [cmd], { stdio: "ignore", env });
    return true;
  } catch {
    return false;
  }
}

/** Build the selected adapter. */
export function buildAdapter(kind) {
  switch (kind) {
    case "pi":
      return new PiAdapter({ cwd: WORKSPACE, env: process.env, log });
    case "claude":
      return new ClaudeAdapter({ cwd: WORKSPACE, env: process.env, stageImage });
    case "codex":
      return new CodexAdapter({ cwd: WORKSPACE, env: process.env });
    default:
      throw new Error(`unknown adapter ${kind}`);
  }
}

/**
 * Stage an inline base64 image into the workspace (.solti/staged/) and
 * return its workspace-relative path — the harness uploads staged
 * files through the §7.5 artifact channel and rewrites stage: refs.
 */
export function stageImage(dataB64, mime = "image/png", workspace = WORKSPACE) {
  const ext =
    mime === "image/jpeg" ? ".jpg" : mime === "image/webp" ? ".webp" : mime === "image/gif" ? ".gif" : ".png";
  const dir = join(workspace, ".solti", "staged");
  mkdirSync(dir, { recursive: true });
  const name = `image-${Date.now()}-${Math.random().toString(36).slice(2, 8)}${ext}`;
  writeFileSync(join(dir, name), Buffer.from(dataB64, "base64"));
  return `.solti/staged/${name}`;
}

/**
 * Host — reads records from stdin, drives the adapter one turn at a
 * time, emits frames on stdout. Sends that arrive mid-turn queue
 * (bounded; overflow answers with an error record, v3 A-13 parity).
 */
export class Host {
  constructor(adapter, { out = process.stdout } = {}) {
    this.adapter = adapter;
    this.out = out;
    this.queue = [];
    this.running = false;
    this.closed = false;
  }

  emit(frame) {
    if (this.closed) return;
    this.out.write(JSON.stringify(frame) + "\n");
  }

  /** Submit one viewer message (or the initial prompt). */
  submit(text) {
    if (this.running) {
      if (this.queue.length >= MAX_QUEUED_SENDS) {
        this.emit(errorFrame("send_queue_full", "too many queued messages; try again later"));
        return;
      }
      this.queue.push(text);
      return;
    }
    void this.runTurn(text);
  }

  async runTurn(text) {
    this.running = true;
    try {
      await this.adapter.turn(text, { emit: (f) => this.emit(f) });
    } catch (err) {
      log(`turn failed: ${err?.stack ?? err}`);
      this.emit(
        messageCompleted({
          role: "assistant",
          blocks: [textBlock(`Error: ${err?.message ?? err}`)],
          usage: null,
        }),
      );
      this.emit(sessionState({ status: "ready", turnState: "idle" }));
    }
    this.running = false;
    const next = this.queue.shift();
    if (next !== undefined && !this.closed) {
      void this.runTurn(next);
    }
  }

  /** Feed one parsed stdin record. */
  handleRecord(rec) {
    if (!rec) return; // non-JSON noise: ignored by contract
    switch (rec.type) {
      case REC.SEND:
        if (typeof rec.text === "string" && rec.text.trim()) {
          this.submit(rec.text);
        } else {
          this.emit(errorFrame("empty_send", "text must be non-empty"));
        }
        return;
      default:
        // Unknown record types MUST be ignored (forward compat, §7.5).
        return;
    }
  }

  async drainStdin(input = process.stdin) {
    input.setEncoding("utf8");
    let buffer = "";
    for await (const chunk of input) {
      buffer += chunk;
      let idx;
      while ((idx = buffer.indexOf("\n")) >= 0) {
        const line = buffer.slice(0, idx);
        buffer = buffer.slice(idx + 1);
        this.handleRecord(parseRecord(line));
      }
    }
    this.closed = true;
  }

  async stop() {
    this.closed = true;
    await this.adapter.dispose?.();
  }
}

/** Entry: select + start the adapter, announce, pump stdin. */
export async function main({ stdin = process.stdin, stdout = process.stdout } = {}) {
  const kind = selectAdapter();
  if (!kind) {
    stdout.write(
      JSON.stringify(errorFrame("no_agent_adapter", "no agent adapter available (need the pi SDK, claude, or codex)")) +
        "\n",
    );
    process.exitCode = 3;
    return;
  }
  const adapter = buildAdapter(kind);
  if (adapter.start) {
    try {
      await adapter.start();
    } catch (err) {
      stdout.write(JSON.stringify(errorFrame("adapter_start_failed", String(err?.message ?? err))) + "\n");
      process.exitCode = 3;
      return;
    }
  }
  const host = new Host(adapter, { out: stdout });
  log(`adapter ${kind} ready`);
  host.emit(sessionState({ status: "ready", turnState: "idle", model: process.env.SOLTI_SESSION_MODEL ?? "" }));
  await host.drainStdin(stdin);
  await host.stop();
}

// Execute only when run directly (tests import the pieces).
const isMain = process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href;
if (isMain) {
  main().catch((err) => {
    log(`fatal: ${err?.stack ?? err}`);
    process.exitCode = 1;
  });
}
