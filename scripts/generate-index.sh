#!/usr/bin/env bash
# Usage: scripts/generate-index.sh <tag>   (e.g. v0.1.0)
# Validates dist/plugin-linux-amd64 manifest; reads $ROOT/manifest.json and dist/checksums.txt, writes index.json.
set -euo pipefail

TAG="${1:?usage: $0 <tag>}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST="$ROOT/dist"
OUT="${INDEX_OUT:-$ROOT/index.json}"
REPO_URL="https://github.com/Duwaynef/Silo-Missing-Media-Plugin"
BASE="$REPO_URL/releases/download/$TAG"

sum() {
  local s
  s="$(awk -v f="$1" '$2==f || $2=="*"f {print $1}' "$DIST/checksums.txt")"
  [[ "$s" =~ ^[0-9a-f]{64}$ ]] || { echo "missing checksum for $1" >&2; exit 1; }
  echo "$s"
}

AMD="$(sum plugin-linux-amd64)"
ARM="$(sum plugin-linux-arm64)"
"$DIST/plugin-linux-amd64" manifest >/dev/null
MANIFEST="$(jq --arg tag "$TAG" '.version = ($tag | sub("^v"; "")) | del(.checksum)' "$ROOT/manifest.json")"

TMP="$(mktemp "$OUT.XXXXXX")"
trap 'rm -f "$TMP"' EXIT

jq -n \
  --argjson manifest "$MANIFEST" \
  --arg repo "$REPO_URL" --arg base "$BASE" --arg amd "$AMD" --arg arm "$ARM" '
  {plugins: [{
    manifest: $manifest,
    repo_url: $repo,
    checksums_url: "\($base)/checksums.txt",
    binaries: {
      "linux/amd64": {url: "\($base)/plugin-linux-amd64", checksum: $amd},
      "linux/arm64": {url: "\($base)/plugin-linux-arm64", checksum: $arm}
    }
  }]}' > "$TMP"

jq -e '.plugins[0].manifest.plugin_id and .plugins[0].manifest.presentation and (.plugins[0].manifest | has("checksum") | not)' "$TMP" >/dev/null
mv "$TMP" "$OUT"
trap - EXIT
echo "wrote $OUT"
