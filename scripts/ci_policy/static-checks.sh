#!/usr/bin/env bash
# Source rules that need no build. Every rule runs so one pass reports them all.
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"
status=0

if ! go_files="$(git ls-files 'lycaon/*.go' 'scripts/*.go')"; then
  echo 'git ls-files failed' >&2
  status=1
elif [[ -n "${go_files}" ]]; then
  filtered="$(printf '%s\n' "${go_files}" | grep -Ev '/(testdata|vendor)/')"
  grep_rc=$?
  if (( grep_rc > 1 )); then
    echo 'failed to filter Go file list' >&2
    status=1
  elif [[ -n "${filtered}" ]]; then
    gofmt_rc=0
    unformatted="$(printf '%s\n' "${filtered}" | xargs gofmt -l)" || gofmt_rc=$?
    if [[ -n "${unformatted}" ]]; then
      printf 'not gofmt formatted:\n%s\n' "${unformatted}" >&2
      status=1
    fi
    if (( gofmt_rc != 0 )); then
      echo 'gofmt failed' >&2
      status=1
    fi
  fi
fi
PYTHONPATH=scripts python3 -m ci_policy.static_stages || status=1
git grep -nE '^(<<<<<<<|>>>>>>>)( |$)' -- . >&2
conflict_rc=$?
if (( conflict_rc == 0 )); then
  echo 'unresolved merge conflict markers' >&2
  status=1
elif (( conflict_rc > 1 )); then
  echo 'git grep failed' >&2
  status=1
fi
PYTHONPATH=scripts python3 -m ci_policy.tier_reach || status=1
PYTHONPATH=scripts python3 -m ci_policy.lane_admission || status=1
bash scripts/release-preflight.sh --static || status=1
exit "${status}"
