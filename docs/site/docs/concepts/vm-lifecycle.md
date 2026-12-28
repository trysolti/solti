---
title: "VM lifecycle"
description: "Provision → one-time VM-token bootstrap → session container → idle-kill → teardown, end to end."
sidebar_position: 3
---

# VM lifecycle

Every agent session owns exactly one VM in your cloud account. The lifecycle has five phases (spec §7.1, §7.2, §8).

## 1. Provision

The scheduler picks up a session in state `scheduled` and asks the placement router for region/zone (default: `fixed_region_spot` — your configured home region, spot per `deployment.vm.spot`, spec §3.5). It then provisions through the `ComputeProvider` for your single cloud (spec §3.2), using the **host's attached identity**. The session moves `scheduled → provisioning`.

## 2. One-time VM-token bootstrap

The VM is created with a cloud user-data payload (GCP `startup-script`, AWS `cloud-init` user-data, Azure `CustomData`) containing only (spec §7.2):

- `SOLTI_API_URL` — the API base URL reachable from the VM,
- `SOLTI_VM_TOKEN` — a single-use token with a **15-minute TTL**, pre-bound to the session,
- a region hint.

The `soltivm-init` boot script (present in [baked](./storage-and-registry#baked-vs-stock-worker-images) or stock images) calls:

```
POST {SOLTI_API_URL}/internal/vm/bootstrap
Authorization: Bearer <SOLTI_VM_TOKEN>
```

The API verifies the token is unused and unexpired, **binds it to the observed provider VM id** (fetched from the cloud metadata server and compared with the provisioning record), and marks it used. A mismatched instance id is rejected with `403` and the session is marked `failed:vm_identity_mismatch`.

The response is the **bootstrap bundle**: the session payload (image ref, prompt/env/secrets), short-lived registry pull credentials, presigned workspace GET/PUT URLs, the tunnel join token (WSS), and cost-estimate metadata.

## 3. Session container

The VM pulls the template image (through the API's `/v2/` proxy for the builtin registry) and starts the session container. The session moves `provisioning → booting → running`; while an agent turn executes it is `turn_running`. The prompt of a cron run is dispatched by the gateway **on tunnel connect**, not at spawn (spec §9.1).

## 4. Idle kill

When a session is `running` with **no viewer for 15 minutes**, the scheduler tears the VM down (spec §8). The rule is suppressed:

- while the session is in `turn_running` (this is what keeps cron runs alive with nobody watching), and
- while a viewer has the session open.

The `idle_since` timestamp on the session row drives this.

## 5. Teardown

On terminal states (`completed`, `failed`, `canceled`) or idle kill, the session moves `tearing_down`: the API syncs `chat.jsonl` and the workspace volume to the storage provider **before** the row closes (spec §7.1). `Teardown` is idempotent — it must succeed on an already-deleted VM (spec §3.2). Provisioning and teardown transitions are guarded by Redis locks and cooldowns to prevent thrash (spec §8).

An **orphan reaper** sweeps hourly via `ComputeProvider.ListOrphans(labels)` for VMs whose session row is already terminal, and tears them down idempotently.

## Security posture

Port 22 is never opened; firewalls default-deny ingress; everything the VM sends to the control plane after bootstrap is outbound (tunnel WSS + log/status callbacks). See [Threat model (lite)](../security/threat-model-lite) and [Transport](../security/transport).
