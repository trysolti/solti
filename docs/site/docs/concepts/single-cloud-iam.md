---
title: "Single-cloud IAM"
description: "Decision B-3: exactly one cloud per deployment, host-attached identity only, zero stored cloud keys, no WIF."
sidebar_position: 4
---

# Single-cloud IAM

A Solti deployment targets **exactly one cloud**: `gcp`, `aws`, or `azure` (spec §3, decision B-3). The config boot fails fast if two clouds are configured (spec §3.1).

## Host-attached identity

The control plane authenticates to your cloud with the identity **attached to the host it runs on**:

| Cloud | Credential source |
| --- | --- |
| GCP | Service Account / Application Default Credentials (ADC) |
| AWS | Instance Profile / IRSA |
| Azure | Managed Identity |

There is no Solti-operated VM fleet: workers run in **your own cloud account** — the account the control plane runs in (spec §3.2).

## Explicitly no WIF

The v3 Connections/Workload Identity Federation subsystem (user-issued OIDC tokens, GitHub App connections, static-credential connections) **does not exist** in v4. There is no connection registry and no federation issuer anywhere in the tree (spec §3, §12).

## Workers never see long-lived keys

Workers receive **no long-lived cloud keys**. Everything short-lived and session-scoped arrives in the [bootstrap bundle](./vm-lifecycle#2-one-time-vm-token-bootstrap) (spec §7.2): presigned workspace GET/PUT URLs instead of storage credentials, short-lived (≤60 min) registry pull credentials, and a tunnel join token. Storage and registry providers derive their credentials from the same host-attached IAM — never static user keys (spec §3.3, §3.4).

## Azure-specific configuration

Per-session NICs attach to *your* subnet; the provider creates no VNet/NSG, so default-deny inbound stays the operator's responsibility. Two keys are therefore required for Azure and enforced at boot (spec §3.1):

```yaml
deployment:
  cloud: azure
  region: westeurope
  project_id: <tenant-or-subscription-id>
  vm:
    subnet_id: /subscriptions/.../subnets/solti-workers
    azure_resource_group: solti-workers
```

## Boot fail-fast rules

`config.Validate()` refuses to boot when (spec §3.1):

- `deployment.cloud` is anything other than `gcp`, `aws`, `azure` (or the test-only `fake` provider);
- a cloud is set but `deployment.region` or `deployment.project_id` is missing;
- Azure is selected without `deployment.vm.subnet_id` or `deployment.vm.azure_resource_group`;
- `deployment.vm.image` is neither `baked` nor `stock`;
- an external `storage.provider` is set without `storage.bucket`, or an external `registry.provider` without `registry.repository`;
- `router.kind: scarcity_intra_cloud` is set without `router.scarcity.base_url` and `router.scarcity.api_key_env`.

## Related

- [VM lifecycle](./vm-lifecycle) — what the bootstrap bundle contains.
- [Storage and registry](./storage-and-registry) — the builtin/external provider switches.
