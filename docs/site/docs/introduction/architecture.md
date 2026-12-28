---
title: "Architecture"
description: "Control plane, data services, worker VMs, and the outbound-only tunnel that connects them."
sidebar_position: 3
---

# Architecture

A Solti deployment has three planes: a **control plane** you host, **data services** you host alongside it, and short-lived **worker VMs** that Solti provisions in your cloud account, one per agent session.

import ArchitectureDiagram from "@site/src/components/ArchitectureDiagram";

<ArchitectureDiagram />

## Control plane (spec §2)

| Component | Role |
| --- | --- |
| `solti-api` | REST API (`:8080`), built-in auth, declarative first-boot bootstrap, VM provisioning orchestration, provider adapters, cost estimation. Applies embedded SQL migrations at startup. Serves `/healthz`, `/readyz`, `/metrics` (spec §12). |
| `solti-scheduler` | Tick loop (default 5 s). Claims due work with Postgres `FOR UPDATE SKIP LOCKED` — safe for multiple replicas — and guards non-idempotent transitions with Redis locks and cooldowns (spec §8). Runs cron agent sessions and the idle-kill rule. |
| `solti-session-gateway` | Exposes `wss://…/tunnel` (worker side) and `wss://…/view` (human viewer side). Multi-pod deployments relay frames for a session *S* over the Redis Pub/Sub channel `gw:tunnel:{S}` (spec §7.3, §10.2). |
| `solti-dashboard` | React/TypeScript SPA served by nginx. Single-tenant operator UI with the 1-org/1-project auto-redirect rule (spec §5.3). |

## Data services

| Service | Purpose |
| --- | --- |
| **Postgres 18** | All durable state: users, orgs, projects, API keys, agent sessions, cron sessions and runs, VM tokens, session events. Migrations are embedded in `solti-api` and applied automatically under a Postgres advisory lock (spec §6). |
| **Redis** | Distributed locks (`SET NX PX`), cooldowns, login-rate-limit token bucket, tunnel Pub/Sub bridging. Optional: single-node deployments without Redis fall back to in-process coordination (spec §3.1, §8). |
| **Object store (builtin)** | Bundled MinIO or the RustFS drop-in, exposed as S3-compatible storage for workspaces and `chat.jsonl` transcripts (spec §3.3). Switchable to external GCS/S3/Azure Blob. |
| **`registry:2` (builtin)** | Bundled OCI registry for session images. VMs pull blobs through the API's own `/v2/` proxy, so the registry needs no VM-reachable inbound endpoint (spec §3.4). Switchable to GAR/ECR/ACR/generic OCI. |

## Worker VMs and the tunnel

The scheduler provisions one spot VM per agent session via the cloud provider API, authenticated with the **host's attached identity** — workers never receive long-lived cloud keys (spec §3). The VM bootstraps itself with a **one-time, 15-minute VM token** delivered through cloud user-data, then everything the VM needs arrives as a single bootstrap bundle over HTTPS (spec §7.2).

After bootstrap, all VM→control-plane traffic is **outbound-only**: a WSS tunnel to `solti-session-gateway` plus log/status callbacks to the API. No inbound ports are opened on the worker; port 22 is never used (spec §7.2). A human viewer connects to the gateway's `/view` endpoint and frames are relayed between viewer and session process.

## Where to go next

- The full VM lifecycle: [VM lifecycle](../concepts/vm-lifecycle).
- How the single-cloud IAM model works: [Single-cloud IAM](../concepts/single-cloud-iam).
- Storage and registry providers: [Storage and registry](../concepts/storage-and-registry).
