---
title: "Docker Compose reference"
description: "Every service, healthcheck, volume, and SOLTI_ variable in deploy/docker-compose, plus external-service switches."
sidebar_position: 2
---

# Docker Compose reference

Source: [`deploy/docker-compose/docker-compose.yaml`](https://github.com/solti-oss/solti/tree/main/deploy/docker-compose) with its `.env.example` (spec §10.1, decision B-4). A guided walkthrough is in the [Quickstart](../getting-started/quickstart).

## Services

| Service | Image | Notes |
| --- | --- | --- |
| `api` | `ghcr.io/solti-oss/solti-api` | Runs migrations + first-boot bootstrap at start; listens on `:8080`; waits for `postgres`, `redis`, `objectstore`, `registry` health. Writes `/data/bootstrap-result.json` (§5.2). |
| `scheduler` | `ghcr.io/solti-oss/solti-scheduler` | `deploy.replicas: 1` (§10.1 rule — multi-replica is the Helm HPA story); health on `:8091/healthz`; `SOLTI_SCHEDULER_TICK` (default `5s`). |
| `session-gateway` | `ghcr.io/solti-oss/solti-session-gateway` | `:8090` (WS); `SOLTI_API_URL` for §9.1 cron prompt auto-dispatch lookups. |
| `dashboard` | `ghcr.io/solti-oss/solti-dashboard` | nginx static SPA; published on `${SOLTI_DASHBOARD_PORT:-8080}:80`; **single origin** — its nginx proxies `/` api + WS paths. |
| `postgres` | `postgres:18` | Volume `pgdata`; healthcheck `pg_isready`. |
| `objectstore` | `${SOLTI_BUILTIN_STORE_IMAGE:-rustfs/rustfs}` | `:9000` + console `:9001`; volume `storedata`; accepts the `MINIO_ROOT_*` contract (RustFS is the §3.3 drop-in — `minio/minio` was stripped from Docker Hub upstream). |
| `redis` | `redis:8-alpine` | Locks/cooldowns/login throttle + §10.2 tunnel bridging; no persistence needed. |
| `registry` | `registry:2` | `:5000` stays **internal** — VMs pull through the API's `/v2/` proxy (§3.4); runs as a read-only pull-through cache (`SOLTI_REGISTRY_PROXY_REMOTEURL`, default `https://registry-1.docker.io`); volume `registrydata`. |

Rules baked into the file: `replicas: 1` everywhere; every service has a healthcheck; `api` waits on `postgres: condition: service_healthy`.

## Environment

Copy `.env.example` to `.env`. All values are optional — the compose file interpolates dev defaults; real deployments **must rotate every secret**. Highlights:

| Variable | Default | Purpose |
| --- | --- | --- |
| `SOLTI_JWT_SECRET` | dev value | HS256 signing secret (§4). |
| `SOLTI_SECRETS_KEY` | dev value | AES-256-GCM session-env sealing key (§12). |
| `POSTGRES_PASSWORD` | `solti-dev-password` | Built-in Postgres. |
| `SOLTI_DEPLOYMENT_CLOUD` / `_REGION` / `_PROJECT_ID` | `fake` / `local-1` / `local` | Single-cloud target (§3). `fake` provisions nothing — packaging smoke stack. |
| `SOLTI_DEPLOYMENT_VM_IMAGE` / `_IMAGE_FAMILY` / `_DISK_GB` | `stock` / `solti-worker-1` / `50` | Worker image selection (§7.4). |
| `SOLTI_SERVER_PUBLIC_URL` | `http://localhost:8080` | API URL handed to VMs (§7.2). |
| `SOLTI_GATEWAY_PUBLIC_WS_URL` | `ws://localhost:8080/tunnel` | WSS URL in the bootstrap bundle (§7.3). |
| `SOLTI_DASHBOARD_PORT` | `8080` | Published dashboard port. |
| `SOLTI_STORAGE_PROVIDER/_ENDPOINT/_BUCKET/_ACCESS_KEY/_SECRET_KEY` | `builtin` / objectstore | Built-in store wiring (§3.3). |
| `SOLTI_BUILTIN_STORE_IMAGE` | `rustfs/rustfs` | Set back to `minio/minio` (or a mirror) if you have it. |
| `SOLTI_REGISTRY_PROVIDER/_ENDPOINT/_USERNAME/_PASSWORD/_PROXY_REMOTEURL` | `builtin` / registry:2 | Built-in registry wiring (§3.4). |
| `SOLTI_BOOTSTRAP_USER_EMAIL/_USER_PASSWORD/_ORG_NAME/_ORG_SLUG/_PROJECT_NAME/_PROJECT_SLUG` | see `.env.example` | §5 inline bootstrap. |
| `SOLTI_BOOTSTRAP_API_KEY_NAME` / `SOLTI_BOOTSTRAP_API_KEY` | unset | Optional generated/provided `sk_` key (§5.1). |

## External-service switches

Swap built-in services off for managed ones (the existingCloudServices mode, §10.1):

- **Postgres** — point `SOLTI_DATABASE_URL` at your managed Postgres and remove the `postgres` service plus the `depends_on` entries.
- **Object store** — set `SOLTI_STORAGE_PROVIDER=gcs` (host-IAM) or `s3compat` + endpoint/keys, and remove `objectstore`.
- **Redis** — point `SOLTI_REDIS_ADDR` at your managed Redis and remove `redis`.
- **Registry** — set `SOLTI_REGISTRY_PROVIDER=oci` + `SOLTI_REGISTRY_ENDPOINT=https://your-registry` + `SOLTI_REGISTRY_REPOSITORY`, and remove `registry` (the `gar`/`ecr`/`acr` provider passes land with their implementations).

Baked images need such an external registry: the bundled `registry:2` runs as a **read-only pull-through cache** and does not accept local pushes in proxy mode.

## Operational notes

- Scaling beyond one node is the [Helm](./helm) story; the compose stack is deliberately single-node.
- Behind a reverse proxy, keep API, dashboard, and gateway **same-origin** (the dashboard nginx already proxies api + WS paths on the published port).
