# NOTICE — Solti licensing map

Copyright (c) 2026 **Solti** (솔티) — the sole proprietorship
(개인사업자) of Hwang Hyeongyu (황현규), trading as "Solti".

Solti is free software licensed per artifact (owner decision F-1,
2026-12-30):

| Artifact | Paths | License |
| --- | --- | --- |
| Scheduler product — server, agent harness, VM init, CLI, dashboard, deployment, dev tools, root build files | `api/`, `internal/`, `scheduler/`, `session-gateway/`, `if/`, `migrations/`, `dashboard/`, `cli/`, `tools/`, root files | **AGPL-3.0-only** (`LICENSE`) |
| Client SDKs | `sdks/go`, `sdks/ts`, `sdks/python` | **Apache-2.0** (per-directory `LICENSE`) |
| Reference agent image | `deploy/agent-image/` | **Apache-2.0** (`LICENSE`) |
| Documentation, landing, API reference | `docs/` | **CC-BY-4.0** (`docs/LICENSE`) |

`deploy/agent-image/` is the one Apache-2.0 exception inside `deploy/`.

Why the split: SDKs and the reference agent image are ecosystem parts
meant to be embedded and forked freely, so they stay permissive. The
scheduler product itself stays copyleft so improvements flow back.

## Contributing

Contributions are accepted only under the Contributor License Agreement
([CLA.md](./CLA.md)). Signing grants the steward the right to relicense
contributions (including commercial/dual licensing) while keeping the
public releases under the licenses above.
