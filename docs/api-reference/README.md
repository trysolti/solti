# Solti Scheduler API — Reference

Single-page Redocly API reference for the **public** Solti Scheduler API
(auth, agent sessions, cron agent sessions). The spec is hand-authored to
match the API handlers in the Solti server source tree.

Worker-plane endpoints (authenticated by one-time VM tokens) and
`GET /metrics` (Prometheus ops endpoint) are not part of the public API.

## Commands

```sh
pnpm install
pnpm lint   # redocly lint openapi.yaml  (zero errors; warnings tolerated)
pnpm build  # -> api-reference-build/index.html (single-page reference)
```

Build generates curl + python code samples, uses Inter with the Solti brand
accent (`#d97706`), and disables Google Fonts / the download button.

## Hosting

`firebase.json` (target `api-docs`, public dir `api-reference-build`) and
`.firebaserc` map the `api-docs` target to the reference site. Deploy
manually with `firebase deploy --only hosting:api-docs` — not automated here.
