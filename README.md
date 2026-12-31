# Solti Scheduler

A self-hostable scheduler for AI agent sessions: define a session template
(prompt, model provider/model, container image, env, timeout), and Solti
provisions a spot VM **in your own cloud account**, runs the session
container, tunnels it, streams it, and tears it down — with cron scheduling
for recurring agent sessions.

Think "Kubernetes Jobs + CronJobs for agent sessions, without the cluster":
single VM node per session, single cloud per deployment
(GCP / AWS / Azure, host attached-IAM only — zero stored cloud keys).

## Repository layout

| Path | Component | Language |
| --- | --- | --- |
| `api/` | `solti-api` — REST API, built-in auth, first-boot bootstrap, provider orchestration, cost estimation | Go |
| `scheduler/` | `solti-scheduler` — tick loop, dispatch, cron sessions, idle-kill, teardown | Go |
| `session-gateway/` | `solti-session-gateway` — outbound-only worker tunnel (WSS) + viewer relay | Go |
| `dashboard/` | `solti-dashboard` — operator web UI (single-tenant, self-hosted) | React + TypeScript |
| `cli/` | `solti` CLI — PKCE login, session & cron management, `solti bake-image` | Go |
| `sdks/` | Go / TypeScript / Python client SDKs | — |
| `deploy/` | docker-compose, Helm chart, Packer templates (see below) | — |
| `migrations/` | SQL migrations, embedded into `solti-api` | SQL |
| `docs/` | docs.solti.run content | — |

### Workstream status

This repository is being built in workstreams (W2 first). What exists today:

- **Monorepo skeleton + Go module graph** — all components compile
  (`go build ./...`); scheduler / session-gateway are health-server
  skeletons pending W3 (provider layer & VM lifecycle), W4 (packaging),
  W5 (cron sessions).
- **Built-in auth** (`api/internal/auth`, spec §4): argon2id
  email/password, `sk_` API keys (SHA-256 hashed, revocable), HS256 JWT
  access/refresh tokens, CLI PKCE (S256, loopback).
- **Declarative headless first-boot bootstrap** (`api/internal/bootstrap`,
  spec §5): YAML/env contract, digest idempotency, single-transaction
  apply, `bootstrap-result.json` artifact.
- **Dashboard shell** (`dashboard/`) with the 1-org/1-project
  auto-redirect rule (spec §5.3), unit-tested.
- **SaaS strip audit** (`tools/strip-audit.sh`) — CI-enforced grep audit
  that keeps v3 SaaS monetization machinery out of the tree (spec §1.1).

## Quick start (development)

Prerequisites: Go ≥ 1.27, pnpm ≥ 10, Docker (for the Postgres integration
test), PostgreSQL 18 / Redis for a local API run.

```sh
make check          # go vet + go build ./... + go test ./... + dashboard build/test + strip audit
make test-integration   # boots a disposable postgres:18 container, runs bootstrap integration tests, cleans up
```

Run the API locally:

```sh
export SOLTI_DATABASE_URL=postgres://postgres:postgres@localhost:5432/solti
export SOLTI_JWT_SECRET=dev-secret-change-me
export SOLTI_BOOTSTRAP_USER_EMAIL=admin@example.com
export SOLTI_BOOTSTRAP_USER_PASSWORD=dev-password
export SOLTI_BOOTSTRAP_ORG_NAME="Main Org"
export SOLTI_BOOTSTRAP_PROJECT_NAME=default
go run ./api/cmd/solti-api
```

The API applies migrations, bootstraps the initial user/org/project, then
listens on `:8080` (`/healthz`, `/readyz`, `/metrics`).

## License

Split per artifact — see [NOTICE.md](./NOTICE.md):

- **Scheduler product** (server, agent harness, VM init, CLI, dashboard,
  deploy, tools): AGPL-3.0-only — see [LICENSE](./LICENSE).
- **Client SDKs** (`sdks/go`, `sdks/ts`, `sdks/python`) and the reference
  agent image (`deploy/agent-image/`): Apache-2.0 (per-directory LICENSE).
- **Docs** (`docs/`): CC-BY-4.0.

Contributions are accepted under the
[CLA](./CLA.md). Copyright (c) 2026 Solti — sole proprietorship of
Hwang Hyeongyu.
