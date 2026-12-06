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
)

func TestDogfoodV07BaselineTimeoutFlagAndHint(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/slowbase\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", "package slowbase\nfunc Ok(x int) bool { return x >= 1 }\n")
	fixture(t, dir, "lib_test.go", `package slowbase
import (
	"testing"
	"time"
)
func TestSlow(t *testing.T) {
	time.Sleep(1500 * time.Millisecond)
	if !Ok(1) || Ok(0) {
		t.Fatal("bad")
	}
}
`)
	_, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		BaselineTimeout:         500 * time.Millisecond,
		BaselineTimeoutExplicit: true,
	})
	if err == nil {
		t.Fatal("expected baseline timeout error")
	}
	if !strings.Contains(err.Error(), "--baseline-timeout") {
		t.Fatalf("expected error to mention --baseline-timeout, got: %v", err)
	}

	report, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		BaselineTimeout:         10 * time.Second,
		BaselineTimeoutExplicit: true,
	})
	if err != nil {
		t.Fatalf("expected run with larger --baseline-timeout to succeed, got: %v", err)
	}
	if report.Killed == 0 {
		t.Fatalf("expected mutants killed, got %+v", report)
	}
}

func TestDogfoodV07ImportersBaselineCostEstimate(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/impcost\n\ngo 1.26.0\n")
	fixture(t, dir, "core/core.go", "package core\nfunc Check(x int) bool { return x > 10 }\n")
	fixture(t, dir, "app/app_test.go", `package app
import (
	"testing"
	"example.org/impcost/core"
)
func TestCore(t *testing.T) {
	if core.Check(10) || !core.Check(11) {
		t.Fatal("bad")
	}
}
`)
	var warn bytes.Buffer
	_, err := Run(context.Background(), Config{
		Dir:          dir,
		Patterns:     []string{"./core"},
		TestPatterns: []string{"importers"},
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("importers run failed: %v", err)
	}
	if !strings.Contains(warn.String(), "--test-package importers expanded to") || !strings.Contains(warn.String(), "example.org/impcost/app") {
		t.Fatalf("expected importers cost estimate mentioning importer package, got %q", warn.String())
	}
}

func TestDogfoodV07SubprocessTestKillsSourceMutant(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/subproc\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package subproc

import "os"

func ExitCode() int {
	if os.Getenv("SUBPROC_FAIL") == "1" {
		return 1
	}
	return 0
}
`)
	fixture(t, dir, "lib_test.go", `package subproc

import (
	"os"
	"os/exec"
	"testing"
)

func TestChildExit(t *testing.T) {
	if os.Getenv("RUN_CHILD_HELPER") == "1" {
		os.Exit(ExitCode())
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestChildExit$")
	cmd.Env = append(os.Environ(), "RUN_CHILD_HELPER=1", "SUBPROC_FAIL=1")
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected non-zero exit code from child")
	}
}
`)
	var warn bytes.Buffer
	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Lines:    []string{"lib.go:7"},
		Warn:     &warn,
	})
	if err != nil {
		t.Fatalf("subprocess test run failed: %v", err)
	}
	if !strings.Contains(warn.String(), "subprocess-executing tests detected") {
		t.Fatalf("expected subprocess detection note, got %q", warn.String())
	}
	// Line 7 is `return 1` — mutating 1 -> 0 must be KILLED by the child process test, not falsely survived via coverage!
	for _, f := range report.Findings {
		if f.Line == 7 && f.Mutation == "0" && f.Status == "source-survivor" {
			t.Fatalf("expected `return 1 -> 0` to be killed by subprocess test, got survivor: %+v", f)
		}
	}
	if report.Killed == 0 {
		t.Fatalf("expected at least one killed mutation on line 7, got %+v", report)
	}
}

func TestDogfoodV07CoverageUnreachedEvidence(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/uncov\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package uncov

func Covered(x int) int { return x + 1 }

func NeverCalled(x int) int {
	return x + 10
}
`)
	fixture(t, dir, "lib_test.go", `package uncov
import "testing"
func TestCovered(t *testing.T) {
	if Covered(1) != 2 {
		t.Fatal("bad")
	}
}
`)
	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Lines:    []string{"lib.go:6"},
	})
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	found := false
	for _, f := range report.Findings {
		if f.Line == 6 && f.Status == "source-survivor" && f.Rule == "integer-step" {
			found = true
			if f.Evidence != "coverage-unreached" {
				t.Fatalf("expected evidence coverage-unreached, got %q (%+v)", f.Evidence, f)
			}
			if !strings.Contains(f.Detail, "--verify-survivors") {
				t.Fatalf("expected detail to mention --verify-survivors, got %q", f.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("expected uncovered integer-step source-survivor on line 6, got %+v", report.Findings)
	}
}

func TestDogfoodV07DirtyTreeIgnoresGoCacheAndTmpDir(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/cachedir\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", "package cachedir\nfunc Ok(x int) bool { return x >= 1 }\n")
	fixture(t, dir, "lib_test.go", `package cachedir
import "testing"
func TestOk(t *testing.T) {
	if !Ok(1) || Ok(0) {
		t.Fatal("bad")
	}
}
`)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	runGit("add", ".")
	runGit("commit", "-m", "init")

	workDir := filepath.Join(dir, ".mutation-work")
	goCache := filepath.Join(workDir, "gocache")
	goTmp := filepath.Join(workDir, "gotmp")
	if err := os.MkdirAll(goCache, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(goTmp, 0755); err != nil {
		t.Fatal(err)
	}
	ignorePaths := collectDirtyIgnorePaths(Config{
		Checkpoint: filepath.Join(workDir, "ckpt.jsonl"),
	}, goEnvironment{
		GOCACHE:  goCache,
		GOTMPDIR: goTmp,
	})
	before := gitStatusSnapshot(context.Background(), dir, ignorePaths)
	// Simulate Go cache / tmp / checkpoint writes inside the worktree.
	if err := os.WriteFile(filepath.Join(goCache, "entry"), []byte("cache"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goTmp, "tmpfile"), []byte("tmp"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "ckpt.jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	warnDirtyWorkingTree(context.Background(), dir, before, ignorePaths, &warn)
	if warn.Len() != 0 {
		t.Fatalf("expected GOCACHE/GOTMPDIR/checkpoint inside worktree to be ignored, got %q", warn.String())
	}
	// An actual stray file written by a test MUST still trigger a warning naming the file.
	if err := os.WriteFile(filepath.Join(dir, "stray.fail"), []byte("boom"), 0600); err != nil {
		t.Fatal(err)
	}
	warnDirtyWorkingTree(context.Background(), dir, before, ignorePaths, &warn)
	if !strings.Contains(warn.String(), "stray.fail") {
		t.Fatalf("expected warning mentioning stray.fail, got %q", warn.String())
	}
}

func TestDogfoodV07InterruptedPartialReportAndCheckpointReportOnly(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/partial\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package partial

func F(a, b, c int) int {
	r := 0
	if a > 1 {
		r += 1
	}
	if b > 2 {
		r += 2
	}
	if c > 3 {
		r += 3
	}
	return r
}
`)
	fixture(t, dir, "lib_test.go", `package partial
import (
	"testing"
	"time"
)
func TestF(t *testing.T) {
	time.Sleep(150 * time.Millisecond)
	if F(2, 3, 4) != 6 {
		t.Fatal("bad")
	}
}
`)
	ckpt := filepath.Join(dir, "campaign.ckpt.jsonl")
	// First run to completion with checkpoint so we can test --report-only cleanly.
	fullReport, err := Run(context.Background(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		Checkpoint: ckpt,
		Jobs:       1,
	})
	if err != nil {
		t.Fatalf("full run failed: %v", err)
	}
	if fullReport.Killed == 0 {
		t.Fatalf("expected killed mutants, got %+v", fullReport)
	}

	// Now reconstruct report from checkpoint without running tests.
	roReport, err := Run(context.Background(), Config{
		Dir:        dir,
		Checkpoint: ckpt,
		ReportOnly: true,
	})
	if err != nil {
		t.Fatalf("report-only failed: %v", err)
	}
	if roReport.Evaluation != "checkpoint-report" {
		t.Fatalf("expected evaluation checkpoint-report, got %q", roReport.Evaluation)
	}
	if roReport.Resumed == 0 || roReport.Killed != fullReport.Killed {
		t.Fatalf("expected checkpoint report to match killed=%d, got %+v", fullReport.Killed, roReport)
	}

	// Test graceful partial report on context cancellation during mutation work. The
	// first mutated run writes a marker and blocks, so the cancel always lands after
	// the baseline and while evaluation is in progress.
	signalDir := t.TempDir()
	marker := filepath.Join(signalDir, "entered-mutation")
	releaseMarker := filepath.Join(signalDir, "release-mutation")
	fixture(t, dir, "lib_test.go", `package partial
import (
	"os"
	"testing"
	"time"
)
func TestF(t *testing.T) {
	if F(2, 3, 4) != 6 {
		_ = os.WriteFile(`+"`"+filepath.ToSlash(marker)+"`"+`, []byte("1"), 0o600)
		for range 150 {
			if _, err := os.Stat(`+"`"+filepath.ToSlash(releaseMarker)+"`"+`); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("bad")
	}
}
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(marker); err == nil {
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	partialReport, err := Run(ctx, Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Jobs:     1,
		Quiet:    true,
	})
	_ = os.WriteFile(releaseMarker, []byte("1"), 0o600)
	if err != nil {
		t.Fatalf("expected nil err on interrupted partial report, got %v", err)
	}
	if !partialReport.Interrupted || partialReport.Unevaluated <= 0 || partialReport.Incomplete <= 0 || partialReport.Evaluation != "incomplete" {
		t.Fatalf("expected interrupted report accounting, got %+v", partialReport)
	}
	// Verify finalizePartialReport directly as well for deterministic coverage of O8.
	s := session{
		sources:        make([]sourceJob, 3),
		killGraceStats: &killGraceCounter{},
	}
	var det Report
	s.finalizePartialReport(&det, nil, nil, []sourceResult{
		{jobResult: jobResult{finding: Finding{ID: "a", Status: "killed"}, runs: 1}},
		{jobResult: jobResult{finding: Finding{ID: "b", Status: "source-survivor"}, runs: 1}},
		{jobResult: jobResult{finding: Finding{ID: "c", Status: "cancelled"}}},
	}, false)
	if !det.Interrupted || det.Unevaluated != 1 || det.Incomplete != 1 || det.Killed != 1 || det.Survived != 1 || det.Evaluation != "incomplete" {
		t.Fatalf("unexpected deterministic partial report: %+v", det)
	}
	// Interrupt before source loop with 0 probeJobs must still count pending sources as unevaluated.
	var detPending Report
	s.finalizePartialReport(&detPending, nil, nil, nil, true)
	if !detPending.Interrupted || detPending.Unevaluated != 3 || detPending.Incomplete != 3 {
		t.Fatalf("expected 3 pending sources counted as unevaluated, got %+v", detPending)
	}
}

func TestDogfoodV07FineGrainedIgnoreAndWarnings(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/fineignore\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package fineignore

func Guard(s string) int {
	if s != "" { // tmt:ignore[condition-constant:true, boundry] only true is equivalent
		return len(s)
	}
	return 0
}
`)
	fixture(t, dir, "lib_test.go", `package fineignore
import "testing"
func TestGuard(t *testing.T) {
	if Guard("abc") != 3 {
		t.Fatal("non-empty")
	}
	if Guard("") != 0 {
		t.Fatal("empty")
	}
}
`)
	var warn bytes.Buffer
	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Lines:    []string{"lib.go:4"},
		Warn:     &warn,
	})
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	// Unknown rule "boundry" should warn with suggestion "boundary".
	if !strings.Contains(warn.String(), `unknown rule "boundry"`) || !strings.Contains(warn.String(), `"boundary"`) {
		t.Fatalf("expected unknown rule warning with suggestion, got %q", warn.String())
	}
	// condition-constant:true is equivalent on `if s != "" { return len(s) } return 0` -> suppressed!
	if report.Suppressed == 0 {
		t.Fatalf("expected condition-constant:true to be suppressed, got %+v", report)
	}
	// condition-constant:false and source-operator:== are killed and NOT matched by condition-constant:true,
	// so there should be NO killed-ignored warning!
	if strings.Contains(warn.String(), "also matched") {
		t.Fatalf("did not expect killed-ignored warning when narrowed to condition-constant:true, got %q", warn.String())
	}

	// Now test broad tmt:ignore[condition-constant] which matches BOTH survived `true` and killed `false`.
	fixture(t, dir, "lib.go", `package fineignore

func Guard(s string) int {
	if s != "" { // tmt:ignore[condition-constant] broad ignore
		return len(s)
	}
	return 0
}
`)
	warn.Reset()
	if _, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Lines:    []string{"lib.go:4"},
		Warn:     &warn,
	}); err != nil {
		t.Fatalf("broad ignore run failed: %v", err)
	}
	if !strings.Contains(warn.String(), "also matched") || !strings.Contains(warn.String(), "lib.go:4") {
		t.Fatalf("expected killed-ignored warning for broad ignore at lib.go:4, got %q", warn.String())
	}

	// Verify --report-only respects tmt:ignore[condition-constant:true] as well.
	ckpt := filepath.Join(dir, "fine.ckpt.jsonl")
	fixture(t, dir, "lib.go", `package fineignore

func Guard(s string) int {
	if s != "" { // tmt:ignore[condition-constant:true] only true is equivalent
		return len(s)
	}
	return 0
}
`)
	if _, err := Run(context.Background(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		Full:       true,
		Lines:      []string{"lib.go:4"},
		Checkpoint: ckpt,
	}); err != nil {
		t.Fatalf("checkpoint run failed: %v", err)
	}
	ro, err := Run(context.Background(), Config{
		Dir:        dir,
		Checkpoint: ckpt,
		ReportOnly: true,
	})
	if err != nil {
		t.Fatalf("report-only failed: %v", err)
	}
	if ro.Suppressed == 0 {
		t.Fatalf("expected --report-only to keep condition-constant:true suppressed, got %+v", ro)
	}
	for _, f := range ro.Findings {
		if f.Line == 4 && f.Rule == "condition-constant" && f.Mutation == "true" {
			t.Fatalf("expected condition-constant:true to remain suppressed in --report-only, got %+v", f)
		}
	}
}
