---
title: "API keys"
description: "sk_ key format, SHA-256 hashing at rest, org/project scoping, revocation, and rotation."
sidebar_position: 3
---

# API keys

`sk_` API keys are machine identities for `/v1/*` (spec §4).

## Format and storage

- Format: `sk_` + 35 chars of secure randomness.
- **Only the SHA-256 hash is stored** (`api_keys.key_hash`); the first 11 characters are kept as a display `prefix`, so a leaked database cannot leak usable keys.
- Metadata kept alongside: owning user, org, optional project (`null` = org-scoped), name, `created_at`, `last_used_at`, `revoked_at`.

## Using a key

```bash
curl -H "Authorization: Bearer sk_..." \
  https://your-solti/v1/orgs/<org>/projects/<project>/agent-sessions
```

Scoping is enforced per request: an `sk_` key must match the org (and the project, when project-scoped) of the resources it touches. Keys identify orgs/projects, **not users** — user-scoped routes (e.g. `GET /v1/me/summary`) require a JWT.

## Creating keys

Three ways:

1. The **first-boot bootstrap** can create one (`api_key:` block, or `SOLTI_BOOTSTRAP_API_KEY_NAME`): the plaintext key is logged **once** at startup and written to `/data/bootstrap-result.json` (mode 0600), never logged again (§5.2).
2. The dashboard (org_admin) — privileged writes require the `org_admin` role (§4).
3. The REST surface used by the dashboard.

## Revocation and rotation

- Revoke a key (set `revoked_at`); revoked keys stop authenticating immediately.
- Rotate by creating a new key and revoking the old one — there is no in-place update, by design (hash-only storage means keys cannot be "changed").

## Related

- [Auth and keys](../configuration/auth-and-keys) — how keys sit next to passwords, JWTs, and CLI login.
- [Threat model (lite)](./threat-model-lite) — why hash-only storage matters.
