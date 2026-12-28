---
title: "Your first cron session"
description: "Create a timezone-aware cron agent session from the CLI, trigger it, and inspect its runs and transcript."
sidebar_position: 4
---

# Your first cron session

A **cron agent session** pairs a timezone-aware cron expression with a session template. When the schedule is due, the scheduler spawns a linked agent session and auto-dispatches the prompt when the VM's tunnel connects — not at spawn (spec §9.1). Full semantics: [Cron agent sessions](../concepts/cron-agent-sessions).

## 1. Install the CLI and log in

```bash
go install github.com/solti-oss/solti/cli/cmd/solti@latest

export SOLTI_API_URL=http://localhost:8080   # your deployment's API URL
solti login
```

`solti login` opens your browser, you approve the request in the dashboard, and the CLI receives tokens via a loopback callback (PKCE, S256). Details: [CLI → Login](../client-tools/cli#login).

## 2. Create the cron session

```bash
solti cron add \
  --name weekday-digest \
  --schedule "0 9 * * 1-5" \
  --tz Europe/Berlin \
  --prompt "Summarize the last 24 hours of workspace changes." \
  --image alpine:latest \
  --timeout 1800 \
  --policy forbid \
  --workspace ephemeral
```

All flags come straight from the CLI's `solti cron add` surface: `--schedule` is a 5-field cron expression interpreted in `--tz` (default `UTC`), `--timeout` bounds the session (60–86400 seconds, default 3600), `--policy` is `forbid` (default), `allow`, or `replace`, and `--workspace` is `ephemeral` (default) or `persistent`. Scope overrides `--org`/`--project` and `--json` output are available on every `solti cron` subcommand.

The expression must parse in the given timezone; `replace` + `ephemeral` is rejected by the API (spec §9.3).

## 3. Watch a run

Wait for the schedule, or trigger a run now:

```bash
solti cron trigger weekday-digest
solti cron runs weekday-digest
solti cron show weekday-digest
```

What the scheduler does for each due tick (spec §9.1):

1. Spawns an agent session labeled with the cron session and run ids.
2. Waits for the VM's tunnel to connect, then dispatches the prompt.
3. Suppresses the standard 15-minute no-viewer idle kill **while the turn runs**.
4. On turn completion: syncs `chat.jsonl` and the workspace to storage, then **immediately tears the VM down**.

With `--policy forbid` (the default), a tick that fires while a previous run is still active is skipped and counted (`skipped_count`); the schedule advances normally. `replace` gracefully cancels the active run first; `allow` always spawns.

## 4. Read the transcript

Transcripts are stored per run at `{workspace}/cron-runs/{runId}/chat.jsonl`. The transcript endpoint returns a `302` redirect to a presigned URL:

```bash
curl -sL -H "Authorization: Bearer $TOKEN" \
  http://localhost:8080/v1/orgs/main-org/projects/default/cron-agent-sessions/<cron-id>/runs/<run-id>/transcript
```

List runs with `solti cron runs weekday-digest` or `GET .../cron-agent-sessions/{id}/runs`.

## 5. Manage it

```bash
solti cron pause weekday-digest     # pause the schedule
solti cron resume weekday-digest    # resume
solti cron rm weekday-digest        # disable + tear down active runs
```

Optional completion webhooks: pass `--webhook URL` at creation; Solti POSTs a signed payload (`X-Solti-Signature: sha256=…`) with 3 retries (1 s / 10 s / 60 s) — see [Cron agent sessions → Webhooks](../concepts/cron-agent-sessions#completion-webhooks).
