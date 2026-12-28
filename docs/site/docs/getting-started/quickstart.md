---
title: "Quickstart"
description: "Run the single-node docker-compose stack, log in through the first-boot bootstrap, and start your first agent session."
sidebar_position: 2
---

# Quickstart

This guide brings up the complete single-node stack from [`deploy/docker-compose`](https://github.com/solti-oss/solti/tree/main/deploy/docker-compose): `solti-api`, `solti-scheduler`, `solti-session-gateway`, the dashboard, Postgres 18, Redis, the built-in object store, and the built-in registry (spec §10.1). For the full service reference see [Docker Compose reference](../deployment/docker-compose).

Prerequisites: Docker with Compose v2, and a machine that can reach your cloud when you enable real provisioning.

## 1. Configure and start the stack

```bash
git clone https://github.com/solti-oss/solti
cd solti/deploy/docker-compose
cp .env.example .env
```

Edit `.env`. The example ships dev defaults; for anything beyond a smoke test, set:

```bash
# Required to change for real use (secrets):
SOLTI_JWT_SECRET=<random-32+-bytes>
SOLTI_SECRETS_KEY=<random-32+-bytes>
POSTGRES_PASSWORD=<password>
SOLTI_BOOTSTRAP_USER_PASSWORD=<admin-password>

# Provisioning (spec §3): exactly one cloud.
# The default `fake` cloud provisions nothing — it exists so the
# packaging stack boots without cloud credentials.
SOLTI_DEPLOYMENT_CLOUD=gcp            # gcp | aws | azure
SOLTI_DEPLOYMENT_REGION=us-central1
SOLTI_DEPLOYMENT_PROJECT_ID=my-gcp-project
```

:::note
The control plane authenticates to your cloud with its **host-attached identity** (GCP ADC, AWS instance profile/IRSA, Azure managed identity) — see [Single-cloud IAM](../concepts/single-cloud-iam). No cloud keys are stored in Solti.
:::

Start everything:

```bash
docker compose up -d --build
docker compose logs -f api   # migrations, then first-boot bootstrap, then "listening"
```

## 2. First-boot bootstrap

At startup, after migrations, `solti-api` applies the bootstrap declaration from the `SOLTI_BOOTSTRAP_*` variables in your `.env` (spec §5): it creates one user, one org, and one project inside a single transaction, guarded by a digest so re-runs are idempotent ([Troubleshooting](../troubleshooting/common-issues#bootstrap-re-runs)).

Defaults from `.env.example`:

| Variable | Default |
| --- | --- |
| `SOLTI_BOOTSTRAP_USER_EMAIL` | `admin@example.com` |
| `SOLTI_BOOTSTRAP_USER_PASSWORD` | `solti-dev-admin-password` (change it) |
| `SOLTI_BOOTSTRAP_ORG_NAME` / `..._SLUG` | `Main Org` / `main-org` |
| `SOLTI_BOOTSTRAP_PROJECT_NAME` / `..._SLUG` | `default` / `default` |

## 3. Log in

Open `http://localhost:8080` (the dashboard, API, and gateway are same-origin behind one nginx) and sign in with the bootstrap email and password. Because the user is a member of exactly one org with exactly one project, the dashboard lands you directly on the project page (spec §5.3).

Prefer the API? Exchange the same credentials for a JWT:

```bash
curl -s -X POST http://localhost:8080/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"<admin-password>"}'
# → {"access_token":"...","refresh_token":"...","expires_at":"...","token_type":"Bearer"}
```

## 4. Create and run your first agent session

```bash
export TOKEN=<access_token from step 3>

curl -s -X POST http://localhost:8080/v1/orgs/main-org/projects/default/agent-sessions \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "prompt": "List the files in /workspace and summarize them.",
    "image": "alpine:latest",
    "timeout_seconds": 900
  }'
```

The template body fields are `prompt` (required), `system_prompt`, `model_provider`, `model`, `image`, `env` (sealed at rest), `vm` (optional shape hint), and `timeout_seconds` (60–86400, default 3600).

Watch it move through its states — `scheduled → provisioning → booting → running → tearing_down → completed` (spec §7.1):

```bash
curl -s -H "Authorization: Bearer $TOKEN" \
  http://localhost:8080/v1/orgs/main-org/projects/default/agent-sessions

curl -s -H "Authorization: Bearer $TOKEN" \
  http://localhost:8080/v1/orgs/main-org/projects/default/agent-sessions/<id>/events
```

Cancel a run:

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" \
  http://localhost:8080/v1/orgs/main-org/projects/default/agent-sessions/<id>/cancel
```

:::info
With the default `fake` cloud the session reaches `provisioning` and stops there — nothing real is provisioned. Set `SOLTI_DEPLOYMENT_CLOUD` to `gcp`, `aws`, or `azure` with region and project/account/tenant id for real VMs, and make sure the host running the stack carries the attached cloud identity (spec §3).
:::

## 5. What just happened

1. The scheduler claimed the session (`scheduled`) and routed it to a zone via the `fixed_region_spot` router (spec §3.5).
2. It provisioned a spot VM whose user-data contains only `SOLTI_API_URL` and a one-time 15-minute `SOLTI_VM_TOKEN` (spec §7.2).
3. `soltivm-init` on the VM exchanged the token for a bootstrap bundle (image ref, prompt/env, presigned workspace URLs, tunnel join token), then joined the gateway tunnel **outbound**.
4. When you are done viewing, 15 minutes without a viewer triggers the idle kill and teardown (spec §8).

Continue with [Your first cron session](./first-cron-session), or read the [Docker Compose reference](../deployment/docker-compose) and the [config file reference](../configuration/config-file).
