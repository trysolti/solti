---
title: "Platform overview"
description: "What the Solti Scheduler is, where it fits, and what ships in the open-source v4."
sidebar_position: 2
---

# Platform overview

Solti Scheduler is a **self-hostable scheduler for AI agent sessions**. You define a *session template* — prompt, system prompt, model provider/model, container image, environment, timeout — and Solti:

1. provisions a spot VM **in your own cloud account** (GCP, AWS, or Azure),
2. runs the session container on that VM,
3. connects it to the control plane through an **outbound-only WebSocket tunnel**,
4. lets a human view the live session,
5. and tears the VM down when the session is done.

Recurring agent sessions run on cron schedules with timezone support and concurrency policies (spec §1).

## Positioning

> "Kubernetes Jobs + CronJobs for agent sessions, **without the cluster**." (spec §1)

- **Single VM node per session** — each agent session gets its own VM; there is no shared node pool to manage.
- **Single cloud per deployment** — one deployment targets exactly one of `gcp`, `aws`, or `azure`, using the **host's attached identity** (ADC, instance profile, or managed identity). No cross-cloud routing, ever (spec §3).
- **No Solti-operated fleet** — workers run in *your* cloud account, under your IAM.

## What is in the box

| Component | Language | Role |
| --- | --- | --- |
| `solti-api` | Go | REST API, built-in auth, first-boot bootstrap, provider orchestration, cost estimation |
| `solti-scheduler` | Go | Session dispatch, cron agent session ticks, idle-kill, teardown |
| `solti-session-gateway` | Go | Outbound-only worker tunnel (WSS), live viewer relay |
| `solti-dashboard` | React + TypeScript | Operator web UI (single-tenant, self-hosted) |
| `solti` CLI | Go | PKCE login, cron management, `solti bake-image` |
| Postgres 18 | — | All durable state |
| Redis | — | Distributed locks/cooldowns, Pub/Sub tunnel bridging |
| RustFS / MinIO | — | Built-in S3-compatible workspace and chat-log storage |
| `registry:2` | — | Built-in OCI registry for session images |

(spec §2)

## What v4 deliberately does *not* have

The open-source v4 has **no SaaS surface** (spec decision B-1, spec §1.1): no plans, no billing, no credits, no 402 quota gates, no Connections/Workload Identity Federation, no admin dashboard. The only cost-related feature kept is **estimated** cloud-cost visibility per session, derived from provider price data (spec §11) — see [Cost estimation](../concepts/cost-estimation).

## Licensing

Apache-2.0 / MIT per-artifact split (open decision F-1, spec §0/§1 — to be finalized before the first public release).

## Next steps

- Run the single-node stack in minutes: [Quickstart](../getting-started/quickstart).
- Understand the moving parts: [Architecture](./architecture).
- Coming from the v3 platform: [Migrating from v3](./migrating-from-v3).
