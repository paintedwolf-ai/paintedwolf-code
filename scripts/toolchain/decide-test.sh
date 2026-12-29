#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
source "${ROOT}/scripts/toolchain/decide-environment.sh"
FEATURES="$(bash "${ROOT}/scripts/decide-features.sh")"
ARGS=(--locked --all-targets --manifest-path "${ROOT}/lycaon/internal/decide/native/Cargo.toml")
if [[ -n "${FEATURES}" ]]; then
  ARGS+=(--features "${FEATURES}")
fi
exec cargo test "${ARGS[@]}" "$@"
