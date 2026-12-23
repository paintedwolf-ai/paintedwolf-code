#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=artifact-paths.sh
source "${ROOT}/scripts/artifact-paths.sh"

GO_DIR="${ROOT}/lycaon"
export GOTOOLCHAIN="go$(grep '^go ' "${GO_DIR}/go.mod" | awk '{print $2}')"
TASKFILE="${ROOT}/Taskfile.yml"
TASK_VERSION="v3.55.0"
TASK_BIN="$(python3 "${ROOT}/scripts/analysis_tools.py" path task)"
# Assignment preserves a failed toolchain lookup's exit status.
GOPATH_BIN="$(go env GOPATH)/bin"
export PATH="$(dirname "${TASK_BIN}"):${GOPATH_BIN}:${PATH}"

if [[ ! -f "${TASKFILE}" ]]; then
  echo "error: Taskfile not found: ${TASKFILE}" >&2
  exit 1
fi

if [[ ! -x "${TASK_BIN}" ]]; then
  python3 "${ROOT}/scripts/analysis_tools.py" ensure task >&2
fi

exec python3 "${ROOT}/scripts/test-execution.py" task -- "${TASK_BIN}" "${ROOT}" "$@"
