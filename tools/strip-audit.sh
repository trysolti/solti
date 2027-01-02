#!/usr/bin/env bash
# strip-audit.sh — SaaS surface audit (trysolti spec §1.1, §12; gate G-STRIP).
#
# Greps the tracked tree for the explicitly stripped v3 SaaS machinery:
# plans/pricing/subscription, credit grants/ledgers, 402 gates,
# zero-balance breakers, billing cyclers, solti-admin-dashboard, and the
# other v3 leftovers banned by name (Authorizer, Sealed Secrets, WIF,
# Connections). The tree must either be CLEAN (exit 0, no hits) or carry
# an explicit allowlist entry per remaining symbol — never a silent pass.
#
# Usage:
#   tools/strip-audit.sh [--strict]
#     --strict  additionally fails when the allowlist is non-empty
#
# Excluded from scanning: LICENSE (standard text), docs/** and README
# files (prose may explain the ban list), this script, the allowlist
# itself, and non-tracked files (build output etc.).
# Compatible with macOS bash 3.2 (no mapfile / assoc arrays).

set -u
cd "$(git rev-parse --show-toplevel)" || exit 2

ALLOWLIST="tools/strip-audit-allowlist.txt"
SCRIPT="tools/strip-audit.sh"

# Banned symbol patterns (grep -E; case-insensitive except \bConnections\b,
# the v3 subsystem type name — lowercase "connections" (DB conns) is fine).
# Keep symbols symbol-shaped to avoid false positives.
patterns=(
  'billing'
  'credit'
  '\b402\b'
  'payment required'
  '\bplans?\b'
  'plan[-_ ]?gating'
  'subscription'
  'pricing'
  'zero[-_ ]?balance'
  'circuit[-_ ]?breaker'
  '\bbreakers?\b'
  'solti-billing-cycle'
  'solti-firstparty-meter'
  'solti-admin-dashboard'
  '\bWIF\b'
  '\bwif\b'
  'workload[_ ]?identity'
  'sealed[_ ]?secrets?'
  '\bauthorizer\b'
  'solti\.build'
  '\bConnections\b'
  'github[_ ]?app'
)

# Tracked files minus exclusions. The script and allowlist are excluded
# via whole-line fixed-string match (grep -xF): \Q...\E is a GNU PCRE-ism
# silently ignored by GNU grep 3.x -E on Linux, which made the CI scan
# these two files themselves (false violations). Regex exclusions are
# kept only for the pattern-shaped ones (LICENSE/docs/README).
filelist=$(git ls-files -z | tr '\0' '\n' \
  | grep -vE '(^LICENSE$|^docs/|(^|/)README\.md$)' \
  | grep -vxF -e "$SCRIPT" -e "$ALLOWLIST")
if [ -z "$filelist" ]; then
  echo "strip-audit: no files to scan" >&2
  exit 2
fi
filecount=$(printf '%s\n' "$filelist" | wc -l | tr -d ' ')

raw_hits=$(printf '%s\n' "$filelist" | tr '\n' '\0' | xargs -0 grep -inE -e "$(printf '%s\n' "${patterns[@]}" | sed 's/^/-e /' | tr '\n' ' ' | sed 's/ -e $//;s/^-e //')" 2>/dev/null || true)
# case-sensitive pass for the Connections pattern
raw_hits_cs=$(printf '%s\n' "$filelist" | tr '\n' '\0' | xargs -0 grep -nE -e '\bConnections\b' 2>/dev/null || true)

unknown=0
known=0

report() {
  # $1 = pattern, $2.. = matching lines
  pat="$1"; shift
  while IFS= read -r line; do
    [ -z "$line" ] && continue
    file="${line%%:*}"
    if [ -f "$ALLOWLIST" ] && awk -F '\t' -v f="$file" -v p="$pat" '$1==f && $2==p {found=1} END{exit !found}' "$ALLOWLIST"; then
      known=$((known + 1))
      continue
    fi
    if [ "$unknown" -eq 0 ]; then
      echo "strip-audit: FAIL — banned symbol(s) present:" >&2
    fi
    unknown=$((unknown + 1))
    echo "  [$pat] $line" >&2
  done <<< "$*"
}

# The combined grep above cannot attribute hits to patterns; re-grep per
# pattern for attribution (tree is small; correctness over cleverness).
for pat in "${patterns[@]}"; do
  if [ "$pat" = '\bConnections\b' ]; then
    hits=$(printf '%s\n' "$filelist" | tr '\n' '\0' | xargs -0 grep -nE -e "$pat" 2>/dev/null || true)
  else
    hits=$(printf '%s\n' "$filelist" | tr '\n' '\0' | xargs -0 grep -inE -e "$pat" 2>/dev/null || true)
  fi
  [ -n "$hits" ] && report "$pat" "$hits"
done

echo "strip-audit: scanned $filecount tracked files against ${#patterns[@]} banned-symbol patterns (spec §1.1/§12)"

if [ "$unknown" -gt 0 ]; then
  echo "strip-audit: $unknown unknown violation(s); strip the code (spec §1.1) or add an explicit, reasoned entry to $ALLOWLIST" >&2
  exit 1
fi

if [ "$known" -gt 0 ]; then
  echo "strip-audit: ALLOWLIST PENDING — $known accepted occurrence(s) recorded in $ALLOWLIST (pending W3 removal):"
  grep -vE '^[[:space:]]*(#|$)' "$ALLOWLIST" | while IFS=$'\t' read -r f p reason; do
    echo "  - $f [$p]: $reason"
  done
  if [ "${1:-}" = "--strict" ]; then
    echo "strip-audit: --strict mode fails on any allowlist entry" >&2
    exit 1
  fi
  exit 0
fi

echo "strip-audit: PASS — tree is clean of the stripped SaaS surface (spec §1.1)"
exit 0
