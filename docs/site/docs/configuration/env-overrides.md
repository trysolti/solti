---
title: "Environment overrides"
description: "The SOLTI_ upper-snake convention, plus the complete list of environment variables the control plane parses."
sidebar_position: 3
---

# Environment overrides

Every config key is overridable by env: **`SOLTI_` + the upper-snake YAML path** — e.g. `SOLTI_DEPLOYMENT_CLOUD` overrides `deployment.cloud`. YAML wins parsing order is: file → env → defaults → validation, so env always beats the file.

## Examples

```bash
# deployment.cloud: gcp
export SOLTI_DEPLOYMENT_CLOUD=gcp

# storage.provider + endpoint for an external S3-compatible endpoint
export SOLTI_STORAGE_PROVIDER=s3compat
export SOLTI_STORAGE_ENDPOINT=https://s3.example.com
export SOLTI_STORAGE_BUCKET=solti-workspaces

# auth.oidc block
export SOLTI_AUTH_OIDC_ENABLED=true
export SOLTI_AUTH_OIDC_ISSUER=https://idp.example.com
export SOLTI_AUTH_OIDC_CLIENT_ID=solti
export SOLTI_AUTH_OIDC_CLIENT_SECRET_ENV=SOLTI_OIDC_CLIENT_SECRET
```

Boolean overrides accept `1`, `true`, `yes`, `on` (case-insensitive); integer overrides accept plain digits.

## Variables parsed by the code

These are the names read by `Config.applyEnvOverrides()` in `internal/config/config.go`:

| Variable | Overrides |
| --- | --- |
| `SOLTI_SERVER_LISTEN` | `server.listen` |
| `SOLTI_DATABASE_URL` / `SOLTI_SERVER_DB` | `server.db` |
| `SOLTI_SERVER_PUBLIC_URL` | `server.public_url` |
| `SOLTI_AUTH_JWT_SECRET_ENV` | `auth.jwt_secret_env` |
| `SOLTI_AUTH_PASSWORD_LOGIN` | `auth.password_login` |
| `SOLTI_AUTH_OIDC_ENABLED` | `auth.oidc.enabled` |
| `SOLTI_AUTH_OIDC_ISSUER` | `auth.oidc.issuer` |
| `SOLTI_AUTH_OIDC_CLIENT_ID` | `auth.oidc.client_id` |
| `SOLTI_AUTH_OIDC_CLIENT_SECRET_ENV` | `auth.oidc.client_secret_env` |
| `SOLTI_DEPLOYMENT_CLOUD` | `deployment.cloud` |
| `SOLTI_DEPLOYMENT_REGION` | `deployment.region` |
| `SOLTI_DEPLOYMENT_PROJECT_ID` | `deployment.project_id` |
| `SOLTI_DEPLOYMENT_VM_IMAGE` | `deployment.vm.image` |
| `SOLTI_DEPLOYMENT_VM_IMAGE_FAMILY` | `deployment.vm.image_family` |
| `SOLTI_DEPLOYMENT_VM_DISK_GB` | `deployment.vm.disk_gb` |
| `SOLTI_DEPLOYMENT_VM_SPOT` | `deployment.vm.spot` |
| `SOLTI_DEPLOYMENT_VM_SUBNET_ID` | `deployment.vm.subnet_id` |
| `SOLTI_DEPLOYMENT_AZURE_RESOURCE_GROUP` | `deployment.vm.azure_resource_group` |
| `SOLTI_STORAGE_PROVIDER` | `storage.provider` |
| `SOLTI_STORAGE_BUCKET` | `storage.bucket` |
| `SOLTI_STORAGE_PREFIX` | `storage.prefix` |
| `SOLTI_STORAGE_ENDPOINT` | `storage.endpoint` |
| `SOLTI_REGISTRY_PROVIDER` | `registry.provider` |
| `SOLTI_REGISTRY_REPOSITORY` | `registry.repository` |
| `SOLTI_REGISTRY_ENDPOINT` | `registry.endpoint` |
| `SOLTI_ROUTER_KIND` | `router.kind` |
| `SOLTI_ROUTER_SCARCITY_BASE_URL` | `router.scarcity.base_url` |
| `SOLTI_ROUTER_SCARCITY_API_KEY_ENV` | `router.scarcity.api_key_env` |
| `SOLTI_COST_PRICE_TABLE` | `cost.price_table` |
| `SOLTI_COST_MODEL_PRICE_TABLE` | `cost.model_price_table` |
| `SOLTI_TELEMETRY_PROMETHEUS` | `telemetry.prometheus` |
| `SOLTI_GATEWAY_PUBLIC_WS_URL` | `gateway.public_ws_url` |
| `SOLTI_REDIS_ADDR` | `redis.addr` |
| `SOLTI_SECURITY_SECRETS_KEY_ENV` | `security.secrets_key_env` |
| `SOLTI_NOTIFICATIONS_SLACK_WEBHOOK_URL` | `notifications.slack_webhook_url` |
| `SOLTI_NOTIFICATIONS_DISCORD_WEBHOOK_URL` | `notifications.discord_webhook_url` |
| `SOLTI_NOTIFICATIONS_DASHBOARD_BASE_URL` | `notifications.dashboard_base_url` |
| `SOLTI_NOTIFICATIONS_DIGEST_ENABLED` | `notifications.digest_enabled` |
| `SOLTI_NOTIFICATIONS_DIGEST_HOUR` | `notifications.digest_hour` |
| `SOLTI_NOTIFICATIONS_SMTP_HOST` | `notifications.smtp.host` |
| `SOLTI_NOTIFICATIONS_SMTP_PORT` | `notifications.smtp.port` |
| `SOLTI_NOTIFICATIONS_SMTP_USERNAME_ENV` | `notifications.smtp.username_env` |
| `SOLTI_NOTIFICATIONS_SMTP_PASSWORD_ENV` | `notifications.smtp.password_env` |
| `SOLTI_NOTIFICATIONS_SMTP_FROM` | `notifications.smtp.from` |
| `SOLTI_NOTIFICATIONS_SMTP_STARTTLS` | `notifications.smtp.starttls` |

## Secret values themselves

The values behind env-var *names* come from the environment at runtime:

- `SOLTI_JWT_SECRET` — HS256 signing secret (the default name; rename via `auth.jwt_secret_env`). Compose/Helm provide a dev default / generated value; local runs must export it.
- `SOLTI_SECRETS_KEY` — AES-256-GCM key sealing session `env` at rest (default name; rename via `security.secrets_key_env`).
- The Scarcity router key — whatever env name `router.scarcity.api_key_env` points at.
- The notification channel secrets — the env names `notifications.slack_webhook_url` / `notifications.discord_webhook_url` point at (hold the Slack/Discord incoming-webhook URLs), and whatever env names `notifications.smtp.username_env` / `notifications.smtp.password_env` point at (SMTP credentials). Webhook URLs are never logged by the senders.

## Deployment-packaged variables

The [docker-compose](../deployment/docker-compose) and [Helm](../deployment/helm) stacks add their own variables on top (`SOLTI_SCHEDULER_TICK`, `SOLTI_GATEWAY_LISTEN`, `SOLTI_API_URL`, `SOLTI_BUILTIN_STORE_IMAGE`, `SOLTI_DASHBOARD_PORT`, `SOLTI_STORAGE_ACCESS_KEY`/`SOLTI_STORAGE_SECRET_KEY` for the builtin store, the `SOLTI_BOOTSTRAP_*` block, and the bootstrap token pair `SOLTI_VM_TOKEN`/`SOLTI_API_URL` consumed by `soltivm-init`). These are deployment packaging, not `config.yaml` keys.
