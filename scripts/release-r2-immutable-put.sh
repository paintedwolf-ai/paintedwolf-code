#!/usr/bin/env bash
# Create a versioned object once or accept identical bytes.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=release-r2-rest.sh
source "${SCRIPT_DIR}/release-r2-rest.sh"

KEY=""
FILE=""
CONTENT_TYPE="application/octet-stream"
CACHE_CONTROL="public, max-age=31536000, immutable"
WRANGLER=(bunx wrangler@4.115.0)

usage() {
  echo "Usage: release-r2-immutable-put.sh --key KEY --file PATH [--content-type TYPE] [--cache-control VALUE]" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --key) KEY="${2:-}"; shift 2 ;;
    --file) FILE="${2:-}"; shift 2 ;;
    --content-type) CONTENT_TYPE="${2:-}"; shift 2 ;;
    --cache-control) CACHE_CONTROL="${2:-}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "error: unknown argument: $1" >&2; usage ;;
  esac
done

[[ -n "${KEY}" && -n "${FILE}" ]] || usage
[[ -f "${FILE}" ]] || { echo "error: immutable source not found: ${FILE}" >&2; exit 1; }
[[ "${KEY}" != /* && "${KEY}" != */ && "${KEY}" != *..* && "${KEY}" != *//* ]] || {
  echo "error: immutable key must be a normalized relative path" >&2
  exit 1
}
r2_rest_require_env
if [[ "${RELEASE_R2_TRANSPORT:-}" == s3 ]]; then
  exec python3 "${SCRIPT_DIR}/release_storage/s3.py" immutable "${KEY}" "${FILE}" \
    --content-type "${CONTENT_TYPE}" --cache-control "${CACHE_CONTROL}"
fi

emit_immutable_conflict() {
  python3 -c 'import json, sys; print(json.dumps({"code": "immutable_object_conflict", "key": sys.argv[1]}, sort_keys=True))' "${KEY}" >&2
  exit 65
}

# Objects past wrangler's limit go through R2's S3 API; their identity is the
# SHA-256 recorded in object metadata, since multipart ETags are not MD5s.
WRANGLER_MAX_BYTES=$((300 * 1024 * 1024))
FILE_BYTES="$(wc -c < "${FILE}" | tr -d ' ')"
if (( FILE_BYTES > WRANGLER_MAX_BYTES )); then
  r2_s3_require_env
  LOCAL_SHA256="$(r2_rest_file_sha256 "${FILE}")"
  existing_stat="$(r2_rest_object_stat "${KEY}")" || {
    echo "error: failed to inspect existing R2 object ${KEY}" >&2
    exit 1
  }
  if [[ -n "${existing_stat}" ]]; then
    identity="$(r2_s3_object_identity "${KEY}")" || {
      echo "error: failed to inspect metadata for existing R2 object ${KEY}" >&2
      exit 1
    }
    verdict=0
    python3 -c '
import sys
raw, expected_bytes, expected_sha = sys.argv[1], sys.argv[2], sys.argv[3].lower()
lines = raw.splitlines()
if len(lines) != 1:
    sys.stderr.write("error: incomplete metadata for existing R2 object\n")
    raise SystemExit(1)
parts = lines[0].split("\t")
if len(parts) != 2:
    sys.stderr.write("error: incomplete metadata for existing R2 object\n")
    raise SystemExit(1)
remote_bytes, remote_sha = parts[0].strip(), parts[1].strip()
if not remote_bytes.isdigit():
    sys.stderr.write("error: missing or invalid ContentLength for existing R2 object\n")
    raise SystemExit(1)
if int(remote_bytes) != int(expected_bytes):
    raise SystemExit(65)
if len(remote_sha) != 64 or any(ch not in "0123456789abcdefABCDEF" for ch in remote_sha):
    sys.stderr.write("error: missing or invalid sha256 metadata for existing R2 object\n")
    raise SystemExit(1)
if remote_sha.lower() != expected_sha:
    raise SystemExit(65)
raise SystemExit(0)
' "${identity}" "${FILE_BYTES}" "${LOCAL_SHA256}" || verdict=$?
    if [[ "${verdict}" -eq 0 ]]; then
      echo "release-r2-put: ${KEY} already contains identical bytes — ok" >&2
      exit 0
    elif [[ "${verdict}" -eq 65 ]]; then
      emit_immutable_conflict
    fi
    exit 1
  fi
  aws s3 cp "${FILE}" "s3://${R2_BUCKET}/${KEY}" --endpoint-url "${R2_S3_ENDPOINT}" \
    --content-type "${CONTENT_TYPE}" --cache-control "${CACHE_CONTROL}" \
    --metadata "sha256=${LOCAL_SHA256}" --only-show-errors
  identity="$(r2_s3_object_identity "${KEY}")" || {
    echo "error: failed to verify metadata for uploaded R2 object ${KEY}" >&2
    exit 1
  }
  [[ "${identity}" == "${FILE_BYTES}"$'\t'"${LOCAL_SHA256}" ]] || {
    echo "error: immutable R2 object ${KEY} differs immediately after upload (${identity})" >&2
    exit 1
  }
  echo "release-r2-put: created and verified ${KEY} (${FILE_BYTES} bytes)" >&2
  exit 0
fi

WORKDIR="$(mktemp -d "${TMPDIR:-/tmp}/release-r2-put.XXXXXX")"
cleanup() { rm -rf "${WORKDIR}"; }
trap cleanup EXIT
EXISTING="${WORKDIR}/existing"
LOCAL_MD5="$(r2_rest_file_md5 "${FILE}")"

existing_stat="$(r2_rest_object_stat "${KEY}")" || {
  echo "error: failed to inspect existing R2 object ${KEY}" >&2
  exit 1
}
if [[ -n "${existing_stat}" ]]; then
  existing_etag="$(printf '%s' "${existing_stat}" | r2_rest_etag)" || {
    echo "error: failed to inspect ETag for existing R2 object ${KEY}" >&2
    exit 1
  }
  if [[ ! "${existing_etag}" =~ ^[0-9a-fA-F]{32}$ ]]; then
    echo "error: missing or non-MD5 ETag for existing R2 object ${KEY}" >&2
    exit 1
  fi
  existing_etag_lower="$(printf '%s' "${existing_etag}" | tr '[:upper:]' '[:lower:]')"
  if [[ "${existing_etag_lower}" == "${LOCAL_MD5}" ]]; then
    echo "release-r2-put: ${KEY} already contains identical bytes — ok" >&2
    exit 0
  fi
  emit_immutable_conflict
fi

# Serialized callers make the list-before-write check authoritative.
"${WRANGLER[@]}" r2 object put "${R2_BUCKET}/${KEY}" \
  --file "${FILE}" --content-type "${CONTENT_TYPE}" \
  --cache-control "${CACHE_CONTROL}" --remote

verify_etag=""
for _ in $(seq 1 30); do
  verify_stat="$(r2_rest_object_stat "${KEY}")" || {
    echo "error: failed to verify uploaded R2 object ${KEY}" >&2
    exit 1
  }
  verify_etag="$(printf '%s' "${verify_stat}" | r2_rest_etag | tr '[:upper:]' '[:lower:]')" || {
    echo "error: failed to inspect ETag for uploaded R2 object ${KEY}" >&2
    exit 1
  }
  [[ "${verify_etag}" == "${LOCAL_MD5}" ]] && break
  sleep 1
done
[[ "${verify_etag}" == "${LOCAL_MD5}" ]] || {
  echo "error: R2 list did not show ${KEY} with matching bytes after upload" >&2
  exit 1
}

verify_status="$(r2_rest_get "${KEY}" "${EXISTING}")" || {
  echo "error: transport failure verifying immutable R2 object ${KEY}" >&2
  exit 1
}
case "${verify_status}" in
  200)
    cmp -s "${FILE}" "${EXISTING}" || {
      echo "error: immutable R2 object ${KEY} differs immediately after upload" >&2
      exit 1
    }
    ;;
  404)
    # The listing binds the checksum while GET may still return a cached miss.
    ;;
  *)
    echo "error: R2 returned HTTP ${verify_status} verifying immutable object ${KEY}" >&2
    exit 1
    ;;
esac
echo "release-r2-put: created and verified ${KEY}" >&2
