# Stock Ubuntu 24.04 worker fallback — cloud-init reference (§7.4)

`deployment.vm.image: stock` provisions **zero-bake** worker VMs on the
stock Ubuntu 24.04 LTS image and installs the agent runtime on first
boot via cloud-init. Accepted trade-off: slower first-boot cold start
(§7.4). The baked-image path (`solti bake-image`, §7.4) preinstalls
everything this fallback does at boot time.

The canonical payload renderer is **`internal/provider/userdata.Build`**
in this repo — the runtime truth. This file is the human-readable
reference of what it produces; do not edit one without the other.

## §7.2 payload contract (the ONLY secret material on the VM)

The cloud user-data / metadata attribute carries exactly:

| Value | Meaning |
| --- | --- |
| `SOLTI_API_URL` | API base URL reachable from the VM (`server.public_url`) |
| `SOLTI_VM_TOKEN` | one-time token (vm_tokens, single-use, TTL 15 min, §7.2) |
| `SOLTI_REGION_HINT` | informational region hint |

There is no SSH key, no inbound port, no other credential in the
payload. Port 22 is never opened (§7.2); everything below is
**outbound-only**.

## Boot sequence (per cloud)

| Cloud | Delivery | Identity source |
| --- | --- | --- |
| GCP | `startup-script` metadata attribute | metadata server `instance/id` |
| AWS | `user-data` (cloud-init) | IMDSv2 `instance-id` |
| Azure | `customData` (base64 cloud-init) | IMDS `vmId` |

1. Resolve the **observed provider VM id** from the platform metadata
   service.
2. Write the §7.2 payload to `/etc/solti/vm.env` (mode 0600).
3. **One-time HTTPS pull**: `POST $SOLTI_API_URL/internal/vm/bootstrap`
   with `Authorization: Bearer $SOLTI_VM_TOKEN` and the observed VM id.
   The API binds the token to the observed id (403 +
   `failed:vm_identity_mismatch` on mismatch), marks it used, and
   returns the bootstrap bundle (session payload, registry pull creds,
   presigned workspace URLs, tunnel join token, callback token, cost
   estimate).
4. Store the bundle at `/run/solti/bootstrap-bundle.json` (0600).
5. Fire the outbound `POST /internal/vm/start` callback with the
   bundle's session callback token (§7.3).
6. **W11 agent harness handoff (§7.5)**: when the agent harness is
   installed at `/usr/local/bin/solti-harness` (baked preinstall or a
   stock cloud-init/package hook), the boot script **exec**s it — the
   harness then owns the worker plane (tunnel WSS + callbacks,
   chat.jsonl, workspace sync) and runs the session container. Without
   the binary the boot ends at step 5 (pre-W11 behavior).

## Reference cloud-init document

```yaml
#cloud-config
write_files:
  - path: /run/solti/boot.sh
    permissions: '0700'
    content: |
      export SOLTI_CLOUD=gcp        # aws | azure for the other shapes
      set -eu
      umask 077
      mkdir -p /etc/solti /run/solti
      SOLTI_PROVIDER_VM_ID="$(curl -sS -H 'Metadata-Flavor: Google' \
        'http://metadata.google.internal/computeMetadata/v1/instance/id')"
      export SOLTI_PROVIDER_VM_ID
      cat > /etc/solti/vm.env <<EOF
      SOLTI_API_URL="https://solti.example"
      SOLTI_VM_TOKEN="<one-time token>"
      SOLTI_REGION_HINT="us-central1"
      EOF
      chmod 600 /etc/solti/vm.env
      set -a && . /etc/solti/vm.env && set +a
      for i in $(seq 1 60); do
        HTTP_CODE="$(curl -sS -o /run/solti/bootstrap-bundle.json -w '%{http_code}' \
          -X POST "$SOLTI_API_URL/internal/vm/bootstrap" \
          -H "Authorization: Bearer $SOLTI_VM_TOKEN" \
          -H "Content-Type: application/json" \
          -d "{\"provider_vm_id\":\"$SOLTI_PROVIDER_VM_ID\",\"region\":\"$SOLTI_REGION_HINT\"}")"
        [ "$HTTP_CODE" = "200" ] && break
        sleep 5
      done
      chmod 600 /run/solti/bootstrap-bundle.json
      CALLBACK_TOKEN="$(python3 -c 'import json;print(json.load(open("/run/solti/bootstrap-bundle.json")).get("callback_token",""))')"
      curl -sS -X POST "$SOLTI_API_URL/internal/vm/start" \
        -H "Authorization: Bearer $CALLBACK_TOKEN" \
        -H "Content-Type: application/json" \
        -d '{"viewers": 0}'
runcmd:
  - [bash, /run/solti/boot.sh]
```

`baked` images skip steps 1–5's inline script and run the preinstalled
`soltivm-init` binary instead (same contract: `cli/cmd/soltivm-init`).
