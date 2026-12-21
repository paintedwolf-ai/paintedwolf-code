#!/usr/bin/env bash
# Resilient file download helper with bounded transient-only retries,
# Retry-After budget enforcement, atomic staging, and optional SHA-256 check.
#
# Usage:
#   scripts/lib/download.sh [options] --url URL --output FILE
#   scripts/lib/download.sh [options] URL FILE
#
# Or source this file and call `download_file [options] --url URL --output FILE`.
# shellcheck shell=bash

_dl_usage() {
  cat >&2 <<'EOF'
Usage: download.sh [options] --url URL --output FILE
       download.sh [options] URL FILE

Options:
  -u, --url URL              Source URL to download
  -o, --output FILE          Destination path (staged atomically via sibling temp file)
  -H, --header HEADER        Extra HTTP header (repeatable)
  --sha256 HEX               Expected SHA-256 hex digest (verified before atomic move)
  --max-filesize BYTES       Maximum allowed file size in bytes
  --connect-timeout SECS     Connect timeout per attempt in seconds (default: 20)
  --speed-time SECS          Stall detection window in seconds (default: 30; 0 disables)
  --speed-limit BPS          Minimum bytes/sec over --speed-time (default: 1024)
  --max-time SECS            Overall wall-clock budget in seconds (default: 300)
  --max-attempts N           Maximum total attempts within budget (default: 4)
  --retry-delay SECS         Base backoff delay in seconds (default: 1; 0 disables delay)
  --no-location              Do not follow HTTP redirects
  -h, --help                 Show this help
EOF
}

_dl_sha256_hex() {
  local path="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "${path}" | awk '{print tolower($1)}'
  else
    shasum -a 256 "${path}" | awk '{print tolower($1)}'
  fi
}

_dl_file_size() {
  local path="$1"
  stat -c %s "${path}" 2>/dev/null || stat -f %z "${path}"
}

_dl_is_positive_int() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]]
}

_dl_is_nonneg_int() {
  [[ "$1" =~ ^[0-9]+$ ]]
}

# Strip credentials, query strings, and fragments before logging any target.
_dl_safe_target() {
  local raw="$1" fallback="$2"
  local stripped="${raw%%#*}"
  stripped="${stripped%%\?*}"
  if [[ "${stripped}" == *"://"* ]]; then
    local scheme="${stripped%%://*}"
    local rest="${stripped#*://}"
    local authority="${rest%%/*}"
    local path=""
    if [[ "${rest}" == *"/"* ]]; then
      path="/${rest#*/}"
    fi
    if [[ "${authority}" == *"@"* ]]; then
      authority="${authority##*@}"
    fi
    if [[ "${scheme}" == "file" ]]; then
      printf '%s\n' "${fallback}"
    else
      printf '%s://%s%s\n' "${scheme}" "${authority}" "${path}"
    fi
  else
    printf '%s\n' "${fallback}"
  fi
}

_dl_is_transient_http() {
  case "$1" in
    408|429|500|502|503|504) return 0 ;;
    *) return 1 ;;
  esac
}

# Only clearly transient transport, timeout, stream, and HTTP/2 reset errors
# are retryable. Certificate, trust, verification, filesize, and permanent
# protocol errors (including 35, 51, 58, 59, 60, 63, 66, 77, 80, 82, 83, 90, 91)
# fail fast on the first attempt.
_dl_is_transient_curl_exit() {
  case "$1" in
    6|7|18|28|52|55|56|92) return 0 ;;
    *) return 1 ;;
  esac
}

# Extract the final Retry-After header value (in non-negative integer seconds).
# Returns 1 when no valid Retry-After header is present.
_dl_parse_retry_after() {
  local hdr_file="$1"
  [[ -s "${hdr_file}" ]] || return 1
  local raw
  raw="$(awk '
    {
      if (tolower($0) ~ /^[[:space:]]*retry-after[[:space:]]*:/) {
        line = $0
        sub(/^[^:]*:[[:space:]]*/, "", line)
        sub(/\r$/, "", line)
        sub(/[[:space:]]+$/, "", line)
        val = line
      }
    }
    END { if (val != "") print val }
  ' "${hdr_file}")"
  [[ -n "${raw}" ]] || return 1
  if [[ "${raw}" =~ ^[0-9]+$ ]]; then
    raw="${raw#"${raw%%[!0]*}"}"
    printf '%s\n' "${raw:-0}"
    return 0
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 - "${raw}" <<'PY' 2>/dev/null || return 1
import email.utils
import math
import sys
import time

dt = email.utils.parsedate_to_datetime(sys.argv[1])
if dt is None:
    sys.exit(1)
delta = dt.timestamp() - time.time()
print(max(0, int(math.ceil(delta))))
PY
    return 0
  fi
  return 1
}

# Compute bounded exponential backoff with equal jitter (capped at 30s).
_dl_compute_backoff() {
  local attempt="$1" base_delay="$2"
  local rand_val="${RANDOM:-16384}"
  awk -v attempt="${attempt}" \
      -v base="${base_delay}" \
      -v cap="30" \
      -v r="${rand_val}" '
    BEGIN {
      if (base <= 0) {
        print "0"
        exit
      }
      delay = base * (2 ^ (attempt - 1))
      if (delay > cap) delay = cap
      factor = 0.75 + ((r % 1000) / 2000.0)
      delay = delay * factor
      if (delay > cap) delay = cap
      printf "%.3f\n", delay
    }
  '
}

# Compare arbitrary-length non-negative integer strings without 64-bit overflow.
_dl_uint_ge() {
  local a="$1" b="$2"
  a="${a#"${a%%[!0]*}"}"
  a="${a:-0}"
  b="${b#"${b%%[!0]*}"}"
  b="${b:-0}"
  if (( ${#a} != ${#b} )); then
    (( ${#a} > ${#b} ))
    return
  fi
  [[ "${a}" == "${b}" || "${a}" > "${b}" ]]
}

_dl_ge() {
  awk -v a="$1" -v b="$2" 'BEGIN { exit (a + 0 >= b + 0) ? 0 : 1 }'
}

_dl_gt_zero() {
  awk -v a="$1" 'BEGIN { exit (a + 0 > 0) ? 0 : 1 }'
}

_dl_main() {
  set -euo pipefail

    local url=""
    local output=""
    local sha256_expected=""
    local max_filesize=""
    local connect_timeout="20"
    local speed_time="30"
    local speed_limit="1024"
    local max_time="300"
    local max_attempts="4"
    local retry_delay="1"
    local follow_redirects="1"
    local -a headers=()
    local -a positional=()

    while [[ $# -gt 0 ]]; do
      case "$1" in
        -u|--url)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          url="$2"; shift 2 ;;
        -o|--output)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          output="$2"; shift 2 ;;
        -H|--header)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          headers+=("$2"); shift 2 ;;
        --sha256)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          sha256_expected="$2"; shift 2 ;;
        --max-filesize)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          max_filesize="$2"; shift 2 ;;
        --connect-timeout)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          connect_timeout="$2"; shift 2 ;;
        --speed-time)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          speed_time="$2"; shift 2 ;;
        --speed-limit)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          speed_limit="$2"; shift 2 ;;
        --max-time)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          max_time="$2"; shift 2 ;;
        --max-attempts)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          max_attempts="$2"; shift 2 ;;
        --retry-delay)
          [[ $# -ge 2 ]] || { echo "download: $1 requires a value" >&2; exit 2; }
          retry_delay="$2"; shift 2 ;;
        --no-location)
          follow_redirects="0"; shift ;;
        -h|--help)
          _dl_usage; exit 0 ;;
        --)
          shift
          while [[ $# -gt 0 ]]; do
            positional+=("$1")
            shift
          done
          ;;
        -*)
          echo "download: unsupported option: $1" >&2
          exit 2
          ;;
        *)
          positional+=("$1")
          shift
          ;;
      esac
    done

    if [[ -z "${url}" && ${#positional[@]} -ge 1 ]]; then
      url="${positional[0]}"
    fi
    if [[ -z "${output}" && ${#positional[@]} -ge 2 ]]; then
      output="${positional[1]}"
    fi
    if [[ ${#positional[@]} -gt 2 ]]; then
      echo "download: too many positional arguments" >&2
      exit 2
    fi
    if [[ -z "${url}" || -z "${output}" ]]; then
      echo "download: --url and --output are required" >&2
      exit 2
    fi
    if ! _dl_is_positive_int "${connect_timeout}"; then
      echo "download: --connect-timeout must be a positive integer" >&2
      exit 2
    fi
    if ! _dl_is_nonneg_int "${speed_time}"; then
      echo "download: --speed-time must be a non-negative integer" >&2
      exit 2
    fi
    if ! _dl_is_nonneg_int "${speed_limit}"; then
      echo "download: --speed-limit must be a non-negative integer" >&2
      exit 2
    fi
    if ! _dl_is_positive_int "${max_time}"; then
      echo "download: --max-time must be a positive integer" >&2
      exit 2
    fi
    if ! _dl_is_positive_int "${max_attempts}"; then
      echo "download: --max-attempts must be a positive integer" >&2
      exit 2
    fi
    if ! _dl_is_nonneg_int "${retry_delay}"; then
      echo "download: --retry-delay must be a non-negative integer" >&2
      exit 2
    fi
    if [[ -n "${max_filesize}" ]] && ! _dl_is_positive_int "${max_filesize}"; then
      echo "download: --max-filesize must be a positive integer" >&2
      exit 2
    fi
    if [[ -n "${sha256_expected}" ]]; then
      sha256_expected="$(printf '%s' "${sha256_expected}" | tr '[:upper:]' '[:lower:]')"
      if [[ ! "${sha256_expected}" =~ ^[0-9a-f]{64}$ ]]; then
        echo "download: --sha256 must be a 64-character hex digest" >&2
        exit 2
      fi
    fi

    local out_dir out_base target_label url_lower
    out_dir="$(dirname "${output}")"
    out_base="$(basename "${output}")"
    target_label="$(_dl_safe_target "${url}" "${out_base}")"
    url_lower="$(printf '%s' "${url}" | tr '[:upper:]' '[:lower:]')"
    mkdir -p "${out_dir}"

    local _dl_tmp_file="" _dl_hdr_file="" _dl_code_file="" _dl_child_pid=""
    _dl_cleanup() {
      if [[ -n "${_dl_tmp_file}" ]]; then
        rm -f "${_dl_tmp_file}"
      fi
      if [[ -n "${_dl_hdr_file}" ]]; then
        rm -f "${_dl_hdr_file}"
      fi
      if [[ -n "${_dl_code_file}" ]]; then
        rm -f "${_dl_code_file}"
      fi
    }
    _dl_on_signal() {
      local sig="$1" code="$2"
      if [[ -n "${_dl_child_pid}" ]]; then
        kill "-${sig}" "${_dl_child_pid}" 2>/dev/null || true
        wait "${_dl_child_pid}" 2>/dev/null || true
        _dl_child_pid=""
      fi
      _dl_cleanup
      trap - EXIT INT TERM HUP
      exit "${code}"
    }
    trap '_dl_cleanup' EXIT
    trap '_dl_on_signal INT 130' INT
    trap '_dl_on_signal TERM 143' TERM
    trap '_dl_on_signal HUP 129' HUP

    _dl_tmp_file="$(mktemp "${out_dir}/.${out_base}.download.XXXXXX")"
    _dl_hdr_file="$(mktemp "${TMPDIR:-/tmp}/pw-download-hdr.XXXXXX")"
    _dl_code_file="$(mktemp "${TMPDIR:-/tmp}/pw-download-code.XXXXXX")"

    local attempt=1
    local last_rc=1
    SECONDS=0

    while (( attempt <= max_attempts )); do
      local elapsed="${SECONDS}"
      local remaining=$(( max_time - elapsed ))
      if (( remaining <= 0 )); then
        echo "download: budget of ${max_time}s exhausted before attempt ${attempt}/${max_attempts} for ${target_label}" >&2
        exit "${last_rc}"
      fi

      local attempt_connect="${connect_timeout}"
      if (( attempt_connect > remaining )); then
        attempt_connect="${remaining}"
      fi

      : > "${_dl_tmp_file}"
      : > "${_dl_hdr_file}"
      : > "${_dl_code_file}"

      local -a curl_args=(
        --fail
        --silent
        --connect-timeout "${attempt_connect}"
        --max-time "${remaining}"
        --dump-header "${_dl_hdr_file}"
        --write-out '%{http_code}'
        --output "${_dl_tmp_file}"
      )
      if [[ "${follow_redirects}" == "1" ]]; then
        curl_args+=(--location)
      fi
      if [[ "${url_lower}" == https://* ]]; then
        curl_args+=(--proto-redir '=https')
      elif [[ "${url_lower}" == http://* ]]; then
        curl_args+=(--proto-redir '=http,https')
      fi
      if (( speed_time > 0 )); then
        curl_args+=(--speed-time "${speed_time}" --speed-limit "${speed_limit}")
      fi
      if [[ -n "${max_filesize}" ]]; then
        curl_args+=(--max-filesize "${max_filesize}")
      fi
      local hdr
      for hdr in ${headers[@]+"${headers[@]}"}; do
        curl_args+=(-H "${hdr}")
      done
      curl_args+=("${url}")

      local curl_rc=0
      # Suppress raw curl stderr so signed URLs or credentials in URLs cannot leak.
      curl "${curl_args[@]}" >"${_dl_code_file}" 2>/dev/null &
      _dl_child_pid=$!
      wait "${_dl_child_pid}" || curl_rc=$?
      _dl_child_pid=""

      local http_code=""
      if [[ -s "${_dl_code_file}" ]]; then
        http_code="$(tr -d '[:space:]' < "${_dl_code_file}")"
      fi

      if (( curl_rc == 0 )); then
        if [[ "${url_lower}" == http://* || "${url_lower}" == https://* ]]; then
          if [[ ! "${http_code}" =~ ^2[0-9][0-9]$ ]]; then
            echo "download: terminal failure (HTTP ${http_code:-unknown}) for ${target_label}; not retrying" >&2
            exit 22
          fi
        fi
        if [[ -n "${max_filesize}" ]]; then
          local actual_bytes
          actual_bytes="$(_dl_file_size "${_dl_tmp_file}")"
          if (( actual_bytes > max_filesize )); then
            echo "download: size cap exceeded for ${target_label} (${actual_bytes} > ${max_filesize} bytes)" >&2
            exit 63
          fi
        fi
        if [[ -n "${sha256_expected}" ]]; then
          local actual_sha
          actual_sha="$(_dl_sha256_hex "${_dl_tmp_file}")"
          if [[ "${actual_sha}" != "${sha256_expected}" ]]; then
            echo "download: sha256 mismatch for ${target_label}" >&2
            echo "  got:  ${actual_sha}" >&2
            echo "  want: ${sha256_expected}" >&2
            exit 1
          fi
        fi
        mv -f "${_dl_tmp_file}" "${output}"
        _dl_tmp_file=""
        exit 0
      fi

      last_rc="${curl_rc}"
      local retryable=0
      local reason="curl exit ${curl_rc}"
      if (( curl_rc == 22 )); then
        reason="HTTP ${http_code:-unknown}"
        if _dl_is_transient_http "${http_code}"; then
          retryable=1
        fi
      elif _dl_is_transient_curl_exit "${curl_rc}"; then
        retryable=1
      fi

      if (( retryable == 0 )); then
        echo "download: terminal failure (${reason}) for ${target_label}; not retrying" >&2
        exit "${curl_rc}"
      fi

      if (( attempt >= max_attempts )); then
        echo "download: failed after ${attempt}/${max_attempts} attempts (${reason}) for ${target_label}" >&2
        exit "${curl_rc}"
      fi

      elapsed="${SECONDS}"
      remaining=$(( max_time - elapsed ))
      if (( remaining <= 0 )); then
        echo "download: budget of ${max_time}s exhausted after attempt ${attempt}/${max_attempts} (${reason}) for ${target_label}" >&2
        exit "${curl_rc}"
      fi

      local delay=""
      local retry_after=""
      if retry_after="$(_dl_parse_retry_after "${_dl_hdr_file}")"; then
        if _dl_uint_ge "${retry_after}" "${remaining}"; then
          echo "download: Retry-After (${retry_after}s) exceeds remaining budget (${remaining}s) for ${target_label}; stopping" >&2
          exit "${curl_rc}"
        fi
        delay="${retry_after}"
      else
        delay="$(_dl_compute_backoff "${attempt}" "${retry_delay}")"
        if _dl_ge "${delay}" "${remaining}"; then
          echo "download: backoff (${delay}s) exceeds remaining budget (${remaining}s) for ${target_label}; stopping" >&2
          exit "${curl_rc}"
        fi
      fi

      echo "download: attempt ${attempt}/${max_attempts} failed (${reason}) for ${target_label}; retrying in ${delay}s" >&2
      if _dl_gt_zero "${delay}"; then
        sleep "${delay}" &
        _dl_child_pid=$!
        wait "${_dl_child_pid}" || true
        _dl_child_pid=""
      fi

      attempt=$(( attempt + 1 ))
    done

  exit "${last_rc}"
}

# Run inside a subshell when sourced so signal and EXIT traps never clobber caller traps.
download_file() {
  ( _dl_main "$@" )
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  _dl_main "$@"
fi
