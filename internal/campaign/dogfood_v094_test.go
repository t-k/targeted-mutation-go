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

func TestDogfoodV094ReportOnlyPreservesObservedInputGapAndGenerations(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/cpgen\n\ngo 1.26.0\n")
	fixture(t, dir, "allow.go", `package cpgen

func Allowed(v int) bool {
	return v >= 2
}
`)
	fixture(t, dir, "allow_test.go", `package cpgen

import "testing"

func TestAllowed(t *testing.T) {
	t.Run("gap", func(t *testing.T) {
		if Allowed(0) || !Allowed(4) {
			t.Fatal("unexpected")
		}
	})
	t.Run("full", func(t *testing.T) {
		if Allowed(0) || Allowed(1) || !Allowed(2) || !Allowed(4) {
			t.Fatal("unexpected")
		}
	})
}
`)

	journal := filepath.Join(t.TempDir(), "cp.jsonl")
	// 1. Default run with observation-settled input-gap (no replay).
	rep1, err := Run(context.Background(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		TestRun:    "^TestAllowed$/^gap$",
		Comparison: "boundary",
		Checkpoint: journal,
		Jobs:       1,
	})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if rep1.Survived != 1 || len(rep1.Findings) != 1 || rep1.Findings[0].Status != "input-gap" {
		t.Fatalf("expected 1 input-gap in first run, got survived=%d findings=%+v", rep1.Survived, rep1.Findings)
	}

	// --report-only must preserve the observation-settled input-gap with identical ID and count.
	ro1, err := Run(context.Background(), Config{
		Dir:        dir,
		Checkpoint: journal,
		ReportOnly: true,
	})
	if err != nil {
		t.Fatalf("report-only 1: %v", err)
	}
	if ro1.Survived != 1 || len(ro1.Findings) != 1 || ro1.Findings[0].ID != rep1.Findings[0].ID || ro1.Findings[0].Status != "input-gap" {
		t.Fatalf("report-only 1 mismatch: got survived=%d findings=%+v, want ID=%s input-gap", ro1.Survived, ro1.Findings, rep1.Findings[0].ID)
	}

	// 2. Second run in same journal with a different test inventory where the mutant is killed.
	// Using a fresh journal for conventional test-inventory switch (matching Astra repro):
	journal2 := filepath.Join(t.TempDir(), "cp-conv.jsonl")
	repA, err := Run(context.Background(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		Comparison:   "boundary",
		Conventional: true,
		Checkpoint:   journal2,
		Jobs:         1,
		TestRun:      "^TestAllowed$/^gap$",
	})
	if err != nil {
		t.Fatalf("conventional gap run: %v", err)
	}
	if repA.Survived != 1 {
		t.Fatalf("expected 1 survivor in gap run, got %d", repA.Survived)
	}
	// Now switch test inventory via TestRun? Note: TestRun is in fingerprint, so simulate
	// inventory change via env-driven subtest selection (same fingerprint? No, cleanEnv is hashed;
	// test generation isolation directly via journal2 + identical fingerprint with non-env file change?
	// Even better: test dynamic test inventory inside Go test using a temp file outside module!)
	marker := filepath.Join(t.TempDir(), "mode.txt")
	if err := os.WriteFile(marker, []byte("gap"), 0600); err != nil {
		t.Fatal(err)
	}
	dir2 := t.TempDir()
	fixture(t, dir2, "go.mod", "module example.org/cpgen2\n\ngo 1.26.0\n")
	fixture(t, dir2, "allow.go", "package cpgen2\n\nfunc Allowed(v int) bool { return v >= 2 }\n")
	fixture(t, dir2, "allow_test.go", `package cpgen2

import (
	"os"
	"strings"
	"testing"
)

func TestAllowed(t *testing.T) {
	mode, _ := os.ReadFile(`+"`"+marker+"`"+`)
	if strings.TrimSpace(string(mode)) == "gap" {
		t.Run("gap", func(t *testing.T) {
			if Allowed(0) || !Allowed(4) {
				t.Fatal("unexpected")
			}
		})
		return
	}
	t.Run("full", func(t *testing.T) {
		if Allowed(0) || Allowed(1) || !Allowed(2) || !Allowed(4) {
			t.Fatal("unexpected")
		}
	})
}
`)
	journal3 := filepath.Join(t.TempDir(), "cp-gen.jsonl")
	r1, err := Run(context.Background(), Config{
		Dir:          dir2,
		Patterns:     []string{"."},
		Comparison:   "boundary",
		Conventional: true,
		Checkpoint:   journal3,
		Jobs:         1,
	})
	if err != nil || r1.Survived != 1 {
		t.Fatalf("gen1 run: err=%v survived=%d", err, r1.Survived)
	}
	if err := os.WriteFile(marker, []byte("full"), 0600); err != nil {
		t.Fatal(err)
	}
	r2, err := Run(context.Background(), Config{
		Dir:          dir2,
		Patterns:     []string{"."},
		Comparison:   "boundary",
		Conventional: true,
		Checkpoint:   journal3,
		Jobs:         1,
	})
	if err != nil || r2.Killed != 1 || r2.Survived != 0 {
		t.Fatalf("gen2 run: err=%v killed=%d survived=%d", err, r2.Killed, r2.Survived)
	}
	roLatest, err := Run(context.Background(), Config{
		Dir:            dir2,
		Checkpoint:     journal3,
		ReportOnly:     true,
		KilledFindings: true,
	})
	if err != nil {
		t.Fatalf("report-only latest: %v", err)
	}
	if roLatest.Killed != 1 || roLatest.Survived != 0 || len(roLatest.Findings) != 1 {
		t.Fatalf("expected latest generation only (killed=1, survived=0, len=1), got killed=%d survived=%d findings=%+v",
			roLatest.Killed, roLatest.Survived, roLatest.Findings)
	}
}

func TestDogfoodV094RequireReachedDecoupledFromVerifySurvivorsAndConventional(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/reach\n\ngo 1.26.0\n")
	fixture(t, dir, "gates.go", `package reach

func Unused(x int) bool {
	return x >= 10
}

func Clamp(x int) int {
	if x < 0 {
		return 0
	}
	return x
}
`)
	fixture(t, dir, "gates_test.go", `package reach

import "testing"

func TestClamp(t *testing.T) {
	if Clamp(-1) != 0 || Clamp(5) != 5 {
		t.Fatal("unexpected")
	}
}
`)
	for _, tc := range []struct {
		name            string
		verifySurvivors bool
		conventional    bool
	}{
		{name: "verify-survivors", verifySurvivors: true},
		{name: "conventional", conventional: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Run(context.Background(), Config{
				Dir:             dir,
				Patterns:        []string{"."},
				Lines:           []string{"gates.go:4"},
				SourceOnly:      true,
				RequireReached:  true,
				VerifySurvivors: tc.verifySurvivors,
				Conventional:    tc.conventional,
				Jobs:            1,
			})
			if err == nil {
				t.Fatalf("expected --require-reached error for unreached line under %s", tc.name)
			}
		})
	}
}

func TestDogfoodV094FullGenericOrderedComparison(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/genord\n\ngo 1.26.0\n")
	fixture(t, dir, "gen.go", `package genord

func Generic[T ~int](x, y T) bool {
	return x == y
}
`)
	fixture(t, dir, "gen_test.go", `package genord

import "testing"

func TestGeneric(t *testing.T) {
	if !Generic(1, 1) || Generic(1, 2) {
		t.Fatal("unexpected")
	}
}
`)
	fullRep, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Jobs:     1,
	})
	if err != nil {
		t.Fatalf("full run: %v", err)
	}
	if fullRep.Survived == 0 {
		t.Fatalf("expected --full to detect surviving ordered comparison (>=) on Generic[T ~int], got survived=0 killed=%d", fullRep.Killed)
	}
	foundGE := false
	for _, f := range fullRep.Findings {
		if strings.Contains(f.Mutation, ">=") && f.Status == "source-survivor" {
			foundGE = true
			break
		}
	}
	if !foundGE {
		t.Fatalf("expected surviving >= mutation in --full findings, got %+v", fullRep.Findings)
	}
}

func TestDogfoodV094QuantizedUint8MulNoFalseInputGap(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/quant\n\ngo 1.26.0\n")
	fixture(t, dir, "quant.go", `package quant

func Quantized(v uint8) bool {
	return v*2 >= 5
}
`)
	fixture(t, dir, "quant_test.go", `package quant

import "testing"

func TestQuantizedAll256(t *testing.T) {
	for i := 0; i < 256; i++ {
		v := uint8(i)
		want := uint8(v*2) >= 5
		if Quantized(v) != want {
			t.Fatalf("v=%d", v)
		}
	}
}
`)
	rep, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Jobs:     1,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if rep.Survived != 0 {
		t.Fatalf("expected 0 false input-gaps for exhaustively tested uint8 v*2 >= 5, got %+v", rep.Findings)
	}

	// Counterexample check: (v & 1) * 6 on uint8 can reach 6 (when v=1).
	// Testing only v=0 must still report the real input-gap on >= 6.
	dir2 := t.TempDir()
	fixture(t, dir2, "go.mod", "module example.org/quant6\n\ngo 1.26.0\n")
	fixture(t, dir2, "q6.go", "package quant6\n\nfunc Scaled(v uint8) bool { return (v&1)*6 >= 6 }\n")
	fixture(t, dir2, "q6_test.go", "package quant6\n\nimport \"testing\"\n\nfunc TestScaled(t *testing.T) { if Scaled(0) { t.Fatal() } }\n")
	rep2, err := Run(context.Background(), Config{
		Dir:      dir2,
		Patterns: []string{"."},
		Jobs:     1,
	})
	if err != nil {
		t.Fatalf("scaled run: %v", err)
	}
	if rep2.Survived == 0 {
		t.Fatalf("expected real input-gap for (v&1)*6 >= 6 when only v=0 is tested, got survived=0")
	}
}

func TestDogfoodV094BlockCommentIgnoredInBuildConstraintAndSplitSubprocess(t *testing.T) {
	// 1. Block comment containing //go:build must NOT be treated as a real build constraint.
	src := []byte("/*\nExample header:\n//go:build fake\n*/\npackage p\n")
	if got := sourceBuildConstraint("a.go", src); got != "" {
		t.Fatalf("expected empty build constraint for block-commented directive, got %q", got)
	}

	// 2. Split-file subprocess helper: a_test.go uses os.Args[0], b_test.go imports os/exec.
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a_test.go")
	bPath := filepath.Join(dir, "b_test.go")
	fixture(t, dir, "a_test.go", "package p\n\nimport \"os\"\n\nfunc helper() string { return os.Args[0] }\n")
	fixture(t, dir, "b_test.go", "package p\n\nimport \"os/exec\"\n\nfunc spawn(bin string) *exec.Cmd { return exec.Command(bin) }\n")
	matches := filterSubprocessTestFiles([]string{aPath, bPath}, false, testFilter{})
	if len(matches) == 0 {
		t.Fatal("expected split-file os.Args[0] + os/exec helper to be detected as subprocess test")
	}
}

func TestDogfoodV094PointerReceiverMethodNotEquivalent(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/ptrrecv\n\ngo 1.26.0\n")
	fixture(t, dir, "amount.go", `package ptrrecv

import "math"

type Amount float64

func (a *Amount) Set(x float64) { *a = Amount(x) }

func Rounded(x float64) float64 {
	var a Amount
	a.Set(x)
	return math.Floor(float64(a))
}
`)
	fixture(t, dir, "amount_test.go", `package ptrrecv

import "testing"

func TestRounded(t *testing.T) {
	if got := Rounded(-1.5); got != -2 {
		t.Fatalf("got %v, want -2", got)
	}
}
`)
	rep, err := Run(context.Background(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		SourceOnly:     true,
		KilledFindings: true,
		Jobs:           1,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	foundTrunc := false
	for _, f := range rep.Findings {
		if f.Rule == "rounding-mode" && strings.Contains(f.Mutation, "Trunc") && f.Status == "killed" {
			foundTrunc = true
			break
		}
	}
	if !foundTrunc {
		t.Fatalf("expected math.Floor->math.Trunc to be enumerated and killed (not auto-suppressed), got %+v", rep.Findings)
	}
}

func TestDogfoodV094SourceWitnessBuildConstraintAndBudget(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	// 1. Build tag inheritance on generated witness file.
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/btag\n\ngo 1.26.0\n")
	fixture(t, dir, "base.go", "package btag\n")
	fixture(t, dir, "extra.go", `//go:build extra

package btag

import "strings"

func Extra(s string) bool {
	return strings.HasPrefix(s, "a")
}
`)
	fixture(t, dir, "extra_test.go", `//go:build extra

package btag

import "testing"

func TestExtra(t *testing.T) {
	if !Extra("ab") {
		t.Fatal("unexpected")
	}
}
`)
	rep, err := Run(context.Background(), Config{
		Dir:             dir,
		Patterns:        []string{"."},
		Tags:            "extra",
		SourceOnly:      true,
		VerifyWitnesses: true,
		Jobs:            1,
	})
	if err != nil {
		t.Fatalf("build-tag witness run: %v", err)
	}
	if len(rep.WitnessFiles) == 0 {
		t.Fatalf("expected verified witness file for Extra, got findings=%+v", rep.Findings)
	}
	wf := rep.WitnessFiles[0]
	if !strings.Contains(wf.Code, "//go:build extra") {
		t.Fatalf("expected //go:build extra in witness file, got:\n%s", wf.Code)
	}
	// Writing witness file into package must pass BOTH `go test -tags extra .` AND `go test .`!
	fixture(t, dir, wf.File, wf.Code)
	for _, args := range [][]string{{"test", "-tags", "extra", "."}, {"test", "."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v failed after adding witness file: %v\n%s", args, err, out)
		}
	}

	// 2. Budget pre-filtering: 8 ineligible methods must not starve 1 eligible top-level function.
	dir2 := t.TempDir()
	fixture(t, dir2, "go.mod", "module example.org/budget\n\ngo 1.26.0\n")
	fixture(t, dir2, "a_methods.go", `package budget

import "strings"

type S struct{}

func (S) M1(s string) bool { return strings.HasPrefix(s, "a") }
func (S) M2(s string) bool { return strings.HasPrefix(s, "a") }
func (S) M3(s string) bool { return strings.HasPrefix(s, "a") }
func (S) M4(s string) bool { return strings.HasPrefix(s, "a") }
func (S) M5(s string) bool { return strings.HasPrefix(s, "a") }
func (S) M6(s string) bool { return strings.HasPrefix(s, "a") }
func (S) M7(s string) bool { return strings.HasPrefix(s, "a") }
func (S) M8(s string) bool { return strings.HasPrefix(s, "a") }
func Zebra(s string) bool  { return strings.HasPrefix(s, "a") }
`)
	fixture(t, dir2, "a_methods_test.go", `package budget

import "testing"

func TestAll(t *testing.T) {
	var s S
	if !s.M1("a") || !s.M2("a") || !s.M3("a") || !s.M4("a") ||
		!s.M5("a") || !s.M6("a") || !s.M7("a") || !s.M8("a") || !Zebra("a") {
		t.Fatal("unexpected")
	}
}
`)
	rep2, err := Run(context.Background(), Config{
		Dir:             dir2,
		Patterns:        []string{"."},
		SourceOnly:      true,
		VerifyWitnesses: true,
		Jobs:            1,
	})
	if err != nil {
		t.Fatalf("budget run: %v", err)
	}
	foundZebra := false
	for _, f := range rep2.Findings {
		if f.SourceWitness != nil && f.SourceWitness.Verified && strings.HasPrefix(f.SourceWitness.Call, "Zebra(") {
			foundZebra = true
			break
		}
	}
	if !foundZebra {
		t.Fatalf("expected Zebra to receive a verified source witness despite 8 ineligible methods")
	}
}

func TestDogfoodV094DefaultSinceDetectsWeakenedThresholdAssertion(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/weakthresh\n\ngo 1.26.0\n")
	fixture(t, dir, "rate.go", `package weakthresh

func Free(x int) bool {
	return x >= 50
}
`)
	fixture(t, dir, "rate_test.go", `package weakthresh

import "testing"

func TestFree(t *testing.T) {
	if Free(40) {
		t.Fatal("40")
	}
	if Free(49) {
		t.Fatal("49")
	}
	if !Free(50) {
		t.Fatal("50")
	}
}
`)
	gitExec(t, dir, "init")
	gitExec(t, dir, "config", "user.email", "test@example.com")
	gitExec(t, dir, "config", "user.name", "Test")
	gitExec(t, dir, "add", ".")
	gitExec(t, dir, "commit", "--no-gpg-sign", "-m", "initial")

	// Weaken test: keep calling Free(49) so 49 is observed, but drop assertion.
	fixture(t, dir, "rate_test.go", `package weakthresh

import "testing"

func TestFree(t *testing.T) {
	if Free(40) {
		t.Fatal("40")
	}
	_ = Free(49)
	if !Free(50) {
		t.Fatal("50")
	}
}
`)
	rep, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Since:    "HEAD",
		Jobs:     1,
	})
	if err != nil {
		t.Fatalf("since run: %v", err)
	}
	foundWeakened := false
	for _, f := range rep.Findings {
		if f.Status == "weakened-test" {
			foundWeakened = true
			break
		}
	}
	if !foundWeakened {
		t.Fatalf("expected default --since to detect weakened-test for removed Free(49) assertion, got %+v", rep.Findings)
	}
}

func TestDogfoodV094OldGoVersionNoticeAndListRequireReached(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/oldgo\n\ngo 1.12\n")
	fixture(t, dir, "old.go", "package oldgo\n\nfunc Check(x int) bool { return x >= 10 }\n")
	fixture(t, dir, "old_test.go", "package oldgo\n\nimport \"testing\"\n\nfunc TestCheck(t *testing.T) { if !Check(10) { t.Fatal() } }\n")

	var warn bytes.Buffer
	rep, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Warn:     &warn,
		Jobs:     1,
	})
	if err != nil {
		t.Fatalf("old go run: %v", err)
	}
	if rep.Evaluation != EvaluationUnsupportedGo || rep.Incomplete != 1 {
		t.Fatalf("expected one site left unevaluated, got %s with %d incomplete", rep.Evaluation, rep.Incomplete)
	}
	if !strings.Contains(warn.String(), "go 1.12") || !strings.Contains(warn.String(), "--source-only") {
		t.Fatalf("expected warning explaining go 1.12 probe skip and --source-only hint, got %q", warn.String())
	}

	// --list --require-reached on 0 candidates must return an error.
	_, err = Run(context.Background(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		List:           true,
		RequireReached: true,
		Jobs:           1,
	})
	if err == nil {
		t.Fatal("expected --list --require-reached with 0 candidates to fail")
	}
}

func TestDogfoodV094MutationReplaysCountsRetries(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "retry-once")
	fixture(t, dir, "go.mod", "module example.org/retrycnt\n\ngo 1.26.0\n")
	fixture(t, dir, "allow.go", "package retrycnt\n\nfunc Allowed(v int) bool { return v >= 2 }\n")
	fixture(t, dir, "allow_test.go", `package retrycnt

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("TMT_GO_MUTATION") != "" {
		if _, err := os.Stat(`+"`"+marker+"`"+`); os.IsNotExist(err) {
			_ = os.WriteFile(`+"`"+marker+"`"+`, []byte("1"), 0600)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func TestAllowed(t *testing.T) {
	if Allowed(1) || !Allowed(2) {
		t.Fatal("unexpected")
	}
}
`)
	rep, err := Run(context.Background(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		Comparison:   "boundary",
		InfraRetries: 1,
		Timeout:      15 * time.Second,
		Jobs:         1,
	})
	if err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if rep.Killed != 1 {
		t.Fatalf("expected 1 killed, got %d", rep.Killed)
	}
	if rep.Replays != 2 {
		t.Fatalf("expected mutation_replays=2 (initial launch + 1 retry), got %d", rep.Replays)
	}
}

func TestDogfoodV094GitAttributesBinarySinceScope(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/binattr\n\ngo 1.26.0\n")
	fixture(t, dir, ".gitattributes", "*.go binary\n")
	fixture(t, dir, "rule.go", "package binattr\n\nfunc Limit(x int) bool {\n\treturn x >= 10\n}\n")
	fixture(t, dir, "rule_test.go", "package binattr\n\nimport \"testing\"\n\nfunc TestLimit(t *testing.T) {\n\tif Limit(5) || !Limit(20) { t.Fatal() }\n}\n")
	gitExec(t, dir, "init")
	gitExec(t, dir, "config", "user.email", "test@example.com")
	gitExec(t, dir, "config", "user.name", "Test")
	gitExec(t, dir, "add", ".")
	gitExec(t, dir, "commit", "--no-gpg-sign", "-m", "initial")

	fixture(t, dir, "rule.go", "package binattr\n\nfunc Limit(x int) bool {\n\treturn x >= 12\n}\n")
	scope, reverts, err := gitScope(context.Background(), dir, "HEAD", true)
	if err != nil {
		t.Fatalf("gitScope: %v", err)
	}
	rulePath, _ := filepath.EvalSymlinks(filepath.Join(dir, "rule.go"))
	if !scope.Contains(rulePath, 4, 4) {
		t.Fatalf("expected changed line 4 to be in scope despite .gitattributes binary, got %+v", scope)
	}
	if len(reverts) == 0 {
		t.Fatalf("expected --undo-changes reverts despite .gitattributes binary")
	}
}

func TestDogfoodV094StreamingGitStatusHash(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(p, bytes.Repeat([]byte("abcd"), 1024), 0600); err != nil {
		t.Fatal(err)
	}
	h1, err := hashFileStreaming(p)
	if err != nil {
		t.Fatalf("hashFileStreaming 1: %v", err)
	}
	if err := os.WriteFile(p, bytes.Repeat([]byte("abce"), 1024), 0600); err != nil {
		t.Fatal(err)
	}
	h2, err := hashFileStreaming(p)
	if err != nil {
		t.Fatalf("hashFileStreaming 2: %v", err)
	}
	if h1 == h2 {
		t.Fatal("expected different SHA-256 digests for modified file")
	}
}

func gitExec(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}
