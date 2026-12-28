---
title: "Session templates"
description: "The template payload: prompt, system prompt, model fields, image, sealed env, VM shape hint, and timeout."
sidebar_position: 2
---

# Session templates

A **session template** is the JSON payload that fully describes an agent session. The same shape is used to create one-off agent sessions and as the `template` column of cron agent sessions (spec §6.2, §9.2).

## Fields

```json
{
  "prompt": "Summarize the changes in /workspace.",
  "system_prompt": "You are a careful ops assistant.",
  "model_provider": "openai",
  "model": "gpt-4.1",
  "image": "alpine:latest",
  "env": { "API_BASE": "https://example.internal" },
  "vm": { "family": "e2-standard-2", "gpu_type": "", "gpu_count": 0 },
  "timeout_seconds": 3600
}
```

| Field | Required | Notes |
| --- | --- | --- |
| `prompt` | yes | The session prompt. Rejected when empty. |
| `system_prompt` | no | Prepended system instruction. |
| `model_provider`, `model` | no | Which model the agent runtime calls. |
| `image` | no | Container image for the session, resolved through the configured [registry](./storage-and-registry). |
| `env` | no | Session environment. Values are **sealed at rest** with AES-256-GCM using `SOLTI_SECRETS_KEY` (spec §12); session creation fails closed if the key is missing. |
| `vm` | no | Optional VM shape hint: `family` (e.g. `e2-standard-2`), `gpu_type`, `gpu_count`. |
| `timeout_seconds` | no | Hard bound on the session. Valid range **60–86400**, default **3600** (spec §9.3). |

## Where templates live

- **Agent sessions**: the request body of `POST /v1/orgs/{orgId}/projects/{projectId}/agent-sessions` (spec §7.1).
- **Cron agent sessions**: the `template` field of a cron session — copied into every spawned run, labeled `cron_session_id` and `cron_run_id` (spec §9.1).

Templates are stored as JSON on the `agent_sessions` row and echoed back in session responses; live state changes (VM info, cost estimate, dispatch/start/finish timestamps) are tracked alongside, not inside, the template.

## Related

- [VM lifecycle](./vm-lifecycle) — what happens to a template after submission.
- [Cost estimation](./cost-estimation) — the estimate attached to every session row.
