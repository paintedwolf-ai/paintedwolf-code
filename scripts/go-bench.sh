#!/usr/bin/env bash
# Run every Go benchmark repeatedly and emit a machine-readable comparison report.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if ! python3 "$ROOT/scripts/test-execution.py" holding; then
  exec python3 "$ROOT/scripts/test-execution.py" run --name "perf:bench" -- bash "$0" "$@"
fi
if ! bash "${ROOT}/scripts/repo-snapshot-lock.sh" holding; then
  exec bash "${ROOT}/scripts/repo-snapshot-lock.sh" read -- bash "$0" "$@"
fi

# shellcheck source=artifact-paths.sh
source "${ROOT}/scripts/artifact-paths.sh"
# shellcheck source=document-core-env.sh
source "${ROOT}/scripts/document-core-env.sh"
# shellcheck source=test-run-isolation.sh
source "${ROOT}/scripts/test-run-isolation.sh"
COUNT="${PERF_BENCH_COUNT:-6}"
OUTPUT="${PERF_BENCH_OUTPUT:-${PW_ARTIFACT_ROOT}/perf/go-bench.json}"
BASELINE="${PERF_BENCH_BASELINE:-}"
PACKAGES=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --count) COUNT="$2"; shift 2 ;;
    --output) OUTPUT="$2"; shift 2 ;;
    --baseline) BASELINE="$2"; shift 2 ;;
    --) shift; PACKAGES+=("$@"); break ;;
    *) PACKAGES+=("$1"); shift ;;
  esac
done

if [[ ${#PACKAGES[@]} -eq 0 ]]; then
  selected="$(
    cd "${ROOT}/lycaon"
    if command -v rg >/dev/null 2>&1; then
      rg -l '^func Benchmark' --glob '*_test.go' .
    else
      grep -rl '^func Benchmark' . --include='*_test.go'
    fi | PYTHONPATH="${ROOT}/scripts" python3 -m ci_policy.benchmark_packages
  )"
  while IFS= read -r package; do
    PACKAGES+=("${package}")
  done <<< "${selected}"
fi

mkdir -p "$(dirname "${OUTPUT}")"
# Benchmark binaries build under the leased run directory, where the verification
# AppArmor profile grants the user namespaces the confinement benchmarks need.
test_run_create_isolation "go-bench"
RUN_DIR="${TEST_RUN_DIR}"
test_run_export_isolation "${RUN_DIR}"
RAW="$(mktemp "${TMPDIR}/painted-wolf-bench.XXXXXX")"
cleanup() {
  rm -f "${RAW}"
  test_run_remove_isolation "${RUN_DIR}"
  rmdir "${TEST_RUN_ROOT}" 2>/dev/null || true
}
trap cleanup EXIT

cd "${ROOT}/lycaon"
# Benchmarks that measure a source tree read the scale fixture's 500,000 files.
if [[ -z "${PW_BENCH_ROOT:-}" ]]; then
  export PW_BENCH_ROOT="${RUN_DIR}/scale-tree"
  go run ./cmd/lycaon-perf tree --root "${PW_BENCH_ROOT}"
fi
LYCAON_LLM_MOCK=1 go test -run '^$' -bench . -benchmem -count "${COUNT}" -timeout 0 "${PACKAGES[@]}" | tee "${RAW}"

ARGS=(--input "${RAW}" --output "${OUTPUT}")
if [[ -n "${BASELINE}" ]]; then ARGS+=(--baseline "${BASELINE}"); fi
for package in "${PACKAGES[@]}"; do
  ARGS+=(--package "${package}")
done
python3 "${ROOT}/scripts/go-bench-report.py" "${ARGS[@]}"
