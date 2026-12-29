// Host loop tests: record routing, turn queueing, adapter selection —
// against a scripted fake adapter (no agent SDK/CLI required).
// Run: node --test deploy/agent-image/host/
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { readFileSync } from "node:fs";
import { PassThrough } from "node:stream";
import { Host, selectAdapter, stageImage } from "./host.mjs";
import { REC, errorFrame, messageCompleted, sessionState, textBlock } from "./protocol.mjs";

/** Scripted adapter: replays frames per turn, resolves on settle. */
class FakeAdapter {
  constructor() {
    this.turns = [];
    this.settle = null;
  }
  async turn(text, { emit }) {
    this.turns.push(text);
    await new Promise((resolve) => {
      this.settle = () => resolve();
      this.emit = emit;
    });
  }
  /** Test helper: the scripted turn emits + settles. */
  finish(frames) {
    for (const f of frames) this.emit(f);
    this.settle();
  }
  async dispose() {}
}

function framesOf(host) {
  const out = new PassThrough();
  const chunks = [];
  out.on("data", (c) => chunks.push(c));
  return { out, frames: () => Buffer.concat(chunks).toString().trim().split("\n").filter(Boolean).map((l) => JSON.parse(l)) , host: new Host(host, { out }) };
}

test("send routes to the adapter; completed + state frames emitted", async () => {
  const adapter = new FakeAdapter();
  const { host, frames } = framesOf(adapter);
  host.handleRecord({ type: "send", text: "do the thing" });
  assert.equal(adapter.turns[0], "do the thing");
  adapter.finish([messageCompleted({ role: "assistant", blocks: [textBlock("done")], usage: null })]);
  await new Promise((r) => setImmediate(r));
  const got = frames();
  assert.deepEqual(got.map((f) => f.type), [REC.COMPLETED]);
  assert.equal(got[0].content.blocks[0].text, "done");
});

test("mid-turn sends queue and drain sequentially", async () => {
  const adapter = new FakeAdapter();
  const { host, frames } = framesOf(adapter);
  host.handleRecord({ type: "send", text: "first" });
  host.handleRecord({ type: "send", text: "second" });
  assert.equal(adapter.turns.length, 1); // second queued, not started
  adapter.finish([]); // settle first turn
  await new Promise((r) => setImmediate(r));
  assert.equal(adapter.turns.length, 2); // second started after settle
  adapter.finish([sessionState({ status: "ready", turnState: "idle" })]);
  await new Promise((r) => setImmediate(r));
  const types = frames().map((f) => f.type);
  assert.ok(types.includes(REC.SESSION_STATE));
});

test("turn failures surface as an assistant error message + idle state", async () => {
  const failing = {
    async turn() {
      throw new Error("no credentials");
    },
    async dispose() {},
  };
  const out = new PassThrough();
  const chunks = [];
  out.on("data", (c) => chunks.push(c));
  const host = new Host(failing, { out });
  host.handleRecord({ type: "send", text: "hi" });
  await new Promise((r) => setImmediate(r));
  const got = Buffer.concat(chunks).toString().trim().split("\n").map((l) => JSON.parse(l));
  assert.deepEqual(got.map((f) => f.type), [REC.COMPLETED, REC.SESSION_STATE]);
  assert.match(got[0].content.blocks[0].text, /Error: no credentials/);
  assert.equal(got[1].turnState, "idle");
});

test("empty sends answer with an error record, never a turn", async () => {
  const adapter = new FakeAdapter();
  const { host, frames } = framesOf(adapter);
  host.handleRecord({ type: "send", text: "   " });
  const got = frames();
  assert.deepEqual(got.map((f) => f.type), [REC.ERROR]);
  assert.equal(adapter.turns.length, 0);
});

test("unknown record types are ignored (forward compat)", async () => {
  const adapter = new FakeAdapter();
  const { host, frames } = framesOf(adapter);
  host.handleRecord({ type: "future_thing", x: 1 });
  host.handleRecord(null); // noise
  assert.deepEqual(frames(), []);
});

test("drainStdin parses lines and closes the host", async () => {
  const adapter = new FakeAdapter();
  const { host } = framesOf(adapter);
  const input = new PassThrough();
  const drained = host.drainStdin(input);
  input.write('{"type":"send","text":"from stdin"}\n');
  input.write("not json at all\n");
  input.end();
  await drained;
  assert.equal(host.closed, true);
  assert.equal(adapter.turns[0], "from stdin");
});

test("adapter selection: env override wins, then pi/claude/codex", async () => {
  assert.equal(selectAdapter({ SOLTI_TIER2_AGENT: "claude" }), "claude");
  assert.equal(selectAdapter({ SOLTI_TIER2_AGENT: "codex" }), "codex");
  // No pi SDK global install in CI; no CLIs on the test PATH.
  const none = selectAdapter({});
  assert.ok(none === null || ["pi", "claude", "codex"].includes(none));
});

test("stageImage writes under the workspace .solti/staged/ with a stage-relative path", async () => {
  const dir = mkdtempSync(join(tmpdir(), "solti-stage-"));
  const b64 = Buffer.from("png-bytes").toString("base64");
  const rel = stageImage(b64, "image/png", dir);
  assert.equal(rel, ".solti/staged/" + rel.split("/").pop());
  assert.ok(rel.startsWith("stage:") === false);
  const abs = join(dir, rel);
  assert.equal(readFileSync(abs).toString(), "png-bytes");
});
