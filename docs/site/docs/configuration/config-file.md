---
title: "Config file reference"
description: "Every config.yaml key implemented in internal/config/config.go: deployment, storage, registry, router, auth, cost, telemetry, gateway, redis, security."
sidebar_position: 2
---

# Config file reference

Loaded with `--config /etc/solti/config.yaml` (or `SOLTI_CONFIG` for `solti bake-image`). This page documents the **real** schema implemented in `internal/config/config.go`; unknown YAML keys are ignored, missing required keys fail at boot (spec §3.1).

```yaml
server:
  listen: ":8080"                  # listen address (default ":8080")
  db: ""                           # Postgres DSN — required (env SOLTI_DATABASE_URL)
  public_url: ""                   # API base URL reachable FROM VMs (§7.2 SOLTI_API_URL)

deployment:                        # exactly one cloud (decision B-3)
  cloud: ""                        # gcp | aws | azure (fake = e2e/no-cloud only)
  region: ""                       # required when cloud is set
  project_id: ""                   # required when cloud is set (AWS account / Azure tenant id)
  vm:
    image: stock                   # baked | stock (default stock)
    image_family: solti-worker-1   # baked family name; stock ignores it
    disk_gb: 50
    spot: true                     # default true
    subnet_id: ""                  # azure only — required (per-session NICs)
    azure_resource_group: ""       # azure only — required

storage:
  provider: builtin                # builtin | gcs | s3 | azblob | s3compat
  bucket: ""                       # required when provider != builtin
  prefix: solti-workspaces
  endpoint: ""                     # only for s3compat

registry:
  provider: builtin                # builtin | gar | ecr | acr | oci
  repository: ""                   # required when provider != builtin
  endpoint: ""                     # builtin: internal registry:2 URL for the /v2/ pull proxy

router:
  kind: fixed_region_spot          # fixed_region_spot | scarcity_intra_cloud
  scarcity:
    base_url: ""                   # required for scarcity_intra_cloud
    api_key_env: SCARCITY_API_KEY  # env-var NAME holding the sk_ key; never inline

auth:
  password_login: true             # explicit false requires oidc.enabled
  oidc:                            # optional external OIDC (decision B-2)
    enabled: false
    issuer: ""
    client_id: ""
    client_secret_env: ""          # env-var NAME; never inline
  jwt_secret_env: SOLTI_JWT_SECRET

cost:
  price_table: bundled             # bundled | url:<json-url>

telemetry:
  prometheus: true

gateway:
  public_ws_url: ""                # public WSS URL for the §7.2 bundle (e.g. wss://gw.example.com/tunnel)

redis:
  addr: ""                         # redis://host:6379 (empty = in-process fallbacks)

security:
  secrets_key_env: SOLTI_SECRETS_KEY   # env-var NAME of the AES-256-GCM session-secrets key
```

## Key notes

| Key | Notes |
| --- | --- |
| `server.db` | The Postgres DSN. Most deployments set it via `SOLTI_DATABASE_URL`; the compose/Helm stacks do. |
| `server.public_url` | Baked into the VM user-data as `SOLTI_API_URL`; VMs must be able to reach it. |
| `deployment.vm.spot` | Defaults to `true` — unset keeps the spec default (spec §3.1). |
| `deployment.vm.image` | Default `stock` in code (zero-bake Ubuntu 24.04); use `baked` with [solti bake-image](../deployment/worker-images) for faster cold starts. |
| `storage.provider: builtin` | The bundled MinIO/RustFS exposed as s3compat — no `bucket` required (spec §3.3). |
| `registry.provider: builtin` | The bundled `registry:2`; `registry.endpoint` points the API's `/v2/` pull proxy at it (e.g. `http://registry:5000`) (spec §3.4). |
| `auth.oidc.*` | Secrets are referenced by env-var name, never inlined (spec §3.1). |
| `gateway` / `redis` / `server.public_url` | Additive keys beyond the spec §3.1 schema, carried by the implementation; see comments in `internal/config/config.go`. |
| `security.secrets_key_env` | Session `env` values are sealed at rest with AES-256-GCM using this key (spec §12). |

## Boot fail-fast rules (`Config.Validate`)

The control plane refuses to start when:

- `server.db` (or `SOLTI_DATABASE_URL`) is missing;
- `auth.oidc.enabled` lacks `issuer`, `client_id`, or `client_secret_env`;
- `password_login: false` without `auth.oidc.enabled: true`;
- `deployment.cloud` is set and is not `gcp`/`aws`/`azure` (`fake` is the scriptable test provider) — or region/project_id are missing;
- Azure is selected without `deployment.vm.subnet_id` or `deployment.vm.azure_resource_group`;
- `deployment.vm.image` is neither `baked` nor `stock`;
- an external `storage.provider` lacks `storage.bucket`, or an external `registry.provider` lacks `registry.repository`;
- `router.kind: scarcity_intra_cloud` lacks `router.scarcity.base_url` or `router.scarcity.api_key_env`;
- `cost.price_table` is neither `bundled` nor `url:<json-url>`.

`deployment.cloud` may be left unset — boot succeeds, but any provider-dependent operation refuses to run without it (compose defaults it to `fake` so the smoke stack boots).

## Env secret resolution

Three values are resolved **from env at runtime** and fail with clear errors when missing:

- the JWT secret — `config: <name> is not set (compose/helm generate one; local runs must export it)`;
- the session-secrets key — required to store session env values sealed at rest;
- the Scarcity router `sk_` key (only when `router.kind: scarcity_intra_cloud`).

See [Env overrides](./env-overrides) for the full `SOLTI_*` name list.
