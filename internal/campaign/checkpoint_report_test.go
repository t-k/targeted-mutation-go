package campaign

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

// reportCounts are the totals --report-only must reproduce.
type reportCounts struct {
	MutantsRun, Killed, TimedOut, Survived, Unreached, Suppressed, Rejected, Incomplete, Unevaluated int
}

func countsOf(r Report) reportCounts {
	return reportCounts{r.MutantsRun, r.Killed, r.TimedOut, r.Survived, r.Unreached, r.Suppressed, r.Rejected, r.Incomplete, r.Unevaluated}
}

func expectSameReport(t *testing.T, label string, live, saved Report) {
	t.Helper()
	if countsOf(live) != countsOf(saved) {
		t.Errorf("%s: saved counts %+v, live %+v", label, countsOf(saved), countsOf(live))
	}
	want, err := json.MarshalIndent(live.Findings, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(saved.Findings, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got) {
		t.Errorf("%s: saved findings %s\nlive findings %s", label, got, want)
	}
}

func readSavedReport(t *testing.T, cfg Config) Report {
	t.Helper()
	saved, err := Run(t.Context(), Config{Dir: cfg.Dir, Checkpoint: cfg.Checkpoint, ReportOnly: true,
		KilledFindings: cfg.KilledFindings, ShowUnreached: cfg.ShowUnreached})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Evaluation != "checkpoint-report" || saved.Interrupted {
		t.Errorf("completed run reads back as %q (interrupted %t)", saved.Evaluation, saved.Interrupted)
	}
	return saved
}

// timeoutFixture has one mutant that never finishes and one killed normally.
func timeoutFixture(t *testing.T, dir string) {
	t.Helper()
	fixture(t, dir, "a/wait.go", `package a

func Done(n int) bool { return n >= 3 }

func Positive(n int) bool { return n > 0 }
`)
	fixture(t, dir, "a/wait_test.go", `package a

import (
	"testing"
	"time"
)

func TestDone(t *testing.T) {
	if !Done(3) {
		time.Sleep(time.Minute)
	}
}

func TestPositive(t *testing.T) {
	if Positive(0) || !Positive(1) {
		t.Fatal("boundary")
	}
}
`)
}

// finalFixture writes a project that completes along path with verdict.
func finalFixture(t *testing.T, path, verdict string) Config {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{Dir: dir, Patterns: []string{"./..."}, Comparison: "boundary", Conventional: true, Jobs: 1,
		Timeout: 15 * time.Second, Checkpoint: filepath.Join(t.TempDir(), "campaign.jsonl")}
	fixture(t, dir, "go.mod", "module example.org/final\n\ngo 1.26.0\n")
	const lonely = "package b\n\nfunc B(a, b int) int {\n\treturn a*b + 1\n}\n"
	switch {
	case path == "no_sites":
		fixture(t, dir, "b/b.go", lonely)
		cfg.SourceOnly = true
		cfg.Shard = untestedOnlyShard(t, cfg)
	case path == "no_tests":
		fixture(t, dir, "b/b.go", lonely+"\nfunc Late(x int) bool { return x >= 10 }\n")
		cfg.Full = true
	case verdict == "timeout_killed":
		timeoutFixture(t, dir)
		cfg.Timeout = 1500 * time.Millisecond
	default:
		fixture(t, dir, "a/a.go", `package a

func Big(x int) bool { return x >= 10 }

func Late(x int) bool { return x >= 20 }

func Noted(x int) bool { return x >= 30 } // tmt:ignore
`)
		fixture(t, dir, "a/a_test.go", `package a

import "testing"

func TestBig(t *testing.T) {
	if Big(9) || !Big(10) || Noted(1) {
		t.Fatal("boundary")
	}
}
`)
		if verdict == "untested" {
			fixture(t, dir, "b/b.go", lonely)
			cfg.Full = true
		}
	}
	return cfg
}

// untestedOnlyShard returns a shard that owns the package-level "untested"
// finding but none of the package's candidates.
func untestedOnlyShard(t *testing.T, cfg Config) string {
	t.Helper()
	cfg.Checkpoint = ""
	report, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(report.Findings, func(f Finding) bool { return f.Status == "untested" })
	if i < 0 {
		t.Fatalf("no untested finding: %+v", report.Findings)
	}
	const shards = 1009
	for index := range shards {
		shard := fmt.Sprintf("%d/%d", index, shards)
		selection, err := parseShard(shard)
		if err != nil {
			t.Fatal(err)
		}
		if (&session{shard: selection}).inShard(report.Findings[i]) {
			return shard
		}
	}
	t.Fatal("no shard owns the untested finding")
	return ""
}

func TestCheckpointFinalReportPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "checkpoint-final.tsv", "Path", "Verdict", "ShowKilled", "ShowUnreached") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			t.Parallel()
			path, verdict := row[0], row[1]
			cfg := finalFixture(t, path, verdict)
			// The live run hides everything it can; rendering decides later.
			hidden, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			wantEvaluation := map[string]string{"normal": "", "no_sites": "no-sites", "no_tests": "no-tests"}[path]
			if hidden.Evaluation != wantEvaluation {
				t.Fatalf("evaluation %q, want %q", hidden.Evaluation, wantEvaluation)
			}
			expectSameReport(t, "default flags", hidden, readSavedReport(t, cfg))

			shown := cfg
			shown.KilledFindings, shown.ShowUnreached = row[2] == "yes", row[3] == "yes"
			saved := readSavedReport(t, shown)
			live := shown
			live.Checkpoint = filepath.Join(t.TempDir(), "other.jsonl")
			visible, err := Run(t.Context(), live)
			if err != nil {
				t.Fatal(err)
			}
			expectSameReport(t, "row flags", visible, saved)

			listed := func(status string) int {
				count := 0
				for _, f := range saved.Findings {
					if f.Status == status {
						count++
					}
				}
				return count
			}
			present := map[string]bool{
				"killed": saved.Killed > 0 && saved.TimedOut == 0, "timeout_killed": saved.TimedOut > 0,
				"untested": listed("untested") == 1, "unreached": saved.Unreached > 0, "suppressed_gap": saved.Suppressed > 0,
			}[verdict]
			if !present {
				t.Errorf("fixture did not produce %s: %+v", verdict, saved)
			}
			if got := listed("killed") > 0; got != (shown.KilledFindings && saved.Killed > 0) {
				t.Errorf("killed findings listed = %t with ShowKilled=%s", got, row[2])
			}
			if got := listed("unreached") > 0; got != (shown.ShowUnreached && saved.Unreached > 0) {
				t.Errorf("unreached findings listed = %t with ShowUnreached=%s", got, row[3])
			}
		})
	}
}

// Without --since, timeout kills and untested findings used to be missing from
// --report-only. Timeout kills are confirmed serially, so a second run also
// reuses them.
func TestCheckpointReportKeepsTimeoutKillsAndUntestedFindings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/notresumable\n\ngo 1.26.0\n")
	timeoutFixture(t, dir)
	fixture(t, dir, "b/b.go", "package b\n\nfunc B(a, b int) int {\n\treturn a*b + 1\n}\n")
	cfg := Config{Dir: dir, Patterns: []string{"./..."}, Full: true, Comparison: "boundary", Conventional: true, Jobs: 2,
		Timeout: 1500 * time.Millisecond, Checkpoint: filepath.Join(t.TempDir(), "campaign.jsonl")}
	first, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	untested := slices.ContainsFunc(first.Findings, func(f Finding) bool { return f.Status == "untested" })
	if first.TimedOut == 0 || first.Killed <= first.TimedOut || !untested {
		t.Fatalf("fixture lacks a verdict: %+v", first)
	}
	expectSameReport(t, "first run", first, readSavedReport(t, cfg))

	second, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if evaluated := first.Killed + first.Survived + first.Rejected; second.TimedOut != first.TimedOut || second.Resumed != evaluated || second.Replays != 0 {
		t.Errorf("resumed %d of %d verdicts with %d timeouts and %d replays", second.Resumed, evaluated, second.TimedOut, second.Replays)
	}
	expectSameReport(t, "resumed run", second, readSavedReport(t, cfg))
}

func TestCheckpointFinalReportKeepsDuplicateIDsAndSupersedes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/duplicates\n\ngo 1.26.0\n")
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	finish := func(findings ...Finding) {
		t.Helper()
		journal, err := checkpoint.Open[checkpointFinding](path, "same")
		if err != nil {
			t.Fatal(err)
		}
		defer journal.Close()
		s := session{journal: journal, cfg: Config{Dir: dir, Checkpoint: path}}
		var report Report
		for _, f := range findings {
			s.recordFinding(&report, f, false)
		}
		if err := s.finish(&report, finishOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	finish(
		Finding{ID: "same", File: "a.go", Line: 1, Status: "input-gap"},
		Finding{ID: "same", File: "a.go", Line: 2, Status: "input-gap"},
		Finding{ID: "same", File: "a.go", Line: 3, Status: "killed"},
		Finding{File: "a.go", Line: 4, Status: "unreached"},
		Finding{File: "a.go", Line: 5, Status: "unreached"},
	)
	saved := readSavedReport(t, Config{Dir: dir, Checkpoint: path})
	if saved.Survived != 2 || saved.Killed != 1 || saved.Unreached != 2 || len(saved.Findings) != 2 || saved.Resumed != 3 {
		t.Errorf("duplicate IDs were dropped: %+v", saved)
	}
	finish()
	if saved := readSavedReport(t, Config{Dir: dir, Checkpoint: path}); saved.MutantsRun != 0 || saved.Unreached != 0 || len(saved.Findings) != 0 {
		t.Errorf("an empty run did not replace the previous one: %+v", saved)
	}
}

func TestFinishReturnsUsableReportWhenSavingFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	journal, err := checkpoint.Open[checkpointFinding](path, "closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	s := session{journal: journal, cfg: Config{Checkpoint: path}}
	var report Report
	s.recordFinding(&report, Finding{ID: "gap", Status: "input-gap"}, false)
	err = s.finish(&report, finishOptions{})
	final, ok := err.(*FinalCheckpointError)
	if !ok || final.Path != path || final.Unwrap() == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("err = %#v", err)
	}
	if report.Survived != 1 || report.SurvivorBreakdown == nil {
		t.Errorf("report was not reconciled before saving: %+v", report)
	}
}
