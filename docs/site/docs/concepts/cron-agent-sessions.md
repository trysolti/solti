---
title: "Cron agent sessions"
description: "Timezone-aware schedules, concurrency policies, auto-dispatch on tunnel connect, transcripts, and signed webhooks."
sidebar_position: 6
---

# Cron agent sessions

A **cron agent session** = a UTC/timezone-aware cron expression + a session template. At each scheduler tick where the schedule is due, the scheduler spawns a linked `agent_session` (template copied, labeled `cron_session_id` / `cron_run_id`).

## Schedules

Two fields define the schedule:

- `schedule_cron` — a 5-field cron expression,
- `schedule_tz` — an IANA timezone, default `UTC`.

`next_run_at` is recomputed after every tick, aligned to `schedule_tz` (DST-safe, library-parsed). The API validates that the expression parses in the given timezone.

## Concurrency policies

| `concurrency_policy` | Behavior when a previous run's session is still active |
| --- | --- |
| `forbid` (default) | Skip the tick, increment `skipped_count`, log `cron_skipped`; the schedule advances normally. |
| `allow` | Always spawn. |
| `replace` | Graceful-cancel the previous active run (teardown + sync), then spawn. |

`replace` combined with `workspace_mode: ephemeral` is **rejected** by the API — replacing a run mid-turn with a fresh workspace has no defined semantics.

## Dispatch on tunnel connect

The prompt is **auto-dispatched when the VM's tunnel connects** — not at spawn: the session must be live first. While the turn runs, the standard 15-minute no-viewer [idle kill](./vm-lifecycle#4-idle-kill) is **suppressed**. On turn completion the API syncs `chat.jsonl` + the workspace volume and **immediately tears the VM down** (no lingering TTL).

## Workspaces

| `workspace_mode` | Behavior |
| --- | --- |
| `persistent` | One `workspace_volumes` row per cron session, reused across runs. |
| `ephemeral` (default) | Fresh workspace per run; the volume is deleted after the post-run sync. |

## Transcripts

`chat.jsonl` is stored at `{workspace}/cron-runs/{runId}/chat.jsonl`; `session_events` rows give the indexed view for browsing. Live viewing during a run uses the standard viewer tunnel. The transcript endpoint returns a `302` to a presigned URL:

```
GET /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}/runs/{runId}/transcript
```

## Completion webhooks

Configure `webhook_url` and Solti POSTs a JSON body on completion or failure:

```json
{
  "event": "completed",
  "cronSessionId": "...",
  "runId": "...",
  "agentSessionId": "...",
  "exitState": "completed",
  "exitReason": "",
  "startedAt": "...",
  "finishedAt": "...",
  "durationS": 312,
  "costEstimate": { "usd_per_hour": 0.042, "usd_total": 0.036, "source": "bundled" },
  "cost": { "vm_usd": 0.036, "tokens_usd": 0.011, "total_usd": 0.047, "tokens_provenance": "measured", "tokens_price_matched": true }
}
```

The request carries `X-Solti-Signature: sha256=<hex>` — HMAC over the raw body, keyed by the per-cron-session `webhook_secret`. Delivery retries 3 times (1 s / 10 s / 60 s backoff), then abandons.

## Budget guardrails

Every spend figure is an **estimate**; the currency is combined **VM + tokens** with a `{vm_usd, tokens_usd, total_usd}` breakdown. Token counts come from the session's [usage events](./cost-estimation#model-token-prices) and carry a `measured`/`estimated` provenance.

| Field | Where | Behavior |
| --- | --- | --- |
| `budget_usd` (template) | per run, manual + cron | Checked at spawn (already-over runs are not provisioned) and **at turn boundaries only** — never mid-turn. Over budget → the run ends `failed` with exit reason `budget_exceeded`, then normal sync + teardown. |
| `monthly_budget_usd` (cron) | calendar month | Month-to-date combined spend across the definition's runs; over cap → the tick is skipped without provisioning (`skip_reason: budget`, `skipped_count` increments, `cron_budget_exceeded` webhook event). |
| `disable_after_failures` (cron) | N consecutive failures | At N failed runs in a row the definition is disabled (`disabled_reason: consecutive_failures`) and a `cron_disabled_failures` webhook event fires; re-enable via PATCH (`enabled: true` clears the reason). Any successful run resets the counter. |
| `precheck_url` (cron) | zero-cost gate | A `GET` (10 s timeout) before spawn: **2xx + non-empty body = proceed**; anything else skips the tick without provisioning (`skip_reason: precheck`, `cron_precheck_blocked` webhook event). |

Skipped ticks land `state: skipped` run rows with the `skip_reason` (`precheck` or `budget`) so the runs list shows why nothing spawned. Finished runs surface `exit_reason` — `budget_exceeded` for guardrail stops.

### Month-to-date spend endpoint

```
GET /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}/spend
```

returns the aggregate behind the monthly cap for the **calendar month containing now (UTC window start)** — the same numbers the cap check itself uses (shared aggregation, not a separate calculation):

```json
{
  "month_start": "2026-12-01T00:00:00Z",
  "budget_usd": 25.5,
  "month_to_date_usd": { "vm_usd": 0.04, "tokens_usd": 10.5, "total_usd": 10.54 },
  "runs_count": 4,
  "skipped_count": 1
}
```

`budget_usd` is the definition's `monthly_budget_usd` (`null` when no cap is set); skipped ticks are counted but add nothing to the spend. The dashboard renders this aggregate next to the cap on the cron list.

### PATCH null-clearing

PATCH on a cron session distinguishes three states for `monthly_budget_usd`, `disable_after_failures` and `precheck_url`: an **absent** field leaves the stored value unchanged, an **explicit JSON `null` clears it**, and a **value sets it** (validated as usual). `webhook_url: ""` keeps its documented clear semantics.

Policy events (`cron_precheck_blocked`, `cron_budget_exceeded`, `cron_disabled_failures`) are delivered to `webhook_url` with the same HMAC signature and retry ladder as completion events.

## Run digests & notifications

Every finished (or skipped) run writes a **summary artifact** to the run row — exposed as `summary` on the runs endpoints:

```json
{
  "last_assistant_message": "all 42 objects cleaned",
  "exit_state": "failed",
  "exit_reason": "budget_exceeded",
  "failure_reason": "budget_exceeded",
  "duration_s": 312,
  "cost": { "vm_usd": 0.036, "tokens_usd": 0.011, "total_usd": 0.047, "tokens_provenance": "measured" },
  "agent_session_id": "...",
  "skip_reason": "",
  "links": { "transcript": "cron-runs/{runId}/chat.jsonl", "cron_run": "..." }
}
```

`last_assistant_message` is the text of the last assistant message in the run transcript (image/file blocks never appear). The transcript link is the `chat.jsonl` object key relative to the project workspace root — the same object the transcript endpoint presigns.

Each definition also carries a **notify policy** (`notify`, default `failure_only`) that controls immediate pushes of these digests to the deployment's notification channels (see [Notifications](#notifications)):

| `notify` | Pushes |
| --- | --- |
| `always` | Every terminal event: completions, failures, skipped ticks, auto-disable. |
| `failure_only` (default) | Everything but a clean completion — failures, skipped ticks, auto-disable. |
| `off` | Nothing (the signed `webhook_url` still fires if configured). |

### Notifications

Run digests and the daily digest go to the deployment-level channels configured under `notifications:` (Slack incoming webhook, Discord webhook, SMTP). Webhook URLs and SMTP credentials are referenced by **env-var name** — the secret itself never sits in the config file:

```yaml
notifications:
  slack_webhook_url: SLACK_WEBHOOK_URL      # name of the env var holding the URL
  discord_webhook_url: DISCORD_WEBHOOK_URL  # name of the env var holding the URL
  dashboard_base_url: https://solti.example.com   # optional; adds a dashboard link to messages
  digest_enabled: true
  digest_hour: 14                            # UTC hour for the daily project digest
  smtp:
    host: smtp.example.com
    port: 587
    username_env: SMTP_USERNAME              # env-var names, never inline
    password_env: SMTP_PASSWORD
    from: digests@example.com
    starttls: true
```

A run digest message is compact and mono-friendly (Slack mrkdwn / Discord markdown), e.g.:

> **acme/nightly-cleanup — failed**
> exit: budget_exceeded
> duration: 312s
> est. cost: $0.0470 (vm $0.0360 + tokens $0.0110, tokens measured)
> last: cleanup stopped at the budget guardrail
> open in dashboard

The **daily project digest** fires once per UTC day at `notifications.digest_hour` when `digest_enabled: true`: yesterday's runs (counts by state incl. skipped + skip reasons), total estimated cost, and up to five one-line failure summaries, sent to the same channels. Delivery is deduplicated per project per day, so scheduler restarts never double-send.

## REST surface

Under `/v1` with Bearer JWT or `sk_` key auth:

```
POST   /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions
GET    /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions
GET    /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}
PATCH  /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}
DELETE /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}   # disables; active runs torn down
POST   /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}/trigger   # manual run
GET    /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}/runs
GET    /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}/runs/{runId}
GET    /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}/runs/{runId}/transcript
GET    /v1/orgs/{orgId}/projects/{projectId}/cron-agent-sessions/{id}/spend    # month-to-date spend aggregate
```

Deleting a cron session disables it and tears down active runs. The CLI wraps this surface — see [`solti cron`](../client-tools/cli#cron-agent-sessions).

## Related

- [Your first cron session](../getting-started/first-cron-session) — a hands-on walkthrough.
- [Cost estimation](./cost-estimation) — per-run estimates aggregated on cron sessions.
