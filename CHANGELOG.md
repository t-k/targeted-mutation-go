# Changelog

## [0.15.0] - 2026-12-29

- Write JSON, JSONL, SARIF and Markdown reports from one campaign with `--json-out`, `--jsonl-out`, `--sarif-out` and `--markdown-out`. The CLI checks for conflicting destinations and warns when a failed run leaves an earlier report in place.
- Confirm narrowed replays with unmutated tests under the same execution mode and timeout. A signal during the full replay leaves the verdict incomplete.
- Correct audited verdicts in the current report and invalidate rejected checkpoint entries. Resumed campaigns evaluate those candidates as individual source edits. Checkpoint fingerprint v7 separates the new per-edit keys from older caches. Use a fresh path or `--checkpoint-reset-on-mismatch` to resume work with the new format. Older versions cannot read checkpoints containing invalidation records.
- Respect cgroup v1 memory limits inherited from parent groups.

## [0.14.0] - 2026-12-26

### Added

- Batch Schemata for `--full`: eligible source mutations in a package are compiled into a single test binary with a clean-control check and selected at runtime instead of compiling each edit separately. `--audit` samples and verifies batched edits against single-file source edits, and `--checkpoint` records batched provenance.
- Observed-equivalent probe replay deduplication: mutants that produce the same observed runtime outcomes at the same site share replay results when sound, reducing redundant test executions.
- Static isolation analysis (`analyzePackageIsolation`): skips serial collision rechecks for ordinary kills in pure test packages while preserving soundness.
- Multi-package shared `go test -c -o <dir>/` compilation in `prepare` when building two or more test packages together (works with `--jobs 1` as well; single-package early build beside the baseline remains unchanged).
- Linux `--network none` now isolates `/tmp` in a private mount namespace (with automatic safe fallback when mount namespaces are unavailable).
- Linux cgroup v1/v2 hierarchical `GOMEMLIMIT` budgeting for parallel workers to reduce container OOM kills under `--jobs` above 1, and concise `SIGKILL` / possible-OOM diagnostics in `detail`.

### Changed

- **Performance:** Function-entry probe dispatch (`PROBEInRange`), arithmetic `WantMask`, 1-word replay trace, whole-body `go/types` pre-filtering of non-viable edits before compilation, skipping redundant `go vet` on instrumented builds, `RWMutex` process registry, count-based parallel recheck, and Batch Schemata reduce wall-clock runtime on `./internal/analysis` (macOS arm64) by 1.35x (default) / 2.81x (`--full`) at `--jobs 4`, and 2.26x (default) / 4.71x (`--full`) comparing the new default `--jobs 8` against v0.13.0 `--jobs 4`, with identical verdicts.
- Default `--jobs` increased from `min(4, GOMAXPROCS)` to `min(8, max(4, GOMAXPROCS/2))` (capped at `GOMAXPROCS`).
- `--list` now populates `unsupported_go_version` and `unevaluated` (reflected in JSON, JSONL `summary`, Markdown, and SARIF as a `warning` notification) when probe sites are skipped for modules targeting Go versions below 1.18, while keeping exit code `0` and `incomplete` `0`. `--list --require-reached` now includes the unsupported-Go reason in its error message.
- `--audit N` now emits a notice on `stderr` when `0` auditable candidates are matched, including on early exits.

### Fixed

- Per-package `-failfast` compatibility check: packages whose tests use custom runners such as `testing.RunTests` (e.g. `stretchr/testify`) and fail or drop tests under `-failfast` now automatically disable `-failfast` instead of reporting false kills.
- Fixed parsing of `test2json` test names containing spaces or parentheses.
- Tightened `panic: ` detection for panics whose message begins with a newline (e.g. `panic("\nboom")`) and preserved init-frame attribution.
- Propagated `signalKilled` on `error` paths so parallel OOM/signal kills are properly rechecked serially instead of leaving unconfirmed verdicts.
- Improved `go/types` init-dependency analysis for Batch Schemata to avoid over-excluding eligible functions while falling back safely on redeclarations.

## [0.13.0] - 2026-12-24

### Added

- The default profile covers more than comparisons: `&&` and `||`, `!`, plain conditions, arithmetic, `err != nil` and other nil checks, returned errors, pointers and booleans, guards, `min` and `max`, both ends of a sequence, and sort order. All of them share the one instrumented binary of a package with the comparison probes, so each mutant costs a run of the tests and no compilation, mutants that change nothing in the baseline cost no run, and code that no test reaches is `unreached`. Only the few edits that cannot be instrumented, such as constant expressions, are compiled one by one.
- New rules `guard-outcome` (removes the `return`, `break` or `continue` that ends an `if` body), `sequence-end` (`xs[0]` and `xs[len(xs)-1]`, `xs[1:]` and `xs[:len(xs)-1]`) and `sort-order` (reverses a sort of `sort` or `slices`). They are part of the default profile, `--full` and `--source-only`. The default profile also removes a `panic` that ends an `if` body. That mutant keeps the rule `statement-remove` and the ID it had with `--full`, so existing baselines and ignore comments still match.
- `--rule RULE` (`rules` in `tmt.toml`) runs only the given rules, and `--list-rules` prints all rules. `source-operator` and `operator-grouping` have the categories `arithmetic`, `bitwise`, `comparison` and `logical` for `--rule`, `--exclude-rule` and `tmt:ignore`.
- `--no-fail-on-gaps` (`fail_on_gaps = false`) exits with `0` instead of `2` when gaps remain. Errors still exit with `1` and incomplete runs with `3`. `--fail-on-gaps` is the default.
- `tmt.toml` and `.config/tmt.toml` are loaded like `.tmt.toml`. More than one of them in `--dir` is an error.
- Configuration files can have a `[go]` section, whose keys replace those at the top level. The sections of the other TMT tools are ignored, so one file can serve all of them.
- Mutants killed by a timeout name the tests that hung: `tests` lists them, and `detail` is `killed by timeout (hanging: TestName)` instead of `killed by timeout`. Unconfirmed `timeout` findings list them in `tests` as well. Tests that only waited in `t.Parallel` or for a subtest are left out, so no test is named if all of them waited.
- When waiting for timeouts takes at least 10 seconds and 30% of a run, a line on `stderr` shows the time, without that of builds, and the limit and suggests `--timeout`. `--quiet` hides it.
- `--timeout-recheck joint` confirms several timeouts of one test package side by side, with a longer limit and with the tests without a mutant as a control. It is faster when many mutants hang. The control makes false kills by load rarer but does not rule them out, because tests that mostly wait do not notice that the processors are busy; mutants that wait for each other can be reported as killed as well. It is therefore not the default, and later runs with the same `--checkpoint` do not reuse these kills but evaluate the mutants again. `--report-only` shows them as part of the report of the completed run.

### Changed

- **Migration:** because the default profile is broader, a run without `--full` reports more gaps, takes longer, and can exit with `2` where it exited with `0`. To keep the previous scope, pass `--rule boundary --rule negation --rule threshold --rule margin` or set `rules` to these four in `tmt.toml`. To adopt the new rules step by step, record the present gaps with `targeted-mutation-go baseline`. The options `--comparison boundary`, `--comparison negation` and `--conventional` still run comparisons only. IDs of existing findings do not change.
- `sites` in the report of the default profile counts all mutated places instead of comparisons only.
- `--full` switches more edits on in the instrumented binary instead of compiling them, among them `&&` and `||` whose operands contain calls, comparisons with calls, and `min` and `max`. It no longer tries `%=` on floats, which does not compile, and it compiles float arithmetic one by one on processors that fuse a product with a sum. In code that is not formatted with `gofmt`, such as `return(p)`, a replacement no longer joins with the keyword.
- A fast test that hangs no longer waits for the limit of its whole package, `5s + 5×` the duration of all tests. Without `--timeout` and with `--jobs` above 1, a run of a mutant stops once one test exceeds `5s + 5×` its own baseline duration. The serial recheck then runs only the tests that exceeded their limit, with `5s + 5×` their duration, but never more than the limit of the package. If they exceed it again, the timeout is confirmed; otherwise the whole package runs with its own limit as before, so a hang that needs other tests is still found. The tests first have to pass alone without the mutant, so a test that depends on others never counts against it. In a package with an unrelated test of 4 seconds, a mutant that hangs a fast test takes 10 instead of 52 seconds. A mutant that only slows a test down beyond this shorter limit, but not beyond the one of the package, now counts as killed by timeout. `--jobs 1`, an explicit `--timeout` and `--timeout-recheck none` keep the limit of the package. Because verdicts can differ, runs with and without the shorter limits do not reuse each other's results from one `--checkpoint`; other changes of `--jobs` still do. `--audit` checks such a kill with the same tests and limit. See the [known limits](README.md#soundness-assumptions--known-limits).
- **Migration:** a `tmt.toml` or `.config/tmt.toml` that already exists for another TMT tool is now read by this one too. If it stands next to a `.tmt.toml`, or if settings of the other tool are at the top level instead of in its own section, the command exits with `1` until this is resolved: merge the files and move the settings of each tool into its section (`[go]`, `[rust]`, `[ts]`, …), select one file with `--config`, or pass `--no-config`.
- A configuration file that cannot be examined, for example for lack of permission, is an error instead of being ignored.
- With an explicit `--timeout`, `--jobs` above 1 and a single test package, the instrumented binary is built while the ordinary `go test` baseline runs. If that baseline does not build or pass next to it, it runs again alone. If the instrumented baseline does not pass with that binary, the binary is built once more and the baseline repeated. Without `--timeout`, and with `--source-only`, several test packages or `--since` with modified tests, the build still follows the baseline.

## [0.12.1] - 2026-12-23

### Changed

- `--emit-todos` stubs of an `ASSERTION GAP` contain an input that tells the mutant apart also without `--suggest-assertions`, or say that the flag finds it.
- `--checkpoint` saves the number of unevaluated and incomplete candidates of an interrupted run, so `--report-only` shows the same counts. A run that was killed, or saved by an older version, still shows at least one incomplete candidate. A run interrupted before its first verdict keeps the report of the previous run.

### Fixed

- A panic in a goroutine no longer marks every unfinished `t.Parallel` test as colliding with other workers, which made the serial recheck run the whole suite for almost every kill. Only the test that crashed is recorded, and none if the output does not tell which one it was, for example because other tests were waiting in `t.Parallel` or the goroutine belonged to a test that had already finished.
- Serial reruns of kills that a known collision explains have a time limit: `--jobs` times the duration of the phase, but at least two minutes. Kills beyond it are reported as `unstable` instead of `killed`, so they count as `incomplete`, the exit code is `3` and no baseline can be saved. `--checkpoint` keeps them as unconfirmed: a later run confirms them, and `--jobs 1` evaluates them again.
- `--full` with `--jobs` above 1 no longer prints "not confirmed serially" for tests that do not collide. Kills from probe replays and crashes now take part in the check for colliding tests.
- `killed` findings no longer list tests that failed only because of another worker.
- A subprocess test that `--skip-test` or `--test` leaves out completely no longer turns on source rechecks for its package, so `INPUT GAP` findings and their inputs are kept. Helpers, `TestMain`, `init`, variables and subtest expressions still count. White space in an expression matches `_`, as in `go test`.
- `timings` of a phase without any work are exactly `0`.

## [0.12.0] - 2026-12-23

These fixes can change exit codes: gaps that were missed before now exit with `2`, and the default mode exits with `3` instead of `0` when it skips comparison sites of modules that declare a Go version below 1.18, also if other modules of the workspace were evaluated.

### Added

- `--skip-test <REGEX>` (`.tmt.toml`: `skip_test`) leaves tests out of every run, like `go test -skip`. It can be combined with `--test`.
- JSON and JSONL reports have `timings`, the wall-clock seconds of each phase.
- `--verify-witnesses` says why a gap has no synthesized test, for example because methods and generic functions are not supported.
- `--emit-todos` stubs contain the known distinguishing input and threshold interval.
- A warning when an `--exclude-file` pattern matches no file of the selected packages.

### Changed

- `--suggest-assertions` runs halves of a large test suite together instead of trying the first 32 tests by name, so it finds a single matching test among thousands. Suites small enough to try every test behave as before.
- Tests that only compare `os.Args[0]`, print it with `testing.T`, `B`, `F` or `TB`, or name a flag set with it, no longer count as tests that spawn subprocesses.
- The default mode no longer reports a module that declares a Go version below 1.18 as clean. Probes cannot evaluate it, so every format says that its comparison sites were not evaluated and points to `--full` and `--source-only`, JSON has `unsupported_go_version`, the sites count as `incomplete`, and the exit code is `3`. In a workspace that also has newer modules, their verdicts are reported as usual; `"evaluation": "unsupported-go-version"` means that nothing was evaluated. With `--since`, unchanged code of such a module counts only if its tests changed. A baseline cannot be saved from such a run; exclude the module or pass `--full`. `--full`, `--source-only` and `--list` are unchanged.
- With `--jobs` above 1, verdicts that a collision between parallel test processes can explain are rechecked serially. If a verdict changes, a warning on `stderr` names the tests and suggests `--jobs 1`. Kills that could not be confirmed are not saved as final in `--checkpoint`: a later run confirms them, and `--jobs 1` evaluates them again.
- `--checkpoint` reuses `killed by timeout` verdicts that a run without other workers confirmed, so a resumed campaign does not wait for the same timeouts again. Unconfirmed timeouts and external signal kills are still evaluated again.
- Checkpoint fingerprints (v6) ignore file permissions except the executable bit, and a mismatch names up to five changed files. Existing checkpoints require `--checkpoint-reset-on-mismatch` or a fresh path.
- `--audit N` samples reproducibly across files and rules instead of taking the first candidates, and JSON lists the checked IDs in `audited_ids`.
- JSON findings always have the `mutation` key. It is empty for rules that delete code; finding IDs and baselines are unchanged.

### Fixed

- Text, Markdown, SARIF, `explain` and `--emit-todos` describe mutations that delete code as `(delete statement)`, `(empty block)` or `(empty case)` instead of leaving them out.
- `--report-only` shows the number of sites of the saved run instead of 0.
- A failed baseline now has its failure messages in JSON (`failure_lines`), and a panic summary shows locations in the user's code instead of `testing.go`.
- Source runs that confirm a survivor in packages with subprocess tests count in `source_runs` instead of `mutation_replays`, and the time estimate includes the ones that are certain.
- The warning about an interrupted run also shows the number of incomplete candidates, such as timeouts that were not rechecked yet.
- Fixed false `killed` and `unstable` verdicts when tests share a fixed port, file or directory and run in several workers at once.
- `unstable` findings now list the tests that failed.
- Fixed missing `ASSERTION GAP` reports for adjacent `threshold` and `margin` candidates when a test passes a distinguishing value but does not check the result. `--list` already counted these candidates.
- A mutant that panics in a package initializer of the target module is now `killed` instead of `error`, so `baseline` can be saved. A `TestMain` that exits or panics before any test starts is still an `error`.
- A package that a running test leaves half-written below the module no longer turns a source mutation into a `build-error`.

## [0.11.0] - 2026-12-22

### Added

- `--checkpoint-include <PATH>` (`.tmt.toml`: `checkpoint_include`) to include extra files or directories outside the Go module in checkpoint fingerprinting.
- `--checkpoint-exclude <GLOB>` (`.tmt.toml`: `checkpoint_exclude`) to exclude noisy non-required files inside the module from checkpoint fingerprinting (required `go list` build and embed inputs are never excluded).

### Changed

- Checkpoint fingerprinting (v5) now hashes non-Go files across all local main and `replace` module roots by default (while still ignoring `.go` files in unrelated packages), so weakening shared fixtures outside the target package (such as `../shared/cases.txt`) invalidates stale cached verdicts instead of reusing old kills. Existing v4 checkpoints require `--checkpoint-reset-on-mismatch` or a fresh checkpoint path.
- Every completed campaign (with or without `--since`, including `no-sites` and `no-tests`) now publishes a full final checkpoint snapshot through a unified completion path, retaining `untested`, timeout-killed, suppressed, and hidden `killed`/`unreached` findings for `--report-only` parity.
- `PublishFinalWithMeta` now writes final report records in a single buffered batch with at most two `fsync` calls (once for the report batch and once for the generation commit marker), with crash recovery for torn uncommitted batches.

### Fixed

- Fixed `--checkpoint` reusing stale `killed` verdicts when a test fixture outside the target Go package was weakened or modified.
- Fixed `--report-only` silently dropping `untested` findings, timeout-killed verdicts, and hidden `killed`/`unreached`/suppressed verdicts from runs without `--since`.
- Fixed final checkpoint save failures (such as disk full or the 128 MiB journal limit) suppressing the completed report: `targeted-mutation-go` now renders the evaluated report in the requested `--format`, skips side-effect writes (`--write-baseline`, `--emit-todos`, report cache), prints the save error to `stderr` even with `--quiet`, and exits with code `1`.

## [0.10.0] - 2026-12-12

### Changed

- New checkpoints record the original `// tmt:ignore` decision for each saved verdict. Editing or deleting a source file after a run no longer changes which of those gaps `--report-only` suppresses. This can change the exit code between 0 and 2 for workflows that edit comments before rendering a report.
- To apply changed directives, run `analyze` again with a fresh checkpoint path. Older records still use the available source for suppression and cannot recover omitted IDs or verdicts. Keep the original checkout when rendering an older checkpoint.

### Fixed

- `--report-only --baseline` now matches legacy directory-relative finding IDs recorded by new campaigns. Pass the same baseline file when rendering the report.
- When `--since` compares previous tests, the final checkpoint retains killed mutations and suppressed gaps. Counts survive rendering, and `--report-only --show-killed` can display kills even when the original run hid them.
- A zero-bit left shift preserves the operand's reachable values. For example, `(v & 6) << 0 >= 2` no longer suggests the impossible operand 1. A constant left shift by the integer width or more yields only zero.

## [0.9.9] - 2026-12-07

- Use `explain --from -` to read from a pipe. Older checkpoints require a new campaign. Interrupted checkpoints report incomplete results.

## [0.9.8] - 2026-12-06

- Improved checkpoint invalidation, process cleanup and reachability checks.

## [0.9.7] - 2026-12-05

- Added evaluation time estimates and earlier diagnostics for invalid line selections.

## [0.9.6] - 2026-12-05

- Added `--no-weakened-tests` and a compatibility check before running previous tests.

## [0.9.5] - 2026-12-03

- Cached the last report for `explain`.

## [0.9.4] - 2026-12-02

- Improved checkpoint generation handling and preservation of baseline entries.

## [0.9.3] - 2026-12-02

- Improved baseline matching across directories and Windows paths.

## [0.9.2] - 2026-12-01

- Improved boundary diagnostics for Go durations and HTTP informational status codes.

## [0.9.1] - 2026-12-01

- Expanded reporting and command-line diagnostics.

## [0.9.0] - 2026-12-01

- Extended inline suppression rules for `// tmt:ignore`.

## [0.8.3] - 2026-11-30

- Set `RAPID_NOFAILFILE=true` by default when the variable is unset.

## [0.8.2] - 2026-11-30

- Improved diagnostics for subtests with names that change between runs.

## [0.8.1] - 2026-11-30

- Added structured reports for instrumented baseline failures.

## [0.8.0] - 2026-11-29

- Included termination grace counters in JSON reports even when zero.

## [0.7.0] - 2026-11-29

- Improved reachability reporting for tests that launch subprocesses.

## [0.6.0] - 2026-11-29

- Extended weakened-test detection to changes that delete all current tests.

## [0.5.0] - 2026-11-29

- Added file exclusion globs with `--exclude-file`.

## [0.4.0] - 2026-11-28

- Added `--network none` for loopback-only testing on Linux and macOS.

## [0.3.0] - 2026-11-27

- Added the baseline command, zero-test checks and restoration of tracked test data for change analysis.

## [0.2.0] - 2026-11-27

- Expanded instrumentation and replay pruning for `--full`.

## [0.1.0] - 2026-11-26

- Initial release of targeted mutation testing for Go.

[0.12.1]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.12.1
[0.12.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.12.0
[0.11.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.11.0
[0.10.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.10.0
[0.9.9]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.9
[0.9.8]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.8
[0.9.7]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.7
[0.9.6]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.6
[0.9.5]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.5
[0.9.4]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.4
[0.9.3]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.3
[0.9.2]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.2
[0.9.1]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.1
[0.9.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.9.0
[0.8.3]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.8.3
[0.8.2]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.8.2
[0.8.1]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.8.1
[0.8.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.8.0
[0.7.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.7.0
[0.6.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.6.0
[0.5.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.5.0
[0.4.0]: https://github.com/t-k/targeted-mutation-go/releases/tag/v0.4.0
[0.3.0]: https://github.com/t-k/targeted-mutation-go/tree/v0.3.0
[0.2.0]: https://github.com/t-k/targeted-mutation-go/tree/v0.2.0
[0.1.0]: https://github.com/t-k/targeted-mutation-go/tree/v0.1.0
