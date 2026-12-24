package campaign

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// testEvents feeds "action test [seconds-after-start [elapsed]]" lines to a parser of
// go test -json or, if direct is set, of a test binary.
func testEvents(t *testing.T, direct bool, events ...string) *commandOutput {
	t.Helper()
	o := &commandOutput{direct: direct}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, event := range events {
		fields := strings.Fields(event)
		if direct {
			line := map[string]string{"run": "=== RUN   %s", "pause": "=== PAUSE %s", "cont": "=== CONT  %s", "pass": "--- PASS: %s (0.00s)"}[fields[0]]
			fmt.Fprintf(o, "\x16"+line+"\n", fields[1])
			continue
		}
		at, elapsed := start, ""
		if len(fields) > 2 {
			d, err := time.ParseDuration(fields[2])
			if err != nil {
				t.Fatal(err)
			}
			at = at.Add(d)
		}
		if len(fields) > 3 {
			elapsed = `,"Elapsed":` + fields[3]
		}
		fmt.Fprintf(o, `{"Time":%q,"Action":%q,"Package":"p","Test":%q%s}`+"\n", at.Format(time.RFC3339Nano), fields[0], fields[1], elapsed)
	}
	return o
}

func TestHangingTests(t *testing.T) {
	for name, tc := range map[string]struct {
		events []string
		want   []string
	}{
		"one":                {[]string{"run TestA", "pass TestA", "run TestB"}, []string{"TestB"}},
		"sorted":             {[]string{"run TestB", "run TestA"}, []string{"TestA", "TestB"}},
		"none":               {[]string{"run TestA", "pass TestA"}, nil},
		"subtest":            {[]string{"run TestA", "run TestA/x", "pass TestA/x", "run TestA/y"}, []string{"TestA/y"}},
		"nested subtest":     {[]string{"run TestA", "run TestA/x", "run TestA/x/y"}, []string{"TestA/x/y"}},
		"common prefix":      {[]string{"run TestA", "run TestAB/x"}, []string{"TestA", "TestAB/x"}},
		"waits for its turn": {[]string{"run TestA", "pause TestA", "run TestB"}, []string{"TestB"}},
		"resumed":            {[]string{"run TestA", "pause TestA", "run TestB", "pass TestB", "cont TestA"}, []string{"TestA"}},
		"waiting subtest":    {[]string{"run TestA", "run TestA/x", "pause TestA/x"}, []string{"TestA"}},
		"all wait":           {[]string{"run TestA", "pause TestA", "run TestB", "pause TestB"}, nil},
	} {
		for _, direct := range []bool{false, true} {
			if got := testEvents(t, direct, tc.events...).allHangingTests(); !slices.Equal(got, tc.want) {
				t.Errorf("%s (binary: %t): %q, want %q", name, direct, got, tc.want)
			}
		}
	}
	// Only the package that exceeded its limit counts, if it is known.
	o := testEvents(t, false, "run TestA")
	fmt.Fprintln(o, `{"Action":"run","Package":"q","Test":"TestQ"}`)
	if got := o.allHangingTests(); !slices.Equal(got, []string{"TestA", "TestQ"}) {
		t.Errorf("no package known: %q", got)
	}
	o.noteTimeout("q")
	if got := o.allHangingTests(); !slices.Equal(got, []string{"TestQ"}) {
		t.Errorf("one package exceeded its limit: %q", got)
	}
}

func TestBaselineTestDurations(t *testing.T) {
	got := testEvents(t, false,
		"run TestQuick 0s", "pass TestQuick 1ms 0",
		"run TestWaits 1s", "pause TestWaits 2s",
		// The reported time of a test leaves out its parallel subtests.
		"run TestSubtests 2s", "run TestSubtests/x 2s", "pass TestSubtests/x 9s 7", "pass TestSubtests 9s 0",
		"cont TestWaits 20s", "pass TestWaits 23s 4",
		"run TestReported 30s", "skip TestReported 30s 6",
		"run TestUnreported 40s", "pass TestUnreported 41s",
		"run TestUnfinished 42s",
	).testElapsed["p"]
	want := map[string]time.Duration{"TestQuick": time.Millisecond, "TestWaits": 4 * time.Second, "TestSubtests": 7 * time.Second, "TestReported": 6 * time.Second}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("durations = %v, want %v", got, want)
	}
}

func TestHangWatch(t *testing.T) {
	a, b := testID{"p", "TestA"}, testID{"p", "TestB"}
	for name, tc := range map[string]struct {
		act  func(*hangWatch)
		hung bool
	}{
		"exceeds":     {func(w *hangWatch) { w.started(a); time.Sleep(6 * time.Second) }, true},
		"ends":        {func(w *hangWatch) { w.started(a); time.Sleep(4 * time.Second); w.ended(a); time.Sleep(time.Minute) }, false},
		"other ends":  {func(w *hangWatch) { w.started(a); w.started(b); w.ended(b); time.Sleep(6 * time.Second) }, true},
		"no limit":    {func(w *hangWatch) { w.started(b); time.Sleep(time.Minute) }, false},
		"run is over": {func(w *hangWatch) { w.started(a); w.close(); w.started(a); time.Sleep(time.Minute) }, false},
		// Waiting for other tests does not count.
		"resumes": {func(w *hangWatch) {
			for range 3 {
				w.started(a)
				time.Sleep(4 * time.Second)
				w.ended(a)
				time.Sleep(time.Minute)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &hangWatch{stop: cancel, limit: func(id testID) (time.Duration, bool) { return 5 * time.Second, id == a }}
				tc.act(w)
				synctest.Wait()
				hung := w.close()
				if (hung != nil) != tc.hung || (ctx.Err() != nil) != tc.hung || tc.hung && *hung != a {
					t.Errorf("stopped for %v, context: %v", hung, ctx.Err())
				}
			})
		})
	}
}

// Only a phase whose timeouts are evaluated again, with a limit the user did not choose,
// may stop early.
func TestWatchingHangs(t *testing.T) {
	for _, tc := range []struct {
		jobs     int
		explicit bool
		recheck  string
		want     bool
	}{
		{4, false, TimeoutRecheckSerial, true},
		{4, false, TimeoutRecheckJoint, true},
		{4, false, TimeoutRecheckNone, false},
		{4, true, TimeoutRecheckSerial, false},
		{1, false, TimeoutRecheckSerial, false},
	} {
		s := session{cfg: Config{Jobs: tc.jobs, TimeoutRecheck: tc.recheck, Timeout: 30 * time.Second}, explicitTimeout: tc.explicit,
			testElapsed: map[string]map[string]time.Duration{"p": {"TestFast": time.Second, "TestSlow": 5 * time.Second}}}
		if s.newHangWatch("p") != nil {
			t.Fatal("a session outside of the parallel phase watches tests")
		}
		watch := s.watchingHangs().newHangWatch("p")
		if (watch != nil) != tc.want {
			t.Errorf("%+v: watch = %v", tc, watch)
		}
		if watch == nil {
			continue
		}
		for id, want := range map[testID]time.Duration{{"", "TestFast"}: 10 * time.Second, {"p", "TestFast"}: 10 * time.Second,
			{"p", "TestSlow"}: 0, {"p", "TestNew"}: 0, {"q", "TestFast"}: 0} {
			if limit, ok := watch.limit(id); ok != (want != 0) || ok && limit != want {
				t.Errorf("limit of %v = %v, %t, want %v", id, limit, ok, want)
			}
		}
	}
}

// The focused run has to stand for the whole package, so everything it needs must be
// known, and the control must show that the tests pass alone.
func TestFocusedRecheckPICT(t *testing.T) {
	inventory := map[string][]string{"p": {"run:TestA", "run:TestA/x", "pass:TestA/x", "pass:TestA", "run:TestB", "pass:TestB", "run:TestC", "pass:TestC"}}
	hanging := map[string][]string{"one": {"TestA"}, "subtest": {"TestA/x"}, "two": {"TestA", "TestB"}, "all": {"TestA", "TestB", "TestC"}, "none": nil}
	for _, row := range loadPICTTable(t, "focused-recheck.tsv", "Hanging", "Elapsed", "Filter", "Package", "Control", "Timeout") {
		t.Run(strings.Join(row, ","), func(t *testing.T) {
			names := hanging[row[0]]
			durations := map[string]time.Duration{"TestA": time.Second, "TestB": time.Second, "TestC": time.Second}
			switch row[1] {
			case "slow":
				durations["TestA"] = 9 * time.Second
			case "unknown":
				delete(durations, "TestA")
			}
			result := jobResult{finding: Finding{Status: "timeout", Tests: names}}
			if row[3] == "known" {
				result.timedOutPkg = "p"
			}
			s := session{explicitTimeout: row[5] == "explicit", cfg: Config{Timeout: 50 * time.Second, TestRun: map[string]string{"none": "", "top-level": "Test[AB]", "subtest": "TestA/x"}[row[2]]},
				testElapsed: map[string]map[string]time.Duration{"p": durations}}
			total := time.Duration(len(topLevelTests(names))) * time.Second
			alone, passes := total, true
			switch row[4] {
			case "lengthens":
				alone = 3 * time.Second
			case "too-long":
				alone = 9 * time.Second
			case "fails", "others":
				passes = false
			}
			focus := s.focusOn(result, inventory, func(pkg string, got []string, limit time.Duration) (time.Duration, bool) {
				if pkg != "p" || !slices.Equal(got, topLevelTests(names)) || limit != 5*time.Second+5*total {
					t.Errorf("control(%q, %q, %s)", pkg, got, limit)
				}
				return alone, passes
			})
			want := (row[0] == "one" || row[0] == "subtest" || row[0] == "two") && row[1] == "fast" && row[2] != "subtest" && row[3] == "known" &&
				(row[4] == "passes" || row[4] == "lengthens") && row[5] == "adaptive"
			if (focus != nil) != want {
				t.Fatalf("focus = %+v, want one: %t", focus, want)
			}
			if focus == nil {
				return
			}
			pattern := "^(TestA)$"
			if row[0] == "two" {
				pattern = "^(TestA|TestB)$"
			}
			if focus.pkg != "p" || focus.pattern != pattern || focus.limit != 5*time.Second+5*max(total, alone) || focus.source {
				t.Errorf("focus = %+v", focus)
			}
			result.finding.Evidence = "source-replay"
			if focus := s.focusOn(result, inventory, func(string, []string, time.Duration) (time.Duration, bool) { return 0, true }); focus == nil || !focus.source {
				t.Errorf("focus of a source edit = %+v", focus)
			}
		})
	}
	if got := inventoryOf(append([]string{"run:TestAB"}, inventory["p"]...), []string{"TestA"}); !slices.Equal(got, inventory["p"][:4]) {
		t.Errorf("events of TestA = %q", got)
	}
}

// A run of the parallel phase must look like the baseline to the tests, and leave nothing
// behind, whether it ends or is stopped. Only the test that exceeded its limit hangs.
func TestWatchedGoTest(t *testing.T) {
	skipSlowInShort(t)
	const tests = `package hang

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEnvironment(t *testing.T) {
	place := os.Getenv("GOTMPDIR") + "|" + filepath.Dir(filepath.Dir(t.TempDir()))
	if err := os.WriteFile(os.Getenv("SEEN"), []byte(place), 0600); err != nil {
		t.Fatal(err)
	}
}

// go test -json holds back that this test passed as long as no other prints anything.
func TestEnds(t *testing.T) {
	t.Parallel()
	time.Sleep(200 * time.Millisecond)
}

func TestLong(t *testing.T) {
	t.Parallel()
	if os.Getenv("HANG") != "" {
		time.Sleep(time.Minute)
	}
}

func TestHangs(t *testing.T) {
	t.Parallel()
	if os.Getenv("HANG") != "" {
		t.Run("sub", func(t *testing.T) { select {} })
	}
}
`
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/hang\n\ngo 1.26.0\n")
	fixture(t, dir, "hang_test.go", tests)
	for _, own := range []bool{false, true} {
		for _, hang := range []string{"", "yes"} {
			t.Run(fmt.Sprintf("GOTMPDIR %t,hangs %t", own, hang != ""), func(t *testing.T) {
				temp, gotmp, seen := t.TempDir(), "", filepath.Join(t.TempDir(), "seen")
				t.Setenv("TMPDIR", temp)
				t.Setenv("TMP", temp)
				if own {
					gotmp = t.TempDir()
				}
				t.Setenv("GOTMPDIR", gotmp)
				t.Setenv("SEEN", seen)
				t.Setenv("HANG", hang)
				env, err := environment(t.Context(), dir)
				if err != nil {
					t.Fatal(err)
				}
				// Negative durations make limits below 5s: 2.5s and 1.5s.
				s := session{env: env, cfg: Config{Dir: dir, Jobs: 2, Timeout: 40 * time.Second, BuildTimeout: 5 * time.Minute, TimeoutRecheck: TimeoutRecheckSerial}, scratch: t.TempDir(),
					testElapsed: map[string]map[string]time.Duration{"example.org/hang": {"TestHangs": -500 * time.Millisecond, "TestEnds": -700 * time.Millisecond, "TestLong": time.Minute}}}
				place := func(run commandResult) string {
					t.Helper()
					data, err := os.ReadFile(seen)
					if err != nil {
						t.Fatalf("%v: %+v", err, run)
					}
					return string(data)
				}
				watched := place(s.watchingHangs().goTestMutantFor(t, hang != ""))
				t.Setenv("HANG", "")
				if ordinary := place(s.goTestMutantFor(t, false)); watched != ordinary {
					t.Errorf("the tests saw %q, and %q in an ordinary run", watched, ordinary)
				}
				for _, place := range []string{temp, gotmp, s.scratch} {
					if place == "" {
						continue
					}
					left, err := os.ReadDir(place)
					if err != nil {
						t.Fatal(err)
					}
					for _, entry := range left {
						// A test that is stopped cannot remove its own directory.
						if !strings.HasPrefix(entry.Name(), "TestEnvironment") {
							t.Errorf("left behind in %s: %s", place, entry.Name())
						}
					}
				}
			})
		}
	}
}

// goTestMutantFor runs the tests of TestWatchedGoTest and checks the result.
func (s *session) goTestMutantFor(t *testing.T, hangs bool) commandResult {
	t.Helper()
	run := s.goTestMutant(t.Context(), "", ".")
	if strings.Contains(run.detail, "WORK=") {
		t.Errorf("the detail names the build directory:\n%s", run.detail)
	}
	if !hangs {
		if run.kind != "passed" || run.stoppedHung || run.timeoutWait != 0 {
			t.Errorf("run = %+v", run)
		}
		return run
	}
	if run.kind != "timeout" || !run.stoppedHung || !run.testTimedOut || !run.timedOutPkgs["example.org/hang"] || !slices.Equal(run.hanging, []string{"TestHangs/sub"}) {
		t.Errorf("run = %+v", run)
	}
	if run.timeoutWait < 2500*time.Millisecond || run.timeoutWait > run.elapsed {
		t.Errorf("waited %s of %s", run.timeoutWait, run.elapsed)
	}
	return run
}

// The go command prints the directory, so it is checked before it is removed.
func TestRemoveGoWorkDir(t *testing.T) {
	parent, other := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", other)
	t.Setenv("TMP", other)
	for _, tc := range []struct {
		gotmpdir, dir string
		removed       bool
	}{
		{parent, filepath.Join(parent, "go-build123"), true},
		{parent + string(filepath.Separator), filepath.Join(parent, "go-build4"), true},
		{"", filepath.Join(other, "go-build123"), true},
		{parent, filepath.Join(other, "go-build123"), false},
		{"", filepath.Join(parent, "go-build123"), false},
		{parent, filepath.Join(parent, "go-build"), false},
		{parent, filepath.Join(parent, "go-build-mine"), false},
		{parent, filepath.Join(parent, "go-build12", "go-build3"), false},
		{parent, parent, false},
	} {
		if err := os.MkdirAll(filepath.Join(tc.dir, "b001"), 0700); err != nil {
			t.Fatal(err)
		}
		s := session{env: goEnvironment{GOTMPDIR: tc.gotmpdir}}
		s.removeGoWorkDir(tc.dir)
		if _, err := os.Stat(tc.dir); os.IsNotExist(err) != tc.removed {
			t.Errorf("GOTMPDIR %q, %s: %v, want removed: %t", tc.gotmpdir, tc.dir, err, tc.removed)
		}
	}
	(&session{}).removeGoWorkDir("")
}

// Only the test binary itself can report that it used up its limit: neither the build
// nor the timeout of a nested go test counts.
func TestLimitUsedUp(t *testing.T) {
	const limit = 5 * time.Second
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		limit string
		after time.Duration // since the tests started, after a build of a minute
		want  bool
	}{
		"used up":              {"5s", limit, true},
		"used up with a delay": {"5s", limit + time.Second, true},
		"nested, early":        {"1s", time.Second, false},
		"nested, late":         {"1s", limit + time.Second, false},
		"same limit, early":    {"5s", limit - time.Millisecond, false},
	} {
		o := &commandOutput{}
		fmt.Fprintf(o, `{"ImportPath":"","Action":"build-output","Output":"WORK=/tmp/go-build1\n"}`+"\n")
		tests := start.Add(time.Minute)
		fmt.Fprintf(o, `{"Time":%q,"Action":"start","Package":"p"}`+"\n", tests.Format(time.RFC3339Nano))
		fmt.Fprintf(o, `{"Time":%q,"Action":"run","Package":"p","Test":"TestA"}`+"\n", tests.Format(time.RFC3339Nano))
		end := tests.Add(tc.after)
		fmt.Fprintf(o, `{"Time":%q,"Action":"output","Package":"p","Test":"TestA","Output":"panic: test timed out after %s\n"}`+"\n", end.Format(time.RFC3339Nano), tc.limit)
		run := commandResult{limitPanics: o.limitPanics}
		if got := run.usedUp("p", limit); got != tc.want {
			t.Errorf("%s: used up = %t, want %t", name, got, tc.want)
		}
		if run.usedUp("q", limit) {
			t.Errorf("%s: another package used up the limit", name)
		}
		if got := o.timeoutWait(end.Sub(start), o.observedElapsed(end)); got != tc.after {
			t.Errorf("%s: waited %s, want %s without the build", name, got, tc.after)
		}
		if o.workDir != "/tmp/go-build1" || strings.Contains(o.detail(), "WORK=") {
			t.Errorf("%s: directory %q, detail %q", name, o.workDir, o.detail())
		}
	}
	build := &commandOutput{}
	fmt.Fprintln(build, "WORK=/tmp/go-build2") // before Go 1.24
	if got := build.timeoutWait(time.Minute, nil); got != 0 || build.workDir != "/tmp/go-build2" || build.detail() != "" {
		t.Errorf("a build that was too slow waited %s for tests; directory %q, detail %q", got, build.workDir, build.detail())
	}
	direct := &commandOutput{direct: true, began: time.Now().Add(-limit)}
	fmt.Fprintln(direct, "panic: test timed out after 5s")
	if run := (commandResult{limitPanics: direct.limitPanics}); !run.usedUp("", limit) || run.usedUp("", limit+time.Minute) {
		t.Errorf("test binary: %+v", direct.limitPanics)
	}
}

// Runs that shorten limits share their verdicts, whatever the number of workers, but not
// with runs that do not.
func TestVerdictKey(t *testing.T) {
	key := func(jobs int, explicit bool, recheck string) string {
		return (&session{cfg: Config{Jobs: jobs, TimeoutRecheck: recheck}, explicitTimeout: explicit}).verdictKey("baseline")
	}
	shortened, whole := key(4, false, TimeoutRecheckSerial), key(1, false, TimeoutRecheckSerial)
	if shortened == whole || shortened != key(8, false, TimeoutRecheckSerial) || shortened != key(2, false, TimeoutRecheckJoint) {
		t.Errorf("--jobs 4: %q, --jobs 1: %q", shortened, whole)
	}
	for _, other := range []string{key(4, true, TimeoutRecheckSerial), key(1, true, TimeoutRecheckSerial), key(4, false, TimeoutRecheckNone)} {
		if other != whole {
			t.Errorf("without shorter limits: %q, want %q", other, whole)
		}
	}
}

func TestTimeoutKillDetail(t *testing.T) {
	for want, tests := range map[string][]string{
		"killed by timeout":                                         nil,
		"killed by timeout (hanging: TestA)":                        {"TestA"},
		"killed by timeout (hanging: TestA, TestB, TestC, +1 more)": {"TestA", "TestB", "TestC", "TestD"},
	} {
		f := Finding{Status: "timeout", Detail: "output", Tests: tests}
		f.killByTimeout()
		if f.Status != "killed" || f.Detail != want || !isTimeoutKill(f) {
			t.Errorf("%q: %+v, recognized: %t", tests, f, isTimeoutKill(f))
		}
		// An unconfirmed kill by timeout must never be saved, whatever its detail says.
		if cacheableResult(jobResult{finding: f}, false) || !cacheableResult(jobResult{finding: f}, true) {
			t.Errorf("%q: saved without confirmation, or not at all", want)
		}
	}
}

func TestTimeoutWaits(t *testing.T) {
	start := time.Now()
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	var waits timeoutWaits
	for _, span := range [][2]int{{20, 25}, {0, 10}, {5, 12}, {6, 8}} {
		waits.add(at(span[0]), at(span[1]))
	}
	if got := waits.total(); got != 17*time.Second {
		t.Errorf("total = %s, want 17s", got)
	}
	for _, tc := range []struct {
		waited, total time.Duration
		explicit      bool
		shortened     bool
		want          string
	}{
		{10 * time.Second, 20 * time.Second, false, true, "note: waiting for timeouts took 10s of 20s (limit 25.1s per test package, adaptive, and shorter for single tests that hang); pass a lower --timeout"},
		{10 * time.Second, 20 * time.Second, false, false, "note: waiting for timeouts took 10s of 20s (limit 25.1s per test package, adaptive); pass a lower --timeout"},
		{30 * time.Second, 100 * time.Second, true, false, "note: waiting for timeouts took 30s of 1m40s (limit 25.1s per test package, from --timeout); pass a lower --timeout"},
		{9 * time.Second, 10 * time.Second, false, true, ""},
		{29 * time.Second, 100 * time.Second, false, true, ""},
		{0, 0, false, true, ""},
	} {
		if got := timeoutNote(tc.waited, tc.total, 25100*time.Millisecond, tc.explicit, tc.shortened); (got == "") != (tc.want == "") || !strings.HasPrefix(got, tc.want) || strings.Contains(got, "\n") {
			t.Errorf("%v of %v: %q, want %q", tc.waited, tc.total, got, tc.want)
		}
	}
	quiet := session{timeoutWaits: &waits}
	quiet.noteTimeoutWaits(20 * time.Second) // no writer with --quiet
	var warn strings.Builder
	quiet.cfg.Warn = &warn
	quiet.noteTimeoutWaits(20 * time.Second)
	if strings.Count(warn.String(), "\n") != 1 || strings.Contains(warn.String(), "single tests") {
		t.Errorf("printed %q, want one line for --jobs 0", &warn)
	}
	// Only the time of the tests counts, not that of the build before them.
	built := session{timeoutWaits: &timeoutWaits{}}
	built.recordTestResult(commandResult{kind: "timeout", elapsed: time.Minute, timeoutWait: 10 * time.Second})
	built.recordTestResult(commandResult{kind: "timeout", elapsed: time.Minute})
	if got := built.timeoutWaits.total(); got != 10*time.Second {
		t.Errorf("waited %s, want 10s", got)
	}
}

// Weigh calls hook only if its guard is removed, so a test decides what the mutant does.
const hookSource = `package hang

var hook = func() {}

func Weigh(n int) int {
	if n < 0 {
		return 0
	}
	hook()
	return 0
}
`

// The boundary mutant of Weigh(0) calls hook here.
const hookComparison = `package hang

var hook = func() {}

func Weigh(n int) bool {
	if n > 0 {
		hook()
		return true
	}
	return false
}
`

// TestFirst counts the runs of the whole package: the two baselines, the parallel phase,
// and the recheck, unless a focused run confirmed the timeout.
const countRuns = `
var first = false

func TestFirst(t *testing.T) {
	first = true
	runs, err := os.OpenFile(RUNS, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer runs.Close()
	if _, err := runs.WriteString("run\n"); err != nil {
		t.Fatal(err)
	}
}
`

func TestFocusedTimeoutRecheck(t *testing.T) {
	skipSlowInShort(t)
	const hangs = "\nfunc TestHangs(t *testing.T) {\n\thook = func() { select {} }\n\tWeigh(-1)\n}\n"
	const slow = "\nfunc TestSlow(t *testing.T) { time.Sleep(3 * time.Second) }\n"
	for name, tc := range map[string]struct {
		tests     string
		status    string
		detail    string
		packageAt int // runs of the whole package, starting with the first replay
		quick     bool
	}{
		"hangs alone": {tests: hangs + slow, status: "killed", detail: "killed by timeout (hanging: TestHangs)", packageAt: 1, quick: true},
		"subtest hangs": {tests: "\nfunc TestHangs(t *testing.T) {\n\tt.Run(\"sub\", func(t *testing.T) {\n\t\thook = func() { select {} }\n\t\tWeigh(-1)\n\t})\n}\n" + slow,
			status: "killed", detail: "killed by timeout (hanging: TestHangs/sub)", packageAt: 1, quick: true},
		// The focused run passes, which must not hide the hang.
		"hangs after another test": {tests: strings.Replace(hangs, "select {}", "if first { select {} }", 1),
			status: "killed", detail: "killed by timeout (hanging: TestHangs)", packageAt: 2},
		"fails alone": {tests: strings.Replace(hangs, "select {}", "if first { select {} }; t.Error()", 1),
			status: "killed", detail: "killed by timeout (hanging: TestHangs)", packageAt: 2},
		// The first run of the mutant takes too long, as under load. Alone the test never
		// ends, also without the mutant, which says nothing about it.
		"needs another test": {tests: `
func TestHangs(t *testing.T) {
	if !first {
		select {}
	}
	hook = func() {
		if marker, err := os.OpenFile(RUNS+".slow", os.O_CREATE|os.O_EXCL, 0600); err == nil {
			marker.Close()
			time.Sleep(time.Minute)
		}
	}
	Weigh(-1)
}
`, status: "survived", packageAt: 2},
		// Without the mutant the test passes alone, but it checks nothing there.
		"skips alone": {tests: `
func TestHangs(t *testing.T) {
	hook = func() {
		if marker, err := os.OpenFile(RUNS+".slow", os.O_CREATE|os.O_EXCL, 0600); err == nil {
			marker.Close()
			time.Sleep(time.Minute)
		}
		if !first {
			select {}
		}
	}
	Weigh(-1)
	if !first {
		t.Skip()
	}
}
`, status: "survived", packageAt: 2},
		// Alone a nested go test exceeds a limit of its own, when most of the one of the
		// focused run is over.
		"nested timeout alone": {tests: `
func TestHangs(t *testing.T) {
	hook = func() {
		if marker, err := os.OpenFile(RUNS+".slow", os.O_CREATE|os.O_EXCL, 0600); err == nil {
			marker.Close()
			time.Sleep(time.Minute)
		}
		if !first {
			time.Sleep(flag.Lookup("test.timeout").Value.(flag.Getter).Get().(time.Duration) / 100 * 92)
			os.Stdout.WriteString("panic: test timed out after 1s\n")
			t.Error()
		}
	}
	Weigh(-1)
}
`, status: "survived", packageAt: 2},
		"slow only once": {tests: `
func TestHangs(t *testing.T) {
	hook = func() {
		if marker, err := os.OpenFile(RUNS+".slow", os.O_CREATE|os.O_EXCL, 0600); err == nil {
			marker.Close()
			time.Sleep(time.Minute)
		}
	}
	Weigh(-1)
}
`, status: "survived", packageAt: 2},
	} {
		for _, kind := range []string{"probe", "source", "comparison"} {
			t.Run(name+","+kind, func(t *testing.T) {
				t.Parallel()
				dir, runs := t.TempDir(), filepath.Join(t.TempDir(), "runs")
				fixture(t, dir, "go.mod", "module example.org/hang\n\ngo 1.26.0\n")
				source, tests, baselines := hookSource, tc.tests, 2
				if !strings.Contains(tests, "TestSlow") {
					// Otherwise the limit of the package can be as short as the one of the test.
					tests += "\nfunc TestSlow(t *testing.T) { time.Sleep(time.Second) }\n"
				}
				cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 4, Rules: []string{"guard-outcome"}, KilledFindings: true}
				switch kind {
				case "source":
					cfg.SourceOnly, baselines = true, 1
				case "comparison":
					source, tests, cfg.Rules = hookComparison, strings.ReplaceAll(tests, "Weigh(-1)", "Weigh(0)"), []string{"boundary"}
				}
				fixture(t, dir, "hang.go", source)
				fixture(t, dir, "hang_test.go", "package hang\n\nimport (\n\t\"flag\"\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _, _ = time.Now, flag.Lookup\n"+
					strings.ReplaceAll(countRuns+tests, "RUNS", fmt.Sprintf("%q", runs)))
				var warn strings.Builder
				cfg.Warn = &warn
				report, err := Run(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				if len(report.Findings) != 1 || report.Incomplete != 0 {
					t.Fatalf("findings: %+v", report.Findings)
				}
				f := report.Findings[0]
				if tc.status == "survived" {
					if report.Survived != 1 || report.TimedOut != 0 || len(f.Tests) != 0 {
						t.Errorf("a mutant without effect got %+v", f)
					}
				} else if want := strings.TrimSuffix(strings.TrimPrefix(tc.detail, "killed by timeout (hanging: "), ")"); f.Status != tc.status || f.Detail != tc.detail || !slices.Equal(f.Tests, []string{want}) || report.TimedOut != 1 {
					t.Errorf("%d timed out, %+v", report.TimedOut, f)
				}
				data, err := os.ReadFile(runs)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Count(string(data), "\n") - baselines; got != tc.packageAt {
					t.Errorf("the whole package ran %d time(s) with the mutant, want %d", got, tc.packageAt)
				}
				// The limit of the package is at least 20s, the one of the test about 5s.
				if tc.quick && report.Timings.Probe+report.Timings.Source+report.Timings.Recheck > 30 {
					t.Errorf("waited like for the whole package: %+v", *report.Timings)
				}
				// Both waits take at least 5s, which is a large share unless the machine is busy.
				if tc.quick && report.Timings.Total < 30 && !strings.Contains(warn.String(), "waiting for timeouts took") {
					t.Errorf("no note about timeouts:\n%s", &warn)
				}
				t.Logf("evaluation %.1fs, recheck %.1fs, total %.1fs", report.Timings.Probe+report.Timings.Source, report.Timings.Recheck, report.Timings.Total)
			})
		}
	}
}

// slowsDown makes TestHangs take 7s with the mutant of hookSource: longer than its own
// limit of about 5s, but shorter than the one of the package, at least 12.5s.
const slowsDown = `package hang

import (
	"testing"
	"time"
)

func TestHangs(t *testing.T) {
	hook = func() { time.Sleep(7 * time.Second) }
	Weigh(ARGUMENT)
}

func TestSlow(t *testing.T) { time.Sleep(1500 * time.Millisecond) }
`

// A run that shortens limits and one that does not can disagree. Neither may take over
// the verdict of the other from the checkpoint, and --audit has to use the same limit as
// the run it checks.
func TestShortenedLimitsInCheckpoints(t *testing.T) {
	skipSlowInShort(t)
	type step struct{ jobs, killed, resumed, audited int }
	for name, steps := range map[string][]step{
		"parallel first": {{2, 1, 0, 1}, {1, 0, 0, 0}, {4, 1, 1, 1}},
		"serial first":   {{1, 0, 0, 0}, {2, 1, 0, 0}, {1, 0, 1, 0}},
	} {
		for _, kind := range []string{"probe", "comparison"} {
			t.Run(name+","+kind, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				cfg := Config{Dir: dir, Patterns: []string{"."}, KilledFindings: true, Rules: []string{"guard-outcome"}, Checkpoint: filepath.Join(t.TempDir(), "run.jsonl")}
				source, argument := hookSource, "-1"
				if kind == "comparison" {
					source, argument, cfg.Rules = hookComparison, "0", []string{"boundary"}
				}
				fixture(t, dir, "go.mod", "module example.org/hang\n\ngo 1.26.0\n")
				fixture(t, dir, "hang.go", source)
				fixture(t, dir, "hang_test.go", strings.ReplaceAll(slowsDown, "ARGUMENT", argument))
				for _, step := range steps {
					cfg.Jobs, cfg.Audit = step.jobs, step.audited
					report, err := Run(t.Context(), cfg)
					if err != nil {
						t.Fatal(err)
					}
					if report.Killed != step.killed || report.TimedOut != step.killed || report.Survived != 1-step.killed || report.Resumed != step.resumed || report.Audited != step.audited || report.Incomplete != 0 {
						t.Errorf("%+v: %d killed, %d survived, %d resumed, %d audited, %d incomplete: %+v", step, report.Killed, report.Survived, report.Resumed, report.Audited, report.Incomplete, report.Findings)
					}
				}
			})
		}
	}
}

// Under load the mutant exceeds --timeout. Alone it ends within it, but not within the
// limit that its test would have without --timeout.
func TestExplicitTimeoutIsNotUndercut(t *testing.T) {
	skipSlowInShort(t)
	for _, sourceOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("source only %t", sourceOnly), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/hang\n\ngo 1.26.0\n")
			fixture(t, dir, "hang.go", hookSource)
			fixture(t, dir, "hang_test.go", strings.NewReplacer("ARGUMENT", "-1", "1500 * time.Millisecond", "time.Millisecond", `	"testing"`, `	"os"
	"testing"`, "hook = func() {", fmt.Sprintf(`hook = func() {
		if marker, err := os.OpenFile(%q, os.O_CREATE|os.O_EXCL, 0600); err == nil {
			marker.Close()
			time.Sleep(time.Minute)
		}
	`, filepath.Join(t.TempDir(), "slow"))).Replace(slowsDown))
			var warn strings.Builder
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 2, Rules: []string{"guard-outcome"}, SourceOnly: sourceOnly, KilledFindings: true, Warn: &warn,
				Timeout: 11 * time.Second, BaselineTimeout: time.Minute, BaselineTimeoutExplicit: true})
			if err != nil {
				t.Fatal(err)
			}
			if report.Survived != 1 || report.Killed != 0 || report.Incomplete != 0 {
				t.Errorf("%d survived, %d killed: %+v", report.Survived, report.Killed, report.Findings)
			}
			if !strings.Contains(warn.String(), "waiting for timeouts took") {
				t.Errorf("the mutant did not exceed --timeout in the parallel phase:\n%s", &warn)
			}
		})
	}
}

// Runs that were stopped early have not used up the limit of the package, so
// --timeout-recheck joint leaves them to the serial recheck.
func TestStoppedRunsAreNotConfirmedJointly(t *testing.T) {
	stopped := func(hung bool) sourceResult {
		return sourceResult{jobResult: jobResult{finding: Finding{Status: "timeout"}, timedOutPkg: "p", stoppedHung: hung}}
	}
	pkgs, timeouts := jointCandidates([]sourceResult{stopped(true), stopped(false), stopped(true), stopped(false)})
	if !slices.Equal(pkgs, []string{"p"}) || !slices.Equal(timeouts["p"], []int{1, 3}) {
		t.Errorf("candidates: %q, %v", pkgs, timeouts)
	}
	skipSlowInShort(t)
	if runtime.GOMAXPROCS(0) < 4 {
		t.Skip("joint runs need four processors")
	}
	for _, sourceOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("source only %t", sourceOnly), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/hang\n\ngo 1.26.0\n")
			fixture(t, dir, "hang.go", hookSource+"\nfunc Second(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\thook()\n\treturn 0\n}\n")
			fixture(t, dir, "hang_test.go", "package hang\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestHangs(t *testing.T) {\n\thook = func() { select {} }\n\tWeigh(-1)\n\tSecond(-1)\n}\n\nfunc TestSlow(t *testing.T) { time.Sleep(400 * time.Millisecond) }\n")
			var warn strings.Builder
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 4, Rules: []string{"guard-outcome"}, SourceOnly: sourceOnly, TimeoutRecheck: TimeoutRecheckJoint, ControlSlack: time.Minute, KilledFindings: true, Warn: &warn})
			if err != nil {
				t.Fatal(err)
			}
			if report.TimedOut != 2 || report.Incomplete != 0 || strings.Contains(warn.String(), "side by side") {
				t.Errorf("%d timed out: %+v\n%s", report.TimedOut, report.Findings, &warn)
			}
		})
	}
}
