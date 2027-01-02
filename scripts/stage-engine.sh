#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GO_DIR="${ROOT}/lycaon"
TAURI_DIR="${ROOT}/lycaon-den/src-tauri"
BINARIES_DIR="${TAURI_DIR}/binaries"
ENGINE_ROOT="${TAURI_DIR}/engine-root"
SIDECAR_NAME="pw"
LOGS_NAME="pw-logs"
VAULT_IDENTITY_NAME="pw-vault-identity"
DECIDE_NAME="bialy"
DOCUMENT_CORE_NAME="pw-document-core"
DESKTOP_SETTINGS_NAME="pw-desktop-settings"

# OCR staging can qualify pinned resources without rebuilding unrelated engines.
if [[ "${1:-}" == --minimal && "${2:-}" == --ocr-only ]]; then
  shift 2
  exec bash "${ROOT}/scripts/ocrengine-fetch.sh" "$@"
elif [[ "${1:-}" == --ocr-only ]]; then
  shift
  exec bash "${ROOT}/scripts/ocrengine-fetch.sh" "$@"
fi

LOCAL_MODEL=""
MODE="full"
RELEASE_BUILD=0
PREPARED_DECIDE=""
for arg in "$@"; do
  case "${arg}" in
    --minimal) MODE="minimal" ;;
    --release) RELEASE_BUILD=1 ;;
    --prepared-decide=publish|--prepared-decide=consume) PREPARED_DECIDE="$arg" ;;
    --with-local-model=e4b|--with-local-model=12b|--with-local-model=26b) LOCAL_MODEL="${arg#*=}" ;;
    *)
      echo "usage: stage-engine.sh [--minimal] [--release] [--with-local-model=e4b|12b|26b]" >&2
      echo "error: unknown argument ${arg}" >&2
      exit 2
      ;;
  esac
done

if [[ -n "$PREPARED_DECIDE" && ( "${MODE}" != "minimal" || "${RELEASE_BUILD}" == "1" ) ]]; then
  echo "error: prepared decision sidecars are only for native verification" >&2
  exit 2
fi

if [[ "${RELEASE_BUILD}" == "1" && -n "${LYCAON_OPENGREP_CANDIDATE:-}" ]]; then
  echo "error: local Opengrep candidates cannot be used in release packaging" >&2
  exit 2
fi

if ! command -v go >/dev/null 2>&1; then
  echo "error: go required — see lycaon/go.mod" >&2
  exit 1
fi
if ! command -v rustc >/dev/null 2>&1; then
  echo "error: rustc required (external binaries are named per host triple) — install Rust from https://rustup.rs" >&2
  exit 1
fi

TARGET="$(rustc --print host-tuple)"
HOST_KIND=""
EXE_SUFFIX=""
case "${TARGET}" in
  *-apple-darwin) HOST_KIND="darwin" ;;
  *-unknown-linux-gnu) HOST_KIND="linux" ;;
  *-pc-windows-msvc) HOST_KIND="windows"; EXE_SUFFIX=".exe" ;;
  *) echo "error: unsupported desktop target ${TARGET}" >&2; exit 1 ;;
esac
SIDECAR_BIN="${BINARIES_DIR}/${SIDECAR_NAME}-${TARGET}${EXE_SUFFIX}"
LOGS_BIN="${BINARIES_DIR}/${LOGS_NAME}-${TARGET}${EXE_SUFFIX}"
VAULT_IDENTITY_BIN="${BINARIES_DIR}/${VAULT_IDENTITY_NAME}-${TARGET}${EXE_SUFFIX}"
LAUNCH_BIN="${BINARIES_DIR}/pw-launch-${TARGET}${EXE_SUFFIX}"
LAUNCH_ENTRY_BIN="${BINARIES_DIR}/pw-launch-entry-${TARGET}${EXE_SUFFIX}"
MOUNT_TRANSITION_BIN="${BINARIES_DIR}/pw-mount-intake-transition-${TARGET}${EXE_SUFFIX}"
GENERATIONS_BIN="${BINARIES_DIR}/pw-generations-${TARGET}${EXE_SUFFIX}"
DECIDE_BIN="${BINARIES_DIR}/${DECIDE_NAME}-${TARGET}${EXE_SUFFIX}"
DOCUMENT_CORE_BIN="${BINARIES_DIR}/${DOCUMENT_CORE_NAME}-${TARGET}${EXE_SUFFIX}"

OPENGREP_ARTIFACT="$(bash "${ROOT}/scripts/resolve-opengrep.sh" --artifact-dir-only)"
OPENGREP_IDENTITY="$(cd "${GO_DIR}" && env -u LYCAON_OPENGREP_CANDIDATE go run ./cmd/opengrep-artifact -mode identity -artifact-directory "${OPENGREP_ARTIFACT}")"

mkdir -p "${BINARIES_DIR}"
if [[ "${MODE}" == "full" ]]; then
  rm -rf "${ENGINE_ROOT}"
fi
mkdir -p "${ENGINE_ROOT}"

rm -rf "${ENGINE_ROOT}/schemas"
mkdir -p "${ENGINE_ROOT}/schemas"
cp -R "${ROOT}/schemas/." "${ENGINE_ROOT}/schemas/"

bash "${ROOT}/scripts/stage-bundled-opengrep.sh" "${ENGINE_ROOT}" "${TARGET}" "${OPENGREP_ARTIFACT}"
bash "${ROOT}/scripts/portable-python/stage-bundled.sh" --root "${ENGINE_ROOT}" --target "${TARGET}" --require-engine --require-image
if [[ "${MODE}" == "full" ]]; then
  bash "${ROOT}/scripts/gitengine-fetch.sh"
  if [[ "${HOST_KIND}" == "linux" ]]; then
    bash "${ROOT}/scripts/ocrengine-fetch.sh"
  fi
fi

VERSION_FILE="${ROOT}/VERSION"
if [[ ! -f "${VERSION_FILE}" ]]; then
  echo "error: missing ${VERSION_FILE}" >&2
  exit 1
fi
APP_VERSION="$(tr -d '[:space:]' < "${VERSION_FILE}")"

if [[ "${HOST_KIND}" == "darwin" ]]; then
  # Both native binaries share one deployment floor.
  MACOS_FLOOR_FILE="${GO_DIR}/internal/platformfloor/macos_floor.txt"
  if [[ ! -f "${MACOS_FLOOR_FILE}" ]]; then
    echo "error: missing ${MACOS_FLOOR_FILE}" >&2
    exit 1
  fi
  export MACOSX_DEPLOYMENT_TARGET="$(tr -d '[:space:]' < "${MACOS_FLOOR_FILE}")"
  # Native linking records the deployment floor in the sidecar binary.
  export CGO_ENABLED=1
fi
if [[ "${HOST_KIND}" == "linux" ]]; then
  case "${TARGET}" in
    x86_64-*) MOUNT_ARCH=amd64 ;;
    aarch64-*) MOUNT_ARCH=arm64 ;;
    *) echo "error: unsupported Linux intake transition architecture ${TARGET}" >&2; exit 1 ;;
  esac
  (cd "${ROOT}" && python3 -m scripts.linux_release.mount_intake \
    --output "${MOUNT_TRANSITION_BIN}" --architecture "${MOUNT_ARCH}")
  # A static engine gives no dynamic loader a way into the process that
  # holds the decrypted vault; the manifest verifier hashes one file.
  export CGO_ENABLED=0
fi

# assert_static fails when a Linux executable asks for a program interpreter.
assert_static() {
  local bin="$1" headers
  if [[ "${HOST_KIND}" != "linux" ]]; then
    return 0
  fi
  if ! command -v readelf >/dev/null 2>&1; then
    echo "error: readelf required to verify that ${bin} is statically linked" >&2
    exit 1
  fi
  if ! headers="$(readelf -l "${bin}")"; then
    echo "error: readelf failed to inspect ${bin}" >&2
    exit 1
  fi
  if printf '%s\n' "${headers}" | grep -q 'INTERP\|Requesting program interpreter'; then
    echo "error: ${bin} is dynamically linked; the Linux engine must be static" >&2
    exit 1
  fi
}

VERSION_PKG="github.com/lycaon/lycaon/internal/version"
PYTHON_ENGINE_IDENTITY="$(cd "${GO_DIR}" && go run ./cmd/portable-python-artifact -mode identity -target "${TARGET}")"
if [[ -z "${PYTHON_ENGINE_IDENTITY}" ]]; then
  echo "error: Portable Python produced no build identity for ${TARGET}" >&2
  exit 1
fi
# Verify before building/packaging/signing that the exact ldflags build identity
# matches the staged portable-python bundle (including per-platform engine_tag
# and source_commit provenance).
(cd "${GO_DIR}" && go run ./cmd/portable-python-artifact -mode verify-bundle -root "${ENGINE_ROOT}" -target "${TARGET}" -build-identity "${PYTHON_ENGINE_IDENTITY}" >/dev/null)
LDFLAGS="-s -w -X ${VERSION_PKG}.Version=${APP_VERSION} -X github.com/lycaon/lycaon/internal/scan/bundled.buildIdentityBase64=${OPENGREP_IDENTITY}"
LDFLAGS+=" -X github.com/lycaon/lycaon/internal/pythonruntime.engineBuildIdentityBase64=${PYTHON_ENGINE_IDENTITY}"

echo "stage-engine — building Go sidecar + logs sibling for ${TARGET} (version ${APP_VERSION}, mode ${MODE})" >&2
(
  cd "${GO_DIR}"
  # Path trimming removes build-machine paths from packaged executables.
  BUILD_ARGS=(-trimpath -ldflags="${LDFLAGS}")
  if [[ "${RELEASE_BUILD}" == "1" ]]; then
    BUILD_ARGS+=(-tags=paintedwolf_release)
  fi
  # Both macOS arm64 and Linux amd64 ship the packaged native Portable Python
  # AOT engine (loaded via dlopen after SHA-256 + ABI handshake verification).
  CGO_ENABLED=1 go build "${BUILD_ARGS[@]}" -o "${SIDECAR_BIN}" ./cmd/lycaon
  go build "${BUILD_ARGS[@]}" -o "${LOGS_BIN}" ./cmd/pw-logs
  if [[ "${HOST_KIND}" == "linux" ]]; then
    go build "${BUILD_ARGS[@]}" -o "${VAULT_IDENTITY_BIN}" ./cmd/pw-vault-identity
    # The protected launch: setuid bootstrap, in-namespace entry and the
    # maintainer scripts' generation owner (docs/security.md).
    go build "${BUILD_ARGS[@]}" -o "${LAUNCH_BIN}" ./cmd/pw-launch
    go build "${BUILD_ARGS[@]}" -o "${LAUNCH_ENTRY_BIN}" ./cmd/pw-launch-entry
    go build "${BUILD_ARGS[@]}" -o "${GENERATIONS_BIN}" ./cmd/pw-generations
  fi
)
chmod +x "${SIDECAR_BIN}" "${LOGS_BIN}"
assert_static "${LOGS_BIN}"
if [[ "${HOST_KIND}" == "linux" ]]; then
  chmod +x "${VAULT_IDENTITY_BIN}" "${LAUNCH_BIN}" "${LAUNCH_ENTRY_BIN}" "${GENERATIONS_BIN}"
  for bin in "${VAULT_IDENTITY_BIN}" "${LAUNCH_BIN}" "${LAUNCH_ENTRY_BIN}" "${MOUNT_TRANSITION_BIN}" "${GENERATIONS_BIN}"; do
    assert_static "${bin}"
  done
fi

if [[ "${HOST_KIND}" == "linux" ]]; then
  echo "stage-engine — building the desktop settings observer for ${TARGET}" >&2
  (
    cd "${TAURI_DIR}"
    cargo build --locked --release --target "${TARGET}" --target-dir "${TAURI_DIR}/target" \
      -p desktop-settings-observer --bin pw-desktop-settings
  )
  install -m 0755 "${TAURI_DIR}/target/${TARGET}/release/${DESKTOP_SETTINGS_NAME}" \
    "${BINARIES_DIR}/${DESKTOP_SETTINGS_NAME}-${TARGET}"
fi

echo "stage-engine — building the document core for ${TARGET}" >&2
bash "${ROOT}/scripts/build-document-core.sh" --output "${DOCUMENT_CORE_BIN}" >/dev/null

echo "stage-engine — building the decision engine for ${TARGET}" >&2
bash "${ROOT}/scripts/build-decide.sh" "${DECIDE_BIN}" ${PREPARED_DECIDE:+"$PREPARED_DECIDE"}
bash "${ROOT}/scripts/stage-decide-heads.sh" "${ENGINE_ROOT}"
# Cached downloads are private to the build user; an installed app may run as another.
chmod -R u+rwX,go+rX "${ENGINE_ROOT}/decide/heads"
# MLX's kernels ship as a resource the host hands to the engine (--metallib).
rm -f "${ENGINE_ROOT}/decide/mlx.metallib"
if [[ -f "$(dirname "${DECIDE_BIN}")/mlx.metallib" ]]; then
  cp "$(dirname "${DECIDE_BIN}")/mlx.metallib" "${ENGINE_ROOT}/decide/mlx.metallib"
fi

if [[ "${HOST_KIND}" == "darwin" || "${HOST_KIND}" == "linux" ]]; then
  GENERATION_ARGS=(--output "${BINARIES_DIR}/nativegen-${TARGET}" --resources "${ENGINE_ROOT}/generation")
  if [[ -n "${LOCAL_MODEL}" ]]; then
    GENERATION_ARGS+=(--with-local-model "${LOCAL_MODEL}")
  fi
  bash "${ROOT}/scripts/generation/run.sh" stage "${GENERATION_ARGS[@]}"
fi

# A release signs the host in den:bundle's package phase, after the unsigned compile.
if [[ "${HOST_KIND}" == "darwin" && "${RELEASE_BUILD}" != "1" ]]; then
  python3 "${ROOT}/scripts/stage-macos-host.py" --binary "${SIDECAR_BIN}" --output "${TAURI_DIR}/host-bundle" \
    --version "${APP_VERSION}"
fi

if [[ "${MODE}" == "full" ]]; then
  # Release builds ignore LYCAON_DEV and resolve ~/.config/paintedwolf under
  # HOME; route staging downloads through the development cache so building an
  # engine never creates or mutates a release install profile.
  STAGE_HOME="$(mktemp -d "${TMPDIR:-/tmp}/pw-stage-home.XXXXXX")"
  trap 'rm -rf "${STAGE_HOME}"' EXIT
  DEV_CONFIG_DIR="${HOME:-${USERPROFILE:-}}/.config/paintedwolf-dev"
  mkdir -p "${DEV_CONFIG_DIR}" "${STAGE_HOME}/.config"
  if ! ln -s "${DEV_CONFIG_DIR}" "${STAGE_HOME}/.config/paintedwolf" 2>/dev/null; then
    mkdir -p "${STAGE_HOME}/.config/paintedwolf"
  fi
  echo "stage-engine — provisioning chrome-headless-shell into engine-root/browser" >&2
  BROWSER_OUT="$(HOME="${STAGE_HOME}" USERPROFILE="${STAGE_HOME}" "${SIDECAR_BIN}" browser ensure)"
  BROWSER_PATH="$(printf '%s\n' "${BROWSER_OUT}" | sed -n 's/^browser ready .* path=//p')"
  if [[ "${HOST_KIND}" == "windows" ]] && command -v cygpath >/dev/null 2>&1; then
    BROWSER_PATH="$(cygpath -u "${BROWSER_PATH}")"
  fi
  if [[ -z "${BROWSER_PATH}" || ! -x "${BROWSER_PATH}" ]]; then
    echo "error: browser ensure failed: ${BROWSER_OUT}" >&2
    exit 1
  fi
  BROWSER_DIR="$(dirname "${BROWSER_PATH}")"
  rm -rf "${ENGINE_ROOT}/browser"
  mkdir -p "${ENGINE_ROOT}/browser"
  cp -R "${BROWSER_DIR}/." "${ENGINE_ROOT}/browser/"
  rm -f "${ENGINE_ROOT}/browser/.complete"
  chmod +x "${ENGINE_ROOT}/browser/$(basename "${BROWSER_PATH}")"

  # The host reads the completion marker, so it ships with the checkpoint.
  echo "stage-engine — provisioning the decision checkpoint into engine-root/decide/models" >&2
  MODEL_OUT="$(HOME="${STAGE_HOME}" USERPROFILE="${STAGE_HOME}" "${SIDECAR_BIN}" decide ensure)"
  MODEL_PATH="$(printf '%s\n' "${MODEL_OUT}" | sed -n 's/^decision model ready .* path=//p')"
  if [[ "${HOST_KIND}" == "windows" ]] && command -v cygpath >/dev/null 2>&1; then
    MODEL_PATH="$(cygpath -u "${MODEL_PATH}")"
  fi
  if [[ -z "${MODEL_PATH}" || ! -f "${MODEL_PATH}/.complete" ]]; then
    echo "error: decide ensure failed: ${MODEL_OUT}" >&2
    exit 1
  fi
  rm -rf "${ENGINE_ROOT}/decide/models"
  mkdir -p "${ENGINE_ROOT}/decide/models"
  cp -cR "${MODEL_PATH}" "${ENGINE_ROOT}/decide/models/" 2>/dev/null ||
    cp -R "${MODEL_PATH}" "${ENGINE_ROOT}/decide/models/"
  chmod -R u+rwX,go+rX "${ENGINE_ROOT}/decide/models"
fi

echo "stage-engine — staged ${SIDECAR_BIN#${ROOT}/}, ${LOGS_BIN#${ROOT}/}, ${DOCUMENT_CORE_BIN#${ROOT}/}, ${DECIDE_BIN#${ROOT}/}, and ${ENGINE_ROOT#${ROOT}/} (${MODE})" >&2
