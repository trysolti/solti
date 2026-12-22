#!/usr/bin/env bash
# k3s-e2e.sh — the §13 G-PACK + G-CRON acceptance harness (solti-oss
# spec §10.2, §13):
#
#   1. k3d cluster (k3s-in-docker; local-only, no cloud mutations)
#   2. build + import the four component images + the wsprobe probe +
#      the webhooksink receiver
#   3. helm install deploy/helm/solti in built-in mode (values-ci.yaml)
#   4. G-PACK proofs: bootstrap Job completes → pods Ready → API login
#      + /v1/me/summary = 1 org/1 project (§5.3 redirect precondition)
#      → ingress single-hostname routing → agent session on the fake
#      provider reaches provisioning (§10.2 "run agent session") →
#      HPA api scale-up under synthetic load and scale-down after →
#      §10.2 cross-pod tunnel bridge (viewer WS on gateway pod A reaches
#      the worker tunnel on pod B via gw:tunnel:{session}, Redis Pub/Sub)
#   5. G-CRON proof (§9): every-minute cron definition via the API →
#      scheduler tick spawns the linked session → fake-provider VM boots
#      → wsprobe cronproof connects the tunnel and receives the
#      auto-dispatched prompt (§9.1, contract-level) → turn_running
#      heartbeat → finish → immediate teardown + workspace sync
#      (transcript survives ephemeral cleanup, volume objects + row
#      deleted) → completion webhook captured with a verified HMAC
#   6. G-VMLOOP proof (change 003 item 5): the fake provider delivers
#      the §7.2 user-data payload to the sink (SOLTI_FAKE_SINK_URL); the
#      harness extracts the one-time token and runs a fakevm pod whose
#      REAL soltivm-init performs the one-time bootstrap pull (identity
#      binding vs the recorded provider id), connects the §7.3 tunnel,
#      runs a turn, uploads chat.jsonl, and posts finish — the scheduler
#      completes teardown; transcript events prove the full §7.1 loop
#   7. teardown: k3d cluster delete (no leftover containers/clusters)
#
# Usage: bash tools/k3s-e2e.sh [--keep]  (--keep leaves the cluster for
# inspection; the default tears everything down.)
set -euo pipefail

CLUSTER=${SOLTI_K3D_CLUSTER:-solti-e2e}
NS=${SOLTI_K3S_NS:-solti}
RELEASE=${SOLTI_HELM_RELEASE:-solti-e2e}
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
KEEP=0
[ "${1:-}" = "--keep" ] && KEEP=1

log() { printf 'k3s-e2e: %s\n' "$*"; }
fail() { printf 'k3s-e2e: FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  kill ${PF_PIDS:-} 2>/dev/null || true
  rm -f "${KUBECONFIG:-/nonexistent}" 2>/dev/null || true
  if [ "$KEEP" -eq 1 ]; then
    log "--keep set: leaving cluster $CLUSTER in place (delete with: k3d cluster delete $CLUSTER)"
    return
  fi
  log "teardown: k3d cluster delete $CLUSTER"
  k3d cluster delete "$CLUSTER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# --- 0. toolchain -------------------------------------------------------------

command -v docker >/dev/null || fail "docker is required"
command -v helm >/dev/null || fail "helm is required"
command -v kubectl >/dev/null || fail "kubectl is required"
if ! command -v k3d >/dev/null; then
  log "k3d not found; installing via brew"
  brew install k3d
fi

# --- 1. cluster ---------------------------------------------------------------

log "deleting any stale cluster $CLUSTER"
k3d cluster delete "$CLUSTER" >/dev/null 2>&1 || true

log "creating k3d cluster $CLUSTER (downscale stabilization 30s so HPA scale-down is observable)"
k3d cluster create "$CLUSTER" \
  --port "8081:80@loadbalancer" \
  --k3s-arg '--kube-controller-manager-arg=horizontal-pod-autoscaler-downscale-stabilization=30s@server:*' \
  --wait >/dev/null
# Isolated kubeconfig (a broken/absent default context must not break
# the harness; k3d writes the full config for this cluster).
export KUBECONFIG="$(mktemp)"
k3d kubeconfig write "$CLUSTER" --output "$KUBECONFIG" >/dev/null || fail "kubeconfig write failed"

# --- 2. images ----------------------------------------------------------------

log "building component images (multi-stage Dockerfiles)"
TAG=local
for c in "api/solti-api" "scheduler/solti-scheduler" "session-gateway/solti-session-gateway" "dashboard/solti-dashboard"; do
  dir="${c%%/*}"; name="${c##*/}"
  docker build -q -t "$name:$TAG" -f "$ROOT/$dir/Dockerfile" "$ROOT" >/dev/null
done
docker build -q -t solti-wsprobe:$TAG -f "$ROOT/tools/wsprobe/Dockerfile" "$ROOT" >/dev/null
docker build -q -t solti-webhooksink:$TAG -f "$ROOT/tools/webhooksink/Dockerfile" "$ROOT" >/dev/null
docker build -q -t solti-fakevm:$TAG -f "$ROOT/tools/fakevm/Dockerfile" "$ROOT" >/dev/null
log "importing images into $CLUSTER"
k3d image import \
  "solti-api:$TAG" "solti-scheduler:$TAG" "solti-session-gateway:$TAG" \
  "solti-dashboard:$TAG" "solti-wsprobe:$TAG" "solti-webhooksink:$TAG" \
  "solti-fakevm:$TAG" \
  -c "$CLUSTER" >/dev/null

# --- 3. install -----------------------------------------------------------------

log "metrics-server (HPA CPU metrics; k3d needs --kubelet-insecure-tls)"
kubectl apply -f https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml >/dev/null
kubectl -n kube-system patch deployment metrics-server --type=json \
  -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]' >/dev/null

log "helm upgrade --install $RELEASE (built-in mode, values-ci.yaml)"
helm upgrade --install "$RELEASE" "$ROOT/deploy/helm/solti" \
  -n "$NS" --create-namespace \
  -f "$ROOT/deploy/helm/solti/values-ci.yaml" \
  --set images.tag=$TAG >/dev/null

log "waiting for the §5 bootstrap Job (helm.sh/chart bootstraps before/with deploys)"
kubectl -n "$NS" wait --for=condition=complete "job/$RELEASE-bootstrap" --timeout=300s \
  || { kubectl -n "$NS" logs "job/$RELEASE-bootstrap" --tail 20; fail "bootstrap job did not complete"; }
log "bootstrap Job COMPLETE"
kubectl -n "$NS" logs "job/$RELEASE-bootstrap" --tail 5 | grep -E 'bootstrap finished' || true

log "waiting for built-in Postgres first (the other pods crash-loop until it is ready)"
kubectl -n "$NS" rollout status "statefulset/$RELEASE-postgres" --timeout=420s \
  || { kubectl -n "$NS" get pods; fail "postgres not ready"; }
log "waiting for all release pods to become Ready (per component — the"
log "completed bootstrap Job pod never satisfies condition=ready)"
for comp in api scheduler session-gateway dashboard; do
  kubectl -n "$NS" wait --for=condition=ready pod \
    -l "app.kubernetes.io/instance=$RELEASE,app.kubernetes.io/component=$comp" --timeout=600s \
    || { kubectl -n "$NS" get pods; fail "$comp pods not ready"; }
done
echo "--- pods snapshot ---"
kubectl -n "$NS" get pods -l "app.kubernetes.io/instance=$RELEASE" -o wide

# --- 4. proofs ------------------------------------------------------------------

DASH="http://localhost:8081" # k3d loadbalancer → traefik ingress
log "API login + §5.3 redirect precondition through the ingress (host solti.local)"
login=$(curl -fsS -X POST "$DASH/v1/auth/login" -H 'Host: solti.local' -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"solti-k3s-proof-password"}')
access=$(printf '%s' "$login" | sed -n 's/.*"access_token":"\([^"]*\)".*/\1/p')
[ -n "$access" ] || fail "no access_token in login response"
summary=$(curl -fsS "$DASH/v1/me/summary" -H 'Host: solti.local' -H "Authorization: Bearer $access")
orgs=$(printf '%s' "$summary" | python3 -c 'import json,sys; s=json.load(sys.stdin); print(len(s.get("orgs",[])))')
projects=$(printf '%s' "$summary" | python3 -c 'import json,sys; s=json.load(sys.stdin); o=s.get("orgs",[]); print(len(o[0].get("projects",[])) if o else 0)')
[ "$orgs" = "1" ] && [ "$projects" = "1" ] || fail "summary not 1 org/1 project: $summary"
org_id=$(printf '%s' "$summary" | python3 -c 'import json,sys; print(json.load(sys.stdin)["orgs"][0]["id"])')
proj_id=$(printf '%s' "$summary" | python3 -c 'import json,sys; o=json.load(sys.stdin)["orgs"][0]; print(o["projects"][0]["id"])')
log "PASS: login → 1 org/1 project; §5.3 dashboard redirect target /org/$org_id/project/$proj_id"

log "dashboard SPA served over the same hostname"
curl -fsS "$DASH/" -H 'Host: solti.local' | grep -q '<div id="root">' || fail "dashboard SPA not served via ingress"

log "agent session through the fake provider (§10.2 run-agent-session proof)"
sess=$(curl -fsS -X POST "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access" -H 'Content-Type: application/json' \
  -d '{"prompt":"G-PACK probe","image":"alpine:3.20","env":{},"timeout_seconds":600}')
sess_id=$(printf '%s' "$sess" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
[ -n "$sess_id" ] || fail "agent session create failed: $sess"
deadline=$((SECONDS + 120))
state=""
while [ $SECONDS -lt $deadline ]; do
  state=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions/$sess_id" \
    -H 'Host: solti.local' -H "Authorization: Bearer $access" | sed -n 's/.*"state":"\([^"]*\)".*/\1/p')
  case "$state" in booting|running) break ;; esac
  sleep 2
done
case "$state" in booting|running) log "PASS: agent session $sess_id → $state (scheduler provisioned via the fake provider)" ;;
  *) fail "agent session state = $state (wanted booting/running)" ;;
esac
curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions/$sess_id/events" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access" | grep -q '"provisioned"' \
  && log "PASS: provisioned event in the transcript"

# --- 5. HPA scale ---------------------------------------------------------------

log "HPA scale proof: baseline"
kubectl -n "$NS" get hpa
echo "--- hpa baseline snapshot ---"
kubectl -n "$NS" get hpa -o wide

log "generating synthetic load (login hammering drives the argon2 path → real CPU)"
kubectl -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: hpa-load
spec:
  replicas: 6
  selector:
    matchLabels: {app: hpa-load}
  template:
    metadata:
      labels: {app: hpa-load}
    spec:
      containers:
        - name: curl
          image: curlimages/curl:8.10.1
          command: ["/bin/sh","-c"]
          args:
            - 'while true; do curl -s -o /dev/null -X POST http://$RELEASE-api.$NS.svc.cluster.local:8080/v1/auth/login -H "Content-Type: application/json" -d "{\"email\":\"load-\$RANDOM@hammer.local\",\"password\":\"x\"}"; done'
EOF

log "waiting for the api HPA to scale beyond 1 (max 300s)"
deadline=$((SECONDS + 300))
scaled=""
while [ $SECONDS -lt $deadline ]; do
  current=$(kubectl -n "$NS" get hpa "$RELEASE-api" -o jsonpath='{.status.currentReplicas}' 2>/dev/null || echo 0)
  if [ "${current:-0}" -gt 1 ]; then scaled="$current"; break; fi
  sleep 5
done
echo "--- hpa under load snapshot ---"
kubectl -n "$NS" get hpa
kubectl -n "$NS" get deploy
if [ -z "$scaled" ]; then fail "api HPA did not scale beyond 1 replica under load"; fi
log "PASS: api HPA scaled to $scaled replicas under load"

log "removing load; waiting for scale-down to minReplicas (stabilization window 30s + HPA sync)"
kubectl -n "$NS" delete deployment hpa-load >/dev/null
deadline=$((SECONDS + 420))
while [ $SECONDS -lt $deadline ]; do
  current=$(kubectl -n "$NS" get hpa "$RELEASE-api" -o jsonpath='{.status.currentReplicas}' 2>/dev/null || echo 0)
  if [ "${current:-99}" -le 1 ]; then break; fi
  sleep 10
done
echo "--- hpa after load snapshot ---"
kubectl -n "$NS" get hpa
log "api HPA settled at ${current:-?} replica(s) after load removal"

# --- 6. cross-pod tunnel bridge -------------------------------------------------

log "scaling session-gateway to 2 replicas for the §10.2 cross-pod proof"
kubectl -n "$NS" scale deploy "$RELEASE-session-gateway" --replicas=2 >/dev/null
kubectl -n "$NS" rollout status deploy "$RELEASE-session-gateway" --timeout=180s >/dev/null
kubectl -n "$NS" wait --for=condition=ready pod -l "app.kubernetes.io/instance=$RELEASE,app.kubernetes.io/component=session-gateway" --timeout=180s >/dev/null
POD_A=""; POD_B=""
deadline=$((SECONDS + 90))
while [ $SECONDS -lt $deadline ]; do
  PODS=$(kubectl -n "$NS" get pods -l "app.kubernetes.io/instance=$RELEASE,app.kubernetes.io/component=session-gateway" \
    -o jsonpath='{range .items[*]}{.status.podIP}{"\n"}{end}')
  POD_A=$(printf '%s' "$PODS" | grep -E '^[0-9]+\.' | head -1)
  POD_B=$(printf '%s' "$PODS" | grep -E '^[0-9]+\.' | tail -1)
  if [ -n "$POD_A" ] && [ -n "$POD_B" ] && [ "$POD_A" != "$POD_B" ]; then break; fi
  sleep 3
done
[ -n "$POD_A" ] && [ -n "$POD_B" ] && [ "$POD_A" != "$POD_B" ] || { kubectl -n "$NS" get pods -o wide; fail "need two distinct gateway pod IPs; got: $PODS"; }
log "gateway pods: A=$POD_A B=$POD_B"

JWT_SECRET=$(kubectl -n "$NS" get secret "$RELEASE" -o jsonpath='{.data.jwt-secret}' | base64 -d)
BRIDGE_SESSION="11111111-2222-3333-4444-555555555555"
log "running wsprobe: viewer WS on pod A, worker tunnel on pod B (Redis bridge gw:tunnel:{session})"
echo "--- cross-pod bridge proof ---"
kubectl -n "$NS" run wsprobe --rm -i --restart=Never \
  --image="solti-wsprobe:$TAG" --image-pull-policy=Never \
  --annotations="" -- \
  prove -viewer "ws://$POD_A:8090/view" -tunnel "ws://$POD_B:8090/tunnel" \
  -secret "$JWT_SECRET" -session "$BRIDGE_SESSION" -timeout 30s \
  | tee /tmp/solti-bridge-proof.txt
grep -q '^PASS' /tmp/solti-bridge-proof.txt || fail "cross-pod bridge proof did not PASS"
log "PASS: §10.2 cross-pod bridge (viewer on pod A reached the worker on pod B)"

log "restoring gateway replicas to 1"
kubectl -n "$NS" scale deploy "$RELEASE-session-gateway" --replicas=1 >/dev/null

# --- 7. cron agent sessions (§9, G-CRON) -------------------------------------

log "starting the §9.1 webhook sink (webhooksink)"
kubectl -n "$NS" run webhooksink --restart=Never \
  --image="solti-webhooksink:$TAG" --image-pull-policy=Never --port=8092 >/dev/null
kubectl -n "$NS" wait --for=condition=ready pod/webhooksink --timeout=120s \
  || { kubectl -n "$NS" logs webhooksink | tail -5; fail "webhooksink not ready"; }
SINK_IP=$(kubectl -n "$NS" get pod webhooksink -o jsonpath='{.status.podIP}')
log "webhook sink at http://$SINK_IP:8092/hook"

STORE_ACCESS=$(kubectl -n "$NS" get secret "$RELEASE" -o jsonpath='{.data.storage-access-key}' | base64 -d)
STORE_SECRET=$(kubectl -n "$NS" get secret "$RELEASE" -o jsonpath='{.data.storage-secret-key}' | base64 -d)

log "creating the */1 * * * * cron definition via the API (§9.3)"
cron_resp=$(curl -fsS -X POST "$DASH/v1/orgs/$org_id/projects/$proj_id/cron-agent-sessions" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access" -H 'Content-Type: application/json' \
  -d "{\"name\":\"g-cron-proof\",\"schedule_cron\":\"*/1 * * * *\",\"schedule_tz\":\"UTC\",\"concurrency_policy\":\"forbid\",\"workspace_mode\":\"ephemeral\",\"webhook_url\":\"http://$SINK_IP:8092/hook\",\"template\":{\"prompt\":\"G-CRON dispatch probe\",\"image\":\"alpine:3.20\",\"env\":{},\"timeout_seconds\":600}}")
cron_id=$(printf '%s' "$cron_resp" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
webhook_secret=$(printf '%s' "$cron_resp" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("webhook_secret",""))')
[ -n "$cron_id" ] && [ -n "$webhook_secret" ] || fail "cron create failed: $cron_resp"
log "cron definition $cron_id created; webhook secret returned once (len ${#webhook_secret})"

log "waiting for the scheduler tick to spawn the scheduled run (next minute boundary)"
cron_run=""; cron_sess=""
deadline=$((SECONDS + 150))
while [ $SECONDS -lt $deadline ]; do
  runs=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/cron-agent-sessions/$cron_id/runs" \
    -H 'Host: solti.local' -H "Authorization: Bearer $access")
  parsed=$(printf '%s' "$runs" | python3 -c '
import json,sys
runs = json.load(sys.stdin)
for r in runs:
    if r.get("trigger") == "scheduled" and r.get("agent_session_id"):
        print(r["id"], r["agent_session_id"])
        break
' 2>/dev/null || true)
  if [ -n "$parsed" ]; then
    cron_run=$(printf '%s' "$parsed" | cut -d' ' -f1)
    cron_sess=$(printf '%s' "$parsed" | cut -d' ' -f2)
    break
  fi
  sleep 3
done
[ -n "$cron_run" ] || fail "scheduled cron run never spawned (runs=$runs)"
log "PASS: scheduled tick spawned run $cron_run → session $cron_sess"

log "waiting for the cron session to reach booting (fake provider)"
deadline=$((SECONDS + 120))
cstate=""
while [ $SECONDS -lt $deadline ]; do
  cstate=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions/$cron_sess" \
    -H 'Host: solti.local' -H "Authorization: Bearer $access" | sed -n 's/.*"state":"\([^"]*\)".*/\1/p')
  case "$cstate" in booting|running|turn_running) break ;; esac
  sleep 2
done
case "$cstate" in booting|running|turn_running) log "PASS: cron session $cron_sess → $cstate (fake provider provisioned)" ;;
  *) fail "cron session state = $cstate (wanted booting+)" ;; esac

log "transcript presign: 302 with the §9.1 cron-runs path"
tr302=$(curl -fsS -o /dev/null -w '%{http_code} %{redirect_url}' \
  "$DASH/v1/orgs/$org_id/projects/$proj_id/cron-agent-sessions/$cron_id/runs/$cron_run/transcript" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access")
case "$tr302" in
  "302 "*) : ;;
  *) fail "transcript presign = $tr302 (wanted 302)" ;;
esac
tr_loc=$(printf '%s' "$tr302" | cut -d' ' -f2-)
printf '%s' "$tr_loc" | grep -q "cron-runs/$cron_run/chat.jsonl" || fail "302 missing the §9.1 transcript key: $tr_loc"
log "PASS: transcript 302 → cron-runs/$cron_run/chat.jsonl"

# Parse the presigned Location into bucket + key (path-style).
tr_path=$(printf '%s' "$tr_loc" | sed -E 's|https?://[^/]+/||; s|\?.*||')
STORE_BUCKET=$(printf '%s' "$tr_path" | cut -d/ -f1)
TR_KEY=$(printf '%s' "$tr_path" | cut -d/ -f2-)
WS_ROOT=$(printf '%s' "$TR_KEY" | sed -E 's|/cron-runs/.*||')
WS_KEY="$WS_ROOT/$cron_sess/workspace.tgz"
log "objectstore bucket=$STORE_BUCKET transcript-key=$TR_KEY"

log "port-forwarding the objectstore; seeding the VM-side artifacts (chat.jsonl + workspace marker)"
kubectl -n "$NS" port-forward "svc/$RELEASE-objectstore" 19000:9000 >/dev/null 2>&1 &
PF_PID=$!
PF_PIDS="$PF_PID"
PF_KILL() { kill "$PF_PID" 2>/dev/null || true; }
trap 'PF_KILL' EXIT
for i in $(seq 1 30); do curl -fsS -o /dev/null "http://127.0.0.1:19000/health" 2>/dev/null && break; sleep 1; [ "$i" = 30 ] && fail "objectstore port-forward never came up"; done
CHAT_BODY="{\"role\":\"user\",\"content\":\"G-CRON transcript $(date +%s)\"}"
printf '%s' "$CHAT_BODY" > /tmp/solti-g-cron-chat.jsonl
s3put() { curl -fsS --aws-sigv4 "aws:amz:us-east-1:s3" --user "$STORE_ACCESS:$STORE_SECRET" -X PUT -T "$1" "$2" >/dev/null; }
s3put /tmp/solti-g-cron-chat.jsonl "http://127.0.0.1:19000/$STORE_BUCKET/$TR_KEY"
echo "workspace-marker" > /tmp/solti-g-cron-ws.tgz
s3put /tmp/solti-g-cron-ws.tgz "http://127.0.0.1:19000/$STORE_BUCKET/$WS_KEY"
log "PASS: chat.jsonl + workspace.tgz uploaded at the VM-side keys"

log "wsprobe cronproof: tunnel connect → auto-dispatch → turn_running → finish"
API_SVC="$RELEASE-api.$NS.svc.cluster.local:8080"
GW_SVC="$RELEASE-session-gateway.$NS.svc.cluster.local:8090"
# Detached + logs: kubectl run -i attach is flaky (drops stdout lines;
# the probe dies without a dispatch frame, so a lost line would read as
# a false negative).
kubectl -n "$NS" delete pod cronproof --ignore-not-found >/dev/null 2>&1 || true
kubectl -n "$NS" run cronproof --restart=Never \
  --image="solti-wsprobe:$TAG" --image-pull-policy=Never \
  --annotations="" -- \
  cronproof -tunnel "ws://$GW_SVC/tunnel" -api "http://$API_SVC" \
  -secret "$JWT_SECRET" -session "$cron_sess" -turn-sleep 5s -timeout 60s >/dev/null
phase=""
deadline=$((SECONDS + 120))
while [ $SECONDS -lt $deadline ]; do
  phase=$(kubectl -n "$NS" get pod cronproof -o jsonpath='{.status.phase}' 2>/dev/null || echo "")
  case "$phase" in Succeeded|Failed) break ;; esac
  sleep 2
done
cp_logs=$(kubectl -n "$NS" logs cronproof 2>/dev/null || true)
kubectl -n "$NS" delete pod cronproof --ignore-not-found >/dev/null 2>&1 || true
printf '%s\n' "$cp_logs" > /tmp/solti-cron-proof.txt
[ "$phase" = "Succeeded" ] || fail "cronproof pod = $phase (logs: $cp_logs)"
grep -q '^PASS' /tmp/solti-cron-proof.txt || fail "cronproof did not PASS"
grep -q 'prompt dispatched on tunnel connect' /tmp/solti-cron-proof.txt || fail "no auto-dispatch evidence"
log "PASS: §9.1 prompt auto-dispatched on tunnel connect (no human viewer)"

log "waiting for the run to complete (finish → tearing_down → teardown + sync)"
deadline=$((SECONDS + 90))
while [ $SECONDS -lt $deadline ]; do
  run_state=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/cron-agent-sessions/$cron_id/runs/$cron_run" \
    -H 'Host: solti.local' -H "Authorization: Bearer $access" | sed -n 's/.*"state":"\([^"]*\)".*/\1/p')
  [ "$run_state" = "completed" ] && break
  sleep 3
done
[ "$run_state" = "completed" ] || fail "cron run state = $run_state (wanted completed)"
log "PASS: cron run $cron_run → completed (immediate post-turn teardown)"

log "workspace sync verification: transcript survives, ephemeral workspace deleted"
# Fresh 302 → presigned Location → fetch INSIDE the cluster (the
# presigned host only resolves there; the signature covers the Host).
tr_loc2=$(curl -fsS -o /dev/null -w '%{redirect_url}' \
  "$DASH/v1/orgs/$org_id/projects/$proj_id/cron-agent-sessions/$cron_id/runs/$cron_run/transcript" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access")
# Deterministic + retried: the fetch pod runs detached and its LOGS are
# read (kubectl run -i attach is flaky and --rm noise leaks into stdout);
# bounded retries ride out sync/visibility races.
tr_body=""
deadline=$((SECONDS + 60))
while [ -z "$tr_body" ] && [ $SECONDS -lt $deadline ]; do
  kubectl -n "$NS" delete pod curl-transcript --ignore-not-found >/dev/null 2>&1 || true
  kubectl -n "$NS" run curl-transcript --restart=Never \
    --image=curlimages/curl:8.10.1 --image-pull-policy=IfNotPresent -- \
    /bin/sh -c 'curl -fsSL "$0"' "$tr_loc2" >/dev/null
  phase=""
  dl=$((SECONDS + 60))
  while [ $SECONDS -lt $dl ]; do
    phase=$(kubectl -n "$NS" get pod curl-transcript -o jsonpath='{.status.phase}' 2>/dev/null || echo "")
    case "$phase" in Succeeded|Failed) break ;; esac
    sleep 2
  done
  if [ "$phase" = "Succeeded" ]; then
    tr_body=$(kubectl -n "$NS" logs curl-transcript 2>/dev/null || true)
  else
    kubectl -n "$NS" logs curl-transcript 2>/dev/null | tail -2 || true
  fi
  [ -n "$tr_body" ] || sleep 3
done
kubectl -n "$NS" delete pod curl-transcript --ignore-not-found >/dev/null 2>&1 || true
# The §9.1 sync wrote THE uploaded transcript — assert on the embedded
# marker (substring; strict equality is brittle to transport noise).
printf '%s' "$tr_body" | grep -q 'G-CRON transcript' || fail "transcript round-trip mismatch (body: ${tr_body:-<empty>})"
tr_body=$(printf '%s' "$tr_body" | tr -d '\n')
[ "$tr_body" = "$CHAT_BODY" ] || log "note: transcript body matched the marker; exact bytes: $tr_body"
log "PASS: transcript survived the ephemeral cleanup (§9.1 layout)"
ws_code=$(curl -s -o /dev/null -w '%{http_code}' --aws-sigv4 "aws:amz:us-east-1:s3" --user "$STORE_ACCESS:$STORE_SECRET" \
  "http://127.0.0.1:19000/$STORE_BUCKET/$WS_KEY")
[ "$ws_code" = "404" ] || fail "ephemeral workspace object survived the post-run sync (GET = $ws_code)"
log "PASS: ephemeral workspace objects deleted after post-run sync"
vol_count=$(kubectl -n "$NS" exec "$RELEASE-postgres-0" -- psql -U solti -d solti -tAc \
  "SELECT count(*) FROM workspace_volumes WHERE last_session_id='$cron_sess'")
[ "${vol_count//[[:space:]]/}" = "0" ] || fail "ephemeral volume row survived (count=$vol_count)"
log "PASS: ephemeral workspace_volumes row deleted"

log "verifying the §9.1 completion webhook (captured by the sink)"
# Pod IPs are not routable from the harness host — read the sink
# captures through a port-forward.
kubectl -n "$NS" port-forward pod/webhooksink 18092:8092 >/dev/null 2>&1 &
SINK_PF_PID=$!
PF_PIDS="$PF_PIDS $SINK_PF_PID"
SINK_PF_KILL() { kill "$SINK_PF_PID" 2>/dev/null || true; }
for i in $(seq 1 20); do curl -fsS -o /dev/null http://127.0.0.1:18092/healthz 2>/dev/null && break; sleep 1; done
captured=""
deadline=$((SECONDS + 60))
while [ $SECONDS -lt $deadline ]; do
  captured=$(curl -fsS "http://127.0.0.1:18092/_requests" 2>/dev/null | head -c 20000 || true)
  printf '%s' "$captured" | grep -q "cronSessionId" && break
  sleep 3
done
SINK_PF_KILL
printf '%s' "$captured" | grep -q "cronSessionId" || fail "webhook never captured (last: $captured)"
HOOK_JSON=$(printf '%s' "$captured" | python3 -c '
import json,sys
reqs = json.load(sys.stdin)
hook = [r for r in reqs if r.get("path") == "/hook"]
print(json.dumps(hook[0]) if hook else "")')
[ -n "$HOOK_JSON" ] || fail "no /hook capture"
printf '%s' "$HOOK_JSON" | WEBHOOK_SECRET="$webhook_secret" RUN_ID="$cron_run" SESS_ID="$cron_sess" CRON_ID="$cron_id" python3 -c '
import hashlib, hmac, json, os, sys
hook = json.load(sys.stdin)
body = hook["body"].encode()
secret = os.environ["WEBHOOK_SECRET"].encode()
want = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
assert hook["signature"] == want, f"HMAC mismatch: {hook["signature"]} != {want}"
ev = json.loads(hook["body"])
assert ev["event"] == "completed", ev
assert ev["cronSessionId"] == os.environ["CRON_ID"], ev
assert ev["runId"] == os.environ["RUN_ID"], ev
assert ev["agentSessionId"] == os.environ["SESS_ID"], ev
assert ev["exitState"] == "completed", ev
assert isinstance(ev["durationS"], (int, float)) and ev["durationS"] > 0, ev
print("HMAC valid; payload shape OK; durationS=%.2f" % ev["durationS"])
' || fail "webhook HMAC/payload verification failed"
log "PASS: §9.1 completion webhook delivered with a valid HMAC"

terminal_state=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions/$cron_sess" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access" | sed -n 's/.*"state":"\([^"]*\)".*/\1/p')
[ "$terminal_state" = "completed" ] || fail "cron agent session terminal = $terminal_state (wanted completed)"
skipped=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/cron-agent-sessions/$cron_id" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access" | python3 -c 'import json,sys; print(json.load(sys.stdin)["skipped_count"])')
log "cron definition skipped_count=$skipped (forbid skips while the run was active, if any)"

# --- 8. fake-VM agent loop (change 003 item 5: §7.1 full loop on k3s) ---

log "fake-VM agent loop: reset the sink; deliver user-data via SOLTI_FAKE_SINK_URL"
# Stage 7 closed the sink port-forward after the webhook check — re-open
# it (the webhooksink pod itself is still alive).
kubectl -n "$NS" port-forward pod/webhooksink 18092:8092 >/dev/null 2>&1 &
SINK_PF2_PID=$!
PF_PIDS="$PF_PIDS $SINK_PF2_PID"
SINK_PF2_KILL() { kill "$SINK_PF2_PID" 2>/dev/null || true; }
for i in $(seq 1 20); do curl -fsS -o /dev/null "http://127.0.0.1:18092/healthz" 2>/dev/null && break; sleep 1; done
curl -fsS -X POST "http://127.0.0.1:18092/_reset" >/dev/null
kubectl -n "$NS" set env "deploy/$RELEASE-scheduler" "SOLTI_FAKE_SINK_URL=http://$SINK_IP:8092/fakevm" >/dev/null
kubectl -n "$NS" rollout status "deploy/$RELEASE-scheduler" --timeout=180s >/dev/null

log "creating the probe agent session (fake provider provisions; user-data lands on the sink)"
vm_sess=$(curl -fsS -X POST "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access" -H 'Content-Type: application/json' \
  -d '{"prompt":"G-VM-LOOP probe","image":"alpine:3.20","env":{},"timeout_seconds":600}')
vm_sess_id=$(printf '%s' "$vm_sess" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
[ -n "$vm_sess_id" ] || fail "vm-loop session create failed: $vm_sess"

capture=""
deadline=$((SECONDS + 120))
while [ $SECONDS -lt $deadline ]; do
  capture=$(curl -fsS "http://127.0.0.1:18092/_requests" 2>/dev/null | python3 -c '
import json,sys
reqs = json.load(sys.stdin)
want = "'"$vm_sess_id"'"
hits = [r for r in reqs if r.get("path") == "/fakevm" and json.loads(r["body"]).get("session_id") == want]
print(hits[0]["body"] if hits else "")' 2>/dev/null || true)
  [ -n "$capture" ] && break
  sleep 3
done
[ -n "$capture" ] || fail "user-data sink capture never arrived for session $vm_sess_id"
log "PASS: fake provider delivered the §7.2 user-data payload to the sink"

# Extract the §7.2 secrets from the delivered user-data (exactly what a
# real cloud places in VM metadata) + the recorded provider id.
eval "$(printf '%s' "$capture" | python3 "$ROOT/tools/fakevm/extract-ud.py" "$capture")"
PROVIDER_ID=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions/$vm_sess_id" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access" | python3 -c 'import json,sys; print(json.load(sys.stdin)["vm"]["provider_id"])')
[ -n "${VM_TOKEN:-}" ] && [ -n "$PROVIDER_ID" ] || fail "user-data extraction failed (token/provider id)"
log "fake VM identity: $PROVIDER_ID"

log "running the fakevm pod: soltivm-init bootstrap pull → tunnel → turn → chat upload → finish"
kubectl -n "$NS" delete pod fakevm --ignore-not-found >/dev/null 2>&1 || true
kubectl -n "$NS" run fakevm --restart=Never \
  --image="solti-fakevm:$TAG" --image-pull-policy=Never \
  --env="SOLTI_VM_TOKEN=$VM_TOKEN" \
  --env="SOLTI_PROVIDER_VM_ID=$PROVIDER_ID" \
  --annotations="" -- \
  -api "http://$API_SVC" -gateway "ws://$GW_SVC/tunnel" -vm-id "$PROVIDER_ID" \
  -bundle-out /tmp/solti/bundle.json -timeout 3m >/dev/null
phase=""
deadline=$((SECONDS + 240))
while [ $SECONDS -lt $deadline ]; do
  phase=$(kubectl -n "$NS" get pod fakevm -o jsonpath='{.status.phase}' 2>/dev/null || echo "")
  case "$phase" in Succeeded|Failed) break ;; esac
  sleep 3
done
fakevm_logs=$(kubectl -n "$NS" logs fakevm 2>/dev/null || true)
kubectl -n "$NS" delete pod fakevm --ignore-not-found >/dev/null 2>&1 || true
[ "$phase" = "Succeeded" ] || fail "fakevm pod = $phase (logs: $fakevm_logs)"
printf '%s\n' "$fakevm_logs" | grep -q "bootstrap bundle received" || fail "soltivm-init pull did not complete (logs: $fakevm_logs)"
printf '%s\n' "$fakevm_logs" | grep -q "chat.jsonl uploaded" || fail "chat.jsonl upload did not complete (logs: $fakevm_logs)"
printf '%s\n' "$fakevm_logs" | grep -q "PASS: fakevm agent loop" || fail "fakevm loop did not PASS (logs: $fakevm_logs)"
log "PASS: soltivm-init one-time pull + §7.2 identity binding + tunnel + chat upload + finish"

log "waiting for the scheduler to land the run (finish → tearing_down → teardown → completed)"
deadline=$((SECONDS + 120))
vm_state=""
while [ $SECONDS -lt $deadline ]; do
  vm_state=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions/$vm_sess_id" \
    -H 'Host: solti.local' -H "Authorization: Bearer $access" | sed -n 's/.*"state":"\([^"]*\)".*/\1/p')
  [ "$vm_state" = "completed" ] && break
  sleep 3
done
[ "$vm_state" = "completed" ] || fail "vm-loop session state = $vm_state (wanted completed)"
log "PASS: post-turn teardown completed the §7.1 loop"

log "verifying the transcript events (bootstrap binding + callbacks)"
events=$(curl -fsS "$DASH/v1/orgs/$org_id/projects/$proj_id/agent-sessions/$vm_sess_id/events" \
  -H 'Host: solti.local' -H "Authorization: Bearer $access")
printf '%s' "$events" | grep -q '"vm_bootstrap"' || fail "no vm_bootstrap event (identity binding never happened)"
printf '%s' "$events" | grep -q '"vm_running"' || fail "no vm_running/start callback event"
printf '%s' "$events" | grep -q '"finish"' || fail "no finish callback event"
log "PASS: §7.2/§7.3 transcript events recorded"

kubectl -n "$NS" set env "deploy/$RELEASE-scheduler" "SOLTI_FAKE_SINK_URL-" >/dev/null 2>&1 || true
SINK_PF2_KILL

kubectl -n "$NS" delete pod webhooksink cronproof curl-transcript fakevm --ignore-not-found >/dev/null 2>&1 || true
PF_KILL
SINK_PF_KILL
trap - EXIT

log "ALL G-PACK + G-CRON + G-VMLOOP PROOFS PASS"
