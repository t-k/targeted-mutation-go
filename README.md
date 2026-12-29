# targeted-mutation-go

[![Go: 1.26+](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg)](#quick-start)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

**Targeted mutation testing for Go**: `targeted-mutation-go` observes the runtime values your tests pass through comparisons, conditions, arithmetic, guards and returned errors, derives adjacent threshold/margin changes and viable mutations that your suite misses, and verifies copyable Go assertions that catch them.

> Other languages: [Rust](https://github.com/t-k/targeted-mutation) · [JavaScript and TypeScript](https://github.com/t-k/targeted-mutation-ts) · [Kotlin](https://github.com/t-k/targeted-mutation-kotlin) · [F\* and Pulse](https://github.com/t-k/targeted-mutation-fstar) · [Python](https://github.com/t-k/targeted-mutation-python) · [Swift](https://github.com/t-k/targeted-mutation-swift) · [C](https://github.com/t-k/targeted-mutation-c)

---

## Why targeted mutation testing?

Conventional Go mutation tools (`gremlins`, `gomutants`, `go-mutants`, `gomu`) apply fixed syntactic rewrites (`>=` → `>`, `+` → `-`, `{ ... }` → `{}`), recompile or re-test per candidate, and report a flat list of `SURVIVED` mutants to diagnose by hand. That workflow leaves three structural gaps:

1. **Syntactic rewrites miss value-level boundary bugs.** Suppose `FreeShipping(price int) bool` checks `price >= 5000`, and tests check `4800` and `5000`. Those two inputs kill `price > 5000` and `price < 5000`—giving a 100% score on conventional boundary operators—yet `price >= 4999` still passes every test. By recording the nearest observed operands and rank distances on each side of a comparison, `targeted-mutation-go` computes the closed interval of undistinguished thresholds (`4801..5000`) or variable-RHS margins (`balance >= price - 1`) in $O(1)$ without an SMT solver or LLM, jumping across impossible bitmask holes to name the exact reachable input.
2. **`SURVIVED` conflates missing inputs with weak assertions.** Along the Reachability–Infection–Propagation–Reveal (RIPR) model, a surviving comparison mutant means either no test passed a distinguishing input (**`INPUT GAP`**) or a comparison result flipped during a test and the suite still passed (**`ASSERTION GAP`**, whether the result was ignored or masked downstream). `targeted-mutation-go` separates the two, isolates up to 32 leaf tests (excluding parent-test setup noise) to identify which ones observed the flipped outcome, and can compile and verify a concrete `if got := ...; got != ...` check against both the original code and the mutant.
3. **Rebuilding per mutant wastes CI time.** Instead of invoking `go test` from scratch for every edit, `targeted-mutation-go` builds **one** instrumented test binary per consumer package via `go test -c -overlay=...`, switches the mutants of the default profile on in it one by one, skips code that no test reaches and replays whose recorded observations prove identical outcomes, and reuses the same binaries in `--full` mode for eligible integer, float, and string operator, literal-step, and boolean-condition mutations.

![Classic Mutation Testing vs. Targeted Mutation Testing](docs/images/classic-vs-targeted.svg)

| Dimension | Conventional Go mutation tools | `targeted-mutation-go` |
| --- | --- | --- |
| **Boundary & margin discovery** | Fixed token swaps (`>=` → `>`) | Synthesizes nearest reachable integer thresholds, variable-RHS margins (`a >= b - 1`), `len`/`cap` bounds, and float boundaries |
| **Builds for probe sites** | Per-mutant rebuild or overlay run | **1 `-overlay` test binary** per consumer package |
| **Replay pruning** | Evaluates every candidate | Skips provably equivalent mutations; runs **only consumer binaries where observations diverge** |
| **Survivor diagnosis** | Generic `SURVIVED` / `LIVED` | Separates **`INPUT GAP`** (missing boundary input) from **`ASSERTION GAP`** (comparison flipped, tests passed) |
| **Verified test suggestions** | Manual diagnosis | `--verify-witnesses` & `--suggest-assertions` compile and verify ready-to-paste Go checks |
| **Pull request review** | Changed-line filter | `--since REV --undo-changes` reverts tracked Git hunks, AST `&&`/`\|\|` terms, and keyed literal fields (`UNTESTED CHANGE`), and detects **`WEAKENED TEST`** regressions |
| **Dependencies** | Tool-specific runners | Stock Go toolchain (`go` + `golang.org/x/tools/go/packages`), **no AI, no SMT solver** |

---

See the [changelog](CHANGELOG.md) for release highlights and migration instructions.

## Quick start

### Requirements & install

- **Go 1.26 or newer** to build `targeted-mutation-go` on **Linux, macOS or Windows** (Windows: probes, source mutations and child-process cleanup via Job Objects are supported; `--network none` is not, and `--after-abnormal-exit` runs through `cmd.exe /d /s /c`) (`GOOS`/`GOARCH` must execute natively on the host; target modules declaring `go 1.18` or newer are supported by probes).
- Run `targeted-mutation-go` only on code you trust: like `go test`, it compiles and executes target packages and tests with your user permissions. `targeted-mutation-go` never modifies target files in your checkout—edits and synthetic files live in temporary `go -overlay` directories. Because tests still execute in their package working directory, `targeted-mutation-go` sets `RAPID_NOFAILFILE=true` by default for test processes (when `RAPID_NOFAILFILE` is unset in the environment) so `pgregory.net/rapid` v1.3.0+ does not leave `.fail` files under `testdata/rapid/` when mutants fail property tests (to re-enable `.fail` files, set `RAPID_NOFAILFILE=false`, not an empty string; `pgregory.net/rapid` v1.2.0 and earlier do not read `RAPID_NOFAILFILE`, so upgrade to v1.3.0+ to suppress `.fail` files). Other files written by your tests (such as golden-file updates) remain in the checkout, so prefer `t.TempDir()` and avoid golden `-update` flags. In Git repositories, `targeted-mutation-go` warns on `stderr` if tests (or another process) create or modify working-tree files during a campaign. Also note that mutations can delete or invert endpoint overrides, URL guards, or dry-run checks (for example, turning a local fake endpoint back into a real cloud endpoint); run with dummy credentials and pass `--network none` on Linux/macOS to restrict test processes to loopback (see the `--network` flag for what each platform still allows).

```sh
# From a local checkout:
go install ./cmd/targeted-mutation-go

# Or once published to a module proxy / VCS:
go install github.com/t-k/targeted-mutation-go/cmd/targeted-mutation-go@latest
```

### 1. Find a missing boundary input (`INPUT GAP`)

Initialize a small Go module (`mkdir demo && cd demo && go mod init example.com/checkout`) with `checkout.go` and `checkout_test.go`:

`checkout.go`:

```go
package checkout

func FreeShipping(price int) bool {
	return price >= 5000
}

func Discount(cents, pct int) int {
	return (cents * pct) / 100
}
```

`checkout_test.go`:

```go
package checkout

import "testing"

func TestFreeShipping(t *testing.T) {
	if FreeShipping(4800) {
		t.Fatal("4800 should not qualify")
	}
	if !FreeShipping(5000) {
		t.Fatal("5000 should qualify")
	}
}

func TestDiscount(t *testing.T) {
	if got := Discount(200, 15); got != 30 {
		t.Fatalf("got %d, want 30", got)
	}
}
```

Run `targeted-mutation-go analyze --verify-witnesses ./...`:

```text
$ targeted-mutation-go analyze --verify-witnesses ./...
INPUT GAP checkout.go:4:15
  expression: price >= 5000
  mutation: price >= 4999 [observed]
  observed-equivalent thresholds: 4801..5000
  add a check for FreeShipping(4999) == false (mutant: true) [verified]
    if got := FreeShipping(4999); got != false {
        t.Fatalf("got %v, want false", got)
    }

3 sites, 1 test binaries, 4 probe replays (1 avoided), 0 source runs, 4 killed, 1 survived, 0 unreached, 0 non-viable, 0 incomplete
$ echo $?
2
```

`price > 5000` and `price < 5000` were killed via the prebuilt test binary, as were the swapped operators of `Discount` (`4 killed`), while `price >= 4999` needed **zero** test replays (`1 avoided`) because the recorded extrema (`4800` and `5000`) already prove survival. With `--verify-witnesses`, the suggested check was compiled and run against both the original (`pass`) and the mutant (`fail`). Adding that check to `TestFreeShipping` and re-running yields `0` gaps and exit code `0`.

### 2. Pinpoint a weak test (`ASSERTION GAP`)

If `TestFreeShipping` calls `_ = FreeShipping(5000)` without asserting its return value, `--suggest-assertions` isolates leaf tests, confirms which test observed the flipped comparison without failing, and verifies the missing assertion:

```text
$ targeted-mutation-go analyze --suggest-assertions ./...
ASSERTION GAP checkout.go:4:15
  expression: price >= 5000
  mutation: price > 5000 [replayed]
  add a check for FreeShipping(5000) == true (mutant: false) [verified]
    if got := FreeShipping(5000); got != true {
        t.Fatalf("got %v, want true", got)
    }
  test packages: example.com/checkout
  tests that observed the change: TestFreeShipping
```

### 3. Catch deeper bugs with source mutations & witnesses (`--full`)

Some bugs live outside comparisons—such as integer truncation when dividing before multiplying in `(cents * pct) / 100`, where `Discount(200, 15)` happens to divide evenly (`200 / 100 * 15 == 30`). Passing `--full --verify-witnesses` runs the full source catalogue alongside comparison probes and synthesizes concrete distinguishing calls for surviving source edits:

```text
$ targeted-mutation-go analyze --full --verify-witnesses --lines checkout.go:8 ./...
SOURCE SURVIVOR checkout.go:8:9
  expression: (cents * pct) / 100
  mutation: ((cents / 100) * pct) [source-replay]
  verified with Discount(10, 10) (original 1, mutant 0)
    package checkout

    import "testing"

    func TestTmtSourceWitness45484083435b9b7bf14404dd(t *testing.T) {
        if got := Discount(10, 10); got != 1 {
            t.Fatalf("got %v, want 1", got)
        }
    }
```

---

## Understanding findings & reports

### Finding statuses

| Finding | Status in JSON | Meaning | What to do |
| --- | --- | --- | --- |
| **`INPUT GAP`** | `input-gap` | Observed operands never separate the mutant from the original. Includes `threshold_interval` and a distinguishing operand, call, or variable-RHS margin when derivable. | Add a test exercising the reported boundary input (pass `--verify-survivors` to replay predicted survivors explicitly). |
| **`ASSERTION GAP`** | `assertion-gap` | The mutant flipped a runtime comparison in the listed consumer package(s), yet every selected test still passed. | Tighten assertions in the tests surfaced by `--suggest-assertions`. |
| **`SOURCE SURVIVOR`** | `source-survivor` | A mutant that is not a comparison threshold (an operator, guard, returned error, order, or any edit of `--full` and `--source-only`) passed the selected test suite, or the recorded observations show that it changes nothing the tests execute. | Add a test covering the mutated behavior (use `--verify-witnesses` or `--suggest-assertions` to synthesize a witness). |
| **`UNTESTED CHANGE`** | `untested-change` | With `--since REV --undo-changes`, reverting a modified tracked Git hunk or AST sub-hunk still passed all selected tests. | Add a regression test that fails against the pre-PR behavior, or silence intentional refactorings with `// tmt:ignore`. |
| **`WEAKENED TEST`** | `weakened-test` | With `--since REV`, tests changed in the working tree now let a mutation survive (or go unreached) that the `REV` tests killed on current production code. | Restore the lost test coverage from `REV`. |
| **`UNREACHED`** | `unreached` | No selected test executed this site, so its mutants were not run (hidden by default; shown with `--show-unreached`). One finding stands for all mutants of a probe site. `--full` reports unreached source edits as `SOURCE SURVIVOR` instead. | Add test coverage that reaches the code path. |
| **`UNTESTED`** | `untested` | A target package had 0 tests executed (neither in the package nor via importers) in `--full` / `--source-only`; source mutations were skipped instead of reporting fake survivors. The default profile counts such code as `UNREACHED`. | Add tests, pass `--test-package importers` (or `<PKG>`), or pass `--require-tests` to fail with exit `1`. |
| **`NON VIABLE`** | `non-viable` | Static Go rules or compiler diagnostics reject the candidate edit (counted in `non_viable`; hidden in text output unless `--show-non-viable` is passed). | No action needed. |
| **`UNSTABLE` / `TIMEOUT` / `BUILD ERROR` / `ERROR` / `NOT EVALUATED` / `AUDIT DISAGREEMENT`** | `unstable`, `timeout`, `build-error`, `error`, `not-evaluated`, `audit-disagreement` | Per-candidate evaluation could not establish a sound verdict (e.g., flaky test inventory, a kill made only by tests that collide with other workers and not rerun serially within the limit, unconfirmed timeout, broken previous test baseline, or `--audit` mismatch). `tests` names the tests that failed during an `UNSTABLE` replay or hung in a `TIMEOUT`. Increments `incomplete` and exits `3`. | Fix test nondeterminism, raise `--timeout` / `--build-timeout`, or inspect `detail`. |

Each evaluated finding carries an `evidence` tag in text (`[...]`) and JSON:
- `observed` — the recorded runtime observations show that the mutant makes no difference in these tests, so they were not run again.
- `replayed` — executed against an instrumented `.test` binary with activation and infection flags confirmed in shared memory.
- `source-replay` — compiled and tested in an isolated per-mutant `go test -overlay` run.
- `coverage-unreached` — not run because baseline `-coverprofile` did not execute the edited lines. The default profile reports `unreached` for an edit without a probe; `--full` compiles it and reports a survivor (pass `--verify-survivors` to force replay; automatically disabled for packages whose tests spawn subprocesses such as `os.Args[0]` re-exec or `package main` + `os/exec`).
- `previous-tests` — compared against test files restored from `--since`.
- `static` — rejected statically without invoking the compiler (for example, emptying a function body whose signature requires return values).

### Impossible-value filtering, inline suppressions & witness synthesis

- **Attainability constraints & hole-jumping:** When the non-constant side of an integer comparison uses bitwise masks (`x & 0xF0`, negative masks like `x & -2`), bit-clear (`x &^ 1`), left shifts (`x << 2`), remainders (`x % 3`, `x % -3`), `len(xs)` / `cap(xs)` (bounded `>= 0`), or nested combinations (`(x & 3) & 8`), the planner computes exact domain bounds and `ZeroBits` and jumps across unreachable holes (`PrevPossible` / `NextPossible`) to propose the nearest reachable threshold (e.g., `(flags & 0xF0) >= 0x20` proposes `16` rather than impossible `31`).
- **Inline suppressions (`// tmt:ignore`):** Place `// tmt:ignore <reason>` or `/* tmt:ignore <reason> */` at the end of a line (or on consecutive standalone comment lines immediately above a statement) to suppress all rules on that line. Narrow suppressions with bracket selectors: `// tmt:ignore[boundary] <reason>`, `// tmt:ignore[condition-constant:true] <reason>` (rule + specific mutation, category such as `string-literal:messages`, or natural alias such as `rounding-mode:math.Ceil` or whitespace-normalized Go expressions like `boundary:x>=5000`), `// tmt:ignore[boolean-operand@15] <reason>` (rule + 1-based column), or `// tmt:ignore[@15] <reason>`. Unknown rule names, unused directives (with available selectors on that line), redundant directives targeting statically auto-suppressed equivalents (such as non-negative `math.Floor`/`math.Trunc`), and directives that also match `killed` mutations emit warnings on `stderr`. Suppressed gaps increment `suppressed` (and `survivor_breakdown.suppressed`) and do not trigger exit code `2`.
- **Near-equivalent hints (`likely_equivalent`):** Surviving gaps matching common near-equivalent patterns (such as half-step `math.Round`/`math.Ceil` on `* 0.5`/`/ 2`, zero-clamp guards, or zero-difference guards without non-zero offsets) are annotated with a rationale, counterexample where applicable, and a copy-pasteable `@col`-scoped `// tmt:ignore[...]` comment instead of being silently auto-suppressed.
- **Comparison witnesses (`--verify-witnesses`):** Synthesizes and verifies direct calls for non-generic package functions whose body returns the comparison directly and whose parameters (up to 8) are basic scalars (`bool`, `string`, numeric types).
- **Assertion attribution (`--suggest-assertions`):** Filters out sites touched during package `init` or `TestMain` (via `-test.run=^$`), attributes parent tests directly when setup before `t.Run` already flips the site (`^TestParent$/^$`) rather than falsely attributing sibling subtests, spends up to **32** trial runs per assertion gap, and verifies a concrete assertion when callable. When there are too many tests to try each one, it runs halves of them together and drops a half that never produces a distinguishing value, so a single matching test among thousands is found within the limit; if many tests match, only the first ones are listed and `detail` says the search is incomplete.
- **Source witnesses (`--verify-witnesses` / `--suggest-assertions`):** Searches up to **80** literal-seeded input combinations (including large integer constants up to $10^9$) across up to **8** surviving AST-screened source edits inside an isolated temporary working directory.

### Exit codes, accounting identities & machine-readable formats

| Exit code | Meaning |
| ---: | --- |
| **`0`** | Complete run with zero unsuppressed test gaps (also `--help`, `version`, and a valid `--list` preview), or a complete run with gaps under `--no-fail-on-gaps` |
| **`1`** | CLI usage error, empty `--test` match, environment/package-discovery error, or ordinary/instrumented baseline failure |
| **`2`** | Complete run (`incomplete == 0`) with at least one unsuppressed gap (`input-gap`, `assertion-gap`, `source-survivor`, `untested-change`, `weakened-test`), unless `--no-fail-on-gaps` is set |
| **`3`** | Run completed with `incomplete > 0` (per-candidate `unstable`, unconfirmed `timeout`, `build-error`, `error`, unconfirmed `--since` previous-test comparison, failed witness verification, or `audit-disagreement`), or the default mode skipped sites because their `go.mod` declares a Go version below 1.18 (`unsupported_go_version`, plus `"evaluation": "unsupported-go-version"` if nothing else was evaluated; pass `--full` or `--source-only`, or leave the module out) |

JSON and JSONL reports of a run contain `timings`, the wall-clock seconds per phase. Phases do not overlap, a phase that did not run is `0`, and `total_seconds` also includes the work between phases:

| Key | Phase |
| --- | --- |
| `discover_seconds` | Package loading, Git scope and checkpoint fingerprint, until the first test starts |
| `baseline_seconds` | Ordinary `go test` baseline |
| `build_seconds` | Instrumented build and instrumented baseline, without the part of the build that ran next to the ordinary baseline (see [how it works](#how-it-works)) |
| `probe_seconds` | Probe replays of comparison mutants |
| `source_seconds` | All other mutants, whether a probe switches them on or they are compiled |
| `recheck_seconds` | Rechecks of parallel verdicts and timeouts |
| `audit_seconds` | `--audit` |
| `previous_tests_seconds` | Comparison with the previous tests (`--since`) |
| `witness_seconds` | `--suggest-assertions` and `--verify-witnesses` |

`--report-only` runs none of these and has no `timings`.

Every evaluated JSON report satisfies three accounting identities (with `timed_out` omitted when `0`):
- `mutants_run == killed + survived` (total evaluated verdicts including observation-pruned and checkpoint-resumed mutants; actual executions are reported in `mutation_replays` and `source_runs`)
- `timed_out <= killed` (probe and source mutations confirmed to exceed the test timeout on recheck are counted as `killed` and `timed_out`; `tests` and `detail`, such as `killed by timeout (hanging: TestPoll)`, name the tests that hung)
- `survived == survivor_breakdown.reported + survivor_breakdown.suppressed`

Format guarantees:
- **Terminal safety:** `text` output and `stderr` strip 7-bit/8-bit ANSI escape sequences (CSI/OSC/DCS/SOS/PM/APC), C0/DEL/C1 control characters, Unicode BiDi directional overrides, and inline line breaks from untrusted project strings, while JSON, JSONL, and SARIF remain lossless. Markdown output applies the same stripping, and its code blocks use fences longer than any backtick run in the snippet.
- **JSON (`--format json`) & JSONL (`--format jsonl`):** Top-level `"schema": 1`. Threshold intervals and witness inputs are base-10 strings to preserve full 64-bit integer precision.
- **Markdown (`--format markdown`):** Renders a summary, per-file gap table, and per-finding details (including `listed`, `incomplete`, `interrupted`, and `baseline-failed` states) with counts matching text output. Combine with `--markdown-summary` to collapse per-gap details inside a `<details>` block for compact PR comments.
- **Inspecting a single finding (`explain`):** Run `targeted-mutation-go explain <id|file:line[:col]> [--from report.json] [--dir DIR]` (or pipe `--format json` / `--format jsonl` output with `--from -`; without `--from`, `explain` never reads `stdin`, so it is safe inside `while read` loops) to inspect a single finding's expression, mutation, witnesses, tests, near-equivalent rationale, and a copy-pasteable `// tmt:ignore[...]` directive. Individually rendered findings in text output (excluding collapsed `UNREACHED FILE` summaries) and the Markdown `Findings` detail section print each finding's stable `id` for direct copy-paste. Each evaluated `analyze` / `baseline` run (regardless of `--format`, excluding `--list` and `--report-only`) invalidates the cached report when it starts and caches its JSON report when it finishes; if the run fails (including baseline failures) or the report cannot be cached, `explain` reports that no report is available instead of showing an older run. Do not run concurrent `analyze` commands for the same `--dir` if you rely on the cache (an older run finishing last can replace a newer run's invalidation). It automatically caches the report (up to 64 MiB) per project directory under the user cache directory (override with `TMT_CACHE_DIR`), so `targeted-mutation-go explain <id>` works immediately after a default text run without re-running; for larger reports, CI artifacts, or sharing across machines, save `--format json` or `--format jsonl` and pass `--from <FILE>`.
- **SARIF 2.1.0 (`--format sarif`):** Emits `%SRCROOT%`-relative URIs (including sibling `go.work` workspace modules), UTF-16 `startColumn` offsets, rule descriptors, `invocations[].executionSuccessful`, and `partialFingerprints["targetedMutationId/v1"]`.
- **Move-resilient finding IDs:** Hashes `(file, rule, expression, mutation, enclosingFuncAndTrimmedLineAnchor, occurrenceInFile, relativeColumn)` so moving a function within its file or inserting lines above it preserves `--baseline` IDs and `--shard` assignments.

---

## Mutation modes & operator catalogue

| Mode | Flags | What runs |
| --- | --- | --- |
| **Targeted** *(default)* | *(none)* | Runs the rules that most often point at a missing test: comparisons with synthesized thresholds and margins, logic, arithmetic, nil and error checks, guards, returned errors, `min`/`max` and order ([list](#targeted-profile-default)). One instrumented binary per consumer package holds all of them, and only mutants that the tests reach and that change something there are run. |
| **Comparisons only** | `--rule boundary --rule negation --rule threshold --rule margin` | The default of v0.12 and earlier: instruments eligible integer comparisons (including `len`/`cap`) and float comparisons (`float32`/`float64`), tests boundary & negation changes, and synthesizes adjacent reachable integer thresholds and variable-RHS margins (`a >= b ± 1`) from runtime observations. |
| **Conventional comparisons** | `--conventional` | Runs syntactic boundary and negation probe mutations without threshold/margin synthesis and without skipping whole mutants predicted to survive (unaffected consumer binaries are still skipped when another consumer diverges). |
| **Full hybrid catalogue** | `--full` | Combines integer, float, and string comparison probes with the full AST source mutation catalogue below, routing probe-compatible operator, literal-step, and boolean edits through prebuilt `.test` binaries before falling back to per-edit overlays. |
| **Source-only** | `--source-only` | Evaluates the full AST mutation catalogue exclusively through isolated per-edit `go test -overlay` runs (supports cgo files and bypasses probe instrumentation). |

### Targeted profile (default)

| Group | Rules | Mutants |
| --- | --- | --- |
| **Comparison** | `boundary`, `negation`, `threshold`, `margin` | `<` ↔ `<=`, `==` ↔ `!=`, the nearest threshold the tests do not tell apart, `a >= b ± 1` |
| | `source-operator:comparison` | `==` ↔ `!=` of pointers, errors (`err != nil`), booleans and structs; boundary and negation of strings; negation of a comparison with a call in it |
| **Logic** | `source-operator:logical`, `boolean-operand` | `&&` ↔ `\|\|`; one operand dropped |
| | `remove-not`, `condition-negation` | `!x` → `x`; `if ok` → `if !(ok)` |
| **Arithmetic** | `source-operator:arithmetic` | `+` ↔ `-`, `*` ↔ `/`, `%` → `*` and the same for `+=`, `-=`, `*=`, `/=`, `%=` |
| **Guards & returns** | `guard-outcome` | Removes the `return`, `break` or `continue` that ends an `if` body |
| | `statement-remove` | Removes the `panic` that ends an `if` body (every statement with `--full`) |
| | `return-nil`, `return-boolean` | `return err` → `return nil` for errors and pointers; `return true` ↔ `return false` |
| **Order & collections** | `min-max` | `min` ↔ `max`, `math.Min` ↔ `math.Max`, `slices.Min` ↔ `slices.Max` and `MinFunc` ↔ `MaxFunc` |
| | `sequence-end` | `xs[0]` ↔ `xs[len(xs)-1]`, `xs[1:]` ↔ `xs[:len(xs)-1]` of slices and strings |
| | `sort-order` | Reverses `sort.Slice`, `sort.Sort`, `sort.Ints`, `slices.Sort`, `slices.SortFunc` and their variants |

When a replacement would bind differently from the original, it is reported as `operator-grouping` with parentheses. Left out are string concatenation, `x + 0` and `x - 0` of integers, `x * 1`, `x / 1`, capacities of `make`, `len(xs)-1` as an index (`sequence-end` covers it), numbers built from `iota`, constants in the literals of arrays, slices and maps, the step of a `for` loop, exits of loops without a condition, and guards after which nothing follows. `--full` has most of them.

Some edits have no probe: constant expressions, code outside functions, functions with a `//go:` directive, operands whose evaluation order a probe could change, booleans of a named type, ordered comparisons of a type parameter that can be a float (NaN), and floating-point arithmetic on processors that fuse a product with a sum (such as arm64, or amd64 with `GOAMD64=v3`). Those are compiled one by one like the edits of `--full`, unless the coverage of the baseline shows that no test executes them.

`--list-rules` prints every rule with its categories. `--rule` selects rules and `--exclude-rule` removes some of the selection; both accept `RULE` or `RULE:CATEGORY` and are repeatable (`rules` and `exclude_rules` in `tmt.toml`). `RULE:CATEGORY` does not match mutants without a category, and a selection that `--exclude-rule` leaves empty is an error:

```sh
# Comparisons only, as before v0.13. No other probe is built.
targeted-mutation-go analyze --rule boundary --rule negation --rule threshold --rule margin ./...

# Everything of the default profile except arithmetic
targeted-mutation-go analyze --exclude-rule source-operator:arithmetic ./...
```

`--comparison boundary`, `--comparison negation` and `--conventional` without `--full` also run comparisons only.

A mutant has the same ID in all profiles, so a baseline written with `--full` also works for the default. `--write-baseline` without `--full` keeps the entries of rules that the default profile covers only in part.

### Source mutation catalogue (`--full` and `--source-only`)

These modes add to the rules above:

| Family | Rules & supported edits |
| --- | --- |
| **Comparisons** | Type-valid relational and equality replacements (`<`, `<=`, `>`, `>=`, `==`, `!=` on ordered types; `==` ↔ `!=` on comparable types) with precedence-preserving grouping variants (`source-operator`, `operator-grouping`) |
| **Arithmetic & bitwise** | `+`, `-`, `*`, `/`, `%` (excluding `+`/`-` → `%`), `&`, `\|`, `^`, `&^`, `<<` ↔ `>>`, compound assignments (`+=`, `-=`, `*=`, `/=`, `%=`, `&=`, `\|=`, `^=`, `&^=`, `<<=`, `>>=`) plus replacement with plain `=`, unary `+` ↔ `-`, unary `^x` → `&x` when type-valid, `++` ↔ `--` |
| **Conditions & control flow** | Logical `&&` ↔ `\|\|`, `&&`/`\|\|` individual operand replacement (`boolean-operand`), unary `!x` → `x` (`remove-not`), `if`/`for` condition forced `true`/`false` (`condition-constant`) and `!(cond)` (`condition-negation`), `break` ↔ `continue`, early `break` in `for ... range` (`range-break`), emptying non-empty blocks (`empty-block`) and `switch`/`select` clauses (`empty-case`) |
| **Literals & returns** | Integer literals `±1` (`integer-step`), float literals `±1.0` (`float-step`), string literals (`""` → `"mutated"`, non-empty → `""`; `string-literal`), `true` ↔ `false` (`boolean-literal`), return value replacements with `true`/`false` (`return-boolean`), `0`/`""`/typed zero (`return-zero`), and `nil` (`return-nil`) |
| **Errors & statements** | Removing the exit of a guard (`guard-outcome`), `err != nil` → `false` (`error-check`), `fmt.Errorf` / `*Errorf` `"%w"` → `"%v"` (`errorf-unwrap`), standalone expression/`defer`/`go`/`<-`/assignment/`++`/`--` statement removal (`statement-remove`), and blanking assignment LHS `x = rhs` → `_ = rhs` (`discard-assignment`) |
| **Standard library & numeric intent** | Built-in `min` ↔ `max`, `math.Min` ↔ `Max`, `slices.Min` ↔ `Max` / `MinFunc` ↔ `MaxFunc` (`min-max`); `math.Floor`/`Ceil`/`Round`/`RoundToEven`/`Trunc` swaps (`rounding-mode`); the other end of a sequence (`sequence-end`) and the reversed sort (`sort-order`); `strings` & `bytes` `HasPrefix`/`HasSuffix` → `Contains` (`affix-contains`), `TrimPrefix` ↔ `TrimSuffix` & `CutPrefix` ↔ `CutSuffix` (`affix-end`), `Index`/`IndexByte`/`IndexAny` ↔ `LastIndex*` (`search-direction`), `Replace(..., 1)` ↔ `ReplaceAll(...)` (`replacement-count`); `slices.Contains`/`Index` 2–8 element scalar literal pruning (`slice-element-remove`); `(a * b) / c` → `((a / c) * b)` and `(a * (b / c))` (`integer-rounding-order`) |

Operator coverage and verdicts were validated against **Gremlins 0.6.0**, **gomutants 0.7.3**, **gomu 0.3.0**, and **go-mutants 0.1.2** on a recorded peer fixture (`benchmarks/peer_parity.py`)—see [benchmarks/README.md](benchmarks/README.md).

---

## Pull requests & CI workflows

### Minimal CI setup

Adopt `targeted-mutation-go` incrementally in two steps: record existing gaps once, then block only newly introduced gaps in pull requests with a collapsible Markdown summary and `--require-reached` to guard against misconfigured scopes:

```sh
# 1. Record existing gaps once and commit .tmt-baseline.json:
targeted-mutation-go baseline --out .tmt-baseline.json --full ./...

# 2. In CI (e.g. GitHub Actions), gate pull requests with a collapsible Markdown summary:
targeted-mutation-go analyze --full --require-reached --baseline .tmt-baseline.json --format markdown --markdown-summary ./... > tmt-summary.md
```

### Common recipes

```sh
# Pull request gate: changed lines, hunk/sub-hunk reverts, weakened-test detection, and assertion suggestions
base=$(git merge-base HEAD origin/main)
targeted-mutation-go analyze --full --suggest-assertions --since "$base" --undo-changes ./...

# Target specific lines in one package while running integration tests from another package
targeted-mutation-go analyze --lines internal/price/rates.go:40-80 --test-package ./integration/... --test '^TestRates$' ./internal/price

# Incremental adoption: record existing gaps once (exit 0 on complete run), then block only new gaps in CI
targeted-mutation-go baseline --out .tmt-baseline.json --full ./...
targeted-mutation-go analyze --full --baseline .tmt-baseline.json --format sarif ./... > tmt.sarif

# Or create a baseline via analyze --write-baseline under `set -e` (exit 2 means gaps were recorded):
rc=0
targeted-mutation-go analyze --full --write-baseline .tmt-baseline.json ./... || rc=$?
if [ "$rc" -ne 0 ] && [ "$rc" -ne 2 ]; then exit "$rc"; fi

# Deterministic 4-way CI sharding (preview candidates with --list, or evaluate shard 0 of 4)
targeted-mutation-go analyze --full --shard 0/4 --format jsonl ./...

# Resumable long campaign with crash-safe checkpoint journal and probe-vs-source self-audit
# Re-running with the same --checkpoint resumes and evaluates only remaining candidates.
targeted-mutation-go analyze --full --checkpoint .tmt-campaign.jsonl --audit 5 ./...

# Render a JSON report from an existing (or interrupted) checkpoint without re-running tests
targeted-mutation-go analyze --checkpoint .tmt-campaign.jsonl --report-only --format json

# Narrow heavy importers explicitly instead of running every slow integration importer
targeted-mutation-go analyze --full --test-package ./internal/platform --test-package ./internal/httpapi ./internal/platform
```

### Project configuration (`tmt.toml`)

Place a `tmt.toml`, `.config/tmt.toml` or `.tmt.toml` in `--dir`. It is loaded automatically unless `--no-config` or `--config <FILE>` is passed; more than one of them is an error. Relative paths in it are relative to `--dir`, or to the directory of the file with `--config`. Strings follow TOML 1.1 basic-string escapes and integers accept `_` separators and `0x`/`0o`/`0b` prefixes. Explicit CLI flags and positional package patterns always override the file:

```toml
# Settings for targeted-mutation-go may stand at the top level or in [go].
[go]
patterns = ["./internal/..."]
full = true
jobs = 4
timeout = "30s"
format = "sarif"
baseline = ".tmt-baseline.json"
skip_test = "^TestFlaky$"
exclude_rules = [
  "negation",
  "empty-block",
]
```

One file can serve all TMT tools of a project. A key in `[go]` replaces the same key at the top level, wherever the section stands. The sections of the other tools (`[rust]`, `[c]`, `[kotlin]`, `[swift]`, `[python]`, `[ts]` and `[fstar]`, with their subsections) are ignored, and any other section is an error, as is a second `[go]`. Unknown keys at the top level and in `[go]` are errors too, so keep settings that only another tool knows in its section. `[analyze]` is the older spelling of the top level and still works. Below, "`.tmt.toml`: `key`" names the key of an option in any of these files.

### How `--since` and `--undo-changes` work on pull requests

- **Diff-scoped findings (`--since REV`):** Restricts ordinary findings and summary counters to full AST spans intersecting changed lines in tracked `.go` files plus untracked `.go` files (intersected with `--lines` when both are given).
- **Hunk & sub-hunk reversion (`--undo-changes`):** For modified tracked production `.go` files (excluding newly added `/dev/null` files and untracked files), restores each changed Git hunk to `REV`. Where an edited expression retains a byte-exact surrounding prefix or suffix anchor against `REV`, multi-addition edits are also split into independent AST sub-hunks—removing individual added `&&` / `||` clauses and added `Key: Value` fields in composite literals—reporting `UNTESTED CHANGE` if the suite still passes.
- **Weakened-test detection (`--since REV`):** When any selected `*_test.go` file or package `testdata/` file was modified, added, or deleted since `REV` (even if an entire test package directory was deleted), `targeted-mutation-go` first verifies once whether the `REV` tests and Git-tracked `testdata/` still build and pass against the current production code before evaluating unchanged mutations. If production `.go` code changed in the repository (including deleted or `git mv`-moved files outside the target pattern) and the `REV` test suite fails to build or pass without timing out, unchanged-line weakened-test checks are skipped up front (`weakened_checks.skipped_reason = "incompatible_previous_tests"`); if production `.go` code is untouched and the `REV` suite fails (or if the `REV` baseline times out), unconfirmed candidates remain `not-evaluated` (exit `3`). When compatible, the verified `REV` baseline is reused to check surviving and newly unreached unchanged mutations, reporting any mutant that `REV` tests killed as `WEAKENED TEST` and recording `weakened_tests` (unsuppressed `weakened-test` findings in `findings`) plus `weakened_checks` (`evaluated`, `weakened` detected before `--baseline` suppression, `incomplete`, `pending_comparison`, `unevaluated`, `skipped_reason`) across `text`, `json`, `jsonl`, `markdown`, and `sarif`. Pass `--no-weakened-tests` (`.tmt.toml`: `no_weakened_tests = true`) to restrict `--since` strictly to changed lines.

### CLI option reference

Flags and package patterns may appear in any order (`targeted-mutation-go analyze [flags] [packages...]`; patterns default to `./...`, and `--` ends flag parsing). Long-running phases emit periodic 5-second progress summaries to `stderr` without affecting `stdout`.

#### Target & Scope

| Flag | Default | Description |
| --- | --- | --- |
| `--dir <DIR>` | `.` | Project or Go workspace directory |
| `--config <FILE>` | `tmt.toml`, `.config/tmt.toml` or `.tmt.toml` in `--dir` | Path to a [configuration file](#project-configuration-tmttoml) (CLI flags always override) |
| `--no-config` | `false` | Disable automatic loading of the configuration file (mutually exclusive with `--config`) |
| `--since <REV>` | — | Restrict ordinary findings to lines changed since Git `<REV>` and check modified tests for weakening |
| `--undo-changes` | `false` | Restore modified tracked Go hunks and matched AST sub-hunks to `--since` (requires `--since`) |
| `--no-weakened-tests` | `false` | Skip checking unchanged code for weakened tests when `--since` is set (`.tmt.toml`: `no_weakened_tests`) |
| `--lines <SPEC>` | — | Restrict mutations to `FILE`, `FILE:LINE`, or `FILE:FROM-TO` (repeatable; intersects `--since`) |
| `--test-package <PKG>` | target patterns | Independent Go package pattern(s) to execute as the test suite (repeatable; pass `importers` to automatically select module packages with tests that import the target, printing per-package baseline durations and a rough cost estimate to `stderr`; pass explicit `--test-package` flags to exclude slow integration importers) |
| `--require-tests` | `false` | Fail with exit code `1` if target sites/candidates exist but `0` runnable tests run (including all-skipped test selections; otherwise emits a warning on `stderr` and reports `untested` packages without running futile source mutations) |
| `--require-reached` | `false` | Fail with exit code `1` if `0` runnable tests run, `0` mutation candidates are selected, or `0` target sites are reached (distinct diagnostics per stage) |
| `--test <REGEX>` | — | Filter tests and subtests via Go's `-run` regular expression (errors if zero tests match) |
| `--skip-test <REGEX>` | — | Leave out tests and subtests via Go's `-skip` regular expression, for example `--skip-test '^TestFlaky$'` or `--skip-test '^TestTable$/^slow$'`. Applies to every test run, including both baselines and the previous tests of `--since`, and can be combined with `--test`. Use it for tests that fail, are flaky, or are too slow to run per mutant; mutants only those tests would catch are then reported as gaps. An invalid expression exits with `1` (`.tmt.toml`: `skip_test`) |
| `--tags <TAGS>` | — | Comma-separated Go build tags passed to package loading, builds, and `go test` |
| `--include-generated` | `false` | Also discover mutations in files carrying standard `// Code generated ... DO NOT EDIT.` headers |

#### Mutation Modes & Filtering

| Flag | Default | Description |
| --- | --- | --- |
| `--full` | `false` | Add the full source mutation catalogue to the default profile |
| `--source-only` | `false` | Run the full catalogue exclusively via isolated per-edit source overlays |
| `--conventional` | `false` | Disable threshold/margin synthesis and predicted-survivor whole-mutant skipping (incompatible with `--verify-witnesses`) |
| `--comparison <KIND>` | `all` | Filter comparison probe candidates (`all`, `boundary`, or `negation`); `boundary` and `negation` turn the other rules of the default profile off |
| `--rule <RULE>` | — | Run only this rule, or `RULE:CATEGORY` such as `source-operator:logical` (repeatable). A rule that the selected mode never applies is an error |
| `--list-rules` | `false` | Print the rules of the default profile and of `--full` with their categories, and exit |
| `--exclude-rule <RULE>` | — | Exclude a specific validated rule name, also from the selection of `--rule`, such as `negation`, `margin`, `empty-block`, `integer-step`, or `string-literal:messages` (error/log/panic message literals and `log/slog` attribute keys) (repeatable; unknown names fail with suggestions) |
| `--exclude-file <GLOB>` | — | Skip mutations in files matching `<GLOB>` (a pattern naming an existing file is matched literally first, so `rate[ab].go` excludes only that file when it exists and acts as a glob otherwise; basename match without `/`; `--dir`-relative path match when `/` is present, including leading `./`, with `**` path segments matching zero or more directories; excluded files still compile and run in tests; a pattern that matches no file of the selected packages emits a warning on `stderr`; repeatable; `.tmt.toml`: `exclude_files`) |
| `--list` | `false` | Preview candidate mutations without compiling or running tests (incompatible with `--baseline`, `--write-baseline`, `--checkpoint`, and `--audit`) |

#### Verification & Suggestions

| Flag | Default | Description |
| --- | --- | --- |
| `--verify-survivors` | `false` | Replay comparison mutations whose recorded observations already predict survival |
| `--verify-witnesses` | `false` | Compile and run synthesized witness tests for direct comparison calls and surviving source edits (incompatible with `--conventional`). A gap without a verified call says why in `detail` (`witness not synthesized: ...`), for example because methods and generic functions are not supported. Source witnesses execute the target function with synthesized inputs, so a function is eligible only when it and every same-package function it calls make no calls other than pure builtins, conversions, and an allowlist of pure standard-library packages (`math`, `strings`, `strconv`, `unicode`, `cmp`, `path`, and lexical `path/filepath` functions; functions that write into a slice argument such as `strconv.AppendInt` are excluded), write only to storage they allocated themselves, and pass only function literals or declared pure functions as callbacks; methods and function values make it ineligible. Execution uses a temporary working directory but is not otherwise sandboxed |
| `--witness-package <PKG>` | auto | Target test package for formatting verified witness calls and standalone test snippets (auto-targets external test packages when the source package has no tests) |
| `--suggest-assertions` | `false` | Isolate tests for `ASSERTION GAP`s and verify concrete assertions (also runs source witnesses) |
| `--audit <N>` | `0` | Rebuild up to `<N>` completed probe or batch mutations as individual source edits and verify verdict agreement (requires probe execution; incompatible with `--source-only` and `--list`). The sample is reproducible and alternates between files and rules; JSON lists the checked IDs in `audited_ids` (IDs of killed mutations appear in `findings` only with `--show-killed`). `margin` candidates have no single source edit and are never sampled. On disagreement, the report uses the source verdict and includes an `audit-disagreement` finding (exit 3). The checkpoint discards the rejected verdict. The next run evaluates that candidate individually before caching the replacement. |

#### Output, Baselines, Sharding & Execution

| Flag | Default | Description |
| --- | --- | --- |
| `--format <FMT>` | `text` | Output format: `text`, `json`, `jsonl`, `sarif`, or `markdown` |
| `--json-out <FILE>`, `--jsonl-out <FILE>`, `--sarif-out <FILE>`, `--markdown-out <FILE>` | — | Write additional reports from the same run while keeping `--format` on stdout. Use a distinct regular file for each report in an existing directory. Symlinks are refused. The CLI checks for conflicts with redirected stdout and stderr, the loaded configuration and the report cache. It rechecks the parent and destination just before publication. A missing or deleted destination is created with a hard link to the finished temporary file, so only one concurrent creator can win. Replacing an existing file uses rename after the identity check. Avoid concurrent writes to existing files because another writer can still change the file between those operations. |
| `--markdown-summary` | `false` | With `--format markdown`, collapse per-gap details inside a `<details>` block for compact PR summaries (`.tmt.toml`: `markdown_summary`, which applies only when the effective format is markdown) |
| `--fail-on-gaps`, `--no-fail-on-gaps` | `--fail-on-gaps` | Whether unsuppressed gaps make a complete run exit with `2` or with `0`. Errors still exit with `1` and incomplete runs with `3`, and the report is the same. The last of the two flags wins (`.tmt.toml`: `fail_on_gaps`) |
| `--ignore-likely-equivalent` | `false` | Do not fail exit code (`2`) on surviving gaps annotated as `likely-equivalent` without a verified witness; findings, summaries, `--write-baseline`, verified-witness gaps, and `weakened-test` failures are unchanged; incompatible with `--report-only` (`.tmt.toml`: `ignore_likely_equivalent`) |
| `--emit-todos <FILE>` | — | Write a Go test skeleton with `t.Skip("TODO: ...")` stubs for unsuppressed gaps, with the known distinguishing input and threshold interval as comments; for an `ASSERTION GAP`, `--suggest-assertions` adds the tests that already use the input (refuses to overwrite existing files or symlinks; skips creating a file when there are 0 gaps; stub names are derived from the finding ID, and gaps whose stub (`// id:` marker) already exists in the package are skipped) |
| `--show-unreached` | `false` | Include sites not executed by any selected test binary |
| `--show-killed` | `false` | Include `killed` mutations in the findings list |
| `--show-non-viable` | `false` | Include `non-viable` candidates in `text` output |
| `--baseline <FILE>` | — | Suppress known gap IDs listed in `<FILE>` from output and exit status (accepts both legacy string arrays and rich `{id, file, line, rule, expression, mutation, reason}` entries) |
| `--write-baseline <FILE>` | — | Atomically write current gaps from a complete campaign (`incomplete == 0`) as rich entries with `reason` fields (preserving existing `reason` values, preserving out-of-scope entries on scoped runs, and refusing to wipe a non-empty baseline from an unevaluated `no-sites`/`no-tests` run; keeps the existing file mode and refuses to write through a symlink) |
| `--shard <K/N>` | — | Deterministically assign candidate IDs to zero-based shard `K` of `N` (`0 <= K < N`) |
| `--checkpoint <FILE>` | — | Lock and resume completed verdicts from a crash-safe JSONL journal when the campaign fingerprint matches (re-running evaluates only remaining/unevaluated candidates). Timeout kills are reused once a run without other workers has confirmed them; unconfirmed timeouts and tests killed by an external signal are always evaluated again |
| `--checkpoint-include <PATH>` | — | Include an additional file or directory (such as a fixture outside the module) in checkpoint fingerprinting (repeatable; relative to `--dir`; `.tmt.toml`: `checkpoint_include`) |
| `--checkpoint-exclude <GLOB>` | — | Exclude matching non-required paths from checkpoint fingerprinting (repeatable; supports `**`; relative to `--dir` or module root; `.tmt.toml`: `checkpoint_exclude`). Required build/embed inputs from `go list` are never excluded |
| `--checkpoint-reset-on-mismatch` | `false` | Warn and reset the checkpoint journal instead of failing when the campaign fingerprint does not match |
| `--report-only` | `false` | Render a report directly from an existing `--checkpoint <FILE>` without running tests (`.tmt.toml`: `report_only`). Exit codes follow `analyze`; the report is marked incomplete (`"interrupted": true`, exit `3`, SARIF `executionSuccessful: false`) when the latest run in the journal was interrupted, recorded unevaluated candidates, or was written by a version before 0.9.9 (no completion marker). If an audit invalidated the last current verdict before publishing a correction, the previous snapshot may still be shown as incomplete. Paths resolve against the directory recorded in the checkpoint |
| `--jobs <N>` | `min(8, max(4, GOMAXPROCS/2))`, capped at `GOMAXPROCS` | Maximum concurrent build or mutation worker goroutines (budgets compile-worker `GOMAXPROCS` when `N > 1` while keeping test `GOMAXPROCS` identical to baseline). Verdicts that a collision between workers can explain are rechecked serially; see [known limits](#soundness-assumptions--known-limits). If tests use a fixed port or path, pass `--jobs 1` or leave them out with `--skip-test` |
| `--timeout <DUR>` | `5s + 5×test_runtime` | Per-test-package timeout derived from pure baseline test execution time (warns on stderr if baseline test runtime meets or exceeds an explicit `--timeout`). Without this option and with `--jobs` above 1, one test that hangs is stopped and confirmed with a shorter limit derived from its own duration; see [known limits](#soundness-assumptions--known-limits). A line on stderr suggests this option if waiting for timeouts takes a large share of the run |
| `--timeout-recheck <MODE>` | `serial` | Confirm timeouts of parallel workers one at a time (`serial`), several of one test package side by side where possible (`joint`), or leave them unconfirmed (`none`). `joint` is faster when many mutants hang, but it can report a false kill; see [known limits](#soundness-assumptions--known-limits) (`.tmt.toml`: `timeout_recheck`) |
| `--build-timeout <DUR>` | `5m` | Timeout per `go test`, `go list`, or `go test -c` build command |
| `--baseline-timeout <DUR>` | `min(--build-timeout, 2m)` | Timeout for the ordinary Go test baseline and minimum per-package timeout for the instrumented baseline when `--baseline-timeout` is explicitly set or `--timeout` is unset (when `--timeout` is set without `--baseline-timeout`, both baselines use `--timeout`; `.tmt.toml`: `baseline_timeout`). On ordinary or instrumented baseline failure, timeout, or test-case mismatch, stderr prints a concise per-package timing, test-diff, and panic summary, and `--format json` / `jsonl` writes a structured `{"evaluation": "baseline-failed", ...}` report (`panic_lines` and `failure_lines` hold the reasons, with stack locations from your code instead of the standard library) before exiting with code `1` |
| `--verbose` | `false` | Include up to the last 64 KiB of raw test output in baseline failure messages (`.tmt.toml`: `verbose`) |
| `--quiet` | `false` | Suppress progress and advisory notices on `stderr` (`.tmt.toml`: `quiet`) |
| `--kill-grace <DUR>` | `5s` | Grace period after `SIGTERM` before `SIGKILL` on Unix (`0s` for immediate `SIGKILL`). Go test binaries terminate immediately on `SIGTERM` unless tests register `signal.Notify` in `TestMain` or a helper; `kill_grace_exited` and `kill_grace_expired` are always emitted in JSON (even when `0`) to distinguish unused grace from older builds |
| `--after-abnormal-exit <CMD>` | — | Shell command run serially on the host after any test process exits abnormally (timeout, panic/exit code `2`, crash output, or signal; not when the campaign itself is being cancelled, e.g. by Ctrl-C; `.tmt.toml`: `after_abnormal_exit`). Useful for reaping leaked testcontainers when a mutant triggers a Go panic that bypasses `TestMain` teardown; receives `TMT_ABNORMAL_EXIT_REASON`. Note: `testcontainers-go` derives `org.testcontainers.sessionId` from the parent process; for directly executed probe/replay test binaries, that parent is `targeted-mutation-go` itself (which stays alive throughout the campaign), so a session-based reaper cannot reap containers mid-run — label containers with the test process PID and start time (or reap after the campaign) instead. Disallowed from auto-loaded `.tmt.toml` when `--network none` is active unless explicitly passed via `--after-abnormal-exit` or `--config` |
| `--infra-retries <N>` | `0` | Retry baseline or mutant runs up to `N` times when they fail before any test starts (e.g. `TestMain` container startup flakes). A panic in a package initializer of the target module is a kill, not such a failure |
| `--network <MODE>` | `inherit` | Network policy for test processes: `inherit` (default) or `none` (loopback-only isolation via `unshare -r -n` on Linux or `sandbox-exec` on macOS; fails closed if unavailable). Linux needs both `unshare` (util-linux) and `ip` (iproute2), which brings up `lo`; slim images such as `golang` lack `ip`, so install it first (`apt-get install iproute2`). On Linux, an isolated network namespace's loopback cannot reach ports published on the host's `127.0.0.1` (such as testcontainers), and Ubuntu 24.04+ requires relaxing `kernel.apparmor_restrict_unprivileged_userns` or permitting `unshare` via AppArmor. Isolation strength differs by platform: on Linux tests get a separate network namespace with only `lo` and keep the invoking uid/gid with util-linux 2.38+ (`unshare --map-user`; otherwise they run as uid 0 inside a user namespace, with a warning), and try to isolate temporary files in a private `/tmp` (see below). Filesystem UNIX sockets in shared paths remain reachable. On macOS `sandbox-exec` denies non-loopback IP, DNS via mDNSResponder (only `/etc/hosts` names such as `localhost` resolve) and Docker/Podman API sockets, but the loopback is shared with the host and other UNIX sockets remain reachable; Windows is unsupported. Proxy variables (`HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY`, `NO_PROXY`, any case), `DOCKER_HOST`, `CONTAINER_HOST` and `DBUS_SESSION_BUS_ADDRESS` are removed from the test environment. Treat it as one layer of defense and run with dummy credentials |

#### Graceful termination (`--kill-grace`) and interrupted runs (`SIGINT` / `SIGTERM`)

- **Cleaning up containers on `SIGTERM`:** By default, Go test binaries exit immediately on `SIGTERM` without running `defer`s or `TestMain` teardown. To let `--kill-grace` clean up testcontainers or external resources, trap `SIGTERM` in `TestMain` or a test helper:

```go
sigCh := make(chan os.Signal, 1)
signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
go func() {
    <-sigCh
    cleanupContainers()
    os.Exit(1)
}()
```

- **Partial reports on interrupt:** Sending `SIGINT` or `SIGTERM` (for example via `timeout 50m`) during mutation evaluation writes a valid partial report (`"interrupted": true`, `"unevaluated": N`, `"evaluation": "incomplete"`) in the requested `--format` instead of truncating output to 0 bytes; `targeted-mutation-go` itself exits with code `3` (note that GNU `timeout` returns `124` by default—pass `timeout --preserve-status 50m ...` to propagate exit code `3`). Combined with `--checkpoint <FILE>`, you can either resume by re-running the same command or reconstruct a report without running tests via `--checkpoint <FILE> --report-only`, which also shows the saved number of unevaluated candidates. Note that version-manager shims (such as `asdf` or `mise`) may exit before the underlying binary finishes flushing the partial report; invoke the binary directly (or via `go tool`) when wrapping with `timeout`.

#### Troubleshooting instrumented baseline failures

Before running mutations, `targeted-mutation-go` verifies that the instrumented test binary executes the same set of test and subtest events as the ordinary `go test` baseline:

- **`inventory-mismatch` — Run-specific subtest names (`t.Run`):** Embedding generated UUIDs, timestamps, random hex IDs, ephemeral ports, or long random numbers in `t.Run` names (for example `t.Run("DELETE/passkeys/"+uuid, ...)`) causes the ordinary and instrumented baselines to report different subtest names. Replace dynamic segments with stable placeholders (such as `DELETE/passkeys/{id}`). When `targeted-mutation-go` detects matching name templates differing only in such values, it emits a `hint` in both `stderr` and JSON (`baseline_failure.packages[].hint`).
- **`inventory-mismatch` — Environment- or timing-dependent test selection:** Conditional `t.Run` / `t.Skip` branches driven by wall-clock time, non-deterministic map iteration, or environment variables such as `TMT_GO_TRACE` can alter the test inventory between runs.
- **`timeout` — Per-package timeout exceeded:** If the instrumented baseline exceeds the per-package timeout before completing, `targeted-mutation-go` reports `kind: "timeout"` (`status: "timed-out"`); raise `--baseline-timeout` (the instrumented baseline uses `max(--timeout, --baseline-timeout)` when `--baseline-timeout` is set).

---

## How it works

```mermaid
flowchart LR
    A["Load & Type-Check Packages<br/>(go/packages)"] --> B["Ordinary Suite Baseline<br/>(go test -json + adaptive timeout)"]
    B --> C["Build Probe Binaries<br/>(go test -c -overlay in batches or per consumer)"]
    C --> D["Record Baseline Trace<br/>(mmap 40B/site atomic summary)"]
    D --> E["Plan & Prune Candidates<br/>(thresholds, margins, holes, floats)"]
    E -->|"Observations agree"| F["INPUT GAP [observed]<br/>(0 replays)"]
    E -->|"Observations diverge"| G["Isolated Binary Replay<br/>(+ serial timeout recheck)"]
    G --> H["KILLED or ASSERTION GAP"]
    D -->|"--full non-probe / unreached edits"| I["Source Overlay Workers<br/>(+ unused import/var repair)"]
    I --> J["KILLED / SOURCE SURVIVOR / NON VIABLE"]
```

1. **Typed package discovery.** Loads target packages with `golang.org/x/tools/go/packages` under the active build tags and `GOOS`/`GOARCH`. Integer comparisons (including named integer types, `int`/`uint`/`uintptr`, and built-in `len`/`cap`) and float comparisons (`float32`/`float64`) are instrumented where evaluation order cannot change; string comparisons and the operators, conditions, guards, returns, order and collection operations of the default profile are instrumented under the same condition. The rewritten `&&` and `||` keep short-circuit evaluation, and no operand moves into a closure, so stack frames and `recover` behave as before. Synthetic probe files are named to sort before all package `.go` files and use zero-initialized lazy state so Go package-level `var` initialization order is never altered.
2. **Dual baseline verification & adaptive timeout.** Runs `go test -json -count=1` (including default `go vet`), derives an adaptive per-package timeout (`5s + 5×test_runtime` from `go test -json` package execution durations when `--timeout` is unset), compiles one instrumented `.test` binary per non-skipped consumer package inside a temporary `go -overlay`, and verifies identical test inventories. With an explicit `--timeout`, `--jobs` above 1 and a single test package, the instrumented binary is built while the ordinary baseline runs. The compiler runs no test, so it can only add load: if the ordinary baseline does not build or pass next to it, it runs again alone, and that run decides. If the instrumented baseline does not pass with that binary, for example because a test changed an embedded file while the compiler read it, the binary is built once more and the second run decides. Without `--timeout` the build waits, because the load would lengthen the measured duration. No candidate is evaluated, and no result of a mutant is written to `--checkpoint`, before both baselines have passed. Before that, a new checkpoint only gets its header, and an existing one changes only if `--checkpoint-reset-on-mismatch` resets it or its last record is incomplete and dropped.
3. **Lock-free shared-memory tracing.** Eligible functions dispatch at entry so only the targeted function takes the mutant path. During the baseline run, each comparison site updates a 40-byte `mmap` slot (`Flags` including IEEE-754 `Unordered` bit `32` for `NaN`, `Below`, `~Above`, `~BelowGap`, `~AboveGap`) using Go 1.18-compatible `sync/atomic` compare-and-swap loops, mapping signed integers to monotonic `uint64` ranks via `uint64(v) ^ (1 << 63)`.
4. **Interval/margin planning, verified activation & process cleanup.** From recorded extrema and rank gaps, the planner computes observation-equivalent threshold intervals (clamped to attainable bounds and jumping across impossible bitmask holes and exact small-modulus remainders) and overflow-free variable-RHS margins (`a >= b ± 1`), skipping provable survivors (`observed`). Observationally equivalent mutations at the same site can reuse a completed replay under matching test settings. Remaining candidates run with `-failfast` in dedicated process groups (`Setpgid`) with private `mmap` traces; process groups (`pid > 1`) are terminated (`SIGKILL`) after every normal or timed-out exit. Parallel timeouts are rechecked serially (`--timeout-recheck serial`), first with only the tests that hung and then, unless these exceed their limit again, with the whole package, and confirmed probe and source test timeouts are counted as `killed` (`timed_out`).
5. **Hybrid `--full` routing, schemata, bound pruning & source repair.** Reached `--full` comparison operator swaps (excluding Lean-proved min/max-bound equivalent swaps such as `s == ""` ↔ `s <= ""`, `len(x) != 0` ↔ `len(x) > 0`, `uint8 == 255` ↔ `uint8 >= 255`, and excluding struct reflection tags), integer arithmetic/bitwise schemata (`+`, `-`, `*`, `/`, `%`, `&`, `|`, `^`, `&^`), boolean schemata (`remove-not`, `boolean-literal`, non-numeric `==`/`!=` including `err != nil`, `condition-negation`, and side-effect-free `condition-constant`/`error-check`), `±1` literal steps, `!(cond)` negations (excluding ordered float comparisons where `NaN` semantics differ), and side-effect-free `true`/`false` comparison replacements reuse prebuilt probe binaries, falling back to isolated source overlays when unreached or unconfirmed. A type check of the edited function body can reject invalid edits before compilation. Batch schemata combine eligible source edits in one binary per batch. A control run with no edit selected must pass with the expected test inventory. If the batch cannot be built or validated, edits automatically fall back to individual source overlays. Source overlays retry once when an edit leaves an unused local variable (`_ = &x`) or import (`_ "pkg"`).

---

## Performance, soundness & limits

### Recorded benchmark summary

Full methodology, peer versions, and raw timing distributions on macOS arm64 (Go 1.26.10, 4 workers, 5 measured rounds after warm-up) are documented in [benchmarks/README.md](benchmarks/README.md):

- **24-site integer boundary suite (`--comparison=boundary`):** `targeted-mutation-go` finishes in **2.49 s** (default observation pruning, 0 mutation replays) and **1.89 s** (`--comparison=boundary --conventional`, 24 binary replays) end-to-end including baseline and build, compared with **6.53 s** (`go-mutants 0.1.2`), **6.63 s** (`gremlins 0.6.0`), and **10.26 s** (`gomutants 0.7.3`) configured for the identical 24 boundary mutations.
- **Hybrid `--full` probe routing:** Routing eligible `--full` comparison, literal-step, and boolean edits through prebuilt probe binaries reduces wall time on the 8-comparison full-catalogue fixture from **13.17 s to 1.61 s** (`go test` source runs reduced from **64 to 0**) while matching `--source-only` verdicts across all compared source-catalogue edits.
- **Lazy source-queue memory:** Sharing immutable file snapshots across workers reduces queuing 1,024 source edits on a 64 KiB file from **~64 MiB to 1.03 MiB**.

### Soundness assumptions & known limits

- **Tests that spawn subprocesses:** For packages whose tests re-exec `os.Args[0]` (any use in a package that imports `os/exec`, except comparing it, assigning to it, printing it in a test message, or naming a flag set) or build and run the package with `os/exec` (`package main`), unless `--test` or `--skip-test` leaves these test functions out completely, probe observations from the test binary do not cover separately built child binaries. Those packages never get observation-only verdicts: surviving probe candidates are replayed and then re-checked with a real source edit, and for source runs the edit overlay is also exported to the test process through `GOFLAGS=-overlay=...` so `go build` inside tests compiles the mutant (a scratch path with spaces is quoted; when `GOFLAGS` already sets `-overlay` the edit cannot be exported and the finding says it was not source-verified). This also applies to arithmetic, boolean and assignment survivors under `--full`. The same check runs for weakened-test comparisons (`--since`), including when the change deleted the subprocess test. A boundary survivor confirmed this way is reported as `source-survivor` rather than `INPUT GAP`, because a child process may already supply the distinguishing input. `margin` candidates have no single source edit and keep the probe verdict with a note in `detail`.
- **Deterministic tests:** Observation-based pruning (`observed`) assumes deterministic test execution for the selected build configuration. Nondeterministic replays are flagged as `UNSTABLE` (exit `3`); pass `--verify-survivors` to force binary replays or `--audit N` to cross-check probe verdicts against real source edits.
- **Linux temporary files:** With `--network none`, a private `/tmp` per test command is best effort. Top-level directories needed for the workspace, tools and campaign outputs remain shared, as does a `TMPDIR` outside `/tmp`. Host sockets directly under `/tmp` are normally hidden when the private mount is active. If the probe fails, a required path points to `/tmp` itself or an existing file directly beneath it, or a runtime mount fails, the command runs with network isolation alone. Failure to undo a partial mount or establish network isolation stops the command.
- **Tests that share a fixed port, file or directory:** With `--jobs` above 1, such a test can fail because of another worker instead of the mutant. `unstable` and `build-error` verdicts are therefore rerun serially, and a serial check first runs the failing tests alone without the mutant, using the same failfast setting as the replay. If the control passes with the expected tests and subtests, the same selection runs with the mutant. A failed control or a replay killed by a signal triggers a serial rerun of the original selection. Static isolation analysis can skip serial confirmation of ordinary kills in pure packages when no collision has been detected. Otherwise, confirmations sample distinct failure sets first. After at least `--jobs` confirmations, a time budget of a tenth of the phase (at least one second) applies, and repeat sampling stops after `max(8, jobs)` confirmations unless selecting subtests; the tests behind the remaining kills run once more without a mutant in `--jobs` processes at the same time, and every kill made only by tests that fail there is rerun serially. These reruns stop after `--jobs` times the duration of the phase (at least two minutes). Kills beyond that limit may be false, so they are reported as `unstable`: they count as `incomplete`, the exit code is `3`, `--write-baseline` is refused, and a warning on `stderr` counts them. When a test process crashes, only the test that crashed counts as colliding, and none if the output does not tell. If the check cannot run a test to its end, the kill is still reported as `killed` and a note on `stderr` says so. `--checkpoint` keeps the kills of both messages as unconfirmed, so a later run confirms them or, with `--jobs 1`, evaluates them again. A warning on `stderr` names the colliding tests, and the serial verdicts are reported. This is a safeguard, not a proof: a collision that happens only rarely, or in `TestMain`, can go unnoticed, and the `--since` comparison with previous tests is not rechecked. Pass `--jobs 1` for such suites, or leave the colliding tests out with `--skip-test`. Confirmations are not counted in `mutation_replays` or `source_runs`.
- **Shorter limits for tests that hang:** The limit of a package follows from all of its tests, so one fast test that hangs would wait for the slow ones. Without `--timeout` and with `--jobs` above 1, a run of a mutant therefore stops once one test takes longer than `5s + 5×` its own baseline duration. This decides nothing by itself: the serial recheck then runs only the tests that exceeded their limit, not those that ran next to them, limited to `5s + 5×` their duration (the limit of the package applies if it is lower); the time to build a source edit does not count. If they exceed that limit too, the mutant is `killed by timeout`. Any other result, also a failure, is discarded, and the whole package runs with its own limit. The tests also have to pass alone without the mutant first, with the same subtests as in the baseline, and a longer duration there extends the limit. Otherwise only the whole package decides, so neither load nor a test that depends on others causes a kill. Two kinds of mutants can be killed by timeout although the whole package would end within its limit: those that slow a test down beyond the shorter limit without a hang, and those that hang a test only when it runs without the others. `--jobs 1`, an explicit `--timeout` and `--timeout-recheck none` always use the limit of the package, and so does the recheck if all tests of the package hang or `--test` selects subtests. Pass `--timeout` to rule out such kills. Because of them, runs with and without the shorter limits do not reuse each other's results from one `--checkpoint`: after a change from `--jobs 4` to `--jobs 1` without `--timeout`, all mutants are evaluated again, but not after one to `--jobs 8`. `--audit` checks a kill by a shorter limit with the same tests and limit only if they also pass without the mutation under the source overlay. Otherwise it uses the original selection and limit.
- **Confirming timeouts side by side:** A mutant that hangs takes the full time limit again when its timeout is confirmed. The default `--timeout-recheck serial` reruns each timeout without other workers and so decides like `--jobs 1`, apart from the shorter limits described above. With `--timeout-recheck joint`, `--jobs` of at least 3 and at least 4 processors, several timeouts of one test package are rerun together with 1.5 times the limit, while the tests without a mutant run next to them again and again. The timeouts count as confirmed only if each of those runs passes, runs the tests of the baseline and takes at most 1.25 times as long as alone (plus 50ms); tests shorter than 200ms cannot show this and are left to the serial recheck, as is every mutant that ends within the longer limit. This makes false kills by load rarer, but does not rule them out: tests that mostly wait, for example for I/O, keep their speed while a mutant that computes gets too little of the processors. Nor does it show mutants that wait for each other, for example for a lock that only the mutated branch takes. `joint` can therefore report such mutants as `killed`. A note on `stderr` counts the timeouts confirmed this way. They are not saved as reusable results: later runs with the same `--checkpoint` evaluate these mutants again. The report of a completed run includes them, so `--report-only` shows them until another run replaces that report. A run that was stopped by the shorter limit of a single test is always confirmed serially, so `joint` mainly helps together with an explicit `--timeout`. `--after-abnormal-exit` turns joint runs off.
- **Tests that change files of their own package:** The instrumented binary that is built while the ordinary baseline runs (explicit `--timeout`, `--jobs` above 1, a single test package) can contain what a test of that baseline wrote to an embedded file or a source file for a moment. A binary that does not repeat the baseline is built again, but a change that the tests do not notice stays in it. Pass `--jobs 1` for such suites.
- **Conservative probe placement:** Statements containing general function or method calls (other than type conversions and built-in `len`/`cap` on side-effect-free operands), channel receives (`<-ch`), closures, compiler directives (`//go:...`), compile-time constant expressions, array-length `range` loops without a value variable, generated files (unless `--include-generated`), and cgo-transformed files are left out of probe rewriting so evaluation order and compile-time semantics never change. Pass `--full` or `--source-only` to cover general call-bearing expressions and cgo packages via source overlays. Float probes test boundary (`<` ↔ `<=`, `>` ↔ `>=`) and negation changes rather than ULP-level threshold shifts.
- **Environment & workspace rules:** Native probe `mmap` execution supports Linux, macOS, and Windows (using `syscall.Mmap` on Unix and `CreateFileMapping`/`MapViewOfFile` on Windows). Subprocesses strip `TMT_GO_TRACE`, `TMT_GO_MUTATION`, `TMT_GO_BATCH_MUTANT`, and `TMT_GO_SOURCE_WITNESS_OUTPUT` during builds, and tests that scrub their own environment before re-executing the test binary should use `--source-only`. Only compatible flags (`-a`, `-asan`, `-buildvcs`, `-msan`, `-p`, `-race`, `-tags`, `-trimpath`, `-mod=readonly`, `-mod=vendor`) are accepted in `GOFLAGS`; pass `-tags` and `-timeout` via CLI flags. At a `go.work` root that has no root `go.mod`, omitting package patterns automatically expands the workspace's `use` modules (e.g. `./app/... ./lib/...`), and finding IDs are normalized to the workspace/repository root so baselines created at the root also apply when running inside a module directory.
- **Rendering saved verdicts:** Starting with v0.10.0, new checkpoints retain inline suppression decisions and legacy finding IDs. Starting with v0.11.0, every completed campaign (with or without `--since`, including `no-sites` and `no-tests`) publishes a full final snapshot covering `untested`, timeout-killed, suppressed, and hidden `killed`/`unreached` findings so `--report-only` preserves the findings and verdict counts of the completed run (including when `--show-killed` or `--show-unreached` is toggled only at render time; `evaluation` is reported as `checkpoint-report`). Pass the same `--baseline` when using `--report-only`. Older records still use the current source for inline suppressions and cannot restore verdicts that were not saved. Run a new campaign with a fresh checkpoint path to capture these values or apply changed comments. If saving the final checkpoint fails (for example due to disk space or the 128 MiB journal limit), `targeted-mutation-go` still renders the completed report in the requested `--format` before printing the save error and exiting with code `1` (skipping `--write-baseline`, `--emit-todos`, and storing the new report cache while keeping the pre-run cache invalidation).
- **Timeouts in checkpoints:** A mutation that also exceeds the deadline without other workers is saved as `killed by timeout`, so a resumed run does not wait for it again. `--timeout` and `--timeout-recheck` are part of the fingerprint: changing them requires `--checkpoint-reset-on-mismatch` or a fresh path and evaluates every candidate again. Without `--timeout`, the limit is derived from each run's baseline and is not part of the fingerprint, so a saved timeout kill stays valid when that limit varies between runs; pass an explicit `--timeout` to pin it.
- **Checkpoint invalidation:** `--checkpoint` hashes the `targeted-mutation-go` binary, verdict-affecting CLI flags (ignoring concurrency `--jobs`, which only separates results with and without [shorter limits for tests that hang](#soundness-assumptions--known-limits), display/post-processing flags such as `--show-killed`, `--show-unreached`, `--verify-witnesses`, `--suggest-assertions`, `--audit`, loaded `.tmt.toml`, and `--baseline`/`--write-baseline` output files), Go toolchain/environment (terminal and login session variables such as `OLDPWD`, `PWD`, `SHLVL`, `TERM_SESSION_ID`, `SSH_AUTH_SOCK`, `TMUX_PANE` and editor terminal IPC handles are ignored so a crashed campaign can be resumed from a new terminal; mismatch errors name a changed well-known build or runtime variable such as `PATH`, `GOFLAGS`, `CC`, `TZ` or `COLUMNS`; any other variable is reported together as `env_other` without storing a per-variable digest), `--since` commit, `go.mod`/`go.work`, `go list -deps -test` dependency inputs, and non-Go files (plus `testdata/` and `_`/`.`-prefixed directories) across all local main and `replace` module roots (ignoring `.git`, `.worktree`, `.worktrees`, `.claude`, `node_modules`, and `docs.local`, as well as `GOCACHE`/`GOMODCACHE`/`GOTMPDIR`/`TMPDIR` when nested inside a module root). Unrelated Go packages' `.go` files still do not invalidate cached verdicts, while shared non-Go fixtures outside the target package (such as `../shared/cases.txt`) do. Use `--checkpoint-exclude <GLOB>` to ignore noisy generated files inside the module (never excludes required `go list` build/embed inputs), and `--checkpoint-include <PATH>` to track shared fixtures outside the module. File permissions count only through the executable bit, so a different umask does not invalidate a checkpoint. When a mismatch occurs, the error names the changed fields and up to five changed files of the project (the journal header keeps their relative paths with a 16-bit digest; lists above 128 KiB are cut); pass `--checkpoint-reset-on-mismatch` to warn and reset instead of exiting `1`.

---

## Related implementations & prior work

This project is the Go sibling of:
- **Rust (`cargo tmt`):** [github.com/t-k/targeted-mutation](https://github.com/t-k/targeted-mutation)
- **JavaScript / TypeScript (`targeted-mutation`):** [github.com/t-k/targeted-mutation-ts](https://github.com/t-k/targeted-mutation-ts)
- **Kotlin:** [github.com/t-k/targeted-mutation-kotlin](https://github.com/t-k/targeted-mutation-kotlin)
- **F\* and Pulse:** [github.com/t-k/targeted-mutation-fstar](https://github.com/t-k/targeted-mutation-fstar)
- **Python:** [github.com/t-k/targeted-mutation-python](https://github.com/t-k/targeted-mutation-python)
- **Swift:** [github.com/t-k/targeted-mutation-swift](https://github.com/t-k/targeted-mutation-swift)

Generating mutants from runtime test observations is known in the literature as *test-aware mutant generation*, alongside related lines of work such as SEMu (symbolic execution for surviving mutants), DSpot (assertion amplification), the W-method (distinguishing sequences for finite state machines), and Meta's ACH. `targeted-mutation-go` occupies the **SMT-solver-free, AI-free** corner of that design space: record compact runtime extrema and compute open boundary intervals directly.

## Development

Run `make test-short` for a quick loop (`go test -short ./...`) and `make test` for the full suite; the full suite needs `-timeout 30m` because fixture campaigns exceed `go test`'s default 10 minutes. `make check-pict`, `make check-mutants` and `make check-tla` run the PICT, self-mutation and TLC checks (`pict` and `tla2tools` must be on `PATH`).

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
