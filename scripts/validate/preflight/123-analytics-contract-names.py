#!/usr/bin/env python3
"""ADR-123: the names the platform Cube configuration shares with Go are equal.

WHY THIS EXISTS

cube.js and server.js run in Node and can't import Go. They hold the contract's
names (headers, environment, the scope dimension) in one constants block, each
annotated with its Go constant in internal/platform/analytics/contract.go. A
rename on one side only still builds and starts, and then every query is
refused, or the scope filter targets a member that doesn't exist. This pins
each mirrored name to its Go value.

Emits OK/BAD lines for the shell wrapper.
"""
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
GO = [ROOT / "internal/platform/analytics/contract.go", ROOT / "internal/platform/analytics/artefact.go",
      ROOT / "internal/platform/analytics/oci.go", ROOT / "internal/emulator/analytics.go"]
MIRRORS = {
    ROOT / "packages/analytics-cube/cube.js": r"^const ([A-Z_]+) = '([^']*)'; // ([A-Z][A-Za-z]+)",
    ROOT / "packages/analytics-cube/server.js": r"^const ([A-Z_]+) = '([^']*)'; // ([A-Z][A-Za-z]+)",
    ROOT / "scripts/validate/emu/123-analytics.py": r'^([A-Z_]+) = "([^"]*)"  # ([A-Z][A-Za-z]+)$',
}

go = {}
for f in GO:
    go.update(re.findall(r'^\s*([A-Z][A-Za-z]+)\s*=\s*"([^"]*)"', f.read_text(), re.M))
mirrored = 0
for f, pattern in MIRRORS.items():
    for js_name, value, go_name in re.findall(pattern, f.read_text(), re.M):
        mirrored += 1
        if go_name not in go:
            print(f"BAD\t{f.name}: {js_name} names {go_name}, which contract.go doesn't define")
        elif go[go_name] != value:
            print(f"BAD\t{f.name}: {js_name} is {value!r}, but {go_name} is {go[go_name]!r}")
if mirrored < 20:
    print(f"BAD\tonly {mirrored} mirrored names found; a constants block lost its annotations")
else:
    print(f"OK\t{mirrored} names in cube.js, server.js and the emu validation equal their Go constants")
