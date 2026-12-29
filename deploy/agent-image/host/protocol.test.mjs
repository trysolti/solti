// Tier-2 protocol unit tests: record builders/parsers, usage
// normalization, staging refs. Run: node --test deploy/agent-image/host/
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  CHAT_FORMAT_VERSION,
  PROTOCOL_VERSION,
  REC,
  errorFrame,
  messageCompleted,
  messageDelta,
  normalizeUsage,
  parseRecord,
  sessionState,
  stagedImageBlock,
  summarize,
  textBlock,
  toolUpdate,
  usageFrame,
} from "./protocol.mjs";

test("record builders carry the v2 vocabulary", () => {
  const st = sessionState({ status: "ready", turnState: "turn_running", model: "m" });
  assert.equal(st.type, REC.SESSION_STATE);
  assert.equal(st.turnState, "turn_running");

  const completed = messageCompleted({ role: "assistant", blocks: [textBlock("hi")], usage: null });
  assert.equal(completed.type, REC.COMPLETED);
  assert.deepEqual(completed.content.blocks, [{ type: "text", text: "hi" }]);
  assert.equal(completed.usage, null);
  assert.equal(completed.seq, undefined); // the harness assigns seqs

  assert.equal(messageDelta("d").type, REC.DELTA);
  assert.equal(toolUpdate({ tool: "bash", phase: "start" }).type, REC.TOOL_UPDATE);
  assert.equal(errorFrame("code", "msg").type, REC.ERROR);
  const usage = usageFrame({ usage: normalizeUsage({ input: 1, output: 2 }), scope: "turn" });
  assert.equal(usage.type, REC.USAGE);
  assert.equal(usage.scope, "turn");
});

test("parseRecord ignores non-JSON stdin noise and bad records", () => {
  assert.equal(parseRecord("pi banner v1"), null);
  assert.equal(parseRecord('{"noType":1}'), null);
  assert.equal(parseRecord("{broken"), null);
  const rec = parseRecord('{"type":"send","text":"hello"}');
  assert.equal(rec.type, "send");
  assert.equal(rec.text, "hello");
});

test("normalizeUsage derives totalTokens and pins provenance", () => {
  const u = normalizeUsage({ input: 10, output: 5, cacheRead: 3 });
  assert.equal(u.totalTokens, 18);
  assert.equal(u.provenance, "measured");
  const est = normalizeUsage({ input: 1, provenance: "estimated" });
  assert.equal(est.provenance, "estimated");
});

test("staged image blocks use the stage: ref convention", () => {
  const block = stagedImageBlock(".solti/staged/img.png", "image/jpeg");
  assert.equal(block.type, "image");
  assert.equal(block.ref, "stage:.solti/staged/img.png");
  assert.equal(block.mime, "image/jpeg");
});

test("summarize bounds long tool output", () => {
  assert.equal(summarize("ok"), "ok");
  const long = "x".repeat(500);
  assert.ok(summarize(long).length <= 300);
});

test("protocol version constants match the harness (2)", () => {
  assert.equal(PROTOCOL_VERSION, 2);
  assert.equal(CHAT_FORMAT_VERSION, 2);
});
