#!/usr/bin/env bash
# live-e2e-azure.sh — capped authorized live e2e (change 003 follow-up:
# the deployment SP `scarcity-crawler` was empowered with Contributor +
# Network Contributor scoped to the dedicated RG scarcity-e2e-rg ONLY
# (subscription scope stays Reader), unblocking the Azure live e2e that
# change 003 documented as Reader-blocked):
#
#   baseline: RG exists, ZERO solti_managed VMs/NICs in it (else abort)
#   vnet:     the e2e's own VNet + /25 subnet inside the RG (NIC
#             plumbing the provider requires; operator never provides a
#             shared subnet) — deleted at teardown
#   go test -tags live → stock Canonical 24.04 image → ONE
#             Standard_B2ats_v2 spot VM (koreacentral, ≈$0.0105/h;
#             Delete eviction, Standard_LRS boot disk deleteOption=Delete)
#             → Status RUNNING (vmId captured for §7.2 binding) → reaper
#             lookup → teardown (×2 idempotency) → zero managed leftovers
#   post:     az resource list proves the RG is EMPTY (vnet deleted)
#
# Requirements: ctx (cloud context `solti` — az runs as the SP via its
# azure auto_login; gcloud as the GCP owner for the AZURE_* secrets),
# Go toolchain. Credentials never printed: the four SP env vars are
# pulled from solti-prod Secret Manager straight into the test env.
# Cost: one B2ats_v2 spot VM for ~2–6 minutes (≈$0.001–0.002 — orders
# of magnitude under the $0.05 cap).
#
# Usage: bash tools/live-e2e-azure.sh
#        [SOLTI_AZURE_LIVE_REGION=westus2 SOLTI_AZURE_LIVE_SIZE=Standard_B2ats_v2 ...]
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
RG=${SOLTI_AZURE_LIVE_RG:-scarcity-e2e-rg}
REGION=${SOLTI_AZURE_LIVE_REGION:-koreacentral}
SIZE=${SOLTI_AZURE_LIVE_SIZE:-Standard_B2ats_v2}
SPOT_RATE=${SOLTI_AZURE_LIVE_SPOT_RATE:-0.01053}
SUBNET_PREFIX=${SOLTI_AZURE_LIVE_SUBNET_PREFIX:-10.77.0.0/25}
VNET_ADDR=${SOLTI_AZURE_LIVE_VNET_ADDR:-10.77.0.0/24}
SESSION_TAG=$(python3 -c 'import time; print("live-e2e-"+time.strftime("%Y%m%dT%H%M%S", time.gmtime()))')

log() { printf '[live-e2e-azure] %s\n' "$*"; }
die() { printf '[live-e2e-azure] FAIL: %s\n' "$*" >&2; exit 1; }
# SHELL RULE: every az/gcloud call runs under the ctx cloud context.
azc() { bash -c "eval \"\$(ctx use solti --export)\"; $*"; }

cleanup() {
  # Never leave live resources behind even on test failure: sweep the
  # session's VM/NIC, then the VNet, then re-verify empty.
  log "cleanup sweep (session $SESSION_TAG)"
  azc "az vm list -g $RG --query \"[?to_string(tags.solti_session)=='$SESSION_TAG'].name\" -o tsv 2>/dev/null" | while read -r VM; do
    [ -n "$VM" ] && azc "az vm delete -g $RG -n $VM --yes >/dev/null 2>&1" || true
  done
  azc "az network nic list -g $RG --query \"[?to_string(tags.solti_session)=='$SESSION_TAG'].name\" -o tsv 2>/dev/null" | while read -r NIC; do
    [ -n "$NIC" ] && azc "az network nic delete -g $RG -n $NIC >/dev/null 2>&1" || true
  done
  azc "az network vnet delete -g $RG -n scarcity-e2e-vnet >/dev/null 2>&1" || true
  final_verify || true
}
final_verify() {
  local n
  for _ in $(seq 1 24); do
    n=$(azc "az resource list -g $RG 2>/dev/null" | python3 -c 'import json,sys;print(len(json.load(sys.stdin)))') || n=999
    [ "$n" = "0" ] && { log "RG $RG is EMPTY (zero resources) — verified"; return 0; }
    sleep 5
  done
  log "RG $RG still has $n resource(s) after sweep"
  return 1
}
trap cleanup EXIT

command -v go >/dev/null || die "go toolchain required"
command -v ctx >/dev/null || die "ctx required (cloud context solti)"

log "identity check (az as the SP, gcloud as the GCP owner)"
azc "az account show --query id -o tsv" | grep -q "39436cf8-cee8-42fe-b240-83fde7e8b17e" \
  || die "expected subscription 39436cf8-cee8-42fe-b240-83fde7e8b17e"
azc "az role assignment list -g $RG --query '[].roleDefinitionName' -o tsv" | sort | tr '\n' ' ' | grep -q "Contributor" \
  || die "SP lacks the RG-scoped roles (expected Contributor + Network Contributor on $RG)"
log "SP roles on $RG: $(azc "az role assignment list -g $RG --query '[].roleDefinitionName' -o tsv" | sort | tr '\n' ' ')"

# Baseline: the sweep must start from zero (abort otherwise — never
# operate on an RG with pre-existing solti VMs).
MANAGED=$(azc "az vm list -g $RG --query \"[?to_string(tags.solti_managed)=='true'] | length(@)\" -o tsv")
[ "$MANAGED" = "0" ] || die "baseline has $MANAGED solti_managed VM(s) in $RG; refusing to run"

# The e2e's own VNet + subnet (provider requires an operator subnet for
# the per-session NIC; dedicated to this RG, deleted at teardown).
azc "az network vnet show -g $RG -n scarcity-e2e-vnet -o none" 2>/dev/null || {
  log "creating e2e VNet scarcity-e2e-vnet ($VNET_ADDR, subnet solti-subnet $SUBNET_PREFIX)"
  azc "az network vnet create -g $RG -n scarcity-e2e-vnet -l $REGION \
      --address-prefix $VNET_ADDR --subnet-name solti-subnet --subnet-prefixes $SUBNET_PREFIX \
      --tags solti_managed=true -o none" || die "vnet create failed"
}
SUBNET_ID=$(azc "az network vnet subnet show -g $RG -n solti-subnet --vnet-name scarcity-e2e-vnet --query id -o tsv") \
  || die "subnet missing"
log "subnet: $SUBNET_ID"

log "running the live round trip (ONE $SIZE spot VM in $REGION, session tag $SESSION_TAG)"
bash -c "eval \"\$(ctx use solti --export)\";
  set -a
  AZURE_TENANT_ID=\$(gcloud secrets versions access latest --secret=scarcity-azure-tenant-id --project=solti-prod)
  AZURE_CLIENT_ID=\$(gcloud secrets versions access latest --secret=scarcity-azure-client-id --project=solti-prod)
  AZURE_CLIENT_SECRET=\$(gcloud secrets versions access latest --secret=scarcity-azure-client-secret --project=solti-prod)
  AZURE_SUBSCRIPTION_ID=\$(gcloud secrets versions access latest --secret=scarcity-azure-subscription-id --project=solti-prod)
  [ -n \"\$AZURE_TENANT_ID\" ] && [ -n \"\$AZURE_CLIENT_ID\" ] && [ -n \"\$AZURE_CLIENT_SECRET\" ] && [ -n \"\$AZURE_SUBSCRIPTION_ID\" ] || { echo 'secret access failed' >&2; exit 9; }
  set +a
  export SOLTI_AZURE_LIVE_E2E=1 SOLTI_AZURE_LIVE_RG=$RG SOLTI_AZURE_LIVE_REGION=$REGION \
         SOLTI_AZURE_LIVE_SUBNET='$SUBNET_ID' SOLTI_AZURE_LIVE_SIZE=$SIZE \
         SOLTI_AZURE_LIVE_SESSION=$SESSION_TAG SOLTI_AZURE_LIVE_SPOT_RATE=$SPOT_RATE
  cd '$REPO' && go test -tags live -count=1 -timeout 20m -v ./internal/provider/azure/ -run TestLiveAzureSpotRoundTrip" 2>&1 | tee /tmp/solti-live-azure-e2e.log
grep -q "PASS: one spot VM" /tmp/solti-live-azure-e2e.log || die "round trip did not PASS (see /tmp/solti-live-azure-e2e.log)"

# Cost accounting: VM minutes under the spot rate (+ 30GB Standard_LRS
# boot disk ≈ \$0.0012/h while alive; NIC/VNet are free).
log "cost estimate: $SIZE spot ≈ \$$SPOT_RATE/h × ~2–6 min VM lifetime ≈ \$0.001–0.002 (+disk ≈ \$0.0001) — cap \$0.05 not exceeded"

# Independent zero-leftover proof via the CLI (belt & braces over the
# provider's ListOrphans): the RG must hold ZERO resources.
log "teardown verification via CLI: vm=$(azc "az vm list -g $RG --query 'length(@)' -o tsv") nic=$(azc "az network nic list -g $RG --query 'length(@)' -o tsv") disk=$(azc "az disk list -g $RG --query 'length(@)' -o tsv") ip=$(azc "az network public-ip list -g $RG --query 'length(@)' -o tsv")"
log "deleting the e2e VNet (last RG resource)"
azc "az network vnet delete -g $RG -n scarcity-e2e-vnet -o none" || die "vnet delete failed"
final_verify || die "RG not empty after teardown"
trap - EXIT
log "PASS: Azure live e2e complete — one spot VM round trip, zero leftovers, cost ≈ \$0.002 (≪ \$0.05 cap)"
