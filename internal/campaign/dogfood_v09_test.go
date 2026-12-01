package campaign

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func runGitV09(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestUnusedAndRedundantIgnoreWarnings(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/igwarn\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package igwarn

import "math"

func AutoFloor(x float64) float64 {
	return math.Floor(math.Abs(x)) // tmt:ignore[rounding-mode:Trunc] already auto-suppressed
}

func UnusedOnLine(x int) bool {
	return x >= 10 // tmt:ignore[rounding-mode:Ceil] no rounding here
}

func UnusedEmptyLine(x int) int {
	// tmt:ignore[boundary] no boundary on next line
	return x
}

func StackedIgnores(x int) bool {
	// tmt:ignore[boundary] ignore boundary
	// tmt:ignore[negation] ignore negation
	return x >= 5
}
`)
	fixture(t, dir, "lib_test.go", `package igwarn

import "testing"

func TestAll(t *testing.T) {
	if AutoFloor(1.5) != 1 {
		t.Fatal("AutoFloor")
	}
	if !UnusedOnLine(10) || UnusedOnLine(9) {
		t.Fatal("UnusedOnLine")
	}
	if UnusedEmptyLine(3) != 3 {
		t.Fatal("UnusedEmptyLine")
	}
	if !StackedIgnores(5) || StackedIgnores(4) {
		t.Fatal("StackedIgnores")
	}
}
`)
	var warn bytes.Buffer
	_, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Warn:     &warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	w := warn.String()
	if !strings.Contains(w, "redundant tmt:ignore[rounding-mode:Trunc] at lib.go:6; already auto-suppressed as equivalent (safe to remove)") {
		t.Fatalf("expected redundant auto-suppressed warning, got:\n%s", w)
	}
	if !strings.Contains(w, "unused tmt:ignore[rounding-mode:Ceil] at lib.go:10 matched no mutation; available on line 10:") {
		t.Fatalf("expected unused warning with available selectors on line 10, got:\n%s", w)
	}
	if !strings.Contains(w, "unused tmt:ignore[boundary] at lib.go:14 matched no mutation") {
		t.Fatalf("expected unused warning on line 14, got:\n%s", w)
	}
	if strings.Contains(w, "unused tmt:ignore[negation]") {
		t.Fatalf("stacked consecutive ignore comment must not be reported unused, got:\n%s", w)
	}
}

func TestLikelyEquivalentAnnotations(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/lequiv\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package lequiv

import "math"

func HalfRound(x float64) float64 {
	return math.Round(x * 0.5)
}

func HalfRoundToEven(x float64) float64 {
	return math.RoundToEven(x * 0.5)
}

func ZeroDiff(days, grace int) int {
	if days <= grace {
		return 0
	}
	return days - grace
}

func UnusedDiffReturnsOne(days, grace int) int {
	if days <= grace {
		return 0
	}
	_ = days - grace
	return 1
}

func VarOffsetDiff(days, grace, extra int) int {
	if days <= grace {
		return 0
	}
	return days - grace + extra
}

func ZeroClamp(x int) int {
	if x < 0 {
		x = 0
	}
	return x
}
`)
	fixture(t, dir, "lib_test.go", `package lequiv

import "testing"

func TestAll(t *testing.T) {
	if HalfRound(3) != 2 {
		t.Fatal("HalfRound")
	}
	if HalfRoundToEven(2) != 1 {
		t.Fatal("HalfRoundToEven")
	}
	if ZeroDiff(1, 5) != 0 || ZeroDiff(10, 5) != 5 {
		t.Fatal("ZeroDiff")
	}
	if UnusedDiffReturnsOne(1, 5) != 0 || UnusedDiffReturnsOne(10, 5) != 1 {
		t.Fatal("UnusedDiffReturnsOne")
	}
	if VarOffsetDiff(1, 5, 2) != 0 || VarOffsetDiff(10, 5, 2) != 7 {
		t.Fatal("VarOffsetDiff")
	}
	if ZeroClamp(-3) != 0 || ZeroClamp(4) != 4 {
		t.Fatal("ZeroClamp")
	}
}
`)
	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	foundHalf := false
	foundZeroDiff := false
	foundZeroClamp := false
	for _, f := range report.Findings {
		if f.Line == 6 && f.Rule == "rounding-mode" && f.Mutation == "Ceil" {
			if f.LikelyEquivalent == nil {
				t.Fatalf("expected LikelyEquivalent on HalfRound Ceil, got %+v", f)
			}
			if !strings.Contains(f.LikelyEquivalent.IgnoreHint, "@") || f.LikelyEquivalent.Counterexample == "" {
				t.Fatalf("expected @col ignore hint and counterexample, got %+v", f.LikelyEquivalent)
			}
			foundHalf = true
		}
		if f.Line == 10 && f.LikelyEquivalent != nil {
			t.Fatalf("RoundToEven must NOT be annotated as LikelyEquivalent: %+v", f)
		}
		if f.Line == 14 && f.LikelyEquivalent != nil {
			if !strings.Contains(f.LikelyEquivalent.IgnoreHint, "@") {
				t.Fatalf("expected @col in ignore hint, got %+v", f.LikelyEquivalent)
			}
			foundZeroDiff = true
		}
		if (f.Line == 21 || f.Line == 29) && f.LikelyEquivalent != nil {
			t.Fatalf("UnusedDiffReturnsOne / VarOffsetDiff must NOT be annotated as LikelyEquivalent: %+v", f)
		}
		if f.Line == 36 && f.LikelyEquivalent != nil {
			foundZeroClamp = true
		}
	}
	if !foundHalf {
		t.Fatalf("did not observe HalfRound Ceil finding; findings=%+v", report.Findings)
	}
	if !foundZeroDiff {
		t.Fatalf("did not observe ZeroDiff LikelyEquivalent finding; findings=%+v", report.Findings)
	}
	if !foundZeroClamp {
		t.Fatalf("did not observe ZeroClamp LikelyEquivalent finding; findings=%+v", report.Findings)
	}
}

func TestUndoChangesAddedOnlySnippet(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/undoadd\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package undoadd

func Work(x int) int {
	return x + 1
}
`)
	fixture(t, dir, "lib_test.go", `package undoadd

import "testing"

func TestWork(t *testing.T) {
	if Work(1) != 2 {
		t.Fatal("Work")
	}
}
`)
	runGitV09(t, dir, "init")
	runGitV09(t, dir, "config", "user.email", "test@example.com")
	runGitV09(t, dir, "config", "user.name", "Test")
	runGitV09(t, dir, "config", "commit.gpgsign", "false")
	runGitV09(t, dir, "add", ".")
	runGitV09(t, dir, "commit", "-m", "init")
	// Add a new unused helper function (added-only hunk: oldCount == 0).
	fixture(t, dir, "lib.go", `package undoadd

func Work(x int) int {
	return x + 1
}

func Extra(x int) int {
	return x * 2
}
`)
	report, err := Run(context.Background(), Config{
		Dir:         dir,
		Patterns:    []string{"."},
		Since:       "HEAD",
		UndoChanges: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range report.Findings {
		if f.Rule == "revert" && f.Status == "untested-change" {
			found = true
			if f.Mutation != "restore previous Git hunk" || f.Expression != "" {
				t.Fatalf("expected revert Mutation/Expression preserved for ID compat, got mutation=%q expr=%q", f.Mutation, f.Expression)
			}
			if !strings.Contains(f.Detail, "added-only hunk:") || !strings.Contains(f.Detail, "func Extra") {
				t.Fatalf("expected added-only snippet in Detail, got %q", f.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("expected untested-change revert finding, got %+v", report.Findings)
	}
}
