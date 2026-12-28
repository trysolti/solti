---
title: "Key concepts"
description: "Session templates, agent sessions, cron agent sessions, workspaces, and chat.jsonl."
sidebar_position: 4
---

# Key concepts

## Session template

A **session template** is the declarative description of an agent session: `prompt`, optional `system_prompt`, `model_provider`, `model`, container `image`, optional `env` (sealed at rest with AES-256-GCM, spec §12), optional `vm` shape hint, and `timeout_seconds`. Templates are JSON payloads on the session-creation APIs and on cron agent sessions (spec §6.2, §9.2) — see [Session templates](../concepts/session-templates).

## Agent session

An **agent session** is one execution of a template on a dedicated VM. It moves through the states `scheduled → provisioning → booting → running → (turn_running ↔ idle) → tearing_down → completed | failed | canceled` (spec §7.1). The scheduler provisions the VM, the VM bootstraps with a one-time token, the session runs inside a container, and teardown syncs the workspace and transcript before the row closes. See [VM lifecycle](../concepts/vm-lifecycle).

## Cron agent session

A **cron agent session** pairs a timezone-aware cron expression with a session template. When the schedule is due, the scheduler spawns a linked agent session; the prompt is **auto-dispatched when the VM's tunnel connects**, not at spawn time. Concurrency policies (`forbid`, `allow`, `replace`) decide what happens when a previous run is still active (spec §9.1). See [Cron agent sessions](../concepts/cron-agent-sessions).

## Workspace

A **workspace** is the working volume a session operates on, backed by the configured storage provider. `workspace_volumes` are either `persistent` (reused across runs of a cron session) or `ephemeral` (fresh per run, deleted after the post-run sync) (spec §6.2, §9.1). Terminal states trigger a workspace sync — workspace volume plus `chat.jsonl` — before the session closes (spec §7.1).

## chat.jsonl

`chat.jsonl` is the per-session transcript of the agent conversation. The scheduler syncs it to storage at the end of every session; cron runs store it at `{workspace}/cron-runs/{runId}/chat.jsonl`, and the transcript endpoint returns a presigned URL to it (spec §9.1, §9.3). `session_events` rows provide the indexed, append-only view for browsing (spec §6.2).

## Where to go next

- [Platform overview](./platform-overview) for the big picture, or [Architecture](./architecture) for the components.
- [Quickstart](../getting-started/quickstart) to run your first session.
