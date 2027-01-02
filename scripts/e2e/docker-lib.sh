# Shared helpers for end-to-end test stacks.
# Source this file from an end-to-end script.

_e2e_docker_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
LYCAON_E2E_GO_VERSION="$(awk '$1 == "go" { print $2 }' "${_e2e_docker_root}/lycaon/go.mod")"
export LYCAON_E2E_GO_VERSION
export LYCAON_E2E_SIDECAR_IMAGE="paintedwolf-e2e-sidecar:go${LYCAON_E2E_GO_VERSION}-trixie-browser"

e2e_docker_available() {
  command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1
}

# Project names start with a letter and use lowercase alphanumerics, hyphens, or underscores.
e2e_docker_random_project() {
  local prefix="${1:-lycae2e}"
  local hex
  if command -v openssl >/dev/null 2>&1; then
    hex="$(openssl rand -hex 8)"
  else
    hex="$(date +%s)$RANDOM"
  fi
  echo "${prefix}${hex}"
}

e2e_docker_compose_port() {
  local service="$1"
  local container_port="$2"
  docker compose -f "${LYCAON_E2E_COMPOSE_FILE}" -p "${LYCAON_E2E_DOCKER_PROJECT}" port "${service}" "${container_port}" \
    | sed -E 's/^127\.0\.0\.1://; s/^.*://'
}

e2e_free_local_ports() {
  local count="${1:-1}"
  python3 - "${count}" <<'PY'
import socket
import sys

count = int(sys.argv[1])
sockets = []
try:
    for _ in range(count):
        sock = socket.socket()
        sock.bind(("127.0.0.1", 0))
        sockets.append(sock)
    for sock in sockets:
        print(sock.getsockname()[1])
finally:
    for sock in sockets:
        sock.close()
PY
}

e2e_free_local_port() {
  e2e_free_local_ports 1
}

# Specs serve fixtures on host loopback and call the engine's loopback
# callbacks, so Linux runs the stack on the host's network. Docker Desktop
# shares it only with host networking enabled: set LYCAON_E2E_NETWORK_MODE=host.
e2e_docker_select_network() {
  if [[ -z "${LYCAON_E2E_NETWORK_MODE+set}" && "$(uname -s)" == Linux ]]; then
    LYCAON_E2E_NETWORK_MODE=host
  fi
  export LYCAON_E2E_NETWORK_MODE="${LYCAON_E2E_NETWORK_MODE:-}"
  if ! e2e_docker_host_network; then
    export LYCAON_E2E_SIDECAR_PORT="${LYCAON_E2E_SIDECAR_PORT:-$(e2e_free_local_port)}"
    return 0
  fi
  # Services share the host's ports, so allocate all unset shard ports together while holding them.
  local need=()
  [[ -z "${LYCAON_E2E_SIDECAR_PORT:-}" ]] && need+=(LYCAON_E2E_SIDECAR_PORT)
  [[ -z "${LYCAON_E2E_VITE_LISTEN_PORT:-}" ]] && need+=(LYCAON_E2E_VITE_LISTEN_PORT)
  [[ -z "${LYCAON_E2E_MODEL_FIXTURE_PORT:-}" ]] && need+=(LYCAON_E2E_MODEL_FIXTURE_PORT)
  if ((${#need[@]} > 0)); then
    local allocated=()
    while IFS= read -r port; do
      [[ -n "${port}" ]] && allocated+=("${port}")
    done < <(e2e_free_local_ports "${#need[@]}")
    local idx
    for ((idx = 0; idx < ${#need[@]}; idx++)); do
      printf -v "${need[idx]}" '%s' "${allocated[idx]}"
      export "${need[idx]}"
    done
  fi
  export LYCAON_E2E_LISTEN_HOST=127.0.0.1
  export LYCAON_E2E_SIDECAR_LISTEN_PORT="${LYCAON_E2E_SIDECAR_PORT}"
  export LYCAON_E2E_VITE_LISTEN_PORT
  export LYCAON_E2E_MODEL_FIXTURE_PORT
  export LYCAON_E2E_PROXY_TARGET="http://127.0.0.1:${LYCAON_E2E_SIDECAR_PORT}"
  local providers="${LYCAON_E2E_CONFIG_DIR:?}/providers.local.yaml"
  sed -e "s#http://model-fixture:11434#http://127.0.0.1:${LYCAON_E2E_MODEL_FIXTURE_PORT}#" \
    "${providers}" >"${providers}.tmp"
  mv "${providers}.tmp" "${providers}"
}

e2e_docker_host_network() {
  [[ "${LYCAON_E2E_NETWORK_MODE:-}" == host ]]
}

# SIGKILL the container's recorded sidecar; its serve loop starts the next one.
e2e_docker_crash_restart_sidecar() {
  local container previous current i
  container="$(docker compose -f "${LYCAON_E2E_COMPOSE_FILE}" -p "${LYCAON_E2E_DOCKER_PROJECT}" ps -q sidecar)"
  [[ -n "${container}" ]] || {
    echo "error: no sidecar container in project ${LYCAON_E2E_DOCKER_PROJECT}" >&2
    return 1
  }
  previous="$(docker exec "${container}" cat /tmp/lycaon.pid)"
  [[ "${previous}" =~ ^[0-9]+$ ]] || {
    echo "error: sidecar container recorded no pid" >&2
    return 1
  }
  docker exec "${container}" sh -c "kill -KILL ${previous}"
  # A new pid means the killed process has exited, so health answers come from its successor.
  for ((i = 1; i <= 600; i++)); do
    current="$(docker exec "${container}" cat /tmp/lycaon.pid 2>/dev/null || true)"
    [[ -n "${current}" && "${current}" != "${previous}" ]] && break
    sleep 0.1
  done
  [[ -n "${current}" && "${current}" != "${previous}" ]] || {
    echo "error: sidecar pid ${previous} was not replaced" >&2
    return 1
  }
  e2e_wait_http "${LYCAON_E2E_HEALTH_URL}" "sidecar /health" 300 1 '"status":"ok"'
  if [[ -n "${LYCAON_E2E_TOKEN:-}" ]]; then
    e2e_wait_http "${LYCAON_E2E_API_URL}/v1/projects" "sidecar /v1/projects (auth)" 30 1 "" "${LYCAON_E2E_TOKEN}"
  fi
}

e2e_refresh_derived_urls() {
  LYCAON_E2E_BASE_URL="http://${LYCAON_E2E_VITE_HOST}:${LYCAON_E2E_VITE_PORT}"
  LYCAON_E2E_API_URL="http://${LYCAON_E2E_ADDR}"
  LYCAON_E2E_HEALTH_URL="${LYCAON_E2E_API_URL}/health"
  export LYCAON_E2E_BASE_URL LYCAON_E2E_API_URL LYCAON_E2E_HEALTH_URL
}

e2e_wait_http() {
  local url="$1"
  local label="${2:-endpoint}"
  local tries="${3:-90}"
  local sleep_s="${4:-1}"
  local expected="${5:-}"
  local auth_token="${6:-}"
  local i body
  local curl_args=(-sf --max-time 2)
  if [[ -n "${auth_token}" ]]; then
    curl_args+=(-H "Authorization: Bearer ${auth_token}")
  fi
  for ((i = 1; i <= tries; i++)); do
    if body="$(curl "${curl_args[@]}" "${url}" 2>/dev/null)"; then
      if [[ -z "${expected}" || "${body}" == *"${expected}"* ]]; then
        return 0
      fi
    fi
    sleep "${sleep_s}"
  done
  echo "error: ${label} not ready at ${url} after ${tries} attempts" >&2
  return 1
}

# Owned project names receive a random suffix at runtime.
e2e_docker_project_prefixes() {
  printf '%s\n' lycae2e
}

e2e_docker_projects_dir() {
  printf '%s\n' "${LYCAON_E2E_PROJECTS_DIR:-${PW_ARTIFACT_ROOT:-${TMPDIR:-/tmp}}/e2e-projects}"
}

e2e_ps() {
  TZ=UTC0 LC_ALL=C ps "$@"
}

e2e_process_started_at() {
  e2e_ps -p "$1" -o lstart= 2>/dev/null | sed 's/^[[:space:]]*//; s/[[:space:]]*$//'
}

# Classify a recorded owner PID using ps (never kill -0, which fails with EPERM for another user).
# Outputs: "live", "dead", or "unknown" (when ps itself cannot answer).
e2e_process_status() {
  local pid="$1"
  local expected_started="${2:-}"
  local ps_out ps_err trimmed state current_started
  if ! e2e_ps -p "$$" -o pid= >/dev/null 2>&1; then
    echo "unknown"
    return 0
  fi
  ps_out="$(e2e_ps -p "${pid}" -o stat=,lstart= 2>/dev/null || true)"
  trimmed="$(printf '%s' "${ps_out}" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')"
  if [[ -n "${trimmed}" ]]; then
    state="${trimmed%%[[:space:]]*}"
    current_started="$(printf '%s' "${trimmed#${state}}" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')"
    if [[ "${state}" == Z* ]]; then
      echo "dead"
      return 0
    fi
    if [[ -n "${expected_started}" && -n "${current_started}" && "${current_started}" != "${expected_started}" ]]; then
      echo "dead"
      return 0
    fi
    echo "live"
    return 0
  fi
  ps_err="$(e2e_ps -p "${pid}" -o stat=,lstart= 2>&1 >/dev/null || true)"
  if [[ -n "${ps_err}" ]]; then
    echo "unknown"
    return 0
  fi
  echo "dead"
}

e2e_docker_persist_project() {
  local project="$1"
  local state_dir="${LYCAON_E2E_STATE_DIR:-}"
  local projects_dir owner_pid started
  [[ -n "${project}" ]] || return 0
  if [[ -n "${state_dir}" ]]; then
    printf '%s\n' "${project}" >"${state_dir}/docker-project"
  fi
  projects_dir="$(e2e_docker_projects_dir)"
  mkdir -p "${projects_dir}"
  owner_pid="${LYCAON_E2E_OWNER_PID:-$$}"
  started="$(e2e_process_started_at "${owner_pid}" || true)"
  {
    printf 'pid=%s\n' "${owner_pid}"
    printf 'started=%s\n' "${started}"
    printf 'state_dir=%s\n' "${state_dir}"
    printf 'compose_file=%s\n' "${LYCAON_E2E_COMPOSE_FILE:-}"
  } >"${projects_dir}/${project}"
}

e2e_docker_read_persisted_project() {
  local state_dir="${LYCAON_E2E_STATE_DIR:-}"
  [[ -n "${state_dir}" && -f "${state_dir}/docker-project" ]] || return 1
  tr -d '[:space:]' <"${state_dir}/docker-project"
}

# Tear down one project and its named volumes. Preserves project records on failure.
e2e_docker_teardown_project() {
  local compose_file="$1"
  local project="$2"
  local projects_dir persisted rc=0
  [[ -n "${compose_file}" && -n "${project}" ]] || return 0
  if ! command -v docker >/dev/null 2>&1; then
    echo "error: e2e-docker-teardown cannot stop project=${project} (docker unavailable); keeping project record" >&2
    return 1
  fi
  echo "e2e-docker-teardown: project=${project}" >&2
  docker compose -f "${compose_file}" -p "${project}" down -v --remove-orphans || rc=$?
  if ((rc != 0)); then
    echo "error: e2e-docker-teardown failed for project=${project} (exit ${rc}); keeping project record" >&2
    return "${rc}"
  fi
  projects_dir="$(e2e_docker_projects_dir)"
  rm -f "${projects_dir}/${project}"
  if [[ -n "${LYCAON_E2E_STATE_DIR:-}" && -f "${LYCAON_E2E_STATE_DIR}/docker-project" ]]; then
    persisted="$(e2e_docker_read_persisted_project || true)"
    if [[ "${persisted}" == "${project}" ]]; then
      rm -f "${LYCAON_E2E_STATE_DIR}/docker-project"
    fi
  fi
  return 0
}

# Purge only own projects and registered projects whose owning run is confirmed gone.
# Live and unknown projects stay untouched and are listed on stderr.
e2e_docker_purge_orphan_projects() {
  local root="$1"
  local e2e_compose="${root}/lycaon/test/fixtures/e2e/docker-compose.e2e.yml"
  local projects_dir own_project proj prefix matched record_file
  local rec_pid rec_started rec_state_dir rec_compose current_started
  local status=0

  if ! e2e_docker_available; then
    return 0
  fi

  projects_dir="$(e2e_docker_projects_dir)"
  own_project="${LYCAON_E2E_DOCKER_PROJECT:-}"
  if [[ -z "${own_project}" ]]; then
    own_project="$(e2e_docker_read_persisted_project || true)"
  fi

  while IFS= read -r proj; do
    [[ -z "${proj}" ]] && continue
    matched=0
    for prefix in $(e2e_docker_project_prefixes); do
      if [[ "${proj}" == "${prefix}"* ]]; then
        matched=1
        break
      fi
    done
    ((matched == 1)) || continue

    if [[ -n "${own_project}" && "${proj}" == "${own_project}" ]]; then
      e2e_docker_teardown_project "${e2e_compose}" "${proj}" || status=1
      continue
    fi

    record_file="${projects_dir}/${proj}"
    if [[ ! -f "${record_file}" ]]; then
      echo "e2e-docker-purge: keeping unknown project=${proj}" >&2
      continue
    fi

    rec_pid=""
    rec_started=""
    rec_state_dir=""
    rec_compose=""
    while IFS='=' read -r k v; do
      case "${k}" in
        pid) rec_pid="${v}" ;;
        started) rec_started="${v}" ;;
        state_dir) rec_state_dir="${v}" ;;
        compose_file) rec_compose="${v}" ;;
      esac
    done <"${record_file}"

    if [[ "${rec_pid}" =~ ^[0-9]+$ ]] && ((rec_pid > 1)); then
      local owner_status
      owner_status="$(e2e_process_status "${rec_pid}" "${rec_started}")"
      case "${owner_status}" in
        live)
          echo "e2e-docker-purge: keeping live project=${proj} pid=${rec_pid}" >&2
          continue
          ;;
        unknown)
          echo "e2e-docker-purge: keeping unknown project=${proj} pid=${rec_pid}" >&2
          continue
          ;;
        dead)
          e2e_docker_teardown_project "${rec_compose:-${e2e_compose}}" "${proj}" || status=1
          continue
          ;;
      esac
    fi

    if [[ -n "${rec_state_dir}" && ! -d "${rec_state_dir}" ]]; then
      e2e_docker_teardown_project "${rec_compose:-${e2e_compose}}" "${proj}" || status=1
      continue
    fi

    echo "e2e-docker-purge: keeping unknown project=${proj}" >&2
  done < <(docker compose ls -a --format '{{.Name}}' 2>/dev/null || true)

  return "${status}"
}
