// Package cli implements the user-facing command and report formats.
package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
	"github.com/t-k/targeted-mutation-go/internal/reporting"
)

type sanitizedWriter struct {
	dst io.Writer
}

func (w sanitizedWriter) Write(p []byte) (int, error) {
	_, err := io.WriteString(w.dst, SanitizeBlock(string(p)))
	return len(p), err
}

func Execute(ctx context.Context, args []string, out, errOut io.Writer) int {
	return ExecuteWithStdin(ctx, args, os.Stdin, out, errOut)
}

func ExecuteWithStdin(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	return executeWithRunner(ctx, args, in, out, errOut, campaign.Run)
}

type runner func(context.Context, campaign.Config) (campaign.Report, error)

// executeWithRunner takes the campaign runner as an argument so tests can
// return a chosen report and error.
func executeWithRunner(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, run runner) int {
	safeErr := sanitizedWriter{dst: errOut}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		usage(out)
		return 0
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Fprintln(out, SanitizeInline(version()))
		return 0
	}
	if args[0] == "explain" {
		return runExplain(args[1:], in, out, safeErr)
	}
	isBaselineCmd := args[0] == "baseline"
	if args[0] != "analyze" && !isBaselineCmd {
		fmt.Fprintf(safeErr, "unknown command %q\n", args[0])
		usage(safeErr)
		return 1
	}
	options := flag.NewFlagSet(args[0], flag.ContinueOnError)
	options.SetOutput(safeErr)
	options.Usage = func() {
		usage(safeErr)
		options.PrintDefaults()
	}
	var cfg campaign.Config
	cfg.Warn = safeErr
	options.StringVar(&cfg.Dir, "dir", ".", "project or workspace directory")
	options.StringVar(&cfg.Since, "since", "", "restrict sites to working-tree lines changed from this Git revision")
	options.Func("lines", "restrict mutations to FILE, FILE:LINE, or FILE:FROM-TO (repeatable)", func(value string) error {
		cfg.Lines = append(cfg.Lines, value)
		return nil
	})
	options.Func("test-package", "select independent test package patterns (repeatable)", func(value string) error {
		cfg.TestPatterns = append(cfg.TestPatterns, value)
		return nil
	})
	options.StringVar(&cfg.TestRun, "test", "", "select tests with a Go -run expression")
	options.StringVar(&cfg.SkipTest, "skip-test", "", "skip tests matching a Go -skip expression (can be combined with --test)")
	options.StringVar(&cfg.Comparison, "comparison", "all", "comparison rules (all, boundary, or negation); boundary and negation leave out the other rules of the default profile")
	options.StringVar(&cfg.Tags, "tags", "", "comma-separated Go build tags")
	options.IntVar(&cfg.Jobs, "jobs", campaign.DefaultJobs(), "maximum concurrent build or mutation workers")
	options.DurationVar(&cfg.Timeout, "timeout", 0, "timeout per test package process (default: adaptive 5s + 5x test runtime)")
	options.StringVar(&cfg.TimeoutRecheck, "timeout-recheck", "serial", "confirm parallel timeouts one at a time (serial), several side by side where possible (joint), or not at all (none)")
	options.DurationVar(&cfg.BuildTimeout, "build-timeout", 5*time.Minute, "timeout per Go build or Go test command")
	options.DurationVar(&cfg.BaselineTimeout, "baseline-timeout", 2*time.Minute, "per-package test timeout for the ordinary Go test baseline (default: min(--build-timeout, 2m) when --timeout is unset)")
	options.DurationVar(&cfg.KillGrace, "kill-grace", 5*time.Second, "grace period after SIGTERM before SIGKILL on Unix (0s for immediate SIGKILL)")
	options.StringVar(&cfg.AfterAbnormalExit, "after-abnormal-exit", "", "shell command to run after a test process exits abnormally (timeout, panic/exit 2, signal)")
	options.BoolVar(&cfg.Verbose, "verbose", false, "include up to last 64 KiB of raw go test output in baseline failure messages")
	options.BoolVar(&cfg.Quiet, "quiet", false, "suppress progress and advisory notices on stderr")
	options.IntVar(&cfg.InfraRetries, "infra-retries", 0, "retry baseline or mutant runs up to N times when failing before any test starts")
	options.StringVar(&cfg.Network, "network", "inherit", "network access for test processes (inherit or none for loopback-only isolation on Linux/macOS)")
	options.BoolVar(&cfg.Full, "full", false, "run the whole source mutation catalogue; edits without a probe are compiled one by one")
	options.BoolVar(&cfg.SourceOnly, "source-only", false, "run the full catalogue as source mutations")
	options.BoolVar(&cfg.IncludeGenerated, "include-generated", false, "also discover mutations in generated Go sources")
	options.BoolVar(&cfg.Conventional, "conventional", false, "run boundary and negation mutations without threshold synthesis")
	options.BoolVar(&cfg.VerifySurvivors, "verify-survivors", false, "replay comparison mutants whose observations predict survival")
	options.BoolVar(&cfg.VerifyWitnesses, "verify-witnesses", false, "compile and run synthesized witness tests for direct calls")
	options.BoolVar(&cfg.SuggestAssertions, "suggest-assertions", false, "find affected tests and verify concrete assertion suggestions")
	options.BoolVar(&cfg.ShowUnreached, "show-unreached", false, "include sites the selected tests did not reach")
	options.BoolVar(&cfg.UndoChanges, "undo-changes", false, "run tests with each edited Go hunk restored to --since")
	options.BoolVar(&cfg.NoWeakenedTests, "no-weakened-tests", false, "skip checking unchanged code for weakened tests when --since is set")
	options.BoolVar(&cfg.KilledFindings, "show-killed", false, "include killed mutants in the report")
	options.BoolVar(&cfg.RequireTests, "require-tests", false, "fail with exit code 1 if target sites exist but 0 tests run")
	options.BoolVar(&cfg.RequireReached, "require-reached", false, "fail with exit code 1 if 0 tests run, 0 candidates are selected, or 0 target sites are reached")
	options.StringVar(&cfg.WitnessPackage, "witness-package", "", "target test package for formatted witness code")
	showNonViable := options.Bool("show-non-viable", false, "include non-viable candidates in text output")
	options.BoolVar(&cfg.List, "list", false, "preview mutation candidates without running tests")
	options.StringVar(&cfg.Shard, "shard", "", "select the zero-based shard K/N")
	options.StringVar(&cfg.Checkpoint, "checkpoint", "", "resume completed mutations from a campaign journal")
	options.BoolVar(&cfg.CheckpointReset, "checkpoint-reset-on-mismatch", false, "warn and reset the checkpoint journal when the campaign fingerprint does not match")
	options.Func("checkpoint-exclude", "do not invalidate the checkpoint when files matching this glob pattern change (relative to --dir or a module root, supports **; repeatable; never applies to compiled or embedded files)", func(value string) error {
		cfg.CheckpointExclude = append(cfg.CheckpointExclude, value)
		return nil
	})
	options.Func("checkpoint-include", "also invalidate the checkpoint when this file or directory changes, for test inputs outside the module (relative to --dir; repeatable)", func(value string) error {
		cfg.CheckpointInclude = append(cfg.CheckpointInclude, value)
		return nil
	})
	options.BoolVar(&cfg.ReportOnly, "report-only", false, "render a report from an existing --checkpoint journal without running tests")
	options.IntVar(&cfg.Audit, "audit", 0, "compare up to N completed probe mutations with the actual source edits")
	options.Func("rule", "run only this mutation rule, or RULE:CATEGORY (repeatable; see --list-rules)", func(value string) error {
		cfg.Rules = append(cfg.Rules, value)
		return nil
	})
	listRules := options.Bool("list-rules", false, "list the mutation rules and exit")
	options.Func("exclude-rule", "skip a mutation rule, or RULE:CATEGORY (repeatable; applied after --rule)", func(value string) error {
		cfg.ExcludeRules = append(cfg.ExcludeRules, value)
		return nil
	})
	options.Func("exclude-file", "skip mutations in files matching this glob pattern (supports **; repeatable)", func(value string) error {
		cfg.ExcludeFiles = append(cfg.ExcludeFiles, value)
		return nil
	})
	format := options.String("format", "text", "report format (text, json, jsonl, sarif, or markdown)")
	markdownSummary := options.Bool("markdown-summary", false, "with --format markdown, collapse per-gap details inside a <details> block")
	ignoreLikelyEquiv := options.Bool("ignore-likely-equivalent", false, "do not fail exit code on likely-equivalent gaps (weakened-test still fails)")
	failOnGaps := true
	setFailOnGaps := func(on bool) func(string) error {
		return func(value string) error {
			enabled, err := strconv.ParseBool(value)
			failOnGaps = enabled == on
			return err
		}
	}
	options.BoolFunc("fail-on-gaps", "exit with 2 when unsuppressed gaps remain (default true)", setFailOnGaps(true))
	options.BoolFunc("no-fail-on-gaps", "exit with 0 instead of 2 when gaps remain; errors still exit with 1 and incomplete runs with 3", setFailOnGaps(false))
	baselinePath := options.String("baseline", "", "suppress known findings from this baseline file")
	writeBaselinePath := options.String("write-baseline", "", "save findings from a complete campaign as a baseline")
	emitTodosPath := options.String("emit-todos", "", "write a Go test skeleton with TODO stubs for unsuppressed gaps (refuses to overwrite)")
	var reportFiles []reportFile
	for _, kind := range []string{"json", "jsonl", "sarif", "markdown"} {
		reportFiles = append(reportFiles, reportFile{format: kind, path: options.String(kind+"-out", "", "also write a "+kind+" report to this file")})
	}
	var baselineOutPath *string
	if isBaselineCmd {
		baselineOutPath = options.String("out", "", "path to write the baseline file (required for baseline)")
	}
	configPath := options.String("config", "", "path to a TOML configuration file")
	noConfig := options.Bool("no-config", false, "disable automatic loading of tmt.toml, .config/tmt.toml, and .tmt.toml")
	reordered, reorderErr := reorderAnalyzeArgs(options, args[1:])
	if reorderErr != nil {
		fmt.Fprintln(safeErr, reorderErr)
		options.Usage()
		return 1
	}
	if err := options.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if suggestion := suggestUnknownFlag(options, err); suggestion != "" {
			fmt.Fprintf(safeErr, "did you mean --%s?\n", suggestion)
		}
		return 1
	}
	if *listRules {
		if err := campaign.WriteRules(out); err != nil {
			fmt.Fprintln(safeErr, err)
			return 1
		}
		return 0
	}
	setFlags := make(map[string]bool)
	options.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})
	if *configPath != "" && *noConfig {
		fmt.Fprintln(safeErr, "--config and --no-config are mutually exclusive")
		return 1
	}
	var loadedConfig fileConfig
	autoLoadedConfig := false
	loadedConfigPath := ""
	if *configPath != "" {
		var cfgErr error
		loadedConfig, cfgErr = loadConfigFile(*configPath)
		if cfgErr != nil {
			fmt.Fprintln(safeErr, cfgErr)
			return 1
		}
		loadedConfig.apply(&cfg, format, baselinePath, showNonViable, markdownSummary, ignoreLikelyEquiv, setFlags)
		loadedConfigPath = *configPath
	} else if !*noConfig {
		defaultCfgPath, cfgErr := findConfigFile(cfg.Dir)
		if cfgErr != nil {
			fmt.Fprintln(safeErr, cfgErr)
			return 1
		}
		if defaultCfgPath != "" {
			loadedConfig, cfgErr = loadConfigFile(defaultCfgPath)
			if cfgErr != nil {
				fmt.Fprintln(safeErr, cfgErr)
				return 1
			}
			// The project is the base of relative paths, also for .config/tmt.toml.
			loadedConfig.dir = cfg.Dir
			autoLoadedConfig = true
			loadedConfigPath = defaultCfgPath
			loadedConfig.apply(&cfg, format, baselinePath, showNonViable, markdownSummary, ignoreLikelyEquiv, setFlags)
		}
	}
	if loadedConfigPath != "" {
		// Settings that affect verdicts are fingerprinted by value, so the
		// file itself must not invalidate a checkpoint.
		cfg.ExcludeCheckpointPaths = append(cfg.ExcludeCheckpointPaths, loadedConfigPath)
	}
	if loadedConfig.FailOnGaps != nil && !setFlags["fail-on-gaps"] && !setFlags["no-fail-on-gaps"] {
		failOnGaps = *loadedConfig.FailOnGaps
	}
	if setFlags["timeout"] {
		cfg.TimeoutExplicit = true
	}
	if setFlags["baseline-timeout"] {
		cfg.BaselineTimeoutExplicit = true
	}
	if setFlags["kill-grace"] {
		cfg.KillGraceExplicit = true
	}
	if err := validateReportFormat(*format, *markdownSummary); err != nil {
		fmt.Fprintln(safeErr, err)
		return 1
	}
	if err := campaign.ValidateSkipTest(cfg.SkipTest); err != nil {
		fmt.Fprintln(safeErr, err)
		return 1
	}
	if cfg.Jobs < 1 || (cfg.TimeoutExplicit && cfg.Timeout <= 0) || cfg.BuildTimeout <= 0 || (cfg.BaselineTimeoutExplicit && cfg.BaselineTimeout <= 0) {
		fmt.Fprintln(safeErr, "--jobs, --timeout, --build-timeout, and --baseline-timeout must be positive")
		return 1
	}
	if cfg.ReportOnly {
		if cfg.Checkpoint == "" {
			fmt.Fprintln(safeErr, "--report-only requires --checkpoint")
			return 1
		}
		if cfg.List {
			fmt.Fprintln(safeErr, "--report-only is incompatible with --list")
			return 1
		}
		if cfg.CheckpointReset {
			fmt.Fprintln(safeErr, "--report-only is incompatible with --checkpoint-reset-on-mismatch")
			return 1
		}
		if *writeBaselinePath != "" || isBaselineCmd {
			fmt.Fprintln(safeErr, "--report-only cannot be used with --write-baseline or the baseline command")
			return 1
		}
		if *ignoreLikelyEquiv {
			fmt.Fprintln(safeErr, "--report-only is incompatible with --ignore-likely-equivalent")
			return 1
		}
	}
	if cfg.Checkpoint != "" && !cfg.ReportOnly {
		if err := campaign.ValidateCheckpointInputs(cfg.Dir, cfg.CheckpointInclude, cfg.CheckpointExclude); err != nil {
			fmt.Fprintln(safeErr, err)
			return 1
		}
	}
	if cfg.KillGrace < 0 || cfg.InfraRetries < 0 {
		fmt.Fprintln(safeErr, "--kill-grace and --infra-retries must be non-negative")
		return 1
	}
	if cfg.Network != "" && cfg.Network != "inherit" && cfg.Network != "none" {
		fmt.Fprintf(safeErr, "invalid --network %q: expected inherit or none\n", cfg.Network)
		return 1
	}
	if cfg.Network == "none" && autoLoadedConfig && loadedConfig.AfterAbnormalExit != nil && !setFlags["after-abnormal-exit"] && strings.TrimSpace(cfg.AfterAbnormalExit) != "" {
		fmt.Fprintf(safeErr, "after_abnormal_exit from auto-loaded %s is disallowed with --network none; pass --after-abnormal-exit explicitly on the command line to allow host-side cleanup\n", relativeTo(cfg.Dir, loadedConfigPath))
		return 1
	}
	if !campaign.ValidTimeoutRecheck(cfg.TimeoutRecheck) {
		fmt.Fprintf(safeErr, "invalid --timeout-recheck %q: expected serial, joint or none\n", cfg.TimeoutRecheck)
		return 1
	}
	if cfg.Since == "" && cfg.UndoChanges {
		fmt.Fprintln(safeErr, "--undo-changes requires --since")
		return 1
	}
	if cfg.Conventional && cfg.VerifyWitnesses {
		fmt.Fprintln(safeErr, "--verify-witnesses is incompatible with --conventional")
		return 1
	}
	if cfg.List && (*baselinePath != "" || *writeBaselinePath != "" || isBaselineCmd || *emitTodosPath != "") {
		fmt.Fprintln(safeErr, "--baseline, --write-baseline, and --emit-todos require an evaluated campaign")
		return 1
	}
	baselineFlag := "--write-baseline"
	if isBaselineCmd {
		if setFlags["baseline"] {
			fmt.Fprintln(safeErr, "--baseline cannot be used with the baseline command")
			return 1
		}
		*baselinePath = ""
		if *baselineOutPath != "" {
			if *writeBaselinePath != "" && *writeBaselinePath != *baselineOutPath {
				fmt.Fprintln(safeErr, "--out and --write-baseline specify different paths")
				return 1
			}
			baselineFlag = "--out"
			*writeBaselinePath = *baselineOutPath
		}
		if *writeBaselinePath == "" {
			fmt.Fprintln(safeErr, "baseline requires --out <FILE> (or --write-baseline <FILE>)")
			return 1
		}
	}
	cachePath, _ := cachedReportPath(cfg.Dir)
	paths := []namedPath{
		{flag: "--config", path: &loadedConfigPath},
		{flag: "report cache", path: &cachePath},
		{flag: "--baseline", path: baselinePath},
		{flag: "--checkpoint", path: &cfg.Checkpoint},
		{flag: baselineFlag, path: writeBaselinePath},
		{flag: "--emit-todos", path: emitTodosPath},
	}
	for i := range reportFiles {
		file := &reportFiles[i]
		paths = append(paths, namedPath{flag: "--" + file.format + "-out", path: file.path, report: file})
	}
	if err := validatePaths(paths, out, errOut); err != nil {
		fmt.Fprintln(safeErr, err)
		return 1
	}
	for _, file := range reportFiles {
		if *file.path != "" {
			cfg.ExcludeCheckpointPaths = append(cfg.ExcludeCheckpointPaths, *file.path)
		}
	}
	defer func() {
		for _, file := range reportFiles {
			if file.initial != nil && !file.published {
				fmt.Fprintf(safeErr, "warning: --%s-out %q was not updated and may contain a previous report\n", file.format, *file.path)
			}
		}
	}()
	cfg.Patterns = options.Args()
	if len(cfg.Patterns) == 0 && loadedConfig.hasPatterns {
		cfg.Patterns = loadedConfig.Patterns
	}
	for _, pattern := range append(append([]string(nil), cfg.Patterns...), cfg.TestPatterns...) {
		if strings.HasSuffix(pattern, ".go") {
			fmt.Fprintf(safeErr, "expected a Go package pattern, got a file: %q\n", pattern)
			return 1
		}
		if strings.HasPrefix(pattern, "-") {
			fmt.Fprintf(safeErr, "flags must precede package patterns: %q\n", pattern)
			return 1
		}
	}
	var baseline reporting.Baseline
	var err error
	if *baselinePath != "" {
		baseline, err = reporting.ReadBaseline(*baselinePath)
		if err != nil {
			fmt.Fprintln(safeErr, err)
			return 1
		}
		cfg.ExcludeCheckpointPaths = append(cfg.ExcludeCheckpointPaths, *baselinePath)
	}
	if *writeBaselinePath != "" {
		cfg.ExcludeCheckpointPaths = append(cfg.ExcludeCheckpointPaths, *writeBaselinePath)
	}
	if *emitTodosPath != "" {
		if err := validateEmitTodosPath(*emitTodosPath); err != nil {
			fmt.Fprintln(safeErr, err)
			return 1
		}
		cfg.ExcludeCheckpointPaths = append(cfg.ExcludeCheckpointPaths, *emitTodosPath)
	}
	refreshesReportCache := !cfg.List && !cfg.ReportOnly
	if refreshesReportCache && cachePath != "" {
		cfg.ExcludeCheckpointPaths = append(cfg.ExcludeCheckpointPaths, filepath.Dir(cachePath))
	}
	if refreshesReportCache {
		// Drop the previous report before running: if this run fails, is
		// interrupted before reporting, or cannot be cached, explain must not
		// fall back to an older run's findings.
		if cacheErr := invalidateLastReportCache(cfg.Dir, "analyze did not finish with a report"); cacheErr != nil && !cfg.Quiet {
			fmt.Fprintf(safeErr, "warning: could not invalidate the previous report cache: %v\n", SanitizeInline(cacheErr.Error()))
		}
	}
	report, err := run(ctx, cfg)
	render := func(w io.Writer, kind string) error {
		switch kind {
		case "json", "jsonl":
			return writeStructuredReport(w, kind, report)
		case "markdown":
			return reporting.WriteMarkdownWithOptions(w, report, reporting.MarkdownOptions{Summary: *markdownSummary})
		case "sarif":
			dir := cfg.Dir
			if report.ProjectDir != "" {
				dir = report.ProjectDir
			}
			return reporting.WriteSARIF(w, report, findingID, buildSARIFPaths(dir, report.WorkspaceDirs))
		default:
			return writeText(w, report, *showNonViable)
		}
	}
	writeReports := func() error {
		var result error
		if report.Evaluation != "baseline-failed" || *format != "text" {
			result = render(out, *format)
		}
		for i := range reportFiles {
			file := &reportFiles[i]
			if *file.path != "" {
				if err := file.write(render); err != nil {
					result = errors.Join(result, fmt.Errorf("--%s-out %q: %w", file.format, *file.path, err))
				} else {
					file.published = true
				}
			}
		}
		return result
	}
	// Losing only the final checkpoint leaves a complete report. Render it, but
	// write nothing that later runs would take for the result of a saved one.
	var finalErr *campaign.FinalCheckpointError
	errors.As(err, &finalErr)
	if err != nil && finalErr == nil {
		fmt.Fprintln(safeErr, err)
		if report.Evaluation == "baseline-failed" {
			if writeErr := writeReports(); writeErr != nil {
				fmt.Fprintln(safeErr, writeErr)
			}
		}
		return 1
	}
	if report.Interrupted {
		fmt.Fprintf(safeErr, "warning: interrupted; wrote partial report (%s)\n", unfinishedCounts(report))
	}
	if report.KillGraceExpired > 0 && !cfg.Quiet {
		fmt.Fprintf(safeErr, "warning: %d process(es) exceeded --kill-grace (%s) and required SIGKILL (raise --kill-grace or handle SIGTERM in TestMain)\n",
			report.KillGraceExpired, cfg.KillGrace)
	}
	if finalErr != nil {
		if *writeBaselinePath != "" {
			fmt.Fprintf(safeErr, "not writing baseline %s: the final checkpoint was not saved\n", *writeBaselinePath)
		}
		if *emitTodosPath != "" {
			fmt.Fprintf(safeErr, "not writing TODO tests to %s: the final checkpoint was not saved\n", *emitTodosPath)
		}
	}
	if *writeBaselinePath != "" && finalErr == nil {
		if report.Incomplete != 0 || report.Interrupted {
			fmt.Fprintln(safeErr, "cannot write a baseline from an incomplete campaign")
		} else {
			explicitNarrowPatterns := len(cfg.Patterns) > 0 && !slices.Equal(cfg.Patterns, []string{"./..."})
			narrowComparison := cfg.Comparison != "" && cfg.Comparison != "all"
			scoped := report.Scoped || explicitNarrowPatterns || len(cfg.Lines) > 0 || cfg.Since != "" || cfg.Shard != "" || len(cfg.ExcludeFiles) > 0 || len(cfg.Rules) > 0 || len(cfg.ExcludeRules) > 0 || cfg.TestRun != "" || cfg.SkipTest != "" || narrowComparison || cfg.Tags != "" || cfg.SourceOnly || cfg.IncludeGenerated || cfg.Conventional
			res, err := reporting.WriteBaselineWithOptions(*writeBaselinePath, report, findingID, reporting.WriteBaselineOptions{Scoped: scoped, ComparisonOnly: !cfg.Full && !cfg.SourceOnly, Dir: cfg.Dir})
			if err != nil {
				fmt.Fprintln(safeErr, err)
				return 1
			}
			if !cfg.Quiet {
				var details []string
				if res.Preserved > 0 {
					details = append(details, fmt.Sprintf("%d out-of-scope preserved", res.Preserved))
				}
				if res.Removed > 0 {
					details = append(details, fmt.Sprintf("%d removed", res.Removed))
				}
				if len(details) > 0 {
					fmt.Fprintf(safeErr, "wrote baseline %s (%d findings; %s)\n", *writeBaselinePath, res.Count, strings.Join(details, ", "))
				} else {
					fmt.Fprintf(safeErr, "wrote baseline %s (%d findings)\n", *writeBaselinePath, res.Count)
				}
			}
		}
	}
	if *baselinePath != "" {
		filtered := report.Findings[:0]
		for _, finding := range report.Findings {
			match := baseline.Check(finding, findingID)
			if match.Suppressed {
				report.Suppressed++
			} else {
				if match.Mismatched && !cfg.Quiet {
					fmt.Fprintf(safeErr, "warning: baseline entry %s at %s did not match finding metadata (%s); not suppressing\n",
						SanitizeInline(match.MatchedID),
						reporting.FormatLocation(SanitizeInline(finding.File), finding.Line, finding.Column),
						SanitizeInline(match.Detail))
				}
				filtered = append(filtered, finding)
			}
		}
		report.Findings = filtered
		if len(report.WitnessFiles) > 0 {
			report.WitnessFiles = campaign.MergeSourceWitnessFiles(report.Findings)
		}
		report.Reconcile()
	}
	if *emitTodosPath != "" && finalErr == nil {
		written, alreadyDeclared, todoErr := emitTodosFile(*emitTodosPath, report)
		if todoErr != nil {
			fmt.Fprintln(safeErr, todoErr)
			return 1
		}
		if !cfg.Quiet {
			switch {
			case written == 0 && alreadyDeclared == 0:
				fmt.Fprintf(safeErr, "note: no unsuppressed gaps; skipping --emit-todos %s\n", *emitTodosPath)
			case written == 0:
				fmt.Fprintf(safeErr, "note: all %d gap stub(s) already exist in the package; skipping --emit-todos %s\n", alreadyDeclared, *emitTodosPath)
			case alreadyDeclared > 0:
				fmt.Fprintf(safeErr, "wrote %d TODO test stub(s) to %s (%d already declared)\n", written, *emitTodosPath, alreadyDeclared)
			default:
				fmt.Fprintf(safeErr, "wrote %d TODO test stub(s) to %s\n", written, *emitTodosPath)
			}
		}
	}
	if refreshesReportCache && finalErr == nil {
		if cacheErr := writeLastReportCache(cfg.Dir, report); cacheErr != nil {
			// The tombstone written before the run is still in place unless
			// another run replaced it; this run's temp file is already removed.
			if !cfg.Quiet {
				fmt.Fprintf(safeErr, "warning: could not update the report cache (explain needs --from for this run): %v\n", SanitizeInline(cacheErr.Error()))
			}
		}
	}
	err = writeReports()
	if err != nil {
		fmt.Fprintln(safeErr, err)
	}
	if finalErr != nil {
		fmt.Fprintln(safeErr, finalErr)
	}
	if err != nil || finalErr != nil {
		return 1
	}
	code := exitCodeForReport(report, isBaselineCmd, *ignoreLikelyEquiv)
	if code == exitGaps && !failOnGaps {
		return 0
	}
	return code
}

type namedPath struct {
	report *reportFile
	flag   string
	path   *string
}

// Resolve the parent before cleaning the path: link/.. refers to the
// target's parent. Keep the final component for the no-symlink check.
func resolveDestination(path string, allowMissingDirs bool) (string, error) {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("expected a file path, got %q", path)
	}
	if !filepath.IsAbs(dir) && filepath.VolumeName(dir) == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = cwd + string(filepath.Separator) + dir
	}
	parent, err := filepath.EvalSymlinks(dir)
	if allowMissingDirs && errors.Is(err, os.ErrNotExist) {
		// --emit-todos creates missing directories. Resolve the existing
		// prefix without cleaning across any symlink.
		parent, err = resolveDestination(strings.TrimRight(filepath.FromSlash(dir), string(filepath.Separator)), true)
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, name), nil
}

func outputInfo(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to replace symlink %q", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("path %q is not a regular file", path)
	}
	return info, nil
}

// Probe only ambiguous missing names. Case sensitivity can differ between
// directories on the same host, so an OS-wide default is insufficient.
func caseAlias(a, b string) (bool, error) {
	if !strings.EqualFold(a, b) {
		return false, nil
	}
	dir := filepath.Dir(a)
	probe, err := os.CreateTemp(dir, ".tmt-case-*")
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) || errors.Is(err, os.ErrNotExist) {
		// The parent cannot be probed. Publication also checks for new aliases.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer os.Remove(probe.Name())
	if err := probe.Close(); err != nil {
		return false, err
	}
	other := filepath.Join(filepath.Dir(b), strings.ToUpper(filepath.Base(probe.Name())))
	info, err := os.Lstat(other)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	original, err := os.Lstat(probe.Name())
	return err == nil && os.SameFile(original, info), err
}

// Use the checked paths for both publication and checkpoint exclusions.
func validatePaths(paths []namedPath, out, errOut io.Writer) error {
	type destination struct {
		flag, path string
		info       os.FileInfo
	}
	var seen []destination
	// Shell redirection may use a different name for the same inode.
	// Allow stdout and stderr to share a file with one another.
	for _, stream := range []struct {
		name   string
		writer io.Writer
	}{{"stdout", out}, {"stderr", errOut}} {
		if file, ok := stream.writer.(*os.File); ok {
			if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
				seen = append(seen, destination{flag: stream.name, info: info})
			}
		}
	}
	for _, item := range paths {
		if *item.path == "" {
			continue
		}
		cache := item.flag == "report cache"
		path, err := resolveDestination(*item.path, item.flag == "--emit-todos" || cache)
		// An unavailable cache is only a warning.
		if cache && err != nil {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", item.flag, err)
		}
		var info os.FileInfo
		if item.flag == "--baseline" || item.flag == "--config" || cache || item.flag == "--emit-todos" {
			// The baseline is read-only. TODO files have their own
			// no-overwrite check, including dangling symlinks.
			info, err = os.Stat(path)
			if cache && err != nil && !errors.Is(err, os.ErrNotExist) {
				continue
			}
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		} else {
			info, err = outputInfo(path)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", item.flag, err)
		}
		for _, prior := range seen {
			if prior.flag == "--baseline" && item.flag == "--write-baseline" || prior.flag == "--config" && item.flag == "--baseline" {
				continue
			}
			same := prior.path == path || prior.info != nil && info != nil && os.SameFile(prior.info, info)
			if !same && prior.info == nil && info == nil {
				same, err = caseAlias(prior.path, path)
				if err != nil {
					return fmt.Errorf("%s and %s: %w", prior.flag, item.flag, err)
				}
			}
			if same {
				return fmt.Errorf("%s and %s refer to the same file %q", prior.flag, item.flag, *item.path)
			}
		}
		if item.report != nil {
			item.report.initial = info
			item.report.parent, err = os.Stat(filepath.Dir(path))
			if err != nil {
				return fmt.Errorf("%s: %w", item.flag, err)
			}
		}
		*item.path = path
		seen = append(seen, destination{item.flag, path, info})
	}
	return nil
}

type reportFile struct {
	format          string
	path            *string
	parent, initial os.FileInfo
	published       bool
}

// Anchor both the temporary file and publication to the checked directory.
// A path replacement during rendering cannot redirect either operation.
func (f reportFile) write(render func(io.Writer, string) error) error {
	dir, base := filepath.Dir(*f.path), filepath.Base(*f.path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	parent, err := root.Stat(".")
	if err != nil {
		return err
	}
	if f.parent == nil || !os.SameFile(parent, f.parent) {
		return errors.New("report parent directory changed")
	}
	check := func() (exists bool, err error) {
		current, err := os.Stat(dir)
		if err != nil {
			return false, err
		}
		if !os.SameFile(current, parent) {
			return false, errors.New("report parent directory changed")
		}
		info, err := root.Lstat(base)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() || f.initial == nil || !os.SameFile(info, f.initial) ||
			info.Size() != f.initial.Size() || !info.ModTime().Equal(f.initial.ModTime()) {
			return false, errors.New("report destination changed or aliases another output")
		}
		return true, nil
	}
	initialExists, err := check()
	if err != nil {
		return err
	}
	perm := os.FileMode(0644)
	if f.initial != nil {
		perm = f.initial.Mode().Perm()
	}
	name := ".tmt-report-" + rand.Text()
	tmp, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer root.Remove(name)
	err = render(tmp, f.format)
	if err == nil && f.initial != nil {
		err = tmp.Chmod(perm)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	exists, err := check()
	if err != nil {
		return err
	}
	if !initialExists {
		if exists {
			return errors.New("report destination changed or aliases another output")
		}
		// Link publishes the complete file only if the name is still free.
		return root.Link(name, base)
	}
	if !exists {
		// Link publishes the complete file only if the name is still free.
		return root.Link(name, base)
	}
	return root.Rename(name, base)
}

// relativeTo returns path relative to dir, or path itself if that is impossible.
func relativeTo(dir, path string) string {
	if rel, err := filepath.Rel(dir, path); err == nil {
		return rel
	}
	return path
}

// exitGaps is the exit code of a complete run that found unsuppressed gaps.
const exitGaps = 2

// validateReportFormat checks the effective --format and --markdown-summary
// after .tmt.toml values have been merged.
func validateReportFormat(format string, markdownSummary bool) error {
	switch format {
	case "text", "json", "jsonl", "sarif", "markdown":
	default:
		return fmt.Errorf("invalid report format %q", format)
	}
	if markdownSummary && format != "markdown" {
		return errors.New("--markdown-summary requires --format markdown")
	}
	return nil
}

// unfinishedCounts names both counts, because candidates can lack a verdict
// although all of them ran: a timeout still waiting for its serial recheck is
// incomplete, not unevaluated.
func unfinishedCounts(report campaign.Report) string {
	counts := fmt.Sprintf("%d unevaluated", report.Unevaluated)
	if report.Incomplete > 0 {
		counts += fmt.Sprintf(", %d incomplete", report.Incomplete)
	}
	return counts
}

func exitCodeForReport(report campaign.Report, isBaselineCmd, ignoreLikelyEquiv bool) int {
	if report.Incomplete != 0 {
		return 3
	}
	if isBaselineCmd {
		return 0
	}
	for _, finding := range report.Findings {
		if reporting.IsGap(finding.Status) {
			if ignoreLikelyEquiv && isLikelyEquivalentGateExempt(finding) {
				continue
			}
			return exitGaps
		}
	}
	return 0
}

func isLikelyEquivalentGateExempt(f campaign.Finding) bool {
	if f.LikelyEquivalent == nil || f.Status == "weakened-test" {
		return false
	}
	if f.Witness != nil && f.Witness.Verified {
		return false
	}
	if f.SourceWitness != nil && f.SourceWitness.Verified {
		return false
	}
	return true
}

func findingID(f campaign.Finding) string { return f.ID }

func buildSARIFPaths(dir string, workspaceDirs []string) reporting.SARIFPaths {
	projectDir := dir
	if absDir, absErr := filepath.Abs(projectDir); absErr == nil {
		projectDir = absDir
	}
	if evalDir, evalErr := filepath.EvalSymlinks(projectDir); evalErr == nil {
		projectDir = evalDir
	}
	gitCtx, gitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	root, _ := exec.CommandContext(gitCtx, "git", "-C", projectDir, "rev-parse", "--show-toplevel").Output()
	gitCancel()
	repoDir := strings.TrimSpace(string(root))
	if repoDir != "" {
		if evalRepo, evalErr := filepath.EvalSymlinks(repoDir); evalErr == nil {
			repoDir = evalRepo
		}
	}
	return reporting.SARIFPaths{
		ProjectDir:    projectDir,
		RepositoryDir: repoDir,
		WorkspaceDirs: workspaceDirs,
	}
}

func writeStructuredReport(out io.Writer, format string, report campaign.Report) error {
	switch format {
	case "json":
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			return err
		}
		_, err := out.Write(buf.Bytes())
		return err
	case "jsonl":
		return reporting.WriteJSONL(out, report, findingID)
	default:
		return fmt.Errorf("unsupported structured format %q", format)
	}
}

func usage(out io.Writer) {
	fmt.Fprintln(out, "Usage: targeted-mutation-go analyze [flags] [packages...]")
	fmt.Fprintln(out, "       targeted-mutation-go baseline --out <FILE> [flags] [packages...]")
	fmt.Fprintln(out, "       targeted-mutation-go explain <id|file:line[:col]> [--from FILE] [--dir DIR]")
	fmt.Fprintln(out, "       targeted-mutation-go version")
	fmt.Fprintln(out, "Package patterns default to ./...; pass analyze --help for all options.")
	fmt.Fprintln(out, "The default profile covers comparisons, logic, arithmetic, guards, returns, min/max and order.")
	fmt.Fprintln(out, "List its rules with analyze --list-rules and narrow it with --rule and --exclude-rule.")
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		return "targeted-mutation-go " + info.Main.Version
	}
	return "targeted-mutation-go (development build)"
}

func verifiedCheckKey(f campaign.Finding) (string, bool) {
	if f.Witness != nil && f.Witness.Verified && f.Witness.Call != "" {
		return fmt.Sprintf("%s\x00%s\x00%t", f.File, f.Witness.Call, f.Witness.Original), true
	}
	if f.SourceWitness != nil && f.SourceWitness.Verified && f.SourceWitness.Call != "" {
		return fmt.Sprintf("%s\x00%s\x00%s", f.File, f.SourceWitness.Call, f.SourceWitness.Original), true
	}
	return "", false
}

// thresholdsText names the constants the tests cannot tell apart, or is empty.
func thresholdsText(finding campaign.Finding) string {
	bounds := finding.Interval
	if len(bounds) != 2 {
		return ""
	}
	if len(finding.DisplayInterval) == 2 {
		bounds = finding.DisplayInterval
	}
	return fmt.Sprintf("observed-equivalent thresholds: %s..%s", SanitizeInline(bounds[0]), SanitizeInline(bounds[1]))
}

// witnessText names the call or operand value that tells the mutant apart.
func witnessText(witness *campaign.Witness) string {
	if witness.Call != "" {
		return fmt.Sprintf("add a check for %s == %t (mutant: %t)", SanitizeInline(witness.Call), witness.Original, witness.Mutant)
	}
	input := witness.Input
	if witness.DisplayInput != "" {
		input = witness.DisplayInput
	}
	return fmt.Sprintf("distinguishing operand: %s = %s (original: %t, mutant: %t)",
		SanitizeInline(witness.Operand), SanitizeInline(input), witness.Original, witness.Mutant)
}

func sourceWitnessText(witness *campaign.SourceWitness) string {
	return fmt.Sprintf("verified with %s (original %s, mutant %s)",
		SanitizeInline(witness.Call), SanitizeInline(witness.Original), SanitizeInline(witness.Mutated))
}

func writeFindingBody(text *strings.Builder, finding campaign.Finding, prefix string, includeWitness bool, mergedFiles map[string]bool) {
	label := strings.ToUpper(strings.ReplaceAll(SanitizeInline(finding.Status), "-", " "))
	fmt.Fprintf(text, "%s%s %s\n", prefix, label, reporting.FormatLocation(SanitizeInline(finding.File), finding.Line, finding.Column))
	if finding.Expression != "" {
		fmt.Fprintf(text, "  expression: %s\n", SanitizeInline(finding.Expression))
	}
	if mutation := finding.MutationText(); mutation != "" {
		if finding.Evidence != "" {
			fmt.Fprintf(text, "  mutation: %s [%s]\n", SanitizeInline(mutation), SanitizeInline(finding.Evidence))
		} else {
			fmt.Fprintf(text, "  mutation: %s\n", SanitizeInline(mutation))
		}
	}
	if thresholds := thresholdsText(finding); thresholds != "" {
		fmt.Fprintf(text, "  %s\n", thresholds)
	}
	if includeWitness {
		if witness := finding.Witness; witness != nil {
			text.WriteString("  " + witnessText(witness))
			if witness.Verified {
				text.WriteString(" [verified]")
			}
			text.WriteByte('\n')
			writeSuggestion(text, witness.Code)
		}
		if witness := finding.SourceWitness; witness != nil {
			fmt.Fprintf(text, "  %s\n", sourceWitnessText(witness))
			if witness.SuggestedFile != "" {
				fmt.Fprintf(text, "  suggested file: %s\n", SanitizeInline(witness.SuggestedFile))
			}
			if !mergedFiles[witness.SuggestedFile] {
				writeSuggestion(text, witness.Code)
			}
		}
	}
	if len(finding.Packages) != 0 {
		pkgs := make([]string, len(finding.Packages))
		for i, p := range finding.Packages {
			pkgs[i] = SanitizeInline(p)
		}
		fmt.Fprintf(text, "  test packages: %s\n", strings.Join(pkgs, ", "))
	}
	if len(finding.Tests) != 0 {
		label := "failing tests"
		switch finding.Status {
		case "assertion-gap":
			label = "tests that observed the change"
		case "input-gap":
			label = "tests that reached the site"
		}
		tests := make([]string, len(finding.Tests))
		for i, name := range finding.Tests {
			tests[i] = SanitizeInline(name)
		}
		fmt.Fprintf(text, "  %s: %s\n", label, strings.Join(tests, ", "))
	}
	if finding.Detail != "" {
		for line := range strings.SplitSeq(SanitizeBlock(finding.Detail), "\n") {
			fmt.Fprintf(text, "  %s\n", line)
		}
	}
	if le := finding.LikelyEquivalent; le != nil {
		fmt.Fprintf(text, "  likely-equivalent: %s\n", SanitizeInline(le.Reason))
		if le.Counterexample != "" {
			fmt.Fprintf(text, "  counterexample: %s\n", SanitizeInline(le.Counterexample))
		}
		fmt.Fprintf(text, "  suppress: %s\n", SanitizeInline(le.IgnoreHint))
	}
	if finding.ID != "" {
		fmt.Fprintf(text, "  id: %s\n", SanitizeInline(finding.ID))
	}
}

func writeText(out io.Writer, report campaign.Report, showNonViable bool) error {
	var text strings.Builder
	visible := make([]campaign.Finding, 0, len(report.Findings))
	unreachedCountByFile := make(map[string]int)
	hasNonUnreachedByFile := make(map[string]bool)
	for _, finding := range report.Findings {
		if finding.Status == "non-viable" && !showNonViable {
			continue
		}
		if finding.Status == "unreached" {
			unreachedCountByFile[finding.File]++
		} else {
			hasNonUnreachedByFile[finding.File] = true
		}
	}
	collapsedUnreachedFiles := make(map[string]int)
	for file, count := range unreachedCountByFile {
		if count >= 2 && !hasNonUnreachedByFile[file] {
			collapsedUnreachedFiles[file] = count
		}
	}
	for _, finding := range report.Findings {
		if finding.Status == "non-viable" && !showNonViable {
			continue
		}
		if finding.Status == "unreached" && collapsedUnreachedFiles[finding.File] > 0 {
			continue
		}
		visible = append(visible, finding)
	}
	groups := make(map[string][]int)
	for i, finding := range visible {
		if key, ok := verifiedCheckKey(finding); ok {
			groups[key] = append(groups[key], i)
		}
	}
	fileDistinctChecks := make(map[string]map[string]bool)
	for _, finding := range visible {
		if w := finding.SourceWitness; w != nil && w.Verified && w.SuggestedFile != "" && w.Code != "" {
			if fileDistinctChecks[w.SuggestedFile] == nil {
				fileDistinctChecks[w.SuggestedFile] = make(map[string]bool)
			}
			fileDistinctChecks[w.SuggestedFile][w.Call+"\x00"+w.Original] = true
		}
	}
	mergedFiles := make(map[string]bool)
	for file, checks := range fileDistinctChecks {
		if len(checks) > 1 {
			mergedFiles[file] = true
		}
	}
	subHunks, absorbedSubHunks := reporting.GroupSubHunkReverts(visible)
	emitted := make([]bool, len(visible))
	for i, finding := range visible {
		if emitted[i] || absorbedSubHunks[i] {
			continue
		}
		key, ok := verifiedCheckKey(finding)
		if !ok || len(groups[key]) < 2 {
			emitted[i] = true
			writeFindingBody(&text, finding, "", true, mergedFiles)
			if subs := subHunks[i]; len(subs) > 0 {
				text.WriteString("  contained sub-hunks:\n")
				for _, sub := range subs {
					subLoc := reporting.FormatLocation(SanitizeInline(sub.File), sub.Line, sub.Column)
					if sub.ID != "" {
						fmt.Fprintf(&text, "    - %s: %s (id: %s)\n", subLoc, SanitizeInline(sub.MutationText()), SanitizeInline(sub.ID))
					} else {
						fmt.Fprintf(&text, "    - %s: %s\n", subLoc, SanitizeInline(sub.MutationText()))
					}
				}
			}
			text.WriteByte('\n')
			continue
		}
		members := groups[key]
		var repWitness *campaign.Witness
		var repSource *campaign.SourceWitness
		distinctMutants := make(map[string]bool)
		for _, memberIdx := range members {
			member := visible[memberIdx]
			if member.Witness != nil && member.Witness.Verified {
				distinctMutants[fmt.Sprintf("%t", member.Witness.Mutant)] = true
			} else if member.SourceWitness != nil && member.SourceWitness.Verified {
				distinctMutants[member.SourceWitness.Mutated] = true
			}
		}
		sameMutant := len(distinctMutants) == 1
		for idx, memberIdx := range members {
			emitted[memberIdx] = true
			member := visible[memberIdx]
			prefix := ""
			if idx > 0 {
				prefix = "+ "
			}
			writeFindingBody(&text, member, prefix, false, mergedFiles)
			if !sameMutant {
				if member.Witness != nil && member.Witness.Verified {
					fmt.Fprintf(&text, "  mutant returns: %t\n", member.Witness.Mutant)
				} else if member.SourceWitness != nil && member.SourceWitness.Verified {
					fmt.Fprintf(&text, "  mutant returns: %s\n", SanitizeInline(member.SourceWitness.Mutated))
				}
			}
			if repWitness == nil && member.Witness != nil && member.Witness.Verified {
				repWitness = member.Witness
			}
			if repSource == nil && member.SourceWitness != nil && member.SourceWitness.Verified {
				repSource = member.SourceWitness
			}
		}
		if repWitness != nil {
			if sameMutant {
				fmt.Fprintf(&text, "  shared check catches %d mutations: %s == %t (mutant: %t) [verified]\n",
					len(members), SanitizeInline(repWitness.Call), repWitness.Original, repWitness.Mutant)
			} else {
				fmt.Fprintf(&text, "  shared check catches %d mutations: %s == %t [verified]\n",
					len(members), SanitizeInline(repWitness.Call), repWitness.Original)
			}
			writeSuggestion(&text, repWitness.Code)
		} else if repSource != nil {
			if sameMutant {
				fmt.Fprintf(&text, "  shared check catches %d mutations: %s (original %s, mutant %s) [verified]\n",
					len(members), SanitizeInline(repSource.Call), SanitizeInline(repSource.Original), SanitizeInline(repSource.Mutated))
			} else {
				fmt.Fprintf(&text, "  shared check catches %d mutations: %s == %s [verified]\n",
					len(members), SanitizeInline(repSource.Call), SanitizeInline(repSource.Original))
			}
			if repSource.SuggestedFile != "" {
				fmt.Fprintf(&text, "  suggested file: %s\n", SanitizeInline(repSource.SuggestedFile))
			}
			if !mergedFiles[repSource.SuggestedFile] {
				writeSuggestion(&text, repSource.Code)
			}
		}
		text.WriteByte('\n')
	}
	if len(mergedFiles) > 0 {
		witnessFiles := campaign.MergeSourceWitnessFiles(visible)
		for _, wf := range witnessFiles {
			if !mergedFiles[wf.File] && !mergedFiles[strings.TrimSuffix(wf.File, "_test.go")+"_test.go"] {
				// Emit all files produced from merged destinations (including collision-split files).
				matchedOrigin := false
				for orig := range mergedFiles {
					prefix := strings.TrimSuffix(orig, "_test.go") + "_"
					if strings.HasPrefix(wf.File, prefix) {
						matchedOrigin = true
						break
					}
				}
				if !matchedOrigin {
					continue
				}
			}
			fmt.Fprintf(&text, "SUGGESTED TEST FILE %s\n", SanitizeInline(wf.File))
			writeSuggestion(&text, wf.Code)
			text.WriteByte('\n')
		}
	}
	if len(collapsedUnreachedFiles) > 0 {
		files := make([]string, 0, len(collapsedUnreachedFiles))
		for file := range collapsedUnreachedFiles {
			files = append(files, file)
		}
		slices.Sort(files)
		for _, file := range files {
			fmt.Fprintf(&text, "UNREACHED FILE %s (%d unreached sites; consider --exclude-file)\n",
				SanitizeInline(file), collapsedUnreachedFiles[file])
		}
		text.WriteByte('\n')
	}
	if report.Evaluation != "listed" {
		if fileSummaries := reporting.SummarizeGapsByFile(report.Findings); len(fileSummaries) >= 2 {
			text.WriteString("Gaps by file:\n")
			for _, s := range fileSummaries {
				fmt.Fprintf(&text, "  %s: %d (%d input-gap, %d assertion-gap, %d other)\n",
					SanitizeInline(s.File), s.Total, s.InputGaps, s.AssertionGaps, s.OtherGaps)
			}
			text.WriteByte('\n')
		}
	}
	if report.Evaluation == "listed" {
		if wc := report.WeakenedCheck; wc != nil {
			if wc.Note != "" {
				fmt.Fprintf(&text, "note: %s\n", SanitizeInline(wc.Note))
			}
			if len(wc.ChangedTestFiles) > 0 {
				files := make([]string, len(wc.ChangedTestFiles))
				for i, f := range wc.ChangedTestFiles {
					files[i] = SanitizeInline(f)
				}
				fmt.Fprintf(&text, "  changed test files: %s\n", strings.Join(files, ", "))
			}
			if len(wc.TestPackages) > 0 {
				pkgs := make([]string, len(wc.TestPackages))
				for i, p := range wc.TestPackages {
					pkgs[i] = SanitizeInline(p)
				}
				fmt.Fprintf(&text, "  test packages: %s\n", strings.Join(pkgs, ", "))
			}
		}
		fmt.Fprintf(&text, "%d sites, %d candidates", report.Sites, len(report.Findings))
		if report.Suppressed > 0 {
			fmt.Fprintf(&text, ", %d suppressed", report.Suppressed)
		}
		text.WriteByte('\n')
		_, err := io.WriteString(out, text.String())
		return err
	}
	if report.UnsupportedGo != nil {
		fmt.Fprintf(&text, "NOT EVALUATED %s\n", SanitizeInline(report.UnsupportedGo.Message))
	}
	fmt.Fprintf(&text, "%d sites, %d test binaries, %d probe replays (%d avoided), %d source runs, %d killed",
		report.Sites, report.Builds, report.Replays, report.Skipped, report.SourceRuns, report.Killed)
	if report.TimedOut > 0 {
		fmt.Fprintf(&text, " (%d timed out)", report.TimedOut)
	}
	// Use the counts aggregated by Report.Reconcile so text output and JSON agree.
	weakenedCount := report.WeakenedTests
	likelyEquiv := report.LikelyEquivalent
	fmt.Fprintf(&text, ", %d survived", report.Survived)
	var survivedNotes []string
	if weakenedCount > 0 {
		survivedNotes = append(survivedNotes, fmt.Sprintf("%d weakened-test", weakenedCount))
	}
	if likelyEquiv > 0 {
		survivedNotes = append(survivedNotes, fmt.Sprintf("%d likely-equivalent", likelyEquiv))
	}
	if len(survivedNotes) > 0 {
		fmt.Fprintf(&text, " (%s)", strings.Join(survivedNotes, ", "))
	}
	fmt.Fprintf(&text, ", %d unreached, %d non-viable, %d incomplete",
		report.Unreached, report.Rejected, report.Incomplete)
	if report.Suppressed > 0 {
		fmt.Fprintf(&text, ", %d suppressed", report.Suppressed)
	}
	if report.Resumed > 0 {
		fmt.Fprintf(&text, ", %d resumed", report.Resumed)
	}
	if report.Audited > 0 {
		fmt.Fprintf(&text, ", %d audited", report.Audited)
	}
	if report.PreviousRuns > 0 {
		fmt.Fprintf(&text, ", %d previous test runs", report.PreviousRuns)
	}
	if report.Interrupted {
		fmt.Fprintf(&text, ", interrupted (%d unevaluated)", report.Unevaluated)
	}
	if report.KillGraceExited > 0 || report.KillGraceExpired > 0 {
		fmt.Fprintf(&text, ", kill-grace (%d graceful, %d forced SIGKILL)", report.KillGraceExited, report.KillGraceExpired)
	}
	if wcText := reporting.FormatWeakenedChecks(report.WeakenedChecks); wcText != "" {
		fmt.Fprintf(&text, "; weakened-test checks: %s", SanitizeInline(wcText))
	}
	text.WriteByte('\n')
	_, err := io.WriteString(out, text.String())
	return err
}

func writeSuggestion(out *strings.Builder, code string) {
	if code != "" {
		for line := range strings.SplitSeq(strings.TrimSpace(SanitizeBlock(code)), "\n") {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}
}

type boolFlag interface {
	flag.Value
	IsBoolFlag() bool
}

func reorderAnalyzeArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			flags = append(flags, "--")
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		flags = append(flags, arg)
		trimmed := strings.TrimLeft(arg, "-")
		if strings.IndexByte(trimmed, '=') >= 0 {
			continue
		}
		f := fs.Lookup(trimmed)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 >= len(args) {
			return nil, fmt.Errorf("flag needs an argument: -%s", trimmed)
		}
		i++
		flags = append(flags, args[i])
	}
	return append(flags, positional...), nil
}

func suggestUnknownFlag(fs *flag.FlagSet, parseErr error) string {
	if fs == nil || parseErr == nil {
		return ""
	}
	const prefix = "flag provided but not defined: -"
	msg := parseErr.Error()
	idx := strings.Index(msg, prefix)
	if idx < 0 {
		return ""
	}
	bad := strings.TrimLeft(strings.TrimSpace(msg[idx+len(prefix):]), "-")
	if bad == "" {
		return ""
	}
	var names []string
	fs.VisitAll(func(f *flag.Flag) {
		names = append(names, f.Name)
	})
	best := ""
	bestDist := 3 // suggest only within edit distance <= 2 (or <=3 for longer flags)
	if len(bad) >= 8 {
		bestDist = 4
	}
	for _, name := range names {
		d := levenshtein(bad, name)
		if d < bestDist || (d == bestDist && best != "" && name < best) {
			bestDist = d
			best = name
		}
	}
	return best
}

func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min(curr[j-1]+1, min(prev[j]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}
