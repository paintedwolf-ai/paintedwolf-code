#!/usr/bin/env bash
# Go tests that need the native Nix client or the Nix-built scanner. Each runs
# even when the other fails.
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
status=0

require_tests() {
  local pkg="$1" pattern="$2" tags="${3:-}"
  local list_out
  if [[ -n "${tags}" ]]; then
    list_out="$(go -C "${ROOT}/lycaon" test -tags "${tags}" -list "${pattern}" "${pkg}" 2>/dev/null || true)"
  else
    list_out="$(go -C "${ROOT}/lycaon" test -list "${pattern}" "${pkg}" 2>/dev/null || true)"
  fi
  if ! grep -q '^Test' <<<"${list_out}"; then
    echo "native-tests: pattern ${pattern} matched 0 tests in ${pkg}" >&2
    return 1
  fi
}

if require_tests ./internal/configlayout '^TestNixRegistrar'; then
  PW_NIX_REGISTRAR_REQUIRED=1 bash "${ROOT}/scripts/go-test-digest.sh" --full --name nix:registrar -- ./internal/configlayout -run '^TestNixRegistrar' -count=1 || status=1
else
  status=1
fi

system="$(uname -m)-linux"
flake="git+file://${ROOT}"
if scanner="$(nix --extra-experimental-features 'nix-command flakes' build --no-link --print-out-paths --no-write-lock-file \
    "${flake}#packages.${system}.scanner-original" "${flake}#packages.${system}.scanner-finalized")"; then
  original="$(sed -n 1p <<<"${scanner}")"
  finalized="$(sed -n 2p <<<"${scanner}")"
  if require_tests ./cmd/opengrep-artifact '^TestConsumerFinalizationNativeScanner$' 'integration,consumer_scanners'; then
    PW_SCANNER_PRODUCER_DIRECTORY="${original}/artifact" PW_SCANNER_CONSUMER_RECIPE="${finalized}/consumer-recipe.json" bash "${ROOT}/scripts/go-test-digest.sh" --full --tags integration,consumer_scanners --name nix:scanner-consumer -- ./cmd/opengrep-artifact -run '^TestConsumerFinalizationNativeScanner$' -count=1 || status=1
  else
    status=1
  fi
else
  echo "native-tests: building the scanner failed" >&2
  status=1
fi
exit "${status}"
