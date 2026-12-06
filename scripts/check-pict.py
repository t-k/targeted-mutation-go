#!/usr/bin/env python3
"""Check mandatory PICT rows, pair coverage against the exhaustive model, and that a Go test reads each table."""

from itertools import combinations
from pathlib import Path
import re
import subprocess


def rows(text):
    return [tuple(line.split("\t")) for line in text.splitlines() if line]


def pairs(table):
    return {pair for row in table for pair in combinations(enumerate(row), 2)}


repository = Path(__file__).resolve().parents[1]
root = repository / "verification/pict"
# Line comments are dropped so that a comment naming a table does not count as a reader.
test_sources = [
    re.sub(r"^\s*//.*$", "", path.read_text(), flags=re.M)
    for path in repository.glob("**/*_test.go")
    if not ({".git", "docs.local", ".worktree", "testdata"} & set(path.relative_to(repository).parts))
]
# A reader is a call to os.ReadFile, os.Open or loadPICTTable whose arguments, on the
# same line, contain the table's file name as a string literal (possibly inside
# filepath.Join).
READER = r'(?:os\.ReadFile|os\.Open|loadPICTTable)\([^\n;]*?"(?:[^"\n]*/)?{}"'
for model in sorted(root.glob("*.pict")):
    # A table that no test reads is not exercised, so its pair coverage proves nothing.
    reference = re.compile(READER.format(re.escape(model.stem + ".tsv")))
    if not any(reference.search(source) for source in test_sources):
        raise SystemExit(f"{model.name}: no *_test.go reads {model.stem}.tsv")
    header, *test_rows = rows(model.with_suffix(".tsv").read_text())
    seed_header, *seeds = rows(model.with_suffix(".seed.tsv").read_text())
    full_header, *combinations_found = rows(
        subprocess.check_output(["pict", str(model), "/o:max"], text=True)
    )
    if header != seed_header or header != full_header:
        raise SystemExit(f"{model.name}: inconsistent column order")
    if not set(seeds) <= set(test_rows):
        raise SystemExit(f"{model.name}: required rows missing")
    if not set(test_rows) <= set(combinations_found):
        raise SystemExit(f"{model.name}: impossible rows in test table")
    expected = pairs(combinations_found)
    if pairs(test_rows) != expected:
        raise SystemExit(f"{model.name}: missing valid pairs")
    print(f"{model.name}: {len(test_rows)} rows cover {len(expected)} valid pairs and {len(seeds)} required rows")
