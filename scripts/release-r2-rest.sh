# Listings establish object existence while GET misses may remain cached.

r2_rest_require_env() {
  : "${R2_BUCKET:?missing R2_BUCKET}"
  if [[ "${RELEASE_R2_TRANSPORT:-}" == s3 ]]; then
    : "${R2_S3_ENDPOINT:?missing R2_S3_ENDPOINT}"
    : "${AWS_ACCESS_KEY_ID:?missing AWS_ACCESS_KEY_ID}"
    : "${AWS_SECRET_ACCESS_KEY:?missing AWS_SECRET_ACCESS_KEY}"
    return
  fi
  : "${CLOUDFLARE_ACCOUNT_ID:?missing CLOUDFLARE_ACCOUNT_ID}"
  : "${CLOUDFLARE_API_TOKEN:?missing CLOUDFLARE_API_TOKEN}"
}

r2_rest_file_md5() {
  python3 -c 'import hashlib, sys; print(hashlib.md5(open(sys.argv[1], "rb").read()).hexdigest())' "$1"
}

r2_rest_object_stat() {
  local key="$1"
  r2_rest_require_env
  if [[ "${RELEASE_R2_TRANSPORT:-}" == s3 ]]; then
    python3 "$(dirname "${BASH_SOURCE[0]}")/release_storage/s3.py" stat "${key}"
    return
  fi
  curl --silent --show-error --connect-timeout 10 --max-time 30 --get \
    --data-urlencode "prefix=${key}" \
    --data-urlencode "per_page=20" \
    -H "Authorization: Bearer ${CLOUDFLARE_API_TOKEN}" \
    "https://api.cloudflare.com/client/v4/accounts/${CLOUDFLARE_ACCOUNT_ID}/r2/buckets/${R2_BUCKET}/objects" \
    | python3 -c '
import json, sys
key = sys.argv[1]
doc = json.load(sys.stdin)
if not isinstance(doc, dict) or doc.get("success") is not True:
    sys.stderr.write("error: R2 list failed: %s\n" % json.dumps(doc.get("errors") if isinstance(doc, dict) else doc))
    raise SystemExit(1)
if "result" not in doc or doc["result"] is None:
    sys.stderr.write("error: R2 list missing result\n")
    raise SystemExit(1)
result = doc["result"]
if isinstance(result, dict):
    has_objects = "objects" in result
    has_keys = "keys" in result
    if has_objects and has_keys:
        if (not isinstance(result["objects"], list)
                or not isinstance(result["keys"], list)
                or result["objects"] != result["keys"]):
            sys.stderr.write("error: R2 list returned conflicting objects and keys\n")
            raise SystemExit(1)
        result = result["objects"]
    elif has_objects:
        result = result["objects"]
    elif has_keys:
        result = result["keys"]
    else:
        sys.stderr.write("error: R2 list result object missing objects/keys\n")
        raise SystemExit(1)
if not isinstance(result, list):
    sys.stderr.write("error: R2 list returned an invalid shape\n")
    raise SystemExit(1)
if "result_info" in doc:
    info = doc["result_info"]
    if not isinstance(info, dict):
        sys.stderr.write("error: R2 list returned an invalid result_info\n")
        raise SystemExit(1)
    if "is_truncated" in info and type(info["is_truncated"]) is not bool:
        sys.stderr.write("error: R2 list returned a non-boolean is_truncated\n")
        raise SystemExit(1)
    if "cursor" in info and info["cursor"] is not None and not isinstance(info["cursor"], str):
        sys.stderr.write("error: R2 list returned an invalid cursor\n")
        raise SystemExit(1)
else:
    info = None
for obj in result:
    if not isinstance(obj, dict) or not isinstance(obj.get("key"), str) or not obj["key"]:
        sys.stderr.write("error: R2 list returned an invalid entry\n")
        raise SystemExit(1)
    if obj["key"] == key:
        json.dump(obj, sys.stdout)
        raise SystemExit(0)
if info is not None:
    if info.get("is_truncated") is True:
        sys.stderr.write("error: R2 list truncated before establishing absence\n")
        raise SystemExit(1)
    if info.get("cursor"):
        sys.stderr.write("error: R2 list returned ambiguous pagination cursor\n")
        raise SystemExit(1)
' "${key}"
}

r2_rest_etag() {
  python3 -c 'import json, sys
raw = sys.stdin.read().strip()
if not raw:
    raise SystemExit(0)
obj = json.loads(raw)
etag = str(obj.get("etag") or "").strip().strip("\"")
print(etag)
'
}

r2_rest_get() {
  local key="$1" output="$2"
  r2_rest_require_env
  if [[ "${RELEASE_R2_TRANSPORT:-}" == s3 ]]; then
    python3 "$(dirname "${BASH_SOURCE[0]}")/release_storage/s3.py" get "${key}" "${output}"
    return
  fi
  curl --silent --show-error --connect-timeout 10 --max-time 30 --output "${output}" --write-out '%{http_code}' \
    -H "Authorization: Bearer ${CLOUDFLARE_API_TOKEN}" \
    "https://api.cloudflare.com/client/v4/accounts/${CLOUDFLARE_ACCOUNT_ID}/r2/buckets/${R2_BUCKET}/objects/${key}"
}

# R2's S3 API takes multipart uploads past wrangler's 300 MiB limit. Its
# credentials derive from the API token: the token ID is the access key and
# the token's SHA-256 is the secret.
r2_s3_require_env() {
  r2_rest_require_env
  command -v aws >/dev/null || { echo "error: aws CLI required for large R2 objects" >&2; return 1; }
  local id="" scope
  for scope in "accounts/${CLOUDFLARE_ACCOUNT_ID}" "user"; do
    id="$(curl --silent --show-error --connect-timeout 10 --max-time 30 \
      -H "Authorization: Bearer ${CLOUDFLARE_API_TOKEN}" \
      "https://api.cloudflare.com/client/v4/${scope}/tokens/verify" \
      | python3 -c 'import json, sys
doc = json.load(sys.stdin)
print((doc.get("result") or {}).get("id", "") if doc.get("success") else "")')"
    [[ -n "${id}" ]] && break
  done
  [[ -n "${id}" ]] || { echo "error: cannot resolve the Cloudflare API token ID for R2 S3 access" >&2; return 1; }
  local secret
  secret="$(printf '%s' "${CLOUDFLARE_API_TOKEN}" | python3 -c 'import hashlib, sys; print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())')"
  [[ -n "${GITHUB_ACTIONS:-}" ]] && echo "::add-mask::${secret}"
  export AWS_ACCESS_KEY_ID="${id}" AWS_SECRET_ACCESS_KEY="${secret}"
  export AWS_DEFAULT_REGION=auto AWS_EC2_METADATA_DISABLED=true
  # R2 rejects the CLI's default checksum headers on multipart parts.
  export AWS_REQUEST_CHECKSUM_CALCULATION=when_required AWS_RESPONSE_CHECKSUM_VALIDATION=when_required
  R2_S3_ENDPOINT="https://${CLOUDFLARE_ACCOUNT_ID}.r2.cloudflarestorage.com"
}

r2_rest_file_sha256() {
  python3 -c 'import hashlib, sys
digest = hashlib.sha256()
with open(sys.argv[1], "rb") as handle:
    for chunk in iter(lambda: handle.read(1 << 20), b""):
        digest.update(chunk)
print(digest.hexdigest())' "$1"
}

# Prints "<bytes> <sha256 metadata>" for an existing object.
r2_s3_object_identity() {
  aws s3api head-object --endpoint-url "${R2_S3_ENDPOINT}" --bucket "${R2_BUCKET}" --key "$1" \
    --query '[ContentLength, Metadata.sha256]' --output text
}
