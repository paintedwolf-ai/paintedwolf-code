#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "${ROOT}"

if [[ "${1:-}" == "--ci-inputs" ]]; then
  shift
  exec bash "$ROOT/scripts/ci_policy/provision.sh" "$@"
fi

verify_patched_dependencies() {
  local den_dir="$1"
  if ! command -v python3 >/dev/null 2>&1; then
    echo "error: python3 is required to verify patched frontend dependencies." >&2
    return 2
  fi
  if ! command -v git >/dev/null 2>&1; then
    echo "error: git is required to verify patched frontend dependencies." >&2
    return 2
  fi
  python3 - "${den_dir}" <<'PY'
import json
import os
import subprocess
import sys
from pathlib import Path

den_dir = Path(sys.argv[1]).resolve()
pkg_json = den_dir / "package.json"
if not pkg_json.is_file():
    sys.exit(0)

try:
    data = json.loads(pkg_json.read_text(encoding="utf-8"))
except (OSError, ValueError) as exc:
    print(f"error: could not read {pkg_json} to verify patched frontend dependencies: {exc}", file=sys.stderr)
    sys.exit(2)

patched = data.get("patchedDependencies") or {}
if not isinstance(patched, dict):
    print(f"error: patchedDependencies in {pkg_json} is not an object.", file=sys.stderr)
    sys.exit(2)
if not patched:
    sys.exit(0)

ceiling = str((den_dir / "node_modules").resolve())
mismatched = []
for spec, patch_rel in patched.items():
    pkg_name = spec.rsplit("@", 1)[0] if "@" in spec[1:] else spec
    pkg_dir = den_dir / "node_modules" / pkg_name
    patch_path = (den_dir / patch_rel).resolve()
    if not pkg_dir.is_dir() or not patch_path.is_file():
        mismatched.append(spec)
        continue
    env = {
        k: v
        for k, v in os.environ.items()
        if k not in ("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE")
    }
    env["GIT_CEILING_DIRECTORIES"] = ceiling
    env["GIT_CONFIG_GLOBAL"] = os.devnull
    env["GIT_CONFIG_NOSYSTEM"] = "1"
    try:
        result = subprocess.run(
            ["git", "apply", "--reverse", "--check", str(patch_path)],
            cwd=pkg_dir,
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
    except OSError as exc:
        print(f"error: failed to run git apply for {spec}: {exc}", file=sys.stderr)
        sys.exit(2)
    if result.returncode != 0:
        mismatched.append(spec)

if mismatched:
    print(", ".join(mismatched))
    sys.exit(1)
PY
}

install_frontend_dependencies() {
  local den_dir="${ROOT}/lycaon-den"
  (cd "${den_dir}" && bun install --frozen-lockfile)
  local mismatched="" check_rc=0
  mismatched="$(verify_patched_dependencies "${den_dir}")" || check_rc=$?
  if (( check_rc == 0 )); then
    return 0
  fi
  if (( check_rc != 1 )); then
    return "${check_rc}"
  fi
  (
    isolated_cache="$(mktemp -d "${den_dir}/.bun-isolated-cache.XXXXXX")"
    trap 'rm -rf "${isolated_cache}"' EXIT INT TERM
    rm -rf "${den_dir}/node_modules"
    (cd "${den_dir}" && BUN_INSTALL_CACHE_DIR="${isolated_cache}" bun install --frozen-lockfile)
  )
  check_rc=0
  mismatched="$(verify_patched_dependencies "${den_dir}")" || check_rc=$?
  if (( check_rc == 0 )); then
    return 0
  fi
  if (( check_rc == 1 )); then
    echo "error: installed patched dependencies still do not match their patch files after an isolated reinstall (${mismatched})." >&2
    return 1
  fi
  return "${check_rc}"
}

if [[ $# -gt 0 ]]; then
  do_frontend=0
  do_notices_tools=0
  do_shell_resources=0
  do_workspace_cache=0
  do_release_cache=0
  for arg in "$@"; do
    case "${arg}" in
      --frontend) do_frontend=1 ;;
      --notices-tools) do_notices_tools=1 ;;
      --shell-resources) do_shell_resources=1 ;;
      --workspace-cache) do_workspace_cache=1 ;;
      --release-cache) do_release_cache=1 ;;
      *)
        echo "usage: ./task setup-dev [-- --ci-inputs|--frontend|--shell-resources|--notices-tools|--workspace-cache|--release-cache]" >&2
        exit 2
        ;;
    esac
  done
  if (( do_frontend )); then
    install_frontend_dependencies
  fi
  if (( do_notices_tools )); then
    bash "${ROOT}/scripts/licenses-notices.sh" --tools
  fi
  if (( do_shell_resources )); then
    bash "${ROOT}/scripts/licenses-notices.sh"
  fi
  if (( do_workspace_cache )); then
    bash "${ROOT}/scripts/warm-workspace-build.sh"
  fi
  if (( do_release_cache )); then
    bash "${ROOT}/scripts/warm-release-build.sh"
  fi
  exit 0
fi

version_at_least() {
	local got="${1#v}" want="${2#v}" i
	got="${got%%[-+]*}"
	want="${want%%[-+]*}"
	local -a got_parts want_parts
	IFS=. read -r -a got_parts <<<"${got}"
	IFS=. read -r -a want_parts <<<"${want}"
	for i in 0 1 2; do
		local gv="${got_parts[$i]:-0}" wv="${want_parts[$i]:-0}"
		(( 10#${gv} > 10#${wv} )) && return 0
		(( 10#${gv} < 10#${wv} )) && return 1
	done
	return 0
}

require_tool() {
	local name="$1" minimum="$2" install="$3" version
	if ! command -v "${name}" >/dev/null 2>&1; then
		echo "error: ${name} ${minimum}+ is required — ${install}" >&2
		exit 1
	fi
	case "${name}" in
		go) version="$(go env GOVERSION)"; version="${version#go}" ;;
		node) version="$(node --version)" ;;
		rustc) version="$(rustc --version | awk '{print $2}')" ;;
		*) version="$(${name} --version | awk 'NR == 1 {print $1}')" ;;
	esac
	if ! version_at_least "${version}" "${minimum}"; then
		echo "error: ${name} ${version} is too old; need ${minimum}+ — ${install}" >&2
		exit 1
	fi
}

validate_toolchains() {
	echo "==> Validating pinned toolchains"
	case "$(uname -s)/$(uname -m)" in
		Darwin/arm64)
			local macos_version macos_floor
			macos_version="$(sw_vers -productVersion)"
			macos_floor="$(tr -d '[:space:]' < "${ROOT}/lycaon/internal/platformfloor/macos_floor.txt")"
			if ! version_at_least "${macos_version}" "${macos_floor}"; then
				echo "error: macOS ${macos_version} is unsupported; need macOS ${macos_floor}+" >&2
				exit 1
			fi
			if ! command -v xcrun >/dev/null 2>&1 || ! xcrun --find clang >/dev/null 2>&1; then
				echo "error: Xcode Command Line Tools are required — run: xcode-select --install" >&2
				exit 1
			fi
			;;
		Linux/x86_64|Linux/aarch64) ;;
		*) echo "error: development setup supports macOS on Apple Silicon and Linux on x86_64 or aarch64" >&2; exit 1 ;;
	esac
	require_tool go "$(awk '/^go /{print $2}' "${ROOT}/lycaon/go.mod")" "https://go.dev/dl/"
	require_tool bun "$(tr -d '[:space:]' < "${ROOT}/.bun-version")" "https://bun.sh"
	require_tool node "$(tr -d '[:space:]' < "${ROOT}/.node-version")" "https://nodejs.org/"
	require_tool rustc "$(sed -n 's/^channel = "\(.*\)"/\1/p' "${ROOT}/rust-toolchain.toml")" "https://rustup.rs"
	command -v cargo >/dev/null 2>&1 || {
		echo "error: cargo is required with Rust — https://rustup.rs" >&2
		exit 1
	}
}

# shellcheck source=artifact-paths.sh
source "$(dirname "$0")/artifact-paths.sh"

bootstrap_golangci_lint() {
  PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}" python3 -m workflow_lint --provision
  bash "${ROOT}/scripts/lint-go.sh" fast
}

validate_toolchains

echo "==> Preparing decision heads"
python3 scripts/stage-decide-heads.py --provision \
  --manifest lycaon/config/packs/painted-wolf/platform/host/decision-release.json \
  --destination "${PW_BIN_DIR}/decide-heads"

bootstrap_golangci_lint

echo "==> Installing Den dependencies"
install_frontend_dependencies

if [[ "$(uname -s)" == "Linux" ]]; then
  echo "==> Preparing native generation dependencies"
  bash "${ROOT}/scripts/generation/run.sh" prepare --backend native
fi

echo "==> Provisioning managed development browser"
# The sidecar retries provisioning at launch.
if ! "${ROOT}/task" browser:ensure; then
  echo "warning: browser provisioning failed — it will retry when you run ./task den:sidecar; or retry with ./task browser:ensure" >&2
fi

if command -v direnv >/dev/null 2>&1; then
	echo "==> Allowing .envrc for optional bare task usage"
	direnv allow "${ROOT}"
else
	echo "==> direnv not installed; use ./task from the repository root"
fi

echo "==> Fetching pinned git toolchain"
bash "${ROOT}/scripts/gitengine-ensure.sh" || {
  echo "warning: gitengine:ensure failed — run ./task gitengine:fetch, or expect GIT_ENGINE_UNAVAILABLE" >&2
}

if [[ "$(uname -s)" == "Linux" ]]; then
  echo "==> Fetching pinned text recognition engine"
  bash "${ROOT}/scripts/ocrengine-fetch.sh" || {
    echo "warning: ocrengine-fetch failed — rerun scripts/ocrengine-fetch.sh, or expect OCR_ENGINE_UNAVAILABLE" >&2
  }
fi

echo "==> Generating third-party notices"
bash "${ROOT}/scripts/licenses-notices.sh"

echo ""
echo "Dev setup complete."
echo "  • Pre-commit: no-op (suite gates are plan-driven)"
echo "  • Plan handoff: ./task check-fast once; closeouts: ./task check once"
echo "  • In this repo: ./task, or bare task when you already use direnv"
echo "  • Credentials: development builds use an encrypted vault plus a private"
echo "    development identity file. Release macOS builds keep that identity in"
echo "    Keychain; packaged Linux builds use the protected identity service."
echo ""
if command -v direnv >/dev/null 2>&1; then
	direnv exec "${ROOT}" task --version
else
	"${PW_BIN_DIR}/task" --version
fi
