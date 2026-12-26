#!/usr/bin/env bash
# Validate relative markdown links, heading anchors and named files under docs/, and links
# into docs/ from the AGENTS.md files, READMEs, and shipped config.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

cd "${ROOT}/lycaon"
go run ./cmd/doc-link-check -root "${ROOT}"
echo "doc links OK" >&2
