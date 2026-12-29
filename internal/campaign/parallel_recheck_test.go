package campaign

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

// Every parallel verdict that a collision can explain ends as the serial one,
// in the report and in the checkpoint, also when an interrupted run left it.
func TestParallelRecheckPICT(t *testing.T) {
	status := map[string]string{"killed": "killed", "survived": "assertion-gap", "unstable": "unstable", "build-error": "build-error"}
	for _, row := range loadPICTTable(t, "parallel-recheck.tsv", "Parallel", "Serial", "Collider", "Origin", "Journal", "Results", "ResumeJobs") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			parallelStatus, serialStatus := status[row[0]], status[row[1]]
			known, resumed, saved, many := row[2] == "known", row[3] == "resumed", row[4] == "yes", row[5] == "many"
			// --jobs may change between the interrupted run and the one that resumes it.
			serialResume := row[6] == "1"
			candidate := Finding{ID: "candidate", File: "a.go", Line: 1}
			verdict := func(status string) Finding {
				f := candidate
				f.Status = status
				if status == "killed" || status == "unstable" {
					f.Tests = []string{"TestShared/case"}
				}
				return f
			}
			path := filepath.Join(t.TempDir(), "run.jsonl")
			open := func(jobs int) *session {
				s := &session{cfg: Config{Jobs: jobs}, collisions: &collisionLog{}, baselineKey: "baseline"}
				if saved {
					journal, err := checkpoint.Open[checkpointFinding](path, "same")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { journal.Close() })
					s.journal = journal
				}
				return s
			}
			evaluate := func(s *session) sourceResult {
				return s.cachedEdit(candidate, nil, nil, func() sourceResult {
					status := parallelStatus
					if s.cfg.Jobs == 1 {
						status = serialStatus
					}
					return sourceResult{jobResult: jobResult{finding: verdict(status), failedPkg: "example.org/p", runs: 1}}
				})
			}
			s := open(4)
			result := evaluate(s)
			if resumed {
				// The first process stopped before its recheck phase.
				if err := s.journal.Close(); err != nil {
					t.Fatal(err)
				}
				if serialResume {
					s = open(1)
					if s.hasCachedEdit(candidate, nil, nil) {
						t.Error("the estimate of a serial run leaves out a kill it has to evaluate")
					}
				} else {
					s = open(4)
				}
				if result = evaluate(s); result.resumed == serialResume || result.provisional == serialResume {
					t.Fatalf("a parallel kill must be resumed as provisional, or evaluated again with --jobs 1: %+v", result)
				}
			}
			var warn bytes.Buffer
			s.cfg.Warn = &warn
			if known {
				s.collisions.suspect([]string{"TestShared"})
			}
			results := []sourceResult{result}
			if many {
				results = append(results, sourceResult{jobResult: jobResult{finding: Finding{ID: "other", Status: "input-gap"}}})
			}
			confirms, reruns := 0, 0
			serially := func(count *int) func(*session) sourceResult {
				return func(s *session) sourceResult {
					*count++
					if s.cfg.Jobs != 1 {
						t.Errorf("recheck ran with --jobs %d", s.cfg.Jobs)
					}
					return sourceResult{jobResult: jobResult{finding: verdict(serialStatus), runs: 1}}
				}
			}
			if err := s.recheckParallelResults(t.Context(), time.Second, results, func(int) recheckJob {
				return recheckJob{finding: candidate, control: passingControl, confirm: serially(&confirms), rerun: serially(&reruns)}
			}); err != nil {
				t.Fatal(err)
			}
			s.collisions.warn(&warn, 4)

			// A single fresh result had no other worker to collide with.
			rechecked := (many || resumed) && !serialResume
			want := parallelStatus
			wantConfirms, wantReruns := 0, 0
			if rechecked {
				want, wantReruns = serialStatus, 1
				if parallelStatus == "killed" && !known {
					wantConfirms = 1
					if serialStatus == "killed" {
						wantReruns = 0
					}
				}
			}
			if serialResume {
				want = serialStatus
			}
			if got := results[0].finding.Status; got != want {
				t.Errorf("verdict %s, want %s", got, want)
			}
			if confirms != wantConfirms || reruns != wantReruns {
				t.Errorf("%d confirmations and %d reruns, want %d and %d", confirms, reruns, wantConfirms, wantReruns)
			}
			changed := rechecked && serialStatus != "unstable" && serialStatus != parallelStatus
			if got := strings.Count(warn.String(), "changed when rerun serially"); (got == 1) != changed || got > 1 {
				t.Errorf("changed = %t, warnings: %q", changed, warn.String())
			}
			if changed && parallelStatus != "build-error" && serialStatus != "killed" && !strings.Contains(warn.String(), "TestShared") {
				t.Errorf("the warning does not name the test: %q", warn.String())
			}
			if !saved {
				return
			}
			if err := s.journal.Close(); err != nil {
				t.Fatal(err)
			}
			s = open(4)
			entry, _, ok := s.lookupCachedEdit(candidate, s.cachedEditKey(candidate, nil, nil))
			switch {
			case checkpointVerdict(want):
				if !ok || entry.Status != want || entry.ParallelKill {
					t.Errorf("checkpoint has %t %s (provisional %t), want a settled %s", ok, entry.Status, entry.ParallelKill, want)
				}
			case parallelStatus == "killed":
				if !ok || !entry.ParallelKill {
					t.Errorf("an unconfirmed kill must stay provisional, got %t %+v", ok, entry)
				}
			case ok:
				t.Errorf("an inconclusive verdict was saved: %+v", entry)
			}
		})
	}
}

// Kills beyond the time budget are not taken on trust: their tests run together
// on the code without a mutant, and a test that fails there is a collider.
func TestParallelRecheckFindsCollidersBeyondBudget(t *testing.T) {
	skipSlowInShort(t)
	for _, collides := range []bool{true, false} {
		t.Run(map[bool]string{true: "fixed path", false: "own path"}[collides], func(t *testing.T) {
			t.Parallel()
			const pkg = "example.org/crowd"
			dir := t.TempDir()
			path := `"shared.lock"`
			if !collides {
				path = `t.TempDir() + "/own.lock"`
			}
			fixture(t, dir, "go.mod", "module "+pkg+"\n\ngo 1.26.0\n")
			fixture(t, dir, "crowd.go", "package crowd\n")
			fixture(t, dir, "crowd_test.go", `package crowd

import (
	"os"
	"testing"
	"time"
)

func TestLocks(t *testing.T) {
	path := `+path+`
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	time.Sleep(2 * time.Second)
	os.Remove(path)
}

func TestNotSelected(t *testing.T) { t.Fatal("only the tests in question may run") }
`)
			env, err := environment(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			var warn bytes.Buffer
			s := &session{cfg: Config{Dir: dir, Jobs: 2, Timeout: 20 * time.Second, BuildTimeout: 2 * time.Minute, Warn: &warn}, env: env, scratch: t.TempDir(),
				testPackages: []target.Package{{Path: pkg, Dir: dir}}, collisions: &collisionLog{}, killGraceStats: &killGraceCounter{}}
			var results []sourceResult
			// TestLocks also makes a real kill, which is the one confirmed.
			for _, test := range []string{"TestLocks", "TestB", "TestLocks"} {
				results = append(results, sourceResult{jobResult: jobResult{finding: Finding{ID: test, Status: "killed", Tests: []string{test}}, failedPkg: pkg}})
			}
			var confirmed, rerun []int
			err = s.recheckParallelResults(t.Context(), 0, results, func(i int) recheckJob {
				return recheckJob{
					control: passingControl, confirm: func(*session) sourceResult {
						confirmed = append(confirmed, i)
						time.Sleep(minConfirmBudget) // the first one uses the budget up
						return sourceResult{jobResult: jobResult{finding: results[i].finding}}
					},
					rerun: func(*session) sourceResult {
						rerun = append(rerun, i)
						return sourceResult{jobResult: jobResult{finding: Finding{ID: results[i].finding.ID, Status: "assertion-gap"}}}
					},
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(confirmed, []int{0, 1}) {
				t.Errorf("confirmed %v, want the first --jobs tests despite the budget", confirmed)
			}
			var wantRerun []int
			want := "killed"
			if collides {
				wantRerun, want = []int{2}, "assertion-gap"
			}
			if !slices.Equal(rerun, wantRerun) || results[2].finding.Status != want {
				t.Errorf("reran %v and ended with %s, want %v and %s", rerun, results[2].finding.Status, wantRerun, want)
			}
			if strings.Contains(warn.String(), "not confirmed serially") {
				t.Errorf("every test was checked, yet: %s", &warn)
			}
		})
	}
}

// A collider that hides a real kill by another test keeps the verdict of that
// mutant, but still casts doubt on the later kills it made alone.
func TestParallelRecheckLearnsFromUnchangedVerdicts(t *testing.T) {
	// A narrowed run that passes is unstable if other tests are missing from it.
	for _, passed := range []string{"assertion-gap", "unstable"} {
		t.Run(passed, func(t *testing.T) { learnsFromUnchangedVerdict(t, passed) })
	}
}

func learnsFromUnchangedVerdict(t *testing.T, passed string) {
	var warn bytes.Buffer
	s := &session{cfg: Config{Jobs: 2, Warn: &warn}, collisions: &collisionLog{}}
	serial := []Finding{
		{ID: "real", Status: "killed", Tests: []string{"TestBounds"}},
		{ID: "false", Status: "assertion-gap"},
	}
	var results []sourceResult
	for _, f := range serial {
		results = append(results, sourceResult{jobResult: jobResult{finding: Finding{ID: f.ID, Status: "killed", Tests: []string{"TestShared"}}, failedPkg: "p"}})
	}
	if err := s.recheckParallelResults(t.Context(), 0, results, func(i int) recheckJob {
		return recheckJob{
			control: passingControl, confirm: func(*session) sourceResult {
				time.Sleep(minConfirmBudget)
				return sourceResult{jobResult: jobResult{finding: Finding{Status: passed}}} // TestShared alone passes
			},
			rerun: func(*session) sourceResult { return sourceResult{jobResult: jobResult{finding: serial[i]}} },
		}
	}); err != nil {
		t.Fatal(err)
	}
	s.collisions.warn(&warn, 2)
	if results[0].finding.Status != "killed" || results[1].finding.Status != "assertion-gap" {
		t.Fatalf("verdicts %s and %s, want killed and assertion-gap", results[0].finding.Status, results[1].finding.Status)
	}
	if !strings.Contains(warn.String(), "1 verdict(s)") || !strings.Contains(warn.String(), "TestShared") {
		t.Errorf("unexpected warning %q", &warn)
	}
}

func TestParallelRecheckReportsUncheckedTests(t *testing.T) {
	var warn bytes.Buffer
	s := &session{cfg: Config{Jobs: 2, Warn: &warn}, collisions: &collisionLog{}}
	var results []sourceResult
	for _, test := range []string{"TestA", "TestB", "TestUnknownPackage"} {
		results = append(results, sourceResult{jobResult: jobResult{finding: Finding{ID: test, Status: "killed", Tests: []string{test}}, failedPkg: "example.org/missing"}})
	}
	if err := s.recheckParallelResults(t.Context(), 0, results, func(i int) recheckJob {
		return recheckJob{control: passingControl, confirm: func(*session) sourceResult {
			time.Sleep(minConfirmBudget)
			return sourceResult{jobResult: jobResult{finding: results[i].finding}}
		}}
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warn.String(), "1 test(s)") || !strings.Contains(warn.String(), "--jobs 1") {
		t.Errorf("expected a note about the unchecked test, got %q", &warn)
	}
}

// A kill beyond the budget gets a settled checkpoint record only if the
// collision check could run its tests. Otherwise a later run would reuse it
// without any confirmation.
func TestParallelRecheckSettlesOnlyCheckedKills(t *testing.T) {
	skipSlowInShort(t)
	const pkg = "example.org/doubt"
	for name, tc := range map[string]struct {
		tests   string // body of the test file of pkg
		failed  []string
		failure string // package of the kill, pkg by default
		testRun string
		settled bool
	}{
		"clean":           {tests: "func TestX(t *testing.T) {}", failed: []string{"TestX/case"}, settled: true},
		"clean init":      {tests: "func TestX(t *testing.T) {}", settled: true},
		"timeout":         {tests: "func TestX(t *testing.T) { select {} }\n\nfunc init() { go func() { for { time.Sleep(time.Hour) } }() }", failed: []string{"TestX"}},
		"TestMain exits":  {tests: "func TestX(t *testing.T) {}\n\nfunc TestMain(m *testing.M) { time.Sleep(0); os.Exit(3) }", failed: []string{"TestX"}},
		"init crash":      {tests: "func TestX(t *testing.T) {}\n\nfunc init() { panic(\"port in use\") }"},
		"crash before it": {tests: "func TestA(t *testing.T) { panic(\"port in use\") }\n\nfunc TestX(t *testing.T) {}", failed: []string{"TestA", "TestX"}},
		"not run":         {tests: "func TestOther(t *testing.T) {}", failed: []string{"TestX"}},
		"build failure":   {tests: "func TestX(t *testing.T) { undefined() }", failed: []string{"TestX"}},
		"subtest filter":  {tests: "func TestX(t *testing.T) {}", failed: []string{"TestX/case"}, testRun: "TestX/case"},
		"unknown package": {tests: "func TestX(t *testing.T) {}", failed: []string{"TestX"}, failure: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module "+pkg+"\n\ngo 1.26.0\n")
			fixture(t, dir, "doubt.go", "package doubt\n")
			fixture(t, dir, "doubt_test.go", "package doubt\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _, _ = os.Args, time.Now\n\n"+tc.tests+"\n")
			env, err := environment(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			journal, err := checkpoint.Open[checkpointFinding](filepath.Join(t.TempDir(), "run.jsonl"), "same")
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			var warn bytes.Buffer
			s := &session{cfg: Config{Dir: dir, Jobs: 2, TestRun: tc.testRun, Timeout: 3 * time.Second, BuildTimeout: 2 * time.Minute, Warn: &warn}, env: env, scratch: t.TempDir(), journal: journal,
				testPackages: []target.Package{{Path: pkg, Dir: dir}}, collisions: &collisionLog{}, killGraceStats: &killGraceCounter{}}
			failedPkg := pkg
			if tc.failure != "" {
				failedPkg = ""
			}
			// The first two kills use the budget up, which leaves the last one.
			var candidates []Finding
			var results []sourceResult
			for _, kill := range []struct {
				id    string
				tests []string
			}{{"first", []string{"TestFirst"}}, {"second", []string{"TestSecond"}}, {"last", tc.failed}} {
				candidate := Finding{ID: kill.id, File: "doubt.go", Line: 1}
				candidates = append(candidates, candidate)
				results = append(results, s.cachedEdit(candidate, nil, nil, func() sourceResult {
					killed := candidate
					killed.Status, killed.Tests = "killed", kill.tests
					return sourceResult{jobResult: jobResult{finding: killed, failedPkg: failedPkg}}
				}))
			}
			if err := s.recheckParallelResults(t.Context(), 0, results, func(i int) recheckJob {
				confirm := func(*session) sourceResult {
					time.Sleep(minConfirmBudget)
					return sourceResult{jobResult: jobResult{finding: results[i].finding}}
				}
				return recheckJob{finding: candidates[i], control: passingControl, confirm: confirm, rerun: confirm}
			}); err != nil {
				t.Fatal(err)
			}
			for i, candidate := range candidates {
				if results[i].finding.Status != "killed" {
					t.Errorf("%s ended as %s", candidate.ID, results[i].finding.Status)
				}
				want := i < 2 || tc.settled
				entry, _, ok := s.lookupCachedEdit(candidate, s.cachedEditKey(candidate, nil, nil))
				if !ok || entry.ParallelKill == want {
					t.Errorf("%s: found %t, provisional %t, want settled %t", candidate.ID, ok, entry.ParallelKill, want)
				}
			}
			if noted := strings.Contains(warn.String(), "1 test(s)"); noted == tc.settled {
				t.Errorf("settled = %t, but the note is %q", tc.settled, &warn)
			}
			// A serial run must not reuse what nobody confirmed.
			serial := s.serialSession()
			if got := serial.hasCachedEdit(candidates[2], nil, nil); got != tc.settled {
				t.Errorf("--jobs 1 reuses the kill: %t, want %t", got, tc.settled)
			}
		})
	}
}

func TestBatchTestNamesFitsOnACommandLine(t *testing.T) {
	var names []string
	for i := range 2000 {
		names = append(names, fmt.Sprintf("TestWithAQuiteLongName_%04d", i))
	}
	batches := batchTestNames(names)
	if len(batches) < 2 || !slices.Equal(slices.Concat(batches...), names) {
		t.Fatalf("%d batches do not cover every name once", len(batches))
	}
	for i, batch := range batches {
		if size := len(exactTestsPattern(batch)); size > maxBatchPatternBytes {
			t.Errorf("pattern %d has %d bytes", i, size)
		}
		if i > 0 && len(exactTestsPattern(append(slices.Clone(batches[i-1]), batch[0]))) <= maxBatchPatternBytes {
			t.Errorf("batch %d ends early", i-1)
		}
	}
	long := strings.Repeat("T", maxBatchPatternBytes)
	if got := batchTestNames([]string{"TestA", long, "TestB"}); len(got) != 3 {
		t.Errorf("an oversized name must run alone, got %d batches", len(got))
	}
	if got := batchTestNames([]string{""}); len(got) != 1 {
		t.Errorf("a crash before any test needs one run, got %d", len(got))
	}
}

func TestParallelRecheckLeavesOtherResultsAlone(t *testing.T) {
	kill := Finding{ID: "x", Status: "killed", Tests: []string{"TestA"}}
	for name, tc := range map[string]struct {
		jobs   int
		result sourceResult
	}{
		"--jobs 1":       {1, sourceResult{jobResult: jobResult{finding: kill}}},
		"timeout kill":   {4, sourceResult{jobResult: jobResult{finding: kill}, timedOutKilled: true}},
		"settled kill":   {4, sourceResult{jobResult: jobResult{finding: kill}, resumed: true}},
		"not dispatched": {4, sourceResult{}},
	} {
		s := &session{cfg: Config{Jobs: tc.jobs}, collisions: &collisionLog{}}
		s.collisions.suspect([]string{"TestA"})
		other := sourceResult{jobResult: jobResult{finding: Finding{Status: "input-gap"}}}
		if err := s.recheckParallelResults(t.Context(), 0, []sourceResult{tc.result, other, other}, func(int) recheckJob {
			t.Errorf("%s: rechecked", name)
			return recheckJob{rerun: func(*session) sourceResult { return tc.result }}
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestParallelRecheckStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	s := &session{cfg: Config{Jobs: 2}, collisions: &collisionLog{}}
	flaky := sourceResult{jobResult: jobResult{finding: Finding{ID: "x", Status: "unstable"}}}
	results := []sourceResult{flaky, flaky}
	reruns := 0
	if err := s.recheckParallelResults(ctx, 0, results, func(int) recheckJob {
		return recheckJob{rerun: func(*session) sourceResult {
			reruns++
			cancel()
			return sourceResult{jobResult: jobResult{finding: Finding{ID: "x", Status: "error"}}}
		}}
	}); err != nil || reruns != 1 || results[0].finding.Status != "unstable" {
		t.Fatalf("cancelled recheck: %d reruns, %+v, %v", reruns, results[0].finding, err)
	}
}

func TestKillConfirmationOrderSamplesEachTestFirst(t *testing.T) {
	kill := func(pkg string, tests ...string) sourceResult {
		return sourceResult{jobResult: jobResult{finding: Finding{Tests: tests}, failedPkg: pkg}}
	}
	results := []sourceResult{kill("p", "TestA/x"), kill("p", "TestA/y"), kill("p", "TestB"), kill("q", "TestA"), kill("p", "TestA")}
	got := killConfirmationOrder(results, []int{0, 1, 2, 3, 4})
	if want := []rankedKill{{0, 0}, {2, 0}, {3, 0}, {1, 1}, {4, 2}}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func TestDropSettledParallelKills(t *testing.T) {
	entry := func(id, status string, provisional bool) checkpointFinding {
		return checkpointFinding{Finding: Finding{ID: id, Status: status}, ParallelKill: provisional}
	}
	got := dropSettledParallelKills([]checkpointFinding{entry("a", "killed", true), entry("a", "assertion-gap", false), entry("b", "killed", true), entry("c", "killed", false)})
	var kept []string
	for _, e := range got {
		kept = append(kept, e.ID+"="+e.Status)
	}
	if want := []string{"a=assertion-gap", "b=killed", "c=killed"}; !slices.Equal(kept, want) {
		t.Fatalf("kept %v, want %v", kept, want)
	}
}

func TestParallelRecheckCount(t *testing.T) {
	for _, tc := range []struct{ jobs, groups, want int }{{2, 1, 8}, {2, 12, 12}, {2, 20, 20}, {10, 1, 10}, {10, 24, 24}} {
		s := &session{cfg: Config{Jobs: tc.jobs}, collisions: &collisionLog{}}
		results := make([]sourceResult, 48)
		for i := range results {
			results[i].finding = Finding{Status: "killed", Tests: []string{fmt.Sprintf("Test%d", i/2%tc.groups)}}
			results[i].provisional = true
		}
		count := 0
		err := s.recheckParallelResults(t.Context(), time.Hour, results, func(i int) recheckJob {
			return recheckJob{control: passingControl, confirm: func(*session) sourceResult {
				count++
				return results[i]
			}}
		})
		if err != nil || count != tc.want {
			t.Errorf("%+v: confirmed %d, err %v", tc, count, err)
		}
		for i, r := range results {
			if r.serial == r.provisional || (i%2 == 0 && i/2 < min(tc.groups, tc.want) && !r.serial) {
				t.Fatalf("%+v: unexpected settlement at %d", tc, i)
			}
		}
	}
}

func TestParallelRecheckExplainedPrefix(t *testing.T) {
	for _, filter := range []string{"", "TestOther/sub"} {
		s := &session{cfg: Config{Jobs: 2, TestRun: filter}, collisions: &collisionLog{}}
		results := make([]sourceResult, 30)
		for i := range results {
			name := "TestOther"
			if i < 20 {
				name = fmt.Sprintf("TestKnown%d", i)
				s.collisions.suspect([]string{name})
			}
			results[i].finding = Finding{Status: "killed", Tests: []string{name}}
		}
		err := s.recheckParallelResults(t.Context(), time.Hour, results, func(i int) recheckJob {
			return recheckJob{rerun: func(*session) sourceResult { return results[i] }}
		})
		if err != nil {
			t.Fatal(err)
		}
		for i, r := range results {
			if r.serial != (i < 28 || filter != "") {
				t.Errorf("filter %q index %d serial %v", filter, i, r.serial)
			}
		}
	}
}

func TestIsolationPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "perf-isolation.tsv", "Verdict", "Proof", "Collision", "Crash", "Subprocess") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			c := &collisionLog{isolatedPkgs: map[string]bool{"a": true, "b": row[1] == "all"}}
			s := &session{cfg: Config{Jobs: 2, TimeoutRecheck: TimeoutRecheckSerial}, collisions: c, subprocessTestedPkgs: map[string]bool{"b": row[4] == "yes"}}
			pkgs := []string{"a", "b"}
			if row[1] == "nil" {
				c.isolatedPkgs = nil
			}
			if row[1] == "empty" {
				pkgs = nil
			}
			if row[2] == "suspect" {
				c.suspect([]string{"TestOther"})
			}
			if row[2] == "changed" {
				c.add(nil, false)
			}
			r := sourceResult{jobResult: jobResult{finding: Finding{Status: row[0], Packages: pkgs, Tests: []string{"TestX"}}}}
			r.provisional = row[0] == "killed"
			if row[3] == "attributed" {
				r.culprits = []string{"TestX"}
			}
			r.unattributed = row[3] == "unknown"
			results := []sourceResult{r, {jobResult: jobResult{finding: Finding{Status: "assertion-gap"}}}}
			calls := 0
			err := s.recheckParallelResults(t.Context(), 0, results, func(int) recheckJob { return recheckJob{rerun: func(*session) sourceResult { calls++; return r }} })
			skip := strings.Join(row, "/") == "killed/all/none/none/no"
			if err != nil || results[0].provisional || (calls == 0) != (skip || row[0] == "timeout") || (s.countTimeoutRechecks(results) == 1) != (row[0] == "timeout") {
				t.Fatalf("calls=%d result=%+v err=%v", calls, results[0], err)
			}
		})
	}
}

func TestIsolationLateCollision(t *testing.T) {
	s := &session{cfg: Config{Jobs: 2}, collisions: &collisionLog{isolatedPkgs: map[string]bool{"pure": true}}}
	results := make([]sourceResult, 2)
	for i, pkg := range []string{"pure", "other"} {
		results[i].finding = Finding{Status: "killed", Packages: []string{pkg}, Tests: []string{"Test" + pkg}}
		results[i].provisional = true
	}
	var order []int
	err := s.recheckParallelResults(t.Context(), 0, results, func(i int) recheckJob {
		return recheckJob{rerun: func(*session) sourceResult {
			order = append(order, i)
			return sourceResult{jobResult: jobResult{finding: Finding{Status: "assertion-gap"}}}
		}}
	})
	if err != nil || !slices.Equal(order, []int{1, 0}) {
		t.Fatalf("order=%v err=%v", order, err)
	}
}

func TestLateCollisionBudget(t *testing.T) {
	s := session{cfg: Config{Jobs: 3, RerunLimit: 10 * time.Millisecond}, collisions: &collisionLog{isolatedPkgs: map[string]bool{"p": true}}}
	rs := make([]sourceResult, 3)
	for i, p := range []string{"p", "p", "other"} {
		rs[i].finding = Finding{Status: "killed", Packages: []string{p}, Tests: []string{"TestA"}}
	}
	calls := 0
	err := s.recheckParallelResults(t.Context(), 0, rs, func(int) recheckJob {
		return recheckJob{rerun: func(*session) sourceResult {
			calls++
			time.Sleep(20 * time.Millisecond)
			var r sourceResult
			r.finding.Status = "source-survivor"
			return r
		}}
	})
	if err != nil || calls != 2 || rs[1].finding.Status != "unstable" {
		t.Fatalf("calls=%d status=%s err=%v", calls, rs[1].finding.Status, err)
	}
}

func TestParallelSignalRecheck(t *testing.T) {
	for _, status := range []string{"killed", "error"} {
		s := session{cfg: Config{Jobs: 2}, collisions: &collisionLog{}}
		rs := make([]sourceResult, 2)
		rs[0].finding.Status = "error"
		rs[0].signalKilled = true
		rs[1].finding.Status = "error"
		calls := 0
		err := s.recheckParallelResults(t.Context(), 0, rs, func(i int) recheckJob {
			return recheckJob{rerun: func(serial *session) sourceResult {
				calls++
				if i != 0 || serial.cfg.Jobs != 1 {
					t.Fatalf("index=%d jobs=%d", i, serial.cfg.Jobs)
				}
				var r sourceResult
				r.finding.Status = status
				r.signalKilled = status == "error"
				return r
			}}
		})
		if err != nil || calls != 1 || rs[0].finding.Status != status || !rs[0].serial {
			t.Fatalf("err=%v calls=%d status=%s", err, calls, rs[0].finding.Status)
		}
	}
}

func TestRealSignalRecheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX signals")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "killed")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nkill -KILL $$\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s := session{cfg: Config{Jobs: 2, Timeout: time.Second}, scratch: dir, collisions: &collisionLog{}}
	run := func(worker *session, i int) sourceResult {
		if i == 0 {
			r := runCommand(t.Context(), time.Second, dir, nil, path)
			return sourceResult{jobResult: worker.sourceVerdict(jobResult{}, sourceJob{}, commandResult{}, r, nil, time.Second)}
		}
		return sourceResult{jobResult: worker.executeReplay(t.Context(), probeJob{consumers: []*consumer{{pkg: "p", dir: dir, binary: path}}}, "mutation", nil)}
	}
	rs := parallel(t.Context(), 2, 2, func(i int) sourceResult { return run(&s, i) })
	calls := 0
	err := s.recheckParallelResults(t.Context(), 0, rs, func(i int) recheckJob {
		return recheckJob{rerun: func(serial *session) sourceResult {
			calls++
			if serial.cfg.Jobs != 1 {
				t.Fatal(serial.cfg.Jobs)
			}
			return run(serial, i)
		}}
	})
	for i, r := range rs {
		if err != nil || calls != 2 || !r.serial || r.finding.Status != "error" || !r.signalKilled || cacheableResult(r.jobResult, true) {
			t.Errorf("index=%d err=%v calls=%d result=%+v", i, err, calls, r)
		}
	}
}

// Synthetic recheck jobs model a selection that passes without a mutant.
func passingControl(string, []string, time.Duration) (time.Duration, bool) { return 0, true }
