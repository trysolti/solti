---
title: "Interactive sessions"
description: "The tier ladder, the tier-2 chat contract (protocol v2), hosts, and the usage/budget interplay — viewers chat with a live session mid-run."
sidebar_position: 6
---

# Interactive sessions

Tier 0/1 sessions are **one-shot processes**: viewers watch stdout live but cannot talk to the agent. Tier 2 adds an **in-container chat host**, so viewers send messages **mid-run** (human-in-the-loop).

## The contract ladder (§7.5)

| Tier | Container requirement | Gets |
| --- | --- | --- |
| 0 — generic stdio | nothing (any image) | prompt on stdin + `SOLTI_PROMPT`; stdout → viewer + transcript (estimated usage) |
| 1 — presets | nothing (known agent) | structured transcript + measured usage: `pi`, Claude Code, `codex` |
| 2 — in-container chat server | opt-in; speaks the Solti chat contract | full interactivity (multi-turn viewer chat) |

## Opting in

Set the template field **`tier`** (§6.2):

- **`auto`** (default) — tier 0/1 stdio, unchanged. The harness keeps one safety: if the container emits a tier-2 `session.state` frame on stdout, the harness steps down from stdio driving and starts routing chat frames (a container can self-upgrade without a template change).
- **`interactive`** — tier-2 from spawn: the harness sets **`SOLTI_TIER2=1`** in the container env, invokes the image's chat host (the reference agent image ships one at `/opt/solti/host/host.mjs`), keeps stdin open for the whole run, and routes viewer frames end-to-end.

Other images participate by reacting to `SOLTI_TIER2=1` in their own entrypoint (or an explicit `entrypoint` override); the harness only needs the two contract behaviors: records on stdout, `send` records consumed from stdin.

## Who does what

```
viewer ⇄ session-gateway (/view relay) ⇄ harness (VM) ⇄ tier-2 host (container) ⇄ agent
```

- **The harness** keeps every VM-plane duty (§7.2 callbacks, heartbeats, workspace sync, teardown) **and remains the single `chat.jsonl` writer**: `message.completed` records are authoritative and become the next transcript line with the harness-assigned `seq`; the host never persists and never assigns seqs.
- **The harness** serves `sync` replays from the local transcript, answers `ping`, mirrors the host's `turnState` into the heartbeat (§8 idle-kill suppression during turns, §9.1), and folds host usage into the §9.4 turn-boundary budget reports.
- **The host** drives the agent adapter and emits records.

## Protocol reference (protocol_version 2)

One JSON record per WebSocket text frame. Connect to the session-gateway viewer relay: `wss://<host>/view?session=<sessionId>&token=<access JWT>` (browser clients use the query fallback; header-capable clients send `Authorization: Bearer`). Forward compatibility: **clients must ignore record types they do not know** (and unknown fields on known records).

### Client → server records

| Record | Purpose |
| --- | --- |
| `send` | Enqueue a user message (`{"type":"send","text":"…"}`). The harness assigns the `seq` and echoes `message.accepted`. |
| `sync` | Replay of transcript messages after a sequence (`{"type":"sync","fromSeq":42}`) — initial load and reconnect catch-up. The replay arrives as `message.completed` records (with `role`), then live records resume. |
| `ping` | Transport keepalive only. Does **not** reset the §8 idle countdown. |
| `protocol_version` | Optional first-frame version announcement. |

### Server → client records

| Record | Purpose | Fields |
| --- | --- | --- |
| `session.state` | Status/idle bookkeeping — first record of a connection and on every change. | `status`, `turnState` (`turn_running` \| `idle`), `idleDeadlineAt`, `model`, `protocol_version`, `chat_format_version` |
| `message.accepted` | Echo confirming the sender's message was enqueued. | `seq` |
| `message.delta` | Streaming text chunk for the message being produced. **Advisory.** | `seq`, `delta` |
| `message.completed` | Finalized message — **authoritative**; this exact object becomes the next `chat.jsonl` line and supersedes any deltas. | `seq`, `role`, `content` (typed blocks), `usage` |
| `tool.update` | Ephemeral tool visibility; **never persisted**. | `seq`, `tool`, `phase` (`start`\|`update`\|`end`), `summary` |
| `usage` | Turn-boundary usage snapshot (harness → viewers, budget feed). | pi Usage shape + `scope`, `provenance` |
| `error` | Error report. | `code`, `message` |

**Content blocks (chat.jsonl v2):** `content` is `{"blocks":[…]}` with `{"type":"text","text":"<markdown>"}`, `{"type":"image","ref":"<object key>","mime":"image/png"}`, `{"type":"file","ref":"<object key>","name":"report.pdf"}`. Images/files are **stored as objects, never inline base64** (§7.5): the tier-2 host stages attachments in the workspace and the harness uploads them mid-run via the §7.5 artifact channel, rewriting `stage:` refs to object keys.

**Reconnect and sync:** reconnect → read the first `session.state` (carries the versions) → `sync {fromSeq: <last seq you rendered>}` → render the replayed `message.completed` records by seq. Treat deltas as advisory and `completed` as authoritative and you are replay-tolerant by construction: a replay may deliver a `completed` whose deltas you never saw, and a concurrent viewer's replay tail may re-deliver lines you already have — rendering by seq makes that a no-op.

## Hosts

| Host | Mechanism | Resume |
| --- | --- | --- |
| **pi** (default) | pinned SDK in-process (`@earendil-works/pi-coding-agent`) | `SessionManager.continueRecent` over the workspace-persisted pi state — full-context resume |
| **claude** | `claude -p --output-format stream-json --verbose` per viewer message | `--resume <sessionId>` from the first run's init event (claude's own session files) |
| **codex** | `codex exec --json --skip-git-repo-check` per viewer message | `codex exec resume <threadId> --json --skip-git-repo-check` (verified in codex-rs `exec` CLI: `ResumeArgs` with a positional session id / `--last`) |

Selection order: `SOLTI_TIER2_AGENT` env, then pi SDK → claude CLI → codex CLI. Usage provenance is **measured** for all three (usage from pi messages / claude result events / codex `turn.completed`); provider-reported costs ride `usage.cost.totalFromProvider`.

## Usage and budgets (§9.4)

The host's per-message usage folds into the same cumulative snapshot tier 0/1 uses; the harness posts it to `/internal/vm/metrics` **at turn boundaries only** (`turn_running → idle` transitions or `usage` records with `scope: "turn"`). Budget enforcement, W12 guardrails, and W14 digests observe tier-2 sessions exactly like tier 0/1 — nothing mid-turn, `provenance` mandatory.

## Limits

- Concurrent viewers per session: 10 (the gateway room cap).
- Mid-turn sends queue in the host (bounded at 100; overflow answers `error {code:"send_queue_full"}`).
- Chat presence is **not** session activity: ten silent viewers never keep a session alive — the §8 15-minute no-viewer idle kill still applies between turns.

## Related

- [Session templates](./session-templates) — the `tier` field.
- [VM lifecycle](./vm-lifecycle) — what happens when the session exits.
- [Cron agent sessions](./cron-agent-sessions) — turn-boundary budgets apply to cron runs too.
