---
title: "Common issues"
description: "Bootstrap digest re-runs, tunnel connect waits, idle-kill timing, spot preemption, and configuration boot errors."
sidebar_position: 1
---

# Common issues

Failure modes grounded in the v4 implementation and spec — no invented error strings; anything quoted here comes from the code.

## Bootstrap re-runs

**Symptom**: restart the stack and wonder whether bootstrap will run again; or a changed bootstrap declaration fails to apply.

Behavior (spec §5.2):

- Bootstrap runs **only** when `SOLTI_BOOTSTRAP_FILE` is set **or** any `SOLTI_BOOTSTRAP_*` env is present; otherwise it is a no-op.
- A `bootstrap_state` singleton stores the SHA-256 digest of the effective declaration:
  - identical digest on an already-bootstrapped DB → **skipped** (idempotent re-runs are safe);
  - different digest → **fail fast** with a clear error, unless `allow_reapply: true`;
  - `allow_reapply: true` only **creates missing objects** — it never deletes or overwrites existing emails/orgs/projects.
- Partial failures abort and **roll back** (single transaction).

**Fixes**: to change the admin password, don't re-run bootstrap — use the dashboard/auth API. To extend bootstrap (e.g. add a project), set `allow_reapply: true` in the declaration.

The generated API key (if configured) is written once to `/data/bootstrap-result.json` (compose volume `bootstrap-result`, mode 0600) and logged only once — check that file, not the logs, if you lost it.

## Session stuck between `provisioning` and `running` (tunnel connect waits)

**Symptom**: a cron (or agent) session sits in `booting`; the prompt "hasn't run".

Behavior (spec §9.1, §7.1):

- Cron prompts are **auto-dispatched on tunnel connect** — not at spawn. The session must be live and joined to the gateway first.
- `booting` covers VM init **plus** tunnel connect; a VM that never connects (wrong `SOLTI_SERVER_PUBLIC_URL` / `gateway.public_ws_url`, or a VM without outbound internet) stays in `booting` until the session fails.

**Fixes**: verify the API URL reachable *from VMs* (`server.public_url`) and the gateway WSS URL (`gateway.public_ws_url`) are correct and reachable from your cloud; with the compose defaults those are `http://localhost:8080` / `ws://localhost:8080/tunnel`, which only work when VMs can resolve `localhost` back to your host (i.e. not from a real cloud — set a public URL). Check `GET .../agent-sessions/{id}` and the gateway logs.

## Idle-kill timing

**Symptom**: a session you weren't watching disappeared after ~15 minutes.

Behavior (spec §8):

- A `running` session with **no viewer for 15 minutes** is torn down (`idle_since` drives this).
- Suppressed while the session is in `turn_running` (this is what keeps cron runs alive unattended) and while a viewer is connected.

**Fixes**: keep a viewer open to hold a session; for unattended work use [cron agent sessions](../concepts/cron-agent-sessions), whose turn execution suppresses the idle kill, or rely on the post-turn teardown being immediate anyway.

## Spot preemption

**Symptom**: a running VM disappears; the session shows `failed`.

Behavior:

- `deployment.vm.spot` defaults to **`true`**; the `fixed_region_spot` router picks the zone with the best current spot capacity signal (round-robin over healthy zones otherwise) (spec §3.5).
- Spot VMs can be preempted by the cloud at any time; the session will surface an error state. Re-run, or accept spot pricing as the trade-off — this is inherent to the "spot VM per session" model.
- Redis **cooldowns** prevent provision/teardown thrash per session and per VM size; the hourly **orphan reaper** sweeps VMs whose session row is already terminal and tears them down idempotently (spec §8).

## Configuration boot errors

The control plane fails fast at startup with these messages (from `internal/config/config.go`):

| Error | Meaning |
| ---| ---|
| `config: server.db (SOLTI_DATABASE_URL) is required` | No Postgres DSN. |
| `config: deployment.cloud must be gcp, aws or azure (exactly one; no cross-cloud)` | Invalid (or second) cloud; `fake` is test-only. |
| `config: deployment.region is required when deployment.cloud is set` | Add region (and `project_id`). |
| `config: deployment.vm.subnet_id is required when deployment.cloud is azure …` | Per-session NICs need your subnet; also set `azure_resource_group`. |
| `config: storage.bucket is required when storage.provider is "<x>"` | External storage needs a bucket. |
| `config: registry.repository is required when registry.provider is "<x>"` | External registry needs a repository. |
| `config: router.kind=scarcity_intra_cloud requires router.scarcity.base_url and router.scarcity.api_key_env` | Scarcity router needs endpoint + key env name. |
| `config: SOLTI_JWT_SECRET is not set (compose/helm generate one; local runs must export it)` | Export the JWT secret for local runs. |
| `config: SOLTI_SECRETS_KEY is not set (required to store session env values sealed at rest)` | Session `env` needs the sealing key. |

Full rules: [Config file reference → Boot fail-fast rules](../configuration/config-file#boot-fail-fast-rules-configvalidate).

## Login throttled

Repeated failed logins return `429` ("too many login attempts") from the rate limiter (Redis token bucket; in-process fixed window of 10/minute by default). Wait and retry; unknown-email logins burn the same limit by design (no account enumeration).

## Cron validation errors

- Cron expression must parse in `schedule_tz`.
- `timeout_seconds` must be within **60–86400** (default 3600).
- `concurrency_policy: replace` with `workspace_mode: ephemeral` is **rejected** (spec §9.3).

## Still stuck?

Check `/healthz`, `/readyz`, and `/metrics` on each Go service (spec §12), and `session_events` for the per-session audit trail.
