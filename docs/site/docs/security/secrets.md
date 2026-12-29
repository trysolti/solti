---
title: "Credential broker & secrets"
description: "The §7.6 ladder: sealed project secrets, ${secrets.NAME} references, per-run host-IAM minting, external secret stores — and what the audit records."
sidebar_position: 5
---

# Credential broker & secrets

Worker VMs never hold long-lived cloud keys. At **dispatch time** — when the API assembles the §7.2 bootstrap bundle — the credential broker resolves what the run referenced, mints what the deployment's host identity can mint, and records what it did in `credential_refs`. Plaintext secret material exists only in memory and inside the bundle; it is never logged, stored unsealed, or returned by any API endpoint.

## The ladder (four origins, one syntax)

Template `env` **values** may carry references. Only referenced secrets are fetched and injected:

| Origin | Syntax | Where the value lives |
| --- | --- | --- |
| Project registry | `${secrets.NAME}` | `project_secrets`, sealed at rest (AES-256-GCM, `SOLTI_SECRETS_KEY`) |
| HashiCorp Vault | `${vault:NAME}` | your Vault KV mount |
| AWS Secrets Manager | `${aws_sm:NAME}` | your AWS account |
| GCP Secret Manager | `${gcp_sm:NAME}` | your GCP project |
| Azure Key Vault | `${azure_keyvault:NAME}` | your Key Vault |

Anything else that looks like a shell expansion (`${HOME}`, `${VAR:0:3}`) is **not** a broker reference and stays byte-for-byte untouched. A token that *looks* like a reference but names no known store (`${typo:x}`) is rejected at create time instead of silently landing unresolved.

References are allowed in env values only. At session creation the API validates that every `${secrets.NAME}` exists in the project registry (a missing name is a `404`-style error naming the reference) and stores the parsed list on the session as `secret_refs` — names only.

## 1. Project secret registry

```bash
# Store a secret (sealed immediately; never echoed back).
curl -X POST https://your-solti/v1/orgs/<org>/projects/<project>/secrets \
  -H "Authorization: Bearer <token>" \
  -d '{"name":"api_token","value":"...","description":"upstream token"}'

# List/read expose metadata only — no endpoint ever returns a value.
curl https://your-solti/v1/orgs/<org>/projects/<project>/secrets
```

- Names must match `[a-z0-9_]+` (max 128 chars), unique per project.
- Only the sealed box is stored (`sealed_value`); the sealed form cannot be opened without `SOLTI_SECRETS_KEY`.
- Rotation is `PATCH` with a new `value`; `updated_at` bumps and becomes the **version marker** the broker records in `credential_refs` when it injects the value.
- Deleting a secret referenced by a pending session makes that session **fail at dispatch** (`secret_missing:<name>`): a run without its referenced credentials must not start.

## 2. Reference resolution at dispatch

When the VM pulls its bootstrap bundle, the control plane:

1. opens the session's sealed env (the VM never sees the key),
2. parses the references, fetches **only the referenced names** (registry values are unsealed here; external stores are fetched at dispatch and never persisted),
3. substitutes the values into the bundle env — which the harness already passes to the session container,
4. writes `credential_refs` onto the session: per reference `{kind, store, name, version, sha256}` — the digest proves which value was injected without disclosing it.

## 3. Per-run host-IAM credentials (`broker.mode: host_iam`)

With host-IAM mode enabled, dispatch also mints a short-lived credential **for the run** from the deployment's own host-attached identity (decision B-3 — Solti never stores static keys):

| Cloud | Mechanism | Strength (§7.6) |
| --- | --- | --- |
| AWS | STS `AssumeRole` on `broker.aws_role_arn`, session tags `solti:session_id` + `solti:cron_session_id`, duration = the template timeout clamped to the STS minimum (900s) | strongest — tag-conditioned IAM policies scope per session |
| GCP | IAM Credentials `generateAccessToken` on `broker.gcp_service_account`, lifetime = min(timeout, 12h), scopes = `broker.gcp_scopes` | medium |
| Azure | **none** — documented passthrough | owner-accepted asymmetry (§7.6) |

Minted credentials are injected into the bundle env as `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` / `AWS_SESSION_TOKEN` (AWS) and `GOOGLE_OAUTH_ACCESS_TOKEN` (GCP). Mint failures fail the session before the VM boots.

**Azure asymmetry:** Azure gets no per-session mint; the run uses the host-assigned identity as-is and the broker records `azure:passthrough` in `credential_refs`. This is an accepted trade-off (2026-12-29), not a gap to fill silently.

An IAM policy can pin a role to Solti runs with tag conditions:

```json
{
  "Effect": "Allow",
  "Action": ["s3:*"],
  "Resource": "*",
  "Condition": {
    "StringEquals": {"aws:PrincipalTag/solti:session_id": "*"}
  }
}
```

## 4. External secret stores (`broker.sources`)

```yaml
broker:
  mode: host_iam            # none (default) | host_iam
  aws_role_arn: arn:aws:iam::123456789:role/solti-runs
  gcp_service_account: solti-runs@project.iam.gserviceaccount.com
  gcp_scopes:               # default: cloud-platform
    - https://www.googleapis.com/auth/cloud-platform
  sources:
    vault:
      addr: https://vault.example.com
      token_env: VAULT_TOKEN        # env var NAME; the value is never inline
      path_prefix: secret/data/solti
    aws_sm:
      region: us-east-1             # credentials = the host identity env contract
    gcp_sm:
      project: my-project           # token_env overrides the host metadata identity
    azure_keyvault:
      vault_url: https://solti.vault.azure.net
      token_env: AZURE_KV_TOKEN     # required; vault.azure.net-scoped bearer
```

Values fetched from external stores are used at dispatch only — never written to the database, never cached.

## Audit & reporting

`GET .../agent-sessions/{id}` and `GET .../cron-agent-sessions/{id}/runs/{runId}` (runs inherit via the linked session) include `credential_refs`: kinds, store/role refs, versions, value digests, mint scopes and expiries. **No entry ever carries secret material** — names are not secrets, digests are not values. The full surface:

- `secret` — `{store, name, version, sha256}` for every injected reference.
- `aws_sts` — `{ref: <role arn>, scope: {session_tags, duration_seconds}, expiry}`.
- `gcp_token` — `{ref: <service account>, scope: {scopes, lifetime_seconds}, expiry}`.
- `azure_passthrough` — `{ref: "azure:passthrough"}` (the §7.6 asymmetry note).

Failures are recorded name-only: the session error carries `secret_missing:<name>` or `broker_failed` — never underlying store output.

## Threat-model notes

- Plaintext appears in exactly two places: API memory during resolution and the VM's bootstrap bundle (mode 0600, one-time pull token). It is excluded from logs, events, audit rows and API responses by construction (the code paths that could echo it marshal fixed field sets).
- The registry is sealed with the same `SOLTI_SECRETS_KEY` as session env; losing the key loses the values (re-create + re-patch).
- `credential_refs.sha256` lets you diff which value generation a run used after a rotation.
- AWS session tags make per-session IAM scoping possible — the `solti:session_id` tag is always present (cron runs add `solti:cron_session_id`).

## Related

- [API keys](/security/api-keys) — `sk_` identities for the `/v1/*` surface above.
- [Threat model (lite)](/security/threat-model-lite) — where the broker's boundaries sit.
- API reference: `Project Secrets` endpoints, `CredentialRef` schema.
