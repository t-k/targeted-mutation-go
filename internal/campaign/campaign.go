// Package campaign builds and runs isolated test campaigns with a stock Go toolchain.
package campaign

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

type Config struct {
	Dir                     string
	Patterns                []string
	TestPatterns            []string
	Lines                   []string
	TestRun                 string
	SkipTest                string
	Rules                   []string
	ExcludeRules            []string
	ExcludeFiles            []string
	List                    bool
	Shard                   string
	Checkpoint              string
	CheckpointReset         bool
	ReportOnly              bool
	Audit                   int
	Tags, Since             string
	Comparison              string
	Jobs                    int
	Timeout                 time.Duration
	TimeoutExplicit         bool
	TimeoutRecheck          string
	BuildTimeout            time.Duration
	BaselineTimeout         time.Duration
	BaselineTimeoutExplicit bool
	KillGrace               time.Duration
	KillGraceExplicit       bool
	AfterAbnormalExit       string
	Verbose                 bool
	Quiet                   bool
	NoWeakenedTests         bool
	InfraRetries            int
	Network                 string
	Full                    bool
	SourceOnly              bool
	IncludeGenerated        bool
	Conventional            bool
	VerifySurvivors         bool
	VerifyWitnesses         bool
	SuggestAssertions       bool
	ShowUnreached           bool
	UndoChanges             bool
	KilledFindings          bool
	RequireTests            bool
	RequireReached          bool
	WitnessPackage          string
	// CheckpointInclude and CheckpointExclude adjust which files invalidate a
	// checkpoint: extra files or directories, and glob patterns to leave out.
	// Files the packages compile or embed are always covered.
	CheckpointInclude []string
	CheckpointExclude []string
	// ExcludeCheckpointPaths lists files the tool itself writes or reads as
	// configuration, which must not count as test inputs.
	ExcludeCheckpointPaths []string  `json:"-"`
	Warn                   io.Writer `json:"-"`
	// RerunLimit replaces the time limit of rerunBudget unless it is zero. Only
	// tests set it.
	RerunLimit time.Duration `json:"-"`
	// ControlSlack is time that a control run of --timeout-recheck joint may take in
	// addition, so that a busy machine does not end the joint run. Only tests set it.
	ControlSlack time.Duration `json:"-"`
}

type consumer struct {
	pkg, dir, binary string
	builtTogether    bool
	seen             map[int]analysis.Summary
	tests            []string
}

type probeJob struct {
	site      *target.Site
	candidate analysis.Candidate
	arithOp   uint64
	consumers []*consumer
	predicted bool
	finding   Finding
}

type jobResult struct {
	finding          Finding
	runs             int
	err              error
	activatedChanged bool
	deadlineExceeded bool
	signalKilled     bool
	// failedPkg is the test package whose failure decided the verdict, when
	// exactly one package failed.
	failedPkg string
	// culprits are the top-level tests that crashed, if the failure is a crash
	// that could be traced. unattributed marks a crash that could not, so any of
	// the tests in the finding may be a bystander. leaked are tests that were over
	// when a goroutine they had started crashed.
	culprits     []string
	leaked       []string
	unattributed bool
	// timedOutPkg is the test package that exceeded its time limit, if the
	// verdict is a timeout of exactly one package.
	timedOutPkg string
	// stoppedHung marks a timeout for which hangWatch stopped the run. Only a serial
	// run may confirm it.
	stoppedHung bool
	// focus is the run of single tests that confirmed the timeout, if one did.
	focus *focusedRun
}

// blame records which test package and tests decided the verdict of run.
func (r *jobResult) blame(run commandResult, pkg string) {
	r.failedPkg, r.culprits, r.leaked = pkg, run.culprits, run.leaked
	r.unattributed = run.crashed && len(run.culprits) == 0
}

// blameLike copies what blame recorded in other.
func (r *jobResult) blameLike(other jobResult) {
	r.failedPkg, r.culprits, r.leaked, r.unattributed = other.failedPkg, other.culprits, other.leaked, other.unattributed
	r.timedOutPkg, r.stoppedHung, r.focus = other.timedOutPkg, other.stoppedHung, other.focus
}

// accused returns the top-level tests the failure rests on.
func (r *jobResult) accused() []string {
	if len(r.culprits) != 0 {
		return r.culprits
	}
	return topLevelTests(slices.Concat(r.finding.Tests, r.leaked))
}

// colliders returns the tests to suspect once the failure turns out to come from
// other workers. A crash without a known culprit incriminates no test.
func (r *jobResult) colliders() []string {
	if r.unattributed {
		return nil
	}
	return r.accused()
}

type killGraceCounter struct {
	exited  atomic.Int64
	expired atomic.Int64
	// unknown counts cleanups that could not observe the process group (for
	// example /proc mounted with hidepid) and killed it without waiting.
	unknown atomic.Int64
}

type ignoreLocation struct {
	file string
	line int
}

type ignoreSpecKey struct {
	file string
	line int
	spec string
}

const defaultBaselineTimeout = 2 * time.Minute

type checkpointFinding struct {
	Batched bool `json:"batched,omitempty"`
	Finding
	// A missing decision identifies records written before snapshot support.
	Ignored              *bool  `json:"ignored,omitempty"`
	SavedLegacyID        string `json:"legacy_id,omitempty"`
	ProvisionalUnchanged bool   `json:"provisional_unchanged,omitempty"`
	// ParallelKill marks a kill seen while other workers were running and not
	// settled yet. A run that resumes it still has to confirm it serially.
	ParallelKill bool   `json:"parallel_kill,omitempty"`
	FailedPkg    string `json:"failed_pkg,omitempty"`
	// Unattributed and Leaked keep what is known about the crash behind a
	// ParallelKill for the run that confirms it.
	Unattributed bool     `json:"unattributed,omitempty"`
	Leaked       []string `json:"leaked,omitempty"`
	// Focus is the run of single tests that confirmed a timeout, which --audit repeats.
	Focus *savedFocus `json:"focus,omitempty"`
}

func (s *session) snapshot(f Finding) checkpointFinding {
	ignored := s.isIgnored(f)
	return checkpointFinding{Finding: f, Ignored: &ignored, SavedLegacyID: f.LegacyID}
}

func (s *session) cachedSnapshot(f Finding) checkpointFinding {
	entry := s.snapshot(f)
	entry.ProvisionalUnchanged = s.isProvisionalUnchanged(f)
	return entry
}

// Without a probe baseline, avoid changing the behavior of nested test runners.
// Use the same test overlay as the baseline, including helpers outside the package.
func (s *session) checkFailfastControl(ctx context.Context, overlay string, base commandResult) {
	control := *s
	control.noFailfastPkgs = nil
	control.workerProcs = 0
	if s.baselineTimeout > 0 {
		control.cfg.Timeout = s.baselineTimeout
		control.cfg.BuildTimeout = max(control.cfg.BuildTimeout, s.baselineTimeout)
	}
	run := control.goTestMode(ctx, overlay, true, control.testPatterns()...)
	if s.noFailfastPkgs == nil {
		s.noFailfastPkgs = make(map[string]bool)
	}
	for pkg, status := range base.packages {
		if run.kind != "passed" && run.kind != "failed" || run.packages[pkg] != status || !sameInventory(base.inventory[pkg], run.inventory[pkg]) {
			s.noFailfastPkgs[pkg] = true
		}
	}
}

func (s *session) detectUnprobedFailfast(base commandResult) {
	if s.noFailfastPkgs == nil {
		s.noFailfastPkgs = make(map[string]bool)
	}
	for _, pkg := range s.testPackages {
		if len(s.sites) > 0 && base.packages[pkg.Path] != "skip" && len(base.inventory[pkg.Path]) > 0 {
			continue
		}
		files := s.activeTestFiles[pkg.Path]
		if len(files) == 0 {
			files, _ = filepath.Glob(filepath.Join(s.testDirectory(pkg), "*_test.go"))
		}
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil || bytes.Contains(data, []byte("RunTests")) || bytes.Contains(data, []byte("MainStart")) || bytes.Contains(data, []byte("testing.Main")) || bytes.Contains(data, []byte("test.failfast")) {
				s.noFailfastPkgs[pkg.Path] = true
				break
			}
		}
	}
}

// A single go test command shares flags across all matched packages.
// For unresolved patterns, conservatively assume they include an affected package.
func (s *session) useFailfastForPatterns(patterns []string) bool {
	if len(s.noFailfastPkgs) == 0 {
		return true
	}
	for _, pattern := range patterns {
		if !s.useFailfast(pattern) || !slices.ContainsFunc(s.testPackages, func(pkg target.Package) bool { return pkg.Path == pattern }) {
			return false
		}
	}
	return len(patterns) > 0
}

func (s *session) useFailfast(pkg string) bool { return !s.noFailfastPkgs[pkg] }

type session struct {
	noFailfastPkgs map[string]bool
	replayCache    *replayCache
	// hiddenFindings holds verdicts the live report omits but the final
	// checkpoint generation needs.
	hiddenFindings       []Finding
	auditCorrections     map[string]Finding
	cfg                  Config
	env                  goEnvironment
	scratch              string
	packages             []target.Package
	testPackages         []target.Package
	resolvedTestPatterns []string
	sites                []*target.Site
	sources              []sourceJob
	untestedSources      []sourceJob
	// unreachedSources are the unreached findings of edits without a probe.
	unreachedSources   []Finding
	consumers          []consumer
	overlay            string
	early              *earlyBuild
	replacements       []target.Replacement
	anchors            map[string][]sourceAnchor
	ignored            map[string]map[int]target.IgnoreDirective
	autoSuppressed     map[ignoreLocation][]target.AutoSuppressedEdit
	matchedIgnoreAll   map[ignoreLocation]bool
	matchedIgnoreSpecs map[ignoreSpecKey]bool
	availableOnLine    map[ignoreLocation][]string
	killedIgnored      map[ignoreLocation]int
	ignoreScope        target.Scope
	productionScope    target.Scope
	weakenedActive     bool
	// changedTests are the previous versions of the test files that --since
	// compares, unless they turned out to be incompatible.
	changedTests         []target.Replacement
	idRoot               string
	excludedFileCount    int
	shard                shardSelection
	journal              *checkpoint.Journal[checkpointFinding]
	baselineKey          string
	testOverlays         []target.Replacement
	virtualDirs          map[string]string
	testedDeps           map[string]bool
	testPkgsForTarget    map[string][]string
	activeTestFiles      map[string][]string
	subprocessTestedPkgs map[string]bool
	// sitePkgs maps a probe site ID to its package import path, and
	// siteSources holds the original source of files with probe sites, so
	// probe verdicts in subprocess-tested packages can be confirmed with a
	// real source edit.
	sitePkgs    map[int]string
	siteSources map[string][]byte
	// propagateOverlay exports the source-edit overlay through GOFLAGS to the
	// test process, so child binaries the tests build with go build see the
	// mutation too. Set only for source runs of subprocess-tested packages.
	propagateOverlay bool
	// sourceCandidates counts source candidates per package before the
	// --shard partition (after --exclude-rule), so package-level "untested"
	// findings are computed identically in every shard and emitted once.
	sourceCandidates map[string]*untestedPackage
	// runCtx is the campaign's context; hooks are skipped once it is done.
	runCtx             context.Context
	coverage           coverageIndex
	workerProcs        int
	memWorkers         int
	sharedMemoryBudget bool
	baselineTimeout    time.Duration
	killGraceStats     *killGraceCounter
	collisions         *collisionLog
	abnormalHookMu     *sync.Mutex
	// testElapsed holds how long the top-level tests of each package took in the
	// ordinary baseline. watchTests stops the run of a mutant once one of them takes
	// too long, and focus runs the tests that hung before all others.
	testElapsed     map[string]map[string]time.Duration
	explicitTimeout bool
	watchTests      bool
	focus           *focusedRun
	controls        *focusControls
	timeoutWaits    *timeoutWaits
}

type lockedWriter struct {
	mu  sync.Mutex
	dst io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dst.Write(p)
}

func toolVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

func buildCapabilities(cfg Config) *Capabilities {
	return &Capabilities{
		ToolVersion:        toolVersion(),
		Runner:             "go test",
		OperandRecording:   !cfg.SourceOnly,
		ThresholdSynthesis: !cfg.SourceOnly && !cfg.Conventional,
		Reachability:       true,
	}
}

// DefaultJobs shares the worker limit between the CLI and direct callers.
func DefaultJobs() int {
	n := runtime.GOMAXPROCS(0)
	return min(n, 8, max(4, n/2))
}

func Run(ctx context.Context, cfg Config) (Report, error) {
	clock := newPhaseClock()
	report, err := run(ctx, cfg, clock, &replayCache{})
	if !cfg.ReportOnly { // rendering a checkpoint runs none of the phases
		report.Timings = clock.finish()
	}
	return report, err
}

func run(ctx context.Context, cfg Config, clock *phaseClock, cache *replayCache) (Report, error) {
	if cfg.Quiet {
		cfg.Warn = nil
	} else if cfg.Warn != nil {
		if _, alreadyLocked := cfg.Warn.(*lockedWriter); !alreadyLocked {
			cfg.Warn = &lockedWriter{dst: cfg.Warn}
		}
	}
	report := Report{Schema: 1, Capabilities: buildCapabilities(cfg), Findings: make([]Finding, 0)}
	if cfg.ReportOnly {
		return reportFromCheckpoint(ctx, cfg)
	}
	if cfg.Jobs <= 0 {
		cfg.Jobs = DefaultJobs()
	}
	explicitTimeout := cfg.TimeoutExplicit || cfg.Timeout > 0
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.TimeoutRecheck == "" {
		cfg.TimeoutRecheck = TimeoutRecheckSerial
	}
	if !ValidTimeoutRecheck(cfg.TimeoutRecheck) {
		return report, fmt.Errorf("timeout-recheck must be serial, joint or none")
	}
	if cfg.BuildTimeout <= 0 {
		cfg.BuildTimeout = 5 * time.Minute
	}
	if cfg.BaselineTimeoutExplicit && cfg.BaselineTimeout <= 0 {
		return report, fmt.Errorf("baseline-timeout must be positive")
	}
	if !cfg.BaselineTimeoutExplicit && cfg.BaselineTimeout <= 0 {
		cfg.BaselineTimeout = defaultBaselineTimeout
	}
	if !cfg.KillGraceExplicit && cfg.KillGrace == 0 {
		cfg.KillGrace = defaultKillGrace
	}
	if cfg.KillGrace < 0 {
		return report, fmt.Errorf("kill-grace must be non-negative")
	}
	if cfg.InfraRetries < 0 {
		return report, fmt.Errorf("infra-retries must be non-negative")
	}
	if cfg.Network == "" {
		cfg.Network = "inherit"
	}
	if cfg.Network != "inherit" && cfg.Network != "none" {
		return report, fmt.Errorf("network must be inherit or none")
	}
	if absDir, err := filepath.Abs(cfg.Dir); err == nil {
		if err := validateExcludeFilePatterns(absDir, cfg.ExcludeFiles); err != nil {
			return report, err
		}
	} else if err := validateExcludeFilePatterns(cfg.Dir, cfg.ExcludeFiles); err != nil {
		return report, err
	}
	if err := validateRules("--exclude-rule", cfg.ExcludeRules); err != nil {
		return report, err
	}
	if err := ValidateSkipTest(cfg.SkipTest); err != nil {
		return report, err
	}
	if cfg.Checkpoint != "" {
		if err := ValidateCheckpointInputs(cfg.Dir, cfg.CheckpointInclude, cfg.CheckpointExclude); err != nil {
			return report, err
		}
	}
	if cfg.Network == "none" && !cfg.List {
		setup, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := checkNetworkIsolation(setup)
		cancel()
		if err != nil {
			return report, err
		}
		if !networkNoneIdentityPreserved() && cfg.Warn != nil {
			fmt.Fprintln(cfg.Warn, "warning: --network none runs tests as uid 0 inside a user namespace (util-linux 2.38+ is needed to keep your uid/gid); tests that skip or behave differently as root may change verdicts")
		}
	}
	if !cfg.List && cfg.Warn != nil {
		if err := checkProcessEnumeration(); err != nil {
			fmt.Fprintf(cfg.Warn, "warning: cannot enumerate child processes (%v); leftover process groups are killed immediately instead of after --kill-grace\n", err)
		}
	}
	defaultPatterns := len(cfg.Patterns) == 0
	var err error
	cfg.Dir, err = filepath.Abs(cfg.Dir)
	if err != nil {
		return report, err
	}
	cfg.Dir, err = filepath.EvalSymlinks(cfg.Dir)
	if err != nil {
		return report, err
	}
	if cfg.Comparison != "" && cfg.Comparison != "all" && cfg.Comparison != "boundary" && cfg.Comparison != "negation" {
		return report, fmt.Errorf("comparison must be all, boundary, or negation")
	}
	if err := validateSelectedRules(cfg); err != nil {
		return report, err
	}
	if cfg.UndoChanges && cfg.Since == "" {
		return report, fmt.Errorf("undo-changes requires since")
	}
	if cfg.VerifyWitnesses && cfg.Conventional {
		return report, fmt.Errorf("verify-witnesses is incompatible with conventional analysis")
	}
	if cfg.Audit < 0 || cfg.Audit != 0 && (cfg.SourceOnly || cfg.List) {
		return report, fmt.Errorf("audit requires a nonnegative sample size and probe execution")
	}
	shard, err := parseShard(cfg.Shard)
	if err != nil {
		return report, err
	}
	if shard.total > 0 {
		report.Shard = &ShardInfo{Index: shard.index, Total: shard.total}
	}
	setup, cancel := context.WithTimeout(ctx, cfg.BuildTimeout)
	env, err := environment(setup, cfg.Dir)
	cancel()
	if err != nil {
		return report, err
	}
	if defaultPatterns {
		setup, cancel := context.WithTimeout(ctx, cfg.BuildTimeout)
		cfg.Patterns = defaultWorkspacePatterns(setup, cfg.Dir, env)
		cancel()
	}
	scope, reversions, err := gitScope(ctx, cfg.Dir, cfg.Since, cfg.UndoChanges)
	if err != nil {
		return report, err
	}
	var selected target.Scope
	if len(cfg.Lines) != 0 {
		selected, err = explicitScope(cfg.Dir, cfg.Lines)
		if err != nil {
			return report, err
		}
		scope = intersectScope(scope, selected)
		for dir, entries := range reversions {
			reversions[dir] = slices.DeleteFunc(entries, func(entry target.Replacement) bool {
				return !selected.Contains(entry.Path, entry.Line, entry.EndLine) &&
					!selected.Contains(canonicalScopePath(entry.Path), entry.Line, entry.EndLine)
			})
		}
	}
	productionScope := scope
	var previous []target.Replacement
	var testPackages []target.Package
	var priorOverlayPkgs []target.Package
	if cfg.Since != "" && !cfg.NoWeakenedTests {
		setup, cancel := context.WithTimeout(ctx, cfg.BuildTimeout)
		previous, testPackages, priorOverlayPkgs, err = previousTestSelection(setup, cfg)
		cancel()
		if err != nil {
			return report, err
		}
		if len(previous) != 0 && !cfg.List {
			scope = selected
		}
	}
	setup, cancel = context.WithTimeout(ctx, cfg.BuildTimeout)
	packages, err := target.Discover(setup, cfg.Dir, cfg.Patterns, cfg.Tags, scope,
		target.Discovery{Full: cfg.Full, SourceOnly: cfg.SourceOnly, Targeted: cfg.broad(), IncludeGenerated: cfg.IncludeGenerated, GOAMD64: env.GOAMD64})
	cancel()
	if err != nil {
		return report, annotateDiscoverError(ctx, cfg.Dir, cfg.Patterns, env, err)
	}
	if err := validateExplicitScopeMatches(cfg, selected, packages, reversions); err != nil {
		return report, err
	}
	productionScope = expandScopeForPackages(productionScope, packages)
	scope = expandScopeForPackages(scope, packages)
	rawScratch, err := os.MkdirTemp("", "targeted-mutation-go-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(rawScratch)
	scratch, err := filepath.Abs(rawScratch)
	if err != nil {
		return report, err
	}
	if resolvedScratch, evalErr := filepath.EvalSymlinks(scratch); evalErr == nil {
		scratch = resolvedScratch
	}
	workerProcs := 0
	if cfg.Jobs > 1 {
		workerProcs = max(1, runtime.GOMAXPROCS(0)/cfg.Jobs)
	}
	s := session{runCtx: ctx, cfg: cfg, env: env, scratch: scratch, packages: packages, testPackages: packages, shard: shard, workerProcs: workerProcs, memWorkers: cfg.Jobs, killGraceStats: &killGraceCounter{}, collisions: &collisionLog{}, abnormalHookMu: &sync.Mutex{}, ignoreScope: productionScope, productionScope: productionScope, weakenedActive: len(previous) != 0 && !cfg.List, changedTests: previous}
	defer s.collisions.warn(cfg.Warn, cfg.Jobs)
	defer func() { s.noteTimeoutWaits(time.Since(clock.began)) }()
	s.idRoot = resolveIdentityRoot(ctx, cfg.Dir, env)
	if testPackages != nil {
		s.testPackages = testPackages
		if slices.Contains(cfg.TestPatterns, "importers") {
			patterns := make([]string, 0, len(testPackages))
			for _, pkg := range testPackages {
				patterns = append(patterns, pkg.Path)
			}
			s.resolvedTestPatterns = patterns
		}
	} else if len(cfg.TestPatterns) != 0 && !cfg.List {
		setup, cancel := context.WithTimeout(ctx, cfg.BuildTimeout)
		s.testPackages, s.resolvedTestPatterns, err = resolveTestPackages(setup, cfg, packages)
		cancel()
		if err != nil {
			return report, err
		}
	}
	report.WorkspaceDirs = s.collectWorkspaceDirs()
	report.Scoped = (s.idRoot != "" && filepath.Clean(s.idRoot) != filepath.Clean(s.cfg.Dir)) || len(s.cfg.TestPatterns) > 0
	s.replacements = s.collect(reversions)
	s.warnUnmatchedExcludeFiles()
	report.Sites = s.countSites(func(string, int, int) bool { return true })
	if err := s.validateSnapshots(); err != nil {
		return report, err
	}
	if cfg.List {
		if cfg.Checkpoint != "" {
			return report, fmt.Errorf("checkpoint applies to evaluated mutations")
		}
		s.preview(&report)
		if len(previous) != 0 {
			report.WeakenedCheck = s.weakenedCheckPreview(previous, testPackages)
		}
		if unsupported := s.unsupportedGoVersion(); unsupported != nil {
			report.UnsupportedGo = unsupported
			report.Unevaluated += unsupported.Sites
		}
		s.warnProbeSkippedGoVersion()
		if cfg.RequireReached && len(report.Findings) == 0 && report.Suppressed == 0 {
			if report.UnsupportedGo != nil {
				return report, fmt.Errorf("0 mutation candidates selected: %s", report.UnsupportedGo.Message)
			}
			return report, fmt.Errorf("0 mutation candidates selected in the target scope")
		}
		return report, ctx.Err()
	}
	s.warnProbeSkippedGoVersion()
	var beforeDirty map[string][32]byte
	if cfg.Warn != nil {
		ignorePaths := collectDirtyIgnorePaths(cfg, env)
		beforeDirty = gitStatusSnapshot(ctx, cfg.Dir, ignorePaths)
		defer func() {
			if beforeDirty != nil {
				checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				warnDirtyWorkingTree(checkCtx, cfg.Dir, beforeDirty, ignorePaths, cfg.Warn)
			}
		}()
	}
	s.warnUnknownIgnoreRules()
	if cfg.Checkpoint != "" {
		setup, cancel := context.WithTimeout(ctx, cfg.BuildTimeout)
		err := s.openCheckpoint(setup)
		cancel()
		if err != nil {
			return report, err
		}
		defer s.journal.Close()
	}
	needsTestDeps := len(s.sources) > 0 || len(s.sourceCandidates) > 0 || cfg.Full || cfg.SourceOnly || cfg.Audit > 0
	if needsTestDeps || len(s.sites) > 0 {
		setup, cancel := context.WithTimeout(ctx, cfg.BuildTimeout)
		testedDeps, testPkgsForTarget, activeTestFiles := s.resolveTestPackageDeps(setup)
		cancel()
		// Probe-only runs need subprocess detection too: a child binary built
		// with go build is not instrumented, so observation-based verdicts in
		// those packages must be confirmed with a source edit (S4). The
		// dependency maps themselves stay unset in that mode to keep the
		// witness and source paths unchanged.
		detector := s
		detector.testPkgsForTarget, detector.activeTestFiles = testPkgsForTarget, activeTestFiles
		if needsTestDeps {
			s.testedDeps, s.testPkgsForTarget, s.activeTestFiles = testedDeps, testPkgsForTarget, activeTestFiles
		}
		var triggerFiles []string
		s.subprocessTestedPkgs, triggerFiles = detector.detectSubprocessTestedPackages()
		if len(s.subprocessTestedPkgs) > 0 && cfg.Warn != nil {
			pkgs := make([]string, 0, len(s.subprocessTestedPkgs))
			for p := range s.subprocessTestedPkgs {
				pkgs = append(pkgs, p)
			}
			slices.Sort(pkgs)
			pkgSummary := summarizeList(pkgs, 5)
			trigger := ""
			if len(triggerFiles) > 0 {
				trigger = "; triggered by " + summarizeList(triggerFiles, 3)
			}
			fmt.Fprintf(cfg.Warn, "note: subprocess-executing tests detected for %d target package(s) (%s%s); disabling observation-only verdicts and coverage-only source pruning for those package(s)\n",
				len(pkgs), pkgSummary, trigger)
		}
	}
	baselineConfig := s
	baselineConfig.workerProcs = 0
	if cfg.BaselineTimeoutExplicit {
		baselineConfig.cfg.Timeout = cfg.BaselineTimeout
		if baselineConfig.cfg.BuildTimeout < cfg.BaselineTimeout {
			baselineConfig.cfg.BuildTimeout = cfg.BaselineTimeout
		}
	} else if !explicitTimeout {
		baselineConfig.cfg.Timeout = min(s.cfg.BuildTimeout, cfg.BaselineTimeout)
	}
	s.baselineTimeout = baselineConfig.cfg.Timeout
	var coverPath string
	var coverPkgs []string
	if s.needsCoverage() && (s.cfg.RequireReached || s.cfg.broad() || (!s.cfg.SourceOnly && !s.cfg.VerifySurvivors && !s.cfg.Conventional)) && len(s.virtualDirs) == 0 {
		for _, pkg := range s.packages {
			if pkg.Path != "" {
				coverPkgs = append(coverPkgs, pkg.Path)
			}
		}
		if len(coverPkgs) > 0 {
			coverPath = filepath.Join(scratch, "baseline.cover")
		}
	}
	ordinaryBaseline := func(jobs int) commandResult {
		single := baselineConfig
		single.cfg.Jobs = jobs
		return single.runWithInfraRetries(ctx, "ordinary Go test baseline", func() commandResult {
			if coverPath != "" {
				_ = os.Remove(coverPath)
				return single.goTestBaselineWithCover(ctx, coverPath, coverPkgs, s.testPatterns()...)
			}
			return single.goTest(ctx, "", s.testPatterns()...)
		})
	}
	clock.enter(&clock.timings.Baseline)
	var base commandResult
	if s.canBuildEarly(explicitTimeout) {
		s.early = s.startEarlyBuild(ctx)
		defer s.early.stop()
		base = s.early.baselineBeside(ctx, cfg.Jobs, ordinaryBaseline, cfg.Warn)
	} else {
		base = ordinaryBaseline(cfg.Jobs)
	}
	clock.enter(nil)
	if base.kind != "passed" {
		bf, msg := s.buildBaselineFailure(base, baselineConfig.cfg.Timeout, baselineConfig.cfg.BuildTimeout)
		report.Evaluation = "baseline-failed"
		report.BaselineFailure = bf
		s.applyKillGraceStats(&report)
		report.Reconcile()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return report, fmt.Errorf("%s: %w", msg, ctxErr)
		}
		return report, fmt.Errorf("%s", msg)
	}
	if slices.Contains(cfg.TestPatterns, "importers") && cfg.Warn != nil && len(base.pkgElapsed) > 0 {
		s.warnImportersCost(base.pkgElapsed)
	}
	if coverPath != "" {
		s.coverage = parseCoverProfile(coverPath)
	}
	if s.cfg.TestRun != "" {
		if err := validateTestRunMatch(s.cfg.TestRun, base.inventory); err != nil {
			if s.cfg.SkipTest != "" {
				err = fmt.Errorf("%w; --skip-test %q also applies", err, s.cfg.SkipTest)
			}
			return report, err
		}
	}
	ranTests, passedLeafTests, skippedLeafTests := countTestOutcomes(base.inventory)
	allSkipped := ranTests > 0 && passedLeafTests == 0 && skippedLeafTests > 0
	if allSkipped {
		if s.cfg.RequireTests || s.cfg.RequireReached {
			return report, fmt.Errorf("0 runnable tests ran (%d skipped)", skippedLeafTests)
		}
		if s.cfg.Warn != nil {
			fmt.Fprintf(s.cfg.Warn, "warning: 0 runnable tests ran (%d skipped)\n", skippedLeafTests)
		}
	}
	baselineTestElapsed := base.maxTestElapsed
	if !base.hasTestElapsed {
		baselineTestElapsed = base.elapsed
	}
	s.testElapsed, s.explicitTimeout = base.testElapsed, explicitTimeout
	s.controls = &focusControls{binaries: make(map[string]*consumer), results: make(map[string]controlResult)}
	s.timeoutWaits = &timeoutWaits{} // a baseline that timed out ended the campaign
	if !explicitTimeout {
		s.cfg.Timeout = adaptiveTimeout(baselineTestElapsed)
	} else if baselineTestElapsed >= s.cfg.Timeout && s.cfg.Warn != nil {
		fmt.Fprintf(s.cfg.Warn, "warning: baseline took %s, meeting or exceeding --timeout %s\n",
			baselineTestElapsed.Round(time.Millisecond), s.cfg.Timeout)
	}
	if err := s.validateSnapshots(); err != nil {
		return report, err
	}
	var prechecked *precheckedPrevious
	var hasProdChanges bool
	if len(previous) != 0 {
		var prodErr error
		hasProdChanges, prodErr = hasAnyProductionChanges(ctx, s.cfg.Dir, s.cfg.Since)
		if prodErr != nil {
			return report, prodErr
		}
		if !s.hasUnchangedCandidates(productionScope) {
			s.restrictToScope(productionScope, reversions, &report)
			scope = productionScope
			previous = nil
			s.weakenedActive = false
		} else {
			var skippedIncompatible bool
			clock.enter(&clock.timings.PreviousTests)
			prechecked, skippedIncompatible, err = s.precheckPreviousTests(ctx, &report, previous, priorOverlayPkgs, hasProdChanges)
			clock.enter(nil)
			if err != nil {
				if ctx.Err() != nil {
					s.finalizePartial(&report, partialState{sourcesPending: true, beforePlan: true})
					return report, nil
				}
				return report, err
			}
			if skippedIncompatible {
				report.WeakenedChecks = &WeakenedChecksSummary{SkippedReason: "incompatible_previous_tests"}
				if s.cfg.Warn != nil {
					fmt.Fprintf(s.cfg.Warn, "note: skipped weakened-test checks (previous tests since %s did not pass against current code)\n", s.cfg.Since)
				}
				s.restrictToScope(productionScope, reversions, &report)
				scope = productionScope
				previous = nil
				s.changedTests = nil
				s.weakenedActive = false
			} else {
				defer prechecked.close()
			}
		}
	}
	if len(s.sites)+len(s.sources) == 0 {
		// This shard may still own the ID of a package-level untested
		// finding whose candidates all hashed to other shards.
		if len(s.sourceCandidates) > 0 && len(s.virtualDirs) == 0 && len(s.cfg.TestPatterns) == 0 {
			switch {
			case len(s.testPkgsForTarget) > 0:
				s.appendUntestedPackageFindings(&report, func(pkg string, info *untestedPackage) bool {
					return info.hasPath && len(s.relevantTestPackages(pkg, base)) == 0
				})
			case countRunEvents(base.inventory) == 0:
				// No test ran at all: every package is untested, exactly as
				// the shards that do have candidates report it.
				s.appendUntestedPackageFindings(&report, func(string, *untestedPackage) bool { return true })
			}
		}
		s.warnNoSites(ctx, scope)
		report.Evaluation = "no-sites"
		if s.unsupportedGoVersion() != nil {
			report.Evaluation = EvaluationUnsupportedGo
		}
		s.warnEmptyAudit(&report)
		if err := s.finish(&report, finishOptions{}); err != nil {
			return report, err
		}
		if s.cfg.RequireReached {
			if report.UnsupportedGo != nil {
				return report, fmt.Errorf("0 mutation candidates selected: %s", report.UnsupportedGo.Message)
			}
			if s.excludedFileCount > 0 {
				return report, fmt.Errorf("0 mutation candidates selected (%d file(s) excluded by --exclude-file)", s.excludedFileCount)
			}
			return report, fmt.Errorf("0 mutation candidates selected in the target scope")
		}
		return report, nil
	}
	if countRunEvents(base.inventory) == 0 || allSkipped {
		targetCount := report.Sites
		if targetCount == 0 {
			targetCount = len(s.sources)
		}
		if !allSkipped {
			hint := "pass --test-package <PKG> or --test-package importers to run tests from another package"
			if s.cfg.SkipTest != "" {
				hint = fmt.Sprintf("check --skip-test %q, or %s", s.cfg.SkipTest, hint)
			}
			if s.cfg.RequireTests || s.cfg.RequireReached {
				s.warnEmptyAudit(&report)
				return report, fmt.Errorf("0 tests ran for %d target site(s)/candidate(s); %s", targetCount, hint)
			}
			if s.cfg.Warn != nil {
				fmt.Fprintf(s.cfg.Warn, "warning: 0 tests ran for %d target site(s)/candidate(s); %s\n", targetCount, hint)
			}
			if len(previous) == 0 {
				report.Evaluation = "no-tests"
			}
		}
		if len(s.sources) > 0 || allSkipped {
			for _, site := range s.sites {
				if !s.countsSite(site) {
					continue
				}
				f := Finding{Status: "unreached", File: s.rel(site.File), Line: site.Line, Column: site.Column,
					StartLine: site.StartLine, EndLine: site.EndLine, Expression: site.Expression}
				s.identify(&f)
				s.recordIgnoreObservation(f)
				if s.enabled(f) && !s.isIgnored(f) {
					s.recordUnreached(&report, f)
				}
			}
			if s.cfg.broad() {
				for _, job := range s.sources {
					if job.edit != nil && job.edit.Site == nil {
						f := unreachedSource(job)
						s.unreachedSources = append(s.unreachedSources, f)
						s.recordFinding(&report, f, false)
					}
				}
			}
			if len(s.sourceCandidates) > 0 {
				s.appendUntestedPackageFindings(&report, func(string, *untestedPackage) bool { return true })
			}
			if len(previous) != 0 {
				reached := make([][]*consumer, len(s.sites))
				scopedCand, unchCand := s.countCandidateScopeSplit(productionScope, reached, nil, true, false)
				if unchCand > 0 && s.cfg.Warn != nil {
					fmt.Fprintf(s.cfg.Warn, "note: checking %d scoped + %d unchanged candidate(s) for weakened tests since %s (pass --no-weakened-tests to check changed lines only)\n",
						scopedCand, unchCand, s.cfg.Since)
				}
				clock.enter(&clock.timings.PreviousTests)
				err := s.comparePrevious(ctx, &report, productionScope, previous, reached, nil, true, prechecked, hasProdChanges)
				clock.enter(nil)
				if err != nil {
					if ctx.Err() != nil {
						s.finalizePartial(&report, partialState{reached: reached})
						return report, nil
					}
					return report, err
				}
				if err := s.validateSnapshots(); err != nil {
					return report, err
				}
				if len(report.Findings) == 0 && report.Incomplete == 0 {
					report.Evaluation = "no-tests"
				}
				// Current tests did not run, so ignore comments cannot be
				// matched against current verdicts; skip that warning only.
				s.warnEmptyAudit(&report)
				if err := s.finish(&report, finishOptions{}); err != nil {
					return report, err
				}
				return report, ctx.Err()
			}
			report.Evaluation = "no-tests"
			s.warnEmptyAudit(&report)
			if err := s.finish(&report, finishOptions{}); err != nil {
				return report, err
			}
			return report, ctx.Err()
		}
	}
	if len(s.sites) > 0 {
		clock.enter(&clock.timings.Build)
		for _, replacement := range s.replacements {
			if replacement.Synthetic {
				if _, err := os.Lstat(replacement.Path); !os.IsNotExist(err) {
					return report, fmt.Errorf("synthetic probe path is occupied: %s", replacement.Path)
				}
			}
		}
		s.overlay, err = s.instrumentedOverlay()
		if err != nil {
			return report, err
		}
		instrTimeout := max(s.cfg.Timeout, baselineConfig.cfg.Timeout)
		if err := s.prepare(ctx, base, instrTimeout, &report); err != nil {
			return report, err
		}
	}
	if (cfg.SourceOnly || len(s.sites) == 0) && slices.ContainsFunc(s.sources, func(job sourceJob) bool {
		return (job.edit == nil || job.edit.StaticNonViable() == "") && !s.compileOnlySource(job)
	}) {
		s.checkFailfastControl(ctx, "", base)
	}
	s.detectUnprobedFailfast(base)
	if s.journal != nil {
		s.baselineKey = s.verdictKey(stableHash(canonicalBaselineKey(base.packages, base.inventory), s.noFailfastPkgs))
	}
	clock.enter(nil)
	reached := s.reachedConsumers()
	var allObserved []Finding
	probeJobs, planErr := s.plan(&report, reached, &allObserved)
	if planErr != nil {
		return report, planErr
	}
	if len(s.sourceCandidates) > 0 && len(s.testPkgsForTarget) > 0 && len(s.virtualDirs) == 0 && len(s.cfg.TestPatterns) == 0 {
		var runnable, untested []sourceJob
		for _, job := range s.sources {
			if job.pkgPath != "" && len(s.relevantTestPackages(job.pkgPath, base)) == 0 {
				untested = append(untested, job)
			} else {
				runnable = append(runnable, job)
			}
		}
		// Called even when this shard has no untested job: the finding is
		// owned by the shard its ID hashes to, which may hold none of them.
		s.appendUntestedPackageFindings(&report, func(pkg string, info *untestedPackage) bool {
			return info.hasPath && len(s.relevantTestPackages(pkg, base)) == 0
		})
		if len(untested) > 0 {
			s.untestedSources = append(s.untestedSources, untested...)
			s.sources = runnable
		}
	}
	s.setAsideUnreached(&report, reached, base)
	if len(previous) != 0 && s.cfg.Warn != nil {
		scopedCand, unchCand := s.countCandidateScopeSplit(productionScope, reached, probeJobs, false, false)
		if unchCand > 0 {
			fmt.Fprintf(s.cfg.Warn, "note: checking %d scoped + %d unchanged candidate(s) for weakened tests since %s (pass --no-weakened-tests to check changed lines only)\n",
				scopedCand, unchCand, s.cfg.Since)
		}
	}
	scopedProbeReplays, weakenedProbeReplays := 0, 0
	for _, job := range probeJobs {
		if len(job.consumers) > 0 {
			if len(previous) == 0 || s.findingInScope(productionScope, job.finding) {
				scopedProbeReplays++
			} else {
				weakenedProbeReplays++
			}
		}
	}
	if s.cfg.Warn != nil {
		fallbackProbe := baselineTestElapsed
		if fallbackProbe <= 0 {
			fallbackProbe = base.elapsed
		}
		sourcePerJob := base.elapsed
		if sourcePerJob <= 0 {
			sourcePerJob = baselineTestElapsed
		}
		var probeCosts []time.Duration
		for _, job := range probeJobs {
			if len(job.consumers) == 0 || s.hasCachedEdit(job.finding, job.site, job.consumers) {
				continue
			}
			var cost time.Duration
			for _, c := range job.consumers {
				if d := base.pkgElapsed[c.pkg]; d > 0 {
					cost += d
				} else {
					cost += fallbackProbe
				}
			}
			if job.predicted && s.confirmsWithSource(job) {
				cost += sourcePerJob
			}
			probeCosts = append(probeCosts, cost)
		}
		remainingSources := 0
		for _, job := range s.sources {
			var site *target.Site
			var siteReached []*consumer
			if job.edit != nil && job.edit.Site != nil {
				site = job.edit.Site
				siteReached = reached[site.ID]
			}
			if s.hasCachedEdit(job.finding, site, siteReached) {
				continue
			}
			if s.cfg.broad() && len(siteReached) != 0 {
				if cost, runs := s.probedEditCost(job, siteReached, base, fallbackProbe); runs {
					probeCosts = append(probeCosts, cost)
				}
				continue
			}
			remainingSources++
		}
		est := estimateVariablePhaseDuration(probeCosts, s.cfg.Jobs) +
			estimatePhaseDuration(remainingSources, s.cfg.Jobs, sourcePerJob)
		if line := formatEvaluationETALine(len(probeCosts), remainingSources, s.cfg.Jobs, est, base.elapsed, len(previous) != 0); line != "" {
			fmt.Fprintln(s.cfg.Warn, line)
		}
	}
	probeProgress := startSplitProgress(s.cfg.Warn, "probe replays", scopedProbeReplays, weakenedProbeReplays)
	clock.enterIf(scopedProbeReplays+weakenedProbeReplays != 0, &clock.timings.Probe)
	probeStart := time.Now()
	watching := s.watchingHangs()
	// Only the initial dispatch shares results. Rechecks use s itself.
	watching.replayCache = cache
	results := parallel(ctx, cfg.Jobs, len(probeJobs), func(i int) sourceResult {
		job := probeJobs[i]
		if len(job.consumers) == 0 {
			return sourceResult{}
		}
		inScope := len(previous) == 0 || s.findingInScope(productionScope, job.finding)
		res := s.cachedEdit(job.finding, job.site, job.consumers, func() sourceResult {
			return watching.confirmSubprocessSurvivor(ctx, job, probeResult(watching.replay(ctx, job)), base)
		})
		probeProgress.recordEvaluation(res, inScope)
		return res
	})
	probeProgress.stop()
	if ctx.Err() != nil {
		s.finalizePartial(&report, partialState{reached: reached, observed: allObserved, probeJobs: probeJobs, probeResults: results, sourcesPending: true})
		return report, nil
	}
	probeElapsed := time.Since(probeStart)
	clock.enterIf(s.needsRecheck(results), &clock.timings.Recheck)
	if err := s.recheckParallelResults(ctx, probeElapsed, results, func(i int) recheckJob {
		return s.probeRecheck(ctx, probeJobs[i], results[i], base)
	}); err != nil {
		return report, err
	}
	if err := s.confirmTimeoutsTogether(ctx, results, base.inventory, func(i int) recheckJob {
		return s.probeRecheck(ctx, probeJobs[i], results[i], base)
	}, probeTimeoutIsKill); err != nil {
		return report, err
	}
	probeRecheckProgress := startProgress(s.cfg.Warn, "serial timeout rechecks", s.countTimeoutRechecks(results))
	for i := range results {
		if ctx.Err() != nil {
			probeRecheckProgress.stop()
			s.finalizePartial(&report, partialState{reached: reached, observed: allObserved, probeJobs: probeJobs[i:], probeResults: results[i:], sourcesPending: true})
			return report, nil
		}
		item := &results[i]
		if item.err != nil {
			probeRecheckProgress.stop()
			return report, item.err
		}
		if item.finding.Status == "timeout" && !item.resumed && s.cfg.rechecksTimeouts() {
			if s.cfg.Jobs > 1 && !item.serial {
				edit, _ := s.probeSourceJob(probeJobs[i], item.finding)
				serialSession := s.serialRecheck(ctx, item.jobResult, base.inventory, &edit)
				confirmed := serialSession.confirmSubprocessSurvivor(ctx, probeJobs[i], probeResult(serialSession.replay(ctx, probeJobs[i])), base)
				rechecked := confirmed.jobResult
				item.replays += confirmed.replays
				item.runs += confirmed.runs
				rechecked.runs = item.runs
				if ctx.Err() != nil {
					probeRecheckProgress.stop()
					s.finalizePartial(&report, partialState{reached: reached, observed: allObserved, probeJobs: probeJobs[i:], probeResults: results[i:], sourcesPending: true})
					return report, nil
				}
				if rechecked.err != nil {
					probeRecheckProgress.stop()
					return report, rechecked.err
				}
				item.jobResult = rechecked
			}
			item.rejectSignal()
			if probeTimeoutIsKill(item.jobResult) {
				item.finding.killByTimeout()
				item.timedOutKilled = true
			}
			probeRecheckProgress.record(item.finding.Status)
			if s.journal != nil && cacheableResult(item.jobResult, item.timedOutKilled) {
				if err := s.storeCachedFinding(probeJobs[i].finding, probeJobs[i].site, probeJobs[i].consumers, item.finding, item.focus); err != nil {
					probeRecheckProgress.stop()
					return report, err
				}
			}
		}
		report.Replays += item.replays
		report.SourceRuns += item.runs
		if item.resumed {
			report.Resumed++
			item.finding.StartLine, item.finding.EndLine = probeJobs[i].finding.StartLine, probeJobs[i].finding.EndLine
		}
		if item.finding.Status != "" {
			allObserved = append(allObserved, item.finding)
		}
		s.recordFinding(&report, item.finding, item.timedOutKilled)
	}
	probeRecheckProgress.stop()
	scopedSources, weakenedSources := 0, 0
	for i := range s.sources {
		if len(previous) == 0 || s.findingInScope(productionScope, s.sources[i].finding) {
			scopedSources++
		} else {
			weakenedSources++
		}
	}
	sourceLabel := "source mutations"
	if s.cfg.broad() {
		sourceLabel = "mutations" // most of them only switch a probe
	}
	sourceProgress := startSplitProgress(s.cfg.Warn, sourceLabel, scopedSources, weakenedSources)
	clock.enterIf(len(s.sources) != 0, &clock.timings.Source)
	sourceStart := time.Now()
	sourceResults := parallel(ctx, cfg.Jobs, len(s.sources), func(i int) sourceResult {
		job := s.sources[i]
		inScope := len(previous) == 0 || s.findingInScope(productionScope, job.finding)
		var res sourceResult
		if job.edit != nil && job.edit.Site != nil {
			site := job.edit.Site
			res = s.cachedEdit(job.finding, site, reached[site.ID], func() sourceResult {
				return watching.runSourceComparison(ctx, job, reached[site.ID], base)
			})
		} else {
			res = s.cachedEdit(job.finding, nil, nil, func() sourceResult {
				return watching.runSourceCounted(ctx, job, base)
			})
		}
		sourceProgress.recordEvaluation(res, inScope)
		return res
	})
	sourceProgress.stop()
	if ctx.Err() != nil {
		s.finalizePartial(&report, partialState{reached: reached, observed: allObserved, sourceJobs: s.sources, sourceResults: sourceResults})
		return report, nil
	}
	sourceElapsed := time.Since(sourceStart)
	clock.enterIf(s.needsRecheck(sourceResults), &clock.timings.Recheck)
	if err := s.recheckParallelResults(ctx, sourceElapsed, sourceResults, func(i int) recheckJob {
		return s.sourceRecheck(ctx, s.sources[i], reached, sourceResults[i], base)
	}); err != nil {
		return report, err
	}
	if err := s.confirmTimeoutsTogether(ctx, sourceResults, base.inventory, func(i int) recheckJob {
		return s.sourceRecheck(ctx, s.sources[i], reached, sourceResults[i], base)
	}, sourceTimeoutIsKill); err != nil {
		return report, err
	}
	sourceRecheckProgress := startProgress(s.cfg.Warn, "serial timeout rechecks", s.countTimeoutRechecks(sourceResults))
	for i := range sourceResults {
		if ctx.Err() != nil {
			sourceRecheckProgress.stop()
			s.finalizePartial(&report, partialState{reached: reached, observed: allObserved, sourceJobs: s.sources[i:], sourceResults: sourceResults[i:]})
			return report, nil
		}
		item := &sourceResults[i]
		if item.err != nil {
			sourceRecheckProgress.stop()
			return report, item.err
		}
		job := s.sources[i]
		if item.finding.Status == "timeout" && !item.resumed && s.cfg.rechecksTimeouts() {
			if s.cfg.Jobs > 1 && !item.serial {
				serialSession := s.serialRecheck(ctx, item.jobResult, base.inventory, &job)
				if job.edit != nil && job.edit.Site != nil {
					rechecked := serialSession.runSourceComparison(ctx, job, reached[job.edit.Site.ID], base)
					if ctx.Err() != nil {
						sourceRecheckProgress.stop()
						s.finalizePartial(&report, partialState{reached: reached, observed: allObserved, sourceJobs: s.sources[i:], sourceResults: sourceResults[i:]})
						return report, nil
					}
					if rechecked.err != nil {
						sourceRecheckProgress.stop()
						return report, rechecked.err
					}
					item.replays += rechecked.replays
					item.runs += rechecked.runs
					item.finding = rechecked.finding
					item.batched = rechecked.batched
					item.deadlineExceeded = rechecked.deadlineExceeded
					item.timedOutKilled = rechecked.timedOutKilled
					item.signalKilled = rechecked.signalKilled
					item.blameLike(rechecked.jobResult)
				} else {
					rechecked := serialSession.runSourceCounted(ctx, job, base)
					if ctx.Err() != nil {
						sourceRecheckProgress.stop()
						s.finalizePartial(&report, partialState{reached: reached, observed: allObserved, sourceJobs: s.sources[i:], sourceResults: sourceResults[i:]})
						return report, nil
					}
					if rechecked.err != nil {
						sourceRecheckProgress.stop()
						return report, rechecked.err
					}
					item.runs += rechecked.runs
					item.finding = rechecked.finding
					item.batched = rechecked.batched
					item.deadlineExceeded = rechecked.deadlineExceeded
					item.signalKilled = rechecked.signalKilled
					item.replays += rechecked.replays
					item.blameLike(rechecked.jobResult)
				}
			}
			item.rejectSignal()
			if sourceTimeoutIsKill(item.jobResult) {
				item.finding.killByTimeout()
				item.timedOutKilled = true
			}
			sourceRecheckProgress.record(item.finding.Status)
			if s.journal != nil && cacheableResult(item.jobResult, item.timedOutKilled) {
				var site *target.Site
				var siteReached []*consumer
				if job.edit != nil && job.edit.Site != nil {
					site = job.edit.Site
					siteReached = reached[site.ID]
				}
				if err := s.storeCachedResult(job.finding, site, siteReached, item.finding, item.focus, item.batched); err != nil {
					sourceRecheckProgress.stop()
					return report, err
				}
			}
		}
		report.SourceRuns += item.runs
		report.Replays += item.replays
		report.Skipped += item.skipped
		if item.resumed {
			report.Resumed++
			item.finding.StartLine, item.finding.EndLine = job.finding.StartLine, job.finding.EndLine
		}
		if item.finding.Status != "" {
			allObserved = append(allObserved, item.finding)
		}
		s.recordFinding(&report, item.finding, item.timedOutKilled)
	}
	sourceRecheckProgress.stop()
	clock.enter(nil)
	if cfg.Audit != 0 {
		sample := auditSample(s.auditCandidates(probeJobs, results, sourceResults), cfg.Audit)
		clock.enterIf(len(sample) != 0, &clock.timings.Audit)
		beforeAuditLen := len(report.Findings)
		auditErr := s.auditProbes(ctx, &report, sample, base)
		allObserved = append(allObserved, report.Findings[beforeAuditLen:]...)
		s.applyAuditCorrections(&report, allObserved)
		if auditErr != nil {
			if ctx.Err() != nil {
				s.finalizePartial(&report, partialState{reached: reached, observed: allObserved})
				return report, nil
			}
			return report, auditErr
		}
	}
	if len(previous) != 0 {
		clock.enter(&clock.timings.PreviousTests)
		if err := s.comparePrevious(ctx, &report, productionScope, previous, reached, allObserved, false, prechecked, hasProdChanges); err != nil {
			if ctx.Err() != nil {
				s.finalizePartial(&report, partialState{reached: reached, observed: allObserved})
				return report, nil
			}
			return report, err
		}
	}
	if cfg.VerifyWitnesses || cfg.SuggestAssertions {
		clock.enterIf(slices.ContainsFunc(report.Findings, func(f Finding) bool { return isGapStatus(f.Status) }), &clock.timings.Witness)
	}
	if cfg.SuggestAssertions {
		s.suggestAssertions(ctx, &report, probeJobs)
	}
	if cfg.VerifyWitnesses || cfg.SuggestAssertions {
		s.verifyWitnesses(ctx, &report, probeJobs)
		s.verifySourceWitnesses(ctx, &report)
		report.WitnessFiles = MergeSourceWitnessFiles(report.Findings)
	}
	clock.enter(nil)
	if err := s.validateSnapshots(); err != nil {
		return report, err
	}
	if ctx.Err() != nil {
		s.finalizePartial(&report, partialState{reached: reached, observed: allObserved})
		return report, nil
	}
	if err := s.finish(&report, finishOptions{warnUnmatchedIgnores: true}); err != nil {
		return report, err
	}
	if s.cfg.RequireReached {
		if len(probeJobs)+len(s.sources) == 0 && report.Unreached == 0 {
			return report, fmt.Errorf("0 mutation candidates selected in the target scope")
		}
		if s.reachedCandidateCount(probeJobs, reached, sourceResults) == 0 {
			if len(s.sources) > 0 && report.Sites == 0 {
				if len(s.coverage.blocks) == 0 {
					return report, fmt.Errorf("0 target candidates reached by tests (%d source candidate(s); coverage data unavailable)", len(s.sources))
				}
				return report, fmt.Errorf("0 target candidates reached by tests (%d source candidate(s) uncovered)", len(s.sources))
			}
			return report, fmt.Errorf("0 target sites reached by tests (%d unreached across %d site(s))", report.Unreached, report.Sites)
		}
	}
	return report, nil
}

// reportFromCheckpoint renders the latest generation of cfg.Checkpoint without
// running tests. A completed run saves every verdict, including the ones its
// own report hid, so the counts match that run whatever display flags are used.
func reportFromCheckpoint(ctx context.Context, cfg Config) (Report, error) {
	report := Report{Schema: 1, Findings: make([]Finding, 0)}
	if cfg.Checkpoint == "" {
		return report, fmt.Errorf("--report-only requires --checkpoint")
	}
	if cfg.List {
		return report, fmt.Errorf("--report-only is incompatible with --list")
	}
	if cfg.CheckpointReset {
		return report, fmt.Errorf("--report-only is incompatible with --checkpoint-reset-on-mismatch")
	}
	saved, meta, latest, err := checkpoint.ReadLatestWithStatus[checkpointFinding](cfg.Checkpoint)
	if err != nil {
		return report, err
	}
	saved = dropSettledParallelKills(saved)
	if srcRaw, okSrc := meta["source_only"]; okSrc {
		if convRaw, okConv := meta["conventional"]; okConv {
			if srcOnly, err1 := strconv.ParseBool(srcRaw); err1 == nil {
				if conventional, err2 := strconv.ParseBool(convRaw); err2 == nil {
					caps := buildCapabilities(Config{SourceOnly: srcOnly, Conventional: conventional})
					if recordedVer := meta["tool_version"]; recordedVer != "" {
						caps.ToolVersion = recordedVer
					} else {
						caps.ToolVersion = "unknown"
					}
					report.Capabilities = caps
				}
			}
		}
	}
	if rawWC := meta["weakened_checks"]; rawWC != "" {
		var wc WeakenedChecksSummary
		if err := json.Unmarshal([]byte(rawWC), &wc); err == nil {
			report.WeakenedChecks = &wc
		}
	}
	if raw := meta["unsupported_go_version"]; raw != "" {
		var unsupported UnsupportedGoVersion
		if err := json.Unmarshal([]byte(raw), &unsupported); err == nil {
			report.UnsupportedGo = &unsupported
		}
	}
	// A generation is complete only when the run that wrote it committed the
	// generation marker with complete=true. Interrupted runs commit
	// complete=false, or nothing if they were killed, and journals from older
	// versions lack the marker; all are reported as incomplete so the exit code
	// and SARIF do not claim a finished run.
	completeRun := latest.Committed && meta["complete"] == "true"
	if cfg.Warn != nil {
		switch {
		case !latest.Committed || meta["complete"] == "false":
			fmt.Fprintf(cfg.Warn, "warning: the latest checkpoint run was interrupted; showing %d cached verdict(s), remaining candidates have no saved verdict (report marked incomplete)\n", len(saved))
		case !completeRun:
			fmt.Fprintln(cfg.Warn, "warning: checkpoint was written by an older version without a completion marker; report marked incomplete (rerun without --report-only to refresh it)")
		default:
			fmt.Fprintln(cfg.Warn, "note: --report-only renders cached checkpoint verdicts from the last completed run")
		}
	}
	roDir := cfg.Dir
	if recordedDir := meta["dir"]; recordedDir != "" {
		if info, statErr := os.Stat(recordedDir); statErr == nil && info.IsDir() {
			roDir = recordedDir
		}
	}
	if absDir, absErr := filepath.Abs(roDir); absErr == nil {
		roDir = absDir
	}
	if evalDir, evalErr := filepath.EvalSymlinks(roDir); evalErr == nil {
		roDir = evalDir
	}
	roCfg := cfg
	roCfg.Dir = roDir
	report.ProjectDir = roDir
	roEnv, _ := environment(ctx, roDir)
	var legacyFindings []Finding
	provisionalCount := 0
	for i, entry := range saved {
		f := entry.Finding
		if entry.ProvisionalUnchanged {
			f = markInterruptedPendingComparison(f)
			provisionalCount++
		}
		f.LegacyID = entry.SavedLegacyID
		saved[i].Finding = f
		if entry.Ignored == nil {
			legacyFindings = append(legacyFindings, f)
		}
	}
	roSession := session{
		cfg:     roCfg,
		idRoot:  resolveIdentityRoot(ctx, roDir, roEnv),
		ignored: loadIgnoreDirectivesForFindings(roDir, legacyFindings),
	}
	report.Evaluation = "checkpoint-report"
	if n, parseErr := strconv.Atoi(meta["sites"]); parseErr == nil && n > 0 {
		report.Sites = n
	}
	for _, entry := range saved {
		f := entry.Finding
		if f.Status != "unreached" { // No test ran for it, so nothing was resumed.
			report.Resumed++
		}
		f.IdentityFile = roSession.identityPath(f.File)
		ignored := entry.Ignored
		if ignored == nil {
			roSession.recordFinding(&report, f, false)
		} else {
			roSession.recordVerdict(&report, f, false, *ignored)
		}
	}
	if report.Unreached == 0 {
		if rawUnreached := meta["unreached"]; rawUnreached != "" {
			if n, parseErr := strconv.Atoi(rawUnreached); parseErr == nil && n > 0 {
				report.Unreached = n
			}
		}
	}
	if n, parseErr := strconv.Atoi(meta["unevaluated"]); parseErr == nil && n > 0 {
		report.Unevaluated += n
		report.Incomplete = max(report.Incomplete, 1)
	}
	if n, parseErr := strconv.Atoi(meta["incomplete"]); parseErr == nil && n > report.Incomplete {
		report.Incomplete = n
	}
	if !completeRun {
		report.Interrupted = true
		report.Evaluation = "incomplete"
		report.Incomplete = max(report.Incomplete, 1)
	}
	if provisionalCount > 0 {
		report.Interrupted = true
		report.Evaluation = "incomplete"
		if report.WeakenedChecks == nil {
			report.WeakenedChecks = &WeakenedChecksSummary{
				Evaluated:         provisionalCount,
				PendingComparison: provisionalCount,
			}
		}
	}
	roSession.warnKilledIgnored()
	slices.SortStableFunc(report.Findings, compareFindings)
	report.Reconcile()
	return report, nil
}

func loadIgnoreDirectivesForFindings(dir string, findings []Finding) map[string]map[int]target.IgnoreDirective {
	if dir == "" || len(findings) == 0 {
		return nil
	}
	ignored := make(map[string]map[int]target.IgnoreDirective)
	seen := make(map[string]bool)
	fset := token.NewFileSet()
	for _, f := range findings {
		if f.File == "" || seen[f.File] {
			continue
		}
		seen[f.File] = true
		path := f.File
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, filepath.FromSlash(path))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		syntax, err := parser.ParseFile(fset, path, data, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		if dirs := target.ParseIgnoreComments(fset, syntax, data); len(dirs) > 0 {
			ignored[f.File] = dirs
		}
	}
	return ignored
}

func (s *session) finalizePartialReport(report *Report, probeJobs []probeJob, probeResults []sourceResult, sourceResults []sourceResult, sourcesPending bool) {
	s.finalizePartial(report, partialState{probeJobs: probeJobs, probeResults: probeResults, sourceJobs: s.sources, sourceResults: sourceResults, sourcesPending: sourcesPending})
}

// partialState describes how far an interrupted campaign got, so the partial
// report can count completed verdicts and the candidates left unevaluated.
type partialState struct {
	reached       [][]*consumer
	observed      []Finding
	probeJobs     []probeJob
	probeResults  []sourceResult
	sourceJobs    []sourceJob
	sourceResults []sourceResult
	// sourcesPending is true when source jobs were never dispatched, so all of
	// s.sources count as unevaluated.
	sourcesPending bool
	// beforePlan is true when the campaign stopped before plan() ran.
	beforePlan bool
}

func (s *session) finalizePartial(report *Report, st partialState) {
	reached, allObserved, probeJobs, probeResults := st.reached, st.observed, st.probeJobs, st.probeResults
	sourceJobs, sourceResults, sourcesPending, beforePlan := st.sourceJobs, st.sourceResults, st.sourcesPending, st.beforePlan
	if s.weakenedActive && report.WeakenedChecks == nil {
		s.finalizeWeakenedMidDispatch(report, reached, allObserved, probeJobs, probeResults, sourceJobs, sourceResults, sourcesPending, beforePlan)
		return
	}
	unevaluated := 0
	for i, job := range probeJobs {
		if len(job.consumers) == 0 {
			continue
		}
		item := probeResults[i]
		report.Replays += item.replays
		report.SourceRuns += item.runs
		if item.err == nil && item.finding.Status != "" && item.finding.Status != "cancelled" {
			if item.resumed {
				report.Resumed++
			}
			s.recordFinding(report, item.finding, item.timedOutKilled)
		} else {
			unevaluated++
		}
	}
	if sourcesPending {
		// Any queued source jobs were not reached before interrupt.
		unevaluated += len(s.sources)
	}
	for i := range sourceResults {
		item := sourceResults[i]
		report.SourceRuns += item.runs
		report.Replays += item.replays
		if item.err == nil && item.finding.Status != "" && item.finding.Status != "cancelled" {
			report.Skipped += item.skipped
			if item.resumed {
				report.Resumed++
			}
			s.recordFinding(report, item.finding, item.timedOutKilled)
		} else {
			unevaluated++
		}
	}
	report.Interrupted = true
	report.Unevaluated += unevaluated
	report.Incomplete += unevaluated
	if report.Incomplete == 0 {
		report.Incomplete = 1
	}
	s.recordUnsupportedGoVersion(report)
	report.Evaluation = "incomplete"
	s.applyKillGraceStats(report)
	s.warnKilledIgnored()
	slices.SortStableFunc(report.Findings, compareFindings)
	report.Reconcile()
	s.markInterrupted(report)
}

func (s *session) finalizeWeakenedMidDispatch(report *Report, reached [][]*consumer, allObserved []Finding, probeJobs []probeJob, probeResults []sourceResult, sourceJobs []sourceJob, sourceResults []sourceResult, sourcesPending, beforePlan bool) {
	observed := slices.Clone(allObserved)
	accountedIDs := make(map[string]bool)
	scopedUneval := 0
	unchangedUneval := 0
	if beforePlan {
		scopedUneval, unchangedUneval = s.countCandidateScopeSplit(s.productionScope, nil, nil, false, true)
	} else {
		for i, job := range probeJobs {
			if len(job.consumers) == 0 {
				continue
			}
			if job.finding.ID != "" {
				accountedIDs[job.finding.ID] = true
			}
			item := probeResults[i]
			report.Replays += item.replays
			report.SourceRuns += item.runs
			if item.err == nil && item.finding.Status != "" && item.finding.Status != "cancelled" {
				if item.resumed {
					item.finding.StartLine, item.finding.EndLine = job.finding.StartLine, job.finding.EndLine
					if s.findingInScope(s.productionScope, item.finding) {
						report.Resumed++
					}
				}
				observed = append(observed, item.finding)
			} else if s.findingInScope(s.productionScope, job.finding) {
				scopedUneval++
			} else {
				unchangedUneval++
			}
		}
		if sourcesPending {
			for i := range s.sources {
				if s.sources[i].finding.ID != "" {
					accountedIDs[s.sources[i].finding.ID] = true
				}
				if s.findingInScope(s.productionScope, s.sources[i].finding) {
					scopedUneval++
				} else {
					unchangedUneval++
				}
			}
		}
		for i := range sourceResults {
			item := sourceResults[i]
			job := sourceJobs[i]
			if job.finding.ID != "" {
				accountedIDs[job.finding.ID] = true
			}
			report.SourceRuns += item.runs
			report.Replays += item.replays
			if item.err == nil && item.finding.Status != "" && item.finding.Status != "cancelled" {
				report.Skipped += item.skipped
				if item.resumed {
					item.finding.StartLine, item.finding.EndLine = job.finding.StartLine, job.finding.EndLine
					if s.findingInScope(s.productionScope, item.finding) {
						report.Resumed++
					}
				}
				observed = append(observed, item.finding)
			} else if s.findingInScope(s.productionScope, job.finding) {
				scopedUneval++
			} else {
				unchangedUneval++
			}
		}
	}

	s.resetReportToScope(report, s.productionScope, reached, observed)

	wc := &WeakenedChecksSummary{
		Unevaluated: unchangedUneval,
	}
	for _, f := range observed {
		if s.findingInScope(s.productionScope, f) || f.Status == "" {
			continue
		}
		if f.ID != "" {
			accountedIDs[f.ID] = true
		}
		wc.Evaluated++
		if isIncompleteVerdict(f.Status) {
			wc.Incomplete++
		} else if isGapStatus(f.Status) && !s.isIgnored(f) {
			s.recordFinding(report, markInterruptedPendingComparison(f), false)
			wc.PendingComparison++
		}
	}
	if !beforePlan && reached != nil {
		for _, site := range s.sites {
			if site.String || site.IsSchemata() || s.productionScope.Contains(site.File, site.StartLine, site.EndLine) {
				continue
			}
			for _, candidate := range analysis.PreviewSite(site.Op, site.Domain, site.Margin, site.Float, !s.cfg.Conventional) {
				if !s.comparisonEnabled(candidate.Kind) {
					continue
				}
				job := probeJob{site: site, candidate: candidate}
				job.finding = s.describe(job, analysis.Summary{})
				if !s.enabled(job.finding) || s.isIgnored(job.finding) || accountedIDs[job.finding.ID] {
					continue
				}
				if site.ID < len(reached) && len(reached[site.ID]) == 0 {
					accountedIDs[job.finding.ID] = true
					wc.Evaluated++
					wc.PendingComparison++
					s.recordFinding(report, markInterruptedPendingComparison(job.finding), false)
				}
			}
		}
		for i := range s.untestedSources {
			job := &s.untestedSources[i]
			if job.edit == nil || s.findingInScope(s.productionScope, job.finding) || s.isIgnored(job.finding) || !s.enabled(job.finding) || accountedIDs[job.finding.ID] {
				continue
			}
			accountedIDs[job.finding.ID] = true
			wc.Evaluated++
			wc.PendingComparison++
			s.recordFinding(report, markInterruptedPendingComparison(job.finding), false)
		}
	}

	totalUneval := scopedUneval + unchangedUneval
	report.WeakenedChecks = wc
	report.Interrupted = true
	report.Unevaluated += totalUneval
	report.Incomplete += totalUneval
	if report.Incomplete == 0 {
		report.Incomplete = 1
	}
	s.recordUnsupportedGoVersion(report)
	report.Evaluation = "incomplete"
	s.applyKillGraceStats(report)
	s.warnKilledIgnored()
	slices.SortStableFunc(report.Findings, compareFindings)
	report.Reconcile()
	s.markInterrupted(report)
}

// probeTimeoutIsKill decides whether a serial probe replay that still timed
// out counts as killed. A probe replay runs the instrumented binary with the
// mutation switched on at runtime, so the timeout is attributable to the
// mutant only if the activated value actually changed (activatedChanged);
// otherwise the slowdown came from elsewhere and the verdict stays timeout.
func probeTimeoutIsKill(r jobResult) bool {
	return r.activatedChanged && sourceTimeoutIsKill(r)
}

// sourceTimeoutIsKill decides the same for a serial source replay. The source
// edit is compiled into the binary and is the only difference from the passing
// baseline, so exceeding the deadline is attributed to the mutant.
func sourceTimeoutIsKill(r jobResult) bool {
	return r.finding.Status == "timeout" && r.deadlineExceeded && !r.signalKilled
}

type finishOptions struct {
	// warnUnmatchedIgnores is false when current tests did not run, because
	// no verdict could have matched an ignore comment.
	warnUnmatchedIgnores bool
}

// finish applies the post-processing every completed (non-partial) campaign
// path shares, so a finding gets the same annotations, statistics, warnings
// and checkpoint commit regardless of which path produced it.
func (s *session) finish(report *Report, opts finishOptions) error {
	slices.SortStableFunc(report.Findings, compareFindings)
	annotateLikelyEquivalent(s.packages, s.rel, report.Findings)
	s.applyKillGraceStats(report)
	s.recordUnsupportedGoVersion(report)
	s.warnKilledIgnored()
	if opts.warnUnmatchedIgnores {
		s.warnUnmatchedIgnores()
	}
	report.Reconcile()
	if evalFiles := s.evaluatedFiles(); evalFiles != nil {
		report.EvaluatedFiles = evalFiles
	}
	// Saving comes last: when it fails, the caller can still use the report.
	if s.journal != nil && !report.Interrupted {
		if err := s.publishFinalCheckpoint(report); err != nil {
			return &FinalCheckpointError{Path: s.cfg.Checkpoint, Err: err}
		}
	}
	return nil
}

func (s *session) evaluatedFiles() map[string]bool {
	if len(s.packages) == 0 {
		return nil
	}
	evalFiles := make(map[string]bool)
	add := func(path string) {
		rel := s.rel(path)
		if s.isExcludedFile(rel) {
			return
		}
		evalFiles[rel] = true
		if idFile := s.identityPath(rel); idFile != "" {
			evalFiles[idFile] = true
		}
	}
	for _, pkg := range s.packages {
		for _, path := range pkg.ScannedFiles {
			add(path)
		}
		for _, file := range pkg.Files {
			add(file.Path)
		}
	}
	return evalFiles
}

func (s *session) applyKillGraceStats(report *Report) {
	if s.killGraceStats == nil {
		return
	}
	report.KillGraceExited = int(s.killGraceStats.exited.Load())
	report.KillGraceExpired = int(s.killGraceStats.expired.Load())
	report.KillGraceUnknown = int(s.killGraceStats.unknown.Load())
}

func (s *session) recordKillGrace(res commandResult) commandResult {
	if s.killGraceStats != nil {
		if res.graceExited {
			s.killGraceStats.exited.Add(1)
		}
		switch {
		case res.graceUnknown:
			s.killGraceStats.unknown.Add(1)
		case res.forcedKill:
			s.killGraceStats.expired.Add(1)
		}
	}
	return res
}

func (s *session) recordTestResult(res commandResult) commandResult {
	if s.cfg.Verbose && res.rawSignalDetail != "" {
		res.detail += "\n" + res.rawSignalDetail
	}
	res = s.recordKillGrace(res)
	if res.timeoutWait > 0 {
		now := time.Now()
		s.timeoutWaits.add(now.Add(-res.timeoutWait), now)
	}
	if res.abnormalExit && strings.TrimSpace(s.cfg.AfterAbnormalExit) != "" && !s.campaignCancelled(res.abnormalReason) {
		s.runAfterAbnormalExitHook(res.abnormalReason)
	}
	return res
}

// campaignCancelled reports whether an abnormal exit is just the consequence
// of the user (or a parent process) stopping the campaign. The hook exists to
// repair shared state after a test crashed; running it once per worker while
// shutting down would delay exit by jobs x hook duration.
func (s *session) campaignCancelled(reason string) bool {
	return reason == "cancelled" || (s.runCtx != nil && s.runCtx.Err() != nil)
}

func (s *session) runAfterAbnormalExitHook(reason string) {
	if s.abnormalHookMu != nil {
		s.abnormalHookMu.Lock()
		defer s.abnormalHookMu.Unlock()
	}
	if s.campaignCancelled(reason) {
		return // cancelled while waiting for another hook to finish
	}
	hookTimeout := 30 * time.Second
	if s.cfg.BuildTimeout > 0 && s.cfg.BuildTimeout < hookTimeout {
		hookTimeout = s.cfg.BuildTimeout
	}
	parent := s.runCtx
	if parent == nil {
		parent = context.Background()
	}
	// A hook already running is stopped by the same cancellation as tests.
	hookCtx, cancel := context.WithTimeout(parent, hookTimeout)
	defer cancel()
	cmd := newShellCommand(hookCtx, s.cfg.AfterAbnormalExit)
	cmd.Dir = s.cfg.Dir
	cmd.Env = cleanEnv("TMT_ABNORMAL_EXIT_REASON=" + reason)
	outcome := configureProcessGrace(cmd, 2*time.Second)
	out, err := combinedOutputWithCleanup(hookCtx, cmd, 0, outcome)
	if err != nil && s.cfg.Warn != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 240 {
			msg = msg[len(msg)-240:]
		}
		if msg != "" {
			fmt.Fprintf(s.cfg.Warn, "warning: after_abnormal_exit hook failed (%s): %v: %s\n", reason, err, msg)
		} else {
			fmt.Fprintf(s.cfg.Warn, "warning: after_abnormal_exit hook failed (%s): %v\n", reason, err)
		}
	}
}

func summarizeList(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(items[:limit], ", "), len(items)-limit)
}

func (s *session) buildBaselineFailure(base commandResult, pkgLimit, buildLimit time.Duration) (*BaselineFailure, string) {
	var header string
	if base.kind == "timeout" {
		if base.deadlineExceeded && !base.testTimedOut {
			header = fmt.Sprintf("ordinary Go test baseline timeout (exceeded --build-timeout %s; raise --build-timeout or --baseline-timeout)", buildLimit)
		} else {
			header = fmt.Sprintf("ordinary Go test baseline timeout (per-package limit %s; raise with --baseline-timeout)", pkgLimit)
		}
	} else {
		header = fmt.Sprintf("ordinary Go test baseline %s", base.kind)
	}

	pkgSet := make(map[string]bool)
	for pkg := range base.startedPkgs {
		if pkg != "" {
			pkgSet[pkg] = true
		}
	}
	for pkg := range base.packages {
		if pkg != "" {
			pkgSet[pkg] = true
		}
	}
	for pkg := range base.pkgElapsed {
		if pkg != "" {
			pkgSet[pkg] = true
		}
	}
	for pkg := range base.timedOutPkgs {
		if pkg != "" {
			pkgSet[pkg] = true
		}
	}
	for pkg := range base.failedBuilds {
		if pkg != "" {
			pkgSet[pkg] = true
		}
	}

	pkgStatuses := make([]BaselinePackageStatus, 0, len(pkgSet))
	overallTimeout := base.kind == "timeout" && base.deadlineExceeded
	for pkg := range pkgSet {
		status := "incomplete"
		switch {
		case base.timedOutPkgs[pkg]:
			status = "timed-out"
		case base.failedBuilds[pkg]:
			status = "build-error"
		case base.packages[pkg] == "pass":
			status = "passed"
		case base.packages[pkg] == "skip":
			status = "skipped"
		case base.packages[pkg] == "fail":
			status = "failed"
		case overallTimeout:
			status = "interrupted"
		case base.kind == "timeout":
			status = "timed-out"
		}
		var elapsedSec float64
		if d, ok := base.pkgElapsed[pkg]; ok && d >= 0 {
			elapsedSec = float64(d.Round(10*time.Millisecond)) / float64(time.Second)
		} else if d, ok := base.pkgObservedElapsed[pkg]; ok && d > 0 {
			elapsedSec = float64(d.Round(10*time.Millisecond)) / float64(time.Second)
		}
		ps := BaselinePackageStatus{
			Package:      pkg,
			Status:       status,
			ElapsedSec:   elapsedSec,
			FailedTests:  slices.Clone(base.pkgFailedTests[pkg]),
			PanicLines:   slices.Clone(base.pkgPanicLines[pkg]),
			FailureLines: slices.Clone(base.pkgFailureLines[pkg]),
		}
		if status == "timed-out" || status == "interrupted" {
			ps.TimedOutTests = slices.Clone(base.inflightByPkg[pkg])
		}
		pkgStatuses = append(pkgStatuses, ps)
	}
	statusRank := func(st string) int {
		switch st {
		case "timed-out":
			return 0
		case "interrupted":
			return 1
		case "failed":
			return 2
		case "build-error":
			return 3
		case "incomplete":
			return 4
		case "passed":
			return 5
		default:
			return 6
		}
	}
	slices.SortFunc(pkgStatuses, func(a, b BaselinePackageStatus) int {
		if ra, rb := statusRank(a.Status), statusRank(b.Status); ra != rb {
			return ra - rb
		}
		if a.ElapsedSec != b.ElapsedSec {
			if a.ElapsedSec > b.ElapsedSec {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Package, b.Package)
	})

	bf := &BaselineFailure{
		Phase:    "ordinary",
		Kind:     base.kind,
		Message:  header,
		Packages: pkgStatuses,
	}

	var sb strings.Builder
	sb.WriteString(header)
	if len(pkgStatuses) > 0 {
		sb.WriteString("\nbaseline packages:")
		for _, ps := range pkgStatuses {
			sb.WriteString("\n  ")
			sb.WriteString(ps.Package)
			sb.WriteString(": ")
			switch {
			case ps.Status == "timed-out" && ps.ElapsedSec == 0:
				fmt.Fprintf(&sb, ">%s (timed out", pkgLimit)
			case ps.Status == "interrupted" && ps.ElapsedSec > 0:
				fmt.Fprintf(&sb, "~%.2fs (interrupted by --build-timeout", ps.ElapsedSec)
			case ps.Status == "interrupted":
				sb.WriteString("(interrupted by --build-timeout")
			case ps.ElapsedSec > 0:
				fmt.Fprintf(&sb, "%.2fs (%s", ps.ElapsedSec, ps.Status)
			default:
				fmt.Fprintf(&sb, "(%s", ps.Status)
			}
			if len(ps.TimedOutTests) > 0 {
				fmt.Fprintf(&sb, "; running: %s", summarizeList(ps.TimedOutTests, 5))
			}
			if len(ps.FailedTests) > 0 {
				fmt.Fprintf(&sb, "; failed: %s", summarizeList(ps.FailedTests, 5))
			}
			sb.WriteString(")")
			for _, line := range ps.PanicLines {
				sb.WriteString("\n    ")
				sb.WriteString(line)
			}
			for _, line := range ps.FailureLines {
				sb.WriteString("\n    ")
				sb.WriteString(line)
			}
		}
	}
	if len(base.diagnostics) > 0 {
		sb.WriteString("\nbuild errors:")
		limit := min(len(base.diagnostics), 10)
		for i := 0; i < limit; i++ {
			d := base.diagnostics[i]
			fmt.Fprintf(&sb, "\n  %s:%d: %s", d.path, d.line, d.message)
		}
		if len(base.diagnostics) > limit {
			fmt.Fprintf(&sb, "\n  +%d more diagnostic(s)", len(base.diagnostics)-limit)
		}
	}
	if len(pkgStatuses) == 0 && len(base.diagnostics) == 0 && base.detail != "" && !s.cfg.Verbose {
		// Fall back to concise non-JSON lines (or first few lines) when no structured events exist.
		var excerpt []string
		for _, line := range strings.Split(base.detail, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "{") {
				continue
			}
			excerpt = append(excerpt, trimmed)
			if len(excerpt) >= 10 {
				break
			}
		}
		if len(excerpt) > 0 {
			sb.WriteString("\n")
			sb.WriteString(strings.Join(excerpt, "\n"))
		}
	}
	if base.detail != "" {
		if s.cfg.Verbose {
			sb.WriteString("\n")
			sb.WriteString(base.detail)
		} else {
			sb.WriteString("\n(re-run with --verbose for up to last 64 KiB of raw go test output)")
		}
	}
	return bf, sb.String()
}

func (s *session) warnImportersCost(pkgElapsed map[string]time.Duration) {
	type pkgTiming struct {
		pkg     string
		elapsed time.Duration
	}
	timings := make([]pkgTiming, 0, len(pkgElapsed))
	var maxElapsed, totalElapsed time.Duration
	for pkg, d := range pkgElapsed {
		timings = append(timings, pkgTiming{pkg: pkg, elapsed: d})
		totalElapsed += d
		if d > maxElapsed {
			maxElapsed = d
		}
	}
	slices.SortFunc(timings, func(a, b pkgTiming) int {
		if a.elapsed != b.elapsed {
			if a.elapsed > b.elapsed {
				return -1
			}
			return 1
		}
		return strings.Compare(a.pkg, b.pkg)
	})
	parts := make([]string, 0, min(len(timings), 8))
	for i, t := range timings {
		if i >= 8 {
			parts = append(parts, fmt.Sprintf("+%d more", len(timings)-8))
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", t.pkg, t.elapsed.Round(10*time.Millisecond)))
	}
	expandedCount := len(s.resolvedTestPatterns)
	if expandedCount == 0 {
		expandedCount = len(timings)
	}
	fmt.Fprintf(s.cfg.Warn, "note: --test-package importers expanded to %d package(s) (sites: %d, source edits: %d; slowest baseline: %s, total baseline: %s): %s\n",
		expandedCount, len(s.sites), len(s.sources), maxElapsed.Round(10*time.Millisecond), totalElapsed.Round(10*time.Millisecond), strings.Join(parts, ", "))
}

func (s *session) warnProbeSkippedGoVersion() {
	if s.cfg.Warn == nil || s.cfg.SourceOnly {
		return
	}
	var skipped []string
	var version string
	for _, pkg := range s.packages {
		if pkg.ProbeSkippedGoVersion != "" {
			skipped = append(skipped, pkg.Path)
			if version == "" {
				version = pkg.ProbeSkippedGoVersion
			}
		}
	}
	if len(skipped) == 0 {
		return
	}
	slices.Sort(skipped)
	hint := "pass --full or --source-only to evaluate source mutations without probes"
	if s.cfg.Full {
		hint = "evaluating source mutations without probes"
	}
	fmt.Fprintf(s.cfg.Warn, "note: skipped probe instrumentation for %d package(s) (%s) because go.mod declares go %s (probes require go 1.18+); %s\n",
		len(skipped), summarizeList(skipped, 5), version, hint)
}

// recordUnsupportedGoVersion adds the sites of unsupportedGoVersion to report,
// whether or not other modules of the workspace were evaluated. They have no
// verdict, so the exit code is 3.
func (s *session) recordUnsupportedGoVersion(report *Report) {
	unsupported := s.unsupportedGoVersion()
	if unsupported == nil {
		return
	}
	report.UnsupportedGo = unsupported
	report.Unevaluated += unsupported.Sites
	report.Incomplete += unsupported.Sites
}

// modulesWithChangedTests returns the modules of the test files that --since
// compares with their previous version.
func (s *session) modulesWithChangedTests() map[string]bool {
	modules := make(map[string]bool)
	for _, changed := range s.changedTests {
		dir := filepath.Dir(changed.Path)
		owner := target.Package{}
		for _, pkg := range s.packages {
			if pkg.Module != "" && len(pkg.Dir) > len(owner.Dir) && (pkg.Dir == dir || isStrictAncestorDir(pkg.Dir, dir)) {
				owner = pkg
			}
		}
		modules[owner.Module] = true
	}
	return modules
}

// unsupportedGoVersion describes the sites the default mode could not
// observe because their module declares a Go version older than probes support.
// With --since, unchanged sites count only if tests of their module changed,
// because only then would the run have checked them for weakened tests. It
// returns nil when no selected file has such a site.
func (s *session) unsupportedGoVersion() *UnsupportedGoVersion {
	if s.cfg.Full || s.cfg.SourceOnly {
		return nil
	}
	result := &UnsupportedGoVersion{}
	var names, versions []string
	retested := s.modulesWithChangedTests()
	for _, pkg := range s.packages {
		// An unknown owner of a changed test may be any module.
		unchangedCount := retested[pkg.Module] || retested[""]
		sites := 0
		for path, spans := range pkg.ProbeSkippedSites {
			if s.isExcludedFile(s.rel(path)) {
				continue
			}
			for _, span := range spans {
				if unchangedCount || s.productionScope.Contains(path, span.Start, span.End) {
					sites++
				}
			}
		}
		if sites == 0 {
			continue
		}
		result.Sites += sites
		result.Packages = append(result.Packages, UnsupportedGoPackage{Package: pkg.Path, GoVersion: pkg.ProbeSkippedGoVersion, Sites: sites})
		names = append(names, pkg.Path)
		if version := "go " + pkg.ProbeSkippedGoVersion; !slices.Contains(versions, version) {
			versions = append(versions, version)
		}
	}
	if result.Sites == 0 {
		return nil
	}
	result.Message = fmt.Sprintf("%d site(s) in %d package(s) (%s) were not evaluated because go.mod declares %s and probes require go 1.18+; pass --full or --source-only to evaluate source mutations without probes",
		result.Sites, len(names), summarizeList(names, 5), strings.Join(versions, ", "))
	return result
}

func (s *session) warnNoSites(ctx context.Context, scope target.Scope) {
	if s.cfg.Warn == nil {
		return
	}
	if s.excludedFileCount > 0 {
		fmt.Fprintf(s.cfg.Warn, "note: all %d candidate file(s) were excluded by --exclude-file\n", s.excludedFileCount)
		return
	}
	if len(s.cfg.Lines) == 0 {
		return
	}
	if !s.cfg.Full && !s.cfg.SourceOnly {
		setup, cancel := context.WithTimeout(ctx, s.cfg.BuildTimeout)
		fullPkgs, err := target.Discover(setup, s.cfg.Dir, s.cfg.Patterns, s.cfg.Tags, scope,
			target.Discovery{Full: true, IncludeGenerated: s.cfg.IncludeGenerated, GOAMD64: s.env.GOAMD64})
		cancel()
		if err == nil {
			fullEdits := 0
			for _, pkg := range fullPkgs {
				for _, file := range pkg.Files {
					if s.isExcludedFile(s.rel(file.Path)) {
						continue
					}
					fullEdits += len(file.Edits)
				}
			}
			if fullEdits > 0 {
				fmt.Fprintf(s.cfg.Warn, "note: no sites of the default profile matched --lines; %d source mutation candidate(s) available with --full\n", fullEdits)
				return
			}
		}
	}
	fmt.Fprintln(s.cfg.Warn, "note: no mutation candidates matched --lines")
}

func (s *session) reachedCandidateCount(probeJobs []probeJob, reached [][]*consumer, sourceResults []sourceResult) int {
	count := 0
	for _, job := range probeJobs {
		if job.site != nil && len(reached[job.site.ID]) > 0 {
			count++
		}
	}
	for i, item := range sourceResults {
		if i >= len(s.sources) {
			break
		}
		job := s.sources[i]
		if job.edit != nil && job.edit.Site != nil {
			if len(reached[job.edit.Site.ID]) > 0 || item.finding.Status == "killed" {
				count++
			}
			continue
		}
		if item.finding.Status == "" || item.finding.Status == "non-viable" || item.finding.Status == "untested" {
			continue
		}
		if item.finding.Evidence == "coverage-unreached" || item.finding.Evidence == "compile-only" || item.finding.Evidence == "coverage" {
			continue
		}
		if item.finding.Status != "killed" {
			if s.cfg.RequireReached {
				if !s.coverage.isCovered(job.pkgPath, job.finding.File, job.finding.StartLine, job.finding.Column, job.finding.EndLine) {
					continue
				}
			} else if s.coverage.isUncovered(job.pkgPath, job.finding.File, job.finding.StartLine, job.finding.Column, job.finding.EndLine) {
				continue
			}
		}
		count++
	}
	return count
}

func splitPatternOutsideGroups(pattern string, sep byte) []string {
	var parts []string
	var cur strings.Builder
	parenDepth := 0
	inBracket := false
	inPOSIXClass := false
	escaped := false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		if inBracket {
			cur.WriteByte(c)
			if inPOSIXClass {
				if c == ':' && i+1 < len(pattern) && pattern[i+1] == ']' {
					i++
					cur.WriteByte(pattern[i])
					inPOSIXClass = false
				}
				continue
			}
			if c == '[' && i+1 < len(pattern) && pattern[i+1] == ':' {
				i++
				cur.WriteByte(pattern[i])
				inPOSIXClass = true
				continue
			}
			if c == ']' {
				inBracket = false
			}
			continue
		}
		switch c {
		case '[':
			inBracket = true
			cur.WriteByte(c)
		case '(':
			parenDepth++
			cur.WriteByte(c)
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
			cur.WriteByte(c)
		default:
			if c == sep && parenDepth == 0 {
				parts = append(parts, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteByte(c)
		}
	}
	parts = append(parts, cur.String())
	return parts
}

func splitTestRunAlternatives(pattern string) [][]string {
	alts := splitPatternOutsideGroups(pattern, '|')
	out := make([][]string, 0, len(alts))
	for _, alt := range alts {
		out = append(out, splitTestRunPattern(alt))
	}
	return out
}

func splitTestRunPattern(pattern string) []string {
	return splitPatternOutsideGroups(pattern, '/')
}

// normalizeTestRunSegment rewrites an expression like the testing package does
// before matching: white space becomes "_", and other characters that can not be
// printed become their escape sequences.
func normalizeTestRunSegment(seg string) string {
	var b strings.Builder
	for _, r := range seg {
		switch {
		case unicode.IsSpace(r):
			b.WriteByte('_')
		case !strconv.IsPrint(r):
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ValidateSkipTest checks a --skip-test expression the way go test reads it:
// alternatives and "/" levels are separate regular expressions.
func ValidateSkipTest(pattern string) error {
	if strings.ContainsRune(pattern, 0) {
		return fmt.Errorf("invalid --skip-test %q: NUL character", pattern)
	}
	for _, alternative := range splitTestRunAlternatives(pattern) {
		for _, segment := range alternative {
			if _, err := regexp.Compile(normalizeTestRunSegment(segment)); err != nil {
				return fmt.Errorf("invalid --skip-test %q: %w", pattern, err)
			}
		}
	}
	return nil
}

func validateTestRunMatch(testRun string, inventory map[string][]string) error {
	var ran []string
	for _, events := range inventory {
		for _, event := range events {
			if name, ok := strings.CutPrefix(event, "run:"); ok {
				ran = append(ran, name)
			}
		}
	}
	if len(ran) == 0 {
		return fmt.Errorf("no tests matched --test %q", testRun)
	}
	alts := splitTestRunAlternatives(testRun)
	maxDepth := 1
	compiled := make([][]*regexp.Regexp, 0, len(alts))
	for _, alt := range alts {
		if len(alt) > maxDepth {
			maxDepth = len(alt)
		}
		regs := make([]*regexp.Regexp, 0, len(alt))
		valid := true
		for _, seg := range alt {
			re, err := regexp.Compile(normalizeTestRunSegment(seg))
			if err != nil {
				valid = false
				break
			}
			regs = append(regs, re)
		}
		if valid {
			compiled = append(compiled, regs)
		}
	}
	if maxDepth <= 1 || len(compiled) == 0 {
		return nil
	}
	for _, name := range ran {
		nameParts := strings.Split(name, "/")
		for _, regs := range compiled {
			if len(nameParts) < len(regs) {
				continue
			}
			matched := true
			for i, re := range regs {
				if !re.MatchString(nameParts[i]) {
					matched = false
					break
				}
			}
			if matched {
				return nil
			}
		}
	}
	slices.Sort(ran)
	ran = slices.Compact(ran)
	shown := ran
	extra := 0
	if len(shown) > 5 {
		extra = len(shown) - 5
		shown = shown[:5]
	}
	if extra > 0 {
		return fmt.Errorf("no subtests matched --test %q at depth %d (only shallower test(s) ran: %s, +%d more)",
			testRun, maxDepth, strings.Join(shown, ", "), extra)
	}
	return fmt.Errorf("no subtests matched --test %q at depth %d (only shallower test(s) ran: %s)",
		testRun, maxDepth, strings.Join(shown, ", "))
}

func countTestOutcomes(inventory map[string][]string) (ran, passedLeaf, skippedLeaf int) {
	for _, events := range inventory {
		ranSet := make(map[string]bool)
		skippedSet := make(map[string]bool)
		passedSet := make(map[string]bool)
		hasChild := make(map[string]bool)
		for _, event := range events {
			switch {
			case strings.HasPrefix(event, "run:"):
				name := strings.TrimPrefix(event, "run:")
				ranSet[name] = true
				for idx := strings.LastIndexByte(name, '/'); idx > 0; idx = strings.LastIndexByte(name[:idx], '/') {
					hasChild[name[:idx]] = true
				}
			case strings.HasPrefix(event, "skip:"):
				skippedSet[strings.TrimPrefix(event, "skip:")] = true
			case strings.HasPrefix(event, "pass:"):
				passedSet[strings.TrimPrefix(event, "pass:")] = true
			}
		}
		ran += len(ranSet)
		for name := range ranSet {
			if hasChild[name] {
				continue
			}
			if skippedSet[name] {
				skippedLeaf++
			} else if passedSet[name] {
				passedLeaf++
			}
		}
	}
	return ran, passedLeaf, skippedLeaf
}

func (s *session) weakenedCheckPreview(previous []target.Replacement, testPkgs []target.Package) *WeakenedCheckPreview {
	var changedFiles []string
	for _, f := range previous {
		changedFiles = append(changedFiles, s.rel(f.Path))
	}
	slices.Sort(changedFiles)
	changedFiles = slices.Compact(changedFiles)
	var pkgs []string
	for _, pkg := range testPkgs {
		if pkg.Path != "" {
			pkgs = append(pkgs, pkg.Path)
		}
	}
	slices.Sort(pkgs)
	pkgs = slices.Compact(pkgs)
	return &WeakenedCheckPreview{
		ChangedTestFiles: changedFiles,
		TestPackages:     pkgs,
		Note:             fmt.Sprintf("test files changed since %s; analysis will also check unchanged code for weakened tests", s.cfg.Since),
	}
}

func defaultWorkspacePatterns(ctx context.Context, dir string, env goEnvironment) []string {
	if !filepath.IsAbs(env.GOWORK) {
		return []string{"./..."}
	}
	workRoot := filepath.Dir(env.GOWORK)
	if resolved, err := filepath.EvalSymlinks(workRoot); err == nil {
		workRoot = resolved
	}
	if filepath.Clean(workRoot) != filepath.Clean(dir) {
		return []string{"./..."}
	}
	if filepath.IsAbs(env.GOMOD) && env.GOMOD != os.DevNull {
		modRoot := filepath.Dir(env.GOMOD)
		if resolved, err := filepath.EvalSymlinks(modRoot); err == nil {
			modRoot = resolved
		}
		if filepath.Clean(modRoot) == filepath.Clean(dir) {
			return []string{"./..."}
		}
	}
	patterns := workspaceModulePatterns(ctx, dir)
	if len(patterns) == 0 {
		return []string{"./..."}
	}
	return patterns
}

func workspaceModulePatterns(ctx context.Context, dir string) []string {
	dirs := moduleSearchDirs(ctx, dir)
	var patterns []string
	for _, modDir := range dirs {
		resolved := modDir
		if r, err := filepath.EvalSymlinks(modDir); err == nil {
			resolved = r
		}
		rel, err := filepath.Rel(dir, resolved)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(filepath.Clean(rel))
		switch {
		case rel == ".":
			patterns = append(patterns, "./...")
		case strings.HasPrefix(rel, "../") || rel == "..":
			patterns = append(patterns, rel+"/...")
		default:
			patterns = append(patterns, "./"+rel+"/...")
		}
	}
	slices.Sort(patterns)
	return slices.Compact(patterns)
}

func annotateDiscoverError(ctx context.Context, dir string, patterns []string, env goEnvironment, err error) error {
	if err == nil {
		return nil
	}
	if annotated := annotateWorkspaceDiscoverError(ctx, dir, env, err); annotated != err {
		return annotated
	}
	if hint := absolutePatternDirHint(patterns, err); hint != "" {
		return fmt.Errorf("%w\n%s", err, hint)
	}
	return err
}

func absolutePatternDirHint(patterns []string, err error) string {
	if len(patterns) != 1 || err == nil {
		return ""
	}
	pattern := patterns[0]
	if !filepath.IsAbs(pattern) {
		return ""
	}
	msg := err.Error()
	if !strings.Contains(msg, "outside main module") &&
		!strings.Contains(msg, "does not contain main module") &&
		!strings.Contains(msg, "no Go packages match") &&
		!strings.Contains(msg, "cannot find package") &&
		!strings.Contains(msg, "malformed module path") &&
		!strings.Contains(msg, "is not in std") &&
		!strings.Contains(msg, "outside the main module") {
		return ""
	}
	recursive := false
	candidate := pattern
	if trimmed, ok := strings.CutSuffix(pattern, string(filepath.Separator)+"..."); ok {
		candidate = trimmed
		recursive = true
	} else if trimmed, ok := strings.CutSuffix(pattern, "/..."); ok {
		candidate = trimmed
		recursive = true
	}
	if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
		pkgPattern := "."
		if recursive {
			pkgPattern = "./..."
		}
		return fmt.Sprintf("hint: package patterns are resolved relative to --dir; did you mean --dir %s %s?", shellSingleQuote(candidate), pkgPattern)
	}
	return ""
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func annotateWorkspaceDiscoverError(ctx context.Context, dir string, env goEnvironment, err error) error {
	if err == nil || !filepath.IsAbs(env.GOWORK) || !strings.Contains(err.Error(), "go.work") {
		return err
	}
	patterns := workspaceModulePatterns(ctx, dir)
	if len(patterns) == 0 {
		return err
	}
	return fmt.Errorf("%w\nhint: in this go.work workspace, omit package patterns or pass: %s", err, strings.Join(patterns, " "))
}

func countRunEvents(inventory map[string][]string) int {
	count := 0
	for _, events := range inventory {
		for _, event := range events {
			if strings.HasPrefix(event, "run:") {
				count++
			}
		}
	}
	return count
}

func (s *session) collectWorkspaceDirs() []string {
	var dirs []string
	for _, pkg := range slices.Concat(s.packages, s.testPackages) {
		if pkg.Dir != "" {
			dir := pkg.Dir
			if resolved, err := filepath.EvalSymlinks(dir); err == nil {
				dir = resolved
			}
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

func checkpointReportMeta(report *Report) map[string]string {
	if report == nil {
		return nil
	}
	// complete tells a run that finished from an interrupted one that still
	// recorded how far it got; --report-only treats committed generations
	// without it (older versions) as incomplete.
	out := map[string]string{"complete": strconv.FormatBool(!report.Interrupted)}
	if report.WeakenedChecks != nil {
		if raw, err := json.Marshal(report.WeakenedChecks); err == nil {
			out["weakened_checks"] = string(raw)
		}
	}
	if report.UnsupportedGo != nil {
		// Generation metadata is size-limited, so the package list is left out;
		// the message names the first packages.
		if raw, err := json.Marshal(UnsupportedGoVersion{Message: report.UnsupportedGo.Message, Sites: report.UnsupportedGo.Sites}); err == nil && len(raw) < 2048 {
			out["unsupported_go_version"] = string(raw)
		}
	}
	if report.Sites > 0 {
		out["sites"] = strconv.Itoa(report.Sites)
	}
	if report.Unreached > 0 {
		out["unreached"] = strconv.Itoa(report.Unreached)
	}
	if report.Incomplete > 0 {
		out["incomplete"] = strconv.Itoa(report.Incomplete)
	}
	if report.Unevaluated > 0 {
		out["unevaluated"] = strconv.Itoa(report.Unevaluated)
	}
	return out
}

func (s *session) publishFinalCheckpoint(report *Report) error {
	if s.journal == nil {
		return nil
	}
	items := make([]struct {
		Key    string
		Result checkpointFinding
	}, 0, len(report.Findings)+len(s.hiddenFindings))
	for i, f := range slices.Concat(report.Findings, s.hiddenFindings) {
		// Readers keep the first record of each key, so two findings that
		// share an ID (or have none) need distinct keys.
		items = append(items, struct {
			Key    string
			Result checkpointFinding
		}{Key: fmt.Sprintf("%d:%s", i, f.ID), Result: s.snapshot(f)})
	}
	return s.journal.PublishFinalWithMeta(items, checkpointReportMeta(report))
}

// markInterrupted records the counts of a partial report for --report-only. The
// verdicts are in the journal already. A run that is killed before it gets here
// leaves no counts, which --report-only shows as at least one incomplete candidate.
// A run that stops before its first verdict leaves the report of an earlier run in
// place instead of replacing it with an empty one.
func (s *session) markInterrupted(report *Report) {
	if s.journal == nil || s.journal.OnlyEarlierRuns() {
		return
	}
	var err error
	if len(s.auditCorrections) > 0 {
		// Invalidated cache records can no longer reconstruct this report.
		err = s.publishFinalCheckpoint(report)
	} else {
		err = s.journal.MarkGenerationWithMeta(checkpointReportMeta(report))
	}
	if err != nil && s.cfg.Warn != nil {
		fmt.Fprintf(s.cfg.Warn, "warning: could not save the number of unevaluated candidates to checkpoint %s: %v\n", s.cfg.Checkpoint, err)
	}
}

func (s *session) isProvisionalUnchanged(f Finding) bool {
	return s.weakenedActive && !s.findingInScope(s.productionScope, f) && isGapStatus(f.Status)
}

func (s *session) storeCachedFinding(f Finding, site *target.Site, reached []*consumer, result Finding, focus *focusedRun) error {
	if s.journal == nil {
		return nil
	}
	key := s.cachedEditKey(f, site, reached)
	// A narrowed confirmation settles the original parallel verdict.
	provisional, _ := s.journal.Get(provisionalKillKey(key))
	return s.storeCachedResult(f, site, reached, result, focus, provisional.Batched)
}

func (s *session) storeCachedResult(f Finding, site *target.Site, reached []*consumer, result Finding, focus *focusedRun, batched bool) error {
	key := s.cachedEditKey(f, site, reached)
	s.annotateFindingLikelyEquivalent(&result)
	entry := s.cachedSnapshot(result)
	entry.Batched = batched
	entry.Focus = focus.saved()
	return s.journal.Put(key, entry)
}

func (s *session) validateSnapshots() error {
	for _, pkg := range s.packages {
		for _, file := range pkg.Files {
			current, err := os.ReadFile(file.Path)
			if err != nil {
				return fmt.Errorf("read source snapshot %s: %w", file.Path, err)
			}
			if !bytes.Equal(file.Data, current) {
				return fmt.Errorf("target source changed during campaign: %s", file.Path)
			}
		}
	}
	return nil
}

func (s *session) isIgnored(f Finding) bool {
	lines := s.ignored[f.File]
	if len(lines) == 0 {
		return false
	}
	directive, ok := lines[f.Line]
	return ok && directive.MatchesFindingWithPkg(f.Rule, f.RuleCategory, f.Mutation, f.PkgQualifier, f.Column)
}

func (s *session) warnUnknownIgnoreRules() {
	if s.cfg.Warn == nil || len(s.ignored) == 0 {
		return
	}
	validRules := append(slices.Clone(knownRules), "unreached")
	type warnKey struct {
		file string
		line int
		spec string
	}
	seen := make(map[warnKey]bool)
	var keys []warnKey
	for file, lines := range s.ignored {
		for line, d := range lines {
			entries := d.Entries
			if len(entries) == 0 {
				entries = []target.IgnoreEntry{{CommentLine: d.CommentLine, All: d.All, Rules: d.Rules}}
			}
			for _, ent := range entries {
				reportLine := ent.CommentLine
				if reportLine <= 0 {
					reportLine = line
				}
				for spec := range ent.Rules {
					rule, _, _, ok := target.ParseIgnoreSelector(spec)
					if !ok || (rule != "" && !slices.Contains(validRules, rule)) {
						k := warnKey{file: file, line: reportLine, spec: spec}
						if !seen[k] {
							seen[k] = true
							keys = append(keys, k)
						}
					}
				}
			}
		}
	}
	slices.SortFunc(keys, func(a, b warnKey) int {
		if c := strings.Compare(a.file, b.file); c != 0 {
			return c
		}
		if a.line != b.line {
			return a.line - b.line
		}
		return strings.Compare(a.spec, b.spec)
	})
	for _, k := range keys {
		rule, _, _, ok := target.ParseIgnoreSelector(k.spec)
		if !ok {
			fmt.Fprintf(s.cfg.Warn, "warning: invalid tmt:ignore selector %q at %s:%d\n", k.spec, k.file, k.line)
			continue
		}
		if suggestion := closestString(rule, validRules); suggestion != "" {
			fmt.Fprintf(s.cfg.Warn, "warning: unknown rule %q in tmt:ignore[%s] at %s:%d; did you mean %q?\n", rule, k.spec, k.file, k.line, suggestion)
		} else {
			fmt.Fprintf(s.cfg.Warn, "warning: unknown rule %q in tmt:ignore[%s] at %s:%d\n", rule, k.spec, k.file, k.line)
		}
	}
}

func (s *session) collect(reverts map[string][]target.Replacement) []target.Replacement {
	var replacements []target.Replacement
	s.anchors = make(map[string][]sourceAnchor)
	s.sourceCandidates = nil // recollected when --since narrows the scope
	s.ignored = make(map[string]map[int]target.IgnoreDirective)
	s.autoSuppressed = make(map[ignoreLocation][]target.AutoSuppressedEdit)
	// Preallocate s.sources based on estimated candidate count, accounting for sharding
	// and rule exclusions to avoid repeated slice reallocations without over-reserving.
	estSources := 0
	for _, pkg := range s.packages {
		for _, file := range pkg.Files {
			if !s.isExcludedFile(s.rel(file.Path)) {
				estSources += len(file.Edits)
			}
		}
		estSources += len(reverts[pkg.Dir])
	}
	if estSources > 0 {
		if s.shard.total > 1 {
			total := int(s.shard.total)
			if total > 1 {
				estSources = (estSources + total - 1) / total
			}
		}
		if len(s.cfg.ExcludeRules)+len(s.cfg.Rules) > 0 {
			estSources = max(1, estSources/2)
		}
		s.sources = make([]sourceJob, 0, estSources)
	}
	for _, pkg := range s.packages {
		hasSites := false
		for _, file := range pkg.Files {
			rel := s.rel(file.Path)
			if s.isExcludedFile(rel) {
				s.excludedFileCount++
				continue
			}
			s.anchors[rel] = sourceAnchors(file.Data, file.Owners)
			if len(file.Ignored) != 0 {
				s.ignored[rel] = file.Ignored
			}
			for _, auto := range file.AutoSuppressed {
				loc := ignoreLocation{file: rel, line: auto.Line}
				s.autoSuppressed[loc] = append(s.autoSuppressed[loc], auto)
			}
			for i := range file.Edits {
				edit := &file.Edits[i]
				finding := Finding{File: rel, Line: edit.Line, Column: edit.Column,
					StartLine: edit.StartLine, EndLine: edit.EndLine,
					Expression: edit.Before, Mutation: edit.After, Rule: edit.Kind, RuleCategory: edit.Category,
					PkgQualifier: edit.PkgQualifier}
				s.identify(&finding)
				s.countSourceCandidate(pkg.Path, finding)
				if !s.enabled(finding) {
					continue
				}
				s.sources = append(s.sources, sourceJob{
					source: file.Data, edit: edit, finding: finding, pkgPath: pkg.Path,
				})
			}
			s.selectSites(file)
			if len(file.Sites) == 0 {
				continue
			}
			hasSites = true
			if s.sitePkgs == nil {
				s.sitePkgs, s.siteSources = make(map[int]string), make(map[string][]byte)
			}
			s.siteSources[file.Path] = file.Data
			for _, site := range file.Sites {
				site.ID = len(s.sites)
				s.sitePkgs[site.ID] = pkg.Path
				s.sites = append(s.sites, site)
			}
			replacements = append(replacements, target.Replacement{Path: file.Path, Data: target.Rewrite(file, pkg.Prefix)})
		}
		if hasSites {
			replacements = append(replacements, target.Runtime(pkg)...)
		}
		for _, entry := range reverts[pkg.Dir] {
			if !slices.Contains(pkg.Paths, entry.Path) {
				continue
			}
			rel := s.rel(entry.Path)
			if s.isExcludedFile(rel) {
				continue
			}
			_, ignoresLoaded := s.ignored[rel]
			_, anchored := s.anchors[rel]
			if !ignoresLoaded || !anchored {
				// Files without mutation sites are absent from pkg.Files, so
				// neither their ignore comments nor their identity anchors were
				// loaded. Without anchors the revert ID would fall back to the
				// raw line number and change whenever lines are inserted above.
				if data, err := os.ReadFile(entry.Path); err == nil {
					fset := token.NewFileSet()
					syntax, parseErr := parser.ParseFile(fset, entry.Path, data, parser.ParseComments|parser.SkipObjectResolution)
					if parseErr == nil && !ignoresLoaded {
						if ig := target.ParseIgnoreComments(fset, syntax, data); len(ig) != 0 {
							s.ignored[rel] = ig
						}
					}
					if !anchored {
						var owners []target.Declaration
						if parseErr == nil {
							owners = target.DeclarationOwners(fset, syntax, data)
						}
						s.anchors[rel] = sourceAnchors(data, owners)
					}
				}
			}
			mutation := entry.Description
			if mutation == "" {
				mutation = "restore previous Git hunk"
			}
			var detail string
			if entry.AddedOnly {
				if entry.Expression != "" {
					detail = "added-only hunk: " + entry.Expression
				} else {
					detail = "added-only hunk (removing added lines)"
				}
			} else if entry.Expression != "" {
				detail = "hunk snippet: " + entry.Expression
			}
			finding := Finding{File: rel, Line: entry.Line, Column: max(1, entry.Column),
				StartLine: entry.Line, EndLine: max(entry.Line, entry.EndLine),
				Rule: "revert", Mutation: mutation, Detail: detail}
			s.identify(&finding)
			s.countSourceCandidate(pkg.Path, finding)
			if s.enabled(finding) {
				s.sources = append(s.sources, sourceJob{replacement: entry, finding: finding, pkgPath: pkg.Path})
			}
		}
	}
	return replacements
}

type prepareOutcome struct {
	noFailfast         bool
	pkg                string
	status             string
	kind               string
	elapsed            time.Duration
	failedTests        []string
	failureLines       []string
	timedOutTests      []string
	panicLines         []string
	onlyInBaseline     []string
	onlyInInstrumented []string
	detail             string
	lineTruncated      bool
	err                error
}

func (s *session) prepare(ctx context.Context, base commandResult, instrTimeout time.Duration, report *Report) error {
	known := make(map[string]bool, len(s.testPackages))
	for i, pkg := range s.testPackages {
		known[pkg.Path] = true
		if base.packages[pkg.Path] == "skip" || len(base.inventory[pkg.Path]) == 0 {
			continue
		}
		consumer := consumer{
			pkg: pkg.Path, dir: s.testDirectory(pkg),
			binary: s.instrumentedBinary(i),
		}
		s.consumers = append(s.consumers, consumer)
	}
	for pkg, disposition := range base.packages {
		if disposition == "pass" && !known[pkg] {
			msg := fmt.Sprintf("ordinary baseline ran an undiscovered test package: %s", pkg)
			report.Evaluation = "baseline-failed"
			report.BaselineFailure = &BaselineFailure{
				Phase:   "instrumented",
				Kind:    "error",
				Message: msg,
			}
			s.applyKillGraceStats(report)
			report.Reconcile()
			return fmt.Errorf("%s", msg)
		}
	}
	s.buildTogether(ctx)
	observe := func(bin *consumer) prepareOutcome {
		if err := s.buildInstrumented(ctx, bin); err != nil {
			var be *testBuildError
			if errors.As(err, &be) {
				kind := "build-error"
				status := "build-error"
				switch {
				case be.kind == "cancelled":
					kind = "cancelled"
					status = "interrupted"
				case be.kind == "timeout":
					kind = "build-timeout"
					status = "build-timeout"
				}
				return prepareOutcome{
					pkg:     bin.pkg,
					status:  status,
					kind:    kind,
					elapsed: be.elapsed,
					detail:  be.detail,
					err:     err,
				}
			}
			kind := "error"
			status := "error"
			if ctx.Err() != nil {
				kind = "cancelled"
				status = "interrupted"
			}
			return prepareOutcome{
				pkg:    bin.pkg,
				status: status,
				kind:   kind,
				detail: err.Error(),
				err:    err,
			}
		}
		var trace string
		var traceErr error
		baseline := func(failfast bool) commandResult {
			return s.runWithInfraRetries(ctx, "instrumented baseline "+bin.pkg, func() commandResult {
				traceErr = nil
				if trace != "" {
					_ = os.Remove(trace)
					trace = ""
				}
				tpath, err := newTrace(s.scratch, len(s.sites))
				if err != nil {
					traceErr = err
					return commandResult{kind: "error", detail: err.Error()}
				}
				trace = tpath
				return s.runBinaryOptionsWithTimeout(ctx, bin, trace, "", s.cfg.TestRun, failfast, instrTimeout)
			})
		}
		run := baseline(true)
		noFailfast := run.kind == "failed" || run.kind == "passed" && !sameInventory(base.inventory[bin.pkg], run.events)
		if noFailfast && ctx.Err() == nil && traceErr == nil {
			run = baseline(false)
		}
		if trace != "" {
			defer os.Remove(trace)
		}
		if traceErr != nil {
			return prepareOutcome{
				pkg:     bin.pkg,
				status:  "error",
				kind:    "error",
				elapsed: run.elapsed,
				detail:  traceErr.Error(),
				err:     traceErr,
			}
		}
		if run.kind != "passed" {
			kind := run.kind
			status := "error"
			switch {
			case run.kind == "cancelled":
				kind = "cancelled"
				status = "interrupted"
			case run.kind == "timeout":
				kind = "timeout"
				status = "timed-out"
			case run.kind == "failed":
				kind = "failed"
				status = "failed"
			case run.kind == "build-error":
				kind = "build-error"
				status = "build-error"
			default:
				if kind == "" {
					kind = "error"
				}
			}
			var timedOutTests []string
			if status == "timed-out" || status == "interrupted" {
				timedOutTests = slices.Clone(run.inflight)
			}
			return prepareOutcome{
				pkg:           bin.pkg,
				status:        status,
				kind:          kind,
				elapsed:       run.elapsed,
				failedTests:   slices.Clone(run.failed),
				failureLines:  slices.Clone(run.pkgFailureLines[""]),
				timedOutTests: timedOutTests,
				panicLines:    slices.Clone(run.pkgPanicLines[""]),
				detail:        run.detail,
				err:           fmt.Errorf("instrumented baseline %s for %s", kind, bin.pkg),
			}
		}
		if !sameInventory(base.inventory[bin.pkg], run.events) {
			onlyBase, onlyInst := diffInventory(base.inventory[bin.pkg], run.events)
			return prepareOutcome{
				pkg:                bin.pkg,
				status:             "inventory-mismatch",
				kind:               "inventory-mismatch",
				elapsed:            run.elapsed,
				onlyInBaseline:     onlyBase,
				onlyInInstrumented: onlyInst,
				detail:             run.detail,
				lineTruncated:      run.moreDiagnostics,
				err:                fmt.Errorf("instrumented baseline ran different test cases in %s", bin.pkg),
			}
		}
		data, err := readTrace(trace, len(s.sites))
		if err != nil {
			return prepareOutcome{
				pkg:     bin.pkg,
				status:  "error",
				kind:    "error",
				elapsed: run.elapsed,
				detail:  err.Error(),
				err:     err,
			}
		}
		bin.tests = run.events
		bin.seen = make(map[int]analysis.Summary)
		for i := range s.sites {
			obs := summary(data, i)
			if obs.Flags != 0 {
				bin.seen[i] = obs
			}
		}
		return prepareOutcome{
			noFailfast: noFailfast,
			pkg:        bin.pkg,
			status:     "passed",
			kind:       "passed",
			elapsed:    run.elapsed,
		}
	}
	outcomes := parallel(ctx, s.cfg.Jobs, len(s.consumers), func(i int) prepareOutcome {
		bin := &s.consumers[i]
		return s.observeBaseline(ctx, bin, func() prepareOutcome { return observe(bin) })
	})
	ctxErr := ctx.Err()
	hasFailure := ctxErr != nil
	for i := range outcomes {
		if outcomes[i].pkg == "" && i < len(s.consumers) {
			outcomes[i].pkg = s.consumers[i].pkg
			outcomes[i].status = "interrupted"
			outcomes[i].kind = "cancelled"
		}
		if outcomes[i].err != nil {
			hasFailure = true
		}
	}
	if hasFailure {
		bf, msg := s.buildInstrumentedBaselineFailure(outcomes, instrTimeout, ctxErr)
		report.Evaluation = "baseline-failed"
		report.BaselineFailure = bf
		s.applyKillGraceStats(report)
		report.Reconcile()
		if ctxErr != nil {
			return fmt.Errorf("%s: %w", msg, ctxErr)
		}
		return fmt.Errorf("%s", msg)
	}
	s.noFailfastPkgs = make(map[string]bool)
	for _, outcome := range outcomes {
		if outcome.noFailfast {
			s.noFailfastPkgs[outcome.pkg] = true
		}
	}
	report.Builds = len(s.consumers)
	return nil
}

func sameInventory(first, second []string) bool {
	a, b := slices.Clone(first), slices.Clone(second)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func diffInventory(baseline, instrumented []string) (onlyInBaseline, onlyInInstrumented []string) {
	baseCounts := make(map[string]int, len(baseline))
	for _, ev := range baseline {
		baseCounts[ev]++
	}
	instCounts := make(map[string]int, len(instrumented))
	for _, ev := range instrumented {
		instCounts[ev]++
	}
	for ev, bc := range baseCounts {
		ic := instCounts[ev]
		if bc > ic {
			if ic == 0 {
				onlyInBaseline = append(onlyInBaseline, ev)
			} else {
				onlyInBaseline = append(onlyInBaseline, fmt.Sprintf("%s (baseline %d vs instrumented %d)", ev, bc, ic))
			}
		}
	}
	for ev, ic := range instCounts {
		bc := baseCounts[ev]
		if ic > bc {
			if bc == 0 {
				onlyInInstrumented = append(onlyInInstrumented, ev)
			} else {
				onlyInInstrumented = append(onlyInInstrumented, fmt.Sprintf("%s (instrumented %d vs baseline %d)", ev, ic, bc))
			}
		}
	}
	slices.Sort(onlyInBaseline)
	slices.Sort(onlyInInstrumented)
	return onlyInBaseline, onlyInInstrumented
}

type runSpecificTokenPart struct {
	text        string
	kind        string
	placeholder string
}

var (
	reRunSpecificUUID      = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	reRunSpecificTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T_ ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	reRunSpecificHex       = regexp.MustCompile(`(?i)[0-9a-f]{8,}`)
	reRunSpecificPort      = regexp.MustCompile(`:(\d{4,5})`)
	reRunSpecificLongNum   = regexp.MustCompile(`\d{6,}`)
)

func isHexASCII(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isDigitASCII(b byte) bool {
	return b >= '0' && b <= '9'
}

func isRunSpecificHexCandidate(s string) bool {
	hasLetter := false
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			hasLetter = true
		}
	}
	// Purely decimal strings are handled as numbers; require at least one hex letter
	// and either a digit mix or >=16 hex chars to avoid matching English words.
	return hasLetter && (hasDigit || len(s) >= 16)
}

func tokenizeRunSpecificTestName(name string) ([]runSpecificTokenPart, string) {
	type span struct {
		start       int
		end         int
		kind        string
		placeholder string
	}
	var spans []span
	used := make([]bool, len(name))
	mark := func(start, end int, kind, placeholder string) {
		for i := start; i < end; i++ {
			if used[i] {
				return
			}
		}
		for i := start; i < end; i++ {
			used[i] = true
		}
		spans = append(spans, span{start: start, end: end, kind: kind, placeholder: placeholder})
	}

	// 1. UUID (avoid matching inside a longer hex sequence).
	for _, m := range reRunSpecificUUID.FindAllStringIndex(name, -1) {
		if (m[0] > 0 && isHexASCII(name[m[0]-1])) || (m[1] < len(name) && isHexASCII(name[m[1]])) {
			continue
		}
		mark(m[0], m[1], "UUID", "<UUID>")
	}
	// 2. ISO-8601 / RFC3339-like timestamps.
	for _, m := range reRunSpecificTimestamp.FindAllStringIndex(name, -1) {
		if (m[0] > 0 && isDigitASCII(name[m[0]-1])) || (m[1] < len(name) && isDigitASCII(name[m[1]])) {
			continue
		}
		mark(m[0], m[1], "timestamp", "<TIMESTAMP>")
	}
	// 3. Hex IDs / hashes.
	for _, m := range reRunSpecificHex.FindAllStringIndex(name, -1) {
		if (m[0] > 0 && isHexASCII(name[m[0]-1])) || (m[1] < len(name) && isHexASCII(name[m[1]])) {
			continue
		}
		if !isRunSpecificHexCandidate(name[m[0]:m[1]]) {
			continue
		}
		mark(m[0], m[1], "hex ID", "<HEX>")
	}
	// 4. Ephemeral ports (e.g. :54321) and 6+ digit numbers (Unix timestamps, random numeric suffixes).
	for _, m := range reRunSpecificPort.FindAllStringSubmatchIndex(name, -1) {
		numStart, numEnd := m[2], m[3]
		if numEnd < len(name) && isDigitASCII(name[numEnd]) {
			continue
		}
		mark(numStart, numEnd, "number", "<NUM>")
	}
	for _, m := range reRunSpecificLongNum.FindAllStringIndex(name, -1) {
		if (m[0] > 0 && isDigitASCII(name[m[0]-1])) || (m[1] < len(name) && isDigitASCII(name[m[1]])) {
			continue
		}
		mark(m[0], m[1], "number", "<NUM>")
	}

	if len(spans) == 0 {
		return []runSpecificTokenPart{{text: name}}, ""
	}
	slices.SortFunc(spans, func(a, b span) int {
		return a.start - b.start
	})
	var parts []runSpecificTokenPart
	var key strings.Builder
	pos := 0
	for _, sp := range spans {
		if sp.start > pos {
			lit := name[pos:sp.start]
			parts = append(parts, runSpecificTokenPart{text: lit})
			key.WriteByte('L')
			key.WriteString(strconv.Itoa(len(lit)))
			key.WriteByte(':')
			key.WriteString(lit)
			key.WriteByte(0)
		}
		parts = append(parts, runSpecificTokenPart{
			text:        name[sp.start:sp.end],
			kind:        sp.kind,
			placeholder: sp.placeholder,
		})
		key.WriteByte('T')
		key.WriteString(sp.kind)
		key.WriteByte(0)
		pos = sp.end
	}
	if pos < len(name) {
		lit := name[pos:]
		parts = append(parts, runSpecificTokenPart{text: lit})
		key.WriteByte('L')
		key.WriteString(strconv.Itoa(len(lit)))
		key.WriteByte(':')
		key.WriteString(lit)
		key.WriteByte(0)
	}
	return parts, key.String()
}

func parseInventoryDiffEntry(entry string) (action, name string, ok bool) {
	if strings.Contains(entry, " (baseline ") || strings.Contains(entry, " (instrumented ") {
		return "", "", false
	}
	action, name, found := strings.Cut(entry, ":")
	if !found || action == "" || name == "" {
		return "", "", false
	}
	return action, name, true
}

func detectRunSpecificTestNameMismatch(onlyInBaseline, onlyInInstrumented []string) string {
	if len(onlyInBaseline) == 0 || len(onlyInInstrumented) == 0 {
		return ""
	}
	baseFirstByKey := make(map[string][]runSpecificTokenPart)
	for _, entry := range onlyInBaseline {
		action, name, ok := parseInventoryDiffEntry(entry)
		if !ok {
			continue
		}
		parts, structKey := tokenizeRunSpecificTestName(name)
		if structKey == "" {
			continue
		}
		key := action + "\x00" + structKey
		if _, exists := baseFirstByKey[key]; !exists {
			baseFirstByKey[key] = parts
		}
	}
	if len(baseFirstByKey) == 0 {
		return ""
	}

	kindSet := make(map[string]bool)
	exampleTemplate := ""
	for _, entry := range onlyInInstrumented {
		action, name, ok := parseInventoryDiffEntry(entry)
		if !ok {
			continue
		}
		instParts, structKey := tokenizeRunSpecificTestName(name)
		if structKey == "" {
			continue
		}
		key := action + "\x00" + structKey
		baseParts, exists := baseFirstByKey[key]
		if !exists || len(baseParts) != len(instParts) {
			continue
		}
		var tmpl strings.Builder
		matchedDiff := false
		for i := range instParts {
			bp, ip := baseParts[i], instParts[i]
			if bp.kind != ip.kind {
				matchedDiff = false
				break
			}
			if bp.kind == "" {
				if bp.text != ip.text {
					matchedDiff = false
					break
				}
				tmpl.WriteString(bp.text)
				continue
			}
			if bp.text != ip.text {
				kindSet[bp.kind] = true
				tmpl.WriteString(bp.placeholder)
				matchedDiff = true
			} else {
				tmpl.WriteString(bp.text)
			}
		}
		if matchedDiff && exampleTemplate == "" {
			exampleTemplate = tmpl.String()
		}
	}
	if len(kindSet) == 0 {
		return ""
	}
	kindOrder := []string{"UUID", "timestamp", "hex ID", "number"}
	var kinds []string
	for _, k := range kindOrder {
		if kindSet[k] {
			kinds = append(kinds, k)
		}
	}
	runes := []rune(exampleTemplate)
	if len(runes) > 160 {
		exampleTemplate = "..." + string(runes[len(runes)-157:])
	}
	return fmt.Sprintf("subtest names appear to contain run-specific values (%s); use stable names for t.Run (e.g. %s)",
		strings.Join(kinds, ", "), exampleTemplate)
}

func conciseDetailLines(detail string, maxLines int) []string {
	if detail == "" || maxLines <= 0 {
		return nil
	}
	var excerpt []string
	for _, line := range strings.Split(detail, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		excerpt = append(excerpt, trimmed)
		if len(excerpt) >= maxLines {
			break
		}
	}
	return excerpt
}

func (s *session) buildInstrumentedBaselineFailure(outcomes []prepareOutcome, limit time.Duration, ctxErr error) (*BaselineFailure, string) {
	kindRank := func(k string) int {
		switch k {
		case "timeout":
			return 0
		case "build-timeout":
			return 1
		case "inventory-mismatch":
			return 2
		case "failed":
			return 3
		case "build-error":
			return 4
		case "error":
			return 5
		case "cancelled":
			return 6
		default:
			return 7
		}
	}
	primaryKind := ""
	for _, o := range outcomes {
		if o.kind == "" || o.kind == "passed" {
			continue
		}
		if primaryKind == "" || kindRank(o.kind) < kindRank(primaryKind) {
			primaryKind = o.kind
		}
	}
	if primaryKind == "" {
		if ctxErr != nil {
			primaryKind = "cancelled"
		} else {
			primaryKind = "error"
		}
	}

	var header string
	switch primaryKind {
	case "timeout":
		header = fmt.Sprintf("instrumented baseline timeout (per-package limit %s; raise with --baseline-timeout or --timeout)", limit)
	case "build-timeout":
		header = fmt.Sprintf("instrumented baseline build timeout (build limit %s; raise with --build-timeout)", s.cfg.BuildTimeout)
	case "inventory-mismatch":
		header = fmt.Sprintf("instrumented baseline ran different test cases (per-package limit %s)", limit)
	case "cancelled":
		header = "instrumented baseline cancelled"
	default:
		header = fmt.Sprintf("instrumented baseline %s", primaryKind)
	}

	statusRank := func(st string) int {
		switch st {
		case "timed-out":
			return 0
		case "build-timeout":
			return 1
		case "inventory-mismatch":
			return 2
		case "failed":
			return 3
		case "build-error":
			return 4
		case "error":
			return 5
		case "interrupted":
			return 6
		case "passed":
			return 7
		default:
			return 8
		}
	}
	sorted := slices.Clone(outcomes)
	slices.SortFunc(sorted, func(a, b prepareOutcome) int {
		if ra, rb := statusRank(a.status), statusRank(b.status); ra != rb {
			return ra - rb
		}
		if a.elapsed != b.elapsed {
			if a.elapsed > b.elapsed {
				return -1
			}
			return 1
		}
		return strings.Compare(a.pkg, b.pkg)
	})

	pkgStatuses := make([]BaselinePackageStatus, 0, len(sorted))
	for _, o := range sorted {
		var elapsedSec float64
		if o.elapsed > 0 {
			elapsedSec = float64(o.elapsed.Round(10*time.Millisecond)) / float64(time.Second)
		}
		var detailSummary string
		if o.status == "build-error" || o.status == "build-timeout" || o.status == "error" {
			if lines := conciseDetailLines(o.detail, 5); len(lines) > 0 {
				detailSummary = strings.Join(lines, "\n")
			}
		}
		var hint string
		if o.status == "inventory-mismatch" {
			hint = detectRunSpecificTestNameMismatch(o.onlyInBaseline, o.onlyInInstrumented)
		}
		pkgStatuses = append(pkgStatuses, BaselinePackageStatus{
			Package:            o.pkg,
			Status:             o.status,
			ElapsedSec:         elapsedSec,
			Detail:             detailSummary,
			Hint:               hint,
			FailedTests:        slices.Clone(o.failedTests),
			FailureLines:       slices.Clone(o.failureLines),
			TimedOutTests:      slices.Clone(o.timedOutTests),
			PanicLines:         slices.Clone(o.panicLines),
			OnlyInBaseline:     slices.Clone(o.onlyInBaseline),
			OnlyInInstrumented: slices.Clone(o.onlyInInstrumented),
		})
	}

	bf := &BaselineFailure{
		Phase:    "instrumented",
		Kind:     primaryKind,
		Message:  header,
		Packages: pkgStatuses,
	}

	var sb strings.Builder
	sb.WriteString(header)
	hasRawDetail := false
	if len(sorted) > 0 {
		sb.WriteString("\ninstrumented baseline packages:")
		for i, o := range sorted {
			ps := pkgStatuses[i]
			sb.WriteString("\n  ")
			sb.WriteString(ps.Package)
			sb.WriteString(": ")
			switch {
			case ps.ElapsedSec > 0:
				fmt.Fprintf(&sb, "%.2fs (%s", ps.ElapsedSec, ps.Status)
			case ps.Status == "timed-out":
				fmt.Fprintf(&sb, ">%s (timed out", limit)
			case ps.Status == "build-timeout":
				fmt.Fprintf(&sb, ">%s (build timed out", s.cfg.BuildTimeout)
			default:
				fmt.Fprintf(&sb, "(%s", ps.Status)
			}
			if len(ps.TimedOutTests) > 0 {
				fmt.Fprintf(&sb, "; running: %s", summarizeList(ps.TimedOutTests, 5))
			}
			if len(ps.FailedTests) > 0 {
				fmt.Fprintf(&sb, "; failed: %s", summarizeList(ps.FailedTests, 5))
			}
			sb.WriteString(")")
			if len(ps.OnlyInBaseline) > 0 {
				fmt.Fprintf(&sb, "\n    only in ordinary baseline (%d): %s", len(ps.OnlyInBaseline), summarizeList(ps.OnlyInBaseline, 5))
			}
			if len(ps.OnlyInInstrumented) > 0 {
				fmt.Fprintf(&sb, "\n    only in instrumented baseline (%d): %s", len(ps.OnlyInInstrumented), summarizeList(ps.OnlyInInstrumented, 5))
			}
			if ps.Hint != "" {
				fmt.Fprintf(&sb, "\n    hint: %s", ps.Hint)
			}
			if o.lineTruncated {
				sb.WriteString("\n    note: test output contained line(s) > 64 KiB that were truncated; this may have dropped test events")
			}
			for _, line := range ps.PanicLines {
				sb.WriteString("\n    ")
				sb.WriteString(line)
			}
			if (ps.Status == "build-error" || ps.Status == "build-timeout" || ps.Status == "error") && ps.Detail != "" && !s.cfg.Verbose {
				for _, line := range strings.Split(ps.Detail, "\n") {
					sb.WriteString("\n    ")
					sb.WriteString(line)
				}
			}
			if o.err != nil && o.detail != "" {
				hasRawDetail = true
			}
		}
	}
	if hasRawDetail {
		if s.cfg.Verbose {
			for _, o := range sorted {
				if o.err != nil && o.detail != "" {
					fmt.Fprintf(&sb, "\n--- %s ---\n%s", o.pkg, o.detail)
				}
			}
		} else {
			sb.WriteString("\n(re-run with --verbose for up to last 64 KiB of raw test output)")
		}
	}
	return bf, sb.String()
}

func (s *session) build(ctx context.Context, overlay string, bin *consumer, jobs int) error {
	return s.buildTest(ctx, overlay, bin, jobs, false)
}

func (s *session) buildTest(ctx context.Context, overlay string, bin *consumer, jobs int, skipVet bool) error {
	hasBinary, err := s.buildTestOptional(ctx, overlay, bin, jobs, skipVet)
	if err != nil {
		return err
	}
	if !hasBinary {
		return fmt.Errorf("missing test binary for %s", bin.pkg)
	}
	return nil
}

type testBuildError struct {
	kind             string
	pkg              string
	elapsed          time.Duration
	detail           string
	exitCode         int
	signalKilled     bool
	deadlineExceeded bool
	testTimedOut     bool
}

func (e *testBuildError) Error() string {
	return fmt.Sprintf("test build %s for %s:\n%s", e.kind, e.pkg, e.detail)
}

func (s *session) buildTestOptional(ctx context.Context, overlay string, bin *consumer, jobs int, skipVet bool) (bool, error) {
	args := []string{"test", "-c", "-o", bin.binary, "-overlay=" + overlay, "-p=" + strconv.Itoa(jobs)}
	if skipVet {
		args = append(args, "-vet=off")
	}
	args = append(args, s.buildFlags()...)
	args = append(args, bin.pkg)
	build := runCommandGrace(ctx, s.cfg.BuildTimeout, s.killGrace(), s.cfg.Dir, s.workerEnv(), "go", args...)
	if build.kind != "passed" {
		return false, &testBuildError{
			kind:             build.kind,
			pkg:              bin.pkg,
			elapsed:          build.elapsed,
			detail:           build.detail,
			exitCode:         build.exitCode,
			signalKilled:     build.signalKilled,
			deadlineExceeded: build.deadlineExceeded,
			testTimedOut:     build.testTimedOut,
		}
	}
	if _, err := os.Stat(bin.binary); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("missing test binary for %s: %w", bin.pkg, err)
	}
	return true, nil
}

func (s *session) runBinary(ctx context.Context, bin *consumer, trace, mutation, test string) commandResult {
	if test == "" {
		return s.runBinaryPattern(ctx, bin, trace, mutation, s.cfg.TestRun)
	}
	// A named test is one this tool generated, which --skip-test must not match.
	unfiltered := *s
	unfiltered.cfg.SkipTest = ""
	return unfiltered.runBinaryPattern(ctx, bin, trace, mutation, exactTestPattern(test))
}

func (s *session) runBinaryPattern(ctx context.Context, bin *consumer, trace, mutation, pattern string) commandResult {
	return s.runBinaryOptions(ctx, bin, trace, mutation, pattern, mutation != "")
}

func (s *session) runBinaryOptions(ctx context.Context, bin *consumer, trace, mutation, pattern string, failfast bool) commandResult {
	return s.runBinaryOptionsWithTimeout(ctx, bin, trace, mutation, pattern, failfast, s.cfg.Timeout)
}

func (s *session) runBinaryOptionsWithTimeout(ctx context.Context, bin *consumer, trace, mutation, pattern string, failfast bool, timeout time.Duration) commandResult {
	args := []string{"-test.v=test2json", "-test.timeout=" + timeout.String()}
	if failfast && s.useFailfast(bin.pkg) {
		args = append(args, "-test.failfast")
	}
	if pattern != "" {
		args = append(args, "-test.run="+pattern)
	}
	if s.cfg.SkipTest != "" {
		args = append(args, "-test.skip="+s.cfg.SkipTest)
	}
	run := runCommandWatched(ctx, timeout+2*time.Second, s.killGrace(), s.cfg.Network == "none", s.newHangWatch(bin.pkg), bin.dir, s.testMemoryEnv(binaryEnv(s.env, trace, mutation)), bin.binary, args...)
	if failfast && (mutation != "" || trace == "") {
		s.attributeInitPanic(&run)
	}
	return s.recordTestResult(run)
}

func (s *session) killGrace() time.Duration {
	if s.cfg.KillGraceExplicit || s.cfg.KillGrace > 0 {
		return s.cfg.KillGrace
	}
	return defaultKillGrace
}

func isInfraFailure(r commandResult) bool {
	if r.crashed {
		return false
	}
	if r.preTestFailed && (r.kind == "error" || r.kind == "timeout") {
		return true
	}
	return (r.kind == "error" || r.kind == "timeout") && len(r.tests) == 0 && countRunEvents(r.inventory) == 0
}

func (s *session) runWithInfraRetries(ctx context.Context, label string, run func() commandResult) commandResult {
	res := run()
	for attempt := 1; attempt <= s.cfg.InfraRetries && isInfraFailure(res) && ctx.Err() == nil; attempt++ {
		if s.cfg.Warn != nil {
			fmt.Fprintf(s.cfg.Warn, "warning: %s failed before any test ran (%s); retrying (%d/%d)\n", label, res.kind, attempt, s.cfg.InfraRetries)
		}
		timer := time.NewTimer(time.Duration(attempt) * 250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return res
		case <-timer.C:
		}
		res = run()
	}
	return res
}

type untestedPackage struct {
	file    string
	count   int
	hasPath bool // keyed by import path rather than a directory fallback
}

func (s *session) countSourceCandidate(pkgPath string, f Finding) {
	if !s.ruleEnabled(f) || s.cfg.broad() {
		return // The default profile reports the code of a package without tests as unreached.
	}
	pkg := pkgPath
	if pkg == "" {
		pkg = filepath.Dir(f.File)
	}
	if s.sourceCandidates == nil {
		s.sourceCandidates = make(map[string]*untestedPackage)
	}
	info, ok := s.sourceCandidates[pkg]
	if !ok {
		info = &untestedPackage{file: f.File, hasPath: pkgPath != ""}
		s.sourceCandidates[pkg] = info
	}
	info.count++
}

// appendUntestedPackageFindings reports one "untested" finding per package
// whose source candidates no test package exercises. The package set and
// counts are computed before the --shard partition and each finding is kept
// only by the shard owning its ID, so merged shard reports list it once.
func (s *session) appendUntestedPackageFindings(report *Report, untested func(pkg string, info *untestedPackage) bool) {
	order := make([]string, 0, len(s.sourceCandidates))
	for pkg := range s.sourceCandidates {
		order = append(order, pkg)
	}
	slices.Sort(order)
	for _, pkg := range order {
		info := s.sourceCandidates[pkg]
		if !untested(pkg, info) {
			continue
		}
		f := Finding{
			Status:   "untested",
			File:     info.file,
			Line:     1,
			Column:   1,
			Packages: []string{pkg},
			Detail:   fmt.Sprintf("0 tests ran for %d mutation candidate(s); pass --test-package <PKG> or --test-package importers", info.count),
		}
		s.identify(&f)
		if !s.inShard(f) || s.isIgnored(f) {
			continue
		}
		report.add(f, s.cfg.KilledFindings)
	}
}

func collectDirtyIgnorePaths(cfg Config, env goEnvironment) []string {
	cwdPaths := append([]string{cfg.Checkpoint}, cfg.ExcludeCheckpointPaths...)
	dirPaths := []string{
		env.GOCACHE,
		env.GOTMPDIR,
		env.GOMODCACHE,
		os.Getenv("GOCACHE"),
		os.Getenv("GOTMPDIR"),
		os.Getenv("GOMODCACHE"),
	}
	var out []string
	seen := make(map[string]bool)
	addPath := func(p, baseDir string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		if !filepath.IsAbs(p) && baseDir != "" {
			p = filepath.Join(baseDir, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
			abs = resolved
		} else if resolvedParent, evalErr := filepath.EvalSymlinks(filepath.Dir(abs)); evalErr == nil {
			abs = filepath.Join(resolvedParent, filepath.Base(abs))
		}
		abs = filepath.Clean(abs)
		if !seen[abs] {
			seen[abs] = true
			out = append(out, abs)
		}
	}
	for _, p := range cwdPaths {
		addPath(p, "")
	}
	for _, p := range dirPaths {
		addPath(p, cfg.Dir)
	}
	return out
}

func isIgnoredDirtyPath(full string, ignorePaths []string) bool {
	cleanFull := filepath.Clean(full)
	for _, ig := range ignorePaths {
		if ig == "" {
			continue
		}
		if cleanFull == ig {
			return true
		}
		if rel, err := filepath.Rel(ig, cleanFull); err == nil && filepath.IsLocal(rel) && rel != "." {
			return true
		}
	}
	return false
}

func gitStatusSnapshot(ctx context.Context, dir string, ignorePaths []string) map[string][32]byte {
	rootCmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	rootCmd.Env = cleanEnv()
	rootOut, err := rootCmd.Output()
	if err != nil {
		return nil
	}
	repoRoot := strings.TrimSpace(string(rootOut))
	if resolved, evalErr := filepath.EvalSymlinks(repoRoot); evalErr == nil {
		repoRoot = resolved
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "status", "--porcelain=v1", "-z", "-uall")
	cmd.Env = cleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	snap := make(map[string][32]byte)
	records := bytes.Split(out, []byte{0})
	for i := 0; i < len(records); i++ {
		rec := string(records[i])
		if len(rec) <= 3 {
			continue
		}
		status := rec[:2]
		rel := rec[3:]
		// In -z mode, rename/copy entries are followed by a second NUL-terminated original path.
		if strings.ContainsAny(status, "RC") && i+1 < len(records) {
			i++
		}
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if isIgnoredDirtyPath(full, ignorePaths) {
			continue
		}
		var digest [32]byte
		if sum, hashErr := hashFileStreaming(full); hashErr == nil {
			digest = sum
		}
		snap[rel] = digest
	}
	return snap
}

func hashFileStreaming(path string) ([32]byte, error) {
	var zero [32]byte
	linfo, err := os.Lstat(path)
	if err != nil || !linfo.Mode().IsRegular() {
		return zero, fmt.Errorf("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return zero, fmt.Errorf("not a regular file")
	}
	h := sha256.New()
	buf := make([]byte, 32*1024)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return zero, err
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

func warnDirtyWorkingTree(ctx context.Context, dir string, before map[string][32]byte, ignorePaths []string, warn io.Writer) {
	if before == nil || warn == nil {
		return
	}
	after := gitStatusSnapshot(ctx, dir, ignorePaths)
	if after == nil {
		return
	}
	var changed []string
	for rel, afterHash := range after {
		beforeHash, existed := before[rel]
		if !existed || beforeHash != afterHash {
			changed = append(changed, rel)
		}
	}
	if len(changed) == 0 {
		return
	}
	slices.Sort(changed)
	display := changed
	extra := 0
	if len(display) > 5 {
		extra = len(display) - 5
		display = display[:5]
	}
	if extra > 0 {
		fmt.Fprintf(warn, "warning: tests (or another process) created or modified %d working-tree file(s) during campaign: %s (+%d more)\n",
			len(changed), strings.Join(display, ", "), extra)
	} else {
		fmt.Fprintf(warn, "warning: tests (or another process) created or modified %d working-tree file(s) during campaign: %s\n",
			len(changed), strings.Join(display, ", "))
	}
}

func (s *session) goTestBaselineWithCover(ctx context.Context, coverProfile string, coverPkgs []string, patterns ...string) commandResult {
	args := []string{"test", "-json", "-count=1", "-timeout=" + s.cfg.Timeout.String(), "-p=" + strconv.Itoa(s.cfg.Jobs),
		"-coverpkg=" + strings.Join(coverPkgs, ","), "-coverprofile=" + coverProfile}
	args = append(args, s.testFilterFlags()...)
	args = append(args, s.buildFlags()...)
	args = append(args, patterns...)
	return s.recordTestResult(runCommandIsolated(ctx, s.cfg.BuildTimeout, s.killGrace(), s.cfg.Network == "none", s.cfg.Dir, s.testMemoryEnv(testEnv()), "go", args...))
}

// testFilterFlags returns the go test flags for --test and --skip-test.
func (s *session) testFilterFlags() []string {
	var flags []string
	if s.cfg.TestRun != "" {
		flags = append(flags, "-run="+s.cfg.TestRun)
	}
	if s.cfg.SkipTest != "" {
		flags = append(flags, "-skip="+s.cfg.SkipTest)
	}
	return flags
}

func (s *session) buildFlags() []string {
	var flags []string
	if s.cfg.Tags != "" {
		flags = append(flags, "-tags="+s.cfg.Tags)
	}
	return flags
}

func (s *session) goTest(ctx context.Context, overlay string, patterns ...string) commandResult {
	return s.goTestMode(ctx, overlay, false, patterns...)
}

func (s *session) goTestMutant(ctx context.Context, overlay string, patterns ...string) commandResult {
	return s.goTestMode(ctx, overlay, true, patterns...)
}

func (s *session) goTestMode(ctx context.Context, overlay string, failfast bool, patterns ...string) commandResult {
	if len(s.virtualDirs) != 0 {
		return s.goTestWithVirtualPackages(ctx, overlay, failfast)
	}
	return s.goTestCommand(ctx, overlay, failfast, patterns...)
}

func (s *session) goTestCommand(ctx context.Context, overlay string, failfast bool, patterns ...string) commandResult {
	args := []string{"test", "-json", "-count=1", "-timeout=" + s.cfg.Timeout.String(), "-p=" + strconv.Itoa(s.cfg.Jobs)}
	if failfast && s.useFailfastForPatterns(patterns) {
		args = append(args, "-failfast")
	}
	args = append(args, s.testFilterFlags()...)
	if overlay != "" {
		// The ordinary baseline has already passed vet. A source mutation can
		// be executable Go even when a static quality check rejects it.
		args = append(args, "-vet=off", "-overlay="+overlay)
	}
	watch := s.newHangWatch("")
	if watch != nil {
		// A go command that is stopped leaves its build directory behind. With -work it
		// tells where that is, and never removes it itself. A GOTMPDIR of its own would
		// also move the directories of t.TempDir.
		args = append(args, "-work")
	}
	args = append(args, s.buildFlags()...)
	args = append(args, patterns...)
	var overrides []string
	if flags, ok := overlayGoFlags(s.env.GOFLAGS, overlay); ok && s.propagateOverlay {
		overrides = append(overrides, "GOFLAGS="+flags)
	}
	// A WORK path in a private /tmp may name an unrelated directory on
	// the host. Keep watched builds in a shared, campaign-owned directory.
	cleanup := s
	if watch != nil && runtime.GOOS == "linux" && s.cfg.Network == "none" && s.env.GOTMPDIR == "" {
		overrides = append(overrides, "GOTMPDIR="+s.scratch)
		cleanup = &session{env: goEnvironment{GOTMPDIR: s.scratch}}
	}
	run := runCommandWatched(ctx, s.cfg.BuildTimeout, s.killGrace(), s.cfg.Network == "none", watch, s.cfg.Dir, s.testMemoryEnv(testEnv(overrides...)), "go", args...)
	if watch != nil {
		cleanup.removeGoWorkDir(run.workDir)
	}
	if failfast {
		s.attributeInitPanic(&run)
	}
	return s.recordTestResult(run)
}

func (s *session) reachedConsumers() [][]*consumer {
	consumers := make([][]*consumer, len(s.sites))
	for i := range s.consumers {
		bin := &s.consumers[i]
		for site := range bin.seen {
			consumers[site] = append(consumers[site], bin)
		}
	}
	return consumers
}

func (s *session) plan(report *Report, consumers [][]*consumer, allObserved *[]Finding) ([]probeJob, error) {
	var jobs []probeJob
	for _, site := range s.sites {
		if !s.countsSite(site) {
			continue
		}
		var seen analysis.Summary
		reached := consumers[site.ID]
		for _, bin := range reached {
			seen.Merge(bin.seen[site.ID])
		}
		if seen.Flags == 0 {
			if s.runsUnreached(site) {
				continue
			}
			f := Finding{Status: "unreached", File: s.rel(site.File), Line: site.Line, Column: site.Column,
				StartLine: site.StartLine, EndLine: site.EndLine, Expression: site.Expression}
			s.identify(&f)
			s.recordIgnoreObservation(f)
			if s.enabled(f) && !s.isIgnored(f) {
				s.recordUnreached(report, f)
			}
			continue
		}
		if site.String || site.IsSchemata() {
			continue
		}
		for _, candidate := range analysis.PlanSite(site.Op, site.Domain, site.Margin, site.Float, seen, !s.cfg.Conventional) {
			if !s.comparisonEnabled(candidate.Kind) {
				continue
			}
			job := probeJob{site: site, candidate: candidate, predicted: !candidate.Infects(site.Op, seen)}
			job.finding = s.describe(job, seen)
			if !s.enabled(job.finding) {
				continue
			}
			if s.requiresIndividual(job.finding) {
				edit, ok := s.probeSourceJob(job, job.finding)
				if !ok {
					return nil, fmt.Errorf("cannot replay rejected probe %s as a source edit", job.finding.ID)
				}
				edit.finding.Status, edit.finding.Evidence, edit.finding.Detail, edit.finding.Witness = "", "", "", nil
				s.sources = append(s.sources, edit)
				continue
			}
			if job.predicted && !s.cfg.VerifySurvivors && !s.cfg.Conventional && !s.siteSubprocessTested(site) {
				if len(reached) > 0 {
					pkgs := make([]string, 0, len(reached))
					for _, bin := range reached {
						if bin.pkg != "" {
							pkgs = append(pkgs, bin.pkg)
						}
					}
					slices.Sort(pkgs)
					job.finding.Packages = slices.Compact(pkgs)
				}
				report.Skipped += len(reached)
				if allObserved != nil {
					*allObserved = append(*allObserved, job.finding)
				}
				s.annotateFindingLikelyEquivalent(&job.finding)
				if err := s.storeCachedFinding(job.finding, job.site, reached, job.finding, nil); err != nil {
					return nil, err
				}
				s.recordFinding(report, job.finding, false)
				jobs = append(jobs, job)
				continue
			}
			for _, bin := range reached {
				if job.predicted || candidate.Infects(site.Op, bin.seen[site.ID]) {
					job.consumers = append(job.consumers, bin)
				} else {
					report.Skipped++
				}
			}
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

func (s *session) describe(job probeJob, seen analysis.Summary) Finding {
	site, c := job.site, job.candidate
	f := Finding{File: s.rel(site.File), Line: site.Line, Column: site.Column,
		StartLine: site.StartLine, EndLine: site.EndLine, Expression: site.Expression, Rule: c.Kind}
	switch {
	case c.Kind == "margin" && c.Shift < 0:
		f.Mutation = fmt.Sprintf("%s %s %s - 1 (without overflow)", site.Left, c.Op, site.Right)
	case c.Kind == "margin" && c.Shift > 0:
		f.Mutation = fmt.Sprintf("%s %s %s + 1 (without overflow)", site.Left, c.Op, site.Right)
	case c.Shift != 0 && site.Domain != nil:
		f.Mutation = fmt.Sprintf("%s %s %s", site.Left, c.Op, rankString(*site.Domain, c.Pivot))
	default:
		f.Mutation = fmt.Sprintf("%s %s %s", site.Left, c.Op, site.Right)
	}
	s.identify(&f)
	if !job.predicted && site.Domain != nil {
		f.Observed = observedWitness(job, seen)
	}
	if job.predicted {
		f.Status, f.Evidence = "input-gap", "observed"
		switch {
		case c.Kind == "margin":
			sign := "- 1"
			if c.Shift > 0 {
				sign = "+ 1"
			}
			f.Detail = fmt.Sprintf("distinguishing margin: %s = %s %s", site.Left, site.Right, sign)
		case site.Float && c.Kind == "boundary":
			f.Detail = fmt.Sprintf("operands %s and %s were never equal", site.Left, site.Right)
		case site.Domain != nil && c.Witness != nil:
			w := *c.Witness
			rawInput := rankString(*site.Domain, w)
			f.Witness = &Witness{Input: rawInput, DisplayInput: durationRankString(site, w), Operand: site.Left,
				Original: analysis.Evaluate(site.Op, w, site.Domain.Pivot), Mutant: analysis.Evaluate(c.Op, w, c.Pivot)}
			f.Witness.Call = witnessCall(site, rawInput)
			if lo, hi, ok := analysis.ThresholdInterval(site.Op, *site.Domain, seen); ok {
				f.Interval = []string{rankString(*site.Domain, lo), rankString(*site.Domain, hi)}
				if dLo, dHi := durationRankString(site, lo), durationRankString(site, hi); dLo != "" && dHi != "" {
					f.DisplayInterval = []string{dLo, dHi}
				}
			}
		}
	}
	return f
}

func durationRankString(site *target.Site, rank uint64) string {
	if site != nil && site.Duration && site.Domain != nil && site.Domain.Signed {
		return time.Duration(analysis.UnrankSigned(rank)).String()
	}
	return ""
}

func rankString(d analysis.Domain, rank uint64) string {
	if d.Signed {
		return strconv.FormatInt(analysis.UnrankSigned(rank), 10)
	}
	return strconv.FormatUint(rank, 10)
}

func (s *session) replay(ctx context.Context, job probeJob) jobResult {
	if len(job.consumers) == 0 {
		return jobResult{}
	}
	mode := selector(job.site, job.candidate)
	if job.site.IsSchemata() {
		mode = fmt.Sprintf("%d:%d:0:0", job.site.ID, job.arithOp)
	}
	if s.canShareReplay(job) {
		return s.replayCache.do(ctx, s, job, mode)
	}
	return s.executeReplay(ctx, job, mode, nil)
}

func (s *session) executeReplay(ctx context.Context, job probeJob, mode string, entry *replayEntry) jobResult {
	result := jobResult{finding: job.finding}
	f := &result.finding
	f.Evidence = "replayed"
	replay := func(s *session, bin *consumer) (commandResult, uint64, error) {
		var trace string
		var traceErr error
		run := s.runWithInfraRetries(ctx, "probe replay "+bin.pkg, func() commandResult {
			traceErr = nil
			if trace != "" {
				_ = os.Remove(trace)
				trace = ""
			}
			tpath, err := newReplayTrace(s.scratch)
			if err != nil {
				traceErr = err
				return commandResult{kind: "error", detail: err.Error()}
			}
			trace = tpath
			result.runs++
			return s.runBinary(ctx, bin, trace, mode, "")
		})
		if traceErr != nil {
			if trace != "" {
				_ = os.Remove(trace)
			}
			return run, 0, traceErr
		}
		flags, err := readReplayFlags(trace)
		_ = os.Remove(trace)
		return run, flags, err
	}
	focused, confirmed, err := s.replayFocused(job, replay)
	if err != nil {
		result.err = err
		return result
	}
	for _, bin := range job.consumers {
		f.Packages = append(f.Packages, bin.pkg)
		if confirmed {
			if bin.pkg != s.focus.pkg {
				continue
			}
			result.activatedChanged, result.timedOutPkg, result.deadlineExceeded, result.focus = true, bin.pkg, true, s.focus
			f.Status, f.Detail, f.Tests = focused.kind, focused.detail, focused.hanging
			return result
		}
		run, flags, err := replay(s, bin)
		if entry != nil {
			entry.orders = append(entry.orders, flags)
			if !shareableCommand(run) || result.runs != len(entry.orders) {
				entry.unsafe = true
			}
		}
		if err != nil {
			result.err = err
			return result
		}
		if run.kind == "failed" && run.signalKilled {
			result.signalKilled = true
			f.Tests = run.failed
			result.rejectSignal()
			return result
		}
		if run.kind != "passed" && run.kind != "failed" {
			result.signalKilled = run.signalKilled
			result.activatedChanged = flags&24 == 24
			if run.kind == "timeout" {
				result.timedOutPkg = bin.pkg
			}
			result.deadlineExceeded = run.deadlineExceeded || run.exceeded(s.cfg.Timeout)
			result.stoppedHung = run.stoppedHung
			f.Status, f.Detail, f.Tests = run.kind, run.detail, run.hanging
			return result
		}
		failed := run.kind == "failed"
		activated, infected := flags&8 != 0, flags&16 != 0
		disagreed := !activated || failed && !infected
		if !job.site.IsSchemata() {
			disagreed = !activated || infected == job.predicted || failed && job.predicted
		}
		if disagreed {
			// Keep the tests that failed: they are the lead to a resource
			// shared between parallel test processes.
			f.Status, f.Detail, f.Tests = "unstable", "replay disagreed with baseline observations", run.failed
			result.blame(run, bin.pkg)
			return result
		}
		if run.kind == "passed" && !sameInventory(bin.tests, run.events) {
			f.Status, f.Detail = "unstable", "mutation replay ran a different test inventory"
			return result
		}
		if run.kind == "failed" {
			result.signalKilled = run.signalKilled
			result.blame(run, bin.pkg)
			f.Status, f.Tests = "killed", run.failed
			if run.crashed {
				if run.crashReason != "" {
					f.Detail = crashKillDetail + ": " + run.crashReason
				} else {
					f.Detail = crashKillDetail
				}
			}
			return result
		}
	}
	if !job.predicted {
		f.Status = "assertion-gap"
	}
	return result
}

func selector(site *target.Site, candidate analysis.Candidate) string {
	mask := candidate.Op.Mask()
	if site.Float {
		mask = candidate.Op.FloatMask()
	}
	mode := "false"
	switch {
	case candidate.Kind == "margin" && candidate.Shift < 0:
		mode = "margin-down"
	case candidate.Kind == "margin" && candidate.Shift > 0:
		mode = "margin-up"
	case candidate.Shift != 0:
		mode = "true"
	}
	return fmt.Sprintf("%d:%d:%d:%s", site.ID, mask, candidate.Pivot, mode)
}

func (s *session) rel(path string) string {
	if relative, err := filepath.Rel(s.cfg.Dir, path); err == nil {
		return filepath.ToSlash(relative)
	}
	return path
}

func compareFindings(a, b Finding) int {
	if order := strings.Compare(a.File, b.File); order != 0 {
		return order
	}
	if a.Line != b.Line {
		return a.Line - b.Line
	}
	if a.Column != b.Column {
		return a.Column - b.Column
	}
	if order := strings.Compare(a.Rule, b.Rule); order != 0 {
		return order
	}
	return strings.Compare(a.Mutation, b.Mutation)
}

func (s *session) recordFinding(r *Report, f Finding, timedOutKilled bool) {
	if f.Status == "" {
		return
	}
	s.recordIgnoreObservation(f)
	s.recordVerdict(r, f, timedOutKilled, s.isIgnored(f))
}

func (s *session) recordVerdict(r *Report, f Finding, timedOutKilled, ignored bool) {
	if s.journal != nil && ((f.Status == "killed" && !s.cfg.KilledFindings) || (ignored && isGapStatus(f.Status))) {
		s.hiddenFindings = append(s.hiddenFindings, f)
	}
	if f.Status == "unreached" {
		if ignored {
			return
		}
		s.recordUnreached(r, f)
		return
	}
	if isGapStatus(f.Status) && ignored {
		r.Suppressed++
		return
	}
	if f.Status == "killed" && ignored {
		if s.killedIgnored == nil {
			s.killedIgnored = make(map[ignoreLocation]int)
		}
		s.killedIgnored[ignoreLocation{file: f.File, line: f.Line}]++
	}
	if f.Status == "killed" && (timedOutKilled || isTimeoutKill(f)) {
		r.TimedOut++
	}
	r.add(f, s.cfg.KilledFindings)
}

// recordUnreached counts a site no selected test reached. When the report does
// not list it, the checkpoint keeps it for --report-only --show-unreached.
func (s *session) recordUnreached(r *Report, f Finding) {
	r.Unreached++
	if s.cfg.ShowUnreached {
		r.Findings = append(r.Findings, f)
	} else if s.journal != nil {
		s.hiddenFindings = append(s.hiddenFindings, f)
	}
}

func (s *session) recordIgnoreObservation(f Finding) {
	if len(s.ignored) == 0 || f.File == "" || f.Line <= 0 {
		return
	}
	lines := s.ignored[f.File]
	if len(lines) == 0 {
		return
	}
	directive, ok := lines[f.Line]
	if !ok {
		return
	}
	loc := ignoreLocation{file: f.File, line: f.Line}
	if f.Status != "non-viable" && f.Rule != "" {
		sel := target.FormatIgnoreSelector(f.Rule, f.Column, f.Mutation)
		if s.availableOnLine == nil {
			s.availableOnLine = make(map[ignoreLocation][]string)
		}
		if !slices.Contains(s.availableOnLine[loc], sel) {
			s.availableOnLine[loc] = append(s.availableOnLine[loc], sel)
		}
	}
	matchedAll, specs := directive.MatchedSpecsWithPkg(f.Rule, f.RuleCategory, f.Mutation, f.PkgQualifier, f.Column)
	if matchedAll {
		if s.matchedIgnoreAll == nil {
			s.matchedIgnoreAll = make(map[ignoreLocation]bool)
		}
		s.matchedIgnoreAll[loc] = true
	}
	if len(specs) > 0 {
		if s.matchedIgnoreSpecs == nil {
			s.matchedIgnoreSpecs = make(map[ignoreSpecKey]bool)
		}
		for _, spec := range specs {
			s.matchedIgnoreSpecs[ignoreSpecKey{file: f.File, line: f.Line, spec: spec}] = true
		}
	}
}

func (s *session) warnUnmatchedIgnores() {
	if s.cfg.Warn == nil || len(s.ignored) == 0 || s.cfg.Shard != "" {
		return
	}
	validRules := append(slices.Clone(knownRules), "unreached")
	type commentGroup struct {
		file        string
		commentLine int
		targetLines []int
		directive   target.IgnoreDirective
	}
	groups := make(map[ignoreLocation]*commentGroup)
	for file, lines := range s.ignored {
		for line, d := range lines {
			entries := d.Entries
			if len(entries) == 0 {
				entries = []target.IgnoreEntry{{CommentLine: d.CommentLine, All: d.All, Rules: d.Rules}}
			}
			for _, ent := range entries {
				cLine := ent.CommentLine
				if cLine <= 0 {
					cLine = line
				}
				key := ignoreLocation{file: file, line: cLine}
				g := groups[key]
				if g == nil {
					g = &commentGroup{
						file:        file,
						commentLine: cLine,
						directive:   target.IgnoreDirective{All: ent.All, Rules: ent.Rules, CommentLine: cLine},
					}
					groups[key] = g
				} else {
					g.directive.All = g.directive.All || ent.All
					if len(ent.Rules) > 0 {
						if g.directive.Rules == nil {
							g.directive.Rules = make(map[string]bool, len(ent.Rules))
						}
						for r := range ent.Rules {
							g.directive.Rules[r] = true
						}
					}
				}
				if !slices.Contains(g.targetLines, line) {
					g.targetLines = append(g.targetLines, line)
				}
			}
		}
	}
	ordered := make([]*commentGroup, 0, len(groups))
	for _, g := range groups {
		slices.Sort(g.targetLines)
		ordered = append(ordered, g)
	}
	slices.SortFunc(ordered, func(a, b *commentGroup) int {
		if c := strings.Compare(a.file, b.file); c != 0 {
			return c
		}
		return a.commentLine - b.commentLine
	})
	for _, g := range ordered {
		// Skip directives completely outside the active scope (--lines / --since).
		if s.ignoreScope != nil {
			absPath := filepath.Join(s.cfg.Dir, filepath.FromSlash(g.file))
			inScope := false
			for _, ln := range g.targetLines {
				if s.ignoreScope.Contains(absPath, ln, ln) {
					inScope = true
					break
				}
			}
			if !inScope {
				continue
			}
		}
		// Collect available non-auto-suppressed selectors and auto-suppressed edits across target lines.
		var available []string
		var autoEdits []target.AutoSuppressedEdit
		for _, ln := range g.targetLines {
			loc := ignoreLocation{file: g.file, line: ln}
			for _, sel := range s.availableOnLine[loc] {
				if !slices.Contains(available, sel) {
					available = append(available, sel)
				}
			}
			autoEdits = append(autoEdits, s.autoSuppressed[loc]...)
		}
		slices.Sort(available)
		if g.directive.All {
			matched := false
			for _, ln := range g.targetLines {
				if s.matchedIgnoreAll[ignoreLocation{file: g.file, line: ln}] {
					matched = true
					break
				}
			}
			if matched {
				continue
			}
			if len(autoEdits) > 0 {
				fmt.Fprintf(s.cfg.Warn, "warning: redundant tmt:ignore at %s:%d; already auto-suppressed as equivalent (safe to remove)\n",
					g.file, g.commentLine)
			} else {
				s.emitUnusedIgnoreWarning(g.file, g.commentLine, g.targetLines[len(g.targetLines)-1], "", available)
			}
			continue
		}
		specs := make([]string, 0, len(g.directive.Rules))
		for spec := range g.directive.Rules {
			specs = append(specs, spec)
		}
		slices.Sort(specs)
		for _, spec := range specs {
			rule, _, _, ok := target.ParseIgnoreSelector(spec)
			if !ok || (rule != "" && !slices.Contains(validRules, rule)) {
				continue // Already warned by warnUnknownIgnoreRules.
			}
			if rule != "" && !s.cfg.appliesRule(rule) {
				continue // --rule or --exclude-rule left the rule out.
			}
			matched := false
			for _, ln := range g.targetLines {
				if s.matchedIgnoreSpecs[ignoreSpecKey{file: g.file, line: ln, spec: spec}] {
					matched = true
					break
				}
			}
			if matched {
				continue
			}
			matchedAuto := false
			for _, auto := range autoEdits {
				if target.MatchesIgnoreSelectorWithPkg(spec, auto.Rule, auto.Category, auto.Mutation, auto.PkgQualifier, auto.Column) {
					matchedAuto = true
					break
				}
			}
			if matchedAuto {
				fmt.Fprintf(s.cfg.Warn, "warning: redundant tmt:ignore[%s] at %s:%d; already auto-suppressed as equivalent (safe to remove)\n",
					spec, g.file, g.commentLine)
			} else {
				s.emitUnusedIgnoreWarning(g.file, g.commentLine, g.targetLines[len(g.targetLines)-1], spec, available)
			}
		}
	}
}

func (s *session) emitUnusedIgnoreWarning(file string, commentLine, targetLine int, spec string, available []string) {
	label := "tmt:ignore"
	if spec != "" {
		label = "tmt:ignore[" + spec + "]"
	}
	if len(available) > 0 {
		fmt.Fprintf(s.cfg.Warn, "warning: unused %s at %s:%d matched no mutation; available on line %d: %s\n",
			label, file, commentLine, targetLine, strings.Join(available, ", "))
	} else {
		fmt.Fprintf(s.cfg.Warn, "warning: unused %s at %s:%d matched no mutation\n",
			label, file, commentLine)
	}
}

func (s *session) warnKilledIgnored() {
	if s.cfg.Warn == nil || len(s.killedIgnored) == 0 {
		return
	}
	locs := make([]ignoreLocation, 0, len(s.killedIgnored))
	for loc := range s.killedIgnored {
		locs = append(locs, loc)
	}
	slices.SortFunc(locs, func(a, b ignoreLocation) int {
		if c := strings.Compare(a.file, b.file); c != 0 {
			return c
		}
		return a.line - b.line
	})
	for _, loc := range locs {
		fmt.Fprintf(s.cfg.Warn, "warning: tmt:ignore at %s:%d also matched %d killed mutation(s); narrow with tmt:ignore[rule:mutation] or tmt:ignore[rule@col]\n",
			loc.file, loc.line, s.killedIgnored[loc])
	}
}

func (r *Report) add(f Finding, killedFindings bool) {
	if f.ID != "" {
		if r.EvaluatedIDs == nil {
			r.EvaluatedIDs = make(map[string]bool)
		}
		r.EvaluatedIDs[f.ID] = true
		if f.LegacyID != "" {
			r.EvaluatedIDs[f.LegacyID] = true
		}
	}
	switch f.Status {
	case "":
		return
	case "killed":
		r.Killed++
		if !killedFindings {
			return
		}
	case "input-gap", "assertion-gap", "source-survivor", "untested-change", "weakened-test", "untested":
	case "unreached":
		r.Unreached++
	case "non-viable":
		r.Rejected++
	default:
		r.Incomplete++
	}
	r.Findings = append(r.Findings, f)
}

func parallel[T any](ctx context.Context, jobs, count int, run func(int) T) []T {
	results := make([]T, count)
	var index atomic.Int64
	var group sync.WaitGroup
	for range min(jobs, count) {
		group.Go(func() {
			for ctx.Err() == nil {
				i := int(index.Add(1) - 1)
				if i >= count {
					return
				}
				results[i] = run(i)
			}
		})
	}
	group.Wait()
	return results
}
