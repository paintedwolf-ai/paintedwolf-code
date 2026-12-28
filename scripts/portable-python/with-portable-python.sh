#!/usr/bin/env bash
# Provision and verify the pinned Portable Python image and native engine for Go test stages.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
if ! python3 "$ROOT/scripts/test-execution.py" holding; then
  exec python3 "$ROOT/scripts/test-execution.py" run --name "with-portable-python" -- bash "$0" "$@"
fi
exec python3 "$ROOT/scripts/portable-python/with_portable_python.py" "$@"
