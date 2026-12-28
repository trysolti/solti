---
title: "Storage and registry"
description: "Builtin MinIO/RustFS and registry:2 vs external providers; baked vs stock worker images; solti bake-image."
sidebar_position: 5
---

# Storage and registry

## Storage providers (spec §3.3)

```yaml
storage:
  provider: builtin     # builtin | gcs | s3 | azblob | s3compat
  bucket: ""            # required when provider != builtin
  prefix: solti-workspaces
  endpoint: ""          # only for s3compat
```

- **`builtin` (default)** — the Compose/Helm-bundled **MinIO** (the RustFS drop-in via `SOLTI_BUILTIN_STORE_IMAGE`; the Compose default image is `rustfs/rustfs` because `minio/minio` was stripped from Docker Hub upstream) exposed as `s3compat` with a generated root credential pair. Default when no external bucket is configured.
- **External providers** (`gcs`, `s3`, `azblob`, `s3compat`) use **Host-IAM-derived credentials** (ADC / instance profile / managed identity) — never static user keys. `bucket` is mandatory; `endpoint` only applies to `s3compat`.

Workspaces and `chat.jsonl` transcripts are written here; sessions reach them via **presigned GET/PUT URLs** in the bootstrap bundle — the VM itself holds no storage credentials (spec §7.2).

## Registry providers (spec §3.4)

```yaml
registry:
  provider: builtin     # builtin | gar | ecr | acr | oci
  repository: ""        # required when provider != builtin
  endpoint: ""          # internal registry:2 URL used by the builtin pull proxy
```

- **`builtin` (default)** — the bundled **`registry:2`** exposed as `oci`. The API **proxies blob pulls over its own `/v2/` domain**, so VMs need no registry-specific inbound configuration. In the Compose stack the bundled registry also runs as a **read-only pull-through cache** of Docker Hub (`SOLTI_REGISTRY_PROXY_REMOTEURL`); local pushes are unsupported in proxy mode — baked images need an external registry.
- **External providers** (`gar`, `ecr`, `acr`, generic `oci`) require `repository`; pull credentials handed to VMs are **short-lived (≤ 60 min)**.

## Baked vs stock worker images

`deployment.vm.image` selects how worker VMs are built (spec §7.4):

### `baked`

One-command Packer bake against your own account, authenticated with host-attached IAM (no stored cloud keys):

```bash
solti bake-image --cloud gcp --region us-central1 [--var key=val] [--pin]
```

Runs `deploy/packer/<cloud>.pkr.hcl` (GCP / AWS / Azure templates), installs the pinned agent runtime, `soltivm-init`, and container runtime, and produces image family `solti-worker-1` (default `image_family`; semver-suffixed families per spec §7.4) in **your** account. With `--pin` the produced image ref is recorded locally (`~/.solti/image-pin.json`). See [Worker images](../deployment/worker-images).

### `stock`

Zero-bake fallback on stock **Ubuntu 24.04 LTS** images (GCP `ubuntu-2404-lts-amd64`, AWS `ubuntu-noble-24.04-amd64-server-*` resolved via SSM, Azure `Canonical:ubuntu-24_04-lts:server:latest`); cloud-init installs the agent runtime on first boot. Accepted trade-off: slower first-boot cold start. This is the config default (`deployment.vm.image: stock`).

## Related

- [Single-cloud IAM](./single-cloud-iam) — where external credentials come from.
- [VM lifecycle](./vm-lifecycle) — how the bundle uses presigned URLs and pull creds.
