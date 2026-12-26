package campaign

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

type sourceJob struct {
	replacement target.Replacement
	source      []byte
	edit        *target.Edit
	finding     Finding
	pkgPath     string
}

type sourceResult struct {
	batched bool
	jobResult
	replays, skipped int
	resumed          bool
	timedOutKilled   bool
	// serial marks a verdict that a rerun without other workers settled.
	serial bool
	// provisional marks a kill whose checkpoint record still has to be
	// settled because it was seen while other workers were running.
	provisional bool
}

// probeResult counts the runs of a probe replay as replays, which leaves runs
// for source edits.
func probeResult(replayed jobResult) sourceResult {
	result := sourceResult{jobResult: replayed, replays: replayed.runs}
	result.runs = 0
	return result
}

func (s *session) runSourceComparison(ctx context.Context, job sourceJob, reached []*consumer, baseline commandResult) sourceResult {
	site := job.edit.Site
	if len(reached) == 0 {
		if site != nil && site.IsSchemata() && !s.cfg.VerifySurvivors && !s.cfg.Conventional && !s.subprocessTestedPkgs[job.pkgPath] {
			f := job.finding
			f.Status, f.Evidence = "source-survivor", "observed"
			return sourceResult{jobResult: jobResult{finding: f}, skipped: 1}
		}
		res := sourceResult{jobResult: s.runSource(ctx, job, baseline)}
		if res.finding.Status == "timeout" && res.deadlineExceeded && s.cfg.Jobs == 1 && s.cfg.TimeoutRecheck != "none" {
			res.finding.killByTimeout()
			res.timedOutKilled = true
		}
		return res
	}
	var probe probeJob
	var result sourceResult
	if site.IsSchemata() {
		probe = probeJob{site: site, arithOp: job.edit.ArithOp, finding: job.finding}
		for _, bin := range reached {
			if schemataInfects(site, job.edit.ArithOp, bin.seen[site.ID]) {
				probe.consumers = append(probe.consumers, bin)
			}
		}
		probe.predicted = len(probe.consumers) == 0
		result = sourceResult{skipped: len(reached) - len(probe.consumers)}
		if probe.predicted && (s.cfg.VerifySurvivors || s.cfg.Conventional || s.subprocessTestedPkgs[job.pkgPath]) {
			probe.consumers = reached
			result.skipped = 0
		}
		probe.finding.Status, probe.finding.Evidence = "source-survivor", "observed"
		if len(probe.consumers) == 0 {
			result.finding = probe.finding
			return result
		}
	} else {
		candidate := analysis.Candidate{Op: job.edit.Operator, Pivot: job.edit.Pivot, Shift: job.edit.Shift, Float: site.Float}
		probe = probeJob{site: site, candidate: candidate, finding: job.finding}
		for _, bin := range reached {
			if candidate.Infects(site.Op, bin.seen[site.ID]) {
				probe.consumers = append(probe.consumers, bin)
			}
		}
		probe.predicted = len(probe.consumers) == 0
		result = sourceResult{skipped: len(reached) - len(probe.consumers)}
		if probe.predicted && (s.cfg.VerifySurvivors || s.cfg.Conventional || s.subprocessTestedPkgs[job.pkgPath]) {
			probe.consumers = reached
			result.skipped = 0
		}
		probe.finding.Status, probe.finding.Evidence = "source-survivor", "observed"
		if len(probe.consumers) == 0 {
			result.finding = probe.finding
			return result
		}
	}
	replayed := s.replay(ctx, probe)
	result.replays = replayed.runs
	if replayed.err != nil {
		result.err = replayed.err
		return result
	}
	result.finding = replayed.finding
	result.signalKilled = replayed.signalKilled
	result.blameLike(replayed)
	if result.finding.Status == "assertion-gap" {
		result.finding.Status = "source-survivor"
	}
	if result.finding.Status == "source-survivor" && s.subprocessTestedPkgs[job.pkgPath] {
		// The probe replay only mutates the instrumented test binary. A
		// child built by the tests never saw the mutation, so confirm the
		// survivor with the real edit (exported to child builds).
		if _, ok := overlayGoFlags(s.env.GOFLAGS, filepath.Join(s.scratch, "source-0", "overlay.json")); !ok {
			result.finding.Detail = appendDetail(result.finding.Detail, subprocessSurvivorNote+" (not source-verified: GOFLAGS cannot carry the overlay path)")
			return result
		}
		replays := result.replays
		result.jobResult = s.runSource(ctx, job, baseline)
		result.replays = replays
		if result.finding.Status == "timeout" && result.deadlineExceeded && s.cfg.Jobs == 1 && s.cfg.TimeoutRecheck != "none" {
			result.finding.killByTimeout()
			result.timedOutKilled = true
		}
		return result
	}
	switch result.finding.Status {
	case "source-survivor", "killed":
	case "timeout":
		if s.cfg.TimeoutRecheck == "none" {
			return result
		}
		if replayed.activatedChanged && replayed.deadlineExceeded && s.cfg.Jobs == 1 {
			result.finding.killByTimeout()
			result.timedOutKilled = true
			return result
		}
		if s.cfg.Jobs > 1 {
			return result
		}
		result.jobResult = s.runSource(ctx, job, baseline)
		if result.finding.Status == "timeout" && result.deadlineExceeded && s.cfg.Jobs == 1 {
			result.finding.killByTimeout()
			result.timedOutKilled = true
		}
	default:
		// An unconfirmed probe verdict must be resolved using the actual edit.
		result.jobResult = s.runSource(ctx, job, baseline)
		if result.finding.Status == "timeout" && result.deadlineExceeded && s.cfg.Jobs == 1 && s.cfg.TimeoutRecheck != "none" {
			result.finding.killByTimeout()
			result.timedOutKilled = true
		}
	}
	return result
}

func schemataInfects(site *target.Site, op uint64, seen analysis.Summary) bool {
	if seen.Flags == 0 {
		return false
	}
	switch {
	case site.Arith, site.Shift, site.Assign:
		return seen.Below&(uint64(1)<<op) != 0
	case site.Wrap:
		return seen.Flags&2 != 0
	case site.Bool:
		switch op {
		case 1:
			return seen.Flags&3 != 0
		case 2:
			return !site.Pure || seen.Flags&2 != 0
		case 3:
			return !site.Pure || seen.Flags&1 != 0
		}
		return true
	case site.Logic:
		switch op {
		case 1:
			return !site.PureRight || seen.Flags&3 != 0
		case 2:
			return !site.PureLeft || seen.Flags&1 != 0
		case 3:
			return !site.PureRight || seen.Flags&2 != 0
		case 4:
			return seen.Flags&7 != 0
		case 5:
			if !site.PureLeft || !site.PureRight {
				return true
			}
			if site.ArithOp == 1 {
				return seen.Flags&4 != 0
			}
			return seen.Flags&3 != 0
		case 6:
			if !site.PureLeft || !site.PureRight {
				return true
			}
			if site.ArithOp == 1 {
				return seen.Flags&3 != 0
			}
			return seen.Flags&4 != 0
		}
		return true
	}
	return true
}

func (job sourceJob) materialize() target.Replacement {
	if job.edit == nil {
		return job.replacement
	}
	e := job.edit
	data := make([]byte, 0, len(job.source)+len(e.After)-(e.End-e.Start))
	data = append(data, job.source[:e.Start]...)
	data = append(data, e.After...)
	data = append(data, job.source[e.End:]...)
	return target.Replacement{Path: e.File, Data: data}
}

func (s *session) compileOnlySource(job sourceJob) bool {
	return job.edit != nil && !s.cfg.SourceOnly && !s.cfg.VerifySurvivors && !s.cfg.Conventional &&
		!s.subprocessTestedPkgs[job.pkgPath] &&
		s.coverage.isUncovered(job.pkgPath, job.edit.File, job.edit.StartLine, job.edit.Column, job.edit.EndLine)
}

func uncoveredSource(result jobResult) jobResult {
	result.finding.Evidence = "coverage-unreached"
	result.finding.Status = "source-survivor"
	result.finding.Detail = "not executed in baseline coverage; pass --verify-survivors to replay"
	return result
}

func (s *session) runSource(ctx context.Context, job sourceJob, baseline commandResult) jobResult {
	return s.runSourceCounted(ctx, job, baseline).jobResult
}

func (s *session) runSourceCounted(ctx context.Context, job sourceJob, baseline commandResult) sourceResult {
	var replays int
	c, builds := s.sourceBatch(ctx, job, baseline)
	if c.bin != nil {
		if s.compileOnlySource(job) {
			return sourceResult{jobResult: uncoveredSource(jobResult{finding: job.finding, runs: builds})}
		}
		run := s.runWithInfraRetries(ctx, "source replay", func() commandResult {
			replays++
			return s.runBatchBinary(ctx, c)
		})
		// A batch can inhibit inlining and exceed the deadline on its own.
		// Only the individually compiled edit can confirm a timeout.
		if run.kind == "failed" || run.kind == "passed" && sameInventory(c.bin.tests, run.events) {
			run.packages = map[string]string{job.pkgPath: "pass"}
			run.inventory = map[string][]string{job.pkgPath: run.events}
			if run.kind == "failed" {
				run.packages[job.pkgPath] = "fail"
			}
			if run.testTimedOut {
				run.timedOutPkgs = map[string]bool{job.pkgPath: true}
			}
			return sourceResult{batched: true, replays: replays, jobResult: s.sourceVerdict(jobResult{finding: job.finding, runs: builds}, job, baseline, run, []string{job.pkgPath}, s.cfg.Timeout)}
		}
	}
	result := s.runIndividualSource(ctx, job, baseline)
	result.runs += builds
	return sourceResult{jobResult: result, replays: replays}
}

func (s *session) individualSession() *session {
	serial := *s
	serial.memWorkers = s.memoryWorkers()
	serial.sharedMemoryBudget = true
	serial.cfg.Jobs = 1
	return &serial
}

func (s *session) runIndividualSource(ctx context.Context, job sourceJob, baseline commandResult) jobResult {
	result := jobResult{finding: job.finding}
	if !s.cfg.SourceOnly && job.edit != nil && job.edit.StaticNonViable() != "" {
		result.finding.Status, result.finding.Evidence, result.finding.Detail = "non-viable", "static", job.edit.StaticNonViable()
		return result
	}
	dir, err := os.MkdirTemp(s.scratch, "source-")
	if err != nil {
		result.err = err
		return result
	}
	defer os.RemoveAll(dir)
	file := job.materialize()
	files := slices.Concat(s.testOverlays, []target.Replacement{file})
	overlay, err := makeOverlay(dir, files)
	if err != nil {
		result.err = err
		return result
	}
	overlayFile := filepath.Join(dir, fmt.Sprintf("source-%d.go", len(s.testOverlays)))
	serial := s.individualSession()
	serial.propagateOverlay = s.subprocessTestedPkgs[job.pkgPath]

	// If baseline coverage proves this AST edit lies entirely inside uncovered code,
	// verify compilation without starting TestMain / external test dependencies.
	if s.compileOnlySource(job) {
		check := serial.compilePackageOverlay(ctx, dir, overlay, job.pkgPath)
		result.runs++
		if check.kind == "build-error" {
			checkDiags := candidateDiagnostics(check, s.cfg.Dir, overlayFile, file.Path)
			if repaired := repairUnused(file.Data, overlayFile, checkDiags); repaired != nil {
				file.Data = repaired
				if err := os.WriteFile(overlayFile, repaired, 0600); err != nil {
					result.err = err
					return result
				}
				check = serial.compilePackageOverlay(ctx, dir, overlay, job.pkgPath)
				result.runs++
			}
		}
		if check.kind == "passed" {
			return uncoveredSource(result)
		}
		result.finding.Evidence = "source-replay"
		if reason, ok := nonViableReason(check); ok {
			result.finding.Status, result.finding.Detail = "non-viable", reason
		} else {
			result.finding.Status, result.finding.Detail = check.kind, check.detail
		}
		return result
	}

	selectedTests := s.relevantTestPackages(job.pkgPath, baseline)
	needsCompileCheck := len(s.cfg.TestPatterns) != 0 && job.pkgPath != "" && !s.testedDeps[job.pkgPath]
	if needsCompileCheck {
		check := serial.compilePackageOverlay(ctx, dir, overlay, job.pkgPath)
		result.runs++
		if check.kind == "build-error" && job.edit != nil {
			checkDiags := candidateDiagnostics(check, s.cfg.Dir, overlayFile, file.Path)
			if repaired := repairUnused(file.Data, overlayFile, checkDiags); repaired != nil {
				file.Data = repaired
				if err := os.WriteFile(overlayFile, repaired, 0600); err != nil {
					result.err = err
					return result
				}
				check = serial.compilePackageOverlay(ctx, dir, overlay, job.pkgPath)
				result.runs++
			}
		}
		if check.kind != "passed" {
			result.finding.Evidence = "source-replay"
			if reason, ok := nonViableReason(check); ok && job.edit != nil {
				result.finding.Status, result.finding.Detail = "non-viable", reason
			} else {
				result.finding.Status, result.finding.Detail = check.kind, check.detail
			}
			return result
		}
	}
	limit := s.cfg.Timeout
	runEverything := func() (commandResult, int) {
		// When multiple test packages cover job.pkgPath and the target's own package is first,
		// run the local package first so fast unit tests kill mutants before slower importers.
		if len(selectedTests) > 1 && selectedTests[0] == job.pkgPath && len(s.virtualDirs) == 0 {
			first := serial.runWithInfraRetries(ctx, "source replay", func() commandResult {
				return serial.goTestMutant(ctx, overlay, selectedTests[0])
			})
			runs := 1
			if first.kind != "passed" {
				return first, runs
			}
			if !baselineSubsetMatches(baseline, first, selectedTests[:1]) {
				first.packages = nil // trigger inventory mismatch check below
				return first, runs
			}
			rest := serial.runWithInfraRetries(ctx, "source replay", func() commandResult {
				return serial.goTestMutant(ctx, overlay, selectedTests[1:]...)
			})
			runs++
			if rest.kind == "passed" {
				merged := mergeCommandResults(first, rest)
				return merged, runs
			}
			return rest, runs
		}
		patterns := selectedTests
		if len(patterns) == 0 {
			patterns = s.testPatterns()
		}
		res := serial.runWithInfraRetries(ctx, "source replay", func() commandResult {
			return serial.goTestMutant(ctx, overlay, patterns...)
		})
		return res, 1
	}
	runTestSet := func() (commandResult, int) {
		focused, focusedRuns, confirmed := serial.goTestFocused(ctx, overlay, selectedTests)
		if confirmed {
			limit, result.focus = s.focus.limit, s.focus
			return focused, focusedRuns
		}
		run, runs := runEverything()
		return run, focusedRuns + runs
	}
	run, nRuns := runTestSet()
	result.runs += nRuns
	if run.kind == "build-error" && job.edit != nil {
		diagnostics := candidateDiagnostics(run, s.cfg.Dir, overlayFile, file.Path)
		if repaired := repairUnused(file.Data, overlayFile, diagnostics); repaired != nil {
			if err := os.WriteFile(overlayFile, repaired, 0600); err != nil {
				result.err = err
				return result
			}
			run, nRuns = runTestSet()
			result.runs += nRuns
		}
	}
	return s.sourceVerdict(result, job, baseline, run, selectedTests, limit)
}

func (s *session) sourceVerdict(result jobResult, job sourceJob, baseline, run commandResult, selectedTests []string, limit time.Duration) jobResult {
	f := &result.finding
	f.Evidence = "source-replay"
	if transientBuildFailure(baseline, run) {
		if len(run.failed) != 0 {
			run.kind = "failed"
		} else {
			f.Status, f.Detail = "unstable", transientBuildDetail(baseline, run)
			return result
		}
	}
	switch {
	case run.kind == "passed":
		if !baselineSubsetMatches(baseline, run, selectedTests) {
			f.Status, f.Detail = "unstable", "source replay ran a different test inventory"
		} else if f.Rule == "revert" {
			f.Status = "untested-change"
		} else {
			f.Status = "source-survivor"
		}
	case run.kind == "failed":
		result.signalKilled = run.signalKilled
		result.blame(run, singleFailedPackage(run))
		f.Status, f.Tests = "killed", run.failed
		if run.crashed {
			if run.crashReason != "" {
				f.Detail = crashKillDetail + ": " + run.crashReason
			} else {
				f.Detail = crashKillDetail
			}
		}
	case run.kind == "build-error" && job.edit != nil:
		if reason, ok := nonViableReason(run); ok {
			f.Status, f.Detail = "non-viable", reason
		} else {
			f.Status, f.Detail = run.kind, run.detail
		}
	default:
		f.Status, f.Detail, f.Tests = run.kind, run.detail, run.hanging
		result.stoppedHung = run.stoppedHung
		if run.testTimedOut && run.exceeded(limit) {
			result.deadlineExceeded = true
			if len(run.timedOutPkgs) == 1 {
				for result.timedOutPkg = range run.timedOutPkgs {
				}
			}
		}
	}
	return result
}

// transientBuildFailure reports whether the only packages that failed to build
// are ones the baseline never saw. A test that writes and removes Go files below
// the module makes such a package visible to the ./... pattern of another
// worker; its compiler errors say nothing about the mutant.
func transientBuildFailure(baseline, run commandResult) bool {
	return run.kind == "build-error" && len(transientPackages(baseline, run)) != 0
}

// transientPackages returns nil when any package of the baseline failed without
// running a test, because that build failure can come from the mutant.
func transientPackages(baseline, run commandResult) []string {
	if len(baseline.packages) == 0 {
		return nil
	}
	var transient []string
	for pkg, state := range run.packages {
		if state != "fail" || len(run.inventory[pkg]) != 0 {
			continue
		}
		if _, known := baseline.packages[pkg]; known {
			return nil
		}
		transient = append(transient, pkg)
	}
	slices.Sort(transient)
	return transient
}

func transientBuildDetail(baseline, run commandResult) string {
	detail := "a package that was not in the baseline failed to build: " + summarizeList(transientPackages(baseline, run), 3)
	if len(run.diagnostics) != 0 {
		detail += ": " + run.diagnostics[0].message
	}
	return detail
}

// singleFailedPackage returns the only package with a failed test. A crash leaves
// no failed test behind, so then it is the only package that failed.
func singleFailedPackage(run commandResult) string {
	failed := slices.Collect(maps.Keys(run.pkgFailedTests))
	if len(failed) == 0 {
		for pkg, state := range run.packages {
			if state == "fail" {
				failed = append(failed, pkg)
			}
		}
	}
	if len(failed) != 1 {
		return ""
	}
	return failed[0]
}

func (s *session) relevantTestPackages(pkgPath string, baseline commandResult) []string {
	if pkgPath == "" || len(s.virtualDirs) != 0 || len(s.testPkgsForTarget) == 0 {
		return nil
	}
	candidates := s.testPkgsForTarget[pkgPath]
	if len(candidates) == 0 {
		return nil
	}
	var passing []string
	for _, tp := range candidates {
		if baseline.packages[tp] == "pass" && len(baseline.inventory[tp]) > 0 {
			passing = append(passing, tp)
		}
	}
	return passing
}

func baselineSubsetMatches(baseline, run commandResult, subset []string) bool {
	if len(subset) == 0 {
		return maps.Equal(baseline.packages, run.packages) && maps.EqualFunc(baseline.inventory, run.inventory, sameInventory)
	}
	if len(run.packages) != len(subset) {
		return false
	}
	for _, pkg := range subset {
		if run.packages[pkg] != baseline.packages[pkg] {
			return false
		}
		if !sameInventory(baseline.inventory[pkg], run.inventory[pkg]) {
			return false
		}
	}
	return true
}

func mergeCommandResults(a, b commandResult) commandResult {
	merged := b
	merged.packages = make(map[string]string, len(a.packages)+len(b.packages))
	maps.Copy(merged.packages, a.packages)
	maps.Copy(merged.packages, b.packages)
	merged.inventory = make(map[string][]string, len(a.inventory)+len(b.inventory))
	maps.Copy(merged.inventory, a.inventory)
	maps.Copy(merged.inventory, b.inventory)
	return merged
}

func (s *session) compilePackageOverlay(ctx context.Context, dir, overlay, pkgPath string) commandResult {
	outBin := filepath.Join(dir, "compile-check.test"+exeSuffix())
	defer os.Remove(outBin)
	args := []string{"test", "-json", "-c", "-o", outBin, "-p=1", "-vet=off", "-overlay=" + overlay}
	args = append(args, s.buildFlags()...)
	args = append(args, pkgPath)
	return s.recordKillGrace(runCommandGrace(ctx, s.cfg.BuildTimeout, s.killGrace(), s.cfg.Dir, s.workerEnv(), "go", args...))
}
