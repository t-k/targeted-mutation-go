#!/usr/bin/env python3
"""The tests must reject each selected mutation of a critical decision in a separate Go overlay.

Each mutation site is a source fragment that must occur exactly once in its file, so
the check keeps working when unrelated lines move and fails loudly when the
fragment itself changes. A mutant names the package and the -run pattern of the
tests that must kill it, so the check stays fast without running whole packages.
Pass mutant names as arguments to check only those.
"""

import json
from pathlib import Path
import subprocess
import sys
import tempfile


root = Path(__file__).resolve().parents[1]

# name: (file, package, -run pattern or None for every test, before, after)
mutants = {
    "operator mask": (
        "internal/analysis/analysis.go", "./internal/analysis", None,
        "c.Op.Mask()^original.Mask()", "c.Op.Mask()&original.Mask()",
    ),
    "signed rank": (
        "internal/analysis/analysis.go", "./internal/analysis", None,
        "uint64(value) ^ (1 << 63)", "uint64(value)",
    ),
    "inclusive threshold": (
        "internal/analysis/analysis.go", "./internal/analysis", None,
        "low = seen.Below + 1", "low = seen.Below",
    ),
    "adjacent equality": (
        "internal/analysis/analysis.go", "./internal/analysis", None,
        "if checksNeighbor && seen.Flags&Equal != 0 {", "if false {",
    ),
    "negation catalog": (
        "internal/analysis/analysis.go", "./internal/analysis", None,
        'candidates = append(candidates, Candidate{Kind: "negation", Op: op.Negate(), Pivot: pivot})', "",
    ),
    "masked hole step": (
        "internal/analysis/analysis.go", "./internal/analysis", None,
        "return (x & ^(lowMask | bit)) | (^forbidden & lowMask)", "return x & ^(lowMask | bit)",
    ),
    "checkpoint latest generation must be committed": (
        "internal/checkpoint/journal.go", "./internal/checkpoint", "^TestGenerationReadLatest$",
        "if latestOnly && committedGen[maxGen] {", "if latestOnly {",
    ),
    "checkpoint latest generation filter": (
        "internal/checkpoint/journal.go", "./internal/checkpoint", "^TestGenerationReadLatest$",
        "if latestOnly && latestGen[key] != maxGen {", "if false {",
    ),
}


def run(name, file, package, pattern, before, after):
    source = root / file
    original = source.read_text()
    if original.count(before) != 1:
        raise SystemExit(f"{name}: expected exactly one mutation site in {file}")
    with tempfile.TemporaryDirectory(prefix="tmt-go-self-") as temporary:
        overlay = Path(temporary) / "overlay.json"
        changed = Path(temporary) / source.name
        changed.write_text(original.replace(before, after, 1))
        overlay.write_text(json.dumps({"Replace": {str(source): str(changed)}}))
        command = ["go", "test", "-count=1", f"-overlay={overlay}"]
        if pattern:
            command.append(f"-run={pattern}")
        command.append(package)
        result = subprocess.run(
            command, cwd=root, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=300,
        )
        if result.returncode != 1 or "--- FAIL: Test" not in result.stdout or "[build failed]" in result.stdout:
            raise SystemExit(f"{name}: mutant was not killed by a test\n{result.stdout}")
        print(f"{name}: killed")


selected = sys.argv[1:] or list(mutants)
unknown = [name for name in selected if name not in mutants]
if unknown:
    raise SystemExit(f"unknown mutants: {unknown}")
for name in selected:
    run(name, *mutants[name])
