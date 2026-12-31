#!/usr/bin/env bash
# Enforce aggregate coverage and report package coverage from one profile.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if ! python3 "$ROOT/scripts/test-execution.py" holding; then
  exec python3 "$ROOT/scripts/test-execution.py" run --name "check:coverage" -- bash "$0" "$@"
fi
cd "${ROOT}/lycaon"

MIN="$(python3 "$ROOT/scripts/coverage_policy.py" "${COVERAGE_MIN-$(python3 "$ROOT/scripts/coverage_policy.py" get go.total)}")"

baseline="$(mktemp -t lycaon-coverage-base.XXXXXX)"
profile="$(mktemp -t lycaon-coverage.XXXXXX)"
trap 'rm -f "${baseline}" "${profile}"' EXIT

echo "Running go test -short -covermode=atomic -coverprofile on ./internal/..."
bash "$ROOT/scripts/go-test-digest.sh" --name check:coverage -- -covermode=atomic -coverprofile="${baseline}" ./internal/...

echo "Measuring linked Snib invariant binaries into internal/* profile"
python3 "$ROOT/scripts/verification_lifecycle/snib_coverage.py" measure-internal --baseline "${baseline}" --output "${profile}" --name check:coverage

COVERAGE_PROFILE="$profile" bash "$ROOT/scripts/coverage-packages.sh"

total="$(python3 "$ROOT/scripts/coverage_policy.py" profile-total "${profile}")"
if [[ -z "${total}" ]]; then
  echo "coverage-check: could not parse total coverage" >&2
  exit 1
fi

total="$(python3 "$ROOT/scripts/coverage_policy.py" "$total")"

echo "internal/* statement coverage: ${total}% (minimum ${MIN}%)"
if ! python3 "$ROOT/scripts/coverage_policy.py" "$total" "$MIN"; then
  echo "coverage-check: FAILED — coverage ${total}% < ${MIN}%" >&2
  exit 1
fi

echo "coverage-check: OK"
