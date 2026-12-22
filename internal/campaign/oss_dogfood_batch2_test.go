package campaign

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

// F-05: a mutant that deadlocks is killed by a timeout, which a serial rerun
// confirms. A second run must not wait for the same timeouts again.
func TestBatch2ConfirmedTimeoutKillsAreResumed(t *testing.T) {
	skipSlowInShort(t)
	for _, jobs := range []int{1, 2} {
		t.Run(fmt.Sprintf("jobs %d", jobs), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/deadlock\n\ngo 1.26.0\n")
			fixture(t, dir, "pass.go", "package deadlock\n\nfunc Pass(n int) int {\n\tch := make(chan int, 1)\n\tch <- n\n\treturn <-ch\n}\n")
			fixture(t, dir, "pass_test.go", "package deadlock\n\nimport \"testing\"\n\nfunc TestPass(t *testing.T) {\n\tif Pass(3) != 3 {\n\t\tt.Fatal(\"wrong value\")\n\t}\n}\n")
			cfg := Config{Dir: dir, Patterns: []string{"."}, Full: true, Lines: []string{"pass.go:5"}, Jobs: jobs, KilledFindings: true,
				Timeout: 1500 * time.Millisecond, TimeoutExplicit: true, BaselineTimeout: 30 * time.Second, BaselineTimeoutExplicit: true,
				Checkpoint: filepath.Join(t.TempDir(), "campaign.jsonl")}
			first, err := Run(t.Context(), cfg)
			if err != nil || first.TimedOut == 0 || first.SourceRuns == 0 || first.Incomplete != 0 {
				t.Fatalf("the fixture must be killed by a timeout: %+v, %v", first, err)
			}
			second, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if second.SourceRuns != 0 || second.Replays != 0 || second.Resumed != first.MutantsRun+first.Rejected {
				t.Errorf("the second run evaluated again: %+v", second)
			}
			if second.TimedOut != first.TimedOut || second.Killed != first.Killed {
				t.Errorf("resumed counts differ: first %+v, second %+v", first, second)
			}

			for name, change := range map[string]func(*Config){
				"--timeout":         func(c *Config) { c.Timeout = 1600 * time.Millisecond },
				"--timeout-recheck": func(c *Config) { c.TimeoutRecheck = "none" },
			} {
				changed := cfg
				change(&changed)
				if _, err := Run(t.Context(), changed); !errors.Is(err, checkpoint.ErrFingerprint) {
					t.Errorf("%s reused the checkpoint: %v", name, err)
				}
			}
			cfg.Timeout, cfg.CheckpointReset = 1600*time.Millisecond, true
			if again, err := Run(t.Context(), cfg); err != nil || again.SourceRuns == 0 || again.Resumed != 0 || again.TimedOut == 0 {
				t.Errorf("another --timeout must evaluate again: %+v, %v", again, err)
			}
		})
	}
}

// Without the serial recheck a timeout has no verdict, so nothing is reused.
func TestBatch2UnconfirmedTimeoutsAreNotResumed(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/unconfirmed\n\ngo 1.26.0\n")
	timeoutFixture(t, dir)
	cfg := Config{Dir: dir, Patterns: []string{"./..."}, Comparison: "boundary", Conventional: true, Jobs: 2, TimeoutRecheck: "none",
		Timeout: 1500 * time.Millisecond, Checkpoint: filepath.Join(t.TempDir(), "campaign.jsonl")}
	for run := range 2 {
		report, err := Run(t.Context(), cfg)
		if err != nil || report.Incomplete != 1 || report.TimedOut != 0 || report.Replays == 0 || report.Resumed != run {
			t.Fatalf("run %d: %+v, %v", run, report, err)
		}
	}
}

// F-10: the summary of a panicking baseline names the user's code, in text and
// in JSON.
func TestBatch2BaselineFailureNamesUserCode(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/broken\n\ngo 1.26.0\n")
	const code = "package broken\n\nfunc Big(p *int) bool { return *p >= 10 }\n"
	fixture(t, dir, "nilp/broken.go", code)
	fixture(t, dir, "nilp/broken_test.go", "package broken\n\nimport \"testing\"\n\nfunc TestNil(t *testing.T) {\n\tt.Log(\"about to fail\")\n\tBig(nil)\n}\n")
	fixture(t, dir, "wrong/broken.go", code)
	fixture(t, dir, "wrong/broken_test.go", "package broken\n\nimport \"testing\"\n\nfunc TestWrong(t *testing.T) {\n\tn := 9\n\tif !Big(&n) {\n\t\tt.Fatal(\"could not get server\")\n\t}\n}\n")
	report, err := Run(t.Context(), batch1Config(dir, 1))
	if err == nil || report.BaselineFailure == nil {
		t.Fatalf("the baseline must fail: %+v, %v", report, err)
	}
	raw, jsonErr := json.Marshal(report)
	if jsonErr != nil {
		t.Fatal(jsonErr)
	}
	var decoded struct {
		Failure struct {
			Packages []struct {
				Package      string   `json:"package"`
				PanicLines   []string `json:"panic_lines"`
				FailureLines []string `json:"failure_lines"`
			} `json:"packages"`
		} `json:"baseline_failure"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	lines := make(map[string]string)
	for _, pkg := range decoded.Failure.Packages {
		lines[pkg.Package] = strings.Join(append(pkg.PanicLines, pkg.FailureLines...), "\n")
	}
	want := map[string][]string{
		"example.org/broken/nilp":  {"panic: runtime error", "broken_test.go:6: about to fail", "nilp/broken.go:3", "nilp/broken_test.go:7"},
		"example.org/broken/wrong": {"broken_test.go:8: could not get server"},
	}
	for pkg, texts := range want {
		for _, text := range texts {
			if !strings.Contains(filepath.ToSlash(lines[pkg]), text) {
				t.Errorf("JSON of %s lacks %q:\n%s", pkg, text, lines[pkg])
			}
			if !strings.Contains(filepath.ToSlash(err.Error()), text) {
				t.Errorf("the text summary lacks %q:\n%v", text, err)
			}
		}
	}
	for _, noise := range []string{"testing.go:", "panic.go:"} {
		if strings.Contains(string(raw), noise) || strings.Contains(err.Error(), noise) {
			t.Errorf("the summary shows the standard library (%s):\n%v", noise, err)
		}
	}
	if strings.Count(err.Error(), "panic: runtime error") != 1 {
		t.Errorf("the panic is repeated:\n%v", err)
	}
}

func TestBatch2StackFrames(t *testing.T) {
	dump := func(frames ...string) string {
		return "goroutine 7 [running]:\n" + strings.Join(frames, "\n") + "\ncreated by testing.(*T).Run in goroutine 1\n\t/go/src/testing/testing.go:2260 +0x3b8\n"
	}
	const tRunner = "testing.tRunner(0x1, 0x2)\n\t/go/src/testing/testing.go:2195 +0xc4"
	for name, tc := range map[string]struct {
		pkg, dump string
		want      []string
	}{
		"goroot": {"example.org/p", dump("panic({0x1?, 0x2?})\n\t/go/src/runtime/panic.go:859 +0x120", "example.org/p.(*T).Do(...)\n\t/w/p/p.go:3", tRunner), []string{"/w/p/p.go:3"}},
		"trimpath": {"example.org/p", dump("strings.Repeat({0x1, 0x2}, 0x3)\n\tstrings/strings.go:12 +0x1", "example.org/p.Do(...)\n\texample.org/p/p.go:3", "testing.tRunner(0x1)\n\ttesting/testing.go:9 +0x1"),
			[]string{"example.org/p/p.go:3"}},
		"nested standard package": {"example.org/p", dump("encoding/json.(*decodeState).object(0x1)\n\t/go/src/encoding/json/decode.go:7 +0x1", "vendor/golang.org/x/net/idna.F(0x1)\n\t/go/src/vendor/golang.org/x/net/idna/a.go:7 +0x1"), nil},
		"module without a dot":    {"myapp/p", dump("myapp/p.Do(...)\n\tmyapp/p/p.go:3", tRunner), []string{"myapp/p/p.go:3"}},
		"test file survives a deep stack": {"example.org/p", dump("example.org/p.A()\n\t/w/p/p.go:1 +0x1", "example.org/p.B()\n\t/w/p/p.go:2 +0x1", "example.org/p.C()\n\t/w/p/p.go:3 +0x1", "example.org/p.TestA(0x1)\n\t/w/p/p_test.go:4 +0x1", tRunner),
			[]string{"/w/p/p.go:1", "/w/p/p.go:2", "/w/p/p_test.go:4"}},
		"generated main": {"example.org/p", dump("main.main()\n\t_testmain.go:46 +0x9b"), nil},
	} {
		var frames stackFrames
		for line := range strings.Lines(tc.dump) {
			if !frames.consume(tc.pkg, line) {
				t.Errorf("%s: %q was not recognized", name, line)
			}
		}
		if !slices.Equal(frames.user, tc.want) {
			t.Errorf("%s: got %q, want %q", name, frames.user, tc.want)
		}
		if message := "    p_test.go:5: ordinary (output)\n"; frames.consume(tc.pkg, message) || frames.inDump {
			t.Errorf("%s: an ordinary line was taken for a frame", name)
		}
	}
}

// F-13: a source run that confirms a probe survivor counts as a source run.
func TestBatch2SubprocessConfirmationsAreSourceRuns(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "runs")
	fixture(t, dir, "go.mod", "module example.org/confirm\n\ngo 1.26.0\n")
	fixture(t, dir, "confirm.go", "package confirm\n\nfunc Big(x int) bool { return x >= 10 }\n")
	// Only source runs of subprocess-tested packages export the overlay.
	fixture(t, dir, "confirm_test.go", fmt.Sprintf(`package confirm

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestBig(t *testing.T) {
	_ = exec.Command(os.Args[0], "-test.run=^$").Run()
	if Big(5) {
		t.Fatal("5 is not big")
	}
	if !strings.Contains(os.Getenv("GOFLAGS"), "-overlay=") {
		return
	}
	file, err := os.OpenFile(%q, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("run\n"); err != nil {
		t.Fatal(err)
	}
}
`, marker))
	cfg := batch1Config(dir, 1)
	cfg.Checkpoint = filepath.Join(t.TempDir(), "campaign.jsonl")
	report, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if actual := strings.Count(string(raw), "run\n"); actual == 0 || report.SourceRuns != actual {
		t.Errorf("source_runs = %d, but %d source runs happened", report.SourceRuns, actual)
	}
	// The package has one test binary, so each candidate has at most one replay.
	if report.Replays == 0 || report.Replays > report.MutantsRun {
		t.Errorf("%d replays for %d mutants: %+v", report.Replays, report.MutantsRun, report)
	}
	resumed, err := Run(t.Context(), cfg)
	if err != nil || resumed.SourceRuns != 0 || resumed.Replays != 0 {
		t.Errorf("resumed verdicts ran nothing: %+v, %v", resumed, err)
	}
}

// F-15: permission bits other than the executable one do not invalidate a
// checkpoint, and a mismatch names the changed files.
func TestBatch2CheckpointNamesChangedFiles(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/modes\n\ngo 1.26.0\n")
	fixture(t, dir, "modes.go", "package modes\n\nfunc Big(x int) bool { return x >= 10 }\n")
	const tests = "package modes\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) {\n\tif Big(9) || !Big(10) {\n\t\tt.Fatal(\"boundary\")\n\t}\n}\n"
	fixture(t, dir, "modes_test.go", tests)
	fixture(t, dir, "testdata/run.sh", "#!/bin/sh\n")
	cfg := batch1Config(dir, 1)
	cfg.Comparison = "boundary"
	cfg.Checkpoint = filepath.Join(t.TempDir(), "campaign.jsonl")
	chmod := func(name string, mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(filepath.Join(dir, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod("modes_test.go", 0o644)
	first, err := Run(t.Context(), cfg)
	if err != nil || first.Killed == 0 {
		t.Fatalf("first run: %+v, %v", first, err)
	}
	expectReuse := func(what string) {
		t.Helper()
		if again, err := Run(t.Context(), cfg); err != nil || again.Resumed == 0 || again.Replays != 0 {
			t.Errorf("%s: the checkpoint was not reused: %+v, %v", what, again, err)
		}
	}
	expectMismatch := func(what string, names ...string) {
		t.Helper()
		_, err := Run(t.Context(), cfg)
		if !errors.Is(err, checkpoint.ErrFingerprint) {
			t.Errorf("%s: want a mismatch, got %v", what, err)
			return
		}
		for _, name := range names {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("%s: %q is missing in %v", what, name, err)
			}
		}
		if strings.Contains(err.Error(), "modes.go") {
			t.Errorf("%s: an unchanged file is named: %v", what, err)
		}
	}
	chmod("modes_test.go", 0o600)
	expectReuse("0644 to 0600")
	if runtime.GOOS != "windows" {
		chmod("testdata/run.sh", 0o755)
		expectMismatch("executable bit", "testdata/run.sh modified")
		chmod("testdata/run.sh", 0o600)
	}
	fixture(t, dir, "modes_test.go", tests+"\n// edited\n")
	fixture(t, dir, "testdata/new.txt", "x\n")
	expectMismatch("contents", "modes_test.go modified", "testdata/new.txt added")
	fixture(t, dir, "modes_test.go", tests)
	if err := os.Remove(filepath.Join(dir, "testdata/new.txt")); err != nil {
		t.Fatal(err)
	}
	expectReuse("restored")
}

// F-16: a small audit sample covers several files, is reproducible, and is
// named in the report.
func TestBatch2AuditSpreadsOverFiles(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/spread\n\ngo 1.26.0\n")
	var tests strings.Builder
	tests.WriteString("package spread\n\nimport \"testing\"\n\nfunc TestAll(t *testing.T) {\n")
	for _, name := range []string{"A", "B", "C", "D"} {
		fixture(t, dir, strings.ToLower(name)+".go", fmt.Sprintf("package spread\n\nfunc %s(x, y int) bool { return x >= 10 && y < 3 }\n", name))
		fmt.Fprintf(&tests, "\tif %[1]s(9, 1) || !%[1]s(10, 2) {\n\t\tt.Error(\"%[1]s\")\n\t}\n", name)
	}
	tests.WriteString("}\n")
	fixture(t, dir, "spread_test.go", tests.String())
	cfg := batch1Config(dir, 2)
	cfg.Audit = 4
	var previous []string
	for range 2 {
		report, err := Run(t.Context(), cfg)
		if err != nil || report.Incomplete != 0 {
			t.Fatalf("%+v, %v", report, err)
		}
		fileOf := make(map[string]string)
		for _, f := range report.Findings {
			fileOf[f.ID] = f.File
		}
		files := make(map[string]bool)
		for _, id := range report.AuditedIDs {
			if fileOf[id] == "" {
				t.Errorf("audited ID %q is not a finding", id)
			}
			files[fileOf[id]] = true
		}
		if report.Audited != 4 || len(report.AuditedIDs) != 4 || len(files) != 4 {
			t.Errorf("audited %d: %q in files %v", report.Audited, report.AuditedIDs, files)
		}
		if previous != nil && !slices.Equal(previous, report.AuditedIDs) {
			t.Errorf("the sample changed from %q to %q", previous, report.AuditedIDs)
		}
		previous = report.AuditedIDs
	}
}

func TestBatch2AuditSampleAlternatesRules(t *testing.T) {
	var candidates []auditCandidate
	for _, file := range []string{"a.go", "b.go"} {
		for i := range 20 {
			rule := "boundary"
			if i%10 == 9 {
				rule = "negation"
			}
			candidates = append(candidates, auditCandidate{finding: Finding{ID: fmt.Sprintf("%s-%d", file, i), File: file, Rule: rule}})
		}
	}
	covered := make(map[string]int)
	sample := auditSample(candidates, 4)
	for _, c := range sample {
		covered[c.finding.File+" "+c.finding.Rule]++
	}
	if len(sample) != 4 || len(covered) != 4 {
		t.Errorf("the sample misses a file or a rule: %v", covered)
	}
	if got := auditSample(candidates, 100); len(got) != len(candidates) {
		t.Errorf("a large N must audit every candidate, got %d", len(got))
	}
}

// F-14: a timeout still waiting for its serial recheck is incomplete although
// it was evaluated.
func TestBatch2ReportOnlyWarningForInterruptedRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	writeReportOnlyJournal(t, path, []checkpointFinding{{Finding: Finding{ID: "a", File: "a.go", Line: 1, Status: "input-gap"}}}, "uncommitted", nil)
	var warn bytes.Buffer
	report, err := Run(t.Context(), Config{Dir: dir, Checkpoint: path, ReportOnly: true, Warn: &warn})
	if err != nil || !report.Interrupted || report.Incomplete == 0 || strings.Contains(warn.String(), "unevaluated") {
		t.Fatalf("%+v, %v, %s", report, err, &warn)
	}
}

// F-05: only a timeout that a run without other workers confirmed is saved,
// whether a worker or the recheck phase stores it.
func TestTimeoutCachePICT(t *testing.T) {
	status := map[string]string{"killed": "killed", "timeout": "timeout", "survived": "assertion-gap"}
	for _, row := range loadPICTTable(t, "timeout-cache.tsv", "Verdict", "Cause", "Confirmed", "Saved") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			candidate := Finding{ID: "candidate", File: "a.go", Line: 1}
			result := sourceResult{jobResult: jobResult{finding: candidate, signalKilled: row[1] == "signal"}, timedOutKilled: row[2] == "yes"}
			result.finding.Status = status[row[0]]
			if row[0] == "killed" && row[1] == "deadline" {
				result.finding.Detail = timeoutKillDetail
			}
			path := filepath.Join(t.TempDir(), "run.jsonl")
			open := func() *session {
				journal, err := checkpoint.Open[checkpointFinding](path, "same")
				if err != nil {
					t.Fatal(err)
				}
				return &session{cfg: Config{Jobs: 1}, journal: journal}
			}
			s := open()
			if row[3] == "worker" {
				s.cachedEdit(candidate, nil, nil, func() sourceResult { return result })
			} else if err := s.settle(&result, recheckJob{finding: candidate}); err != nil {
				t.Fatal(err)
			}
			if err := s.journal.Close(); err != nil {
				t.Fatal(err)
			}
			s = open()
			defer s.journal.Close()
			want := row[0] != "timeout" && row[1] != "signal" && (row[1] != "deadline" || row[2] == "yes")
			if got := s.hasCachedEdit(candidate, nil, nil); got != want {
				t.Fatalf("reusable = %t, want %t", got, want)
			}
			again := s.cachedEdit(candidate, nil, nil, func() sourceResult { return result })
			if again.resumed != want || want && (again.finding.Status != result.finding.Status || again.timedOutKilled != result.timedOutKilled) {
				t.Errorf("second run: %+v", again)
			}
		})
	}
}
