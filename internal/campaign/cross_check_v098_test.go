package campaign

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCrossCheckCheckpointNestedFixtureDirsInvalidated(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/nestedfix\n\ngo 1.26.0\n")
	fixture(t, dir, "rule.go", `package nestedfix

func Allow(n int) bool {
	return n > 0
}
`)
	fixture(t, dir, "rule_test.go", `package nestedfix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAllow(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "docs.local", "boundary.txt"))
	if err != nil {
		t.Fatal(err)
	}
	mode := strings.TrimSpace(string(raw))
	if !Allow(1) || Allow(-1) {
		t.Fatal("expected Allow(1)=true and Allow(-1)=false")
	}
	if mode == "strict" && Allow(0) {
		t.Fatal("expected Allow(0) to be false in strict mode")
	}
}
`)
	fixture(t, dir, "testdata/docs.local/boundary.txt", "strict\n")
	fixture(t, dir, "docs.local/note.txt", "initial\n")

	cpPath := filepath.Join(t.TempDir(), "campaign.ckpt")
	cfg := Config{
		Dir:            dir,
		Patterns:       []string{"."},
		SourceOnly:     true,
		Checkpoint:     cpPath,
		Jobs:           1,
		Timeout:        15 * time.Second,
		KilledFindings: true,
	}

	first, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatalf("first run failed: %v", err)
	}
	if first.Killed == 0 || first.Survived != 0 {
		t.Fatalf("expected initial run to kill mutant, got %+v", first)
	}

	// Editing root-level docs.local must NOT invalidate the checkpoint.
	fixture(t, dir, "docs.local/note.txt", "updated-root-note\n")
	second, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if second.Resumed == 0 {
		t.Fatalf("expected checkpoint reuse after root docs.local edit, got Resumed=%d", second.Resumed)
	}

	// Editing nested testdata/docs.local/boundary.txt MUST invalidate the checkpoint
	// so the now-surviving mutant is not served as a stale kill.
	fixture(t, dir, "testdata/docs.local/boundary.txt", "loose\n")
	_, err = Run(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "checkpoint fingerprint does not match") {
		t.Fatalf("expected nested testdata/docs.local edit to invalidate checkpoint, got err=%v", err)
	}
}

func TestCrossCheckExcludeFileLiteralBeforeGlob(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "rate[ab].go", "package p\n")
	fixture(t, dir, "ratea.go", "package p\n")
	fixture(t, dir, "rate[1.go", "package p\n")
	fixture(t, dir, "pkg/rate[ab].go", "package sub\n")
	fixture(t, dir, "pkg/ratea.go", "package sub\n")
	fixture(t, dir, "pkg/nested[1.go", "package sub\n")

	if err := validateExcludeFilePatterns(dir, []string{"rate[ab].go", "rate[1.go", "nested[1.go"}); err != nil {
		t.Fatalf("literal existing paths (root and nested basename) must pass validation: %v", err)
	}
	linkDir := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(dir, linkDir); err == nil {
		if err := validateExcludeFilePatterns(linkDir, []string{"nested[1.go"}); err != nil {
			t.Fatalf("symlinked --dir must also validate nested literal basename: %v", err)
		}
	}
	if !matchesExcludeFiles(dir, []string{"nested[1.go"}, "pkg/nested[1.go") {
		t.Fatal("expected nested invalid-glob literal basename to match")
	}

	// Root-level literal file rate[ab].go must exclude itself and NOT ratea.go.
	if !matchesExcludeFiles(dir, []string{"rate[ab].go"}, "rate[ab].go") {
		t.Fatal("expected literal rate[ab].go to match itself")
	}
	if matchesExcludeFiles(dir, []string{"rate[ab].go"}, "ratea.go") {
		t.Fatal("expected literal rate[ab].go NOT to match ratea.go")
	}

	// Invalid-glob literal filename rate[1.go must match itself literally.
	if !matchesExcludeFiles(dir, []string{"rate[1.go"}, "rate[1.go") {
		t.Fatal("expected literal rate[1.go to match itself")
	}

	// Subdirectory basename match: pkg/rate[ab].go exists, so basename pattern must
	// match pkg/rate[ab].go and NOT pkg/ratea.go.
	if !matchesExcludeFiles(dir, []string{"rate[ab].go"}, "pkg/rate[ab].go") {
		t.Fatal("expected pkg/rate[ab].go to match basename literal")
	}
	if matchesExcludeFiles(dir, []string{"rate[ab].go"}, "pkg/ratea.go") {
		t.Fatal("expected pkg/ratea.go NOT to match when pkg/rate[ab].go exists")
	}

	// When no literal file exists for the pattern, glob semantics still apply.
	dirGlob := t.TempDir()
	fixture(t, dirGlob, "ratea.go", "package p\n")
	if !matchesExcludeFiles(dirGlob, []string{"rate[ab].go"}, "ratea.go") {
		t.Fatal("expected glob rate[ab].go to match ratea.go when literal rate[ab].go does not exist")
	}
	if err := validateExcludeFilePatterns(dirGlob, []string{"rate[1.go"}); err == nil {
		t.Fatal("expected invalid glob without existing literal file to fail validation")
	}
}

func TestCrossCheckPICTOutcomeAndReachabilityMatrix(t *testing.T) {
	type pictRow struct {
		outcomeType    string
		signalKilled   bool
		requireReached bool
		subprocessPkg  bool
		covered        bool
		wantKind       string
		wantReached    bool
	}
	var rows []pictRow
	for _, row := range loadPICTTable(t, "review-v099-infra-outcome-reachability.tsv", "OutcomeType", "SignalKilled", "RequireReached", "SubprocessPkg", "Covered") {
		flags := make([]bool, 4)
		for i, cell := range row[1:] {
			var err error
			if flags[i], err = strconv.ParseBool(cell); err != nil {
				t.Fatal(err)
			}
		}
		tc := pictRow{outcomeType: row[0], signalKilled: flags[0], requireReached: flags[1], subprocessPkg: flags[2], covered: flags[3]}
		// Oracle: an external signal or a failure before any test started is an
		// infrastructure error and never a verified reach; a failing test or a code
		// crash is a kill that reached the site; a passing run reached the site only
		// when coverage says so.
		switch tc.outcomeType {
		case "external_signal", "pre_test_fail":
			tc.wantKind, tc.wantReached = "error", false
		case "test_fail", "runtime_crash":
			tc.wantKind, tc.wantReached = "failed", true
		case "normal_pass":
			tc.wantKind, tc.wantReached = "passed", tc.covered
		default:
			t.Fatalf("unknown OutcomeType %q", tc.outcomeType)
		}
		rows = append(rows, tc)
	}

	for i, tc := range rows {
		var out commandOutput
		switch tc.outcomeType {
		case "normal_pass":
			_, _ = out.Write([]byte(
				`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
					`{"Action":"pass","Package":"example.org/p","Test":"TestA"}` + "\n" +
					`{"Action":"pass","Package":"example.org/p"}` + "\n",
			))
		case "test_fail":
			_, _ = out.Write([]byte(
				`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
					`{"Action":"fail","Package":"example.org/p","Test":"TestA"}` + "\n" +
					`{"Action":"fail","Package":"example.org/p"}` + "\n",
			))
			if tc.signalKilled {
				_, _ = out.Write([]byte(`{"Action":"output","Package":"example.org/p","Output":"signal: killed\n"}` + "\n"))
			}
		case "runtime_crash":
			_, _ = out.Write([]byte(
				`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
					`{"Action":"output","Package":"example.org/p","Output":"fatal error: sync: unlock of unlocked mutex\n"}` + "\n" +
					`{"Action":"fail","Package":"example.org/p"}` + "\n",
			))
		case "external_signal":
			_, _ = out.Write([]byte(
				`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
					`{"Action":"output","Package":"example.org/p","Output":"signal: killed\n"}` + "\n" +
					`{"Action":"fail","Package":"example.org/p"}` + "\n",
			))
		case "pre_test_fail":
			if tc.signalKilled {
				_, _ = out.Write([]byte(`{"Action":"output","Package":"example.org/p","Output":"signal: terminated\n"}` + "\n"))
			}
			_, _ = out.Write([]byte(`{"Action":"fail","Package":"example.org/p"}` + "\n"))
		}
		out.finish()

		var runErr error
		exitCode := 0
		if tc.outcomeType != "normal_pass" {
			runErr = &exec.ExitError{}
			exitCode = 1
		}
		res := commandResult{
			failed:       out.failed,
			packages:     out.packages,
			startedPkgs:  out.startedPkgs,
			inflight:     out.inflightTests(),
			exitCode:     exitCode,
			signalKilled: out.signalKilled || exitCode < 0,
		}
		classifyCommandResult(&res, runErr, &out, false, false, nil, exitCode)
		kind := res.kind
		if kind != tc.wantKind {
			t.Fatalf("row %d (%+v): got kind=%q, want %q (signalKilled=%v crashed=%v)", i, tc, kind, tc.wantKind, out.signalKilled, out.crashed)
		}

		// Verify reachability gate logic (H).
		s := &session{
			cfg: Config{RequireReached: tc.requireReached},
			subprocessTestedPkgs: map[string]bool{
				"example.org/p": tc.subprocessPkg,
			},
			sources: []sourceJob{{
				pkgPath: "example.org/p",
				finding: Finding{File: "a.go", StartLine: 5, Column: 2, EndLine: 5},
			}},
		}
		if tc.covered {
			s.coverage.blocks = map[string][]coverBlock{
				"example.org/p/a.go": {{startLine: 1, startCol: 1, endLine: 10, endCol: 1, count: 1}},
			}
		} else {
			s.coverage.blocks = map[string][]coverBlock{
				"example.org/p/a.go": {{startLine: 1, startCol: 1, endLine: 10, endCol: 1, count: 0}},
			}
		}
		var status string
		switch kind {
		case "passed":
			status = "source-survivor"
		case "failed":
			status = "killed"
		case "error":
			status = "error"
		}
		srcRes := []sourceResult{{jobResult: jobResult{finding: Finding{Status: status, Evidence: "source-replay"}}}}
		// For "error", source replay is incomplete and not a verified reach unless covered (for !requireReached).
		if kind == "error" {
			// Ensure external signal error is never counted as killed.
			if status == "killed" {
				t.Fatalf("row %d: error must not be killed", i)
			}
			continue
		}
		gotReached := s.reachedCandidateCount(nil, nil, srcRes) > 0
		if gotReached != tc.wantReached {
			t.Fatalf("row %d (%+v): got reached=%v, want %v", i, tc, gotReached, tc.wantReached)
		}
	}
}

func TestCrossCheckRequireReachedSubprocessUnreached(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/subreach\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package subreach

func Unused(x int) bool {
	return x > 10
}

func Used(x int) bool {
	return x > 0
}
`)
	// Test calls os.Executable() (and imports os/exec) but never calls Unused().
	fixture(t, dir, "lib_test.go", `package subreach

import (
	"os"
	"os/exec"
	"testing"
)

func TestOnlyExecutable(t *testing.T) {
	if os.Getenv("SUBREACH_HELPER") == "1" {
		if !Used(1) || Used(0) {
			os.Exit(1)
		}
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestOnlyExecutable$")
	cmd.Env = append(os.Environ(), "SUBREACH_HELPER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper failed: %v: %s", err, out)
	}
}
`)

	// Unreached function Unused must fail --require-reached even though the package
	// is subprocess-tested.
	_, err := Run(context.Background(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		Lines:          []string{"lib.go:4"},
		SourceOnly:     true,
		RequireReached: true,
		Jobs:           1,
		Timeout:        15 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "0 target candidates reached") {
		t.Fatalf("expected --require-reached rejection for unreached subprocess survivor, got err=%v", err)
	}

	// Reached function Used is killed inside the subprocess helper, so
	// --require-reached must pass in both --source-only and --full modes.
	for _, full := range []bool{false, true} {
		rep, err := Run(context.Background(), Config{
			Dir:            dir,
			Patterns:       []string{"."},
			Lines:          []string{"lib.go:8"},
			SourceOnly:     !full,
			Full:           full,
			RequireReached: true,
			Jobs:           1,
			Timeout:        15 * time.Second,
		})
		if err != nil {
			t.Fatalf("expected --require-reached to pass (full=%v) when subprocess kills mutant, got err=%v", full, err)
		}
		if rep.Killed == 0 {
			t.Fatalf("expected Used mutant to be killed by subprocess helper (full=%v), got %+v", full, rep)
		}
	}
}

func TestCrossCheckSignalReadyLogBeforePanicStillKilled(t *testing.T) {
	// 1. Test-scoped log containing "signal: killed" before a real panic must still be crash-killed.
	var out commandOutput
	_, _ = out.Write([]byte(
		`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
			`{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"signal: killed\n"}` + "\n" +
			`{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"panic: boom\n"}` + "\n" +
			`{"Action":"fail","Package":"example.org/p"}` + "\n",
	))
	out.finish()
	res := commandResult{
		failed:       out.failed,
		packages:     out.packages,
		startedPkgs:  out.startedPkgs,
		inflight:     out.inflightTests(),
		exitCode:     2,
		signalKilled: out.signalKilled && !out.crashed,
	}
	classifyCommandResult(&res, &exec.ExitError{}, &out, false, false, nil, 2)
	if res.signalKilled {
		t.Fatal("test-scoped log 'signal: killed' followed by panic must not set signalKilled")
	}
	if res.kind != "failed" || !res.crashed {
		t.Fatalf("expected panic after test log to be classified as crash-kill, got %+v", res)
	}

	// 2. Output without trailing newline before SIGKILL ("progresssignal: killed")
	// (including when go test -json tags it with the active Test name) must be
	// detected as external signal termination (error, not crash-kill).
	var outConcat commandOutput
	_, _ = outConcat.Write([]byte(
		`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
			`{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"progresssignal: killed\n"}` + "\n" +
			`{"Action":"fail","Package":"example.org/p"}` + "\n",
	))
	outConcat.finish()
	resConcat := commandResult{
		failed:       outConcat.failed,
		packages:     outConcat.packages,
		startedPkgs:  outConcat.startedPkgs,
		inflight:     outConcat.inflightTests(),
		exitCode:     1,
		signalKilled: outConcat.signalKilled && !outConcat.crashed,
	}
	classifyCommandResult(&resConcat, &exec.ExitError{}, &outConcat, false, false, nil, 1)
	if !resConcat.signalKilled || resConcat.kind != "error" {
		t.Fatalf("expected concatenated signal: killed to be error, got %+v", resConcat)
	}
}
