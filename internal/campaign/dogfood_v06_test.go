package campaign

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDogfoodV06DeletedAllTestsDetectsWeakenedInFullAndSourceOnly(t *testing.T) {
	skipSlowInShort(t)
	for _, tc := range []struct {
		name       string
		full       bool
		sourceOnly bool
	}{
		{name: "full", full: true},
		{name: "source-only", sourceOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/deltests\n\ngo 1.26.0\n")
			fixture(t, dir, "rules.go", `package deltests

func FreeShipping(cents int) bool {
	return cents >= 5000
}
`)
			fixture(t, dir, "rules_test.go", `package deltests

import "testing"

func TestFreeShipping(t *testing.T) {
	if FreeShipping(4999) {
		t.Fatal("4999 should not qualify")
	}
	if !FreeShipping(5000) {
		t.Fatal("5000 should qualify")
	}
}
`)
			runGit := func(args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			runGit("init", "-q")
			runGit("config", "user.email", "test@example.com")
			runGit("config", "user.name", "Test")
			runGit("config", "commit.gpgsign", "false")
			runGit("add", ".")
			runGit("commit", "-q", "-m", "initial")
			if err := os.Remove(filepath.Join(dir, "rules_test.go")); err != nil {
				t.Fatal(err)
			}

			var warn bytes.Buffer
			report, err := Run(t.Context(), Config{
				Dir:        dir,
				Patterns:   []string{"."},
				Since:      "HEAD",
				Full:       tc.full,
				SourceOnly: tc.sourceOnly,
				Jobs:       1,
				Timeout:    15 * time.Second,
				Warn:       &warn,
			})
			if err != nil {
				t.Fatal(err)
			}
			weakened := 0
			for _, f := range report.Findings {
				if f.Status == "weakened-test" {
					weakened++
				}
			}
			if weakened == 0 {
				t.Fatalf("expected weakened-test findings when all tests deleted in %s mode, got %+v", tc.name, report.Findings)
			}
			// With --require-tests, it must still fail with an error.
			if _, err := Run(t.Context(), Config{
				Dir:          dir,
				Patterns:     []string{"."},
				Since:        "HEAD",
				Full:         tc.full,
				SourceOnly:   tc.sourceOnly,
				RequireTests: true,
				Jobs:         1,
				Timeout:      15 * time.Second,
			}); err == nil {
				t.Fatalf("expected error with --require-tests when all tests deleted in %s mode", tc.name)
			}
		})
	}
}

func TestDogfoodV06SubtestTypoAndAllSkippedValidation(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/subtest\n\ngo 1.26.0\n")
	fixture(t, dir, "rules.go", `package subtest

func FreeShipping(cents int) bool {
	return cents >= 5000
}
`)
	fixture(t, dir, "rules_test.go", `package subtest

import "testing"

func TestShipping(t *testing.T) {
	t.Run("under", func(t *testing.T) {
		if FreeShipping(4999) {
			t.Fatal("4999")
		}
	})
	t.Run("at", func(t *testing.T) {
		if !FreeShipping(5000) {
			t.Fatal("5000")
		}
	})
}

func TestOnlySkipped(t *testing.T) {
	t.Skip("skipped on purpose")
}
`)
	// Typo in subtest name must fail with diagnostic naming the parent test.
	_, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		TestRun:      "^TestShipping$/^typo$",
		RequireTests: true,
		Jobs:         1,
		Timeout:      15 * time.Second,
	})
	if err == nil {
		t.Fatal("expected error for mistyped subtest selector")
	}
	if !strings.Contains(err.Error(), "TestShipping") || !strings.Contains(err.Error(), "depth 2") {
		t.Fatalf("expected parent test and depth diagnostic, got: %v", err)
	}

	// Valid subtest selector succeeds.
	report, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		TestRun:      "^TestShipping$/^at$",
		RequireTests: true,
		Jobs:         1,
		Timeout:      15 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected valid subtest selector to succeed, got: %v", err)
	}
	if report.Sites == 0 || report.MutantsRun == 0 {
		t.Fatalf("expected valid subtest run to evaluate mutants, got %+v", report)
	}

	// All-skipped test with --require-tests must fail with skipped count.
	_, err = Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		TestRun:      "^TestOnlySkipped$",
		RequireTests: true,
		Jobs:         1,
		Timeout:      15 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "0 runnable tests ran (1 skipped)") {
		t.Fatalf("expected 0 runnable tests (1 skipped) error, got: %v", err)
	}
}

func TestSplitTestRunPatternRespectsGroupsAndCharClasses(t *testing.T) {
	cases := []struct {
		pattern string
		want    int
	}{
		{"^TestShipping$", 1},
		{"^TestShipping$/^typo$", 2},
		{"^TestShipping$/^at$/^nested$", 3},
		{"^Test(A/B)$", 1},
		{"^Test[a/b]$", 1},
		{`^TestA\/B$`, 1},
	}
	for _, tc := range cases {
		if got := len(splitTestRunPattern(tc.pattern)); got != tc.want {
			t.Errorf("splitTestRunPattern(%q) depth = %d, want %d", tc.pattern, got, tc.want)
		}
	}
}

func TestDogfoodV06MergeSourceWitnessFilesCompiles(t *testing.T) {
	findings := []Finding{
		{
			Status: "source-survivor",
			SourceWitness: &SourceWitness{
				Call:          "Discount(10, 10)",
				Original:      "9",
				Mutated:       "10",
				SuggestedFile: "checkout_witness_test.go",
				Verified:      true,
				Code:          "package checkout\n\nimport \"testing\"\n\nfunc TestTmtSourceWitnessA(t *testing.T) {\n\tif got := Discount(10, 10); got != 9 {\n\t\tt.Fatalf(\"got %v, want 9\", got)\n\t}\n}\n",
			},
		},
		{
			Status: "source-survivor",
			SourceWitness: &SourceWitness{
				Call:          "Discount(100, 100)",
				Original:      "0",
				Mutated:       "100",
				SuggestedFile: "checkout_witness_test.go",
				Verified:      true,
				Code:          "package checkout\n\nimport \"testing\"\n\nfunc TestTmtSourceWitnessB(t *testing.T) {\n\tif got := Discount(100, 100); got != 0 {\n\t\tt.Fatalf(\"got %v, want 0\", got)\n\t}\n}\n",
			},
		},
	}
	merged := MergeSourceWitnessFiles(findings)
	if len(merged) != 1 {
		t.Fatalf("expected 1 merged witness file, got %d", len(merged))
	}
	code := merged[0].Code
	if strings.Count(code, "package checkout") != 1 {
		t.Fatalf("expected exactly one package declaration, got:\n%s", code)
	}
	if !strings.Contains(code, "TestTmtSourceWitnessA") || !strings.Contains(code, "TestTmtSourceWitnessB") {
		t.Fatalf("expected both test functions in merged file, got:\n%s", code)
	}

	// Colliding import local names (example.org/a/policy vs example.org/b/policy) must split into separate compilable files.
	colliding := []Finding{
		{
			Status: "source-survivor",
			SourceWitness: &SourceWitness{
				Call: "policy.A(1)", Original: "1", Mutated: "2", SuggestedFile: "shared_witness_test.go", Verified: true,
				Code: "package ext\n\nimport (\n\t\"testing\"\n\n\t\"example.org/a/policy\"\n)\n\nfunc TestA(t *testing.T) { _ = policy.A(1) }\n",
			},
		},
		{
			Status: "source-survivor",
			SourceWitness: &SourceWitness{
				Call: "policy.B(1)", Original: "1", Mutated: "2", SuggestedFile: "shared_witness_test.go", Verified: true,
				Code: "package ext\n\nimport (\n\t\"testing\"\n\n\t\"example.org/b/policy\"\n)\n\nfunc TestB(t *testing.T) { _ = policy.B(1) }\n",
			},
		},
	}
	split := MergeSourceWitnessFiles(colliding)
	if len(split) != 2 {
		t.Fatalf("expected colliding import names to split into 2 files, got %d: %+v", len(split), split)
	}
}

func TestValidateTestRunMatchTopLevelAlternation(t *testing.T) {
	inv := map[string][]string{"pkg": {"run:TestSmoke", "pass:TestSmoke"}}
	if err := validateTestRunMatch("^TestSmoke$|^TestAPI$/^nested$", inv); err != nil {
		t.Fatalf("expected top-level | alternation to accept TestSmoke, got: %v", err)
	}
	if err := validateTestRunMatch("^TestSmoke$/^typo$|^TestAPI$/^nested$", inv); err == nil {
		t.Fatal("expected unmatched subtest across all alternatives to fail")
	}
	spaceInv := map[string][]string{"pkg": {"run:TestAPI", "run:TestAPI/with_space", "pass:TestAPI/with_space", "pass:TestAPI"}}
	if err := validateTestRunMatch("^TestAPI$/^with space$", spaceInv); err != nil {
		t.Fatalf("expected space-normalized subtest match, got: %v", err)
	}
	if got := len(splitTestRunPattern("^Test[[:alpha:]|/]+$")); got != 1 {
		t.Fatalf("expected POSIX class with | and / not to split, got depth %d", got)
	}
}

func TestDogfoodV06WorkspaceDefaultPatternsAndCanonicalBaselineIDs(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.work", "go 1.26.0\n\nuse (\n\t./rules\n\t./returns\n)\n")
	fixture(t, dir, "rules/go.mod", "module example.org/rules\n\ngo 1.26.0\n")
	fixture(t, dir, "rules/policy/rules.go", "package policy\n\nfunc FreeShipping(cents int) bool {\n\treturn cents >= 5000\n}\n")
	fixture(t, dir, "rules/policy/rules_test.go", "package policy\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif !FreeShipping(6000) {\n\t\tt.Fatal(\"6000\")\n\t}\n}\n")
	fixture(t, dir, "returns/go.mod", "module example.org/returns\n\ngo 1.26.0\n")
	fixture(t, dir, "returns/policy/rules.go", "package policy\n\nfunc FreeShipping(cents int) bool {\n\treturn cents >= 5000\n}\n")
	fixture(t, dir, "returns/policy/rules_test.go", "package policy\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif !FreeShipping(6000) {\n\t\tt.Fatal(\"6000\")\n\t}\n}\n")

	// Omitting patterns at workspace root automatically expands go.work modules!
	listReport, err := Run(t.Context(), Config{
		Dir:  dir,
		List: true,
	})
	if err != nil {
		t.Fatalf("expected omitted patterns at go.work root to expand modules, got: %v", err)
	}
	if listReport.Sites < 2 {
		t.Fatalf("expected sites from both workspace modules, got %d", listReport.Sites)
	}

	// Workspace root run and module subdirectory run produce identical canonical IDs for rules/policy/rules.go.
	rootReport, err := Run(t.Context(), Config{
		Dir:      dir,
		Patterns: []string{"./rules/policy"},
		Jobs:     1,
		Timeout:  15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	modReport, err := Run(t.Context(), Config{
		Dir:      filepath.Join(dir, "rules"),
		Patterns: []string{"./policy"},
		Jobs:     1,
		Timeout:  15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	returnsReport, err := Run(t.Context(), Config{
		Dir:      filepath.Join(dir, "returns"),
		Patterns: []string{"./policy"},
		Jobs:     1,
		Timeout:  15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(r Report) []string {
		var out []string
		for _, f := range r.Findings {
			out = append(out, f.ID)
		}
		slices.Sort(out)
		return out
	}
	rootIDs, modIDs, retIDs := ids(rootReport), ids(modReport), ids(returnsReport)
	if len(rootIDs) == 0 || !slices.Equal(rootIDs, modIDs) {
		t.Fatalf("expected identical finding IDs from workspace root and module dir:\nroot=%v\nmod =%v", rootIDs, modIDs)
	}
	if slices.Equal(modIDs, retIDs) {
		t.Fatalf("expected distinct finding IDs between sibling modules with identical code, got %v", modIDs)
	}
}

func TestDogfoodV06CheckpointReuseAcrossJobsDisplayAndBaseline(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/ckpt\n\ngo 1.26.0\n")
	fixture(t, dir, "rules.go", "package ckpt\n\nfunc FreeShipping(cents int) bool {\n\treturn cents >= 5000\n}\n")
	fixture(t, dir, "rules_test.go", "package ckpt\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif FreeShipping(4999) || !FreeShipping(5000) {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")
	ckpt := filepath.Join(dir, "campaign.jsonl")
	baselineFile := filepath.Join(dir, "baseline.json")

	first, err := Run(t.Context(), Config{
		Dir:                    dir,
		Patterns:               []string{"."},
		Checkpoint:             ckpt,
		Jobs:                   2,
		Timeout:                15 * time.Second,
		ExcludeCheckpointPaths: []string{baselineFile},
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Replays == 0 {
		t.Fatalf("expected first run to execute replays, got %+v", first)
	}
	// Simulate writing baseline.json inside the repo after first run.
	if err := os.WriteFile(baselineFile, []byte(`{"schema":1,"ids":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Resume with different --jobs and --show-killed and existing baselineFile inside repo.
	second, err := Run(t.Context(), Config{
		Dir:                    dir,
		Patterns:               []string{"."},
		Checkpoint:             ckpt,
		Jobs:                   1,
		KilledFindings:         true,
		ShowUnreached:          true,
		Timeout:                15 * time.Second,
		ExcludeCheckpointPaths: []string{baselineFile},
	})
	if err != nil {
		t.Fatalf("expected checkpoint resume to succeed across --jobs/--show-killed/baseline write, got: %v", err)
	}
	if second.Resumed == 0 || second.Replays != 0 {
		t.Fatalf("expected resumed > 0 and replays == 0, got resumed=%d replays=%d", second.Resumed, second.Replays)
	}

	// Changing --test must reject with an actionable diff naming "test:".
	_, err = Run(t.Context(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		Checkpoint: ckpt,
		TestRun:    "^TestFreeShipping$",
		Jobs:       1,
		Timeout:    15 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "test:") {
		t.Fatalf("expected checkpoint mismatch naming changed test flag, got: %v", err)
	}

	// Changing --timeout must reject with an actionable diff naming "timeout:".
	_, err = Run(t.Context(), Config{
		Dir:             dir,
		Patterns:        []string{"."},
		Checkpoint:      ckpt,
		Jobs:            1,
		Timeout:         30 * time.Second,
		TimeoutExplicit: true,
	})
	if err == nil || !strings.Contains(err.Error(), "timeout:") {
		t.Fatalf("expected checkpoint mismatch naming changed timeout flag, got: %v", err)
	}
}

func TestDogfoodV06ListSinceWeakenedPreviewAndRuleValidationAndRequireReached(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/misc\n\ngo 1.26.0\n")
	fixture(t, dir, "rules.go", "package misc\n\nfunc FreeShipping(cents int) bool {\n\treturn cents >= 5000\n}\n\nfunc Uncalled(x int) bool {\n\treturn x > 10\n}\n")
	fixture(t, dir, "rules_test.go", "package misc\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif !FreeShipping(5000) {\n\t\tt.Fatal(\"5000\")\n\t}\n}\n")

	// Unknown --exclude-rule rejected with typo suggestion.
	_, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		ExcludeRules: []string{"boundry"},
		List:         true,
	})
	if err == nil || !strings.Contains(err.Error(), `did you mean "boundary"`) {
		t.Fatalf("expected typo suggestion for boundry, got: %v", err)
	}

	// Valid rule:category accepted and Shard populated.
	sharded, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		ExcludeRules: []string{"string-literal:messages"},
		Shard:        "0/2",
		List:         true,
	})
	if err != nil {
		t.Fatalf("expected valid rule:category and shard to succeed, got: %v", err)
	}
	if sharded.Shard == nil || sharded.Shard.Index != 0 || sharded.Shard.Total != 2 {
		t.Fatalf("expected Shard{0, 2}, got %+v", sharded.Shard)
	}

	// --require-reached fails when target line is unreached.
	_, err = Run(t.Context(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		Lines:          []string{"rules.go:8"},
		RequireReached: true,
		Jobs:           1,
		Timeout:        15 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "0 target sites reached") {
		t.Fatalf("expected unreached failure with --require-reached, got: %v", err)
	}

	// --require-reached fails with excluded-file reason when all files are excluded.
	_, err = Run(t.Context(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		ExcludeFiles:   []string{"*.go"},
		RequireReached: true,
		Jobs:           1,
		Timeout:        15 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "--exclude-file") {
		t.Fatalf("expected --exclude-file reason with --require-reached, got: %v", err)
	}

	// --list --since reports WeakenedCheck when test file changed.
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	runGit("config", "commit.gpgsign", "false")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "initial")
	fixture(t, dir, "rules_test.go", "package misc\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {}\n")

	preview, err := Run(t.Context(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Since:    "HEAD",
		List:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if preview.WeakenedCheck == nil || len(preview.WeakenedCheck.ChangedTestFiles) == 0 {
		t.Fatalf("expected WeakenedCheck preview when test file changed, got %+v", preview.WeakenedCheck)
	}
}
