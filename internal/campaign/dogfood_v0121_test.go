package campaign

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

const crashFixture = `package crash

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func mode(name string) bool {
	data, err := os.ReadFile("mode.txt")
	return err == nil && strings.Contains(string(data), name)
}

var busy, crashNow = make(chan bool), make(chan bool)

func TestMain(m *testing.M) {
	flag.Set("test.parallel", map[bool]string{true: "2", false: "1"}[mode("others")])
	os.Exit(m.Run())
}

func wait(t *testing.T) {
	if mode("many") {
		t.Parallel()
	}
}

// TestLaunch leaves a goroutine behind that crashes while TestCrash runs.
func TestLaunch(t *testing.T) {
	if !mode("waiting") && !mode("finished") {
		return
	}
	if mode("goroutine") {
		go func() { <-crashNow; panic("port in use") }()
	} else {
		StartLater(crashNow)
	}
	if mode("waiting") {
		t.Parallel()
	}
}

func TestWaitA(t *testing.T) { wait(t) }
func TestWaitB(t *testing.T) { wait(t) }
func TestWaitC(t *testing.T) { wait(t) }

func TestBusy(t *testing.T) {
	if mode("others") {
		t.Parallel()
		close(busy)
		select {}
	}
}

func TestCrash(t *testing.T) {
	if mode("parallel") {
		t.Parallel()
	}
	if mode("others") {
		<-busy
	}
	crash := func(t *testing.T) {
		switch {
		case mode("waiting"), mode("finished"):
			close(crashNow)
			time.Sleep(time.Minute)
		case mode("goroutine"):
			go func() { panic(fmt.Sprint("port in use")) }()
			time.Sleep(time.Minute)
		case mode("library"):
			Start()
			time.Sleep(time.Minute)
		}
		panic("port in use")
	}
	if mode("subtest") {
		t.Run("sub", crash)
	} else {
		crash(t)
	}
}
`

// A crash is blamed on the test that caused it, or on none, but never on the
// tests that ran or waited next to it. Only a goroutine that a finished test left
// behind, and whose stack names no test, can not be told from the one test that
// is still running.
func TestCrashCulpritPICT(t *testing.T) {
	skipSlowInShort(t)
	const pkg = "example.org/crash"
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module "+pkg+"\n\ngo 1.26.0\n")
	fixture(t, dir, "crash.go", "package crash\n\nfunc Start() { go listen(nil) }\n\nfunc StartLater(now chan bool) { go listen(now) }\n\nfunc listen(now chan bool) {\n\tif now != nil {\n\t\t<-now\n\t}\n\tpanic(\"port in use\")\n}\n")
	fixture(t, dir, "crash_test.go", crashFixture)
	env, err := environment(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &session{cfg: Config{Dir: dir, Jobs: 1, Timeout: 20 * time.Second, BuildTimeout: 2 * time.Minute}, env: env, scratch: t.TempDir(), killGraceStats: &killGraceCounter{}}
	bin := &consumer{pkg: pkg, dir: dir, binary: filepath.Join(s.scratch, "crash.test"+exeSuffix())}
	if ok, err := s.buildTestOptional(t.Context(), "", bin, 1, true); err != nil || !ok {
		t.Fatalf("build: %t, %v", ok, err)
	}
	for _, row := range loadPICTTable(t, "crash-culprit.tsv", "Output", "Panic", "Crasher", "Body", "Waiting", "Running", "Launcher") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			output, cause, others, launcher := row[0], row[1], row[5] == "others", row[6]
			fixture(t, dir, "mode.txt", strings.Join(row[1:], " "))
			var run commandResult
			if output == "direct" {
				run = s.runBinaryOptions(t.Context(), bin, "", "", "", false)
			} else {
				run = s.goTest(t.Context(), "", ".")
			}
			if run.kind != "failed" || run.crashed != (cause != "test") {
				t.Fatalf("%s, crashed %t: %s", run.kind, run.crashed, run.detail)
			}
			var result jobResult
			result.blame(run, singleFailedPackage(run))
			result.finding.Tests = run.failed
			unfinished := topLevelTests(run.failed)
			want, accused := []string{"TestCrash"}, []string{"TestCrash"}
			switch {
			case cause == "library" && len(unfinished) > 1:
				want, accused = nil, unfinished
			case cause == "goroutine" && launcher == "waiting":
				want, accused = []string{"TestLaunch"}, []string{"TestLaunch"}
			case cause == "goroutine" && launcher == "finished":
				want, accused = nil, topLevelTests(append(slices.Clone(unfinished), "TestLaunch"))
			}
			if cause != "test" && (others || launcher == "waiting") && len(unfinished) < 2 {
				t.Errorf("the fixture left only %v unfinished", unfinished)
			}
			if got := result.colliders(); !slices.Equal(got, want) {
				t.Errorf("blamed %v, want %v; unfinished tests: %v", got, want, run.failed)
			}
			if got := result.accused(); !slices.Equal(got, accused) {
				t.Errorf("the kill rests on %v, want %v", got, accused)
			}
			if result.unattributed != (want == nil) || !slices.Contains(topLevelTests(run.failed), "TestCrash") {
				t.Errorf("unattributed %t with %v", result.unattributed, run.failed)
			}
			if output == "json" && result.failedPkg != pkg {
				t.Errorf("the crash is in %s, got %q", pkg, result.failedPkg)
			}
			if row[4] == "many" && cause == "library" && !others && row[2] == "serial" && len(unfinished) != 4 {
				t.Errorf("the fixture has no waiting tests: %v", run.failed)
			}
		})
	}
}

// Fatal errors print every goroutine, and only the first one crashed.
func TestCrashStackReadsOnlyTheCrashedGoroutine(t *testing.T) {
	for frame, want := range map[string][]string{
		"example.org/p.listen()":                               nil,
		"example.org/p.TestB.func1(0x1)":                       {"TestB"},
		"created by example.org/a%2eb.TestB in goroutine 7":    {"TestB"},
		"example.org/p.(*suite).TestB(0x1)":                    nil,
		"example.org/p.TestNeverStarted()":                     nil,
		"example.org/p.helper(...) // example.org/p.TestB.go:": nil,
	} {
		o := &commandOutput{direct: true}
		for _, line := range []string{"\x16=== RUN   TestA", "\x16=== RUN   TestB", "fatal error: concurrent map writes", "goroutine 9 [running]:", frame, "goroutine 8 [chan receive]:", "example.org/p.TestA(0x1)"} {
			o.recordBinary(line)
		}
		if got, leaked := o.crashCulprits(); !slices.Equal(got, want) || leaked != nil {
			t.Errorf("%s: blamed %v (leaked %v), want %v", frame, got, leaked, want)
		}
	}
}

// Without a test on the stack, only a test that is alone can have crashed. A test
// that waits in t.Parallel may have started the goroutine, and one that is over
// is never blamed, but the kill rests on it as well.
func TestCrashIsTracedOnlyToUnfinishedTests(t *testing.T) {
	const run, pause, pass = "\x16=== RUN   ", "\x16=== PAUSE ", "\x16--- PASS: "
	for name, tc := range map[string]struct {
		lines          []string
		frame          string
		want, leaked   []string
		accused, known []string
	}{
		"alone":            {lines: []string{run + "TestA", pass + "TestA (0.00s)", run + "TestB"}, frame: "p.listen()", want: []string{"TestB"}, accused: []string{"TestB"}, known: []string{"TestB"}},
		"next to a waiter": {lines: []string{run + "TestA", pause + "TestA", run + "TestB"}, frame: "p.listen()", accused: []string{"TestA", "TestB"}},
		"named waiter":     {lines: []string{run + "TestA", pause + "TestA", run + "TestB"}, frame: "p.TestA.func1()", want: []string{"TestA"}, accused: []string{"TestA"}, known: []string{"TestA"}},
		"named, finished":  {lines: []string{run + "TestA", pass + "TestA (0.00s)", run + "TestB"}, frame: "p.TestA.func1()", leaked: []string{"TestA"}, accused: []string{"TestA", "TestB"}},
		"all finished":     {lines: []string{run + "TestA", pass + "TestA (0.00s)"}, frame: "p.TestA.func1()", leaked: []string{"TestA"}, accused: []string{"TestA"}},
		"named, no test":   {lines: []string{run + "TestB"}, frame: "p.TestHelper()", accused: []string{"TestB"}},
	} {
		o := &commandOutput{direct: true}
		for _, line := range append(tc.lines, "panic: port in use", "goroutine 9 [running]:", tc.frame) {
			o.recordBinary(line)
		}
		culprits, leaked := o.crashCulprits()
		if !slices.Equal(culprits, tc.want) || !slices.Equal(leaked, tc.leaked) {
			t.Errorf("%s: blamed %v, leaked %v, want %v and %v", name, culprits, leaked, tc.want, tc.leaked)
		}
		var result jobResult
		result.blame(commandResult{crashed: true, culprits: culprits, leaked: leaked}, "p")
		result.finding.Tests = o.inflightTests()
		if got := result.accused(); !slices.Equal(got, tc.accused) {
			t.Errorf("%s: the kill rests on %v, want %v", name, got, tc.accused)
		}
		if got := result.colliders(); !slices.Equal(got, tc.known) {
			t.Errorf("%s: %v would count as colliding, want %v", name, got, tc.known)
		}
	}
}

// A goroutine that a finished test left behind crashed in the next test. The kill
// is confirmed with both tests, also after it was resumed, and the next test is
// not held for a collider if they pass.
func TestLeakedCrashIsConfirmedWithItsLauncher(t *testing.T) {
	journal, err := checkpoint.Open[checkpointFinding](filepath.Join(t.TempDir(), "run.jsonl"), "same")
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	s := &session{cfg: Config{Jobs: 2}, collisions: &collisionLog{}, journal: journal}
	candidate := Finding{ID: "leak", File: "a.go", Line: 1}
	crash := func() sourceResult {
		r := killedBy("leak", crashKillDetail, "TestNext")
		r.leaked, r.unattributed = []string{"TestLeak"}, true
		return r
	}
	s.cachedEdit(candidate, nil, nil, crash)
	for name, r := range map[string]sourceResult{"fresh": crash(), "resumed": s.cachedEdit(candidate, nil, nil, crash)} {
		if name == "resumed" != r.resumed {
			t.Fatalf("%s: resumed %t", name, r.resumed)
		}
		var pattern string
		survived := sourceResult{jobResult: jobResult{finding: Finding{ID: "leak", Status: "assertion-gap"}}}
		if err := (&session{cfg: Config{Jobs: 2}, collisions: s.collisions}).confirmKill(t.Context(), &r, recheckJob{
			control: passingControl, confirm: func(s *session) sourceResult { pattern = s.cfg.TestRun; return survived },
			rerun: func(*session) sourceResult { return survived },
		}); err != nil {
			t.Fatal(err)
		}
		if pattern != "^(TestLeak|TestNext)$" || r.finding.Status != "assertion-gap" || len(s.collisions.tests) != 0 {
			t.Errorf("%s: confirmed with %q as %s, colliding %v", name, pattern, r.finding.Status, s.collisions.tests)
		}
	}
	// Without a mutant, the same crash does not vouch for the test that caused it.
	run := commandResult{kind: "failed", crashed: true, leaked: []string{"TestLeak"}, failed: []string{"TestNext"}, events: []string{"run:TestLeak", "pass:TestLeak", "run:TestNext"}}
	if finishedIn(run, "TestLeak") || finishedIn(run, "TestNext") {
		t.Error("a crash of a leaked goroutine counts as a passing run")
	}
}

func killedBy(id, detail string, tests ...string) sourceResult {
	return sourceResult{jobResult: jobResult{finding: Finding{ID: id, File: "a.go", Line: 1, Status: "killed", Detail: detail, Tests: tests}, failedPkg: "p"}}
}

// Dozens of tests that only waited while another one crashed are no colliders, so
// the kills they make are confirmed alone instead of running every test again.
func TestCrashDoesNotIncriminateWaitingTests(t *testing.T) {
	var waiting []string
	for i := range 50 {
		waiting = append(waiting, fmt.Sprintf("TestWait%02d", i))
	}
	for name, tc := range map[string]struct {
		culprits []string
		resumed  bool
		want     []string
		status   string
	}{
		"unknown culprit":          {status: "killed"},
		"known culprit":            {status: "killed", culprits: []string{"TestCrash"}, want: []string{"TestCrash"}},
		"unstable, unknown":        {status: "unstable"},
		"unstable, known":          {status: "unstable", culprits: []string{"TestCrash"}, want: []string{"TestCrash"}},
		"resumed provisional kill": {status: "killed", resumed: true},
	} {
		t.Run(name, func(t *testing.T) {
			var warn bytes.Buffer
			s := &session{cfg: Config{Jobs: 4, Warn: &warn}, collisions: &collisionLog{}}
			crash := killedBy("crash", crashKillDetail+": panic: port in use", append([]string{"TestCrash"}, waiting...)...)
			crash.finding.Status, crash.culprits, crash.unattributed = tc.status, tc.culprits, len(tc.culprits) == 0
			if tc.resumed {
				journal, err := checkpoint.Open[checkpointFinding](filepath.Join(t.TempDir(), "run.jsonl"), "same")
				if err != nil {
					t.Fatal(err)
				}
				defer journal.Close()
				s.journal = journal
				run := func() sourceResult { return crash }
				candidate := Finding{ID: "crash", File: "a.go", Line: 1}
				s.cachedEdit(candidate, nil, nil, run)
				if crash = s.cachedEdit(candidate, nil, nil, run); !crash.provisional || !crash.unattributed {
					t.Fatalf("resumed %+v", crash)
				}
			}
			results := []sourceResult{crash}
			for _, test := range waiting[:10] {
				results = append(results, killedBy(test, "", test))
			}
			reruns := 0
			if err := s.recheckParallelResults(t.Context(), time.Minute, results, func(i int) recheckJob {
				passes := results[i].finding
				passes.Status, passes.Tests, passes.Detail = "assertion-gap", nil, ""
				serial := results[i].finding
				if i == 0 {
					serial = passes
				}
				return recheckJob{finding: Finding{ID: results[i].finding.ID, File: "a.go", Line: 1},
					control: passingControl, confirm: func(*session) sourceResult { return sourceResult{jobResult: jobResult{finding: serial}} },
					rerun: func(*session) sourceResult {
						reruns++
						return sourceResult{jobResult: jobResult{finding: serial}}
					}}
			}); err != nil {
				t.Fatal(err)
			}
			if reruns != 1 || results[0].finding.Status != "assertion-gap" {
				t.Errorf("%d reruns, crash ended as %s", reruns, results[0].finding.Status)
			}
			if got := slices.Sorted(maps.Keys(s.collisions.tests)); !slices.Equal(got, tc.want) {
				t.Errorf("recorded %v as colliding, want %v", got, tc.want)
			}
			s.collisions.warn(&warn, 4)
			if text := warn.String(); !strings.Contains(text, "1 verdict(s)") || strings.Contains(text, "TestWait") || strings.Contains(text, "did not tell which") != (tc.want == nil) {
				t.Errorf("warning %q", text)
			}
		})
	}
}

// In the check without a mutant, a crash says nothing about the tests next to it.
func TestCrashLeavesOtherTestsUnchecked(t *testing.T) {
	events := []string{"run:TestA", "run:TestB", "run:TestC", "pass:TestC"}
	for _, culprits := range [][]string{nil, {"TestA"}} {
		run := commandResult{kind: "failed", crashed: true, culprits: culprits, failed: []string{"TestA", "TestB"}, events: events}
		for name, want := range map[string]bool{"TestA": culprits != nil, "TestB": false, "TestC": true} {
			if got := finishedIn(run, name); got != want {
				t.Errorf("culprits %v: %s finished = %t, want %t", culprits, name, got, want)
			}
		}
	}
}

// Kills explained by a known collision are evaluated again only within a limit.
// The rest is reported as unstable, which makes the run incomplete, and stays
// provisional in the checkpoint.
func TestExplainedKillsHaveARerunLimit(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "known early", true: "found late"}[late], func(t *testing.T) {
			journal, err := checkpoint.Open[checkpointFinding](filepath.Join(t.TempDir(), "run.jsonl"), "same")
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			var warn bytes.Buffer
			s := &session{cfg: Config{Jobs: 2, Warn: &warn, RerunLimit: 50 * time.Millisecond}, collisions: &collisionLog{}, journal: journal, baselineKey: "baseline"}
			tests := []string{"TestShared", "TestShared", "TestShared", "TestShared", "TestShared"}
			if late {
				// The last kill reveals that TestShared collides, after the first one
				// used the confirmation budget up.
				tests = append([]string{"TestSlow"}, tests...)
			} else {
				s.collisions.suspect([]string{"TestShared"})
			}
			var candidates []Finding
			var results []sourceResult
			for i, test := range tests {
				candidate := Finding{ID: fmt.Sprintf("m%d", i), File: "a.go", Line: 1}
				candidates = append(candidates, candidate)
				results = append(results, s.cachedEdit(candidate, nil, nil, func() sourceResult { return killedBy(candidate.ID, "", test) }))
			}
			reruns := 0
			began := time.Now()
			if err := s.recheckParallelResults(t.Context(), 0, results, func(i int) recheckJob {
				return recheckJob{finding: candidates[i],
					control: passingControl, confirm: func(*session) sourceResult {
						if tests[i] == "TestSlow" {
							time.Sleep(minConfirmBudget)
							return killedBy("", "", "TestSlow")
						}
						return sourceResult{jobResult: jobResult{finding: Finding{Status: "assertion-gap"}}}
					},
					rerun: func(*session) sourceResult {
						reruns++
						time.Sleep(30 * time.Millisecond)
						survived := candidates[i]
						survived.Status = "assertion-gap"
						return sourceResult{jobResult: jobResult{finding: survived}}
					}}
			}); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(began); elapsed > 10*time.Second {
				t.Errorf("the recheck took %s", elapsed)
			}
			wantReruns := 2
			if late {
				wantReruns = 3 // The first one is the failed confirmation that found the collision.
			}
			if reruns == 0 || reruns > wantReruns {
				t.Errorf("%d reruns, want at most %d", reruns, wantReruns)
			}
			left := 0
			for i, candidate := range candidates {
				entry, _, ok := s.lookupCachedEdit(candidate, s.cachedEditKey(candidate, nil, nil))
				settled := results[i].serial
				if !settled {
					left++
				}
				if got := results[i].finding; !settled && (got.Status != "unstable" || got.Detail != rerunLimitDetail) || settled && got.Status == "unstable" {
					t.Errorf("%s: settled %t, but reported as %s (%s)", candidate.ID, settled, got.Status, got.Detail)
				}
				if !ok || entry.ParallelKill == settled || entry.Status == "unstable" {
					t.Errorf("%s: found %t, provisional %t, serial %t", candidate.ID, ok, entry.ParallelKill, settled)
				}
				if s.serialSession().hasCachedEdit(candidate, nil, nil) != settled {
					t.Errorf("--jobs 1 must evaluate %s again exactly if it is unconfirmed", candidate.ID)
				}
			}
			if want := fmt.Sprintf("warning: %d kill(s) made only by tests that collide", left); left == 0 || !strings.Contains(warn.String(), want) {
				t.Errorf("%d kills left, warnings %q", left, &warn)
			}
		})
	}
}

// A whole campaign whose reruns hit the limit: nothing checks the results, so all
// kills are false. The run is incomplete, --report-only shows the same, and
// resuming it without the limit gives the serial verdicts.
func TestKillsBeyondTheRerunLimitMakeTheRunIncomplete(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := parallelFixture(t, 8, `func TestValues(t *testing.T) { _ = Limit0(9) }

func TestShared(t *testing.T) {
	for _, limit := range []func(int) bool{Limit0, Limit1, Limit2, Limit3, Limit4, Limit5, Limit6, Limit7} {
		limit(9)
		limit(10)
		limit(11)
	}
	file, err := os.OpenFile("shared.lock", os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove("shared.lock")
	file.Close()
	time.Sleep(60 * time.Millisecond)
}
`)
	// Another worker's lock file is no input of the tests.
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 4, Timeout: 20 * time.Second, Checkpoint: filepath.Join(t.TempDir(), "run.jsonl"), CheckpointExclude: []string{"shared.lock"}, RerunLimit: 1}
	report, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	unstable := 0
	for _, f := range report.Findings {
		if f.Status == "unstable" && f.Detail == rerunLimitDetail && slices.Equal(f.Tests, []string{"TestShared"}) {
			unstable++
		}
	}
	if unstable == 0 || report.Incomplete != unstable || report.Killed != 0 || report.Interrupted {
		t.Fatalf("%d kills beyond the limit, %+v", unstable, report)
	}
	saved := readSavedReport(t, cfg)
	if saved.Incomplete != unstable || saved.Killed != 0 || saved.Interrupted || !maps.Equal(verdictsByID(saved), verdictsByID(report)) {
		t.Errorf("--report-only shows %+v, the run %+v", saved, report)
	}
	cfg.RerunLimit = 0
	resumed, err := Run(t.Context(), cfg)
	if err != nil || resumed.Incomplete != 0 || resumed.Killed != 0 || resumed.Survived != report.Survived+unstable {
		t.Errorf("resumed: %v, %+v", err, resumed)
	}
}

func TestRerunBudgetGrowsWithThePhase(t *testing.T) {
	s := &session{cfg: Config{Jobs: 4}}
	if got := s.rerunBudget(time.Second); got != minRerunBudget {
		t.Errorf("short phase: %s", got)
	}
	if got := s.rerunBudget(10 * time.Minute); got != 40*time.Minute {
		t.Errorf("long phase: %s", got)
	}
}

// A confirmed kill names the tests that failed in the confirmation, and a kill
// that was not confirmed does not name known colliders next to other tests.
func TestKilledFindingsDoNotNameColliders(t *testing.T) {
	journal, err := checkpoint.Open[checkpointFinding](filepath.Join(t.TempDir(), "run.jsonl"), "same")
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	s := &session{cfg: Config{Jobs: 2}, collisions: &collisionLog{}, journal: journal}
	candidate := Finding{ID: "both", File: "a.go", Line: 1}
	both := s.cachedEdit(candidate, nil, nil, func() sourceResult { return killedBy("both", "", "TestShared", "TestSplit", "TestSplit/x") })
	results := []sourceResult{both, killedBy("crash", ""), killedBy("alone", "", "TestShared")}
	if err := s.recheckParallelResults(t.Context(), time.Minute, results, func(i int) recheckJob {
		confirmed := []sourceResult{killedBy("both", "", "TestSplit", "TestSplit/x"), killedBy("crash", ""), killedBy("alone", "", "TestShared")}[i]
		return recheckJob{finding: Finding{ID: confirmed.finding.ID, File: "a.go", Line: 1}, control: passingControl, confirm: func(*session) sourceResult { return confirmed }}
	}); err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]string{{"TestSplit", "TestSplit/x"}, nil, {"TestShared"}} {
		if got := results[i].finding.Tests; !slices.Equal(got, want) {
			t.Errorf("%s names %v, want %v", results[i].finding.ID, got, want)
		}
	}
	if entry, _, ok := s.lookupCachedEdit(candidate, s.cachedEditKey(candidate, nil, nil)); !ok || !slices.Equal(entry.Tests, []string{"TestSplit", "TestSplit/x"}) {
		t.Errorf("the checkpoint names %v", entry.Tests)
	}

	// The budget is used up by TestA and TestB, and TestShared is known to collide.
	s = &session{cfg: Config{Jobs: 2}, collisions: &collisionLog{}}
	s.collisions.suspect([]string{"TestShared"})
	results = []sourceResult{killedBy("a", "", "TestA"), killedBy("b", "", "TestB"), killedBy("both", "", "TestShared/y", "TestSplit")}
	if err := s.recheckParallelResults(t.Context(), 0, results, func(i int) recheckJob {
		return recheckJob{control: passingControl, confirm: func(*session) sourceResult {
			time.Sleep(minConfirmBudget)
			return results[i]
		}}
	}); err != nil {
		t.Fatal(err)
	}
	if got := results[2].finding.Tests; results[2].serial || !slices.Equal(got, []string{"TestSplit"}) {
		t.Errorf("the unconfirmed kill names %v (serial %t)", got, results[2].serial)
	}
}

// parallelFixture has comparisons that TestValues checks, next to colliding tests.
func parallelFixture(t *testing.T, sites int, tests string) string {
	t.Helper()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/shared\n\ngo 1.26.0\n")
	var code, checks strings.Builder
	for i := range sites {
		fmt.Fprintf(&code, "func Limit%d(n int) bool { return n >= 10 }\n\n", i)
		fmt.Fprintf(&checks, "\tif Limit%d(9) || !Limit%d(10) || !Limit%d(11) {\n\t\tt.Fatal(%d)\n\t}\n", i, i, i, i)
	}
	fixture(t, dir, "limit.go", "package shared\n\n"+code.String()+"func Start(f func()) { go f() }\n")
	fixture(t, dir, "limit_test.go", "package shared\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _, _ = os.Args, time.Now\n\nfunc checkValues(t *testing.T) {\n"+checks.String()+"}\n\n"+tests)
	return dir
}

func verdictsByID(report Report) map[string]string {
	verdicts := make(map[string]string)
	for _, f := range report.Findings {
		verdicts[f.ID] = f.Status
	}
	return verdicts
}

// A whole campaign with a test that crashes only next to other workers.
func TestParallelOnlyCrashEndsLikeSerialRun(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	var tests strings.Builder
	for i := range 50 {
		fmt.Fprintf(&tests, "func TestWait%02d(t *testing.T) { t.Parallel() }\n\n", i)
	}
	// listen crashes in a goroutine whose stack names no test.
	tests.WriteString(`func TestValues(t *testing.T) { checkValues(t) }

func TestListen(t *testing.T) {
	done := make(chan bool)
	Start(func() { listen(); close(done) })
	<-done
}

func listen() {
	file, err := os.OpenFile("shared.lock", os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		panic("port in use")
	}
	file.Close()
	time.Sleep(40 * time.Millisecond)
	os.Remove("shared.lock")
}
`)
	dir := parallelFixture(t, 6, tests.String())
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Timeout: 20 * time.Second, KilledFindings: true}
	serial, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "shared.lock"))
	var warn bytes.Buffer
	cfg.Jobs, cfg.Warn = 4, &warn
	parallel, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := verdictsByID(parallel), verdictsByID(serial); !maps.Equal(got, want) {
		t.Errorf("--jobs 4 %v\n--jobs 1 %v", got, want)
	}
	if strings.Contains(warn.String(), "TestWait") {
		t.Errorf("waiting tests are reported as colliding: %s", &warn)
	}
}

// chi: the collider fails next to the test that detects the mutant.
func TestParallelKillsNameOnlyDetectingTests(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := parallelFixture(t, 6, `func TestValues(t *testing.T) {
	t.Parallel()
	time.Sleep(20 * time.Millisecond)
	checkValues(t)
}

func TestShared(t *testing.T) {
	t.Parallel()
	file, err := os.OpenFile("shared.lock", os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove("shared.lock")
	file.Close()
	time.Sleep(60 * time.Millisecond)
}
`)
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 4, Timeout: 20 * time.Second, KilledFindings: true})
	if err != nil || report.Killed == 0 || report.Survived != 0 || report.Incomplete != 0 {
		t.Fatalf("%v, %+v", err, report)
	}
	for _, f := range report.Findings {
		if !slices.Equal(f.Tests, []string{"TestValues"}) {
			t.Errorf("%s names %v", f.Mutation, f.Tests)
		}
	}
}

// semver, cobra: replays of --full know the package that failed, so the check
// without a mutant covers their tests and no note asks to compare with --jobs 1.
func TestFullReplayKillsAreCheckedForCollisions(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := parallelFixture(t, 1, `func TestValues(t *testing.T) {
	time.Sleep(400 * time.Millisecond)
	checkValues(t)
	checkSum(t)
}
`)
	var code, checks strings.Builder
	for i := range 8 {
		fmt.Fprintf(&code, "func Sum%d(a, b int) int { return a + b*%d }\n\n", i, i+2)
		fmt.Fprintf(&checks, "\tif Sum%d(3, 5) != %d {\n\t\tt.Fatal(%d)\n\t}\n", i, 3+5*(i+2), i)
	}
	fixture(t, dir, "sum.go", "package shared\n\n"+code.String())
	fixture(t, dir, "sum_test.go", "package shared\n\nimport \"testing\"\n\nfunc checkSum(t *testing.T) {\n"+checks.String()+"}\n")
	var warn bytes.Buffer
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Lines: []string{"sum.go"}, Full: true, Jobs: 4, Timeout: 20 * time.Second, KilledFindings: true, Warn: &warn})
	if err != nil {
		t.Fatal(err)
	}
	replayed := 0
	for _, f := range report.Findings {
		if f.Status == "killed" && f.Evidence == "replayed" {
			replayed++
		}
	}
	// Each confirmation takes 0.4s, so one second does not reach all of them.
	if replayed < 8 {
		t.Fatalf("the fixture has only %d replayed kills: %+v", replayed, report)
	}
	if strings.Contains(warn.String(), "not confirmed serially") {
		t.Errorf("the tests do not collide, yet: %s", &warn)
	}
}

func TestReplayComparisonKeepsTheFailure(t *testing.T) {
	from := jobResult{failedPkg: "p", culprits: []string{"TestA"}, unattributed: true}
	var to jobResult
	to.blameLike(from)
	if to.failedPkg != "p" || !slices.Equal(to.culprits, from.culprits) || !to.unattributed {
		t.Fatalf("%+v", to)
	}
}

func TestSubprocessFilterPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "subprocess-filter.tsv", "Place", "Filter", "Launch") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			place, filter, launch := row[0], row[1], row[2]
			call := map[string]string{"go-command": `exec.Command("go", "version").Run()`, "program": `exec.Command(os.Args[0]).Run()`, "main-package": `exec.Command("./tool").Run()`}[launch]
			body := map[string]string{
				"test":         "func TestSpawn(t *testing.T) { " + call + " }",
				"example":      "func ExampleSpawn() { " + call + " }",
				"fuzz":         "func FuzzSpawn(f *testing.F) { " + call + " }",
				"benchmark":    "func BenchmarkSpawn(b *testing.B) { " + call + " }",
				"testmain":     "func TestMain(m *testing.M) { " + call + " }",
				"helper":       "func TestSpawn(t *testing.T) { spawn() }\n\nfunc spawn() { " + call + " }",
				"method":       "type suite struct{}\n\nfunc (suite) TestSpawn(t *testing.T) { " + call + " }",
				"init":         "func init() { " + call + " }",
				"variable":     "var TestSpawnError = " + call,
				"mentioned":    "func TestSpawn(t *testing.T) { " + call + " }\n\nfunc TestOther(t *testing.T) { t.Run(\"spawn\", TestSpawn) }",
				"two-packages": "func TestSpawn(t *testing.T) { " + call + " }",
			}[place]
			dir := t.TempDir()
			fixture(t, dir, "spawn_test.go", "package p\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n\t\"testing\"\n)\n\nvar _ = os.Getpid\n\n"+body+"\n")
			other := "package p\n\nimport \"testing\"\n\nfunc TestPlain(t *testing.T) {}\n"
			if place == "two-packages" { // The filter leaves out both, but the names clash.
				other = "package p_test\n\nimport \"testing\"\n\nfunc TestSpawn(t *testing.T) {}\n"
			}
			fixture(t, dir, "other_test.go", other)
			cfg := map[string]Config{
				"none":           {},
				"skip":           {SkipTest: "Spawn|^TestMain$|^init$"},
				"skip-other":     {SkipTest: "^TestPlain$"},
				"skip-subtest":   {SkipTest: "Spawn/x"},
				"select":         {TestRun: "Spawn"},
				"select-other":   {TestRun: "^TestPlain$"},
				"select-subtest": {TestRun: "TestPlain/x"},
			}[filter]
			pkg := target.Package{Path: "example.org/p", Name: "p", Dir: dir}
			if launch == "main-package" {
				pkg.Name = "main"
			}
			s := &session{cfg: cfg, packages: []target.Package{pkg}, testPackages: []target.Package{pkg}}
			s.cfg.Dir = dir
			affected, triggers := s.detectSubprocessTestedPackages()
			neverRuns := (filter == "skip" || filter == "select-other") && slices.Contains([]string{"test", "example", "fuzz"}, place)
			if affected["example.org/p"] == neverRuns || (len(triggers) == 0) != neverRuns {
				t.Errorf("detected %v by %v, want %t", affected, triggers, !neverRuns)
			}
		})
	}
}

// go test reads the alternatives of an expression one by one.
func TestTestFilterReadsExpressionsLikeGoTest(t *testing.T) {
	for _, tc := range []struct {
		run, skip, name string
		want            bool
	}{
		{"", "(?i)foo|testx", "TestX", false},
		{"", "TestA|^TestX$", "TestX", true},
		{"", "TestX|TestY/sub", "TestX", false},
		{"TestY/sub", "TestX", "TestX", true},
		{"TestX", "Test", "TestX", true},
		{"TestY", "", "TestX", true},
		{"", "", "TestX", false},
		{"Test(", "Test(", "TestX", false},
		// White space becomes "_", and unprintable characters are escaped.
		{"^(TestPlain|Test\tBuild)$", "", "Test_Build", false},
		{"^Test\u00a0Build$|^Test\u3000Run$", "", "Test_Run", false},
		{"", "^Test\nBuild$", "Test_Build", true},
		{"", "^Test Build$", "Test_Build", true},
		{"^Test\tBuild$", "", "TestBuild", true},
		{"", "^Test[\x01B]", "TestB", true},
		{"", "^Test\x01?$", "Test", true},
	} {
		if got := newTestFilter(tc.run, tc.skip).excludes(tc.name); got != tc.want {
			t.Errorf("--test %q --skip-test %q excludes %s: %t, want %t", tc.run, tc.skip, tc.name, got, tc.want)
		}
	}
}

// cobra: leaving out the only test that starts a process brings the cheap
// verdicts and the input hints back.
func TestSkippedSubprocessTestRestoresInputGaps(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/child\n\ngo 1.26.0\n")
	fixture(t, dir, "limit.go", "package child\n\nfunc Limit(n int) bool { return n >= 10 }\n")
	fixture(t, dir, "limit_test.go", `package child

import (
	"os/exec"
	"testing"
)

func TestLimit(t *testing.T) {
	if Limit(1) || !Limit(20) {
		t.Fatal("limit")
	}
}

func TestBuild(t *testing.T) {
	if err := exec.Command("go", "version").Run(); err != nil {
		t.Fatal(err)
	}
}
`)
	for skip, detected := range map[string]bool{"": true, "^TestBuild$/^x$": true, "^TestBuild$": false} {
		var warn bytes.Buffer
		report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, SkipTest: skip, Warn: &warn})
		if err != nil {
			t.Fatal(err)
		}
		gaps := 0
		for _, f := range report.Findings {
			if f.Status == "input-gap" && f.Witness != nil {
				gaps++
			}
		}
		if (report.SourceRuns != 0) != detected || (gaps == 0) != detected || strings.Contains(warn.String(), "subprocess-executing tests") != detected {
			t.Errorf("--skip-test %q: %d source runs, %d input gaps, %s", skip, report.SourceRuns, gaps, &warn)
		}
	}
}

// lo: an interrupted run leaves its counts for --report-only, and resuming it
// replaces them.
func TestInterruptedRunKeepsItsCounts(t *testing.T) {
	skipSlowInShort(t)
	for _, since := range []bool{false, true} {
		t.Run(map[bool]string{false: "all", true: "since"}[since], func(t *testing.T) {
			t.Parallel()
			dir := parallelFixture(t, 8, "func TestValues(t *testing.T) {\n\ttime.Sleep(150 * time.Millisecond)\n\tcheckValues(t)\n}\n")
			cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 2, Timeout: 20 * time.Second, Checkpoint: filepath.Join(t.TempDir(), "run.jsonl")}
			if since {
				gitExec(t, dir, "init", "-q")
				gitExec(t, dir, "config", "user.name", "Test")
				gitExec(t, dir, "config", "user.email", "test@example.com")
				gitExec(t, dir, "add", ".")
				gitExec(t, dir, "commit", "-qm", "base")
				path := filepath.Join(dir, "limit_test.go")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(data, "\nfunc TestNew(t *testing.T) {}\n"...), 0600); err != nil {
					t.Fatal(err)
				}
				cfg.Since = "HEAD"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					if data, _ := os.ReadFile(cfg.Checkpoint); bytes.Count(data, []byte(`"status":"killed"`)) >= 2 {
						cancel()
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			live, err := Run(ctx, cfg)
			if err != nil || !live.Interrupted || live.Unevaluated < 2 || !since && live.Killed < 2 {
				t.Fatalf("the run was not interrupted halfway: %v, %+v", err, live)
			}
			var warn bytes.Buffer
			saved, err := Run(t.Context(), Config{Dir: dir, Checkpoint: cfg.Checkpoint, ReportOnly: true, Warn: &warn})
			if err != nil || !saved.Interrupted || saved.Evaluation != "incomplete" || !strings.Contains(warn.String(), "was interrupted") {
				t.Fatalf("%v, %+v, %s", err, saved, &warn)
			}
			if saved.Unevaluated != live.Unevaluated || saved.Incomplete != live.Incomplete || saved.Sites != live.Sites || !since && saved.Killed != live.Killed {
				t.Errorf("--report-only shows %+v, the run %+v", countsOf(saved), countsOf(live))
			}
			if since && (saved.WeakenedChecks == nil || *saved.WeakenedChecks != *live.WeakenedChecks) {
				t.Errorf("weakened checks %+v, want %+v", saved.WeakenedChecks, live.WeakenedChecks)
			}

			resumed, err := Run(t.Context(), cfg)
			if err != nil || resumed.Interrupted || resumed.Unevaluated != 0 || resumed.Incomplete != 0 {
				t.Fatalf("resumed: %v, %+v", err, resumed)
			}
			if !since && resumed.Resumed == 0 {
				t.Error("nothing was resumed")
			}
			expectSameReport(t, "after the resumed run", resumed, readSavedReport(t, cfg))
		})
	}
}

// A run that stops before its first verdict does not replace the report of the
// last run with an empty one. The first run of a checkpoint still says how much
// it left.
func TestEarlyInterruptKeepsTheLastReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.jsonl")
	run := func(work func(*session)) {
		journal, err := checkpoint.Open[checkpointFinding](path, "same")
		if err != nil {
			t.Fatal(err)
		}
		defer journal.Close()
		s := &session{cfg: Config{Jobs: 1, Checkpoint: path}, journal: journal}
		if work != nil {
			work(s)
		}
	}
	interrupt := func(s *session) {
		report := Report{Interrupted: true, Evaluation: "incomplete", Unevaluated: 7, Incomplete: 7, Sites: 9}
		s.markInterrupted(&report)
	}
	gap := Finding{ID: "gap", File: "a.go", Line: 1, Status: "assertion-gap"}
	evaluate := func(s *session) {
		if r := s.cachedEdit(Finding{ID: "gap", File: "a.go", Line: 1}, nil, nil, func() sourceResult { return sourceResult{jobResult: jobResult{finding: gap}} }); r.err != nil {
			t.Fatal(r.err)
		}
	}
	read := func() Report {
		report, err := Run(t.Context(), Config{Dir: t.TempDir(), Checkpoint: path, ReportOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		return report
	}

	run(interrupt)
	if got := read(); !got.Interrupted || got.Unevaluated != 7 {
		t.Errorf("the first run was interrupted early, --report-only shows %+v", got)
	}
	run(func(s *session) {
		evaluate(s)
		if err := s.publishFinalCheckpoint(&Report{Sites: 1, Survived: 1, Findings: []Finding{gap}}); err != nil {
			t.Fatal(err)
		}
	})
	for range 2 {
		run(interrupt)
		if got := read(); got.Interrupted || got.Incomplete != 0 || got.Survived != 1 || got.Sites != 1 {
			t.Errorf("an early interrupt hides the completed run: %+v", got)
		}
	}
	// One resumed verdict is enough to be worth a report.
	run(func(s *session) { evaluate(s); interrupt(s) })
	if got := read(); !got.Interrupted || got.Unevaluated != 7 || got.Survived != 1 {
		t.Errorf("a later interrupt is not shown: %+v", got)
	}
}

// A phase without work takes exactly no time.
func TestIdlePhasesTakeNoTime(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := parallelFixture(t, 1, "func TestValues(t *testing.T) { checkValues(t) }\n")
	fixture(t, dir, "name.go", "package shared\n\nfunc Name() string { return \"no comparison\" }\n")
	idle := func(p *PhaseTimings) []string {
		var names []string
		for name, seconds := range map[string]float64{"build": p.Build, "probe": p.Probe, "source": p.Source, "recheck": p.Recheck, "audit": p.Audit, "previous": p.PreviousTests, "witness": p.Witness} {
			if seconds == 0 {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return names
	}
	for name, tc := range map[string]struct {
		cfg  Config
		want []string
	}{
		"default":           {Config{Jobs: 4}, []string{"audit", "previous", "source", "witness"}},
		"serial":            {Config{Jobs: 1}, []string{"audit", "previous", "recheck", "source", "witness"}},
		"serial full":       {Config{Jobs: 1, Full: true}, []string{"audit", "previous", "recheck", "witness"}},
		"no gap to explain": {Config{Jobs: 1, SuggestAssertions: true, VerifyWitnesses: true}, []string{"audit", "previous", "recheck", "source", "witness"}},
		"source only":       {Config{Jobs: 1, SourceOnly: true}, []string{"audit", "build", "previous", "probe", "recheck", "witness"}},
	} {
		cfg := tc.cfg
		cfg.Dir, cfg.Patterns = dir, []string{"."}
		report, err := Run(t.Context(), cfg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := idle(report.Timings); !slices.Equal(got, tc.want) {
			t.Errorf("%s: idle phases %v, want %v: %+v", name, got, tc.want, report.Timings)
		}
	}
	// An audit without a candidate does nothing either.
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Lines: []string{"limit.go:3"}, Comparison: "boundary", Jobs: 1, Audit: 1})
	if err != nil || report.Audited == 0 || report.Timings.Audit <= 0 {
		t.Errorf("audit: %v, %+v, %+v", err, report, report.Timings)
	}
}
