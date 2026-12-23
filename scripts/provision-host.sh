#!/usr/bin/env bash
# Prepare a fresh macOS Apple Silicon host for ./task development runs.
#
# Requires Xcode and passwordless sudo for Homebrew. Only cloning requires gh login.
#
# Idempotent: safe to rerun; each step skips work that is already done.
# Overrides: REPO_SLUG (default paintedwolf-ai/paintedwolf-code) and
# REPO_DIR (default ~/git/github/paintedwolf-code).
set -euo pipefail

runner=false
if [[ $# == 1 && "$1" == --runner ]]; then
	runner=true
elif [[ $# != 0 ]]; then
	echo "usage: scripts/provision-host.sh [--runner]" >&2
	exit 2
fi

REPO_SLUG="${REPO_SLUG:-paintedwolf-ai/paintedwolf-code}"
REPO_DIR="${REPO_DIR:-${HOME}/git/github/paintedwolf-code}"
REPO_DIR="${REPO_DIR/#\~/$HOME}"

if [[ "$(uname -s)" != "Darwin" || "$(uname -m)" != "arm64" ]]; then
	echo "error: host provisioning supports macOS on Apple Silicon" >&2
	exit 1
fi

if [[ -x /opt/homebrew/bin/brew ]]; then
	echo "==> Homebrew already installed"
else
	if ! sudo -n true 2>/dev/null; then
		echo "error: passwordless sudo is required to install Homebrew — configure it, then re-run this script" >&2
		exit 1
	fi
	echo "==> Installing Homebrew"
	(
		brew_dir="$(mktemp -d "${TMPDIR:-/tmp}/homebrew-install.XXXXXX")"
		trap 'rm -rf "${brew_dir}"' EXIT
		trap 'rm -rf "${brew_dir}"; exit 130' INT
		trap 'rm -rf "${brew_dir}"; exit 143' TERM
		brew_installer="${brew_dir}/install.sh"
		bash "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/download.sh" \
			--connect-timeout 20 --max-time 120 \
			--url https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh \
			--output "${brew_installer}"
		[[ -s "${brew_installer}" ]] || { echo "error: downloaded Homebrew installer is empty" >&2; exit 1; }
		NONINTERACTIVE=1 /bin/bash "${brew_installer}"
	)
fi

eval "$(/opt/homebrew/bin/brew shellenv zsh)"
export PATH="/opt/homebrew/opt/rustup/bin:${PATH}"

# Non-interactive shells (ssh command mode, automation) never read ~/.zprofile,
# so the PATH setup belongs in ~/.zshenv. The rustup formula is keg-only and
# needs its opt prefix on PATH for rustup and cargo to resolve.
zshenv="${HOME}/.zshenv"
touch "${zshenv}"
# shellcheck disable=SC2016  # the lines must land in ~/.zshenv unexpanded
brew_line='eval "$(/opt/homebrew/bin/brew shellenv zsh)"'
# shellcheck disable=SC2016
rustup_line='export PATH=/opt/homebrew/opt/rustup/bin:$PATH'
grep -qxF "${brew_line}" "${zshenv}" || printf '%s\n' "${brew_line}" >> "${zshenv}"
grep -qxF "${rustup_line}" "${zshenv}" || printf '%s\n' "${rustup_line}" >> "${zshenv}"

formulae=(go node bun rustup direnv python gh cmake)
if "$runner"; then
	formulae+=(coreutils findutils gnu-sed gnupg minisign ripgrep shellcheck tmux uv lld docker colima postgresql@17 ollama)
fi
missing=()
for formula in "${formulae[@]}"; do
	brew list --formula "${formula}" >/dev/null 2>&1 || missing+=("${formula}")
done
if ((${#missing[@]} > 0)); then
	echo "==> Installing missing Homebrew formulae: ${missing[*]}"
	HOMEBREW_NO_AUTO_UPDATE=1 brew install "${missing[@]}"
else
	echo "==> Homebrew formulae already installed"
fi

# xcrun -f finds the Xcode shim even without the Metal component.
xcodebuild -version
if ! xcrun metal --version >/dev/null 2>&1; then
	echo "==> Downloading the Xcode Metal toolchain"
	xcodebuild -downloadComponent MetalToolchain
	xcrun metal --version
fi

if [[ -d "${REPO_DIR}" ]]; then
	echo "==> Repository already present at ${REPO_DIR}"
else
	gh auth status >/dev/null 2>&1 || {
		echo "error: run gh auth login before cloning" >&2
		exit 1
	}
	echo "==> Cloning ${REPO_SLUG} into ${REPO_DIR}"
	gh repo clone "${REPO_SLUG}" "${REPO_DIR}" || {
		echo "error: cloning ${REPO_SLUG} failed — check GitHub SSH access and gh authentication, then re-run this script" >&2
		exit 1
	}
fi

channel="$(sed -n 's/^channel = "\(.*\)"/\1/p' "${REPO_DIR}/rust-toolchain.toml")"
if [[ -z "${channel}" ]]; then
	echo "error: could not parse channel from ${REPO_DIR}/rust-toolchain.toml" >&2
	exit 1
fi
if rustup toolchain list | grep -qF "${channel}-"; then
	echo "==> Rust ${channel} already installed"
else
	echo "==> Installing Rust ${channel}"
	rustup toolchain install "${channel}" --profile minimal
fi

cd "${REPO_DIR}"
if "$runner"; then
	manifest=lycaon/config/packs/painted-wolf/platform/host/decision-release.json
	# Another checkout may be reading this release already.
	heads="$(python3 scripts/stage-decide-heads.py --cache-dir --manifest "$manifest")"
	source_heads="${BIALY_HEADS_DIR:-$heads}"
	destination="$heads"
	if [[ -e "$heads" ]]; then
		source_heads="$heads"
		destination="$(python3 scripts/artifact_paths.py artifacts "$PWD")/verified-heads"
	fi
	python3 scripts/stage-decide-heads.py \
		--manifest "$manifest" \
		--source "$source_heads" --destination "$destination"
	export BIALY_HEADS_DIR="$heads"
	./task setup-dev -- --ci-inputs analysis
fi
echo "==> Preparing pinned verification inputs"
./task setup-dev -- --ci-inputs

echo "==> Running setup-dev"
./task setup-dev

if "$runner"; then
	# setup-dev permits these components to fail on offline developer machines.
	test -x lycaon-den/src-tauri/engine-root/gitengine/bin/git
	LYCAON_DEV=1 "$(python3 scripts/artifact_paths.py build "$PWD")/lycaon-dev" browser ensure
	(
		cd lycaon-den
		./node_modules/.bin/playwright install chromium webkit
		node --input-type=module <<'JS'
import { chromium, webkit } from "@playwright/test";
for (const engine of [chromium, webkit]) {
  const browser = await engine.launch();
  try {
    const page = await browser.newPage();
    await page.setContent("<button>test</button>");
    await page.locator("button").click();
    console.log(engine.name(), browser.version(), "ok");
  } finally {
    await browser.close();
  }
}
JS
	)
	./task test:digest -- ./internal/sourceblob
	./task test:runner -- -k test_shell_resources_execution
	./task test:status
fi

echo ""
echo "Host provisioning complete."
