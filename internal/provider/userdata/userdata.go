// Package userdata renders the §7.2 cloud user-data / metadata payload:
// the ONLY credential channel into the VM (no inbound ports, no SSH/22).
// The payload carries exactly three values — SOLTI_API_URL, SOLTI_VM_TOKEN
// (single-use, TTL 15 min, §7.2) and a region hint — plus the boot logic
// that performs the one-time HTTPS bootstrap pull and the outbound
// /start callback (§7.3).
package userdata

import (
	"fmt"
	"strings"
)

// Payload is the secret material placed into VM metadata.
type Payload struct {
	APIURL     string // SOLTI_API_URL, e.g. https://api.internal.example
	VMToken    string // SOLTI_VM_TOKEN (§7.2)
	RegionHint string // informational; passed through to the bootstrap pull
	// WorkerBinariesURL (§7.4 stock path): base URL serving soltivm-init
	// and solti-harness; empty = no first-boot install (baked images or
	// callbacks-only stock boots).
	WorkerBinariesURL string
}

// Cloud shapes (spec §7.2: GCP startup-script, AWS cloud-init user-data,
// Azure CustomData).
const (
	ShapeGCPStartupScript = "startup-script"
	ShapeCloudInit        = "cloud-init"
)

// Build renders the payload for a cloud:
//   - gcp:   startup-script bash (executed via the metadata attribute)
//   - aws:   cloud-init YAML user-data
//   - azure: cloud-init YAML (the Azure provider base64-encodes it as
//     CustomData)
func Build(cloud string, p Payload) ([]byte, string, error) {
	if p.APIURL == "" {
		return nil, "", fmt.Errorf("userdata: SOLTI_API_URL is required")
	}
	if p.VMToken == "" {
		return nil, "", fmt.Errorf("userdata: SOLTI_VM_TOKEN is required")
	}
	switch strings.ToLower(cloud) {
	case "gcp":
		return []byte("#!/bin/bash\n" + bootScript(p)), ShapeGCPStartupScript, nil
	case "aws", "azure":
		script := "export SOLTI_CLOUD=" + strings.ToLower(cloud) + "\n" + bootScript(p)
		return []byte(cloudInit(script)), ShapeCloudInit, nil
	case "fake":
		// Fake-cloud e2e deployments (§3.1 deployment.cloud=fake): no VM
		// ever boots this; carry the standard cloud-init shape with the
		// regular script so the payload/shape contract stays uniform.
		script := "export SOLTI_CLOUD=fake\n" + bootScript(p)
		return []byte(cloudInit(script)), ShapeCloudInit, nil
	default:
		return nil, "", fmt.Errorf("userdata: unknown cloud %q", cloud)
	}
}

// bootScript is the shared §7.2 boot logic for all three clouds:
//   - resolve the provider VM id from the platform metadata service
//     (the API binds the one-time token to this OBSERVED id, §7.2 step 3)
//   - write the payload to /etc/solti/vm.env (0600)
//   - pull the one-time bootstrap bundle over HTTPS (retries)
//   - fire the outbound /internal/vm/start callback with the bundle's
//     session callback token (§7.3)
//
// Everything is outbound-only; no inbound ports are opened anywhere.
func bootScript(p Payload) string {
	install := ""
	if p.WorkerBinariesURL != "" {
		install = fmt.Sprintf(workerInstallHook, p.WorkerBinariesURL)
	}
	return fmt.Sprintf(bootScriptTemplate, p.APIURL, p.VMToken, p.RegionHint) +
		install + harnessExecHook
}

// harnessExecHook is appended to every boot script (W11, §7.5): when
// the agent harness is installed (baked image preinstall OR a stock
// cloud-init package hook placing it at /usr/local/bin/solti-harness),
// it takes over the worker plane — §7.3 callbacks, tunnel WSS,
// chat.jsonl, workspace sync — and runs the session container as its
// child. Without it the boot ends after the bare §7.3 start callback
// (the pre-W11 behavior; the session then has no agent run loop).
// workerInstallHook (§7.4 stock path) installs the worker binaries on
// first boot when the harness is not already on the image. Rendered
// ONLY when Payload.WorkerBinariesURL is set; keeps the stock promise
// ("cloud-init installs the agent runtime on first boot") without
// touching baked images (instant start, no download).
const workerInstallHook = `
# --- §7.4 stock first-boot install of the agent runtime + worker binaries ---
if ! command -v docker >/dev/null 2>&1; then
  echo "soltivm: installing docker runtime (session container runner)"
  if command -v apt-get >/dev/null 2>&1; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -y && apt-get install -y --no-install-recommends docker.io python3 curl ca-certificates
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y docker python3 curl ca-certificates || dnf install -y moby-engine python3 curl ca-certificates
  elif command -v yum >/dev/null 2>&1; then
    yum install -y docker python3 curl ca-certificates || true
  fi
  systemctl enable --now docker 2>/dev/null || true
fi
if [ ! -x /usr/local/bin/solti-harness ]; then
  echo "soltivm: installing worker binaries from %[1]s"
  curl -fsSL "%[1]s/soltivm-init" -o /usr/local/bin/soltivm-init || true
  curl -fsSL "%[1]s/solti-harness" -o /usr/local/bin/solti-harness || true
  chmod 0755 /usr/local/bin/soltivm-init /usr/local/bin/solti-harness 2>/dev/null || true
fi
`

const harnessExecHook = `
# --- hand the worker plane to the agent harness (§7.5, W11) ---
if [ -x /usr/local/bin/solti-harness ]; then
  mkdir -p /run/solti/workspace
  exec /usr/local/bin/solti-harness --bundle /run/solti/bootstrap-bundle.json \
    --api-url "$SOLTI_API_URL"
fi
`

// cloudInit wraps a boot script into a minimal cloud-init user-data
// document (AWS user-data, Azure CustomData).
func cloudInit(script string) string {
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	b.WriteString("write_files:\n")
	b.WriteString("  - path: /run/solti/boot.sh\n")
	b.WriteString("    permissions: '0700'\n")
	b.WriteString("    content: |\n")
	for _, line := range strings.Split(strings.TrimRight(script, "\n"), "\n") {
		if line == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString("      " + line + "\n")
	}
	b.WriteString("runcmd:\n  - [bash, /run/solti/boot.sh]\n")
	return b.String()
}

const bootScriptTemplate = `set -eu
umask 077
mkdir -p /etc/solti /run/solti

# --- provider VM id (observed identity for §7.2 token binding) ---
case "${SOLTI_CLOUD:-gcp}" in
  gcp)
    SOLTI_PROVIDER_VM_ID="$(curl -sS -H 'Metadata-Flavor: Google' \
      'http://metadata.google.internal/computeMetadata/v1/instance/id' || echo unknown)"
    ;;
  aws)
    TOKEN="$(curl -sS -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' \
      http://169.254.169.254/latest/api/token || true)"
    SOLTI_PROVIDER_VM_ID="$(curl -sS -H "X-aws-ec2-metadata-token: $TOKEN" \
      http://169.254.169.254/latest/meta-data/instance-id || echo unknown)"
    ;;
  azure)
    SOLTI_PROVIDER_VM_ID="$(curl -sS -H 'Metadata:true' \
      'http://169.254.169.254/metadata/instance/compute/vmId?api-version=2021-02-01' || echo unknown)"
    ;;
esac
export SOLTI_PROVIDER_VM_ID

# --- §7.2 payload: the ONLY secret material on the VM ---
cat > /etc/solti/vm.env <<EOF
SOLTI_API_URL=%[1]q
SOLTI_VM_TOKEN=%[2]q
SOLTI_REGION_HINT=%[3]q
EOF
chmod 600 /etc/solti/vm.env
set -a
. /etc/solti/vm.env
set +a

# --- one-time HTTPS bootstrap pull (§7.2 step 2-3) ---
echo "soltivm: pulling one-time bootstrap bundle from $SOLTI_API_URL"
BUNDLE=""
for i in $(seq 1 60); do
  HTTP_CODE="$(curl -sS -o /run/solti/bootstrap-bundle.json -w '%%{http_code}' \
    -X POST "$SOLTI_API_URL/internal/vm/bootstrap" \
    -H "Authorization: Bearer $SOLTI_VM_TOKEN" \
    -H "Content-Type: application/json" \
    -d "{\"provider_vm_id\":\"$SOLTI_PROVIDER_VM_ID\",\"region\":\"$SOLTI_REGION_HINT\"}" || true)"
  if [ "$HTTP_CODE" = "200" ]; then
    chmod 600 /run/solti/bootstrap-bundle.json
    BUNDLE=/run/solti/bootstrap-bundle.json
    echo "soltivm: bootstrap bundle received"
    break
  fi
  echo "soltivm: bootstrap attempt $i failed (HTTP $HTTP_CODE); retrying in 5s"
  sleep 5
done
if [ -z "$BUNDLE" ]; then
  echo "soltivm: bootstrap pull failed; giving up" >&2
  exit 1
fi

# --- outbound-only /start callback (§7.3) with the session token ---
CALLBACK_TOKEN="$(python3 -c 'import json;print(json.load(open("/run/solti/bootstrap-bundle.json")).get("callback_token",""))' 2>/dev/null || true)"
if [ -n "$CALLBACK_TOKEN" ]; then
  curl -sS -X POST "$SOLTI_API_URL/internal/vm/start" \
    -H "Authorization: Bearer $CALLBACK_TOKEN" \
    -H "Content-Type: application/json" \
    -d '{"viewers": 0}' >/dev/null || true
fi
`
