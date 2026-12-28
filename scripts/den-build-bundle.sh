#!/usr/bin/env bash
set -euo pipefail

# macOS splits into an unsigned compile and a signing package phase; the
# archive carries the compiled tree from one to the other.
PACKAGE_ARGS=()
PHASE="all"
ARCHIVE=""
UNSIGNED=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --pacman) PACKAGE_ARGS+=(--pacman); shift ;;
    --pacman-container) PACKAGE_ARGS+=(--pacman-container); shift ;;
    --phase) PHASE="${2:-}"; shift 2 ;;
    --archive) ARCHIVE="${2:-}"; shift 2 ;;
    --unsigned) UNSIGNED=1; shift ;;
    *) echo "error: unsupported bundle argument $1" >&2; exit 2 ;;
  esac
done
if (( ${#PACKAGE_ARGS[@]} > 0 )) && [[ "$(uname -s)" != "Linux" ]]; then
  echo "error: --pacman requires a native Linux build host" >&2
  exit 2
fi
case "${PHASE}" in
  all) [[ -z "${ARCHIVE}" ]] || { echo "error: --archive requires --phase" >&2; exit 2; } ;;
  compile|package)
    [[ "$(uname -s)" == Darwin && "${ARCHIVE}" == /* ]] || {
      echo "error: --phase compile|package requires macOS and an absolute --archive" >&2
      exit 2
    }
    ;;
  *) echo "error: --phase must be compile or package" >&2; exit 2 ;;
esac

if [[ -n "${LYCAON_OPENGREP_CANDIDATE:-}" ]]; then
  echo "error: local Opengrep candidates cannot be used in release packaging" >&2
  exit 2
fi

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=toolchain/rust-path-remap.sh
source "${ROOT}/scripts/toolchain/rust-path-remap.sh"
rust_path_remap "${ROOT}"
GO_DIR="${ROOT}/lycaon"
DEN_DIR="${ROOT}/lycaon-den"
TAURI_DIR="${DEN_DIR}/src-tauri"
BINARIES_DIR="${TAURI_DIR}/binaries"
ENGINE_ROOT="${TAURI_DIR}/engine-root"
SIDECAR_NAME="pw"

if ! command -v bun >/dev/null 2>&1; then
  echo "error: bun required — https://bun.sh" >&2
  exit 1
fi
if ! command -v go >/dev/null 2>&1; then
  echo "error: go required — see lycaon/go.mod" >&2
  exit 1
fi
if ! command -v cargo >/dev/null 2>&1; then
  echo "error: cargo required for Tauri — install Rust from https://rustup.rs" >&2
  exit 1
fi

TARGET="$(rustc --print host-tuple)"
eval "$(python3 "${ROOT}/scripts/release-metadata.py" --root "${ROOT}" --format shell)"
HOST_KIND=""
EXE_SUFFIX=""
case "${TARGET}" in
  *-apple-darwin) HOST_KIND="darwin" ;;
  *-unknown-linux-gnu) HOST_KIND="linux" ;;
  *-pc-windows-msvc) HOST_KIND="windows"; EXE_SUFFIX=".exe" ;;
  *) echo "error: unsupported desktop target ${TARGET}" >&2; exit 1 ;;
esac
# A signed macOS bundle needs its Developer ID before anything builds; the compile
# phase signs nothing and --unsigned (the release rehearsal) signs ad hoc.
SIGNING_IDENTITY="-"
if [[ "${HOST_KIND}" == darwin && "${PHASE}" != compile && "${UNSIGNED}" == 0 ]]; then
  [[ -n "${APPLE_SIGNING_IDENTITY:-}" && -n "${APPLE_ENGINE_PROVISIONING_PROFILE:-}" ]] || {
    echo "error: a signed macOS bundle needs APPLE_SIGNING_IDENTITY and APPLE_ENGINE_PROVISIONING_PROFILE" >&2
    exit 2
  }
  SIGNING_IDENTITY="${APPLE_SIGNING_IDENTITY}"
fi
SIDECAR_BIN="${BINARIES_DIR}/${SIDECAR_NAME}-${TARGET}${EXE_SUFFIX}"
LOG_VIEWER_BIN="${BINARIES_DIR}/pw-logs-${TARGET}${EXE_SUFFIX}"
DECIDE_BIN="${BINARIES_DIR}/bialy-${TARGET}${EXE_SUFFIX}"
DOCUMENT_CORE_BIN="${BINARIES_DIR}/pw-document-core-${TARGET}${EXE_SUFFIX}"

APP_BINARY="${TAURI_DIR}/target/${TARGET}/release/painted-wolf-code"
COMPILED=(THIRD-PARTY-NOTICES.md lycaon-den/src-tauri/THIRD-PARTY-NOTICES.md lycaon-den/src-tauri/binaries
  lycaon-den/src-tauri/engine-root "${APP_BINARY#"${ROOT}/"}")
BUILD_CONFIG=(--config "$(python3 "${ROOT}/scripts/update_keys.py")")

bash "${ROOT}/scripts/sync-den-versions.sh"

if [[ "${PHASE}" == package ]]; then
  tar -xf "${ARCHIVE}" -C "${ROOT}"
  [[ -x "${APP_BINARY}" && -x "${SIDECAR_BIN}" ]] || { echo "error: ${ARCHIVE} holds no compiled application" >&2; exit 1; }
else
  bash "${ROOT}/scripts/stage-engine.sh" --release
  BUNDLED_OPENGREP="$(bash "${ROOT}/scripts/stage-bundled-opengrep.sh" --verify "${ENGINE_ROOT}" "${TARGET}" "${SIDECAR_BIN}")"
  # The unsigned preparation jobs already own the scheduler lease and the
  # native payload. Never run a qualification server during signing.
  case "${GITHUB_ACTIONS:-}:${GITHUB_JOB:-}:${HOST_KIND}:${PHASE}" in
    true:linux-packages:linux:all|true:macos-app:darwin:compile)
      SMOKE_TMPDIR="${TMPDIR:-/tmp}"
      if [[ "${HOST_KIND}" == "linux" ]]; then
        if [[ -z "${PW_INSTALLED_SMOKE_TMPDIR:-}" || ! -d "${PW_INSTALLED_SMOKE_TMPDIR}" ]]; then
          echo "error: PW_INSTALLED_SMOKE_TMPDIR must name an existing private directory on Linux CI" >&2
          exit 1
        fi
        SMOKE_TMPDIR="$(cd "${PW_INSTALLED_SMOKE_TMPDIR}" && pwd -P)"
      fi
      (cd "${ROOT}" && env -i HOME="${HOME}" PATH="${PATH}" TMPDIR="${SMOKE_TMPDIR}" \
        GOMAXPROCS="${GOMAXPROCS:-1}" GOFLAGS="-p=${GO_TEST_P:-1}" \
        python3 -B lycaon/test/smoke/testdata/database/installed.py \
          --payload "${ENGINE_ROOT}" --core "${DOCUMENT_CORE_BIN}" --shipping "${SIDECAR_BIN}")
      ;;
  esac
  if [[ ! -f "${ROOT}/THIRD-PARTY-NOTICES.md" ]]; then
    echo "den:bundle — generating THIRD-PARTY-NOTICES.md" >&2
    bash "${ROOT}/scripts/licenses-notices.sh"
  fi
  python3 "${ROOT}/scripts/stage-notices.py" "${ROOT}/THIRD-PARTY-NOTICES.md" "${TAURI_DIR}/THIRD-PARTY-NOTICES.md"
fi

MACOS_FLOOR_FILE="${GO_DIR}/internal/platformfloor/macos_floor.txt"
if [[ ! -f "${MACOS_FLOOR_FILE}" ]]; then
  echo "error: missing ${MACOS_FLOOR_FILE}" >&2
  exit 1
fi
MACOS_FLOOR="$(tr -d '[:space:]' < "${MACOS_FLOOR_FILE}")"
if [[ "${HOST_KIND}" == "darwin" ]]; then
  export MACOSX_DEPLOYMENT_TARGET="${MACOS_FLOOR}"
  # A fresh asset compiler process avoids shared service state.
  export IBToolNeverDeque=1
  export PATH="${ROOT}/scripts/macos-build-tools:${PATH}"
fi

export CI=false
if [[ "${HOST_KIND}" == "darwin" && "${PHASE}" != package ]]; then
  echo "den:bundle — compiling the unsigned application for ${TARGET}" >&2
  (cd "${DEN_DIR}" && bun run tauri build --no-bundle --target "${TARGET}" "${BUILD_CONFIG[@]}")
  if [[ "${PHASE}" == compile ]]; then
    tar -cf "${ARCHIVE}" -C "${ROOT}" "${COMPILED[@]}"
    echo "den:bundle — unsigned compile archived at ${ARCHIVE}" >&2
    exit 0
  fi
fi

# Nested executables and libraries require individual signatures.
macho_files() {
  local root="$1"
  [[ -d "${root}" ]] || return 0
  find "${root}" -type f -print0 \
    | while IFS= read -r -d '' f; do
        if file -b "${f}" 2>/dev/null | grep -q 'Mach-O'; then
          printf '%s\n' "${f}"
        fi
      done
}

if [[ "${HOST_KIND}" == "darwin" ]]; then
  # A non-empty array: macOS bash 3.2 rejects expanding an empty one under set -u.
  HOST_ARGS=(--binary "${SIDECAR_BIN}" --output "${TAURI_DIR}/host-bundle" --version "${PRODUCT_VERSION}")
  [[ "${SIGNING_IDENTITY}" == "-" ]] || HOST_ARGS+=(--release)
  python3 "${ROOT}/scripts/stage-macos-host.py" "${HOST_ARGS[@]}"
  GITENGINE_ROOT="${ENGINE_ROOT}/gitengine"
  # The staged credential helper already carries its signature and profile.
  if [[ -d "${GITENGINE_ROOT}" ]]; then
    echo "den:bundle — Developer ID signing bundled git toolchain" >&2
    GITENGINE_SIGNED=0
    while IFS= read -r f; do
      codesign --force --timestamp --options runtime \
        -s "${SIGNING_IDENTITY}" "${f}"
      GITENGINE_SIGNED=$(( GITENGINE_SIGNED + 1 ))
    done < <(macho_files "${GITENGINE_ROOT}")
    if (( GITENGINE_SIGNED == 0 )); then
      echo "error: no Mach-O binaries found under ${GITENGINE_ROOT} — the git" >&2
      echo "       engine is missing from the bundle; run ./task gitengine:fetch" >&2
      exit 1
    fi
    echo "den:bundle — signed ${GITENGINE_SIGNED} git engine binaries" >&2
  else
    echo "error: missing ${GITENGINE_ROOT} — the app ships its own git and has" >&2
    echo "       no host fallback, so a bundle without it cannot read a repository." >&2
    echo "       Run ./task gitengine:fetch before bundling." >&2
    exit 1
  fi
  BROWSER_BIN="${ENGINE_ROOT}/browser/chrome-headless-shell"
  if [[ -f "${BROWSER_BIN}" ]]; then
    echo "den:bundle — Developer ID signing chrome-headless-shell tree" >&2
    BROWSER_ENTITLEMENTS="${TAURI_DIR}/browser-entitlements.plist"
    if [[ ! -f "${BROWSER_ENTITLEMENTS}" ]]; then
      echo "error: missing ${BROWSER_ENTITLEMENTS} — hardened runtime without" >&2
      echo "       allow-jit kills V8; refusing to sign a browser that cannot start" >&2
      exit 1
    fi
    find "${ENGINE_ROOT}/browser" -type f -name '*.dylib' -print0 \
      | while IFS= read -r -d '' f; do
          codesign --force --timestamp --options runtime -s "${SIGNING_IDENTITY}" "${f}"
        done
    codesign --force --timestamp --options runtime \
      --entitlements "${BROWSER_ENTITLEMENTS}" \
      -s "${SIGNING_IDENTITY}" "${BROWSER_BIN}"
  fi
  PORTABLE_PYTHON_ROOT="${ENGINE_ROOT}/portable-python"
  if [[ -d "${PORTABLE_PYTHON_ROOT}" && "${SIGNING_IDENTITY}" != "-" ]]; then
    echo "den:bundle — Developer ID signing portable-python native engine" >&2
    PORTABLE_PYTHON_LIB="${PORTABLE_PYTHON_ROOT}/engine/libpw_cpython_wasi.dylib"
    if [[ ! -f "${PORTABLE_PYTHON_LIB}" ]]; then
      echo "error: missing ${PORTABLE_PYTHON_LIB} under ${PORTABLE_PYTHON_ROOT}" >&2
      exit 1
    fi
    PRODUCER_SHA256="$(shasum -a 256 "${PORTABLE_PYTHON_LIB}" | awk '{print $1}')"
    PRODUCER_BYTES="$(stat -f %z "${PORTABLE_PYTHON_LIB}")"
    PORTABLE_PYTHON_SIGNED=0
    while IFS= read -r f; do
      codesign --force --timestamp --options runtime \
        -s "${SIGNING_IDENTITY}" "${f}"
      PORTABLE_PYTHON_SIGNED=$(( PORTABLE_PYTHON_SIGNED + 1 ))
    done < <(macho_files "${PORTABLE_PYTHON_ROOT}")
    if (( PORTABLE_PYTHON_SIGNED == 0 )); then
      echo "error: no Mach-O binaries found under ${PORTABLE_PYTHON_ROOT} — the portable" >&2
      echo "       python native engine (libpw_cpython_wasi.dylib) is missing from the bundle." >&2
      exit 1
    fi
    SIGNED_SHA256="$(shasum -a 256 "${PORTABLE_PYTHON_LIB}" | awk '{print $1}')"
    SIGNED_BYTES="$(stat -f %z "${PORTABLE_PYTHON_LIB}")"
    # Record the exact post-sign digest tied to the verified producer pin before
    # tauri bundle seals the .app CodeResources over both files.
    python3 -c '
import json, pathlib, sys
out = pathlib.Path(sys.argv[1])
doc = {
    "schema_version": 1,
    "library_name": "libpw_cpython_wasi.dylib",
    "producer_sha256": sys.argv[2],
    "producer_size_bytes": int(sys.argv[3]),
    "signed_sha256": sys.argv[4],
    "signed_size_bytes": int(sys.argv[5]),
}
out.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8")
' "${PORTABLE_PYTHON_ROOT}/engine/signed-engine-binding.json" \
      "${PRODUCER_SHA256}" "${PRODUCER_BYTES}" "${SIGNED_SHA256}" "${SIGNED_BYTES}"
    echo "den:bundle — signed ${PORTABLE_PYTHON_SIGNED} portable-python Mach-O binaries and recorded signed-engine-binding.json" >&2
  fi
  # Fail closed before Tauri notarization if any Mach-O under engine-root is
  # unsigned, ad-hoc signed, or missing a secure timestamp on a release build.
  while IFS= read -r f; do
    if ! codesign --verify --strict "${f}" >/dev/null 2>&1; then
      echo "error: Mach-O binary under engine-root failed codesign --verify --strict: ${f}" >&2
      exit 1
    fi
    if [[ "${SIGNING_IDENTITY}" != "-" ]]; then
      cs_info="$(codesign -dvv "${f}" 2>&1 || true)"
      if printf '%s\n' "${cs_info}" | grep -q '^Signature=adhoc$' \
        || ! printf '%s\n' "${cs_info}" | grep -q '^Timestamp='; then
        echo "error: Mach-O binary under engine-root lacks Developer ID signature + secure timestamp: ${f}" >&2
        exit 1
      fi
    fi
  done < <(macho_files "${ENGINE_ROOT}")
fi

chmod +x "${SIDECAR_BIN}"

if [[ "${HOST_KIND}" == darwin && "${UNSIGNED}" == 0 ]]; then
  if [[ -n "${APPLE_API_ISSUER:-}" && -n "${APPLE_API_KEY:-}" && -n "${APPLE_API_KEY_PATH:-}" ]]; then
    echo "den:bundle — notarizing via App Store Connect API key" >&2
  elif [[ -n "${APPLE_ID:-}" && -n "${APPLE_PASSWORD:-}" && -n "${APPLE_TEAM_ID:-}" ]]; then
    echo "den:bundle — notarizing via Apple ID app-specific password" >&2
  else
    echo "warning: APPLE_SIGNING_IDENTITY set but no notary credentials —" >&2
    echo "         producing a SIGNED but NOT NOTARIZED .app. Set either" >&2
    echo "         APPLE_API_ISSUER + APPLE_API_KEY + APPLE_API_KEY_PATH, or" >&2
    echo "         APPLE_ID + APPLE_PASSWORD + APPLE_TEAM_ID to notarize." >&2
  fi
fi

BUNDLE_KIND="dmg"
if [[ "${HOST_KIND}" == "linux" ]]; then
  # Tauri stages the package tree through its .deb target; linux-package-assemble.py
  # finishes the .deb and .rpm from that tree. No updater artifact.
  BUNDLE_KIND="deb"
elif [[ "${HOST_KIND}" == "windows" ]]; then
  BUNDLE_KIND="nsis"
  if [[ -n "${TAURI_SIGNING_PRIVATE_KEY:-}" ]]; then
    : "${AZURE_CLIENT_ID:?release Windows builds require AZURE_CLIENT_ID}"
    : "${AZURE_CLIENT_SECRET:?release Windows builds require AZURE_CLIENT_SECRET}"
    : "${AZURE_TENANT_ID:?release Windows builds require AZURE_TENANT_ID}"
    : "${AZURE_ARTIFACT_SIGNING_ENDPOINT:?release Windows builds require an Artifact Signing endpoint}"
    : "${AZURE_ARTIFACT_SIGNING_ACCOUNT:?release Windows builds require an Artifact Signing account}"
    : "${AZURE_ARTIFACT_SIGNING_PROFILE:?release Windows builds require an Artifact Signing profile}"
    [[ "${AZURE_ARTIFACT_SIGNING_ENDPOINT}" =~ ^https://[a-z0-9.-]+\.codesigning\.azure\.net$ ]] || {
      echo "error: invalid Azure Artifact Signing endpoint" >&2
      exit 1
    }
    [[ "${AZURE_ARTIFACT_SIGNING_ACCOUNT}" =~ ^[A-Za-z0-9_-]+$ ]] || {
      echo "error: invalid Azure Artifact Signing account name" >&2
      exit 1
    }
    [[ "${AZURE_ARTIFACT_SIGNING_PROFILE}" =~ ^[A-Za-z0-9_-]+$ ]] || {
      echo "error: invalid Azure Artifact Signing profile name" >&2
      exit 1
    }
    WINDOWS_SIGN_COMMAND="artifact-signing-cli -e ${AZURE_ARTIFACT_SIGNING_ENDPOINT} -a ${AZURE_ARTIFACT_SIGNING_ACCOUNT} -c ${AZURE_ARTIFACT_SIGNING_PROFILE} -d \"Painted Wolf Code\" %1"
    WINDOWS_CONFIG="$(jq -cn \
      --arg version "${WINDOWS_PACKAGE_VERSION}" \
      --arg sign_command "${WINDOWS_SIGN_COMMAND}" \
      '{version:$version,bundle:{windows:{signCommand:$sign_command}}}')"
    WINDOWS_GIT="${ENGINE_ROOT}/gitengine/cmd/git.exe"
    WINDOWS_GIT_LFS="${ENGINE_ROOT}/gitengine/mingw64/libexec/git-core/git-lfs.exe"
    WINDOWS_OPENGREP="${BUNDLED_OPENGREP}"
    WINDOWS_BROWSER="${ENGINE_ROOT}/browser/chrome-headless-shell.exe"
    for bundled_executable in "${WINDOWS_GIT}" "${WINDOWS_GIT_LFS}" "${WINDOWS_OPENGREP}" "${WINDOWS_BROWSER}"; do
      if [[ ! -f "${bundled_executable}" ]]; then
        echo "error: missing Windows bundled executable ${bundled_executable}" >&2
        exit 1
      fi
    done
    WINDOWS_BUNDLED_EXECUTABLES=()
    while IFS= read -r -d '' bundled_executable; do
      # The scanner signature is part of its pinned artifact.
      if [[ "${bundled_executable}" != "${BUNDLED_OPENGREP}" ]]; then
        WINDOWS_BUNDLED_EXECUTABLES+=("${bundled_executable}")
      fi
    done < <(find "${ENGINE_ROOT}" -type f -iname '*.exe' -print0)
    if (( ${#WINDOWS_BUNDLED_EXECUTABLES[@]} == 0 )); then
      echo "error: Windows engine root contains no executable payloads" >&2
      exit 1
    fi
    artifact-signing-cli \
      -e "${AZURE_ARTIFACT_SIGNING_ENDPOINT}" \
      -a "${AZURE_ARTIFACT_SIGNING_ACCOUNT}" \
      -c "${AZURE_ARTIFACT_SIGNING_PROFILE}" \
      -d "Painted Wolf Code" \
      "${SIDECAR_BIN}" "${LOG_VIEWER_BIN}" "${DOCUMENT_CORE_BIN}" "${DECIDE_BIN}" \
      "${WINDOWS_BUNDLED_EXECUTABLES[@]}"
    BUILD_CONFIG+=(--config "${WINDOWS_CONFIG}")
  fi
elif [[ "${HOST_KIND}" == "darwin" && -n "${TAURI_SIGNING_PRIVATE_KEY:-}" ]]; then
  # Updater archives require the app bundle beside the disk image.
  BUNDLE_KIND="app,dmg"
elif [[ "${HOST_KIND}" == "darwin" ]]; then
  echo "warning: TAURI_SIGNING_PRIVATE_KEY not set — building dmg only, WITHOUT" >&2
  echo "         updater artifacts (.app.tar.gz/.sig). Release publishes must set it." >&2
fi

BUNDLE_DIR="${TAURI_DIR}/target/${TARGET}/release/bundle"
BUILD_STARTED="$(mktemp "${TMPDIR:-/tmp}/den-bundle-started.XXXXXX")"
trap 'rm -f "${BUILD_STARTED}"' EXIT

echo "den:bundle — tauri build (--bundles ${BUNDLE_KIND}, target ${TARGET})" >&2
(
  cd "${DEN_DIR}"
  if [[ "${HOST_KIND}" == "darwin" ]]; then
    bun run tauri bundle --bundles "${BUNDLE_KIND}" --target "${TARGET}" "${BUILD_CONFIG[@]}"
  elif [[ "${HOST_KIND}" == "linux" ]]; then
    # Package files keep the staged modes, so every helper must be world-readable.
    chmod 0755 "${BINARIES_DIR}"/*-"${TARGET}"
    # The package manifest digests the compiled shell, so compile first and bundle second.
    bun run tauri build --no-bundle --target "${TARGET}" "${BUILD_CONFIG[@]}"
    LINUX_MANIFEST="${TAURI_DIR}/target/${TARGET}/release/linux-package/manifest.json"
    python3 "${ROOT}/scripts/linux-package-manifest.py" generate \
      --root "${ROOT}" --target "${TARGET}" --version "${PRODUCT_VERSION}" --output "${LINUX_MANIFEST}"
    LINUX_CONFIG="$(python3 "${ROOT}/scripts/linux-package-config.py" --root "${ROOT}" --target "${TARGET}" --manifest "${LINUX_MANIFEST}")"
    rm -rf "${TAURI_DIR}/target/${TARGET}/release/bundle/deb" "${TAURI_DIR}/target/${TARGET}/release/bundle/rpm"
    bun run tauri bundle --bundles "${BUNDLE_KIND}" --target "${TARGET}" "${BUILD_CONFIG[@]}" --config "${LINUX_CONFIG}"
    python3 "${ROOT}/scripts/linux-package-assemble.py" assemble --root "${ROOT}" \
      --bundle-dir "${TAURI_DIR}/target/${TARGET}/release/bundle" --arch "${TARGET%%-*}" --version "${LINUX_PACKAGE_VERSION}" "${PACKAGE_ARGS[@]}"
  else
    bun run tauri build --bundles "${BUNDLE_KIND}" --target "${TARGET}" "${BUILD_CONFIG[@]}"
  fi
)

# The updater refuses an artifact whose signed version differs from the version
# its feed announces. `tauri build` signs with the bundle version, which drops
# the prerelease, so each signature from this build is replaced by one bound to
# the product version.
if [[ "${HOST_KIND}" != "linux" && -n "${TAURI_SIGNING_PRIVATE_KEY:-}" ]]; then
  UPDATER_SIGNATURES=()
  while IFS= read -r -d '' signature; do
    UPDATER_SIGNATURES+=("${signature}")
  done < <(find "${BUNDLE_DIR}" -type f -name '*.sig' -newer "${BUILD_STARTED}" -print0)
  if (( ${#UPDATER_SIGNATURES[@]} == 0 )); then
    echo "error: tauri build produced no updater signatures under ${BUNDLE_DIR}" >&2
    exit 1
  fi
  for signature in "${UPDATER_SIGNATURES[@]}"; do
    echo "den:bundle — binding $(basename "${signature%.sig}") to version ${PRODUCT_VERSION}" >&2
    (
      cd "${DEN_DIR}"
      bun run tauri signer sign --app-version "${PRODUCT_VERSION}" "${signature%.sig}" >/dev/null
    )
  done
fi

APP_PATH=""
if [[ "${HOST_KIND}" == "darwin" ]]; then
  APP_PATH="$(find "${BUNDLE_DIR}/macos" -maxdepth 1 -name '*.app' -print -quit 2>/dev/null || true)"
fi
if [[ -n "${APP_PATH}" ]]; then
  VERIFY_ARGS=(--app "${APP_PATH}")
  [[ "${UNSIGNED}" == 1 ]] || VERIFY_ARGS+=(--require-signed)
  echo "den:bundle — verifying bundle integrity" >&2
  bash "${ROOT}/scripts/verify-bundle.sh" "${VERIFY_ARGS[@]}"
fi

DMG_PATH=""
if [[ "${HOST_KIND}" == "darwin" ]]; then
  DMG_PATH="$(find "${BUNDLE_DIR}/dmg" -maxdepth 1 -name '*.dmg' -print -quit 2>/dev/null || true)"
fi

DMG_NOTARIZED=0
if [[ "${HOST_KIND}" == "darwin" && -n "${DMG_PATH}" ]]; then
  if [[ -n "${APPLE_API_ISSUER:-}" && -n "${APPLE_API_KEY:-}" && -n "${APPLE_API_KEY_PATH:-}" ]]; then
    echo "den:bundle — notarizing DMG via App Store Connect API key" >&2
    xcrun notarytool submit "${DMG_PATH}" \
      --key "${APPLE_API_KEY_PATH}" --key-id "${APPLE_API_KEY}" --issuer "${APPLE_API_ISSUER}" --wait
    DMG_NOTARIZED=1
  elif [[ -n "${APPLE_ID:-}" && -n "${APPLE_PASSWORD:-}" && -n "${APPLE_TEAM_ID:-}" ]]; then
    echo "den:bundle — notarizing DMG via Apple ID app-specific password" >&2
    xcrun notarytool submit "${DMG_PATH}" \
      --apple-id "${APPLE_ID}" --password "${APPLE_PASSWORD}" --team-id "${APPLE_TEAM_ID}" --wait
    DMG_NOTARIZED=1
  fi
  if [[ "${DMG_NOTARIZED}" == "1" ]]; then
    xcrun stapler staple "${DMG_PATH}"
  else
    echo "warning: DMG signed but NOT notarized (no notary credentials)" >&2
  fi
fi

if [[ -n "${DMG_PATH}" ]]; then
  echo ""
  if [[ "${DMG_NOTARIZED}" == "1" ]]; then
    echo "Signed + notarized DMG:"
  else
    echo "Signed DMG (not notarized):"
  fi
  echo "  ${DMG_PATH}"
  echo ""
  echo "Verify: spctl --assess --type open --context context:primary-signature -vvv \"${DMG_PATH}\""
elif [[ "${HOST_KIND}" == "linux" ]]; then
  echo ""
  echo "Linux packages:"
  find "${BUNDLE_DIR}/deb" "${BUNDLE_DIR}/rpm" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print | sed 's/^/  /'
  echo ""
  echo "Verify: bash scripts/release-stage-platform-artifacts.sh --platform linux-<arch> ... (see docs/operations/release.md)"
else
  echo ""
  echo "Bundle output under:"
  echo "  ${BUNDLE_DIR}/"
fi
