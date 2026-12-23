#!/usr/bin/env python3
"""The tests must reject each selected mutation of a critical decision in a separate Go overlay.

Each mutation site is a source fragment that must occur exactly once in its file, so
the check keeps working when unrelated lines move and fails loudly when the
fragment itself changes. A mutant names the package and the -run pattern of the
tests that must kill it, so the check stays fast without running whole packages.
Pass mutant names as arguments to check only those. $GO selects the go command.
"""

import json
import os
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
        "internal/checkpoint/journal.go", "./internal/checkpoint", "^TestReadLatestIgnoresReportsOfUncommittedGeneration$",
        "if latestOnly && maxGen > 0 && records.lastCommit == maxGen {", "if latestOnly {",
    ),
    "checkpoint latest generation filter": (
        "internal/checkpoint/journal.go", "./internal/checkpoint", "^TestGenerationReadLatest$",
        "if g := keyGens[key]; latestOnly && g.latest != maxGen && g.committed != maxGen {", "if false {",
    ),
    "cancelled results are not checkpoint verdicts": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestCachedEditPersistsOnlyCheckpointVerdicts$",
        'case "killed", "non-viable", "input-gap", "assertion-gap", "source-survivor", "untested-change":',
        'case "killed", "non-viable", "input-gap", "assertion-gap", "source-survivor", "untested-change", "cancelled", "error":',
    ),
    "checkpoint persists only verdicts": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestCachedEditPersistsOnlyCheckpointVerdicts$",
        "return result.err == nil && checkpointVerdict(result.finding.Status) && !result.signalKilled",
        'return result.err == nil && result.finding.Status != "" && !result.signalKilled',
    ),
    "partial report keeps cancelled sources unevaluated": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestDogfoodV07InterruptedPartialReportAndCheckpointReportOnly$",
        '\t\tif item.err == nil && item.finding.Status != "" && item.finding.Status != "cancelled" {\n\t\t\treport.Skipped += item.skipped',
        '\t\tif item.err == nil && item.finding.Status != "" {\n\t\t\treport.Skipped += item.skipped',
    ),
    "interrupted report is never complete": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestFinalizePartialReportWithAllJobsFinishedIsStillIncomplete$",
        "\treport.Interrupted = true\n\treport.Unevaluated += unevaluated\n\treport.Incomplete += unevaluated\n\tif report.Incomplete == 0 {\n\t\treport.Incomplete = 1\n\t}\n",
        "\treport.Interrupted = true\n\treport.Unevaluated += unevaluated\n\treport.Incomplete += unevaluated\n",
    ),
    "operand drop keeps the last read of a local": (
        "internal/target/discover.go", "./internal/target", "^TestForcedComparisonProbePICT$",
        "if usedInExpr[v] >= total {", "if usedInExpr[v] > total {",
    ),
    "checkpoint retains hidden verdicts without since": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestCheckpointSnapshotRetention$",
        'if s.journal != nil && ((f.Status == "killed" && !s.cfg.KilledFindings) || (ignored && isGapStatus(f.Status))) {',
        'if s.journal != nil && s.cfg.Since != "" && ((f.Status == "killed" && !s.cfg.KilledFindings) || (ignored && isGapStatus(f.Status))) {',
    ),
    "checkpoint batch publish syncs reports before marker": (
        "internal/checkpoint/journal.go", "./internal/checkpoint", "^TestPublishBatchPICT$",
        "\tif err := buf.Flush(); err != nil {\n\t\treturn err\n\t}\n\treturn w.Sync()",
        "\tif err := buf.Flush(); err != nil {\n\t\treturn err\n\t}\n\treturn nil",
    ),
    "cli renders report on final checkpoint save failure": (
        "internal/cli/cli.go", "./internal/cli", "^TestFinalCheckpointFailurePICT$",
        "if err != nil && finalErr == nil {",
        "if err != nil {",
    ),
    "checkpoint symlinked testdata hashes go fixtures": (
        "internal/campaign/checkpoint_inputs.go", "./internal/campaign", "^TestCheckpointSymlinkedTestdataAndPrefixDirs$",
        'mode.testdata = mode.testdata || name == "testdata"\n\tmode.full = mode.full || mode.testdata || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")',
        "_ = name",
    ),
    "parallel recheck covers inconclusive verdicts": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestParallelRecheckPICT$",
        "case inconclusiveInParallel(r.finding.Status) && !r.resumed:", "case false:",
    ),
    "parallel recheck confirms provisional kills of an interrupted run": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestParallelRecheckPICT$",
        "(!r.resumed || r.provisional)", "!r.resumed",
    ),
    "serial run does not reuse provisional kills": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestParallelRecheckPICT$",
        "\tif s.cfg.Jobs > 1 {\n\t\tkeys = append(", "\tif true {\n\t\tkeys = append(",
    ),
    "unconfirmed kills stay provisional": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestParallelRecheckSettlesOnlyCheckedKills$",
        "if results[i].provisional && !unconfirmed[i] {", "if results[i].provisional {",
    ),
    "inconclusive collision checks are counted": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestParallelRecheckSettlesOnlyCheckedKills$",
        'if run.kind != "passed" && run.kind != "failed" {', "if false {",
    ),
    "collision check patterns are split": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestBatchTestNamesFitsOnACommandLine$",
        "if i > start && size+added > maxBatchPatternBytes {", "if false {",
    ),
    "skipped module next to an evaluated one is incomplete": (
        "internal/campaign/campaign.go", "./internal/cli", "^TestMixedWorkspaceReportsTheUnevaluatedModule$",
        "\ts.applyKillGraceStats(report)\n\ts.recordUnsupportedGoVersion(report)\n", "\ts.applyKillGraceStats(report)\n",
    ),
    "unchanged sites of a skipped module are out of scope": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestMixedWorkspaceSince$",
        "if unchangedCount || s.productionScope.Contains(path, span.Start, span.End) {",
        "if unchangedCount || s.productionScope.Contains(path, span.Start, span.End) || true {",
    ),
    "parallel kill is saved as provisional": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestParallelRecheckPICT$",
        'if s.cfg.Jobs > 1 && result.finding.Status == "killed" {', "if false {",
    ),
    "tests that pass alone are colliders": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestParallelRecheckLearnsFromUnchangedVerdicts$",
        "\t\t\ts.collisions.suspect(r.colliders())\n", "",
    ),
    "kills beyond the budget are checked for collisions": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestParallelRecheckFindsCollidersBeyondBudget$",
        "\t\t\tskipped = append(skipped, &results[i])\n", "",
    ),
    "unconfirmed timeout kills are not saved": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestTimeoutCachePICT$",
        "if isTimeoutKill(result.finding) && !timedOutKilled {", "if false {",
    ),
    "confirmed timeout kills are saved": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestTimeoutCachePICT$",
        "if isTimeoutKill(result.finding) && !timedOutKilled {", "if isTimeoutKill(result.finding) {",
    ),
    "executable bit is part of the fingerprint": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestBatch2CheckpointNamesChangedFiles$",
        "info.Mode().Perm()&0o111 != 0", "false",
    ),
    "audit sample alternates files": (
        "internal/campaign/audit.go", "./internal/campaign", "^TestBatch2AuditSample",
        "cmp.Or(a.fileRound-b.fileRound, byHash(a, b))", "cmp.Or(a.index-b.index, byHash(a, b))",
    ),
    "subprocess confirmation counts as a source run": (
        "internal/campaign/subprocess_verify.go", "./internal/campaign", "^TestBatch2SubprocessConfirmationsAreSourceRuns$",
        "\tres.runs += checked.runs\n", "\tres.replays += checked.runs\n",
    ),
    "init panic needs a frame of the target module": (
        "internal/campaign/process.go", "./internal/campaign", "^TestBatch1InitPanicAttribution$",
        "!slices.ContainsFunc(res.initPanics, s.inTargetModule)", "len(res.initPanics) == 0",
    ),
    "old go version without evaluation is incomplete": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestDogfoodV094OldGoVersionNoticeAndListRequireReached$",
        "report.Incomplete += unsupported.Sites", "report.Incomplete += 0",
    ),
    "suggestion search keeps the tests of a failed batch": (
        "internal/campaign/suggestion_search.go", "./internal/campaign", "^TestBatch3AssertionSearchMissesNothing$",
        "if seen == siteClean {", "if seen != siteInfected {",
    ),
    "skipped tests stay out of test binaries": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestSkipTestPICT$",
        'args = append(args, "-test.skip="+s.cfg.SkipTest)', "_ = args",
    ),
    "skipped tests stay out of go test": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestSkipTestPICT$",
        'flags = append(flags, "-skip="+s.cfg.SkipTest)', "_ = flags",
    ),
    "skip expression does not hide generated witness tests": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestBatch3SkipTestKeepsWitnesses$",
        '\tunfiltered.cfg.SkipTest = ""\n', "",
    ),
    "formatted program names may be executed": (
        "internal/campaign/coverage.go", "./internal/campaign", "^TestBatch3ProgramNameReadsAreNotSubprocessTests$",
        "if isTestingValue(receiver, testingNames) {", "if true {",
    ),
    "a crash next to waiting tests has no culprit": (
        "internal/campaign/crash_culprit.go", "./internal/campaign", "^TestCrashCulpritPICT$",
        'case named == "" && len(inflight) == 1:\n\t\t\tculprits = append(culprits, inflight...)',
        'case named == "" && len(inflight) != 0:\n\t\t\tculprits = append(culprits, inflight[0])',
    ),
    "finished tests are no crash culprits": (
        "internal/campaign/crash_culprit.go", "./internal/campaign", "^TestCrash(CulpritPICT|IsTracedOnlyToUnfinishedTests)$",
        "case slices.Contains(inflight, named):", "case slices.Contains(started[pkg], named):",
    ),
    "a stack without a running test has no culprit": (
        "internal/campaign/crash_culprit.go", "./internal/campaign", "^TestCrashIsTracedOnlyToUnfinishedTests$",
        'case named == "" && len(inflight) == 1:', "case len(inflight) == 1:",
    ),
    "a leaked crash rests on its launcher": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestLeakedCrashIsConfirmedWithItsLauncher$",
        "slices.Concat(r.finding.Tests, r.leaked)", "r.finding.Tests",
    ),
    "a leaked crash does not vouch for its launcher": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestLeakedCrashIsConfirmedWithItsLauncher$",
        "if slices.Contains(run.leaked, name) {", "if false {",
    ),
    "a resumed kill remembers the leaked crash": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestLeakedCrashIsConfirmedWithItsLauncher$",
        "entry.Unattributed, entry.Leaked = result.unattributed, result.leaked", "_ = entry",
    ),
    "a crash is traced through its stack": (
        "internal/campaign/crash_culprit.go", "./internal/campaign", "^TestCrashCulpritPICT$",
        "stack.test = match[1]", "_ = match",
    ),
    "only the first goroutine of a dump crashed": (
        "internal/campaign/crash_culprit.go", "./internal/campaign", "^TestCrashStackReadsOnlyTheCrashedGoroutine$",
        "if stack.dumps != 1 || stack.test", "if stack.dumps == 0 || stack.test",
    ),
    "a crash without a culprit incriminates no test": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestCrashDoesNotIncriminateWaitingTests$",
        "\tif r.unattributed {\n", "\tif false {\n",
    ),
    "a crash leaves other tests unchecked": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestCrashLeavesOtherTestsUnchecked$",
        "slices.Contains(failuresOf(run), name)", "slices.Contains(run.failed, name)",
    ),
    "explained kills are rerun within a limit": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestExplainedKillsHaveARerunLimit$",
        "if explained && rerunSpent >= rerunLimit {", "if false {",
    ),
    "kills explained late are rerun within a limit": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestExplainedKillsHaveARerunLimit$",
        "rerunSpent >= rerunLimit || !s.collisions", "!s.collisions",
    ),
    "explained kills beyond the limit stay provisional": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestExplainedKillsHaveARerunLimit$",
        'case "killed", "non-viable", "input-gap"', 'case "killed", "unstable", "non-viable", "input-gap"',
    ),
    "explained kills beyond the limit are unstable": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^Test(ExplainedKillsHaveARerunLimit|KillsBeyondTheRerunLimitMakeTheRunIncomplete)$",
        'r.finding.Status, r.finding.Detail = "unstable", rerunLimitDetail', "_ = rerunLimitDetail",
    ),
    "test expressions treat all white space alike": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestTestFilterReadsExpressionsLikeGoTest$",
        "case unicode.IsSpace(r):", "case unicode.IsSpace(r) && r == ' ':",
    ),
    "an early interrupt keeps the last report": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestEarlyInterruptKeepsTheLastReport$",
        "if s.journal == nil || s.journal.OnlyEarlierRuns() {", "if s.journal == nil {",
    ),
    "a new checkpoint saves the counts of an early interrupt": (
        "internal/checkpoint/journal.go", "./internal/campaign", "^TestEarlyInterruptKeepsTheLastReport$",
        "if j.gen == 1 && len(j.results) == 0 {", "if false {",
    ),
    "confirmed kills name the tests that failed again": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestKilledFindingsDoNotNameColliders$",
        "r.finding.Tests = confirmed.finding.Tests", "_ = confirmed",
    ),
    "unconfirmed kills do not name known colliders": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestKilledFindingsDoNotNameColliders$",
        "r.finding.Tests = tests", "_ = tests",
    ),
    "full replays keep the package that failed": (
        "internal/campaign/source.go", "./internal/campaign", "^TestFullReplayKillsAreCheckedForCollisions$",
        "\tresult.blameLike(replayed)\n", "",
    ),
    "subtest expressions leave out no top-level test": (
        "internal/campaign/test_filter.go", "./internal/campaign", "^Test(SubprocessFilterPICT|TestFilterReadsExpressionsLikeGoTest)$",
        'if expr == "" || strings.Contains(expr, "/") {', 'if expr == "" {',
    ),
    "test functions that other code calls may run": (
        "internal/campaign/test_filter.go", "./internal/campaign", "^TestSubprocessFilterPICT$",
        "mentions[fn.Name.Name] != 1 || ", "",
    ),
    "an interrupted run saves its counts": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestInterruptedRunKeepsItsCounts$",
        "\tif s.journal == nil || s.journal.OnlyEarlierRuns() {\n", "\tif true {\n",
    ),
    "idle phases take no time": (
        "internal/campaign/timings.go", "./internal/campaign", "^TestIdlePhasesTakeNoTime$",
        "if !hasWork {", "if false {",
    ),
    "assertion gap stubs contain the known input": (
        "internal/cli/todos.go", "./internal/cli", "^TestTodosExplainAssertionGaps$",
        "if g.Observed != nil {", "if false {",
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
        result = subprocess.run(
            go_test_command(package, pattern, overlay), cwd=root, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=300,
        )
        if result.returncode != 1 or "--- FAIL: Test" not in result.stdout or "[build failed]" in result.stdout:
            raise SystemExit(f"{name}: mutant was not killed by a test\n{result.stdout}")
        print(f"{name}: killed")


def go_test_command(package, pattern, overlay=None):
    command = [os.environ.get("GO", "go"), "test", "-count=1"]
    if overlay:
        command.append(f"-overlay={overlay}")
    if pattern:
        command.append(f"-run={pattern}")
    command.append(package)
    return command


def check_baseline(package, pattern):
    """A mutant only counts as killed when the same tests pass on the unmodified source."""
    result = subprocess.run(
        go_test_command(package, pattern), cwd=root, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        text=True, timeout=300,
    )
    if result.returncode != 0:
        raise SystemExit(f"baseline failed for {package} -run={pattern}\n{result.stdout}")


selected = sys.argv[1:] or list(mutants)
unknown = [name for name in selected if name not in mutants]
if unknown:
    raise SystemExit(f"unknown mutants: {unknown}")
for package, pattern in dict.fromkeys((mutants[name][1], mutants[name][2]) for name in selected):
    check_baseline(package, pattern)
for name in selected:
    run(name, *mutants[name])
