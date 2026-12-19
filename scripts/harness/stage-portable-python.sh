#!/usr/bin/env bash
# Stage the bundled Portable Python runtime (engine + image) into an engine root.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
exec bash "${ROOT}/scripts/portable-python/stage-bundled.sh" "$@" >/dev/null
