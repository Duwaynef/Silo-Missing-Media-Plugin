#!/usr/bin/env bash
# Usage: scripts/generate-index.sh <tag>   (e.g. v0.2.1)
# Sanity-checks dist/plugin-linux-amd64, then writes index.json (or $INDEX_OUT)
# with cmd/gen-index, which encodes the manifest the way Silo decodes it.
set -euo pipefail

TAG="${1:?usage: $0 <tag>}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST="$ROOT/dist"
OUT="${INDEX_OUT:-$ROOT/index.json}"

"$DIST/plugin-linux-amd64" manifest >/dev/null
cd "$ROOT"
go run ./cmd/gen-index -tag "$TAG" -manifest "$ROOT/manifest.json" -checksums "$DIST/checksums.txt" -out "$OUT"
