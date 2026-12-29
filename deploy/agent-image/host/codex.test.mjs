// Codex adapter tests against codex exec --json event fixtures (the
// same shapes the W11 harness codexParser consumes): thread id capture
// from thread.started / session.created, agent_message accumulation →
// one authoritative completed, command_execution chips, turn.completed
// usage, and `exec resume <id>` on continuation turns.
// Run: node --test deploy/agent-image/host/*.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { CodexAdapter, CodexStreamMapper, codexUsage } from "./adapters/codex.mjs";
import { REC } from "./protocol.mjs";

const FIXTURE = [
  JSON.stringify({ type: "thread.started", thread_id: "thd-123" }),
  JSON.stringify({ type: "turn.started" }),
  JSON.stringify({
    type: "item.completed",
    item: { type: "command_execution", command: "pytest -q", exit_code: 0, aggregated_output: "3 passed" },
  }),
  JSON.stringify({ type: "item.completed", item: { type: "agent_message", text: "Tests pass." } }),
  JSON.stringify({
    type: "turn.completed",
    usage: { input_tokens: 200, cached_input_tokens: 50, output_tokens: 30, reasoning_output_tokens: 8 },
  }),
];

/** A fake codex child that replays scripted lines then exits. */
function fakeChild(lines, exitCode = 0) {
  const child = new EventEmitter();
  child.stdin = { write() {}, end() {} };
  child.stdout = new PassThrough();
  child.stderr = new PassThrough();
  setImmediate(() => {
    for (const line of lines) child.stdout.write(line + "\n");
    child.stdout.end();
    child.emit("close", exitCode);
  });
  return child;
}

test("codex mapper: thread id, shell chip, completed + turn usage frame", () => {
  const mapper = new CodexStreamMapper();
  const frames = FIXTURE.flatMap((l) => mapper.feed(l));
  assert.equal(mapper.threadId, "thd-123");
  const types = frames.map((f) => f.type);
  assert.deepEqual(types, [REC.TOOL_UPDATE, REC.COMPLETED, REC.USAGE]);
  assert.equal(frames[0].tool, "shell");
  assert.match(frames[0].summary, /pytest -q/);
  assert.equal(frames[1].content.blocks[0].text, "Tests pass.");
  const usage = frames[1].usage;
  assert.equal(usage.input, 200);
  assert.equal(usage.cacheRead, 50);
  assert.equal(usage.reasoning, 8);
  assert.equal(usage.totalTokens, 288);
  assert.equal(usage.provenance, "measured");
  assert.equal(frames[2].scope, "turn");
});

test("codex mapper: legacy session.created also captured", () => {
  const mapper = new CodexStreamMapper();
  mapper.feed(JSON.stringify({ type: "session.created", session_id: "old-1" }));
  assert.equal(mapper.threadId, "old-1");
});

test("codexUsage: null without a usage object", () => {
  assert.equal(codexUsage(null), null);
  assert.equal(codexUsage({ input_tokens: 4 }).input, 4);
});

test("codex adapter: first turn exec --json, continuation exec resume <id>", async () => {
  const calls = [];
  const adapter = new CodexAdapter({
    env: {},
    spawnFn: (cmd, args) => {
      calls.push({ cmd, args });
      return fakeChild(FIXTURE);
    },
  });
  const frames = [];
  await adapter.turn("first", { emit: (f) => frames.push(f) });
  await adapter.turn("second", { emit: (f) => frames.push(f) });
  assert.deepEqual(calls[0].args.slice(0, 2), ["exec", "--json"]);
  assert.equal(calls[0].args[calls[0].args.length - 1], "first");
  assert.deepEqual(calls[1].args.slice(0, 3), ["exec", "resume", "thd-123"]);
  assert.equal(calls[1].args[calls[1].args.length - 1], "second");
  assert.ok(calls[1].args.includes("--json"));
  assert.ok(frames.some((f) => f.type === REC.COMPLETED && f.usage));
});

test("codex adapter: turn.failed without usage closes non-zero (host surfaces)", async () => {
  const adapter = new CodexAdapter({
    env: {},
    spawnFn: () =>
      fakeChild([JSON.stringify({ type: "thread.started", thread_id: "t" }), JSON.stringify({ type: "turn.failed", error: "boom" })], 1),
  });
  await assert.rejects(adapter.turn("x", { emit: () => {} }), /exited 1/);
});
