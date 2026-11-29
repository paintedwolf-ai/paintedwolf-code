#!/usr/bin/env bash
# Builds bialy for this host with the features decide-features.sh picks. An mlx build
# also leaves mlx.metallib beside the binary.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=toolchain/decide-environment.sh
source "${ROOT}/scripts/toolchain/decide-environment.sh"
CRATE="${ROOT}/lycaon/internal/decide/native"
OUT="${1:-${PW_BUILD_DIR}/bialy}"
PREPARED="${2:-}"
case "$PREPARED" in
  ""|--prepared-decide=publish|--prepared-decide=consume) ;;
  *) echo "error: invalid prepared decision sidecar mode: $PREPARED" >&2; exit 2 ;;
esac

if ! command -v cargo >/dev/null 2>&1; then
  echo "error: cargo required — install rustup from https://rustup.rs; rust-toolchain.toml selects the version" >&2
  exit 1
fi

FEATURES="$(bash "${ROOT}/scripts/decide-features.sh")"
# Hold publication until the compiled binary has been staged.
# shellcheck source=digest-run-lock.sh
source "${ROOT}/scripts/digest-run-lock.sh"
mkdir -p "${PW_COMPILER_CACHE_DIR}"
digest_acquire_lock "${PW_COMPILER_CACHE_DIR}/decide-build.lockdir" 900
trap digest_release_lock EXIT
ARGS=(--locked --release --manifest-path "${CRATE}/Cargo.toml" --bin bialy)
if [[ -n "${FEATURES}" ]]; then
  ARGS+=(--features "${FEATURES}")
fi
HELPER="${ROOT}/scripts/ci_policy/decide_sidecar.py"
KEY=""
if [[ -n "$PREPARED" && "${PW_PREPARED_DECIDE_DIR:-}" == /* ]]; then
  KEY="$(python3 "$HELPER" key "$ROOT" "$FEATURES")" || KEY=""
fi
ASSETS="${PW_PREPARED_DECIDE_DIR:-}/${KEY}"
BINARY="${CARGO_TARGET_DIR}/release/bialy"
METAL="${MLX_RS_METAL_PATH}/mlx.metallib"
if [[ "$PREPARED" == --prepared-decide=consume && -n "$KEY" ]] &&
    python3 "$HELPER" check "$ASSETS" "$KEY" "$FEATURES"; then
  echo "build-decide — staged prepared verification sidecar (features: ${FEATURES:-none})" >&2
  BINARY="$ASSETS/bialy"
  METAL="$ASSETS/mlx.metallib"
else
  echo "build-decide — cargo build (features: ${FEATURES:-none}) → ${OUT}" >&2
  cargo build "${ARGS[@]}"
fi
mkdir -p "$(dirname "${OUT}")"
# A new inode: overwriting a signed Mach-O in place leaves the kernel's cached signature stale.
STAGED="$(mktemp "$(dirname "${OUT}")/.bialy.XXXXXX")"
cp "$BINARY" "${STAGED}"
chmod +x "${STAGED}"
mv -f "${STAGED}" "${OUT}"
if [[ ",${FEATURES}," == *",mlx,"* ]]; then
  if [[ ! -f "$METAL" ]]; then
    echo "error: $METAL missing after an mlx build" >&2
    exit 1
  fi
  cp "$METAL" "$(dirname "${OUT}")/mlx.metallib"
fi

if [[ "$PREPARED" == --prepared-decide=publish && -n "$KEY" ]]; then
  if ! python3 "$HELPER" publish "$ROOT" "$ASSETS" "$KEY" "$FEATURES" "$BINARY" "$METAL"; then
    echo "build-decide — prepared verification sidecar was not published" >&2
  fi
fi
