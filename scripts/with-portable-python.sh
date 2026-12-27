#!/usr/bin/env bash
# Provision and verify the pinned Portable Python image and native engine for Go test stages.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if ! python3 "$ROOT/scripts/test-execution.py" holding; then
  exec python3 "$ROOT/scripts/test-execution.py" run --name "with-portable-python" -- bash "$0" "$@"
fi
[[ "${1:-}" == "--" ]] && shift
[[ $# -gt 0 ]] || { echo "usage: with-portable-python.sh -- command [args...]" >&2; exit 2; }

MANIFEST="${PW_PORTABLE_PYTHON_ENGINE_MANIFEST:-${ROOT}/lycaon/config/runtime/portable-python/bundled-manifest.yaml}"
if [[ ! -f "${MANIFEST}" ]]; then
  echo "with-portable-python: missing bundled manifest: ${MANIFEST}" >&2
  exit 1
fi

verify_bundle_root() {
  local target_root="$1"
  go -C "${ROOT}/lycaon" run ./cmd/portable-python-artifact \
    -mode verify-bundle -manifest "${MANIFEST}" -root "${target_root}" >/dev/null
}

# If the caller or CI already supplied runtime paths, verify them and never fall back silently.
if [[ -n "${PW_PORTABLE_PYTHON_IMAGE_DIR:-}" || -n "${PW_PORTABLE_PYTHON_ENGINE_DIR:-}" ]]; then
  if [[ -z "${PW_PORTABLE_PYTHON_IMAGE_DIR:-}" || -z "${PW_PORTABLE_PYTHON_ENGINE_DIR:-}" ]]; then
    echo "with-portable-python: both PW_PORTABLE_PYTHON_IMAGE_DIR and PW_PORTABLE_PYTHON_ENGINE_DIR must be set when supplying a staged runtime" >&2
    exit 1
  fi
  if [[ ! -d "${PW_PORTABLE_PYTHON_IMAGE_DIR}" || ! -d "${PW_PORTABLE_PYTHON_ENGINE_DIR}" ]]; then
    echo "with-portable-python: supplied Portable Python runtime directory does not exist (image=${PW_PORTABLE_PYTHON_IMAGE_DIR}, engine=${PW_PORTABLE_PYTHON_ENGINE_DIR})" >&2
    exit 1
  fi
  IMG_PARENT="$(dirname "${PW_PORTABLE_PYTHON_IMAGE_DIR}")"
  ENG_PARENT="$(dirname "${PW_PORTABLE_PYTHON_ENGINE_DIR}")"
  if [[ "${IMG_PARENT}" == "${ENG_PARENT}" && "$(basename "${IMG_PARENT}")" == "portable-python" ]]; then
    SUPPLIED_ROOT="$(dirname "${IMG_PARENT}")"
    if ! verify_bundle_root "${SUPPLIED_ROOT}"; then
      echo "with-portable-python: supplied Portable Python bundle at ${SUPPLIED_ROOT} failed verification against ${MANIFEST}" >&2
      exit 1
    fi
  fi
  exec "$@"
fi

# shellcheck source=artifact-paths.sh
source "${ROOT}/scripts/artifact-paths.sh"

MANIFEST_HASH="$(python3 -c 'import hashlib, pathlib, sys; print(hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes()).hexdigest()[:16])' "${MANIFEST}")"
STAGE_ROOT="${PW_PORTABLE_PYTHON_STAGE_ROOT:-${PW_BUILD_DIR}/portable-python-bundle/${MANIFEST_HASH}}"
mkdir -p "$(dirname "${STAGE_ROOT}")"

LOCK_DIR="${STAGE_ROOT}.lockdir"
LOCK_HELD=0
release_lock() {
  if [[ "${LOCK_HELD}" == "1" ]]; then
    rm -rf "${LOCK_DIR}"
    LOCK_HELD=0
  fi
}
trap release_lock EXIT

WAIT_TICKS=0
MAX_WAIT_SECONDS="${PW_PORTABLE_PYTHON_LOCK_TIMEOUT:-300}"
MAX_TICKS=$((MAX_WAIT_SECONDS * 5))
while ! mkdir "${LOCK_DIR}" 2>/dev/null; do
  if [[ -f "${LOCK_DIR}/pid" ]]; then
    LOCK_PID="$(cat "${LOCK_DIR}/pid" 2>/dev/null || true)"
    if [[ -n "${LOCK_PID}" ]] && ! kill -0 "${LOCK_PID}" 2>/dev/null; then
      rm -rf "${LOCK_DIR}" 2>/dev/null || true
      continue
    fi
  fi
  if [[ "${WAIT_TICKS}" -ge "${MAX_TICKS}" ]]; then
    echo "with-portable-python: timed out waiting for staging lock ${LOCK_DIR}" >&2
    exit 1
  fi
  sleep 0.2
  WAIT_TICKS=$((WAIT_TICKS + 1))
done
LOCK_HELD=1
printf '%s\n' "$$" > "${LOCK_DIR}/pid"

if ! verify_bundle_root "${STAGE_ROOT}" 2>/dev/null; then
  bash "${ROOT}/scripts/portable-python/stage-bundled.sh" --root "${STAGE_ROOT}" --manifest "${MANIFEST}" >&2
  if ! verify_bundle_root "${STAGE_ROOT}"; then
    echo "with-portable-python: staged Portable Python bundle at ${STAGE_ROOT} failed verification against ${MANIFEST}" >&2
    exit 1
  fi
fi

release_lock
trap - EXIT

export PW_PORTABLE_PYTHON_IMAGE_DIR="${STAGE_ROOT}/portable-python/image"
export PW_PORTABLE_PYTHON_ENGINE_DIR="${STAGE_ROOT}/portable-python/engine"
exec "$@"
