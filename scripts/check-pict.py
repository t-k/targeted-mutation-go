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
READERS = ("os.ReadFile(", "os.Open(", "loadPICTTable(")


def strip_comments(source):
    """Remove // and /* */ comments while keeping string and rune literals intact."""
    out, i = [], 0
    while i < len(source):
        if source.startswith("//", i):
            i = source.find("\n", i)
            i = len(source) if i < 0 else i
        elif source.startswith("/*", i):
            i = source.find("*/", i + 2)
            i = len(source) if i < 0 else i + 2
        elif source[i] in "\"'`":
            j = skip_literal(source, i)
            out.append(source[i:j])
            i = j
        else:
            out.append(source[i])
            i += 1
    return "".join(out)


def skip_literal(source, i):
    quote, j = source[i], i + 1
    while j < len(source) and source[j] != quote:
        j += 2 if quote != "`" and source[j] == "\\" else 1
    return j + 1


def call_arguments(source, start):
    """Return the argument text of the call whose opening parenthesis is at start - 1."""
    depth, i = 1, start
    while i < len(source) and depth:
        if source[i] in "\"'`":
            i = skip_literal(source, i)
            continue
        depth += {"(": 1, ")": -1}.get(source[i], 0)
        i += 1
    return source[start:i - 1]


def literals(arguments):
    return re.findall(r'"((?:[^"\\\n]|\\.)*)"|`([^`]*)`', arguments)


def reads_table(source, table):
    """A test reads the table through loadPICTTable(t, "<table>"), or through os.ReadFile or
    os.Open of "../../verification/pict/<table>" or filepath.Join(..., "verification", "pict", "<table>")."""
    for reader in READERS:
        for match in re.finditer(re.escape(reader), source):
            arguments = call_arguments(source, match.end())
            values = [a or b for a, b in literals(arguments)]
            if reader == "loadPICTTable(":
                if table in values:
                    return True
            elif any(value.endswith("verification/pict/" + table) for value in values):
                return True
            elif table in values and "verification" in values and "pict" in values:
                return True
    return False


test_sources = [
    strip_comments(path.read_text())
    for path in repository.glob("**/*_test.go")
    if not ({".git", "docs.local", ".worktree", "testdata"} & set(path.relative_to(repository).parts))
]
for model in sorted(root.glob("*.pict")):
    # A table that no test reads is not exercised, so its pair coverage proves nothing.
    if not any(reads_table(source, model.stem + ".tsv") for source in test_sources):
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
