#!/usr/bin/env python3
"""The tests must reject each selected mutation of a critical decision in a separate Go overlay.

Each mutation site is a source fragment that must occur exactly once in its file, so
the check keeps working when unrelated lines move and fails loudly when the
fragment itself changes. A mutant names the package and the -run pattern of the
tests that must kill it, so the check stays fast without running whole packages.
Pass mutant names as arguments to check only those. $GO selects the go command.
"""

import ast
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


root = Path(__file__).resolve().parents[1]


def check_mutant_names():
    """Check the literal before Python silently overwrites duplicate entries."""
    tree = ast.parse(Path(__file__).read_text())
    for stmt in tree.body:
        if isinstance(stmt, ast.Assign) and any(isinstance(t, ast.Name) and t.id == "mutants" for t in stmt.targets):
            names = {}
            for key in stmt.value.keys:
                name = ast.literal_eval(key)
                if name in names:
                    raise SystemExit(f"duplicate mutant {name!r} on lines {names[name]} and {key.lineno}")
                names[name] = key.lineno
            return
    raise SystemExit("mutant registry not found")


check_mutant_names()


# name: (file, package, -run pattern or None for every test, before, after)
mutants = {
    "serial kill: a failing control requires the full selection": (
        "internal/campaign/parallel_recheck.go", "./internal/campaign", "^TestConfirmKillNeedsStandaloneControl$",
        "if !ok {\n\t\t\treturn s.rerunSerially(ctx, r, job)", "if !ok && false {\n\t\t\treturn s.rerunSerially(ctx, r, job)",
    ),
    "audit: a disagreement invalidates the cached verdict": (
        "internal/campaign/audit.go", "./internal/campaign", "^TestAuditDisagreementResume$",
        "if s.journal != nil {", "if false {",
    ),
    "audit: comparison edits are auditable": (
        "internal/campaign/audit.go", "./internal/campaign", "^TestAuditComparisonEdits$",
        "(!sourceCompleted[i].batched && job.edit.Site == nil)", "(!sourceCompleted[i].batched && (job.edit.Site == nil || !job.edit.Site.IsSchemata()))",
    ),
    "memory: v1 checks the process hierarchy": (
        "internal/campaign/memory_limit.go", "./internal/campaign", "^TestCgroupV1Hierarchy$",
        'v1 = path.Clean(dir)', 'v1 = "/"',
    ),
    "progress: smooth measured throughput": (
        "internal/campaign/progress.go", "./internal/campaign", "^TestProgressMeasuredETA$",
        "0.25 * (sample - p.rate)", "sample - p.rate",
    ),
    "baseline: retain instrumented failure lines": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestInstrumentedFailureLines$",
        "slices.Clone(o.failureLines)", "nil",
    ),
    "outputs: detect hard link aliases": (
        "internal/cli/cli.go", "./internal/cli", "^TestOutputPathCollisions$",
        "os.SameFile(prior.info, info)", "false",
    ),
    "profile: neutral operands are left out": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "return e.isNumericConstant(y, 0) && (", "return false && (",
    ),
    "profile: guards need something to skip": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "if leavesAnyway(last, n, ancestors) || leavesEndlessLoop(last, ancestors) {", "if leavesEndlessLoop(last, ancestors) {",
    ),
    "profile: endless loops keep their exit": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "if leavesAnyway(last, n, ancestors) || leavesEndlessLoop(last, ancestors) {", "if leavesAnyway(last, n, ancestors) {",
    ),
    "profile: constant tables are left out": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        " && !e.isTableEntry(n, ancestors)", "",
    ),
    "profile: only types that can be nil are compared with nil": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        " && canBeNil(typ)", "",
    ),
    "profile: a dropped operand switches a probe": (
        "internal/target/source_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "(e.targeted || site.CanDropLeft)", "false",
    ),
    "profile: unreached sites are not run": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestTargetedProfileSkipsUnreachedCode$",
        "if len(reached[job.edit.Site.ID]) != 0 || s.runsUnreached(job.edit.Site) {", "if true {",
    ),
    "profile: uncovered edits are not compiled": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestTargetedProfileSkipsUnreachedCode$",
        "return s.coverage.isUncovered(", "return false && s.coverage.isUncovered(",
    ),
    "profile: unreached mutants stay candidates of previous tests": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestTargetedProfileFindsWeakenedTests$",
        "s.untestedSources = append(s.untestedSources, job)", "",
    ),
    "profile: a mutant without effect is not replayed": (
        "internal/campaign/source.go", "./internal/campaign", "^TestTargetedProfilePICT$/^default$",
        "case site.Wrap:\n\t\treturn seen.Flags&2 != 0", "case site.Wrap:\n\t\treturn true",
    ),
    "profile: comparison options exclude the other rules": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestRuleSelection$",
        "cfg.Conventional || !cfg.allComparisons() {", "cfg.Conventional {",
    ),
    "profile: a selected rule has to apply": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestValidateSelectedRules$",
        'case !rule.targeted || strings.HasSuffix(raw, ":bitwise"):', "case !rule.targeted && false:",
    ),
    "profile: child processes reach code unseen": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestTargetedProfileRunsCodeOfChildProcesses$",
        "return s.cfg.broad() && (site.IsSchemata() || site.String) && s.siteSubprocessTested(site)", "return false",
    ),
    "profile: a nil pointer in an interface is not nil": (
        "internal/target/targeted_edits.go", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        "boxes := types.IsInterface(result) && !types.IsInterface(typ)", "boxes := false && types.IsInterface(result)",
    ),
    "profile: calls change a value before it returns": (
        "internal/target/targeted_edits.go", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        "(!order.callAfter(n, n.Pos()) || order.stable(value))", "(!order.callAfter(n, n.Pos()) || order.stable(value) || true)",
    ),
    "profile: a type parameter returns no nil": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "if _, parameter := types.Unalias(typ).(*types.TypeParam); parameter {", "if false {",
    ),
    "profile: a type set with strings can have floats": (
        "internal/target/discover.go", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        "return admits(typ.Underlying(), types.Float32) || admits(typ.Underlying(), types.Float64)", "return hasNumberType(typ) && !hasIntegerType(typ)",
    ),
    "profile: zeros of different sign differ": (
        "internal/target/probe_go.txt", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        "\tcase 8:\n", "\tcase 9:\n",
    ),
    "profile: float arithmetic sees the sign of zero": (
        "internal/target/probe_go.txt", "./internal/target", "^TestNumberProbeSeesSignOfZero$",
        "\tcase 4:\n", "\tcase 5:\n",
    ),
    "profile: the operand of a constant len is not evaluated": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "if e.discardsOperand(n) {", "if false {",
    ),
    "full: a probe leaves a constant len constant": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "return ok && e.discardsOperand(call)\n", "return ok && e.discardsOperand(call) && false\n",
    ),
    "profile: a slice bound has any integer type": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "if !types.Identical(e.pkg.TypesInfo.TypeOf(n.Low), types.Typ[types.Int]) {", "if false {",
    ),
    "full: floats have no remainder": (
        "internal/target/source_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        "if replacement == token.REM_ASSIGN && len(n.Lhs) == 1 && ", "if false && ",
    ),
    "profile: a comparison factory is called once": (
        "internal/target/targeted_edits.go", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        '"func(tmtLess func(int, int) bool) func(int, int) bool { return func(tmtI, tmtJ int) bool { return tmtLess(tmtJ, tmtI) } }("+e.text(compare)+")"',
        '"func(tmtI, tmtJ int) bool { return ("+e.text(compare)+")(tmtJ, tmtI) }"',
    ),
    "profile: the original sort does not read its slice again": (
        "internal/target/targeted_edits.go", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        "if !noPanicExpr(call.Args[0], e.pkg.TypesInfo) {", "if false {",
    ),
    "profile: zero times zero is not zero divided by zero": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        " && e.pkg.TypesInfo.Types[y].Value != nil && !e.isNumericConstant(y, 0)", "",
    ),
    "profile: only the last index has no counterpart": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        " && e.isNumericConstant(n.Y, 1)\n", "\n",
    ),
    "profile: an unknown amd64 level may fuse": (
        "internal/target/discover.go", "./internal/target", "^TestFusesFloats$",
        'return goamd64 != "v1" && goamd64 != "v2"', 'return goamd64 == "v3" || goamd64 == "v4"',
    ),
    "profile: go env knows the amd64 level": (
        "internal/campaign/process.go", "./internal/campaign", "^TestEnvironmentReadsPersistentGOAMD64$",
        ', "GOAMD64")', ")",
    ),
    "profile: a category does not select mutants without one": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestCategorySelection$",
        'return selected == name || category != "" && selected == name+":"+category', 'return selected == name || category == "" && strings.HasPrefix(selected, name+":") || selected == name+":"+category',
    ),
    "profile: a sign is arithmetic": (
        "internal/target/source_edits.go", "./internal/campaign", "^TestCategorySelection$",
        "categorize(e.operator(n.OpPos, n.Op, replacement))", "e.operator(n.OpPos, n.Op, replacement)",
    ),
    "profile: a selection is not empty": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestValidateSelectedRules$",
        "if len(cfg.Rules) != 0 && !slices.ContainsFunc(cfg.Rules, cfg.leavesSelected) {", "if false {",
    ),
    "profile: a float plus zero is not neutral": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        ' || !hasFloatType(e.pkg.TypesInfo.TypeOf(x)))', ' || true)',
    ),
    "profile: a range over an array may not evaluate it": (
        "internal/target/eval_order.go", "./internal/target", "^TestTargetedCatalogue$",
        ' && !inRangeOperand(ancestors[:i])', "",
    ),
    "profile: an index inside a sequence is not read again": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        'if edit == nil || e.hasProbedPart(n.X) || ', 'if edit == nil || ',
    ),
    "profile: an index inside a slice is not read again": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        'xs+"[:"+length+"-1]")\n\t\tif edit != nil && !e.hasProbedPart(n.X) && ', 'xs+"[:"+length+"-1]")\n\t\tif edit != nil && ',
    ),
    "profile: a sort in another mutant does not read its slice again": (
        "internal/target/targeted_edits.go", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        "if !noPanicExpr(call.Args[0], e.pkg.TypesInfo) {", "if len(call.Args) > 1 && !noPanicExpr(call.Args[0], e.pkg.TypesInfo) {",
    ),
    "profile: the ends of an empty sequence panic differently": (
        "internal/target/probe_wrap.go.txt", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        '0 == 0) {\n\t\treturn 1 - low\n\t}\n\treturn low\n}\n\nfunc PROBEHigh(site, high, length int) int {\n\tif PROBESwitch(site, 0 == 0) {', 'length > 0) {\n\t\treturn 1 - low\n\t}\n\treturn low\n}\n\nfunc PROBEHigh(site, high, length int) int {\n\tif PROBESwitch(site, length > 0) {',
    ),
    "profile: equal floats keep their order": (
        "internal/target/targeted_edits.go", "./internal/campaign", "^TestTargetedProfileSeesSubtleEffects$",
        'if name != "Float64s" {', 'if true {',
    ),
    "profile: nil has no order": (
        "internal/target/targeted_edits.go", "./internal/target", "^TestTargetedCatalogue$",
        ' || isNilIdent(first, e.pkg.TypesInfo)', "",
    ),
    "profile: removing a panic keeps its rule": (
        "internal/target/targeted_edits.go", "./internal/campaign", "^TestPanicRemovalKeepsItsID$",
        'rule = "statement-remove"', 'rule = "guard-outcome"',
    ),
    "source: a replacement stays apart from return": (
        "internal/target/source_edits.go", "./internal/target", "^TestReplacementsStayApart$",
        ' && followsIdentifierByte([]byte(text), 1) {', ' && false {',
    ),
    "profile: unreached edits survive the previous tests": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestTargetedProfileKeepsUnreachedWithoutCurrentTests$",
        's.unreachedSources = append(s.unreachedSources, f)', "",
    ),
    "full: only some rules have edits without a category": (
        "internal/campaign/profile.go", "./internal/campaign", "^TestValidateSelectedRules$",
        'full && rule.uncategorized {', 'full {',
    ),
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
        "case !r.resumed && (inconclusiveInParallel(r.finding.Status) || r.finding.Status == \"error\" && r.signalKilled):", "case false:",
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
    "a baseline next to the build is not final": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestBaselineBesideTheBuild$",
        "if base.kind == \"passed\" ||", "if base.kind != \"\" ||",
    ),
    "a build error next to the build is not final": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestBaselineBesideTheBuild$",
        "if base.kind == \"passed\" ||", "if base.kind == \"passed\" || base.kind == \"build-error\" ||",
    ),
    "a stale early build is repeated": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestStaleEarlyBuildIsRepeated$",
        "if first.err == nil ||", "if first.err != nil ||",
    ),
    "the repeated build does not reuse the early one": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestStaleEarlyBuildIsRepeated$",
        "\ts.early = nil // run stops it\n", "",
    ),
    "the second instrumented baseline decides": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestStaleEarlyBuildIsRepeated$",
        "\treturn again\n}\n\n// builtEarly", "\treturn first\n}\n\n// builtEarly",
    ),
    "the second baseline runs without the build": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestBaselineBesideTheBuild$",
        "\te.stop()\n\tagain", "\tagain",
    ),
    "a flaky baseline is reported": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestBaselineBesideTheBuild$",
        "if again.kind == \"passed\" && warn != nil", "if false && warn != nil",
    ),
    "the build counts as a job": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestBaselineBesideTheBuild$",
        "ordinary(jobs - 1)", "ordinary(jobs)",
    ),
    "adaptive timeouts are measured alone": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestCanBuildEarly$",
        "return explicitTimeout && ", "return ",
    ),
    "one job keeps build and baseline apart": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestCanBuildEarly$",
        "s.cfg.Jobs > 1 && ", "",
    ),
    "previous tests can drop sites before the build": (
        "internal/campaign/early_build.go", "./internal/campaign", "^TestCanBuildEarly$",
        " && !s.weakenedActive", "",
    ),
    "a slow control rules out joint timeouts": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestUndisturbedToleratesOnlyTheAllowedSlowdown$",
        "return run <= time.Duration(float64(alone)*controlSlowdown)+startAllowance", "return run >= 0*alone",
    ),
    "the control stays within the longer limit": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestUndisturbedToleratesOnlyTheAllowedSlowdown$",
        "controlSlowdown = 1.25", "controlSlowdown = 1.5",
    ),
    "every control run is judged": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestRunWithControl$",
        "!j.valid(run) || !undisturbed(alone, run.elapsed-j.slack)", "!j.valid(run)",
    ),
    "a failing control rules out joint timeouts": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        "run.kind == \"passed\" && ", "",
    ),
    "joint: the control runs the tests of the baseline": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        " && sameInventory(run.events, j.inventory)", "",
    ),
    "a short control proves nothing": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        "return alone, alone >= minControl", "return alone, alone > 0",
    ),
    "the last control starts late": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestRunWithControl$",
        " && lastStart >= time.Since(start)/2", "",
    ),
    "joint reruns that end are not kills": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        " || !again.timedOutKilled && !j.isKill(again.jobResult)", "",
    ),
    "joint reruns belong to the package": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        " || again.timedOutPkg != j.pkg", "",
    ),
    "given up joint reruns are counted": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        "\t\t\tr.runs += again.runs\n\t\t\tr.replays += again.replays\n\t\t\tif !steady ||", "\t\t\tif steady {\n\t\t\t\tr.runs += again.runs\n\t\t\t\tr.replays += again.replays\n\t\t\t}\n\t\t\tif !steady ||",
    ),
    "joint kills are not serial": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        "again.timedOutKilled, again.serial = true, false", "again.timedOutKilled, again.serial = true, true",
    ),
    "no joint rerun after an error": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointRecheckPICT$",
        "\t\t\treturn nil, nil\n", "\t\t\tcontinue\n",
    ),
    "joint runs are opt-in": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointWorkers$",
        "s.cfg.TimeoutRecheck != TimeoutRecheckJoint || ", "s.cfg.TimeoutRecheck == TimeoutRecheckNone || ",
    ),
    "joint reruns respect the cleanup hook": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointWorkers$",
        " || strings.TrimSpace(s.cfg.AfterAbnormalExit) != \"\"", " || strings.TrimSpace(s.cfg.AfterAbnormalExit) == \"\\x00\"",
    ),
    "joint timeouts leave room for the control": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestJointWorkers$",
        "min(s.cfg.Jobs-1, procs/2)", "min(s.cfg.Jobs, procs)",
    ),
    "hanging tests alone need a control": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedRecheckPICT$",
        "\tif !ok {\n\t\treturn nil\n\t}\n\tif limit =", "\tif ok = true; !ok {\n\t\treturn nil\n\t}\n\tif limit =",
    ),
    "a slow control extends the limit": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedRecheckPICT$",
        "adaptiveTimeout(max(total, alone))", "adaptiveTimeout(max(total, 0*alone))",
    ),
    "a focused run is not the whole package": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedRecheckPICT$",
        "if len(names) >= len(", "if len(names) > len(",
    ),
    "focused: the control runs the tests of the baseline": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedTimeoutRecheck$/^skips_alone,probe$",
        "run.kind == \"passed\" && !run.signalKilled && sameInventory(", "run.kind == \"passed\" && !run.signalKilled || sameInventory(",
    ),
    "a focused replay that ends decides nothing": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedTimeoutRecheck$/^hangs_after_another_test,comparison$",
        "return run, err == nil && !run.signalKilled && run.kind == \"timeout\" && (run.deadlineExceeded", "return run, err == nil && !run.signalKilled && (true || run.deadlineExceeded",
    ),
    "a focused source run that ends decides nothing": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedTimeoutRecheck$/^hangs_after_another_test,source$",
        "return run, 1, !run.signalKilled && run.kind == \"timeout\" && run.testTimedOut &&", "return run, 1, !run.signalKilled || run.testTimedOut &&",
    ),
    "only rechecked timeouts stop early": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestWatchingHangs$",
        "return !s.explicitTimeout && s.cfg.Jobs > 1 && s.cfg.rechecksTimeouts()", "return !s.explicitTimeout",
    ),
    "an explicit limit does not stop early": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestWatchingHangs$",
        "return !s.explicitTimeout && ", "return ",
    ),
    "tests that wait for their turn do not hang": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestHangingTests$",
        "id.pkg == pkg && !clock.paused &&", "id.pkg == pkg &&",
    ),
    "a test that waits for its subtest does not hang": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestHangingTests$",
        "return strings.HasPrefix(other, name+\"/\")", "return false",
    ),
    "parallel subtests count for the duration of a test": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestBaselineTestDurations$",
        "max(clock.active, time.Duration(", "max(0, time.Duration(",
    ),
    "a test that ended does not stop the run": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestHangWatch$",
        "\t\ttimer.Stop()\n\t\tdelete(w.timers, id)", "",
    ),
    "overlapping waits count once": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestTimeoutWaits$",
        "if span.from.Before(end) {", "if false {",
    ),
    "short waits are not worth a note": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestTimeoutWaits$",
        "waited < minNotedWait || ", "",
    ),
    "a stopped go command leaves nothing behind": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestWatchedGoTest$",
        "cleanup.removeGoWorkDir(run.workDir)", "_ = cleanup",
    ),
    "tests see the GOTMPDIR of the user": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestWatchedGoTest$",
        'run := runCommandWatched(ctx, s.cfg.BuildTimeout,', 'if watch != nil {\n\t\toverrides = append(overrides, "GOTMPDIR="+s.scratch)\n\t}\n\trun := runCommandWatched(ctx, s.cfg.BuildTimeout,',
    ),
    "only a build directory is removed": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestRemoveGoWorkDir$",
        " || filepath.Dir(dir) != filepath.Clean(parent)", "",
    ),
    "only the test beyond its limit hangs": (
        "internal/campaign/process.go", "./internal/campaign", "^TestWatchedGoTest$",
        "if stoppedHung {\n\t\t\tresult.hanging", "if false {\n\t\t\tresult.hanging",
    ),
    "a test that printed its result does not hang": (
        "internal/campaign/process.go", "./internal/campaign", "^TestWatchedGoTest$",
        "o.noteReport(testID{event.Package, event.Test}, strings.TrimSpace(event.Output))", "",
    ),
    "a shorter limit does not undercut --timeout": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedRecheckPICT$",
        "\tif s.explicitTimeout {\n\t\treturn nil", "\tif false {\n\t\treturn nil",
    ),
    "--timeout decides alone": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestExplicitTimeoutIsNotUndercut$",
        "\tif s.explicitTimeout {\n\t\treturn nil", "\tif false {\n\t\treturn nil",
    ),
    "a nested timeout names another limit": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestLimitUsedUp$",
        "report.limit == limit.String() && ", "",
    ),
    "a nested timeout comes before the limit is over": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestLimitUsedUp$",
        " && report.after >= limit", "",
    ),
    "a nested timeout does not confirm a replay": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedTimeoutRecheck$/^nested_timeout_alone,probe$",
        'run.usedUp("", s.focus.limit)', "run.exceeded(s.focus.limit)",
    ),
    "a nested timeout does not confirm a source run": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestFocusedTimeoutRecheck$/^nested_timeout_alone,source$",
        "run.usedUp(s.focus.pkg, s.focus.limit)", "run.exceeded(s.focus.limit)",
    ),
    "verdicts of shorter limits stay apart": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestShortenedLimitsInCheckpoints$/^serial_first,probe$",
        "s.verdictKey(stableHash(canonicalBaselineKey(base.packages, base.inventory), s.noFailfastPkgs))", "stableHash(canonicalBaselineKey(base.packages, base.inventory), s.noFailfastPkgs)",
    ),
    "an audit uses the limit of the kill": (
        "internal/campaign/audit.go", "./internal/campaign", "^TestShortenedLimitsInCheckpoints$/^parallel_first,comparison$",
        "audit = s.focusedOn(focus)", "audit = s",
    ),
    "an audit after a resumed run uses the limit of the kill": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestShortenedLimitsInCheckpoints$/^parallel_first,probe$",
        "\tentry.Focus = focus.saved()\n", "",
    ),
    "a run that was stopped early is confirmed serially": (
        "internal/campaign/joint_recheck.go", "./internal/campaign", "^TestStoppedRunsAreNotConfirmedJointly$",
        "r.stoppedHung || ", "",
    ),
    "a replay tells that it was stopped early": (
        "internal/campaign/campaign.go", "./internal/campaign", "^TestStoppedRunsAreNotConfirmedJointly$/^source_only_false$",
        "result.stoppedHung = run.stoppedHung", "",
    ),
    "a source run tells that it was stopped early": (
        "internal/campaign/source.go", "./internal/campaign", "^TestStoppedRunsAreNotConfirmedJointly$/^source_only_true$",
        "result.stoppedHung = run.stoppedHung", "",
    ),
    "waiting for a timeout does not include the build": (
        "internal/campaign/hanging_tests.go", "./internal/campaign", "^TestLimitUsedUp$",
        "wait = max(wait, observed[pkg])", "wait = max(wait, observed[pkg], elapsed)",
    ),
    "a source edit that hangs names the test": (
        "internal/campaign/source.go", "./internal/campaign", "^TestFocusedTimeoutRecheck$/^hangs_alone,source$",
        "f.Status, f.Detail, f.Tests = run.kind, run.detail, run.hanging", "f.Status, f.Detail = run.kind, run.detail",
    ),
    "a kill by timeout that names tests needs confirmation": (
        "internal/campaign/resume.go", "./internal/campaign", "^TestTimeoutKillDetail$",
        " || strings.HasPrefix(f.Detail, timeoutKillDetail+hangingDetail)", "",
    ),
    "gaps can be allowed": (
        "internal/cli/cli.go", "./internal/cli", "^TestFailOnGapsPICT$",
        "if code == exitGaps && !failOnGaps {", "if code == exitGaps && failOnGaps {",
    ),
    "only gaps can be allowed": (
        "internal/cli/cli.go", "./internal/cli", "^TestFailOnGapsPICT$",
        "if code == exitGaps && !failOnGaps {", "if !failOnGaps {",
    ),
    "flags override fail_on_gaps": (
        "internal/cli/cli.go", "./internal/cli", "^TestFailOnGapsPICT$",
        '!setFlags["fail-on-gaps"] && !setFlags["no-fail-on-gaps"]', "true",
    ),
    "the language section wins": (
        "internal/cli/config.go", "./internal/cli", "^TestConfigSectionsPICT$",
        "own = append(own, setting{key, val, lineNum})", "_ = own",
    ),
    "other language sections are skipped": (
        "internal/cli/config.go", "./internal/cli", "^TestConfigSectionsPICT$",
        "return name, true, nil", "return name, false, nil",
    ),
    "escaped quotes do not end a string": (
        "internal/cli/config.go", "./internal/cli", "^TestForeignStringsHideSections$",
        "i += 2 // at", "i += 1 // at",
    ),
    "a string may end with extra quotes": (
        "internal/cli/config.go", "./internal/cli", "^TestForeignStringsHideSections$",
        "extra < 2 &&", "extra < 0 &&",
    ),
    "comments hide quotes": (
        "internal/cli/config.go", "./internal/cli", "^TestForeignStringsHideSections$",
        "case t.quote == \"\" && rest[0] == '#':", "case false:",
    ),
    "arrays continue over header lines": (
        "internal/cli/config.go", "./internal/cli", "^TestForeignStringsHideSections$",
        "return t.quote != \"\" || t.depth > 0", "return t.quote != \"\"",
    ),
    "one [go] section": (
        "internal/cli/config.go", "./internal/cli", "^TestConfigSectionErrors$",
        "if hasLanguage {", "if hasLanguage && false {",
    ),
    # These tests need no file permissions, so they also run as root.
    "unreadable configuration is an error": (
        "internal/cli/config.go", "./internal/cli", "^TestStatErrorsThatMeanNoFile$",
        "return errors.Is(err, fs.ErrNotExist) ||", "return errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) ||",
    ),
    "a file named .config is no error": (
        "internal/cli/config.go", "./internal/cli", "^TestStatErrorsThatMeanNoFile$",
        " || errors.Is(err, syscall.ENOTDIR)", " || false && errors.Is(err, syscall.ENOTDIR)",
    ),
    "a configuration that cannot be examined stops the command": (
        "internal/cli/config.go", "./internal/cli", "^TestConfigFileLinkLoop$",
        "case !meansNoFile(err):", "case false && !meansNoFile(err):",
    ),
    "quoted table names are unquoted": (
        "internal/cli/config.go", "./internal/cli", "^TestQuotedSectionNames$",
        "keys = append(keys, key)", "_ = key\n\t\t\tkeys = append(keys, part)",
    ),
    "a quoted [go] is a second [go]": (
        "internal/cli/config.go", "./internal/cli", "^TestConfigSectionErrors$",
        "return keys[0], false, nil", "return name, false, nil",
    ),
    "several configuration files are an error": (
        "internal/cli/config.go", "./internal/cli", "^TestConfigFileSelection$",
        "case 1:\n\t\treturn found[0], nil", "default:\n\t\treturn found[0], nil",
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
