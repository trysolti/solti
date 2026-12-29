---
title: "Security"
description: "The security posture: host-attached IAM, short-lived session tokens, outbound-only workers, hashed keys, transport."
sidebar_position: 1
slug: /security
---

# Security

The posture in three sentences: the control plane uses **only the identity attached to the host it runs on**; worker VMs hold **no long-lived cloud keys** — everything they get is short-lived and session-scoped; and after bootstrap, worker traffic is **strictly outbound**.

- [Threat model (lite)](/security/threat-model-lite) — assets, boundaries, and mitigations as implemented.
- [API keys](/security/api-keys) — `sk_` key format, hashing, scoping, and rotation.
- [Credential broker & secrets](/security/secrets) — sealed project secrets, `${secrets.NAME}` references, per-run host-IAM minting, external stores (§7.6).
- [Transport](/security/transport) — the WSS tunnel, viewer relay, and signed internal calls.
