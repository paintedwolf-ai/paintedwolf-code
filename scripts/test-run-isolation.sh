#!/usr/bin/env bash

TEST_RUN_LEASE_HELPER="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/test-run-lease.py"

TEST_RUN_ROOT="$(python3 "$(dirname "${TEST_RUN_LEASE_HELPER}")/artifact_paths.py" run-root)"
PW_HOST_TMPDIR="$(dirname "${TEST_RUN_ROOT}")"
export PW_HOST_TMPDIR

test_run_prune_abandoned() {
  python3 "${TEST_RUN_LEASE_HELPER}" prune "${TEST_RUN_ROOT}"
}

test_run_create_isolation() {
  local kind="$1"

  mkdir -p "${TEST_RUN_ROOT}"
  chmod 700 "${TEST_RUN_ROOT}"
  test_run_prune_abandoned
  # Creation and collection share a lock until the new directory is leased.
  exec 9>"${TEST_RUN_ROOT}/.collection.lock"
  python3 "${TEST_RUN_LEASE_HELPER}" lock 9
  TEST_RUN_DIR="$(mktemp -d "${TEST_RUN_ROOT}/${kind}.lease.XXXXXX")"
  exec 8>"${TEST_RUN_DIR}/.lease"
  python3 "${TEST_RUN_LEASE_HELPER}" lock 8
  exec 9>&-
  mkdir -p \
    "${TEST_RUN_DIR}/home" \
    "${TEST_RUN_DIR}/tmp" \
    "${TEST_RUN_DIR}/xdg-cache" \
    "${TEST_RUN_DIR}/xdg-config" \
    "${TEST_RUN_DIR}/xdg-data"
}

test_run_remove_isolation() {
  local run_dir="$1"
  case "${run_dir}" in
    "${TEST_RUN_ROOT}"/*) ;;
    *) return 1 ;;
  esac
  exec 8>&-
  python3 "${TEST_RUN_LEASE_HELPER}" remove "${TEST_RUN_ROOT}" "${run_dir}"
}

test_run_export_isolation() {
  local run_dir="$1"

  # Browser tests reuse the pinned browser already provisioned under the real home.
  export PW_TEST_HOST_HOME="${PW_TEST_HOST_HOME:-${HOME}}"
  # Toolchains and dependency stores are provisioned host inputs, not test state.
  export RUSTUP_HOME="${RUSTUP_HOME:-${HOME}/.rustup}"
  export CARGO_HOME="${CARGO_HOME:-${HOME}/.cargo}"
  local goroot gocache gomodcache gopath
  goroot="$(go env GOROOT)" || return 1
  gocache="$(go env GOCACHE)" || return 1
  gomodcache="$(go env GOMODCACHE)" || return 1
  gopath="$(go env GOPATH)" || return 1
  export GOCACHE="${GOCACHE:-${gocache}}"
  export GOMODCACHE="${GOMODCACHE:-${gomodcache}}"
  export GOPATH="${GOPATH:-${gopath}}"
  # Toolchain switching can select a wrapper that finds its SDK under HOME, so the
  # selected toolchain is pinned before HOME changes.
  if [[ ! -x "${goroot}/bin/go" ]]; then
    printf 'test isolation: go reports GOROOT %q, which has no bin/go\n' "${goroot}" >&2
    return 1
  fi
  export PATH="${goroot}/bin:${PATH}"
  # The container client's configuration selects the daemon that holds the reference images.
  export DOCKER_CONFIG="${DOCKER_CONFIG:-${HOME}/.docker}"
  local tmpdir
  tmpdir="$(python3 "${TEST_RUN_LEASE_HELPER}" temp-path "${run_dir}")" || return 1
  export HOME="${run_dir}/home"
  export TMPDIR="${tmpdir}"
  # A configured `go env GOTMPDIR` would otherwise place build work outside the run.
  export GOTMPDIR="${TMPDIR}"
  export XDG_CACHE_HOME="${run_dir}/xdg-cache"
  export XDG_CONFIG_HOME="${run_dir}/xdg-config"
  export XDG_DATA_HOME="${run_dir}/xdg-data"
  unset LYCAON_CONFIG_DIR
}
