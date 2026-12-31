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

total="$(python3 - "${profile}" <<'PYCOV'
from decimal import Decimal
import sys

blocks = {}
with open(sys.argv[1], encoding="utf-8") as handle:
    for index, raw in enumerate(handle):
        line = raw.strip()
        if not line or (index == 0 and line.startswith("mode:")):
            continue
        parts = line.split()
        if len(parts) != 3:
            continue
        loc, stmts_raw, count_raw = parts
        stmts = int(stmts_raw)
        count = int(count_raw)
        key = (loc, stmts)
        blocks[key] = blocks.get(key, 0) + count

total_stmts = sum(stmts for _, stmts in blocks)
if total_stmts <= 0:
    raise SystemExit(1)
covered_stmts = sum(stmts for (_, stmts), count in blocks.items() if count > 0)
pct = (Decimal(covered_stmts) * Decimal(100)) / Decimal(total_stmts)
one_decimal = pct.quantize(Decimal("0.1"))
print(f"{one_decimal:.1f}" if pct == one_decimal else format(pct.normalize(), "f"))
PYCOV
)" || true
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
