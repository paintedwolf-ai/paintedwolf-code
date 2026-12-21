#!/usr/bin/env bash
# Source rules that need no build. Every rule runs so one pass reports them all.
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"
status=0

unformatted="$(git ls-files 'lycaon/*.go' 'scripts/*.go' | grep -Ev '/(testdata|vendor)/' | xargs gofmt -l)"
if [[ -n "${unformatted}" ]]; then
  printf 'not gofmt formatted:\n%s\n' "${unformatted}" >&2
  status=1
fi
PYTHONPATH=scripts python3 -m ci_policy.static_stages || status=1
if git grep -nE '^(<<<<<<<|>>>>>>>)( |$)' -- . >&2; then
  echo 'unresolved merge conflict markers' >&2
  status=1
fi
PYTHONPATH=scripts python3 -m ci_policy.tier_reach || status=1
PYTHONPATH=scripts python3 -m ci_policy.lane_admission || status=1
bash scripts/release-preflight.sh --static || status=1
exit "${status}"
