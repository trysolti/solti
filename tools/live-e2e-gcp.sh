#!/usr/bin/env bash
# live-e2e-gcp.sh — bounded authorized live e2e (solti-oss spec §7.2/§8,
# gate G-PROV-lite): provisions ONE real GCP spot VM (e2-micro, stock
# ubuntu-2404-lts, us-central1), verifies the §7.2 one-time token
# bootstrap + §7.3 start callback reach a locally-run API through a
# short-lived cloudflared quick tunnel, then tears the VM down via the
# scheduler's teardown pass and PROVES zero leftovers (instances, disks,
# machine-images back to the recorded baseline).
#
# Requirements: docker (postgres:18), ctx (cloud context `solti`),
# GOOGLE_APPLICATION_CREDENTIALS (ambient ADC), cloudflared on PATH (or
# CLOUDFLARED_BIN). Cost: one e2-micro spot VM for a few minutes (cents).
#
# Usage: bash tools/live-e2e-gcp.sh [--keep-logs DIR]
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d /tmp/solti-e2e.XXXXXX)"
LOGDIR="${3:-$WORK}"
PG_PORT=${PG_PORT:-15440}
API_PORT=${API_PORT:-18081}
ZONE_A="us-central1"
PROJECT_ID=${SOLTI_E2E_PROJECT:-solti-487108}
SESSION_TMPL='{"prompt":"live e2e: one-time bootstrap pull + start callback","image":"solti-agent:e2e","env":{"E2E":"1"},"vm":{"family":"e2-micro"},"timeout_seconds":3600}'

log() { printf '[live-e2e] %s\n' "$*"; }
die() { printf '[live-e2e] FAIL: %s\n' "$*" >&2; exit 1; }
cleanup() {
  log "cleanup: stopping local stack"
  kill "${API_PID:-0}" "${SCHED_PID:-0}" "${CF_PID:-0}" 2>/dev/null || true
  docker rm -f solti-e2e-pg >/dev/null 2>&1 || true
}
trap cleanup EXIT

command -v docker >/dev/null || die "docker required"
command -v ctx >/dev/null || die "ctx required (cloud context solti)"
CLOUDFLARED_BIN="${CLOUDFLARED_BIN:-cloudflared}"
command -v "$CLOUDFLARED_BIN" >/dev/null || die "cloudflared required (quick tunnel)"

# --- baseline cloud state (MUST be restored) ---
baseline() {
  bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
    echo "instances=$(gcloud compute instances list --format="value(name)" | wc -l | tr -d " ")";
    echo "disks=$(gcloud compute disks list --format="value(name)" | wc -l | tr -d " ")";
    echo "machine-images=$(gcloud compute machine-images list --format="value(name)" 2>/dev/null | wc -l | tr -d " ")"'
}
BASE=$(baseline)
log "baseline: $BASE"
INST_BASE=$(printf '%s' "$BASE" | grep '^instances=' | cut -d= -f2)

# --- local stack: tunnel → postgres → api ---
"$CLOUDFLARED_BIN" tunnel --url "http://127.0.0.1:$API_PORT" --no-autoupdate >"$WORK/tunnel.log" 2>&1 &
CF_PID=$!
TUNNEL_URL=""
for _ in $(seq 1 20); do
  TUNNEL_URL=$(grep -oE 'https://[a-z0-9-]+\.trycloudflare\.com' "$WORK/tunnel.log" | head -1 || true)
  [ -n "$TUNNEL_URL" ] && break
  sleep 2
done
[ -n "$TUNNEL_URL" ] || die "quick tunnel did not come up (see $WORK/tunnel.log)"
log "tunnel: $TUNNEL_URL"

docker run -d --rm --name solti-e2e-pg -e POSTGRES_PASSWORD=e2epass -e POSTGRES_DB=solti \
  -p "127.0.0.1:$PG_PORT:5432" postgres:18 >/dev/null
for _ in $(seq 1 40); do docker exec solti-e2e-pg pg_isready -U postgres -d solti >/dev/null 2>&1 && break; sleep 0.5; done

go -C "$REPO" build -o "$WORK/solti-api" ./api/cmd/solti-api
go -C "$REPO" build -o "$WORK/solti-scheduler" ./scheduler/cmd/solti-scheduler

export SOLTI_DATABASE_URL="postgres://postgres:e2epass@127.0.0.1:$PG_PORT/solti?sslmode=disable"
export SOLTI_JWT_SECRET="e2e-jwt-secret-0123456789abcdef0123456789"
export SOLTI_SECRETS_KEY="e2e-secrets-key-0123456789abcdef0123456789"
export SOLTI_SERVER_LISTEN="127.0.0.1:$API_PORT"
export SOLTI_SERVER_PUBLIC_URL="$TUNNEL_URL"
export SOLTI_BOOTSTRAP_RESULT_FILE="$WORK/bootstrap-result.json"
export SOLTI_BOOTSTRAP_USER_EMAIL="admin@example.com"
export SOLTI_BOOTSTRAP_USER_PASSWORD="e2e-admin-password"
export SOLTI_BOOTSTRAP_ORG_NAME="E2E Org" SOLTI_BOOTSTRAP_ORG_SLUG="e2e-org"
export SOLTI_BOOTSTRAP_PROJECT_NAME="default" SOLTI_BOOTSTRAP_PROJECT_SLUG="default"

"$WORK/solti-api" >"$WORK/api.log" 2>&1 & API_PID=$!
sleep 3
curl -fsS "http://127.0.0.1:$API_PORT/healthz" >/dev/null || die "api health"

ACCESS=$(curl -fsS -X POST "http://127.0.0.1:$API_PORT/v1/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"e2e-admin-password"}' \
  | python3 -c 'import json,sys;print(json.load(sys.stdin)["access_token"])')

# --- create session + run the real scheduler against real GCP ---
SID=$(curl -fsS -X POST "http://127.0.0.1:$API_PORT/v1/orgs/e2e-org/projects/default/agent-sessions" \
  -H "Authorization: Bearer $ACCESS" -H 'Content-Type: application/json' \
  -d "$SESSION_TMPL" | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])')
log "session: $SID"

GOOGLE_APPLICATION_CREDENTIALS="${GOOGLE_APPLICATION_CREDENTIALS:?ambient ADC required (GOOGLE_APPLICATION_CREDENTIALS or gcloud auth application-default login)}" \
SOLTI_DEPLOYMENT_CLOUD=gcp SOLTI_DEPLOYMENT_REGION="$ZONE_A" SOLTI_DEPLOYMENT_PROJECT_ID="$PROJECT_ID" \
SOLTI_DEPLOYMENT_VM_DISK_GB=10 SOLTI_DEPLOYMENT_VM_IMAGE=stock \
"$WORK/solti-scheduler" >"$WORK/scheduler.log" 2>&1 & SCHED_PID=$!

STATE=""
for _ in $(seq 1 30); do
  sleep 10
  STATE=$(curl -fsS "http://127.0.0.1:$API_PORT/v1/orgs/e2e-org/projects/default/agent-sessions/$SID" \
    -H "Authorization: Bearer $ACCESS" | python3 -c 'import json,sys;print(json.load(sys.stdin)["state"])')
  log "state=$STATE"
  [ "$STATE" = "running" ] && break
  [ "$STATE" = "failed" ] && break
done
[ "$STATE" = "running" ] || die "session did not reach running (state=$STATE; logs in $WORK)"

# --- teardown via the scheduler's teardown pass (§8) ---
docker exec solti-e2e-pg psql -U postgres -d solti -c "UPDATE agent_sessions SET state='tearing_down' WHERE id='$SID';" >/dev/null
for _ in $(seq 1 20); do
  sleep 6
  STATE=$(curl -fsS "http://127.0.0.1:$API_PORT/v1/orgs/e2e-org/projects/default/agent-sessions/$SID" \
    -H "Authorization: Bearer $ACCESS" | python3 -c 'import json,sys;print(json.load(sys.stdin)["state"])')
  [ "$STATE" = "completed" ] && break
done
[ "$STATE" = "completed" ] || die "session did not complete teardown (state=$STATE)"

# --- zero-leftover proof ---
sleep 5
FINAL=$(baseline)
log "final: $FINAL"
[ "$FINAL" = "$BASE" ] || die "cloud state did not return to baseline: $FINAL"
log "PASS — one spot VM provisioned, bootstrapped, started, torn down; cloud state == baseline"
log "evidence in $WORK (api.log scheduler.log tunnel.log)"
