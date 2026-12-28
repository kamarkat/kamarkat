#!/usr/bin/env bash
# ADR-108 amendment 2026-12-25 (published apps, and an app calling its application cross-origin): a public record
# serves a static export at its host's root, republishing keeps the host, a live workload is never public, and the
# application's appHosts route grants CORS to its own app hosts only, with no cookie and no platform identity.
#
# Isolated: its own state directory; only the artifact cache is shared.
#
#   KAKT=./bin/kakt scripts/validate/emu/108-published-apps.sh
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KAKT="${KAKT:-kakt}"
WORK="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/kakt-pubapp-XXXXXX")" && pwd -P)"
CACHE="${KAKT_EMU_CACHE:-$(python3 -c 'import sys,os; print(os.path.expanduser("~/Library/Caches/kakt-emu/cache" if sys.platform == "darwin" else "~/.cache/kakt-emu/cache"))')}"
export KAKT_EMU_STATE_DIR="$WORK/state"
mkdir -p "$KAKT_EMU_STATE_DIR"
ln -s "$CACHE" "$KAKT_EMU_STATE_DIR/cache"
cleanup() {
    "$KAKT" emu down --name pubapp >/dev/null 2>&1 || true
    [[ -n "${KEEP:-}" ]] && echo "     kept $WORK" || rm -rf "$WORK"
}
trap cleanup EXIT

out=$(python3 "$HERE/108-published-apps.py" "$WORK" "$KAKT" 2>&1) || true
fails=0
while IFS= read -r line; do
    case "$line" in
        OK*)  echo "  ✅ ${line#OK	}" ;;
        BAD*) echo "  ❌ ${line#BAD	}"; fails=$((fails + 1)) ;;
        *)    echo "     $line" ;;
    esac
done <<< "$out"
grep -q '^DONE' <<< "$out" || { echo "  ❌ the validation did not finish"; fails=$((fails + 1)); }
[[ $fails -eq 0 ]]
