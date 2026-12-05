package campaign

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestFormatETA(t *testing.T) {
	cases := []struct {
		name string
		d    time.Duration
		want string
	}{
		{"negative", -5 * time.Second, "<1s"},
		{"zero", 0, "<1s"},
		{"subsecond", 500 * time.Millisecond, "<1s"},
		{"just_below_1s", 999 * time.Millisecond, "<1s"},
		{"exact_1s", time.Second, "1s"},
		{"seconds", 42 * time.Second, "42s"},
		{"max_seconds", 59 * time.Second, "59s"},
		{"round_to_1m", 59600 * time.Millisecond, "1m"},
		{"exact_1m", time.Minute, "1m"},
		{"min_and_sec", 90 * time.Second, "1m30s"},
		{"min_zero_padded_sec", 65 * time.Second, "1m05s"},
		{"max_min_sec", 59*time.Minute + 59*time.Second, "59m59s"},
		{"round_to_1h", 59*time.Minute + 59600*time.Millisecond, "1h"},
		{"exact_1h", time.Hour, "1h"},
		{"hour_and_min", time.Hour + 5*time.Minute, "1h05m"},
		{"multi_hour", 2*time.Hour + 30*time.Minute, "2h30m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatETA(tc.d); got != tc.want {
				t.Fatalf("formatETA(%v) = %q, want %q", tc.d, got, tc.want)
			}
		})
	}
}

func TestEstimatePhaseDuration(t *testing.T) {
	cases := []struct {
		name   string
		count  int
		jobs   int
		perJob time.Duration
		want   time.Duration
	}{
		{"zero_count", 0, 4, time.Second, 0},
		{"negative_count", -1, 4, time.Second, 0},
		{"zero_per_job", 3, 4, 0, 0},
		{"jobs_zero_clamped", 3, 0, 2 * time.Second, 6 * time.Second},
		{"single_wave_underfull", 1, 4, 2 * time.Second, 2 * time.Second},
		{"single_wave_exact", 4, 4, 2 * time.Second, 2 * time.Second},
		{"two_waves", 5, 4, 2 * time.Second, 4 * time.Second},
		{"serial", 5, 1, 2 * time.Second, 10 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := estimatePhaseDuration(tc.count, tc.jobs, tc.perJob); got != tc.want {
				t.Fatalf("estimatePhaseDuration(%d, %d, %v) = %v, want %v", tc.count, tc.jobs, tc.perJob, got, tc.want)
			}
		})
	}
}

func TestFormatEvaluationETA_PICT(t *testing.T) {
	// Generated from docs.local/coverage-ledger/feat+eta-and-scope-diagnostics/eta.pict
	// with seed file eta.seed.tsv (all 13 cases).
	cases := []struct {
		quiet           bool
		probeReplays    int
		sourceMutations int
		jobs            int
		baselineMS      int
	}{
		{false, 0, 0, 1, 200},
		{false, 1, 0, 1, 200},
		{false, 0, 5, 4, 75000},
		{false, 5, 5, 4, 3000},
		{true, 5, 5, 4, 3000},
		{true, 1, 1, 4, 200},
		{true, 5, 5, 1, 200},
		{true, 5, 1, 1, 75000},
		{true, 5, 0, 4, 75000},
		{false, 1, 1, 1, 3000},
		{true, 1, 5, 4, 75000},
		{true, 0, 0, 1, 3000},
		{true, 0, 1, 4, 3000},
	}
	for idx, tc := range cases {
		base := time.Duration(tc.baselineMS) * time.Millisecond
		got := formatEvaluationETA(tc.probeReplays, tc.sourceMutations, tc.jobs, base, base, base)
		total := tc.probeReplays + tc.sourceMutations
		if total == 0 {
			if got != "" {
				t.Fatalf("case %d: expected empty string for 0 candidates, got %q", idx, got)
			}
			continue
		}
		if !strings.HasPrefix(got, "tmt: estimating ~") {
			t.Fatalf("case %d: unexpected prefix in %q", idx, got)
		}
		if tc.probeReplays > 0 && tc.sourceMutations > 0 {
			if !strings.Contains(got, "probe replay(s) + ") || !strings.Contains(got, "source mutation(s)") {
				t.Fatalf("case %d: expected combined breakdown, got %q", idx, got)
			}
		} else if tc.probeReplays > 0 {
			if !strings.Contains(got, "probe replay(s)") || strings.Contains(got, "source mutation(s)") {
				t.Fatalf("case %d: expected probe-only breakdown, got %q", idx, got)
			}
		} else {
			if !strings.Contains(got, "source mutation(s)") || strings.Contains(got, "probe replay(s)") {
				t.Fatalf("case %d: expected source-only breakdown, got %q", idx, got)
			}
		}
		if tc.probeReplays == 0 && tc.sourceMutations == 5 && tc.jobs == 4 && tc.baselineMS == 75000 {
			// ceil(5/4) = 2 waves * 75s = 150s = 2m30s
			if !strings.Contains(got, "estimating ~2m30s for 5 candidate(s) (5 source mutation(s), 4 job(s), baseline 1m15s)") {
				t.Fatalf("case %d: unexpected exact ETA line: %q", idx, got)
			}
		}
	}
	// Distinct probePerJob vs sourcePerJob and fallback when either is 0.
	distinct := formatEvaluationETA(2, 3, 2, 2*time.Second, 10*time.Second, 10*time.Second)
	// probe: ceil(2/2)*2s = 2s; source: ceil(3/2)*10s = 20s; total = 22s.
	if !strings.Contains(distinct, "estimating ~22s for 5 candidate(s) (2 probe replay(s) + 3 source mutation(s), 2 job(s), baseline 10s)") {
		t.Fatalf("unexpected distinct-phase ETA line: %q", distinct)
	}
	fallbackProbe := formatEvaluationETA(2, 0, 1, 0, 0, 5*time.Second)
	if !strings.Contains(fallbackProbe, "estimating ~10s for 2 candidate(s) (2 probe replay(s), 1 job(s), baseline 5s)") {
		t.Fatalf("unexpected probe fallback ETA line: %q", fallbackProbe)
	}
	fallbackSource := formatEvaluationETA(0, 2, 1, 0, 0, 5*time.Second)
	if !strings.Contains(fallbackSource, "estimating ~10s for 2 candidate(s) (2 source mutation(s), 1 job(s), baseline 5s)") {
		t.Fatalf("unexpected source fallback ETA line: %q", fallbackSource)
	}
	// Fallback when probePerJob/sourcePerJob <= 0 and sub-millisecond baseline.
	got := formatEvaluationETA(2, 0, 0, 0, 0, 500*time.Microsecond)
	if !strings.Contains(got, "estimating ~<1s for 2 candidate(s) (2 probe replay(s), 1 job(s), baseline 1ms)") {
		t.Fatalf("unexpected fallback ETA line: %q", got)
	}
}

func TestRunEmitsInitialETAAndRespectsQuiet(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/eta\n\ngo 1.24\n")
	fixture(t, dir, "calc.go", `package eta

func Positive(n int) bool {
	if n > 0 {
		return true
	}
	return false
}
`)
	fixture(t, dir, "calc_test.go", `package eta

import "testing"

func TestPositive(t *testing.T) {
	if !Positive(5) || Positive(-1) {
		t.Fatal("unexpected")
	}
}
`)
	// Default mode (probe replays) emits ETA on Warn.
	var warn bytes.Buffer
	if _, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Jobs:     1,
		Warn:     &warn,
	}); err != nil {
		t.Fatalf("Run probe mode: %v", err)
	}
	if !strings.Contains(warn.String(), "tmt: estimating ~") || !strings.Contains(warn.String(), "probe replay(s)") {
		t.Fatalf("expected ETA line with probe replays, got %q", warn.String())
	}

	// Quiet mode suppresses ETA.
	warn.Reset()
	if _, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Jobs:     1,
		Quiet:    true,
		Warn:     &warn,
	}); err != nil {
		t.Fatalf("Run quiet mode: %v", err)
	}
	if strings.Contains(warn.String(), "tmt: estimating") {
		t.Fatalf("expected --quiet to suppress ETA, got %q", warn.String())
	}

	// Source-only mode emits ETA with source mutation(s).
	warn.Reset()
	if _, err := Run(context.Background(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		Jobs:       1,
		SourceOnly: true,
		Warn:       &warn,
	}); err != nil {
		t.Fatalf("Run source-only mode: %v", err)
	}
	if !strings.Contains(warn.String(), "tmt: estimating ~") || !strings.Contains(warn.String(), "source mutation(s)") {
		t.Fatalf("expected ETA line with source mutations, got %q", warn.String())
	}

	// Zero-candidate scope (line with no site in default mode) does not emit ETA.
	warn.Reset()
	if _, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Lines:    []string{"calc.go:5"},
		Jobs:     1,
		Warn:     &warn,
	}); err != nil {
		t.Fatalf("Run zero-candidate scope: %v", err)
	}
	if strings.Contains(warn.String(), "tmt: estimating") {
		t.Fatalf("expected no ETA for 0 candidates, got %q", warn.String())
	}
}

func TestValidateExplicitScopeMatches_PICT(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/scopediag\n\ngo 1.24\n")
	fixture(t, dir, "pkga/a.go", "package pkga\n\nfunc A(x int) bool { return x > 1 }\n")
	fixture(t, dir, "pkga/a_test.go", "package pkga\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { if !A(2) { t.Fatal() } }\n")
	fixture(t, dir, "pkga/gen.go", "// Code generated by tool. DO NOT EDIT.\n\npackage pkga\n\nfunc Gen(x int) bool { return x > 2 }\n")
	fixture(t, dir, "pkga/tagged.go", "//go:build neverenabledtag\n\npackage pkga\n\nfunc Tagged(x int) bool { return x > 3 }\n")
	fixture(t, dir, "pkgb/b.go", "package pkgb\n\nfunc B(x int) bool { return x > 4 }\n")

	// Initialize git repo for --since combinations.
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test")
	gitRun("config", "commit.gpgsign", "false")
	gitRun("add", ".")
	gitRun("commit", "-m", "initial")

	// Generated from docs.local/coverage-ledger/feat+eta-and-scope-diagnostics/scope.pict
	// with seed file scope.seed.tsv (all 18 cases).
	cases := []struct {
		linesTarget      string
		includeGenerated bool
		sinceMode        string
		listMode         bool
	}{
		{"matched", false, "none", false},
		{"matched", false, "empty_diff", false},
		{"outside_pkg", false, "none", false},
		{"outside_pkg", false, "empty_diff", false},
		{"outside_pkg", false, "none", true},
		{"generated", false, "none", false},
		{"generated", true, "none", false},
		{"build_tag_excluded", false, "none", false},
		{"exclude_file_matched", false, "none", false},
		{"generated", true, "matched_diff", true},
		{"generated", true, "empty_diff", true},
		{"outside_pkg", false, "matched_diff", false},
		{"matched", true, "matched_diff", true},
		{"exclude_file_matched", true, "matched_diff", true},
		{"exclude_file_matched", false, "empty_diff", true},
		{"build_tag_excluded", true, "matched_diff", true},
		{"build_tag_excluded", true, "empty_diff", false},
		{"outside_pkg", true, "none", false},
	}

	fileForTarget := func(target string) (string, []string) {
		switch target {
		case "matched":
			return "pkga/a.go", nil
		case "outside_pkg":
			return "pkgb/b.go", nil
		case "generated":
			return "pkga/gen.go", nil
		case "build_tag_excluded":
			return "pkga/tagged.go", nil
		case "exclude_file_matched":
			return "pkga/a.go", []string{"a.go"}
		default:
			t.Fatalf("unknown target %q", target)
			return "", nil
		}
	}

	wantErrSubstr := func(linesTarget string, includeGenerated bool) string {
		switch linesTarget {
		case "matched":
			return ""
		case "outside_pkg":
			return "does not match any target package"
		case "generated":
			if includeGenerated {
				return ""
			}
			return "generated file is skipped by default"
		case "build_tag_excluded":
			return "was not loaded in the current build"
		case "exclude_file_matched":
			return "excluded by --exclude-file"
		default:
			return ""
		}
	}

	for idx, tc := range cases {
		lineFile, excludeFiles := fileForTarget(tc.linesTarget)
		if tc.sinceMode == "matched_diff" {
			// Modify pkga/a.go and pkga/gen.go temporarily for a non-empty diff.
			fixture(t, dir, "pkga/a.go", "package pkga\n\nfunc A(x int) bool { return x > 10 }\n")
			fixture(t, dir, "pkga/gen.go", "// Code generated by tool. DO NOT EDIT.\n\npackage pkga\n\nfunc Gen(x int) bool { return x > 20 }\n")
		} else {
			fixture(t, dir, "pkga/a.go", "package pkga\n\nfunc A(x int) bool { return x > 1 }\n")
			fixture(t, dir, "pkga/gen.go", "// Code generated by tool. DO NOT EDIT.\n\npackage pkga\n\nfunc Gen(x int) bool { return x > 2 }\n")
		}
		cfg := Config{
			Dir:              dir,
			Patterns:         []string{"./pkga"},
			Lines:            []string{lineFile},
			IncludeGenerated: tc.includeGenerated,
			ExcludeFiles:     excludeFiles,
			List:             tc.listMode,
			Jobs:             1,
			Quiet:            true,
		}
		if tc.sinceMode != "none" {
			cfg.Since = "HEAD"
		}
		report, err := Run(context.Background(), cfg)
		wantErr := wantErrSubstr(tc.linesTarget, tc.includeGenerated)
		if wantErr != "" {
			if err == nil {
				t.Fatalf("case %d (%+v): expected error containing %q, got nil (report=%+v)", idx, tc, wantErr, report)
			}
			if !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("case %d (%+v): expected error containing %q, got %q", idx, tc, wantErr, err.Error())
			}
		} else {
			if err != nil {
				t.Fatalf("case %d (%+v): unexpected error: %v", idx, tc, err)
			}
			if tc.sinceMode == "empty_diff" && !tc.listMode && report.Evaluation != "no-sites" {
				t.Fatalf("case %d (%+v): expected no-sites for empty --since diff, got %q", idx, tc, report.Evaluation)
			}
		}
	}

	// Multiple --lines with one matched and one outside target package must still fail fast.
	_, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"./pkga"},
		Lines:    []string{"pkga/a.go", "pkgb/b.go"},
		List:     true,
		Jobs:     1,
	})
	if err == nil || !strings.Contains(err.Error(), "pkgb/b.go") || !strings.Contains(err.Error(), "does not match any target package") {
		t.Fatalf("expected unmatched error naming pkgb/b.go, got %v", err)
	}
}

func TestValidateExplicitScopeMatches_UnitDirect(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.go")
	fixture(t, dir, "a.go", "package p\n\nfunc F() {}\n")
	resolvedA, err := filepath.EvalSymlinks(aPath)
	if err != nil {
		t.Fatal(err)
	}
	selected := target.Scope{resolvedA: {{Start: 1, End: 3}}}
	pkgs := []target.Package{{
		Path:         "example.com/p",
		Dir:          dir,
		Paths:        []string{resolvedA},
		ScannedFiles: []string{resolvedA},
	}}
	if err := validateExplicitScopeMatches(Config{Dir: dir, Patterns: []string{"."}}, selected, pkgs, nil); err != nil {
		t.Fatalf("expected match, got %v", err)
	}
	if err := validateExplicitScopeMatches(Config{Dir: dir, Patterns: []string{"."}, ExcludeFiles: []string{"a.go"}}, selected, pkgs, nil); err == nil || !strings.Contains(err.Error(), "excluded by --exclude-file") {
		t.Fatalf("expected exclude-file error, got %v", err)
	}
	// Deterministic sorted reporting when multiple unmatched files are given.
	bPath := filepath.Join(dir, "b.go")
	cPath := filepath.Join(dir, "c.go")
	multi := target.Scope{cPath: {{Start: 1, End: 1}}, bPath: {{Start: 1, End: 1}}}
	if err := validateExplicitScopeMatches(Config{Dir: dir, Patterns: []string{"./other"}}, multi, nil, nil); err == nil || !strings.Contains(err.Error(), `"b.go"`) {
		t.Fatalf("expected deterministic error for b.go first, got %v", err)
	}
	// Leading '_' or '.' file in a package directory gets a Go-tooling-ignored diagnostic.
	ignoredPath := filepath.Join(dir, "_helper.go")
	fixture(t, dir, "_helper.go", "package p\n\nfunc H() {}\n")
	if err := validateExplicitScopeMatches(Config{Dir: dir, Patterns: []string{"."}}, target.Scope{ignoredPath: {{Start: 1, End: 3}}}, pkgs, nil); err == nil || !strings.Contains(err.Error(), "ignored by Go tooling") {
		t.Fatalf("expected Go tooling ignored error for _helper.go, got %v", err)
	}
}

func TestEstimateVariablePhaseDurationAndWeakenedSuffix(t *testing.T) {
	if got := estimateVariablePhaseDuration(nil, 4); got != 0 {
		t.Fatalf("empty costs = %v, want 0", got)
	}
	// 2 workers with [10s, 2s, 2s, 2s] -> worker0=10s, worker1=6s -> makespan=10s.
	got := estimateVariablePhaseDuration([]time.Duration{10 * time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second}, 2)
	if got != 10*time.Second {
		t.Fatalf("makespan = %v, want 10s", got)
	}
	line := formatEvaluationETALine(2, 1, 2, 12*time.Second, 3*time.Second, true)
	if !strings.Contains(line, "; weakened-test comparison follows)") {
		t.Fatalf("expected weakened-test suffix, got %q", line)
	}
}

func TestRunCheckpointResumeOmitsFullyCachedETA(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/ckpteta\n\ngo 1.24\n")
	fixture(t, dir, "calc.go", "package ckpteta\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", "package ckpteta\n\nimport \"testing\"\n\nfunc TestPositive(t *testing.T) { if !Positive(5) || Positive(-1) { t.Fatal() } }\n")
	ckpt := filepath.Join(t.TempDir(), "journal.jsonl")

	// First run populates checkpoint and emits ETA.
	var warn bytes.Buffer
	if _, err := Run(context.Background(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		Jobs:       1,
		Checkpoint: ckpt,
		Warn:       &warn,
	}); err != nil {
		t.Fatalf("initial run: %v", err)
	}
	if !strings.Contains(warn.String(), "tmt: estimating ~") {
		t.Fatalf("expected ETA on initial run, got %q", warn.String())
	}

	// Second run resumes all candidates from checkpoint; 0 remaining -> no ETA.
	warn.Reset()
	if _, err := Run(context.Background(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		Jobs:       1,
		Checkpoint: ckpt,
		Warn:       &warn,
	}); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	if strings.Contains(warn.String(), "tmt: estimating") {
		t.Fatalf("expected no ETA when all candidates are cached in checkpoint, got %q", warn.String())
	}
}

func TestUndoChangesAllowsGeneratedFileWithLines(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/undogen\n\ngo 1.24\n")
	fixture(t, dir, "gen.go", "// Code generated by tool. DO NOT EDIT.\n\npackage undogen\n\nfunc Val(x int) bool { return x > 1 }\n")
	fixture(t, dir, "gen_test.go", "package undogen\n\nimport \"testing\"\n\nfunc TestVal(t *testing.T) { if !Val(10) { t.Fatal() } }\n")

	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test")
	gitRun("config", "commit.gpgsign", "false")
	gitRun("add", ".")
	gitRun("commit", "-m", "initial")

	// Modify generated file so --since --undo-changes produces a revert candidate.
	fixture(t, dir, "gen.go", "// Code generated by tool. DO NOT EDIT.\n\npackage undogen\n\nfunc Val(x int) bool { return x > 5 }\n")
	report, err := Run(context.Background(), Config{
		Dir:         dir,
		Patterns:    []string{"."},
		Since:       "HEAD",
		UndoChanges: true,
		Lines:       []string{"gen.go"},
		List:        true,
		Jobs:        1,
	})
	if err != nil {
		t.Fatalf("expected --since --undo-changes --lines on generated file to succeed, got %v", err)
	}
	if len(report.Findings) == 0 {
		t.Fatalf("expected revert candidate for modified generated file, got 0 findings")
	}
}

func TestSymlinkedLinesFileMatchesScopeAndExclude(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/symlines\n\ngo 1.24\n")
	fixture(t, dir, "external/impl.go", "package pkga\n\nfunc F(x int) bool { return x > 10 }\n")
	fixture(t, dir, "pkga/a_test.go", "package pkga\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { if !F(20) { t.Fatal() } }\n")
	linkPath := filepath.Join(dir, "pkga", "link.go")
	if err := os.Symlink(filepath.Join(dir, "external", "impl.go"), linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"./pkga"},
		Lines:    []string{"pkga/link.go"},
		List:     true,
		Jobs:     1,
	})
	if err != nil {
		t.Fatalf("expected symlinked --lines file to match, got %v", err)
	}
	if len(report.Findings) == 0 {
		t.Fatalf("expected mutation candidates from symlinked file, got 0 findings")
	}

	// Excluding by the package-relative symlink name must be diagnosed consistently.
	if _, err := Run(context.Background(), Config{
		Dir:          dir,
		Patterns:     []string{"./pkga"},
		Lines:        []string{"pkga/link.go"},
		ExcludeFiles: []string{"pkga/link.go"},
		List:         true,
		Jobs:         1,
	}); err == nil || !strings.Contains(err.Error(), "excluded by --exclude-file") {
		t.Fatalf("expected --exclude-file diagnostic for symlink path, got %v", err)
	}

	// Two packages referencing the same target file: excluding only one link must keep the other valid.
	fixture(t, dir, "pkgz/z_test.go", "package pkga\n\nimport \"testing\"\n\nfunc TestZ(t *testing.T) {}\n")
	if err := os.Symlink(filepath.Join(dir, "external", "impl.go"), filepath.Join(dir, "pkgz", "zlink.go")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	report2, err := Run(context.Background(), Config{
		Dir:          dir,
		Patterns:     []string{"./pkga", "./pkgz"},
		Lines:        []string{"pkga/link.go"},
		ExcludeFiles: []string{"pkgz/zlink.go"},
		List:         true,
		Jobs:         1,
	})
	if err != nil {
		t.Fatalf("expected non-excluded symlink package to remain valid, got %v", err)
	}
	if len(report2.Findings) == 0 {
		t.Fatalf("expected findings from non-excluded pkga/link.go, got 0")
	}
	for _, f := range report2.Findings {
		if f.File != "pkga/link.go" {
			t.Fatalf("expected all findings from pkga/link.go, got %q", f.File)
		}
	}

	// Untracked symlink combined with --since HEAD --lines must preserve intersecting candidates
	// even when the tracked target file also has a disjoint line change.
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test")
	gitRun("config", "commit.gpgsign", "false")
	gitRun("add", "go.mod", "external/impl.go", "pkga/a_test.go")
	gitRun("commit", "-m", "initial")

	// Modify line 1 comment of external/impl.go while keeping line 4 (function body) unchanged,
	// and target line 4 via untracked symlink pkga/link.go.
	fixture(t, dir, "external/impl.go", "// modified header\npackage pkga\n\nfunc F(x int) bool { return x > 10 }\n")
	reportSince, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"./pkga"},
		Since:    "HEAD",
		Lines:    []string{"pkga/link.go:4"},
		List:     true,
		Jobs:     1,
	})
	if err != nil {
		t.Fatalf("expected untracked symlink with --since --lines to succeed, got %v", err)
	}
	if len(reportSince.Findings) == 0 {
		t.Fatalf("expected findings for untracked symlink with --since --lines, got 0")
	}
}
