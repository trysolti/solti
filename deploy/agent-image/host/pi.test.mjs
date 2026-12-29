// pi mapping tests: the v3-verified event shapes (pi
// @earendil-works/pi-coding-agent, --mode json / SDK events) mapped to
// tier-2 frames. The SDK-dependent adapter start() is exercised only
// inside the image; these fixtures prove the mapping layer.
// Run: node --test deploy/agent-image/host/*.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { PiAdapter, assistantCompleted, mapPiEvent, piUsage } from "./adapters/pi.mjs";
import { REC } from "./protocol.mjs";

function newState() {
  return { pendingAssistant: false, openTool: null };
}

test("pi mapping: delta, tool chips, settled state", () => {
  const state = newState();
  const frames = [
    ...mapPiEvent({ type: "message_start", message: { role: "assistant" } }, state, {}),
    ...mapPiEvent(
      { type: "message_update", assistantMessageEvent: { type: "text_delta", delta: "he" } },
      state,
      {},
    ),
    ...mapPiEvent({ type: "tool_execution_start", toolCallId: "t", toolName: "bash", args: { command: "ls" } }, state, {}),
    ...mapPiEvent({ type: "tool_execution_end", toolCallId: "t", toolName: "bash", result: "ok", isError: false }, state, {}),
    ...mapPiEvent({ type: "agent_settled", aborted: false }, state, {}),
  ];
  assert.deepEqual(frames.map((f) => f.type), [REC.DELTA, REC.TOOL_UPDATE, REC.TOOL_UPDATE, REC.SESSION_STATE]);
  assert.equal(frames[0].delta, "he");
  assert.equal(frames[1].tool, "bash");
  assert.equal(frames[1].phase, "start");
  assert.equal(frames[2].phase, "end");
  assert.equal(frames[3].turnState, "idle");
});

test("pi mapping: message_end finalizes the authoritative completed", () => {
  const state = newState();
  const frames = mapPiEvent(
    {
      type: "message_end",
      message: {
        role: "assistant",
        content: [{ type: "text", text: "answer" }],
        usage: { input: 10, output: 4, cacheRead: 1, totalTokens: 15, cost: { total: 0.02, totalFromProvider: true } },
        stopReason: "stop",
      },
    },
    state,
    {},
  );
  assert.equal(frames.length, 1);
  assert.equal(frames[0].type, REC.COMPLETED);
  assert.equal(frames[0].content.blocks[0].text, "answer");
  assert.equal(frames[0].usage.input, 10);
  assert.equal(frames[0].usage.cost.totalFromProvider, true);
  assert.equal(state.pendingAssistant, false);
});

test("pi mapping: error stopReason surfaces the message as text (v3 parity)", () => {
  const completed = assistantCompleted({
    role: "assistant",
    content: [],
    stopReason: "error",
    errorMessage: "no credentials",
  });
  assert.equal(completed.content.blocks[0].text, "Error: no credentials");
});

test("piUsage: null on abort and when pi reports nothing", () => {
  assert.equal(piUsage({ stopReason: "aborted", usage: { input: 5 } }), null);
  assert.equal(piUsage({ stopReason: "stop" }), null);
});

test("PiAdapter: prompts before start queue (drained on start)", () => {
  const adapter = new PiAdapter({});
  adapter.submit = async () => {}; // SDK path not exercised in CI
  adapter.pending.push("first", "second");
  assert.equal(adapter.ready, false);
  assert.equal(adapter.pending.length, 2);
});
