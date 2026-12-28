---
title: "Auth and keys"
description: "Built-in argon2id auth, sk_ API keys, HS256 JWTs, CLI PKCE login, and the first-boot bootstrap."
sidebar_position: 4
---

# Auth and keys

Auth is **built into `solti-api`** — no separate auth service (spec §4, decision B-2). The identity model is single-tenant-friendly: `users` → `orgs` (via `org_members`, roles `org_admin` | `member`) → `projects`. All privileged writes require `org_admin`.

## Email/password

- Stored as **argon2id** hashes (`users.password_hash`).
- Login is **rate-limited** (a Redis token bucket when Redis is configured; an in-process fixed window — 10 attempts/minute — otherwise). Unknown email and wrong password return the **same** response, with a timing-parity hash comparison, so accounts cannot be enumerated.
- Email verification is **off by default** in self-host mode.

## API keys (`sk_`)

- Format: `sk_<35 chars>`, generated with a secure random source.
- Stored **hashed** (SHA-256); only the first 11 characters are kept in cleartext as a display prefix.
- Scoped to an org, or optionally to one project within it (`project_id: null` = org-scoped).
- **Revocable**; `last_used_at` is tracked.
- Sent as `Authorization: Bearer sk_...` on `/v1/*`. API keys are org/project **machine identities** — they never identify a user on user-scoped routes.

See [API keys](../security/api-keys) for lifecycle and rotation.

## JWTs

- **HS256**, signed with the secret named by `auth.jwt_secret_env` (default `SOLTI_JWT_SECRET`; Compose/Helm generate one when unset).
- **15-minute access** tokens, **30-day refresh** tokens.
- `POST /v1/auth/login` returns the pair; `POST /v1/auth/refresh` rotates it.

## CLI login (PKCE)

`solti login` uses the authorization-code flow with **PKCE (S256)** over a loopback redirect (spec §4):

1. The CLI listens on `127.0.0.1:<random free port>` and opens your browser at `GET /auth/cli/start?code_challenge=…&state=…&redirect_uri=…`.
2. The dashboard asks you to **approve** the login (`POST /v1/auth/cli/approve`, authenticated with your browser session) and mints a single-use code.
3. The browser redirects to the CLI's loopback callback (`?code&state`); the state is validated.
4. The CLI exchanges code + verifier at `POST /auth/cli/token` (no bearer auth — the code plus PKCE verifier *is* the proof).

The refresh token is stored in the **OS keychain**, with an 0600 credential file as fallback; `solti logout` removes both. Deep-link redirects (`solti://`) are also accepted.

## External OIDC (optional)

`auth.oidc.enabled` enables a standard authorization-code flow against any external IdP; claims map `sub` + `issuer` onto `users.oidc_subject/oidc_issuer`. The client secret is referenced by env-var name, never inlined. Disabling password login requires OIDC to be enabled (spec §3.1).

## First-boot bootstrap

Fresh installs come up already authenticated: the declarative bootstrap (spec §5) creates the initial user, org, project — and optionally a first `sk_` API key — from `/etc/solti/bootstrap.yaml` (`SOLTI_BOOTSTRAP_FILE`) or inline `SOLTI_BOOTSTRAP_*` envs, in a single transaction, idempotently guarded by a SHA-256 digest of the declaration:

```yaml
version: 1
allow_reapply: false
user:
  email: admin@example.com
  password_env: SOLTI_BOOTSTRAP_USER_PASSWORD   # literal allowed only in the YAML file
  display_name: Admin
org:
  name: Main Org
  slug: main-org
project:
  name: default
  slug: default
api_key:                          # optional block
  name: bootstrap-key
  key_env: SOLTI_BOOTSTRAP_API_KEY   # unset → a random sk_ key is generated
```

Runs only when `SOLTI_BOOTSTRAP_FILE` is set or any `SOLTI_BOOTSTRAP_*` env is present. A generated API key is logged **once** and written to `/data/bootstrap-result.json` (mode 0600) — see [Bootstrap re-runs](../troubleshooting/common-issues#bootstrap-re-runs). After login, the dashboard redirects to your project page when you are a member of exactly one org with exactly one project (spec §5.3).
