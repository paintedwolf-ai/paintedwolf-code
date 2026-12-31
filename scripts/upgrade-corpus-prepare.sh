#!/usr/bin/env bash
# Prepare the versioned upgrade fixture and record its schema revision as released.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="$(tr -d '[:space:]' < "${ROOT}/VERSION")"
CORPUS="${ROOT}/lycaon/testdata/upgrade-corpus"
OUT="${CORPUS}/${VERSION}"
LEDGER="${ROOT}/lycaon/internal/db/released-baselines.json"

if [[ $# -ne 0 ]]; then
  echo "usage: upgrade-corpus-prepare.sh" >&2
  exit 2
fi
if [[ -e "${OUT}" || -L "${OUT}" ]]; then
  echo "error: output already exists: ${OUT}" >&2
  exit 1
fi

# shellcheck source=scripts/artifact-paths.sh
source "${ROOT}/scripts/artifact-paths.sh"
SIDECAR="${PW_BUILD_DIR}/lycaon-dev"
mkdir -p "${CORPUS}"
STAGING="$(mktemp -d "${CORPUS}/.prepare.XXXXXX")"
trap 'rm -rf "${STAGING}"' EXIT
bash "${ROOT}/scripts/upgrade-corpus-seed.sh" --out "${STAGING}/corpus" --sidecar "${SIDECAR}"
"${SIDECAR}" diagnostics schema-release-record > "${STAGING}/record.json"
python3 - "${VERSION}" "${STAGING}/corpus" "${OUT}" "${STAGING}/record.json" "${LEDGER}" "${CORPUS}/candidate" <<'PYCODE'
import json
import os
from pathlib import Path
import shutil
import sys
version, source, destination, record_path, ledger, candidate = sys.argv[1], *map(Path, sys.argv[2:])
manifest = json.loads((source / 'MANIFEST.json').read_text())
if manifest.get('app_version') != version:
    raise SystemExit(f"corpus app_version={manifest.get('app_version')}; want {version}")
record = json.loads(record_path.read_text())
identity = {'revision': record.get('revision'), 'shape': record.get('shape')}
if manifest.get('schema_identity') != identity:
    raise SystemExit(f"corpus schema {manifest.get('schema_identity')} differs from the engine's {identity}")
released = json.loads(ledger.read_text())
listed = [entry for entry in released if entry.get('revision') == identity['revision']]
if listed and listed[0] != record:
    raise SystemExit(f"schema revision {identity['revision']} is already released as {listed[0]}; advance SchemaVersion")
if destination.exists() or destination.is_symlink():
    raise SystemExit(f"output already exists: {destination}")
# Record the released revision before moving the fixture into place so a failed
# ledger write leaves the destination absent and retries cleanly.
if not listed:
    staged = ledger.with_name(ledger.name + '.prepare')
    try:
        staged.write_text(json.dumps(released + [record], indent=2) + '\n')
        os.replace(staged, ledger)
    except Exception:
        staged.unlink(missing_ok=True)
        raise
os.rename(source, destination)
if candidate.is_dir() and not candidate.is_symlink():
    shutil.rmtree(candidate)
PYCODE
echo "prepared versioned release corpus: ${OUT}" >&2
