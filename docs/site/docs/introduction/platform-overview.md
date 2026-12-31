---
title: "Platform overview"
description: "What Solti is, and what ships in the open-source distribution."
sidebar_position: 2
---

# Platform overview

Solti is a **self-hostable scheduler for AI agent sessions**. You define a *session template* (prompt, system prompt, model provider/model, container image, environment, timeout) and Solti:

1. provisions a spot VM **in your own cloud account** (GCP, AWS, or Azure),
2. runs the session container on that VM,
3. connects it to the control plane through an **outbound-only WebSocket tunnel**,
4. lets a human view the live session,
5. and tears the VM down when the session is done.

Recurring agent sessions run on cron schedules with timezone support and concurrency policies.

## Why Solti

- **One VM per session.** Every agent session gets its own spot VM, so a stuck or noisy run never affects another session.
- **Workers run in your cloud account.** Solti provisions VMs under your IAM; there is no Solti-operated fleet holding your prompts, workspaces, or images.
- **No stored cloud credentials.** The control plane authenticates with the identity attached to its host (ADC, instance profile, or managed identity), and worker VMs receive only short-lived, session-scoped tokens.
- **One cloud per deployment.** Each deployment targets exactly one of `gcp`, `aws`, or `azure`, so there is no cross-cloud routing to configure or audit.
- **No cluster to manage.** `docker compose up -d` brings up the whole control plane on one node; move to the Helm chart when you want autoscaling.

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



## Self-hosted, estimation-only

Solti is fully self-hosted: everything above runs in **your** infrastructure, against **your** cloud account. There are no plans, billing, quotas, or payment flows, and your sessions, workspaces, and images live in your own account. The only cost-related feature is **estimated** cloud-cost visibility per session, derived from provider price data (see [Cost estimation](../concepts/cost-estimation)).

## Licensing

Split per artifact: the scheduler product (server, harness, CLI,
dashboard) is **AGPL-3.0**; the client SDKs and the reference agent
image are **Apache-2.0**; the docs are **CC-BY-4.0**. See
[NOTICE.md](https://github.com/solti-oss/solti/blob/master/NOTICE.md)
for the full map and the
[CLA](https://github.com/solti-oss/solti/blob/master/CLA.md) for
contributing.

## Next steps

- Run the single-node stack in minutes: [Quickstart](../getting-started/quickstart).
- Understand the moving parts: [Architecture](./architecture).
