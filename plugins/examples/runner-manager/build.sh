#!/usr/bin/env bash
# Pack the plugin directory into a .fleetplugin archive.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
OUT="${1:-$REPO/dist/runner-manager.fleetplugin}"
mkdir -p "$(dirname "$OUT")"
rm -rf "$HERE/dist"
"$REPO/scripts/pack-plugin.sh" "$HERE" "$OUT"
