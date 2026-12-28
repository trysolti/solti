---
title: "Helm reference"
description: "Values.yaml reference for deploy/helm/solti: components and HPAs, builtin vs external services, ingress, bootstrap."
sidebar_position: 3
---

# Helm reference

Source: [`deploy/helm/solti`](https://github.com/solti-oss/solti/tree/main/deploy/helm/solti) (chart `solti`, `version: 0.1.0`, `appVersion: 0.1.0`). Install steps are in [Install with Helm](../getting-started/helm); values below mirror `values.yaml` (spec §10.2, decision B-4).

## Deployment block (§3.1)

```yaml
deployment:
  cloud: gcp          # gcp | aws | azure | fake (fake = e2e/no-cloud)
  region: ""
  project_id: ""
  vm:
    image: stock      # baked | stock (§7.4)
    image_family: solti-worker-1
    disk_gb: 50
    spot: true
```

## Storage and registry (§3.3 / §3.4)

```yaml
storage:
  provider: builtin   # builtin | gcs | s3compat (gcs needs the gcp pass)
  bucket: solti
  prefix: solti-workspaces
  endpoint: ""        # empty + builtin → derived from the bundled objectstore
  access_key: ""      # external mode
  secret_key: ""

registry:
  provider: builtin   # builtin | oci
  repository: ""
  endpoint: ""        # empty + builtin → derived from the bundled registry:2
  username: ""
  password: ""
  proxy_remote_url: https://registry-1.docker.io   # read-only pull-through; empty disables
```

## Router, auth, secrets, public URLs

```yaml
router:
  kind: fixed_region_spot   # fixed_region_spot | scarcity_intra_cloud (§3.5)
  scarcity:
    base_url: ""
    api_key_env: SCARCITY_API_KEY

auth:
  password_login: true
  jwt_secret: ""            # ≥32 bytes; generated via randAlphaNum when empty

security:
  secrets_key: ""           # ≥32 bytes; generated via randAlphaNum when empty

server:
  public_url: ""            # e.g. https://solti.example.com (§7.2 SOLTI_API_URL)
gateway:
  public_ws_url: ""         # e.g. wss://solti.example.com/tunnel (§7.2 bundle)
```

## Bootstrap (§5)

```yaml
bootstrap:
  enabled: true
  allow_reapply: false
  user_email: admin@example.com
  user_password: ""             # REQUIRED while enabled — or use existing_password_secret
  existing_password_secret: ""  # secret providing bootstrap-user-password
  org_name: Main Org
  org_slug: main-org
  project_name: default
  project_slug: default
  api_key_name: bootstrap-key
```

`bootstrap.*` is mapped into a Secret; the generated `sk_` key (if any) lands in the `bootstrap-result` volume, never logged again (§5.2).

## Components and autoscaling (§10.2)

```yaml
components:
  api:            { replicas: 1, minReplicas: 1, maxReplicas: 5,  resources: { requests: { cpu: 100m, memory: 128Mi }, limits: { cpu: "1",  memory: 512Mi } } }
  scheduler:      { replicas: 1, minReplicas: 1, maxReplicas: 3,  resources: { requests: { cpu: 50m,  memory: 64Mi  }, limits: { cpu: 500m, memory: 256Mi } } }
  sessionGateway: { replicas: 1, minReplicas: 1, maxReplicas: 5,  resources: { requests: { cpu: 50m,  memory: 64Mi  }, limits: { cpu: 500m, memory: 256Mi } } }
  dashboard:      { replicas: 1, resources:     { requests: { cpu: 25m,  memory: 32Mi  }, limits: { cpu: 200m, memory: 128Mi } } }
```

HPAs: `api` 1→5, `scheduler` 1→3, `session-gateway` 1→5 (CPU 70%, custom tunnel-count metric optional). Scheduler replicas are safe by construction: `FOR UPDATE SKIP LOCKED` claiming + Redis locks/cooldowns.

Images: `images.registry: ghcr.io/solti-oss`, `images.tag` (defaults to `.Chart.AppVersion`), `images.pullPolicy: IfNotPresent`.

Scheduler tuning: `scheduler.tick: 5s`.

## Built-in stateful services and external switches

Each built-in has an `external` block (the existingCloudServices mode, §10.1/§10.2):

| Values key | Built-in default | External switch |
| --- | --- | --- |
| `postgres.builtin` / `postgres.external` | `postgres:18`, 5Gi PVC, generated password | `host`, `port`, `database`, `user`, `password` (or `existing_password_secret`) |
| `redis.builtin` / `redis.external` | `redis:8-alpine` | `addr` (`redis://host:6379/`) |
| `objectstore.builtin` / `objectstore.external` | `rustfs/rustfs`, 5Gi PVC | `endpoint`, `access_key`, `secret_key` |
| `registry2.builtin` / `registry2.external` | `registry:2`, 2Gi PVC, pull-through proxy | `endpoint` |

## Ingress

```yaml
ingress:
  enabled: true
  className: traefik   # k3s default
  host: solti.local
  tls:
    enabled: false
    secret: ""
```

## Cross-pod tunnel bridging

Viewer/worker connections are sticky to any gateway pod; frames for session *S* are relayed via Redis Pub/Sub channel `gw:tunnel:{S}`, so any gateway pod can serve either side — this is what makes the HPA bounds safe (spec §10.2).

## Related

- [Storage and registry](../concepts/storage-and-registry) — provider semantics behind the `storage.*`/`registry.*` keys.
- [Worker images](./worker-images) — producing the image referenced by `deployment.vm.image_family`.
