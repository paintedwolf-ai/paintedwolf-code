#!/usr/bin/env bash
# Tier B browser E2E.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIR="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${DIR}/e2e"
# shellcheck source=scripts/e2e/env.sh
source "${DIR}/e2e/env.sh"
# shellcheck source=scripts/e2e/docker-lib.sh
source "${DIR}/e2e/docker-lib.sh"

if ! e2e_docker_available; then
  echo "error: ./task e2e:den requires Docker (daemon running, docker compose available)" >&2
  exit 1
fi

if ! command -v bun >/dev/null 2>&1; then
  echo "error: bun required — https://bun.sh" >&2
  exit 1
fi

prepare_e2e_images() (
  local compose_file="${ROOT}/lycaon/test/fixtures/e2e/docker-compose.e2e.yml"
  export LYCAON_REPO_ROOT="${ROOT}"
  export LYCAON_E2E_STATE_DIR="${TMPDIR:-/tmp}"
  export LYCAON_E2E_SOCKET_DIR="${TMPDIR:-/tmp}/e2e-s"
  export LYCAON_E2E_PROJECT_DIR="${ROOT}"
  export LYCAON_E2E_CONFIG_DIR="${TMPDIR:-/tmp}"
  docker compose -f "${compose_file}" pull --ignore-buildable --policy missing
  docker compose -f "${compose_file}" build sidecar
)

# Specs that start their own engine run the host build. The containers' engine
# runs the maintained scanner for the container's platform.
prepare_engine() {
  local prepared="$1" arch target goarch
  LYCAON_E2E_STATE_DIR="${prepared}" bash "${ROOT}/scripts/e2e-sidecar-build.sh"
  export LYCAON_E2E_PREPARED_DIR="${prepared}"
  arch="$(docker info --format '{{.Architecture}}')"
  case "${arch}" in
    x86_64|amd64) target=x86_64-unknown-linux-gnu goarch=amd64 ;;
    aarch64|arm64) target=aarch64-unknown-linux-gnu goarch=arm64 ;;
    *) echo "error: unsupported Docker architecture: ${arch}" >&2; return 1 ;;
  esac
  if awk -v arch="${goarch}" '$2 == "goos:" { os = $3 } $1 == "goarch:" && os == "linux" && $2 == arch { found = 1 } END { exit !found }' \
    "${ROOT}/lycaon/config/runtime/scanners/bundled-manifest.yaml"; then
    export LYCAON_E2E_OPENGREP_TARGET="${target}"
    LYCAON_E2E_OPENGREP_ARTIFACT_DIR="$(bash "${ROOT}/scripts/resolve-opengrep.sh" --artifact-dir-only --target "${target}")"
    export LYCAON_E2E_OPENGREP_ARTIFACT_DIR
    LYCAON_E2E_OPENGREP_IDENTITY="$(cd "${ROOT}/lycaon" && env -u LYCAON_OPENGREP_CANDIDATE go run ./cmd/opengrep-artifact \
      -mode identity -target "${target}" -artifact-directory "${LYCAON_E2E_OPENGREP_ARTIFACT_DIR}")"
    export LYCAON_E2E_OPENGREP_IDENTITY
  else
    echo "e2e-den: no maintained scanner release for linux/${goarch}; scanner specs will fail" >&2
  fi
  # Stage the verified Linux Portable Python runtime (engine + image) once per run.
  bash "${ROOT}/scripts/portable-python/stage-bundled.sh" \
    --root "${prepared}/portable-python-root" --goos linux --goarch "${goarch}" >/dev/null
  # One cgo-enabled container build serves every shard so native AOT Python loads against container glibc.
  mkdir -p "${prepared}/container" "${LYCAON_E2E_GO_CACHE_DIR}/mod" "${LYCAON_E2E_GO_CACHE_DIR}/build"
  docker run --rm \
    --user "$(id -u):$(id -g)" \
    -v "${ROOT}/lycaon:/workspace/lycaon:ro" \
    -v "${ROOT}/schemas:/workspace/schemas:ro" \
    -v "${ROOT}/third_party:/workspace/third_party:ro" \
    -v "${prepared}/container:/out" \
    -v "${LYCAON_E2E_GO_CACHE_DIR}/mod:/go/pkg/mod" \
    -v "${LYCAON_E2E_GO_CACHE_DIR}/build:/go-build-cache" \
    -w /workspace/lycaon \
    -e CGO_ENABLED=1 \
    -e GOCACHE=/go-build-cache \
    -e GOPROXY=https://proxy.golang.org,direct \
    -e HOME=/tmp \
    "${LYCAON_E2E_SIDECAR_IMAGE}" \
    go build \
      -ldflags "-X github.com/lycaon/lycaon/internal/scan/bundled.buildIdentityBase64=${LYCAON_E2E_OPENGREP_IDENTITY:-}" \
      -o /out/lycaon ./cmd/lycaon
}

stage_shard_engine() {
  cp -R "${LYCAON_E2E_PREPARED_DIR}/runtime" "${LYCAON_E2E_STATE_DIR}/runtime"
  cp -R "${LYCAON_E2E_PREPARED_DIR}/container" "${LYCAON_E2E_STATE_DIR}/container"
  if [[ -d "${LYCAON_E2E_PREPARED_DIR}/portable-python-root/portable-python" ]]; then
    mkdir -p "${LYCAON_E2E_STATE_DIR}/engine-root"
    cp -R "${LYCAON_E2E_PREPARED_DIR}/portable-python-root/portable-python" \
      "${LYCAON_E2E_STATE_DIR}/engine-root/portable-python"
  fi
  [[ -n "${LYCAON_E2E_OPENGREP_ARTIFACT_DIR:-}" ]] || return 0
  (cd "${ROOT}/lycaon" && env -u LYCAON_OPENGREP_CANDIDATE go run ./cmd/opengrep-artifact -mode stage \
    -target "${LYCAON_E2E_OPENGREP_TARGET}" -artifact-directory "${LYCAON_E2E_OPENGREP_ARTIFACT_DIR}" \
    -root "${LYCAON_E2E_STATE_DIR}/engine-root" >/dev/null)
}

# Each shard uses a separate stack, state, ports, and artifacts.
if [[ "${LYCAON_E2E_SHARD_CHILD:-0}" != "1" ]]; then
  shard_count="${LYCAON_E2E_SHARDS:-2}"
  if ! [[ "${shard_count}" =~ ^[1-9][0-9]*$ ]]; then
    echo "error: LYCAON_E2E_SHARDS must be a positive integer" >&2
    exit 1
  fi
  # A CI job runs one slice (k/M) of the suite; its local shards subdivide that slice.
  job_shard="${LYCAON_E2E_JOB_SHARD:-1/1}"
  job_index="${job_shard%%/*}"
  job_count="${job_shard#*/}"
  if ! [[ "${job_index}" =~ ^[1-9][0-9]*$ && "${job_count}" =~ ^[1-9][0-9]*$ ]] || ((job_index > job_count)); then
    echo "error: LYCAON_E2E_JOB_SHARD must be k/M with 1 <= k <= M" >&2
    exit 1
  fi
  total_shards=$((job_count * shard_count))
  if ((shard_count > 1 || job_count > 1)); then
    cd "${ROOT}/lycaon-den"
    if [[ "${LYCAON_E2E_PLAYWRIGHT_READY:-0}" != "1" ]] && ! bunx playwright install chromium webkit --with-deps; then
      echo "playwright install --with-deps failed; retrying without system deps" >&2
      bunx playwright install chromium webkit
    fi
    prepare_e2e_images
    rm -rf "${ROOT}/lycaon-den/test-results" "${ROOT}/lycaon-den/playwright-report"
    mkdir -p "${PW_ARTIFACT_ROOT}/e2e-state"
    prepared="$(mktemp -d "${PW_ARTIFACT_ROOT}/e2e-state/prepared.XXXXXX")"
    trap 'rm -rf "${prepared}"' EXIT
    prepare_engine "${prepared}"
    # Playwright's --shard splits by test count and sends every file with its own browser options
    # to the last shard; dealing files in turn spreads each family of slow specs across shards.
    deal_args=()
    # Main's nightly spec durations; every job of a run receives the same file, so the deals agree.
    if [[ -n "${LYCAON_E2E_SPEC_TIMINGS:-}" ]]; then
      printf '%s\n' "${LYCAON_E2E_SPEC_TIMINGS}" > "${prepared}/spec-timings.json"
      deal_args+=(--timings "${prepared}/spec-timings.json")
    fi
    list_args=()
    if [[ -n "${LYCAON_E2E_GREP:-}" ]]; then
      list_args+=(--grep "${LYCAON_E2E_GREP}")
    fi
    PLAYWRIGHT_E2E=web bunx playwright test --project=web ${list_args[@]+"${list_args[@]}"} "$@" --list --reporter=json \
      | python3 "${E2E_DIR}/deal-test-files.py" "${total_shards}" "${prepared}/test-lists" ${deal_args[@]+"${deal_args[@]}"}
    pids=()
    stop_shards() {
      if ((${#pids[@]} > 0)); then
        kill "${pids[@]}" 2>/dev/null || true
        wait "${pids[@]}" 2>/dev/null || true
      fi
    }
    exit_shards() {
      trap - INT TERM
      stop_shards
      exit 130
    }
    trap exit_shards INT TERM
    for ((shard = 1; shard <= shard_count; shard++)); do
      global_shard=$(( (job_index - 1) * shard_count + shard ))
      selection="${prepared}/test-lists/shard-${global_shard}.txt"
      [[ -s "${selection}" ]] || continue
      LYCAON_E2E_SHARD_CHILD=1 \
      LYCAON_E2E_SHARD_NAME="${global_shard}" \
      LYCAON_E2E_PLAYWRIGHT_READY=1 \
      LYCAON_E2E_OUTPUT_DIR="${ROOT}/lycaon-den/test-results/shard-${shard}" \
        bash "$0" "$@" --test-list "${prepared}/test-lists/shard-${global_shard}.txt" &
      pids+=("$!")
    done
    if ((${#pids[@]} == 0)); then
      echo "error: job shard ${job_shard} selects no E2E specs" >&2
      exit 1
    fi
    status=0
    for pid in "${pids[@]}"; do
      if ! wait "${pid}"; then
        status=1
      fi
    done
    trap - INT TERM
    exit "${status}"
  fi
fi

# shellcheck source=artifact-paths.sh
source "${ROOT}/scripts/artifact-paths.sh"

owned_state_dir=""
owned_socket_dir=""
owned_socket_token=""
owned_prepared=""
setup_cleanup() {
  if [[ "${LYCAON_E2E_CLEANUP_STATE:-1}" == "1" ]]; then
    if [[ -n "${owned_state_dir}" ]]; then
      chmod -R u+w "${owned_state_dir}" 2>/dev/null || true
      rm -rf "${owned_state_dir}"
    fi
    if [[ -n "${owned_socket_dir}" ]]; then
      python3 "${ROOT}/scripts/harness/socket_dir.py" remove "${owned_socket_dir}" "${owned_socket_token}"
    fi
  fi
}
trap setup_cleanup EXIT INT TERM

mkdir -p "${PW_ARTIFACT_ROOT}/e2e-state"
owned_state_dir="$(mktemp -d "${PW_ARTIFACT_ROOT}/e2e-state/run.XXXXXX")"
export LYCAON_E2E_STATE_DIR="${owned_state_dir}"
# Unix socket addresses are capped at 103 bytes; keep sockets in a short per-run
# directory that the sidecar container bind-mounts at the identical resolved path.
socket_info="$(python3 "${ROOT}/scripts/harness/socket_dir.py" create)"
IFS=$'\t' read -r owned_socket_dir owned_socket_token <<< "${socket_info}"
export LYCAON_E2E_SOCKET_DIR="${owned_socket_dir}"
export PLAYWRIGHT_E2E=web
# Match den:harness:test: browser tests can supply manual model completions.
export LYCAON_LLM_MANUAL="${LYCAON_LLM_MANUAL:-1}"
if [[ "${LYCAON_LLM_MANUAL}" == "1" ]]; then
  export LYCAON_LLM_MOCK=0
fi

FIXTURE_SRC="${ROOT}/lycaon/test/fixtures/e2e/minimal-go-project"
export LYCAON_E2E_PROJECT_DIR="${LYCAON_E2E_STATE_DIR}/minimal-go-project"
mkdir -p "${LYCAON_E2E_PROJECT_DIR}"
cp -R "${FIXTURE_SRC}/." "${LYCAON_E2E_PROJECT_DIR}/"
project_dir="$(cd "${LYCAON_E2E_PROJECT_DIR}" && pwd -P)"
export LYCAON_E2E_PROJECT_DIR="${project_dir}"
CONFIG_FIXTURE="${ROOT}/lycaon/test/fixtures/e2e/config"
export LYCAON_E2E_CONFIG_DIR="${LYCAON_E2E_STATE_DIR}/config"
mkdir -p "${LYCAON_E2E_CONFIG_DIR}"
cp "${CONFIG_FIXTURE}/providers.local.yaml" "${CONFIG_FIXTURE}/model-policy.yaml" "${LYCAON_E2E_CONFIG_DIR}/"

cleanup_done=0
cleanup() {
  local exit_code=$?
  if [[ "${cleanup_done}" == "1" ]]; then
    return
  fi
  cleanup_done=1
  local teardown_status=0
  bash "${E2E_DIR}/docker-stack-down.sh" || teardown_status=$?
  if [[ -n "${owned_prepared}" ]]; then
    rm -rf "${owned_prepared}"
  fi
  if [[ "${teardown_status}" == "0" && "${LYCAON_E2E_CLEANUP_STATE:-1}" == "1" && -n "${owned_state_dir}" ]]; then
    chmod -R u+w "${owned_state_dir}" 2>/dev/null || true
    rm -rf "${owned_state_dir}"
  fi
  if [[ "${LYCAON_E2E_CLEANUP_STATE:-1}" == "1" && -n "${owned_socket_dir}" ]]; then
    python3 "${ROOT}/scripts/harness/socket_dir.py" remove "${owned_socket_dir}" "${owned_socket_token}"
  fi
  if [[ "${LYCAON_E2E_KEEP_ARTIFACTS:-0}" != "1" ]]; then
    rm -rf "${LYCAON_E2E_OUTPUT_DIR:-${ROOT}/lycaon-den/test-results}"
    if [[ -z "${LYCAON_E2E_OUTPUT_DIR:-}" ]]; then
      rm -rf "${ROOT}/lycaon-den/playwright-report"
    fi
  fi
  if [[ "${exit_code}" == "0" && "${teardown_status}" != "0" ]]; then
    exit "${teardown_status}"
  fi
}
trap cleanup EXIT INT TERM

if [[ -z "${LYCAON_E2E_PREPARED_DIR:-}" ]]; then
  prepare_e2e_images
  owned_prepared="$(mktemp -d "${PW_ARTIFACT_ROOT}/e2e-state/prepared.XXXXXX")"
  prepare_engine "${owned_prepared}"
fi
stage_shard_engine

FILTER="${LYCAON_E2E_GREP:-}"
EXTRA=()
if [[ -n "${FILTER}" ]]; then
  EXTRA+=(--grep "${FILTER}")
fi
if [[ $# -gt 0 ]]; then
  EXTRA+=("$@")
fi

cd "${ROOT}/lycaon-den"

# Retry without system package setup.
if [[ "${LYCAON_E2E_PLAYWRIGHT_READY:-0}" != "1" ]]; then
  if ! bunx playwright install chromium webkit --with-deps; then
    echo "playwright install --with-deps failed; retrying without system deps" >&2
    bunx playwright install chromium webkit
  fi
fi

# shellcheck source=scripts/e2e/docker-stack-up.sh
source "${E2E_DIR}/docker-stack-up.sh"
project_payload="$(
  bun -e 'process.stdout.write(JSON.stringify({name: "Harness", roots: [{path: process.env.LYCAON_E2E_PROJECT_DIR}]}))'
)"
curl --fail --show-error --silent -X POST "${LYCAON_E2E_API_URL}/v1/projects" \
  -H "Authorization: Bearer ${LYCAON_E2E_TOKEN}" \
  -H "Content-Type: application/json" \
  --data-binary "${project_payload}" >/dev/null
export PLAYWRIGHT_REUSE_SERVER=1
export LYCAON_E2E_DOCKER_STACK=1
echo "e2e-den (web/docker): project=${LYCAON_E2E_DOCKER_PROJECT} base=${LYCAON_E2E_BASE_URL} state=${LYCAON_E2E_STATE_DIR} sockets=${LYCAON_E2E_SOCKET_DIR}" >&2

export PLAYWRIGHT_E2E=web
# The JSON report measures each spec for the nightly durations that deal later runs.
report="${LYCAON_E2E_STATE_DIR}/playwright-report.json"
status=0
PLAYWRIGHT_JSON_OUTPUT_FILE="${report}" bunx playwright test --project=web --reporter=list,json ${EXTRA[@]+"${EXTRA[@]}"} \
  || status=$?
if [[ -s "${report}" ]]; then
  PYTHONPATH="${ROOT}/scripts" python3 -m ci_policy.timings specs "${report}" \
    "${PW_ARTIFACT_ROOT}/ci/e2e-specs-${LYCAON_E2E_SHARD_NAME:-1}.json" \
    || echo "warning: spec durations were not recorded" >&2
fi
exit "${status}"
