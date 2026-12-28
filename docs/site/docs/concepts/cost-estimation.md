---
title: "Cost estimation"
description: "Per-session estimated hourly/total cloud cost from provider price data. Estimation only — never billing."
sidebar_position: 7
---

# Cost estimation

Every session row carries a **cost estimate** — `cost_estimate {usd_per_hour, usd_total, source}` (spec §11). The dashboard project page shows live runtime plus the estimated cost, and cron sessions aggregate estimates per run.

:::caution[Estimation only]
Everything here is an **estimate** derived from provider price data. v4 has **no** billing, invoicing, plans, quotas, or payment code anywhere — that surface was removed with the v3 SaaS (decision B-1, spec §1.1). UI copy labels every figure "estimated".
:::

## Where the prices come from

```yaml
cost:
  price_table: bundled   # bundled | url:<json-url>
```

- **`bundled`** (default) — a static price table shipped with the control plane, per provider/region/size, with on-demand rates plus a typical spot multiplier (spec §11).
- **`url:<json-url>`** — override with your own JSON price table; it is refreshed daily.

The `source` field in each estimate records which table produced it.

## Reading an estimate

- `usd_per_hour` — the estimated hourly rate for the provisioned VM shape in its region, spot-adjusted.
- `usd_total` — the running estimate for the session so far (or the final total once it finishes).
- Cron runs list the estimate per run alongside duration.

Estimates are attached to sessions by the control plane at provision time and included in the [VM bootstrap bundle](./vm-lifecycle#2-one-time-vm-token-bootstrap) as cost-estimate metadata (spec §7.2).

## Related

- [Session templates](./session-templates) — the `vm` shape hint influences the estimate.
- [Migrating from v3](../introduction/migrating-from-v3) — what the v3 billing surface was replaced with.
