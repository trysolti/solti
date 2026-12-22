#!/usr/bin/env bash
# live-e2e-aws.sh — capped authorized live e2e (change 003 §2 solti
# item 2 (change 003): live e2e ONLY for AWS and ONLY if ambient AWS
# creds permit a spot VM round-trip with verified teardown, capped
# <$0.05"):
#
#   baseline: zero solti_managed instances (else abort)
#   go test -tags live  → real SSM stock AMI → ONE t3.nano spot VM
#                         (us-east-1) → Status RUNNING → reaper lookup
#                         → teardown (×2 idempotency) → zero leftovers
#   post: aws CLI confirms zero solti_managed instances + zero
#         solti-tagged volumes remain
#
# Requirements: ctx (cloud context `solti` exports AWS_PROFILE/region),
# ambient AWS credentials (~/.aws/credentials profile or env), docker
# NOT required. Cost: one t3.nano spot VM for ~2–5 minutes
# (≈$0.0001–0.0002 — orders of magnitude under the $0.05 cap).
#
# Usage: bash tools/live-e2e-aws.sh
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
REGION=${AWS_DEFAULT_REGION:-us-east-1}

log() { printf '[live-e2e-aws] %s\n' "$*"; }
die() { printf '[live-e2e-aws] FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  # Never leave a live VM behind even on test failure: teardown by tag.
  if [ -n "${SESSION_TAG:-}" ] && command -v aws >/dev/null 2>&1; then
    log "cleanup sweep: terminating any instance with session tag $SESSION_TAG"
    bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
      ids=$(aws ec2 describe-instances --region '"$REGION"' --filters "Name=tag:solti_session,Values='"$SESSION_TAG"'" "Name=instance-state-name,Values=pending,running,stopped,stopping" --query "Reservations[].Instances[].InstanceId" --output text 2>/dev/null || true);
      [ -n "$ids" ] && aws ec2 terminate-instances --region '"$REGION"' --instance-ids $ids >/dev/null 2>&1 || true' || true
  fi
}
trap cleanup EXIT

command -v aws >/dev/null || die "aws CLI required (teardown proof)"
command -v ctx >/dev/null || die "ctx required (cloud context solti)"

# Ambient credentials via the ctx cloud context (SHELL RULE).
bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
  aws sts get-caller-identity --output text --query "Account" >/dev/null 2>&1 || true' || true
ACCOUNT=$(bash -c 'eval "$(ctx use solti --export 2>/dev/null)"; aws sts get-caller-identity --output text --query "Account"' ) || die "ambient AWS credentials unavailable via ctx"
log "ambient credentials OK (account $ACCOUNT, region $REGION)"

# Baseline: the sweep must start from zero (abort otherwise — never
# operate on a project with pre-existing solti VMs).
MANAGED=$(bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
  aws ec2 describe-instances --region '"$REGION"' --filters "Name=tag:solti_managed,Values=true" "Name=instance-state-name,Values=pending,running,stopped,stopping" --query "Reservations[].Instances[].InstanceId" --output text' | tr -d '\n' | xargs count_args 2>/dev/null || echo 0)
count_args() { if [ "$#" -eq 0 ] || [ -z "${1:-}" ]; then echo 0; else echo $#; fi; }
MANAGED=$(bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
  ids=$(aws ec2 describe-instances --region '"$REGION"' --filters "Name=tag:solti_managed,Values=true" "Name=instance-state-name,Values=pending,running,stopped,stopping" --query "Reservations[].Instances[].InstanceId" --output text);
  if [ -z "$ids" ]; then echo 0; else echo $ids | wc -w; fi')
[ "$MANAGED" = "0" ] || die "baseline has $MANAGED solti_managed instance(s); refusing to run"

SESSION_TAG=$(python3 -c 'import time; print("live-e2e-"+time.strftime("%Y%m%dT%H%M%S", time.gmtime()))')
export SESSION_TAG

log "running the live round trip (ONE spot t3.nano, session tag $SESSION_TAG)"
SOLTI_AWS_LIVE_E2E=1 SOLTI_AWS_LIVE_SESSION="$SESSION_TAG" SOLTI_AWS_LIVE_REGION="$REGION" bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
  cd "'"$REPO"'" && go test -tags live -count=1 -v ./internal/provider/aws/ -run TestLiveAWSSpotRoundTrip' 2>&1 | tee /tmp/solti-live-aws-e2e.log
grep -q "PASS: one spot VM" /tmp/solti-live-aws-e2e.log || die "round trip did not PASS (see /tmp/solti-live-aws-e2e.log)"

# Independent zero-leftover proof through the AWS CLI.
bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
  instances=$(aws ec2 describe-instances --region '"$REGION"' --filters "Name=tag:solti_managed,Values=true" "Name=instance-state-name,Values=pending,running,stopped,stopping" --query "Reservations[].Instances[].InstanceId" --output text);
  echo "instances-after=${instances:-none}";
  [ -z "$instances" ] || exit 1' || die "managed instances remain after teardown"
bash -c 'eval "$(ctx use solti --export 2>/dev/null)";
  vols=$(aws ec2 describe-volumes --region '"$REGION"' --filters "Name=tag:solti_managed,Values=true" --query "Volumes[].VolumeId" --output text);
  echo "volumes-after=${vols:-none}";
  [ -z "$vols" ] || exit 1' || die "managed volumes remain after teardown"

log "PASS: spot round trip + verified teardown + zero leftovers (cost well under the \$0.05 cap)"
