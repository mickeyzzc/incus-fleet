#!/usr/bin/env bash
# Pack the plugin directory into a .fleetplugin archive.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
OUT="${1:-$REPO/dist/gitea-runner.fleetplugin}"
mkdir -p "$(dirname "$OUT")"
# The image is built separately; never ship a local dist/ directory inside the package.
rm -rf "$HERE/dist"
"$REPO/scripts/pack-plugin.sh" "$HERE" "$OUT"