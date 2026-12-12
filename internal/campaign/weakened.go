package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func previousTestSelection(ctx context.Context, cfg Config) ([]target.Replacement, []target.Package, []target.Package, error) {
	testFiles, err := previousTestFiles(ctx, cfg.Dir, cfg.Since)
	if err != nil {
		return nil, nil, nil, err
	}
	testdataFiles, err := previousTestdataFiles(ctx, cfg.Dir, cfg.Since)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(testFiles) == 0 && len(testdataFiles) == 0 {
		return nil, nil, nil, nil
	}
	cfg = selectedTestConfig(cfg)
	packages, _, err := resolveTestPackages(ctx, cfg, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	dirs := make(map[string]bool, len(packages))
	for _, pkg := range packages {
		dirs[pkg.Dir] = true
	}
	var cachedPrior []target.Package
	unfilteredCount := len(testFiles) + len(testdataFiles)
	if slices.ContainsFunc(testFiles, func(f target.Replacement) bool { return f.Data != nil && !dirs[filepath.Dir(f.Path)] }) {
		dir, err := os.MkdirTemp("", "tmt-previous-test-selection-")
		if err != nil {
			return nil, nil, nil, err
		}
		defer os.RemoveAll(dir)
		overlay, err := makeOverlay(dir, slices.Concat(testFiles, testdataFiles))
		if err != nil {
			return nil, nil, nil, err
		}
		prior, _, err := resolveTestPackages(ctx, cfg, nil, overlay)
		if err != nil {
			// The old overlay will receive an explicit precheck verdict.
			return slices.Concat(testFiles, testdataFiles), packages, nil, nil
		}
		for _, pkg := range prior {
			dirs[pkg.Dir] = true
		}
		if !slices.Contains(cfg.TestPatterns, "importers") {
			cachedPrior = prior
		}
	}
	root, _, err := gitBase(ctx, cfg.Dir, cfg.Since)
	if err != nil {
		return nil, nil, nil, err
	}
	testFiles = slices.DeleteFunc(testFiles, func(f target.Replacement) bool { return !dirs[filepath.Dir(f.Path)] })
	testdataFiles = slices.DeleteFunc(testdataFiles, func(f target.Replacement) bool {
		owner, ok := testdataOwnerDir(root, f.Path)
		return !ok || !dirs[owner]
	})
	selected := slices.Concat(testFiles, testdataFiles)
	if len(selected) != unfilteredCount {
		cachedPrior = nil
	}
	return selected, packages, cachedPrior, nil
}

func selectedTestConfig(cfg Config) Config {
	if len(cfg.TestPatterns) == 0 {
		cfg.TestPatterns = cfg.Patterns
	}
	return cfg
}

type previousCandidate struct {
	finding Finding
	probe   *probeJob
	source  *sourceJob
}

func (s *session) findingInScope(changed target.Scope, f Finding) bool {
	if f.Rule == "revert" {
		return true
	}
	start, end := f.spanLines()
	return changed.Contains(filepath.Join(s.cfg.Dir, filepath.FromSlash(f.File)), start, end)
}

func (s *session) hasUnchangedCandidates(changed target.Scope) bool {
	for _, site := range s.sites {
		if site.String || site.IsSchemata() || changed.Contains(site.File, site.StartLine, site.EndLine) {
			continue
		}
		for _, candidate := range analysis.PreviewSite(site.Op, site.Domain, site.Margin, site.Float, !s.cfg.Conventional) {
			if !s.comparisonEnabled(candidate.Kind) {
				continue
			}
			job := probeJob{site: site, candidate: candidate}
			job.finding = s.describe(job, analysis.Summary{})
			if s.enabled(job.finding) && !s.isIgnored(job.finding) {
				return true
			}
		}
	}
	for i := range s.sources {
		f := s.sources[i].finding
		if s.sources[i].edit != nil && !s.findingInScope(changed, f) && s.enabled(f) && !s.isIgnored(f) {
			return true
		}
	}
	return false
}

func (s *session) restrictToScope(changed target.Scope, reverts map[string][]target.Replacement, report *Report) {
	for pi := range s.packages {
		pkg := &s.packages[pi]
		for _, file := range pkg.Files {
			neededSites := make(map[*target.Site]bool)
			keptEdits := file.Edits[:0]
			for _, edit := range file.Edits {
				if changed.Contains(edit.File, edit.StartLine, edit.EndLine) {
					keptEdits = append(keptEdits, edit)
					if edit.Site != nil {
						neededSites[edit.Site] = true
					}
				}
			}
			file.Edits = keptEdits

			keptSites := file.Sites[:0]
			for _, site := range file.Sites {
				if changed.Contains(site.File, site.StartLine, site.EndLine) || neededSites[site] {
					keptSites = append(keptSites, site)
				}
			}
			file.Sites = keptSites

			keptAuto := file.AutoSuppressed[:0]
			for _, auto := range file.AutoSuppressed {
				if changed.Contains(file.Path, auto.Line, auto.Line) {
					keptAuto = append(keptAuto, auto)
				}
			}
			file.AutoSuppressed = keptAuto
		}
	}
	s.sites = nil
	s.sources = nil
	s.untestedSources = nil
	s.excludedFileCount = 0
	s.replacements = s.collect(reverts)
	report.Sites = 0
	for _, site := range s.sites {
		if !site.IsSchemata() && changed.Contains(site.File, site.StartLine, site.EndLine) {
			report.Sites++
		}
	}
}

type precheckedPrevious struct {
	prior           session
	baselineOverlay string
	base            commandResult
	failedDetail    string
}

func (p *precheckedPrevious) close() {
	if p != nil && p.prior.scratch != "" {
		_ = os.RemoveAll(p.prior.scratch)
		p.prior.scratch = ""
	}
}

func isIncompatiblePreviousBaseline(base commandResult) bool {
	if base.deadlineExceeded || base.testTimedOut || base.signalKilled || base.exitCode < 0 || base.abnormalReason == "signal" || base.kind == "timeout" || base.kind == "cancelled" {
		return false
	}
	switch base.kind {
	case "build-error", "failed":
		return true
	case "error":
		if isEnvironmentalCommandFailure(base.detail) {
			return false
		}
		return base.exitCode == 1 || base.exitCode == 2
	}
	return false
}

func isEnvironmentalCommandFailure(detail string) bool {
	lower := strings.ToLower(detail)
	return strings.Contains(lower, "no space left on device") ||
		strings.Contains(lower, "resource temporarily unavailable") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "cannot allocate memory")
}

func isIncompatibleLoadError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var resErr *testPackageResolutionError
	return errors.As(err, &resErr)
}

// confirmPreviousSubprocessKill re-checks a mutant the previous tests did not
// kill in the instrumented binary. A previous test that kills it only through
// a child it builds never saw the probe mutation, so the real edit decides.
// The probe result is kept unless the source run kills the mutant or cannot
// be resolved.
func (s *session) confirmPreviousSubprocessKill(ctx context.Context, job probeJob, res jobResult, base commandResult) jobResult {
	if res.err != nil || !s.siteSubprocessTested(job.site) {
		return res
	}
	probe := sourceResult{jobResult: res}
	switch res.finding.Status {
	case "":
		// No previous test binary observed a distinguishing input.
		probe.finding = job.finding
		probe.finding.Status = "input-gap"
	case "input-gap", "assertion-gap":
	default:
		return res
	}
	checked := s.confirmSubprocessSurvivor(ctx, job, probe, base)
	if checked.err != nil {
		res.err = checked.err
		return res
	}
	switch checked.finding.Status {
	case "input-gap", "assertion-gap", "source-survivor":
		res.runs += checked.replays
		return res
	}
	out := checked.jobResult
	out.runs = res.runs + checked.replays
	return out
}

// withPreviousSubprocessPackages extends the subprocess-tested packages with
// those whose previous tests (the base revision's test files in files) spawn
// subprocesses, so a child-binary test deleted by the change is still replayed
// with the edit exported to its build. A previous subprocess test in a
// directory that is not a target package may test any target, so it marks
// them all.
func (s *session) withPreviousSubprocessPackages(files []target.Replacement) map[string]bool {
	result := maps.Clone(s.subprocessTestedPkgs)
	if result == nil {
		result = make(map[string]bool)
	}
	byDir := make(map[string][]*ast.File)
	fset := token.NewFileSet()
	for _, f := range files {
		if f.Data == nil || !strings.HasSuffix(f.Path, "_test.go") {
			continue
		}
		tree, err := parser.ParseFile(fset, f.Path, f.Data, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		dir := filepath.Dir(f.Path)
		byDir[dir] = append(byDir[dir], tree)
	}
	for dir, trees := range byDir {
		var owners []target.Package
		for _, pkg := range s.packages {
			if pkg.Path != "" && pkg.Dir == dir {
				owners = append(owners, pkg)
			}
		}
		isMain := slices.ContainsFunc(owners, func(pkg target.Package) bool { return pkg.Name == "main" })
		execImport := slices.ContainsFunc(trees, func(tree *ast.File) bool {
			return slices.ContainsFunc(tree.Imports, func(spec *ast.ImportSpec) bool { return spec.Path.Value == `"os/exec"` })
		})
		if !slices.ContainsFunc(trees, func(tree *ast.File) bool { return fileHasSubprocessTest(tree, isMain, execImport) }) {
			continue
		}
		if len(owners) == 0 {
			owners = s.packages
		}
		for _, pkg := range owners {
			if pkg.Path != "" {
				result[pkg.Path] = true
			}
		}
	}
	return result
}

func (s *session) precheckPreviousTests(ctx context.Context, report *Report, files []target.Replacement, cachedPriorPkgs []target.Package, hasProdChanges bool) (*precheckedPrevious, bool, error) {
	dir, err := os.MkdirTemp(s.scratch, "previous-tests-")
	if err != nil {
		return nil, false, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()
	prior := *s
	prior.scratch, prior.consumers, prior.testOverlays, prior.journal, prior.coverage, prior.testPkgsForTarget, prior.virtualDirs = dir, nil, files, nil, coverageIndex{}, nil, nil
	prior.subprocessTestedPkgs = s.withPreviousSubprocessPackages(files)
	baselineOverlay, err := makeOverlay(dir, files)
	if err != nil {
		return nil, false, err
	}
	if len(cachedPriorPkgs) > 0 {
		prior.testPackages = cachedPriorPkgs
		prior.resolvedTestPatterns = nil
	} else {
		setup, cancel := context.WithTimeout(ctx, s.cfg.BuildTimeout)
		prior.testPackages, prior.resolvedTestPatterns, err = resolveTestPackages(setup, selectedTestConfig(s.cfg), s.packages, baselineOverlay)
		setupDeadline := errors.Is(setup.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if !setupDeadline && hasProdChanges && isIncompatibleLoadError(err) {
				return nil, true, nil
			}
			return &precheckedPrevious{failedDetail: "could not load previous test packages: " + err.Error()}, false, nil
		}
	}
	virtualNotes, err := prior.setVirtualDirs(ctx, files)
	if err != nil {
		return nil, false, err
	}
	priorBase := prior
	if prior.baselineTimeout > 0 {
		priorBase.cfg.Timeout = prior.baselineTimeout
		if priorBase.cfg.BuildTimeout < prior.baselineTimeout {
			priorBase.cfg.BuildTimeout = prior.baselineTimeout
		}
	}
	base := priorBase.goTest(ctx, baselineOverlay, prior.testPatterns()...)
	report.PreviousRuns++
	if base.kind != "passed" {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if base.kind == "cancelled" {
			return nil, false, context.Canceled
		}
		if hasProdChanges && isIncompatiblePreviousBaseline(base) {
			return nil, true, nil
		}
		return &precheckedPrevious{failedDetail: appendVirtualDirNotes(summarizePreviousTestFailure(base.kind, base.detail), virtualNotes)}, false, nil
	}
	cleanup = false
	return &precheckedPrevious{
		prior:           prior,
		baselineOverlay: baselineOverlay,
		base:            base,
	}, false, nil
}

func (s *session) countCandidateScopeSplit(changed target.Scope, reached [][]*consumer, probeJobs []probeJob, noCurrentTests, includeUnplannedScoped bool) (scopedCount, unchangedCount int) {
	evaluated := make(map[string]bool, len(probeJobs))
	for _, job := range probeJobs {
		evaluated[job.finding.ID] = true
		if s.findingInScope(changed, job.finding) {
			scopedCount++
		} else {
			unchangedCount++
		}
	}
	for _, site := range s.sites {
		if site.String || site.IsSchemata() {
			continue
		}
		inScope := changed.Contains(site.File, site.StartLine, site.EndLine)
		if inScope && !includeUnplannedScoped {
			continue
		}
		var siteReached []*consumer
		if site.ID < len(reached) {
			siteReached = reached[site.ID]
		}
		for _, candidate := range analysis.PreviewSite(site.Op, site.Domain, site.Margin, site.Float, !s.cfg.Conventional) {
			if !s.comparisonEnabled(candidate.Kind) {
				continue
			}
			job := probeJob{site: site, candidate: candidate}
			job.finding = s.describe(job, analysis.Summary{})
			if !s.enabled(job.finding) || s.isIgnored(job.finding) || evaluated[job.finding.ID] {
				continue
			}
			if inScope {
				scopedCount++
				continue
			}
			if len(siteReached) == 0 {
				unchangedCount++
				continue
			}
			if candidate.Kind == "threshold" || candidate.Kind == "margin" {
				for _, bin := range siteReached {
					if candidate.Infects(site.Op, bin.seen[site.ID]) {
						unchangedCount++
						break
					}
				}
			}
		}
	}
	for i := range s.sources {
		f := s.sources[i].finding
		if s.findingInScope(changed, f) {
			scopedCount++
		} else if !noCurrentTests || (s.sources[i].edit != nil && !s.isIgnored(f) && s.enabled(f)) {
			unchangedCount++
		}
	}
	for i := range s.untestedSources {
		f := s.untestedSources[i].finding
		if !s.findingInScope(changed, f) && s.untestedSources[i].edit != nil && !s.isIgnored(f) && s.enabled(f) {
			unchangedCount++
		}
	}
	return scopedCount, unchangedCount
}

type evalAttempt struct {
	res     jobResult
	started bool
}

func markInterruptedPendingComparison(f Finding) Finding {
	f.Status = "not-evaluated"
	f.Evidence = "interrupted"
	f.Detail = "interrupted before weakened-test comparison"
	f.Witness = nil
	f.SourceWitness = nil
	f.LikelyEquivalent = nil
	return f
}

func (s *session) comparePrevious(ctx context.Context, report *Report, changed target.Scope, files []target.Replacement, reached [][]*consumer, allObserved []Finding, noCurrentTests bool, prechecked *precheckedPrevious, hasProdChanges bool) error {
	defer prechecked.close()
	candidates, unsettled, deferredEvalIDs, deferredKilled, deferredUneval, err := s.previousCandidates(ctx, report, allObserved, changed, reached, noCurrentTests)
	if err != nil {
		return err
	}
	wc := &WeakenedChecksSummary{
		Unevaluated: deferredUneval,
	}
	evaluatedIDs := make(map[string]bool)
	extraEvaluated := 0
	for _, f := range allObserved {
		if !s.findingInScope(changed, f) && f.Status != "" {
			if f.ID != "" {
				evaluatedIDs[f.ID] = true
			} else {
				extraEvaluated++
			}
			if isIncompleteVerdict(f.Status) {
				wc.Incomplete++
			}
		}
	}
	for id := range deferredEvalIDs {
		if id != "" {
			evaluatedIDs[id] = true
		} else {
			extraEvaluated++
		}
	}
	wc.Incomplete += len(unsettled)
	for _, c := range candidates {
		if c.finding.ID != "" {
			evaluatedIDs[c.finding.ID] = true
		} else {
			extraEvaluated++
		}
	}
	wc.Evaluated = len(evaluatedIDs) + extraEvaluated

	s.resetReportToScope(report, changed, reached, allObserved, deferredKilled)
	for _, f := range unsettled {
		s.recordFinding(report, f, false)
	}
	report.Unevaluated += deferredUneval
	report.Incomplete += deferredUneval
	recordAllPending := func() {
		for _, c := range candidates {
			s.recordFinding(report, markInterruptedPendingComparison(c.finding), false)
			wc.PendingComparison++
		}
		report.WeakenedChecks = wc
	}
	recordAllUnconfirmed := func(detail string) {
		for _, c := range candidates {
			f := c.finding
			f.Status = "not-evaluated"
			f.Evidence = "previous-tests"
			f.Detail = detail
			f.Witness = nil
			f.SourceWitness = nil
			f.LikelyEquivalent = nil
			s.recordFinding(report, f, false)
			wc.Incomplete++
		}
		report.WeakenedChecks = wc
	}
	if ctx.Err() != nil {
		recordAllPending()
		return ctx.Err()
	}
	if len(candidates) == 0 {
		if wc.Evaluated > 0 || wc.Incomplete > 0 || wc.Unevaluated > 0 {
			report.WeakenedChecks = wc
		}
		return nil
	}
	if prechecked == nil {
		var skipped bool
		prechecked, skipped, err = s.precheckPreviousTests(ctx, report, files, nil, hasProdChanges)
		defer prechecked.close()
		if err != nil {
			if ctx.Err() != nil {
				recordAllPending()
			}
			return err
		}
		if skipped {
			report.WeakenedChecks = &WeakenedChecksSummary{SkippedReason: "incompatible_previous_tests"}
			if s.cfg.Warn != nil {
				fmt.Fprintf(s.cfg.Warn, "note: skipped weakened-test checks (previous tests since %s did not pass against current code)\n", s.cfg.Since)
			}
			return nil
		}
	}
	if prechecked.failedDetail != "" {
		recordAllUnconfirmed(prechecked.failedDetail)
		return nil
	}
	prior := prechecked.prior
	base := prechecked.base
	dir := prior.scratch
	var priorReached [][]*consumer
	if slices.ContainsFunc(candidates, func(c previousCandidate) bool { return c.probe != nil }) {
		probeDir, err := os.MkdirTemp(dir, "probes-")
		if err != nil {
			return err
		}
		prior.overlay, err = makeOverlay(probeDir, slices.Concat(s.replacements, files))
		if err != nil {
			return err
		}
		var scratchReport Report
		priorInstrTimeout := max(prior.cfg.Timeout, prior.baselineTimeout)
		if err := prior.prepare(ctx, base, priorInstrTimeout, &scratchReport); err != nil {
			if ctx.Err() != nil {
				recordAllPending()
				return ctx.Err()
			}
			recordAllUnconfirmed("could not instrument previous tests: " + err.Error())
			return nil
		}
		priorReached = prior.reachedConsumers()
	}
	cmpProgress := startProgress(s.cfg.Warn, "weakened-test comparisons", len(candidates))
	results := parallel(ctx, s.cfg.Jobs, len(candidates), func(i int) evalAttempt {
		candidate := candidates[i]
		var res jobResult
		if candidate.source != nil {
			res = prior.runSource(ctx, *candidate.source, base)
		} else {
			job := *candidate.probe
			for _, bin := range priorReached[job.site.ID] {
				if job.candidate.Infects(job.site.Op, bin.seen[job.site.ID]) {
					job.consumers = append(job.consumers, bin)
				}
			}
			res = prior.replay(ctx, job)
			// A previous test that only kills the mutant through a child it
			// builds never saw the probe mutation; ask the real edit.
			res = prior.confirmPreviousSubprocessKill(ctx, job, res, base)
		}
		cmpProgress.record(res.finding.Status)
		return evalAttempt{res: res, started: true}
	})
	cmpProgress.stop()
	for i, att := range results {
		result := att.res
		report.PreviousRuns += result.runs
		completed := att.started && result.err == nil && result.finding.Status != "cancelled"
		if !completed {
			if result.err != nil && ctx.Err() == nil && !errors.Is(result.err, context.Canceled) {
				return result.err
			}
			s.recordFinding(report, markInterruptedPendingComparison(candidates[i].finding), false)
			wc.PendingComparison++
			continue
		}
		if result.signalKilled {
			f := candidates[i].finding
			f.Status, f.Evidence = "not-evaluated", "previous-tests"
			detail := result.finding.Detail
			if detail == "" {
				detail = "terminated by external signal"
			}
			f.Detail = fmt.Sprintf("previous test comparison interrupted by signal: %s", detail)
			f.Witness = nil
			f.SourceWitness = nil
			f.LikelyEquivalent = nil
			s.recordFinding(report, f, false)
			wc.Incomplete++
		} else if result.finding.Status == "killed" {
			f := candidates[i].finding
			f.Status, f.Evidence, f.Tests = "weakened-test", "previous-tests", result.finding.Tests
			f.Detail = "previous tests caught this mutation on the current source"
			s.recordFinding(report, f, false)
			wc.Weakened++
		} else if previousUnconfirmed(result.finding.Status) {
			f := candidates[i].finding
			f.Status, f.Evidence = "not-evaluated", "previous-tests"
			f.Detail = fmt.Sprintf("previous test comparison %s: %s", result.finding.Status, result.finding.Detail)
			f.Witness = nil
			f.SourceWitness = nil
			f.LikelyEquivalent = nil
			s.recordFinding(report, f, false)
			wc.Incomplete++
		}
	}
	report.WeakenedChecks = wc
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func recordResolvedID(report *Report, f Finding) {
	if f.ID == "" {
		return
	}
	if report.EvaluatedIDs == nil {
		report.EvaluatedIDs = make(map[string]bool)
	}
	report.EvaluatedIDs[f.ID] = true
	if f.LegacyID != "" {
		report.EvaluatedIDs[f.LegacyID] = true
	}
}

func (s *session) resetReportToScope(report *Report, changed target.Scope, reached [][]*consumer, allObserved []Finding, extraResolved []Finding) {
	report.Sites = 0
	report.Killed = 0
	report.TimedOut = 0
	report.Unreached = 0
	report.Rejected = 0
	report.Incomplete = 0
	report.Suppressed = 0
	report.Findings = report.Findings[:0]
	s.hiddenFindings = nil
	report.EvaluatedIDs = nil
	for _, site := range s.sites {
		if site.IsSchemata() {
			continue
		}
		if !changed.Contains(site.File, site.StartLine, site.EndLine) {
			continue
		}
		report.Sites++
		if reached != nil && site.ID < len(reached) && len(reached[site.ID]) == 0 {
			f := Finding{Status: "unreached", File: s.rel(site.File), Line: site.Line, Column: site.Column,
				StartLine: site.StartLine, EndLine: site.EndLine, Expression: site.Expression}
			s.identify(&f)
			if s.enabled(f) && !s.isIgnored(f) {
				report.Unreached++
				if s.cfg.ShowUnreached {
					report.Findings = append(report.Findings, f)
				}
			}
		}
	}
	for _, f := range allObserved {
		if isIncompleteVerdict(f.Status) || s.findingInScope(changed, f) {
			s.recordFinding(report, f, f.Detail == "killed by timeout")
		} else if (f.Status == "killed" || f.Status == "non-viable") && !s.isIgnored(f) {
			// Record newly killed/non-viable unchanged IDs so --since --write-baseline prunes
			// fixed baseline entries while preserving still-surviving unchanged gaps.
			recordResolvedID(report, f)
		}
	}
	for _, f := range extraResolved {
		if !s.isIgnored(f) {
			recordResolvedID(report, f)
		}
	}
}

func isIncompleteVerdict(status string) bool {
	switch status {
	case "", "killed", "non-viable", "unreached":
		return false
	}
	return !isGapStatus(status)
}

// Go overlays can expose a package whose directory was deleted, and tests may
// open files under testdata/ relative to the package directory. Give deleted
// packages and packages with changed testdata/ a private physical execution
// directory populated with the base revision's Git-tracked testdata/. For a
// package whose directory still exists, every other entry of the current
// package directory is mirrored so sibling fixtures stay visible. The returned
// notes describe entries that could not be reproduced faithfully.
func (s *session) setVirtualDirs(ctx context.Context, files []target.Replacement) ([]string, error) {
	changedTestdata := make(map[string]bool)
	if s.cfg.Since != "" {
		if root, _, err := gitBase(ctx, s.cfg.Dir, s.cfg.Since); err == nil {
			for _, f := range files {
				if owner, ok := testdataOwnerDir(root, f.Path); ok {
					changedTestdata[owner] = true
				}
			}
		}
	}
	var notes []string
	for _, pkg := range s.testPackages {
		missingDir := false
		if _, err := os.Stat(pkg.Dir); err != nil {
			if !os.IsNotExist(err) {
				return notes, err
			}
			missingDir = true
		}
		if !missingDir && !changedTestdata[pkg.Dir] {
			continue
		}
		dir, err := os.MkdirTemp(s.scratch, "virtual-test-package-")
		if err != nil {
			return notes, err
		}
		if !missingDir {
			mirrored, err := mirrorPackageDir(pkg.Dir, dir)
			if err != nil {
				return notes, err
			}
			notes = append(notes, mirrored...)
		}
		if s.cfg.Since != "" {
			_, restoreNotes, err := restorePreviousTestdata(ctx, s.cfg.Dir, s.cfg.Since, pkg.Dir, dir)
			if err != nil {
				return notes, err
			}
			notes = append(notes, restoreNotes...)
		}
		if s.virtualDirs == nil {
			s.virtualDirs = make(map[string]string)
		}
		s.virtualDirs[pkg.Path] = dir
	}
	return notes, nil
}

// appendVirtualDirNotes lists testdata entries that could not be restored, at
// most eight, so a failing previous baseline explains itself.
func appendVirtualDirNotes(detail string, notes []string) string {
	if len(notes) == 0 {
		return detail
	}
	var b strings.Builder
	b.WriteString(detail)
	b.WriteString("\nnot reproduced in the previous-test directory:")
	for _, note := range notes[:min(8, len(notes))] {
		b.WriteString("\n  " + note)
	}
	if len(notes) > 8 {
		fmt.Fprintf(&b, "\n  ... and %d more", len(notes)-8)
	}
	return b.String()
}

func summarizePreviousTestFailure(kind, detail string) string {
	header := fmt.Sprintf("previous tests did not pass on the current source (%s)", kind)
	if strings.TrimSpace(detail) == "" {
		return header
	}
	type testEvent struct {
		Action  string `json:"Action"`
		Package string `json:"Package"`
		Test    string `json:"Test"`
		Output  string `json:"Output"`
	}
	var failedTests []string
	outputsByTest := make(map[string][]string)
	var pkgOutputs []string
	parsedAny := false
	for line := range strings.SplitSeq(detail, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev testEvent
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Action == "" {
			continue
		}
		parsedAny = true
		switch ev.Action {
		case "fail":
			if ev.Test != "" && !slices.Contains(failedTests, ev.Test) {
				failedTests = append(failedTests, ev.Test)
			}
		case "output":
			msg := strings.TrimSpace(ev.Output)
			if msg == "" || strings.HasPrefix(msg, "=== RUN") || strings.HasPrefix(msg, "=== PAUSE") ||
				strings.HasPrefix(msg, "=== CONT") || strings.HasPrefix(msg, "--- PASS") ||
				strings.HasPrefix(msg, "--- FAIL") || strings.HasPrefix(msg, "--- SKIP") ||
				msg == "FAIL" || msg == "PASS" || strings.HasPrefix(msg, "FAIL\t") ||
				strings.HasPrefix(msg, "ok\t") || strings.HasPrefix(msg, "?\t") {
				continue
			}
			if ev.Test != "" {
				outputsByTest[ev.Test] = append(outputsByTest[ev.Test], msg)
			} else {
				pkgOutputs = append(pkgOutputs, msg)
			}
		}
	}
	if !parsedAny {
		return header + "\n" + strings.TrimSpace(detail)
	}
	var b strings.Builder
	b.WriteString(header)
	missingFixture := false
	if len(failedTests) > 0 {
		fmt.Fprintf(&b, "\nfailing tests: %s", strings.Join(failedTests, ", "))
		shown := 0
		for _, name := range failedTests {
			for _, msg := range outputsByTest[name] {
				if shown < 8 {
					fmt.Fprintf(&b, "\n%s: %s", name, msg)
					shown++
				}
				if looksLikeMissingFile(msg) {
					missingFixture = true
				}
			}
		}
	} else if len(pkgOutputs) > 0 {
		for _, msg := range pkgOutputs[:min(8, len(pkgOutputs))] {
			fmt.Fprintf(&b, "\n%s", msg)
			if looksLikeMissingFile(msg) {
				missingFixture = true
			}
		}
	}
	if missingFixture {
		b.WriteString("\nhint: previous tests could not open a required file; when testdata/ changed, previous tests run in a private package directory where testdata/ holds the base revision's Git-tracked files and every other entry links to the current package directory; files outside the package directory must exist on disk")
	}
	return b.String()
}

func looksLikeMissingFile(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "no such file or directory") ||
		strings.Contains(lower, "cannot find the file") ||
		strings.Contains(lower, "cannot find the path")
}

func (s *session) testDirectory(pkg target.Package) string {
	if dir := s.virtualDirs[pkg.Path]; dir != "" {
		return dir
	}
	return pkg.Dir
}

func (s *session) goTestWithVirtualPackages(ctx context.Context, overlay string, failfast bool) commandResult {
	var physical, virtual []target.Package
	for _, pkg := range s.testPackages {
		if s.virtualDirs[pkg.Path] == "" {
			physical = append(physical, pkg)
		} else {
			virtual = append(virtual, pkg)
		}
	}
	result := commandResult{kind: "passed", inventory: make(map[string][]string), packages: make(map[string]string)}
	if len(physical) != 0 {
		patterns := make([]string, len(physical))
		for i, pkg := range physical {
			patterns[i] = pkg.Path
		}
		result = s.goTestCommand(ctx, overlay, failfast, patterns...)
		if (result.kind != "passed" && result.kind != "failed") || result.signalKilled || result.exitCode < 0 || result.abnormalReason == "signal" {
			return result
		}
		if failfast && result.kind == "failed" {
			return result
		}
		if result.inventory == nil {
			result.inventory = make(map[string][]string)
		}
		if result.packages == nil {
			result.packages = make(map[string]string)
		}
	}
	dir, err := os.MkdirTemp(s.scratch, "virtual-test-build-")
	if err != nil {
		return commandResult{kind: "error", detail: err.Error()}
	}
	defer os.RemoveAll(dir)
	for i, pkg := range virtual {
		bin := consumer{pkg: pkg.Path, dir: s.testDirectory(pkg), binary: filepath.Join(dir, fmt.Sprintf("test-%d%s", i, exeSuffix()))}
		hasBinary, err := s.buildTestOptional(ctx, overlay, &bin, 1, true)
		if err != nil {
			var be *testBuildError
			if errors.As(err, &be) {
				return commandResult{
					kind:             be.kind,
					detail:           be.Error(),
					exitCode:         be.exitCode,
					signalKilled:     be.signalKilled,
					deadlineExceeded: be.deadlineExceeded,
					testTimedOut:     be.testTimedOut,
				}
			}
			return commandResult{kind: "error", detail: err.Error()}
		}
		if !hasBinary {
			result.packages[pkg.Path] = "skip"
			continue
		}
		run := s.runBinaryOptions(ctx, &bin, "", "", s.cfg.TestRun, failfast)
		switch run.kind {
		case "passed":
			result.packages[pkg.Path] = "pass"
			result.hasTestElapsed = true
			if run.elapsed > result.maxTestElapsed {
				result.maxTestElapsed = run.elapsed
			}
		case "failed":
			if run.signalKilled || run.exitCode < 0 || run.abnormalReason == "signal" {
				return run
			}
			result.kind, result.packages[pkg.Path] = "failed", "fail"
			result.failed = append(result.failed, run.failed...)
			if failfast {
				return result
			}
		default:
			return run
		}
		if len(run.events) != 0 {
			result.inventory[pkg.Path] = run.events
		}
	}
	return result
}

func previousUnconfirmed(status string) bool {
	switch status {
	case "", "source-survivor", "non-viable", "assertion-gap", "input-gap":
		return false
	}
	return true
}

func (s *session) previousCandidates(ctx context.Context, report *Report, allObserved []Finding, changed target.Scope, reached [][]*consumer, noCurrentTests bool) ([]previousCandidate, []Finding, map[string]bool, []Finding, int, error) {
	survivors := make(map[string]Finding)
	evaluated := make(map[string]bool, len(allObserved))
	for _, f := range allObserved {
		evaluated[f.ID] = true
		switch f.Status {
		case "input-gap", "assertion-gap", "source-survivor":
			if !s.findingInScope(changed, f) && !s.isIgnored(f) {
				survivors[f.ID] = f
			}
		}
	}
	var result []previousCandidate
	var deferred []probeJob
	for _, site := range s.sites {
		if site.String || site.IsSchemata() || changed.Contains(site.File, site.StartLine, site.EndLine) {
			continue
		}
		for _, candidate := range analysis.PreviewSite(site.Op, site.Domain, site.Margin, site.Float, !s.cfg.Conventional) {
			if !s.comparisonEnabled(candidate.Kind) {
				continue
			}
			job := probeJob{site: site, candidate: candidate}
			job.finding = s.describe(job, analysis.Summary{})
			if s.isIgnored(job.finding) {
				continue
			}
			f, recorded := survivors[job.finding.ID]
			if !recorded {
				if !s.enabled(job.finding) {
					continue
				}
				if len(reached[site.ID]) != 0 {
					// Threshold/margin candidates whose distinguishing value was observed in current tests
					// are skipped by default PlanSite; when tests changed (--since), replay them against
					// current tests so weakened assertions (e.g. calling Free(49) without asserting) are caught.
					if !evaluated[job.finding.ID] && (candidate.Kind == "threshold" || candidate.Kind == "margin") {
						for _, bin := range reached[site.ID] {
							if candidate.Infects(site.Op, bin.seen[site.ID]) {
								job.consumers = append(job.consumers, bin)
							}
						}
						if len(job.consumers) > 0 {
							deferred = append(deferred, job)
						}
					}
					continue
				}
				f = job.finding
			}
			result = append(result, previousCandidate{finding: f, probe: &job})
		}
	}
	var unsettled []Finding
	var deferredKilled []Finding
	deferredEvalIDs := make(map[string]bool)
	deferredUneval := 0
	if len(deferred) > 0 {
		type deferredAttempt struct {
			src     sourceResult
			started bool
		}
		checked := parallel(ctx, s.cfg.Jobs, len(deferred), func(i int) deferredAttempt {
			job := deferred[i]
			res := s.cachedEdit(job.finding, job.site, job.consumers, func() sourceResult {
				r := s.replay(ctx, job)
				res := sourceResult{jobResult: r, replays: r.runs}
				if s.currentBase != nil {
					res = s.confirmSubprocessSurvivor(ctx, job, res, *s.currentBase)
				}
				return res
			})
			return deferredAttempt{src: res, started: true}
		})
		for i, att := range checked {
			res := att.src.jobResult
			report.Replays += att.src.replays
			if !att.started || res.finding.Status == "cancelled" || errors.Is(res.err, context.Canceled) {
				deferredUneval++
				continue
			}
			if res.err != nil {
				return nil, nil, deferredEvalIDs, deferredKilled, deferredUneval, res.err
			}
			deferredEvalIDs[deferred[i].finding.ID] = true
			evaluated[deferred[i].finding.ID] = true
			switch res.finding.Status {
			case "assertion-gap":
				job := deferred[i]
				// Clear current-suite consumers so comparePrevious runs only prior-suite binaries.
				job.consumers = nil
				result = append(result, previousCandidate{finding: res.finding, probe: &job})
			case "killed", "":
				if res.signalKilled {
					f := deferred[i].finding
					f.Status = "not-evaluated"
					f.Detail = "replay interrupted by external signal"
					unsettled = append(unsettled, f)
				} else {
					// Killed by current tests; not weakened.
					deferredKilled = append(deferredKilled, deferred[i].finding)
				}
			default:
				// Preserve timeout/unstable/error outcomes after resetReportToScope.
				unsettled = append(unsettled, res.finding)
			}
		}
	}
	seenSource := make(map[string]bool)
	for i := range s.sources {
		job := &s.sources[i]
		if job.edit == nil {
			continue
		}
		if f, ok := survivors[job.finding.ID]; ok {
			seenSource[job.finding.ID] = true
			result = append(result, previousCandidate{finding: f, source: job})
		} else if noCurrentTests && !s.findingInScope(changed, job.finding) && !s.isIgnored(job.finding) && s.enabled(job.finding) {
			seenSource[job.finding.ID] = true
			result = append(result, previousCandidate{finding: job.finding, source: job})
		}
	}
	for i := range s.untestedSources {
		job := &s.untestedSources[i]
		if job.edit == nil || seenSource[job.finding.ID] {
			continue
		}
		if !s.findingInScope(changed, job.finding) && !s.isIgnored(job.finding) && s.enabled(job.finding) {
			seenSource[job.finding.ID] = true
			result = append(result, previousCandidate{finding: job.finding, source: job})
		}
	}
	return result, unsettled, deferredEvalIDs, deferredKilled, deferredUneval, nil
}
