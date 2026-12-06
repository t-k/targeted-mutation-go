#!/usr/bin/env python3
"""Run go test -json, report how long each package took, and warn before a package nears the timeout.

Usage: go-test-timing.py [--timeout 20m] [--warn-ratio 0.6] [go test arguments...]

$GO selects the go command. -count=1 is added unless a -count is given, because cached
results carry no timing.

The exit status is the exit status of go test. Output of failing tests and packages
is printed in full; passing output is dropped. Each package whose elapsed time is at
least warn-ratio of the timeout gets a GitHub Actions warning annotation, and the
timing table is appended to $GITHUB_STEP_SUMMARY when it is set.
"""

import argparse
import json
import os
import re
import subprocess
import sys


def duration_seconds(text):
    units = {"h": 3600, "m": 60, "s": 1, "ms": 0.001}
    if text == "0":
        return 0.0
    parts = re.findall(r"(\d+(?:\.\d+)?)(h|ms|m|s)", text)
    if not parts or "".join(number + unit for number, unit in parts) != text:
        raise SystemExit(f"unsupported duration {text!r}")
    return sum(float(number) * units[unit] for number, unit in parts)


parser = argparse.ArgumentParser()
parser.add_argument("--timeout", default="20m")
parser.add_argument("--warn-ratio", type=float, default=0.6)
options, go_arguments = parser.parse_known_args()
limit = duration_seconds(options.timeout)

# A cached result reports the original run's elapsed time as ~0s, so timing is only
# meaningful for fresh runs: add -count=1 unless the caller chose a -count.
if not any(argument == "-count" or argument.startswith("-count=") for argument in go_arguments):
    go_arguments.insert(0, "-count=1")
command = [os.environ.get("GO", "go"), "test", "-json", f"-timeout={options.timeout}", *go_arguments]
print("+ " + " ".join(command), flush=True)
process = subprocess.Popen(command, stdout=subprocess.PIPE, text=True, encoding="utf-8", errors="replace")
buffered = {}
elapsed = {}
results = {}
for line in process.stdout:
    try:
        event = json.loads(line)
    except json.JSONDecodeError:
        # Build errors and other non-JSON lines go straight through.
        sys.stdout.write(line)
        continue
    package = event.get("Package", "")
    key = (package, event.get("Test", ""))
    action = event.get("Action")
    if action == "build-output":
        # Compiler diagnostics: print them as they come so a build failure shows its cause.
        sys.stdout.write(event.get("Output", ""))
    elif action == "output":
        buffered.setdefault(key, []).append(event.get("Output", ""))
    elif action in ("pass", "fail", "skip"):
        output = buffered.pop(key, [])
        if action == "fail":
            sys.stdout.write("".join(output))
        if not event.get("Test"):
            elapsed[package] = event.get("Elapsed", 0.0)
            results[package] = action
            print(f"{action}\t{package}\t{elapsed[package]:.1f}s", flush=True)
status = process.wait()
for (package, test), output in buffered.items():
    # A package that panicked or timed out may never report pass or fail for a test.
    if status != 0:
        sys.stdout.write("".join(output))

rows = sorted(elapsed.items(), key=lambda item: -item[1])
table = ["| package | result | elapsed | share of timeout |", "| --- | --- | ---: | ---: |"]
for package, seconds in rows:
    # -timeout=0 disables the limit, so there is no share to report or warn about.
    share = seconds / limit if limit > 0 else None
    shown = f"{share:.0%}" if share is not None else "n/a"
    table.append(f"| {package} | {results[package]} | {seconds:.1f}s | {shown} |")
    if share is not None and share >= options.warn_ratio:
        print(
            f"::warning title=Slow package::{package} took {seconds:.0f}s, "
            f"{share:.0%} of the {options.timeout} timeout (warning at {options.warn_ratio:.0%})",
            flush=True,
        )
print("\n".join(table))
summary = os.environ.get("GITHUB_STEP_SUMMARY")
if summary:
    with open(summary, "a", encoding="utf-8") as handle:
        handle.write(f"### go test {' '.join(go_arguments)}\n\n" + "\n".join(table) + "\n\n")
sys.exit(status)
