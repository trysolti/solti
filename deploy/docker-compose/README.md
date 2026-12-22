# Single-node docker-compose stack (solti-oss spec §10.1, G-BOOT)

```
docker compose up -d --build       # from deploy/docker-compose/
open http://localhost:8080         # dashboard; login with the §5 bootstrap envs
```

Services (§10.1 table): `api` (migrations + §5 bootstrap at startup),
`scheduler` (`replicas: 1`), `session-gateway` (:8090 ws), `dashboard`
(nginx static SPA + api/ws proxy set), `postgres:18`, `objectstore`
(rustfs/minio via `SOLTI_BUILTIN_STORE_IMAGE`; the S3-compatible §3.3 store —
minio/minio was stripped from Docker Hub upstream, rustfs is the default), `redis` (locks/
cooldowns/pubsub), `registry:2` (:5000 internal; VMs pull through the
API's `/v2/` proxy, §3.4).

Rules implemented: every service has a healthcheck; `api` waits on
`postgres: service_healthy` (+ redis/objectstore/registry); scheduler
`replicas: 1`; one `.env.example` documents every `SOLTI_*` variable
including the §5 bootstrap block; external-service switches are
commented blocks (existingCloudServices mode).

## Bootstrap (G-BOOT)

Fresh `docker compose up` applies the declarative §5 bootstrap
(1 user / 1 org / 1 project, optional generated sk_ key logged once and
written to the `bootstrap-result` volume at `/data/bootstrap-result.json`).
Login at `http://localhost:8080` with
`SOLTI_BOOTSTRAP_USER_EMAIL` / `SOLTI_BOOTSTRAP_USER_PASSWORD`; the
dashboard's §5.3 auto-redirect lands on
`/org/{orgId}/project/{projectId}` (1 org, 1 project).

`tools/compose-gboot-proof.sh` runs the whole proof non-interactively:
fresh stack → wait healthy → login → `GET /v1/me/summary` shows exactly
1 org + 1 project → teardown.

## Notes & boundary conditions

- The published port is the **dashboard** (:8080 default). The API,
  gateway WS (`/tunnel`, `/view`) and registry pull proxy (`/v2`) are
  all same-origin behind it — VMs and the CLI need only this one host
  (SOLTI_SERVER_PUBLIC_URL / SOLTI_GATEWAY_PUBLIC_WS_URL default to it).
- Cloud: `SOLTI_DEPLOYMENT_CLOUD` defaults to `fake` (provisions
  nothing — the packaging smoke stack and the k3s harness use it). Set
  `gcp|aws|azure` + region/project for real provisioning; credentials
  come from the host's attached identity (§3, B-3), never from env keys.
- Built-in `registry:2` runs in **pull-through proxy mode** of Docker
  Hub (read-only upstream). Pushing custom/baked images requires an
  external registry (`SOLTI_REGISTRY_PROVIDER=oci` + endpoint); see the
  W4 report ambiguity list.
- Helm (k3s) install: `deploy/helm/solti` — the same image set with
  HPAs (§10.2) and the §10.2 cross-pod tunnel bridging over Redis.
