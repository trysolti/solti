---
title: "Migrating from v3"
description: "What the open-source v4 Solti Scheduler removed from the v3 SaaS platform, and what replaced it."
sidebar_position: 5
---

# Migrating from v3

The v4 Solti Scheduler is a different product from the v3 SaaS platform: it is the **self-hosted scheduler core**, stripped of the hosted monetization machinery. This page lists what was removed, what replaced it, and what carried over.

## Removed in v4 (spec §1.1, decisions B-1/B-2/B-3)

The v3 SaaS surface was **removed, not disabled**. v4 contains none of:

- SaaS plans, pricing pages, subscriptions, and plan-gating middleware
- Credit grants and credit ledgers
- `402 Payment Required` quota gates and zero-balance circuit breakers
- Billing cyclers and first-party metering cronjobs
- The `solti-admin-dashboard` service
- **Connections / Workload Identity Federation (WIF)** — user-issued OIDC tokens, GitHub App connections, and static-credential connections do not exist in v4
- The external **Authorizer** container and its Sealed Secrets key infrastructure
- The **Solti-operated VM fleet** — v4 workers run exclusively in *your* cloud account (spec §3)
- Inbound **SSH port-22 credential injection** for workers (spec §7.2)

## What replaced them

| v3 | v4 replacement |
| --- | --- |
| Hosted auth service | Auth built into `solti-api`: argon2id email/password, `sk_` API keys, HS256 JWTs, CLI PKCE (spec §4) |
| Interactive account setup | Declarative first-boot bootstrap via YAML or env — a fresh install comes up with a user, org, and project already created (spec §5) |
| Connections/WIF cloud access | Host-attached IAM: GCP ADC/service account, AWS instance profile/IRSA, Azure managed identity — one cloud per deployment, zero stored cloud keys (spec §3) |
| Port-22 worker access | One-time `SOLTI_VM_TOKEN` HTTPS bootstrap pull, then outbound-only WSS tunnel (spec §7.2) |
| Multi-cloud placement | `fixed_region_spot` router (default) or the optional Scarcity *intra-cloud* router — strictly single-cloud (spec §3.5) |

## What carried over

- The scheduling model: declarative sessions plus cron scheduling, now [cron agent sessions](../concepts/cron-agent-sessions) with timezone-aware schedules and concurrency policies.
- **Estimated cloud-cost visibility** is kept: every session surfaces an *estimated* hourly/total cost from provider price data. Estimation only — v4 has no invoicing, charging, or payment integration (spec §1.1, §11).

## Practical notes

- Existing v3 API credentials (Connections, WIF tokens) have no v4 equivalent; authenticate with `sk_` API keys or JWTs instead ([Auth and keys](../configuration/auth-and-keys)).
- v3 docs described billing, credits, and dashboards that do not exist here; treat any such page as historical.
- The v4 REST surface is smaller and documented per resource: agent sessions and cron agent sessions under `/v1` ([CLI](../client-tools/cli), [API Reference](https://api.docs.solti.run)).
