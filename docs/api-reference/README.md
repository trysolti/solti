# Solti Scheduler API — Reference (v4)

Single-page Redocly API reference for the **public** v4 Solti Scheduler API
(auth, agent sessions, cron agent sessions). The spec is hand-authored from
the Go handlers in `api/internal/server/` (source of truth: `server.go`,
`sessions.go`, `cron.go`, `middleware.go` + `api/internal/auth/`).

Excluded by design: `/internal/*` (worker plane, VM-token auth) and
`GET /metrics` (Prometheus ops endpoint).

## Commands

```sh
pnpm install
pnpm lint   # redocly lint openapi.yaml  (zero errors; warnings tolerated)
pnpm build  # -> api-reference-build/index.html (single-page reference)
```

Build generates curl + python code samples, uses Inter with neutral brand
colors (`#334155`) and disables Google Fonts / the download button.

## Firebase Hosting

`firebase.json` (target `api-docs`, public dir `api-reference-build`) and
`.firebaserc` map the `api-docs` target of project `solti-prod` to the
`solti-api-docs` site. Deploy manually with `firebase deploy --only
hosting:api-docs` — not automated here.
