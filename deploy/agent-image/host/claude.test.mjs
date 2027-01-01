// Claude adapter tests against the W11 stream-json fixtures (the same
// shapes the harness claudeParser consumes): init session id capture,
// resume arg, text accumulation → one authoritative completed, tool
// chips, usage + provider cost, resume flag on the second turn.
// Run: node --test deploy/agent-image/host/*.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { ClaudeAdapter, ClaudeStreamMapper, claudeUsage } from "./adapters/claude.mjs";
import { REC } from "./protocol.mjs";

const FIXTURE = [
  JSON.stringify({ type: "system", subtype: "init", session_id: "sess-claude-1" }),
  JSON.stringify({
    type: "assistant",
    message: { content: [{ type: "text", text: "Looking" }] },
  }),
  JSON.stringify({
    type: "assistant",
    message: { content: [{ type: "tool_use", id: "t1", name: "bash", input: { command: "ls -la" } }] },
  }),
  JSON.stringify({ type: "user", message: { content: [{ type: "tool_result", tool_use_id: "t1" }] } }),
  JSON.stringify({ type: "assistant", message: { content: [{ type: "text", text: "All green." }] } }),
  JSON.stringify({
    type: "result",
    subtype: "success",
    result: "unused when text accumulated",
    usage: { input_tokens: 120, output_tokens: 45, cache_read_input_tokens: 10, cache_creation_input_tokens: 2 },
    total_cost_usd: 0.012,
  }),
];

/** A fake claude child that replays scripted lines then exits. */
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

test("claude mapper: init id, tool chips, one completed with measured usage", () => {
  const mapper = new ClaudeStreamMapper();
  const frames = FIXTURE.flatMap((l) => mapper.feed(l));
  assert.equal(mapper.sessionId, "sess-claude-1");
  const types = frames.map((f) => f.type);
  assert.deepEqual(types, [REC.TOOL_UPDATE, REC.TOOL_UPDATE, REC.COMPLETED]);
  const chip = frames[0];
  assert.equal(chip.tool, "bash");
  assert.equal(chip.phase, "start");
  assert.match(chip.summary, /ls -la/);
  const completed = frames[2];
  assert.equal(completed.role, "assistant");
  assert.equal(completed.content.blocks[0].text, "Looking\nAll green.");
  const usage = completed.usage;
  assert.equal(usage.input, 120);
  assert.equal(usage.output, 45);
  assert.equal(usage.cacheRead, 10);
  assert.equal(usage.cacheWrite, 2);
  assert.equal(usage.totalTokens, 177);
  assert.equal(usage.provenance, "measured");
  assert.equal(usage.cost.total, 0.012);
  assert.equal(usage.cost.totalFromProvider, true);
});

test("claude mapper: result text used when no assistant text arrived", () => {
  const mapper = new ClaudeStreamMapper();
  const frames = mapper.feed(
    JSON.stringify({ type: "result", subtype: "success", result: "final answer", usage: { input_tokens: 1 } }),
  );
  assert.equal(frames[0].content.blocks[0].text, "final answer");
});

test("claudeUsage: null when nothing reported", () => {
  assert.equal(claudeUsage(null), null);
  assert.equal(claudeUsage({ type: "result" }), null);
  assert.equal(claudeUsage({ type: "result", total_cost_usd: 0.5 }).input, 0);
});

test("claude adapter: resume flag rides the second turn; prompt rides stdin", async () => {
  const calls = [];
  const adapter = new ClaudeAdapter({
    env: {},
    spawnFn: (cmd, args, opts) => {
      calls.push({ cmd, args, opts });
      return fakeChild(FIXTURE);
    },
  });
  const frames = [];
  await adapter.turn("first message", { emit: (f) => frames.push(f) });
  await adapter.turn("second message", { emit: (f) => frames.push(f) });
  assert.equal(calls[0].args.join(" "), "-p --output-format stream-json --verbose");
  assert.match(calls[1].args.join(" "), /^-p --output-format stream-json --verbose --resume sess-claude-1/);
  assert.ok(frames.some((f) => f.type === REC.COMPLETED && f.usage));
});

test("claude adapter: non-zero exit without usage rejects (host surfaces it)", async () => {
  const adapter = new ClaudeAdapter({
    env: {},
    spawnFn: () => fakeChild(['{"type":"system","subtype":"init"}'], 1),
  });
  await assert.rejects(adapter.turn("x", { emit: () => {} }), /exited 1/);
});
