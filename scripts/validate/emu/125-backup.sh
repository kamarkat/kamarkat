#!/usr/bin/env bash
# ADR-125: coordinated backup and staged restore in `kakt emu`, end to end, while an
# application keeps writing. Runs in its own state directory, so it neither sees nor
# touches any other instance; the shared download cache is reused read-only.
#
# Needs `kakt emu fetch postgres|s3|observability|backup` first, with curl and
# kubectl on PATH. An rclone
# `local` remote stands in for the consumer's cloud storage.
#
#   KAKT=./bin/kakt scripts/validate/emu/125-backup.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KAKT="${KAKT:-kakt}"
WORK="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/kakt-backup-XXXXXX")" && pwd -P)"
CACHE="${KAKT_EMU_CACHE:-$(python3 -c 'import sys,os; print(os.path.expanduser("~/Library/Caches/kakt-emu/cache" if sys.platform == "darwin" else "~/.cache/kakt-emu/cache"))')}"
export KAKT_EMU_STATE_DIR="$WORK/state"
mkdir -p "$KAKT_EMU_STATE_DIR"
ln -s "$CACHE" "$KAKT_EMU_STATE_DIR/cache"
cleanup() {
    for n in source restored; do "$KAKT" emu down --name "$n" >/dev/null 2>&1 || true; done
    [[ -n "${KEEP:-}" ]] && echo "     kept $WORK" || rm -rf "$WORK"
}
trap cleanup EXIT

out=$(python3 "$HERE/125-backup.py" "$WORK" "$KAKT" "$HERE/125-backup-writer.py" 2>&1) || true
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
