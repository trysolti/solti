---
title: "Session templates"
description: "The template payload: prompt, system prompt, model fields, image, tier (interactive), sealed env, VM shape hint, and timeout."
sidebar_position: 2
---

# Session templates

A **session template** is the JSON payload that fully describes an agent session. The same shape is used to create one-off agent sessions and as the `template` of a cron agent session.

## Fields

```json
{
  "prompt": "Summarize the changes in /workspace.",
  "system_prompt": "You are a careful ops assistant.",
  "model_provider": "openai",
  "model": "gpt-4.1",
  "image": "alpine:latest",
  "entrypoint": ["claude", "-p", "--output-format", "stream-json", "--verbose"],
  "args": [],
  "env": { "API_BASE": "https://example.internal" },
  "vm": { "family": "e2-standard-2", "gpu_type": "", "gpu_count": 0 },
  "timeout_seconds": 3600,
  "budget_usd": 0.5,
  "tier": "interactive"
}
```

| Field | Required | Notes |
| --- | --- | --- |
| `prompt` | yes | The session prompt. Rejected when empty. |
| `system_prompt` | no | Prepended system instruction. |
| `model_provider`, `model` | no | Which model the agent runtime calls. |
| `image` | no | Container image for the session, resolved through the configured [registry](./storage-and-registry). Defaults to the reference agent image. |
| `entrypoint` | no | Docker-style **ENTRYPOINT override** — adapt the *invocation*, not the image. When present, every element must be a non-empty string. |
| `args` | no | Docker-style **CMD** appended after `entrypoint`. When present, every element must be a non-empty string. |
| `env` | no | Session environment. Values are **sealed at rest** with AES-256-GCM using `SOLTI_SECRETS_KEY`; session creation fails closed if the key is missing. |
| `vm` | no | Optional VM shape hint: `family` (e.g. `e2-standard-2`), `gpu_type`, `gpu_count`. |
| `timeout_seconds` | no | Hard bound on the session. Valid range **60–86400**, default **3600**. |
| `budget_usd` | no | Per-run spend cap, **combined VM + tokens** (USD). Must be > 0 when set. Applies to manual and cron sessions — see [budget guardrails](./cron-agent-sessions#budget-guardrails). |
| `tier` | no | §7.5 contract ladder opt-in: `auto` (default) keeps tier 0/1 stdio (with the tier-2 auto step-down armed); **`interactive`** runs the tier-2 in-container chat host so viewers can chat mid-run — see [interactive sessions](./interactive-sessions). |

## Invocation and presets

The [agent harness](../deployment/worker-images) runs the session container as its child and detects the agent from `entrypoint[0]` or the image name: `pi`, Claude Code (`claude`) and `codex` get structured transcripts + measured token usage with zero configuration; any other image is a generic stdio session (prompt on stdin, `SOLTI_PROMPT` in the environment). Omitting both `image` and `entrypoint` lands on the [reference agent image](../deployment/worker-images#reference-agent-image) (pinned `pi`).

## Where templates live

- **Agent sessions**: the request body of `POST /v1/orgs/{orgId}/projects/{projectId}/agent-sessions`.
- **Cron agent sessions**: the `template` field of a cron session — copied into every spawned run, labeled `cron_session_id` and `cron_run_id`.

A `budget_usd` in the template applies to every session created from it: the scheduler refuses to provision a session that is already over the cap and stops runs **at the next turn boundary** (never mid-turn) when the estimated VM + token spend crosses it.

Templates are stored as JSON on the `agent_sessions` row and echoed back in session responses; live state changes (VM info, cost estimate, dispatch/start/finish timestamps) are tracked alongside, not inside, the template.

## Related

- [VM lifecycle](./vm-lifecycle) — what happens to a template after submission.
- [Cost estimation](./cost-estimation) — the estimate attached to every session row.
