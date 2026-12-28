# docs

docs.solti.run / solti.run / api.docs.solti.run content — landing + docs +
API reference for the Open-Source Solti Scheduler (solti-oss spec §2).

| App | Path | Domain | Stack |
| --- | --- | --- | --- |
| Landing | [`landing/`](./landing/) | `solti.run` | React 18 + Vite + TypeScript SPA |
| Docs site | [`site/`](./site/) | `docs.solti.run` | Docusaurus 3 + local search |
| API reference | [`api-reference/`](./api-reference/) | `api.docs.solti.run` | OpenAPI 3.1 + Redocly single-page build |

## Development

Each app is a standalone pnpm package:

```sh
cd landing        && pnpm install && pnpm dev        # landing SPA
cd site           && pnpm install && pnpm start      # docusaurus dev server
cd api-reference  && pnpm install && pnpm build      # rebuilds api-reference-build/
```

## Deploy

All three deploy to Firebase Hosting project **`solti-prod`** (custom
domains attached: `solti.run` → site `solti-landing`, `docs.solti.run` →
site `solti-docs-v4`, `api.docs.solti.run` → site `solti-api-docs-v4`;
the `solti-docs`/`solti-api-docs` site IDs are still reserved by the
deleted-pending v3 project `solti-487108`). Each app has its own
`firebase.json` + `.firebaserc` with matching hosting targets:

```sh
cd landing        && firebase deploy --only hosting:landing  --project solti-prod
cd site           && firebase deploy --only hosting:docs     --project solti-prod
cd api-reference  && firebase deploy --only hosting:api-docs --project solti-prod
```

DNS lives in `v4/infra/cloudflare` (terraform; pattern per domain:
`A 199.36.158.100` + `TXT hosting-site=<site-id>`, mirroring
`scarcity.solti.run`).

## Content rules

- All docs content is **English**.
- v4 strips the v3 SaaS surface (spec B-1): no plans/billing/credits/
  Connections/WIF. Cost figures are estimates only.
- Every command, config key, and endpoint in `site/` and
  `api-reference/openapi.yaml` is grounded in the monorepo code
  (`api/internal/server/server.go`, `internal/config`, `cli/`, `deploy/`,
  `sdks/`) and the constitution spec
  (`v4/solti-specs/constitution/solti-oss/spec.md`).
