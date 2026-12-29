---
title: "Threat model (lite)"
description: "What Solti protects, what it assumes, and the concrete mitigations in the implementation."
sidebar_position: 2
---

# Threat model (lite)

A conservative map of Solti's security properties. Not a formal threat model; a statement of what is and isn't true.

## Assets

| Asset | Protection |
| --- | ---|
| Session `env` values (may contain model API keys) | **Sealed at rest** with AES-256-GCM using `SOLTI_SECRETS_KEY`; session creation fails closed when the key is missing |
| Cloud access | **Host-attached IAM only** (GCP ADC/SA, AWS instance profile/IRSA, Azure managed identity). **Zero stored cloud keys** anywhere in Solti |
| `sk_` API keys | Stored **SHA-256 hashed** with an 11-char display prefix; revocable — see [API keys](./api-keys) |
| JWT signing secret | HS256, from `SOLTI_JWT_SECRET`; Compose/Helm generate one when unset |
| Passwords | argon2id hashes; login rate-limited; unknown-email and wrong-password responses are identical with timing-parity comparison |
| `chat.jsonl` transcripts and workspaces | Written to your storage provider via presigned URLs; external buckets use Host-IAM-derived credentials |

## The worker boundary

Workers are the least-trusted runtime. The design keeps what they know minimal and short-lived:

1. Cloud user-data carries only `SOLTI_API_URL` and a **single-use** `SOLTI_VM_TOKEN` with a **15-minute TTL**, pre-bound to the session.
2. The token is exchanged once for the bootstrap bundle; the API **binds the token to the observed provider VM id** from the metadata server. A mismatched instance id is rejected (`403`, session `failed:vm_identity_mismatch`).
3. The bundle itself is session-scoped: short-lived registry pull creds (≤ 60 min), presigned workspace GET/PUT URLs, one tunnel join token.
4. **Port 22 is never opened**; firewalls default-deny ingress; everything after bootstrap is outbound (tunnel WSS + log/status callbacks).

## What this model does *not* protect against

- A compromised worker VM can read its own session's bundle contents (prompt, env, workspace) — by design it must run the session.
- An operator of the host running the control plane can read the sealed secrets key and the database. Self-hosted means your trust boundary ends at your own infrastructure.
- TLS trust depends on the ingress/LB terminating TLS properly — see [Transport](./transport).
- Spot VMs run on shared cloud hardware; treat anything written to local disk as ephemeral and non-sensitive ([VM lifecycle](../concepts/vm-lifecycle)).

## Banned by construction

The codebase is kept minimal by design: the repository contains no billing, quota-gating, admin-dashboard, or static-credential-connection code paths. The project ships only the scheduler core documented in these pages.
