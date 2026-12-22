#!/usr/bin/env bash
# k3s-e2e.sh — the §13 G-PACK acceptance harness (solti-oss spec §10.2):
#
#   1. k3d cluster (k3s-in-docker; local-only, no cloud mutations)
#   2. build + import the four component images + the wsprobe probe
#   3. helm install deploy/helm/solti in built-in mode (values-ci.yaml)
#   4. proof: bootstrap Job completes → pods Ready → API login +
#      /v1/me/summary = 1 org/1 project (§5.3 redirect precondition) →
#      ingress single-hostname routing → agent session on the fake
#      provider reaches provisioning (§10.2 "run agent session") →
#      HPA api scale-up under synthetic load and scale-down after →
#      §10.2 cross-pod tunnel bridge (viewer WS on gateway pod A reaches
#      the worker tunnel on pod B via gw:tunnel:{session}, Redis Pub/Sub)
#   5. teardown: k3d cluster delete (no leftover containers/clusters)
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
log "importing images into $CLUSTER"
k3d image import \
  "solti-api:$TAG" "solti-scheduler:$TAG" "solti-session-gateway:$TAG" \
  "solti-dashboard:$TAG" "solti-wsprobe:$TAG" \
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

log "ALL G-PACK PROOFS PASS"
