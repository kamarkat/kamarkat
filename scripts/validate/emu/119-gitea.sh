#!/usr/bin/env bash
# ADR-119: capabilities.gitea runs a real Gitea, with declared accounts, organisations,
# repositories and tokens, that keeps its state and leaves nothing behind.
#
# Isolated: its own state directory; only the artifact cache is shared.
# Needs `kakt emu fetch gitea`.
#
#   KAKT=./bin/kakt scripts/validate/emu/119-gitea.sh
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KAKT="${KAKT:-kakt}"
WORK="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/kakt-gitea-XXXXXX")" && pwd -P)"
CACHE="${KAKT_EMU_CACHE:-$(python3 -c 'import sys,os; print(os.path.expanduser("~/Library/Caches/kakt-emu/cache" if sys.platform == "darwin" else "~/.cache/kakt-emu/cache"))')}"
export KAKT_EMU_STATE_DIR="$WORK/state"
mkdir -p "$KAKT_EMU_STATE_DIR"
ln -s "$CACHE" "$KAKT_EMU_STATE_DIR/cache"
cleanup() {
    "$KAKT" emu down --name forge >/dev/null 2>&1 || true
    [[ -n "${KEEP:-}" ]] && echo "     kept $WORK" || rm -rf "$WORK"
}
trap cleanup EXIT

out=$(python3 "$HERE/119-gitea.py" "$WORK" "$KAKT" 2>&1) || true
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
