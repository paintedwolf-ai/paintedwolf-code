#!/usr/bin/env bash
# Stage the same decision release the host embeds.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=artifact-paths.sh
source "${ROOT}/scripts/artifact-paths.sh"
ENGINE_ROOT="${1:?usage: stage-decide-heads.sh <engine-root>}"
MANIFEST="${ROOT}/lycaon/config/packs/painted-wolf/platform/host/decision-release.json"
HEADS="${BIALY_HEADS_DIR:-$(python3 "${ROOT}/scripts/stage-decide-heads.py" --cache-dir --manifest "${MANIFEST}")}"
python3 "${ROOT}/scripts/stage-decide-heads.py" \
  --manifest "${MANIFEST}" \
  --source "${HEADS}" \
  --destination "${ENGINE_ROOT}/decide/heads"
