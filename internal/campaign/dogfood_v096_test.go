package campaign

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func initRepoV096(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		fixture(t, dir, rel, content)
	}
	gitExec(t, dir, "init", "-q")
	gitExec(t, dir, "config", "user.name", "Test")
	gitExec(t, dir, "config", "user.email", "test@example.com")
	gitExec(t, dir, "config", "commit.gpgsign", "false")
	gitExec(t, dir, "add", ".")
	gitExec(t, dir, "commit", "-qm", "base")
}

func TestDogfoodV096PrecheckIncompatibleOutsidePatternMoveAndNewTestSideEffect(t *testing.T) {
	skipSlowInShort(t)
	// 1. Incompatible signature change in same file: skips unchanged sites before probe/source trials.
	t.Run("incompatible_same_file_skips_unchanged_before_trials", func(t *testing.T) {
		dir := t.TempDir()
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/incompat\n\ngo 1.26.0\n",
			"shards.go": `package incompat

func OldGate1(a int) bool { return a >= 10 }
func OldGate2(a int) bool { return a >= 20 }
func OldGate3(a int) bool { return a >= 30 }

func ChangedFn(x int) bool {
	return x >= 100
}
`,
			"shards_test.go": `package incompat

import "testing"

func TestAll(t *testing.T) {
	if !OldGate1(10) || OldGate1(9) { t.Fatal("g1") }
	if !OldGate2(20) || OldGate2(19) { t.Fatal("g2") }
	if !OldGate3(30) || OldGate3(29) { t.Fatal("g3") }
	if !ChangedFn(100) { t.Fatal("c") }
}
`,
		})
		fixture(t, dir, "shards.go", `package incompat

func OldGate1(a int) bool { return a >= 10 }
func OldGate2(a int) bool { return a >= 20 }
func OldGate3(a int) bool { return a >= 30 }

func ChangedFn(x, extra int) bool {
	return (x + extra) >= 100
}
`)
		fixture(t, dir, "shards_test.go", `package incompat

import "testing"

func TestAll(t *testing.T) {
	if !OldGate1(10) || OldGate1(9) { t.Fatal("g1") }
	if !OldGate2(20) || OldGate2(19) { t.Fatal("g2") }
	if !OldGate3(30) || OldGate3(29) { t.Fatal("g3") }
	if !ChangedFn(100, 0) || ChangedFn(50, 0) { t.Fatal("c") }
}
`)
		var warn bytes.Buffer
		rep, err := Run(t.Context(), Config{
			Dir:      dir,
			Patterns: []string{"."},
			Since:    "HEAD",
			Full:     true,
			Jobs:     1,
			Timeout:  15 * time.Second,
			Warn:     &warn,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.Incomplete != 0 {
			t.Fatalf("expected 0 incomplete on incompatible skip, got %d (%+v)", rep.Incomplete, rep.Findings)
		}
		if rep.Sites != 1 {
			t.Fatalf("expected Sites == 1 (changed site only), got %d", rep.Sites)
		}
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.SkippedReason != "incompatible_previous_tests" {
			t.Fatalf("expected skipped_reason=incompatible_previous_tests, got %+v", rep.WeakenedChecks)
		}
		for _, f := range rep.Findings {
			if f.Line < 7 {
				t.Fatalf("unexpected finding on unchanged line: %+v", f)
			}
		}
		if !strings.Contains(warn.String(), "skipped weakened-test checks") {
			t.Fatalf("expected stderr notice for skipped weakened-test checks, got: %q", warn.String())
		}
	})

	// 2. Outside-pattern deletion in parent directory with --dir subdirectory + git mv .go -> _test.go.
	t.Run("outside_dir_deletion_and_git_mv_detected_as_production_change", func(t *testing.T) {
		mono := t.TempDir()
		initRepoV096(t, mono, map[string]string{
			"go.mod":           "module example.org/mono\n\ngo 1.26.0\n",
			"shared/legacy.go": "package shared\nfunc Legacy() int { return 1 }\n",
			"pkg/rules.go":     "package pkg\nfunc Check(v int) bool { return v >= 10 }\n",
			"pkg/rules_test.go": `package pkg

import (
	"testing"
	"example.org/mono/shared"
)

func TestPkg(t *testing.T) {
	if shared.Legacy() != 1 { t.Fatal("legacy") }
	if !Check(10) || Check(9) { t.Fatal("check") }
}
`,
		})
		gitExec(t, mono, "rm", "-q", "shared/legacy.go")
		fixture(t, mono, "pkg/rules_test.go", `package pkg

import "testing"

func TestPkg(t *testing.T) {
	if !Check(10) || Check(9) { t.Fatal("check") }
}
`)
		rep, err := Run(t.Context(), Config{
			Dir:      filepath.Join(mono, "pkg"),
			Patterns: []string{"."},
			Since:    "HEAD",
			Quiet:    true,
			Jobs:     1,
			Timeout:  15 * time.Second,
		})
		if err != nil {
			t.Fatalf("Run from subdir failed: %v", err)
		}
		if rep.Evaluation != "no-sites" || rep.Incomplete != 0 {
			t.Fatalf("expected no-sites and 0 incomplete, got eval=%q inc=%d findings=%+v", rep.Evaluation, rep.Incomplete, rep.Findings)
		}
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.SkippedReason != "incompatible_previous_tests" {
			t.Fatalf("expected incompatible_previous_tests from outside-dir deletion, got %+v", rep.WeakenedChecks)
		}

		// git mv helper.go -> helper_test.go alone (old external test pkg_test imports Helper() which is no longer exported in non-test package)
		mvDir := t.TempDir()
		initRepoV096(t, mvDir, map[string]string{
			"go.mod":    "module example.org/mvonly\n\ngo 1.26.0\n",
			"helper.go": "package mvonly\nfunc Helper() int { return 7 }\n",
			"rules.go":  "package mvonly\nfunc Check(v int) bool { return v >= 10 }\n",
			"ext_test.go": `package mvonly_test

import (
	"testing"
	"example.org/mvonly"
)

func TestExt(t *testing.T) {
	if mvonly.Helper() != 7 { t.Fatal("helper") }
	if !mvonly.Check(10) || mvonly.Check(9) { t.Fatal("check") }
}
`,
		})
		gitExec(t, mvDir, "mv", "helper.go", "helper_test.go")
		fixture(t, mvDir, "ext_test.go", `package mvonly_test

import (
	"testing"
	"example.org/mvonly"
)

func TestExt(t *testing.T) {
	if !mvonly.Check(10) || mvonly.Check(9) { t.Fatal("check") }
}
`)
		mvRep, err := Run(t.Context(), Config{
			Dir:      mvDir,
			Patterns: []string{"."},
			Since:    "HEAD",
			Jobs:     1,
			Timeout:  15 * time.Second,
		})
		if err != nil {
			t.Fatalf("Run after git mv failed: %v", err)
		}
		if mvRep.WeakenedChecks == nil || mvRep.WeakenedChecks.SkippedReason != "incompatible_previous_tests" {
			t.Fatalf("expected incompatible_previous_tests after git mv helper.go -> helper_test.go, got %+v", mvRep.WeakenedChecks)
		}
	})

	// 3. Testdata .go fixture change alone does NOT count as production .go change (broken old test stays incomplete).
	t.Run("testdata_go_fixture_only_preserves_unconfirmed_old_tests", func(t *testing.T) {
		dir := t.TempDir()
		initRepoV096(t, dir, map[string]string{
			"go.mod":              "module example.org/tdonly\n\ngo 1.26.0\n",
			"rules.go":            "package tdonly\nfunc Ready(x int) bool { return x >= 10 }\n",
			"testdata/fixture.go": "package fixture\n",
			"rules_test.go": `package tdonly

import "testing"

func TestReady(t *testing.T) {
	t.Fatal("broken in base")
}
`,
		})
		// Modify testdata/fixture.go and fix rules_test.go weakly so Ready(9) survives.
		fixture(t, dir, "testdata/fixture.go", "package fixture\nvar X = 1\n")
		fixture(t, dir, "rules_test.go", `package tdonly

import "testing"

func TestReady(t *testing.T) {
	if !Ready(20) { t.Fatal("20") }
}
`)
		rep, err := Run(t.Context(), Config{
			Dir:      dir,
			Patterns: []string{"."},
			Since:    "HEAD",
			Jobs:     1,
			Timeout:  15 * time.Second,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.Incomplete == 0 {
			t.Fatalf("expected Incomplete > 0 when only test + testdata/*.go changed and old test failed, got %+v", rep)
		}
		if rep.WeakenedChecks != nil && rep.WeakenedChecks.SkippedReason != "" {
			t.Fatalf("must not skip as incompatible when only testdata/*.go changed: %+v", rep.WeakenedChecks)
		}
	})

	// 4. Compatible new *_test.go file mutating package variable in init() weakens existing test, and reuses baseline once.
	t.Run("new_test_file_init_side_effect_caught_and_baseline_reused", func(t *testing.T) {
		dir := t.TempDir()
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/sidefx\n\ngo 1.26.0\n",
			"state.go": `package sidefx

var Strict = true

func Untouched(a int) bool {
	return a >= 10
}
`,
			"existing_test.go": `package sidefx

import "testing"

func TestExisting(t *testing.T) {
	if Strict {
		if Untouched(9) || !Untouched(10) {
			t.Fatal("strict")
		}
	} else {
		if Untouched(5) || !Untouched(15) {
			t.Fatal("loose")
		}
	}
}
`,
		})
		// Add ONLY a brand-new *_test.go file whose init() disables Strict!
		fixture(t, dir, "extra_test.go", `package sidefx

import "testing"

func init() {
	Strict = false
}

func TestExtra(t *testing.T) {
	if Strict {
		t.Fatal("expected loose")
	}
}
`)
		var warn bytes.Buffer
		rep, err := Run(t.Context(), Config{
			Dir:      dir,
			Patterns: []string{"."},
			Since:    "HEAD",
			Jobs:     1,
			Timeout:  15 * time.Second,
			Warn:     &warn,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.WeakenedTests == 0 {
			t.Fatalf("expected weakened-test finding from new *_test.go init() side effect, got %+v", rep.Findings)
		}
		if !strings.Contains(warn.String(), "checking 0 scoped + 3 unchanged candidate(s)") {
			t.Fatalf("expected exact start notice on stderr, got: %q", warn.String())
		}
		// Boundary unchCand == 1 with --comparison=boundary emits "checking 0 scoped + 1 unchanged candidate(s)".
		warn.Reset()
		rep1, err := Run(t.Context(), Config{
			Dir:        dir,
			Patterns:   []string{"."},
			Since:      "HEAD",
			Comparison: "boundary",
			Jobs:       1,
			Timeout:    15 * time.Second,
			Warn:       &warn,
		})
		if err != nil || rep1.WeakenedTests == 0 {
			t.Fatalf("boundary run failed: err=%v rep=%+v", err, rep1)
		}
		if !strings.Contains(warn.String(), "checking 0 scoped + 1 unchanged candidate(s)") {
			t.Fatalf("expected exact 1 unchanged start notice, got: %q", warn.String())
		}
		// Only 1 prior baseline go test + probe replays for surviving candidates (not 2 prior baselines).
		if rep.PreviousRuns < 2 || rep.PreviousRuns > 4 {
			t.Fatalf("unexpected PreviousRuns=%d (expected 1 baseline + surviving candidate replays)", rep.PreviousRuns)
		}
	})
}

func TestDogfoodV096InterruptMidDispatchAndPartialWeakenedComparison(t *testing.T) {
	skipSlowInShort(t)
	// Subtest A: Interrupt during unchanged source dispatch with --checkpoint must never leak unchanged gaps
	// (neither in the returned partial report nor via --checkpoint --report-only).
	t.Run("mid_dispatch_interrupt_with_checkpoint_never_leaks_unchanged_gaps", func(t *testing.T) {
		dir := t.TempDir()
		signalDir := t.TempDir()
		marker := filepath.Join(signalDir, "entered-source")
		releaseMarker := filepath.Join(signalDir, "release-source")
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/midint\n\ngo 1.26.0\n",
			"rules.go": `package midint

func UntouchedGap(a int) bool {
	return a >= 10
}

func UntouchedWork(b int) int {
	return (b + 1) * 2
}
`,
			"rules_test.go": `package midint

import "testing"

func TestRules(t *testing.T) {
	if UntouchedGap(5) || !UntouchedGap(10) {
		t.Fatal("gap")
	}
	if UntouchedWork(3) != 8 {
		t.Fatal("work")
	}
}
`,
		})
		// Keep baseline fast and make source mutations block until cancelled/released when UntouchedWork(3) != 8.
		fixture(t, dir, "rules_test.go", `package midint

import (
	"os"
	"testing"
	"time"
)

func TestRules(t *testing.T) {
	if UntouchedGap(5) || !UntouchedGap(10) {
		t.Fatal("gap")
	}
	if UntouchedWork(3) != 8 {
		_ = os.WriteFile(`+"`"+filepath.ToSlash(marker)+"`"+`, []byte("1"), 0o600)
		for range 150 {
			if _, err := os.Stat(`+"`"+filepath.ToSlash(releaseMarker)+"`"+`); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("work")
	}
}
`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(marker); err == nil {
					cancel()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()

		ckpt := filepath.Join(t.TempDir(), "ckpt.jsonl")
		rep, err := Run(ctx, Config{
			Dir:        dir,
			Patterns:   []string{"."},
			Since:      "HEAD",
			Full:       true,
			Checkpoint: ckpt,
			Jobs:       1,
			Timeout:    10 * time.Second,
			Quiet:      true,
		})
		_ = os.WriteFile(releaseMarker, []byte("1"), 0o600)
		if err != nil {
			t.Fatalf("expected nil err on interrupted partial report, got %v", err)
		}
		if !rep.Interrupted || rep.Incomplete == 0 {
			t.Fatalf("expected Interrupted=true and Incomplete>0, got %+v", rep)
		}
		if rep.Sites != 0 {
			t.Fatalf("expected scoped Sites == 0 on unchanged-only diff, got %d", rep.Sites)
		}
		for _, f := range rep.Findings {
			if isGapStatus(f.Status) {
				t.Fatalf("provisional unchanged survivor leaked as gap on interrupt: %+v", f)
			}
		}
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.PendingComparison == 0 {
			t.Fatalf("expected PendingComparison > 0 in WeakenedChecks, got %+v", rep.WeakenedChecks)
		}

		// Verify --checkpoint --report-only also never leaks unchanged provisional gaps.
		roRep, err := Run(t.Context(), Config{
			Dir:        dir,
			Checkpoint: ckpt,
			ReportOnly: true,
			Quiet:      true,
		})
		if err != nil {
			t.Fatalf("ReportOnly failed: %v", err)
		}
		for _, f := range roRep.Findings {
			if isGapStatus(f.Status) {
				t.Fatalf("--report-only leaked provisional unchanged survivor from checkpoint: %+v", f)
			}
		}
	})

	// Subtest B: Interrupt mid-way through comparePrevious after 1st candidate completed (survived old tests)
	// and while 2nd candidate is running on old tests.
	t.Run("partial_compare_previous_distinguishes_completed_from_uncompared", func(t *testing.T) {
		dir := t.TempDir()
		signalDir := t.TempDir()
		secondMarker := filepath.Join(signalDir, "prior-second-candidate")
		releaseSecond := filepath.Join(signalDir, "release-second")
		// Base test:
		// - Candidate 1 (First(a): a >= 10, threshold a >= 9): old test calls First(5) and First(10), so a >= 9 SURVIVES old tests too!
		// - Candidate 2 (Second(b): b >= 20, boundary b > 20): old test calls Second(20); when Second(20) flips to false on mutant, old test writes marker and sleeps so ctx cancels during Candidate 2!
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/partcmp\n\ngo 1.26.0\n",
			"rules.go": `package partcmp

func First(a int) bool {
	return a >= 10
}

func Second(b int) bool {
	return b >= 20
}
`,
			"rules_test.go": `package partcmp

import (
	"os"
	"testing"
	"time"
)

func TestPrior(t *testing.T) {
	if First(5) || !First(10) {
		t.Fatal("first")
	}
	if !Second(20) {
		_ = os.WriteFile(` + "`" + filepath.ToSlash(secondMarker) + "`" + `, []byte("1"), 0o600)
		for range 150 {
			if _, err := os.Stat(` + "`" + filepath.ToSlash(releaseSecond) + "`" + `); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("second")
	}
}
`,
		})
		// Current test: First still has input-gap (5, 10), Second weakened to Second(25) so boundary b > 20 survives current tests!
		fixture(t, dir, "rules_test.go", `package partcmp

import "testing"

func TestPrior(t *testing.T) {
	if First(5) || !First(10) {
		t.Fatal("first")
	}
	if !Second(25) {
		t.Fatal("second")
	}
}
`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(secondMarker); err == nil {
					cancel()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()

		rep, err := Run(ctx, Config{
			Dir:      dir,
			Patterns: []string{"."},
			Since:    "HEAD",
			Jobs:     1,
			Timeout:  10 * time.Second,
			Quiet:    true,
		})
		_ = os.WriteFile(releaseSecond, []byte("1"), 0o600)
		if err != nil {
			t.Fatalf("expected nil err on partial comparePrevious interrupt, got %v", err)
		}
		if !rep.Interrupted {
			t.Fatalf("expected Interrupted=true, got %+v", rep)
		}
		for _, f := range rep.Findings {
			if isGapStatus(f.Status) {
				t.Fatalf("provisional survivor leaked as gap: %+v", f)
			}
			if f.Line == 4 {
				t.Fatalf("First (line 4) completed comparison on old tests and survived, so it must be dropped, got: %+v", f)
			}
		}
		foundSecondPending := false
		for _, f := range rep.Findings {
			if f.Line == 8 && f.Status == "not-evaluated" && f.Evidence == "interrupted" {
				foundSecondPending = true
			}
		}
		if !foundSecondPending {
			t.Fatalf("expected Second (line 8) to be recorded as not-evaluated [interrupted], got %+v", rep.Findings)
		}
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.PendingComparison == 0 {
			t.Fatalf("expected PendingComparison > 0, got %+v", rep.WeakenedChecks)
		}
	})

	// Subtest C: Old test baseline timeout even when production .go changed must NOT be skipped as incompatible.
	t.Run("old_baseline_timeout_not_skipped_as_incompatible", func(t *testing.T) {
		dir := t.TempDir()
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/oldto\n\ngo 1.26.0\n",
			"rules.go": `package oldto

func Untouched(a int) bool { return a >= 10 }
func Added(x int) int { return x }
`,
			"rules_test.go": `package oldto

import (
	"testing"
	"time"
)

func TestOldSlow(t *testing.T) {
	time.Sleep(3 * time.Second)
	if !Untouched(10) { t.Fatal("10") }
}
`,
		})
		// Modify production code (Added) AND make current test fast while leaving Untouched(9) as an input-gap.
		fixture(t, dir, "rules.go", `package oldto

func Untouched(a int) bool { return a >= 10 }
func Added(x int) int { return x + 1 }
`)
		fixture(t, dir, "rules_test.go", `package oldto

import "testing"

func TestOldSlow(t *testing.T) {
	if Untouched(5) || !Untouched(10) { t.Fatal("u") }
	if Added(1) != 2 { t.Fatal("a") }
}
`)
		rep, err := Run(t.Context(), Config{
			Dir:                     dir,
			Patterns:                []string{"."},
			Since:                   "HEAD",
			BaselineTimeout:         400 * time.Millisecond,
			BaselineTimeoutExplicit: true,
			Timeout:                 2 * time.Second,
			TimeoutExplicit:         true,
			Jobs:                    1,
			Quiet:                   true,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.Incomplete == 0 {
			t.Fatalf("expected Incomplete > 0 when old baseline timed out, got %+v", rep)
		}
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.SkippedReason != "" || rep.WeakenedChecks.Incomplete == 0 {
			t.Fatalf("old baseline timeout must not be marked incompatible_previous_tests, got %+v", rep.WeakenedChecks)
		}
	})
}

func TestDogfoodV096ProgressBreakdownFormatting(t *testing.T) {
	var startBuf bytes.Buffer
	if got := startSplitProgress(&startBuf, "probe replays", 0, 0); got != nil {
		got.stop()
		t.Fatalf("expected nil tracker when total == 0")
	}
	active := startSplitProgress(&startBuf, "probe replays", 1, 0)
	if active == nil {
		t.Fatalf("expected non-nil tracker when total == 1")
	}
	active.stop()

	// 1. Plain progress line when weakenedTotal == 0.
	pPlain := newProgressTracker(nil, "probe replays", 7, 0)
	pPlain.recordScoped("killed", true)
	pPlain.recordScoped("killed", true)
	pPlain.recordScoped("input-gap", true)
	pPlain.recordScoped("non-viable", true)
	pPlain.recordScoped("timeout", true)
	gotPlain := pPlain.formatLine()
	wantPlain := "tmt: probe replays: 5/7 completed (2 killed, 1 survived, 1 non-viable, 1 pending/incomplete)"
	if gotPlain != wantPlain {
		t.Fatalf("plain progress = %q, want %q", gotPlain, wantPlain)
	}

	// 2. Boundary weakenedTotal == 1 uses split format.
	pOne := newProgressTracker(nil, "probe replays", 1, 1)
	pOne.recordScoped("killed", true)
	pOne.recordScoped("assertion-gap", false)
	if !strings.Contains(pOne.formatLine(), "scoped 1/1: 1 killed") || !strings.Contains(pOne.formatLine(), "weakened-test checks 1/1: 0 killed, 1 survived") {
		t.Fatalf("expected split format at weakenedTotal == 1, got %q", pOne.formatLine())
	}

	// 3. Split progress line when weakenedTotal > 1.
	var buf bytes.Buffer
	pSplit := newProgressTracker(&buf, "source mutations", 2, 3)
	pSplit.recordScoped("killed", true)
	pSplit.recordScoped("source-survivor", false)
	pSplit.recordScoped("killed", false)
	pSplit.recordScoped("timeout", false)
	gotSplit := pSplit.formatLine()
	wantSplit := "tmt: source mutations: 4/5 completed (scoped 1/2: 1 killed, 0 survived, 0 non-viable, 0 pending/incomplete; weakened-test checks 3/3: 1 killed, 1 survived, 0 non-viable, 1 pending/incomplete)"
	if gotSplit != wantSplit {
		t.Fatalf("split progress = %q, want %q", gotSplit, wantSplit)
	}
	if !strings.Contains(gotSplit, "weakened-test checks 3/3") {
		t.Fatalf("missing weakened-test checks breakdown: %q", gotSplit)
	}
}

func TestDogfoodV096Round1ReviewRegressions(t *testing.T) {
	skipSlowInShort(t)
	// 1. Deferred threshold assertion-gap survivor must be counted once in weakened_checks.evaluated (not double-counted).
	t.Run("observed_threshold_survivor_not_double_counted", func(t *testing.T) {
		dir := t.TempDir()
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/defdedup\n\ngo 1.26.0\n",
			"rules.go": `package defdedup

func Free(a int) bool {
	return a >= 50
}
`,
			"rules_test.go": `package defdedup

import "testing"

func TestFree(t *testing.T) {
	if Free(49) || !Free(50) {
		t.Fatal("strict")
	}
}
`,
		})
		// Weaken assertion on 49 by calling Free(49) without asserting its return value!
		// 49 was observed, so the plan replays threshold a >= 49 and finds an assertion gap to compare with the old tests.
		fixture(t, dir, "rules_test.go", `package defdedup

import "testing"

func TestFree(t *testing.T) {
	_ = Free(49)
	if !Free(50) {
		t.Fatal("50")
	}
}
`)
		rep, err := Run(t.Context(), Config{
			Dir:        dir,
			Patterns:   []string{"."},
			Since:      "HEAD",
			Comparison: "all",
			Jobs:       1,
			Timeout:    15 * time.Second,
			Quiet:      true,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		// Site `a >= 50` has exactly 3 comparison candidates: `a > 50` (boundary), `a >= 49` (threshold), `a < 50` (negation).
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.Evaluated != 3 || rep.WeakenedChecks.Weakened != 1 {
			t.Fatalf("expected Evaluated=3 and Weakened=1 without double-counting the observed threshold, got %+v", rep.WeakenedChecks)
		}
	})

	// 2. Broken old baseline (test-only diff) with multiple unconfirmed candidates emits per-candidate not-evaluated findings and exact Incomplete count.
	t.Run("broken_old_baseline_emits_per_candidate_not_evaluated", func(t *testing.T) {
		dir := t.TempDir()
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/brokebase\n\ngo 1.26.0\n",
			"rules.go": `package brokebase

func First(a int) bool { return a >= 10 }
func Second(b int) bool { return b >= 20 }
`,
			"rules_test.go": `package brokebase

import "testing"

func TestBroken(t *testing.T) {
	t.Fatal("old test was already failing")
}
`,
		})
		// Fix test syntax/pass in working tree while leaving both boundary mutations surviving, without touching rules.go.
		fixture(t, dir, "rules_test.go", `package brokebase

import "testing"

func TestBroken(t *testing.T) {
	if First(5) || !First(15) {
		t.Fatal("first")
	}
	if Second(15) || !Second(25) {
		t.Fatal("second")
	}
}
`)
		rep, err := Run(t.Context(), Config{
			Dir:        dir,
			Patterns:   []string{"."},
			Since:      "HEAD",
			Comparison: "boundary",
			Jobs:       1,
			Timeout:    15 * time.Second,
			Quiet:      true,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.Incomplete != 2 || rep.WeakenedChecks == nil || rep.WeakenedChecks.Incomplete != 2 {
			t.Fatalf("expected Incomplete=2 and WeakenedChecks.Incomplete=2 for 2 unconfirmed candidates, got rep.Incomplete=%d wc=%+v findings=%+v",
				rep.Incomplete, rep.WeakenedChecks, rep.Findings)
		}
		if len(rep.Findings) != 2 {
			t.Fatalf("expected 2 per-candidate not-evaluated findings, got %+v", rep.Findings)
		}
		for _, f := range rep.Findings {
			if f.Status != "not-evaluated" || f.Evidence != "previous-tests" || f.File != "rules.go" || f.Rule != "boundary" {
				t.Fatalf("unexpected finding (expected real candidate location/rule): %+v", f)
			}
		}
	})

	// 3. Precheck beforePlan scope split and mid-dispatch unfinished threshold probeJob do not undercount or double-count.
	t.Run("before_plan_and_mid_dispatch_candidate_accounting", func(t *testing.T) {
		dom10 := &analysis.Domain{Low: 0, High: ^uint64(0), Pivot: analysis.RankSigned(10), Signed: true}
		dom50 := &analysis.Domain{Low: 0, High: ^uint64(0), Pivot: analysis.RankSigned(50), Signed: true}
		scopedSite := &target.Site{ID: 0, File: "/repo/a.go", Line: 3, Column: 9, StartLine: 3, EndLine: 3, Op: analysis.GE, Domain: dom10, Expression: "x >= 10"}
		unchSite := &target.Site{ID: 1, File: "/repo/a.go", Line: 10, Column: 9, StartLine: 10, EndLine: 10, Op: analysis.GE, Domain: dom50, Expression: "y >= 50"}
		scope := target.Scope{"/repo/a.go": {{Start: 3, End: 3}}}
		sess := session{
			cfg:             Config{Dir: "/repo", Comparison: "all"},
			sites:           []*target.Site{scopedSite, unchSite},
			productionScope: scope,
			weakenedActive:  true,
		}
		scopedBefore, unchBefore := sess.countCandidateScopeSplit(scope, nil, nil, false, true)
		if scopedBefore != 3 || unchBefore != 3 {
			t.Fatalf("beforePlan countCandidateScopeSplit = (%d, %d), want (3, 3)", scopedBefore, unchBefore)
		}

		// Mid-dispatch: unchSite reached with input y=49 (only negative side seen, so PlanSite planned threshold y >= 49 AND Infects is true).
		var sum analysis.Summary
		sum.Observe(analysis.RankSigned(49), analysis.RankSigned(50))
		bin := &consumer{pkg: "example.org/p", seen: map[int]analysis.Summary{1: sum}}
		reached := [][]*consumer{nil, {bin}}
		var threshCand analysis.Candidate
		for _, c := range analysis.PreviewSite(analysis.GE, dom50, false, false, true) {
			if c.Kind == "threshold" {
				threshCand = c
				break
			}
		}
		pJob := probeJob{site: unchSite, candidate: threshCand, consumers: []*consumer{bin}}
		pJob.finding = sess.describe(pJob, sum)
		var rep Report
		sess.finalizeWeakenedMidDispatch(&rep, reached, nil, []probeJob{pJob}, make([]sourceResult, 1), nil, nil, false, false)
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.Unevaluated != 1 || rep.Unevaluated != 1 {
			t.Fatalf("expected exact Unevaluated=1 without double-counting unfinished threshold probeJob, got rep.Unevaluated=%d wc=%+v",
				rep.Unevaluated, rep.WeakenedChecks)
		}

		// Also verify unreached unchanged site (len(reached[1]) == 0) with 0 unevaluated jobs sets PendingComparison=3 and Incomplete=3 (never wiped to 1).
		var unreachedRep Report
		sess.finalizeWeakenedMidDispatch(&unreachedRep, [][]*consumer{nil, nil}, nil, []probeJob{{site: unchSite, candidate: threshCand}}, make([]sourceResult, 1), nil, nil, false, false)
		if unreachedRep.WeakenedChecks == nil || unreachedRep.WeakenedChecks.PendingComparison != 3 || unreachedRep.Incomplete != 3 || unreachedRep.Unevaluated != 0 {
			t.Fatalf("expected PendingComparison=3, Incomplete=3, Unevaluated=0 on unreached unchanged site, got rep=%+v wc=%+v",
				unreachedRep, unreachedRep.WeakenedChecks)
		}
	})

	// 4. Launch/signal errors (including go test -json signal: killed with exitCode 1 and packages.Load driver errors) are not misclassified as incompatible old tests.
	t.Run("incompatible_classifier_excludes_launch_and_signal_errors", func(t *testing.T) {
		if isIncompatiblePreviousBaseline(commandResult{kind: "error", exitCode: 0, detail: "fork/exec: no such file"}) {
			t.Fatal("launch error (exitCode 0) must not be treated as incompatible")
		}
		if isIncompatiblePreviousBaseline(commandResult{kind: "error", exitCode: -1, detail: "signal: killed"}) {
			t.Fatal("signal death (exitCode -1) must not be treated as incompatible")
		}
		if isIncompatiblePreviousBaseline(commandResult{kind: "failed", exitCode: 1, signalKilled: true, detail: "signal: killed"}) {
			t.Fatal("go test -json child signal death (exitCode 1, signalKilled=true) must not be treated as incompatible")
		}
		if isIncompatiblePreviousBaseline(commandResult{kind: "error", exitCode: 1, signalKilled: true, detail: "signal: terminated"}) {
			t.Fatal("pre-test child signal death (exitCode 1, signalKilled=true) must not be treated as incompatible")
		}
		var out commandOutput
		out.noteCrash("example.org/p", "SIGQUIT: quit\n")
		if !out.signalKilled {
			t.Fatal("SIGQUIT: quit must set signalKilled=true")
		}
		if isIncompatiblePreviousBaseline(commandResult{kind: "error", exitCode: 2, signalKilled: out.signalKilled, detail: "SIGQUIT: quit"}) {
			t.Fatal("SIGQUIT exitCode 2 must not be treated as incompatible")
		}
		if isIncompatiblePreviousBaseline(commandResult{kind: "error", exitCode: 1, detail: "go: creating work dir: mkdir /tmp/go-build: no space left on device"}) {
			t.Fatal("disk-full go test error must not be treated as incompatible")
		}
		if !isIncompatiblePreviousBaseline(commandResult{kind: "error", exitCode: 1, detail: "compile failed"}) {
			t.Fatal("exitCode 1 compiler error must be treated as incompatible")
		}
		if !isIncompatiblePreviousBaseline(commandResult{kind: "error", exitCode: 2, detail: "setup failed"}) {
			t.Fatal("exitCode 2 setup/compile error must be treated as incompatible")
		}
		if isIncompatibleLoadError(exec.ErrNotFound) {
			t.Fatal("exec.ErrNotFound must not be treated as incompatible load error")
		}
		if isIncompatibleLoadError(&os.PathError{Op: "fork/exec", Path: "/missing/go", Err: os.ErrNotExist}) {
			t.Fatal("os.PathError must not be treated as incompatible load error")
		}
		if isIncompatibleLoadError(errors.New("err: exit status 1: stderr: fork/exec /usr/local/go/bin/go: resource temporarily unavailable")) {
			t.Fatal("stringified packages.Load driver error must not be treated as incompatible")
		}
		if !isIncompatibleLoadError(&testPackageResolutionError{msg: "load test package example.org/p: undefined: OldAPI"}) {
			t.Fatal("typed testPackageResolutionError must be treated as incompatible")
		}
	})

	// 5. --checkpoint --report-only preserves WeakenedChecks AND unreached findings (Incomplete == 0, Unreached == 1).
	t.Run("checkpoint_report_only_preserves_weakened_checks_and_unreached", func(t *testing.T) {
		dir := t.TempDir()
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/ckptwc\n\ngo 1.26.0\n",
			"api.go": `package ckptwc

func Untouched(a int) bool { return a >= 10 }
func Renamed() string { return "old" }
`,
			"api_test.go": `package ckptwc

import "testing"

func TestAPI(t *testing.T) {
	if Untouched(9) || !Untouched(10) || Renamed() != "old" {
		t.Fatal("bad")
	}
}
`,
		})
		// Rename signature + add 1 unreached comparison site in scoped diff -> skipped_reason + 1 unreached, Incomplete == 0.
		fixture(t, dir, "api.go", `package ckptwc

func Untouched(a int) bool { return a >= 10 }
func NewName(prefix string) string { return prefix }
func NeverCalled(z int) bool { return z >= 99 }
`)
		fixture(t, dir, "api_test.go", `package ckptwc

import "testing"

func TestAPI(t *testing.T) {
	if Untouched(9) || !Untouched(10) || NewName("ok") != "ok" {
		t.Fatal("bad")
	}
}
`)
		ckpt := filepath.Join(t.TempDir(), "ckpt-incompat.jsonl")
		rep, err := Run(t.Context(), Config{
			Dir:                    dir,
			Patterns:               []string{"."},
			Since:                  "HEAD",
			ShowUnreached:          true,
			Checkpoint:             ckpt,
			ExcludeCheckpointPaths: []string{ckpt},
			Jobs:                   1,
			Timeout:                15 * time.Second,
			Quiet:                  true,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.WeakenedChecks == nil || rep.WeakenedChecks.SkippedReason != "incompatible_previous_tests" || rep.Unreached != 1 || rep.Incomplete != 0 {
			t.Fatalf("expected incompatible_previous_tests with Unreached=1 Incomplete=0, got %+v", rep)
		}

		roRep, err := Run(t.Context(), Config{
			Dir:           dir,
			Checkpoint:    ckpt,
			ReportOnly:    true,
			ShowUnreached: true,
			Quiet:         true,
		})
		if err != nil {
			t.Fatalf("ReportOnly failed: %v", err)
		}
		if roRep.WeakenedChecks == nil || roRep.WeakenedChecks.SkippedReason != "incompatible_previous_tests" {
			t.Fatalf("expected ReportOnly to restore WeakenedChecks skipped_reason, got %+v", roRep.WeakenedChecks)
		}
		if roRep.Unreached != 1 || roRep.Incomplete != 0 {
			t.Fatalf("expected ReportOnly Unreached=1 and Incomplete=0 (not miscounted as Incomplete), got Unreached=%d Incomplete=%d findings=%+v",
				roRep.Unreached, roRep.Incomplete, roRep.Findings)
		}
	})

	// 6. --exclude-rule excluding all unchanged candidates skips precheck completely (PreviousRuns == 0),
	//    and resuming an interrupted --checkpoint run reuses cached unchanged source-survivor verdicts without re-running them.
	t.Run("exclude_rules_skips_precheck_and_resume_reuses_unchanged_survivors", func(t *testing.T) {
		dir := t.TempDir()
		priorMarker := filepath.Join(t.TempDir(), "entered-prior-cmp")
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/exclres\n\ngo 1.26.0\n",
			"rules.go": `package exclres

func Untouched(a int) int {
	return a + 1
}

func Comp(x int) bool {
	return x >= 10
}
`,
			"rules_test.go": `package exclres

import (
	"os"
	"testing"
	"time"
)

func TestPrior(t *testing.T) {
	if !Comp(10) || Comp(9) {
		t.Fatal("comp")
	}
	if Untouched(2) != 3 {
		_ = os.WriteFile(` + "`" + filepath.ToSlash(priorMarker) + "`" + `, []byte("1"), 0o600)
		time.Sleep(1500 * time.Millisecond)
		t.Fatal("want 3")
	}
}
`,
		})
		// Weaken current test so Untouched(2) is unasserted (source-survivor on current tests).
		fixture(t, dir, "rules_test.go", `package exclres

import "testing"

func TestPrior(t *testing.T) {
	if !Comp(10) || Comp(9) {
		t.Fatal("comp")
	}
	_ = Untouched(2)
}
`)
		// A) Exclude every rule of the unchanged code on a default run -> 0 unchanged candidates -> PreviousRuns == 0.
		exclRep, err := Run(t.Context(), Config{
			Dir:          dir,
			Patterns:     []string{"."},
			Since:        "HEAD",
			ExcludeRules: []string{"boundary", "threshold", "negation", "margin", "source-operator"},
			Jobs:         1,
			Timeout:      10 * time.Second,
			Quiet:        true,
		})
		if err != nil {
			t.Fatalf("ExcludeRules run failed: %v", err)
		}
		if exclRep.PreviousRuns != 0 || exclRep.WeakenedChecks != nil || exclRep.Sites != 0 {
			t.Fatalf("expected 0 PreviousRuns and nil WeakenedChecks when all unchanged candidates excluded, got %+v", exclRep)
		}

		// B) Interrupt during comparePrevious with --full --checkpoint, then resume: resumed run must reuse cached current-test source trials (SourceRuns == 0).
		ckpt := filepath.Join(t.TempDir(), "ckpt-resume.jsonl")
		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()
		go func() {
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(priorMarker); err == nil {
					cancel1()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		rep1, err := Run(ctx1, Config{
			Dir:                    dir,
			Patterns:               []string{"."},
			Since:                  "HEAD",
			Full:                   true,
			Checkpoint:             ckpt,
			ExcludeCheckpointPaths: []string{ckpt},
			Jobs:                   1,
			Timeout:                10 * time.Second,
			Quiet:                  true,
		})
		if err != nil || !rep1.Interrupted || rep1.SourceRuns == 0 {
			t.Fatalf("expected interrupted first run after SourceRuns>0, got err=%v rep1=%+v", err, rep1)
		}

		// --report-only on the interrupted checkpoint still converts provisional unchanged survivors to not-evaluated [interrupted].
		roMid, err := Run(t.Context(), Config{
			Dir:        dir,
			Checkpoint: ckpt,
			ReportOnly: true,
			Quiet:      true,
		})
		if err != nil {
			t.Fatalf("ReportOnly on interrupted checkpoint failed: %v", err)
		}
		for _, f := range roMid.Findings {
			if isGapStatus(f.Status) {
				t.Fatalf("provisional unchanged gap leaked in --report-only: %+v", f)
			}
		}

		// Now remove the sleep from old test? No, keep same repo (fingerprint matches) and give enough timeout without cancelling so comparePrevious finishes!
		_ = os.Remove(priorMarker)
		rep2, err := Run(t.Context(), Config{
			Dir:                    dir,
			Patterns:               []string{"."},
			Since:                  "HEAD",
			Full:                   true,
			Checkpoint:             ckpt,
			ExcludeCheckpointPaths: []string{ckpt},
			Jobs:                   1,
			Timeout:                10 * time.Second,
			Quiet:                  true,
		})
		if err != nil {
			t.Fatalf("resumed Run failed: %v", err)
		}
		if rep2.SourceRuns != 0 {
			t.Fatalf("expected resumed run to reuse cached unchanged source-survivor verdicts (SourceRuns=0), got SourceRuns=%d", rep2.SourceRuns)
		}
		if rep2.WeakenedTests == 0 {
			t.Fatalf("expected resumed run to detect weakened-test, got %+v", rep2)
		}
	})

	// 7. Deferred threshold survivor uses cachedEdit so interrupted --report-only reports Incomplete > 0 (not exit 0) and resume skips replaying current tests.
	t.Run("deferred_threshold_survivor_cached_on_interrupt_and_resumed", func(t *testing.T) {
		dir := t.TempDir()
		priorMarker := filepath.Join(t.TempDir(), "entered-prior-deferred")
		initRepoV096(t, dir, map[string]string{
			"go.mod": "module example.org/defckpt\n\ngo 1.26.0\n",
			"rules.go": `package defckpt

func Free(x int) bool {
	return x >= 10
}
`,
			"rules_test.go": `package defckpt

import (
	"os"
	"testing"
	"time"
)

func TestFree(t *testing.T) {
	if Free(9) {
		_ = os.WriteFile(` + "`" + filepath.ToSlash(priorMarker) + "`" + `, []byte("1"), 0o600)
		time.Sleep(1500 * time.Millisecond)
		t.Fatal("9")
	}
	if !Free(10) {
		t.Fatal("10")
	}
}
`,
		})
		fixture(t, dir, "rules_test.go", `package defckpt

import "testing"

func TestFree(t *testing.T) {
	_ = Free(9)
	if !Free(10) {
		t.Fatal("10")
	}
}
`)
		ckpt := filepath.Join(t.TempDir(), "ckpt-deferred.jsonl")
		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()
		go func() {
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(priorMarker); err == nil {
					cancel1()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		rep1, err := Run(ctx1, Config{
			Dir:                    dir,
			Patterns:               []string{"."},
			Since:                  "HEAD",
			ExcludeRules:           []string{"boundary", "negation"},
			Checkpoint:             ckpt,
			ExcludeCheckpointPaths: []string{ckpt},
			Jobs:                   1,
			Timeout:                10 * time.Second,
			Quiet:                  true,
		})
		if err != nil || !rep1.Interrupted || rep1.Replays == 0 {
			t.Fatalf("expected interrupted run after deferred replay, got err=%v rep1=%+v", err, rep1)
		}

		roMid, err := Run(t.Context(), Config{
			Dir:        dir,
			Checkpoint: ckpt,
			ReportOnly: true,
			Quiet:      true,
		})
		if err != nil {
			t.Fatalf("ReportOnly failed: %v", err)
		}
		if roMid.Incomplete == 0 || !roMid.Interrupted || roMid.WeakenedChecks == nil || roMid.WeakenedChecks.PendingComparison != 1 {
			t.Fatalf("expected ReportOnly on interrupted deferred candidate to have Incomplete>0, Interrupted=true, and PendingComparison=1, got %+v wc=%+v", roMid, roMid.WeakenedChecks)
		}

		_ = os.Remove(priorMarker)
		rep2, err := Run(t.Context(), Config{
			Dir:                    dir,
			Patterns:               []string{"."},
			Since:                  "HEAD",
			ExcludeRules:           []string{"boundary", "negation"},
			Checkpoint:             ckpt,
			ExcludeCheckpointPaths: []string{ckpt},
			Jobs:                   1,
			Timeout:                10 * time.Second,
			Quiet:                  true,
		})
		if err != nil {
			t.Fatalf("resumed Run failed: %v", err)
		}
		if rep2.Replays != 0 || rep2.WeakenedTests != 1 {
			t.Fatalf("expected resumed run to reuse cached deferred replay (Replays=0) and detect 1 weakened-test, got Replays=%d WeakenedTests=%d",
				rep2.Replays, rep2.WeakenedTests)
		}
	})
}
