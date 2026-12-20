#!/usr/bin/env bash
# Populate pinned verification inputs before the offline lane starts.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
if [[ "${1:-}" == search-reference ]]; then
  [[ $# -eq 2 ]] || { echo "error: expected a search-reference destination" >&2; exit 2; }
  exec python3 "$ROOT/scripts/ci_policy/search_reference.py" "$2"
fi
if [[ "${1:-}" == repository-tools ]]; then
  if [[ $# -eq 3 && "$2" == --signer ]]; then
    exec nix --extra-experimental-features "nix-command flakes" build --inputs-from "$ROOT" --no-write-lock-file nixpkgs#minisign --out-link "$3"
  fi
  if [[ $# -eq 3 && "$2" == --python ]]; then
    case "$(uname -s):$(uname -m)" in
      Linux:x86_64) system=x86_64-linux ;;
      Linux:aarch64) system=aarch64-linux ;;
      Darwin:x86_64) system=x86_64-darwin ;;
      Darwin:arm64) system=aarch64-darwin ;;
      *) echo "error: verification Python requires a supported Linux or macOS architecture" >&2; exit 2 ;;
    esac
    exec nix --extra-experimental-features "nix-command flakes" build --inputs-from "$ROOT" --no-write-lock-file --impure \
      --expr "let pkgs = (builtins.getFlake \"nixpkgs\").legacyPackages.${system}; in pkgs.python3.withPackages (p: [ p.pip ])" \
      --out-link "$3"
  fi
  [[ $# -eq 1 ]] || { echo "error: expected repository-tools [--signer DIRECTORY | --python DIRECTORY]" >&2; exit 2; }
  case "$(uname -s)" in
    Linux)
      packages_output="$(python3 "$ROOT/scripts/ci_policy/host_setup.py" repository-packages --platform linux)"
      packages=()
      while IFS= read -r pkg; do
        [[ -n "$pkg" ]] && packages+=("$pkg")
      done <<< "$packages_output"
      python3 "$ROOT/scripts/ci_policy/apt_origins.py" install --no-recommends -- "${packages[@]}"
      ;;
    Darwin)
      packages_output="$(python3 "$ROOT/scripts/ci_policy/host_setup.py" repository-packages --platform darwin)"
      packages=()
      while IFS= read -r pkg; do
        [[ -n "$pkg" ]] && packages+=("$pkg")
      done <<< "$packages_output"
      HOMEBREW_NO_AUTO_UPDATE=1 brew install "${packages[@]}"
      ;;
    *) echo "error: repository tools require macOS or apt-based Linux" >&2; exit 2 ;;
  esac
  exit 0
fi
profile="${1:-verification}"
case "$profile" in
  verification|analysis|go-tests) ;;
  *) echo "error: unknown CI input profile: $1" >&2; exit 2 ;;
esac
[[ $# -le 1 ]] || { echo "error: expected one CI input profile" >&2; exit 2; }
python3 "$ROOT/scripts/ci_policy/go_retry.py" "$ROOT/lycaon"
python3 "$ROOT/scripts/ci_policy/go_retry.py" "$ROOT/scripts/commentlint"
PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}" python3 -m workflow_lint --provision
if [[ "$profile" == analysis ]]; then
  python3 "$ROOT/scripts/ci_policy/runner_tests.py" --provision
  exit 0
fi
# Lanes cannot reach the module proxy, so pinned tools are built here, not by `go run`.
python3 "$ROOT/scripts/analysis_tools.py" ensure sqlc
# Only the full profile needs the isolated Python coverage environments.
if [[ "$profile" == verification ]]; then
  python3 "$ROOT/scripts/coverage_changes.py" python --provision
fi
for manifest in "$ROOT/lycaon/internal/documentcore/native/Cargo.toml" "$ROOT/lycaon/internal/decide/native/Cargo.toml"; do
  cargo fetch --locked --manifest-path "$manifest"
done
