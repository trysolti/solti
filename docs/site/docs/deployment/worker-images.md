---
title: "Worker images"
description: "Packer templates (gcp/aws/azure), the solti-worker-1 baked family, and the stock Ubuntu 24.04 fallback."
sidebar_position: 4
---

# Worker images

`deployment.vm.image` picks how the per-session worker VM is built: **`baked`** (a Packer image built once into your own account) or **`stock`** (the zero-bake Ubuntu 24.04 fallback, the code default).

## Baked images

`solti bake-image` runs the Packer templates in [`deploy/packer`](https://github.com/solti-oss/solti/tree/main/deploy/packer) (`gcp.pkr.hcl`, `aws.pkr.hcl`, `azure.pkr.hcl`), authenticated with the **host's attached IAM credentials** (no stored cloud keys):

```bash
solti bake-image \
  --cloud gcp \            # gcp | aws | azure (default: deployment.cloud)
  --region us-central1 \   # default: deployment.region
  --config /etc/solti/config.yaml \  # or SOLTI_CONFIG
  --family solti-worker-1 \          # default solti-worker-1
  --var key=val \                    # extra packer var, repeatable
  --pin
```

- Installs the pinned agent runtime, `soltivm-init`, and the container runtime into the image.
- Produces image family `solti-worker-1` in **your** cloud account (the image family naming is `solti-worker-<semver>`).
- `--pin` records the produced image ref locally in `~/.solti/image-pin.json`.
- The output ref is printed on success (`image baked: <ref>`).

:::note
In the Compose stack the bundled `registry:2` is a read-only pull-through cache; baking images that push to a registry needs an [external registry](../concepts/storage-and-registry#registry-providers) (`gar`/`ecr`/`acr`/`oci`).
:::

Select the baked path in config:

```yaml
deployment:
  vm:
    image: baked
    image_family: solti-worker-1   # stock ignores this
```

## Stock images

`image: stock` boots plain **Ubuntu 24.04 LTS** references resolved per region:

| Cloud | Reference |
| --- | --- |
| GCP | `ubuntu-2404-lts-amd64` |
| AWS | `ubuntu-noble-24.04-amd64-server-*` resolved via SSM parameter |
| Azure | `Canonical:ubuntu-24_04-lts:server:latest` |

cloud-init installs the agent runtime on first boot. Accepted trade-off: **slower first-boot cold start** — every session pays the install cost that a baked image amortizes.

## Which to choose

- **Evaluating / no bake infrastructure**: `stock`. Nothing to build; sessions start slower.
- **Regular use**: `baked`. One command, then `deployment.vm.image: baked`; cold starts drop to VM boot + tunnel connect.

Both paths deliver the same user-data contract: `SOLTI_API_URL` + one-time `SOLTI_VM_TOKEN` → `soltivm-init` → bootstrap bundle → outbound tunnel ([VM lifecycle](../concepts/vm-lifecycle)).

## The agent harness (W11)

A Solti-owned **agent harness** (`solti-harness`, §7.5) runs on the worker VM and speaks the entire worker plane: the §7.2 bootstrap bundle, the §7.3 outbound callbacks + tunnel WSS (incl. the `solti:dispatch` cron auto-dispatch frame), `chat.jsonl` v2 writing + presigned uploads, and workspace sync. The harness runs the **user's session container as its child**: prompt via **stdin AND `SOLTI_PROMPT`**, stdout → live viewer + transcript.

### Where the harness installs

- **Baked images**: pass the harness release artifact to the baker — `--var solti_harness_url=<url>` (GCP template) preinstalls it at `/usr/local/bin/solti-harness` alongside `soltivm-init`.
- **Stock images**: the §7.2 boot script (`internal/provider/userdata.Build` — the runtime truth rendered by cloud-init) **execs `/usr/local/bin/solti-harness` whenever it is present**; a stock deployment installs the binary via its own cloud-init/package hook (the same channel that installs the agent runtime). Without the binary the boot ends after the bare start callback (pre-W11 behavior).

### Reference agent image

[`deploy/agent-image/`](https://github.com/solti-oss/solti/tree/main/deploy/agent-image) ships the documented **default session image**: thin (pinned `pi` + `ENTRYPOINT ["pi"]`). It contains no Solti code — the container is an ordinary agent; the harness parses its stream JSON (tier-1 preset) with measured token usage, and any other image works as tier-0 generic stdio with estimated usage. See the [agent image README](https://github.com/solti-oss/solti/tree/main/deploy/agent-image) for the build and the contract ladder.
