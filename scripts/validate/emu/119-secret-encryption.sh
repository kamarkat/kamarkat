#!/usr/bin/env bash
# ADR-119 amendment 2026-12-25 §3a: the emulator's API server encrypts Secrets at rest with a per-instance key,
# so a copied etcd directory exposes no credential, and the key survives restarts and backups.
#
# Isolated: its own state directory; only the artifact cache is shared.
#
#   KAKT=./bin/kakt scripts/validate/emu/119-secret-encryption.sh
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KAKT="${KAKT:-kakt}"
WORK="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/kakt-secretenc-XXXXXX")" && pwd -P)"
CACHE="${KAKT_EMU_CACHE:-$(python3 -c 'import sys,os; print(os.path.expanduser("~/Library/Caches/kakt-emu/cache" if sys.platform == "darwin" else "~/.cache/kakt-emu/cache"))')}"
export KAKT_EMU_STATE_DIR="$WORK/state"
mkdir -p "$KAKT_EMU_STATE_DIR"
ln -s "$CACHE" "$KAKT_EMU_STATE_DIR/cache"
cleanup() {
    "$KAKT" emu down --name vault >/dev/null 2>&1 || true
    [[ -n "${KEEP:-}" ]] && echo "     kept $WORK" || rm -rf "$WORK"
}
trap cleanup EXIT

out=$(python3 "$HERE/119-secret-encryption.py" "$WORK" "$KAKT" 2>&1) || true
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
