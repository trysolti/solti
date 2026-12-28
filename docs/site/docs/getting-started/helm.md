---
title: "Install with Helm"
description: "Install the Solti Helm chart on Kubernetes: required values, built-in vs external services, and autoscaling."
sidebar_position: 3
---

# Install with Helm

The `deploy/helm/solti` chart ships one deployment with **built-in Postgres 18, Redis, RustFS object store, and `registry:2`** sub-templates, each switchable to external stateful services (spec §10.2, decision B-4). This page covers the install; the full value-by-value reference lives in the [Helm reference](../deployment/helm).

Prerequisites: Kubernetes (the chart is tested end-to-end on k3s), Helm 3, and a cluster node that carries your cloud's attached identity if you enable real provisioning.

## Minimal install (smoke stack)

```bash
git clone https://github.com/solti-oss/solti
cd solti

helm install solti ./deploy/helm/solti \
  --namespace solti --create-namespace \
  --set bootstrap.user_password=admin-password
```

The defaults keep every stateful service built-in, `deployment.cloud: gcp` with empty region/project (no real provisioning), scheduler tick `5s`, and the ingress enabled on `solti.local` with class `traefik` (the k3s default).

For a real, cloud-backed install:

```bash
helm install solti ./deploy/helm/solti \
  --namespace solti --create-namespace \
  --set deployment.cloud=gcp \
  --set deployment.region=us-central1 \
  --set deployment.project_id=my-gcp-project \
  --set bootstrap.user_password=admin-password \
  --set server.public_url=https://solti.example.com \
  --set gateway.public_ws_url=wss://solti.example.com/tunnel \
  --set ingress.host=solti.example.com \
  --set ingress.tls.enabled=true \
  --set ingress.tls.secret=solti-tls
```

## Values that matter at install time

| Value | Purpose |
| --- | --- |
| `deployment.cloud` / `deployment.region` / `deployment.project_id` | The single target cloud and its region/project (spec §3). `fake` = no-cloud smoke stack. |
| `bootstrap.user_password` | **Required** while `bootstrap.enabled: true` (the default) — or provide it via `bootstrap.existing_password_secret`. |
| `auth.jwt_secret`, `security.secrets_key` | Generated via `randAlphaNum` when left empty; set them to persist across upgrades. |
| `server.public_url`, `gateway.public_ws_url` | Public URLs handed to worker VMs in the bootstrap bundle (spec §7.2). |
| `storage.*`, `registry.*` | Built-in or external storage and registry ([Storage and registry](../concepts/storage-and-registry)). |
| `postgres.builtin/external`, `redis.*`, `objectstore.*`, `registry2.*` | The existingCloudServices switches (spec §10.1). |

## What happens after install

1. Migrations are applied by `solti-api` at startup under a Postgres advisory lock (spec §6.1).
2. The bootstrap Job maps `bootstrap.*` into a Secret and runs the §5 declarative bootstrap; a generated `sk_` key (if configured) is written once to the `bootstrap-result` volume, never logged again (spec §5.2).
3. HPAs scale `api` 1→5, `scheduler` 1→3, and `session-gateway` 1→5; scheduler replicas are safe by construction (`FOR UPDATE SKIP LOCKED` claiming + Redis locks/cooldowns, spec §10.2).

Verify:

```bash
kubectl -n solti get pods
kubectl -n solti logs deploy/solti-api | grep -i bootstrap
```

Log into the dashboard at your ingress host with the bootstrap credentials, then run a session exactly as in the [Quickstart](./quickstart#4-create-and-run-your-first-agent-session), or schedule one in [Your first cron session](./first-cron-session).
