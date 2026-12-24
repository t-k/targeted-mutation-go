package campaign

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestCanBuildEarly(t *testing.T) {
	with := func(change func(*session)) *session {
		s := &session{cfg: Config{Jobs: 2}, sites: []*target.Site{{}}, testPackages: []target.Package{{Path: "p"}}}
		change(s)
		return s
	}
	if !with(func(*session) {}).canBuildEarly(true) {
		t.Error("one test package with --jobs 2 and --timeout has to qualify")
	}
	if with(func(*session) {}).canBuildEarly(false) {
		t.Error("an adaptive timeout must be measured without a compiler next to the tests")
	}
	for name, change := range map[string]func(*session){
		"--jobs 1":       func(s *session) { s.cfg.Jobs = 1 },
		"no probes":      func(s *session) { s.sites = nil },
		"two packages":   func(s *session) { s.testPackages = append(s.testPackages, target.Package{Path: "q"}) },
		"previous tests": func(s *session) { s.weakenedActive = true },
		"virtual":        func(s *session) { s.virtualDirs = map[string]string{"p": "/tmp"} },
	} {
		if with(change).canBuildEarly(true) {
			t.Errorf("%s: the build has to wait for the ordinary baseline", name)
		}
	}
}

// Only a baseline that passes counts next to the build; otherwise a run without
// the build decides.
func TestBaselineBesideTheBuild(t *testing.T) {
	for name, tc := range map[string]struct {
		beside, alone string
		cancel        bool
		want          string
		wantRuns      int
		wantWarning   bool
	}{
		"passes":                 {beside: "passed", want: "passed", wantRuns: 1},
		"load":                   {beside: "timeout", alone: "passed", want: "passed", wantRuns: 2, wantWarning: true},
		"test failure is final":  {beside: "failed", alone: "passed", want: "failed", wantRuns: 1},
		"fails always":           {beside: "failed", alone: "failed", want: "failed", wantRuns: 1},
		"build out of memory":    {beside: "build-error", alone: "passed", want: "passed", wantRuns: 2, wantWarning: true},
		"does not build":         {beside: "build-error", alone: "build-error", want: "build-error", wantRuns: 2},
		"passes, then would not": {beside: "passed", alone: "build-error", want: "passed", wantRuns: 1},
		"campaign cancelled":     {beside: "cancelled", alone: "passed", cancel: true, want: "cancelled", wantRuns: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			buildCtx, stopBuild := context.WithCancel(ctx)
			build := &earlyBuild{cancel: stopBuild, done: make(chan struct{})}
			go func() {
				<-buildCtx.Done()
				time.Sleep(20 * time.Millisecond) // the compiler takes a moment to end
				close(build.done)
			}()
			defer build.stop()
			var jobs []int
			var warn bytes.Buffer
			got := build.baselineBeside(ctx, 4, func(n int) commandResult {
				jobs = append(jobs, n)
				if len(jobs) == 1 {
					if tc.cancel {
						cancel()
					}
					return commandResult{kind: tc.beside}
				}
				select {
				case <-build.done:
				default:
					t.Error("the second baseline runs next to the build")
				}
				return commandResult{kind: tc.alone}
			}, &warn)
			if got.kind != tc.want || !slices.Equal(jobs, []int{3, 4}[:tc.wantRuns]) {
				t.Errorf("%q after runs with jobs %v, want %q after %d", got.kind, jobs, tc.want, tc.wantRuns)
			}
			if warned := strings.Contains(warn.String(), "passed alone"); warned != tc.wantWarning {
				t.Errorf("warning %q, want one: %t", &warn, tc.wantWarning)
			}
		})
	}
}

// The early build may read a file while a test of the ordinary baseline has changed it.
// Its binary then fails the instrumented baseline, and a new one decides.
func TestStaleEarlyBuildIsRepeated(t *testing.T) {
	skipSlowInShort(t)
	const pkg = "example.org/stale"
	for name, tc := range map[string]struct {
		during, after string // the embedded file during the early build and after it
		wantKind      string // of the baseline failure
		wantRepeat    bool
	}{
		"unchanged":            {during: "good", after: "good"},
		"other verdict":        {during: "bad", after: "good", wantRepeat: true},
		"other subtests":       {during: "good more", after: "good", wantRepeat: true},
		"fails with both":      {during: "bad", after: "worse", wantRepeat: true, wantKind: "failed"},
		"subtests of neither":  {during: "good more", after: "good less", wantRepeat: true, wantKind: "inventory-mismatch"},
		"does not build again": {during: "bad", after: "", wantRepeat: true, wantKind: "build-error"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module "+pkg+"\n\ngo 1.26.0\n")
			fixture(t, dir, "stale.go", "package stale\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar data string\n")
			fixture(t, dir, "stale_test.go", "package stale\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc TestData(t *testing.T) {\n\tif !strings.HasPrefix(data, \"good\") {\n\t\tt.Fatal(data)\n\t}\n\tfor _, name := range strings.Fields(data) {\n\t\tt.Run(name, func(*testing.T) {})\n\t}\n}\n")
			fixture(t, dir, "data.txt", tc.during)
			env, err := environment(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			var warn bytes.Buffer
			s := &session{cfg: Config{Dir: dir, Jobs: 2, Timeout: time.Minute, BuildTimeout: 5 * time.Minute, Warn: &warn}, env: env, scratch: t.TempDir(),
				testPackages: []target.Package{{Path: pkg, Dir: dir}}, killGraceStats: &killGraceCounter{}}
			early := s.startEarlyBuild(t.Context())
			defer early.stop()
			s.early = early
			if !early.ready() {
				t.Fatal(early.err)
			}
			if err := os.Remove(filepath.Join(dir, "data.txt")); err != nil {
				t.Fatal(err)
			}
			if tc.after != "" {
				fixture(t, dir, "data.txt", tc.after)
			}
			if s.overlay, err = s.instrumentedOverlay(); err != nil {
				t.Fatal(err)
			}
			base := commandResult{packages: map[string]string{pkg: "pass"}, inventory: map[string][]string{pkg: {"run:TestData", "run:TestData/good", "pass:TestData/good", "pass:TestData"}}}
			var report Report
			err = s.prepare(t.Context(), base, time.Minute, &report)
			if tc.wantKind == "" {
				if err != nil || report.BaselineFailure != nil || !slices.Contains(s.consumers[0].tests, "pass:TestData/good") {
					t.Errorf("%v, %+v, tests %q", err, report.BaselineFailure, s.consumers[0].tests)
				}
			} else if bf := report.BaselineFailure; err == nil || bf == nil || bf.Phase != "instrumented" || bf.Kind != tc.wantKind {
				t.Errorf("%v, %+v, want %s", err, bf, tc.wantKind)
			}
			if repeated := s.early == nil; repeated != tc.wantRepeat {
				t.Errorf("built again: %t, want %t", repeated, tc.wantRepeat)
			}
			if warned := strings.Contains(warn.String(), "passed with a new one"); warned != (tc.wantRepeat && tc.wantKind == "") {
				t.Errorf("warning %q", &warn)
			}
		})
	}
}

const orderSource = "package order\n\nfunc Big(x int) bool { return x > 5 }\n\nfunc Small(x int) bool { return x < 3 }\n"

func orderFixture(t *testing.T, tests string) string {
	t.Helper()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/order\n\ngo 1.26.0\n")
	fixture(t, dir, "order.go", orderSource)
	fixture(t, dir, "order_test.go", "package order\n\nimport (\n\t\"net\"\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _, _, _ = os.Args, time.Now, net.Listen\n\n"+
		"func ordinary() bool { return os.Getenv(\"TMT_GO_TRACE\") == \"\" }\n\nfunc mutated() bool { return os.Getenv(\"TMT_GO_MUTATION\") != \"\" }\n\n"+tests)
	return dir
}

// A campaign that builds next to the ordinary baseline reports what --jobs 1 does.
func TestEarlyBuildReportsLikeOneJob(t *testing.T) {
	skipSlowInShort(t)
	const bounds = "func TestBig(t *testing.T) {\n\tif Big(5) || !Big(100) {\n\t\tt.Fatal(\"big\")\n\t}\n\tSmall(1)\n}\n"
	one := func(cfg *Config) { cfg.Lines, cfg.Comparison = []string{"order.go:3"}, "negation" }
	for name, tc := range map[string]struct {
		tests               string
		change              func(*Config)
		wantPhase, wantKind string
		wantSurvived        int
		wantErr             bool
	}{
		"passes": {tests: bounds, wantSurvived: -1},
		"fails without probes": {
			tests:     bounds + "\nfunc TestOrdinary(t *testing.T) {\n\tif ordinary() {\n\t\tt.Fatal(\"only with probes\")\n\t}\n}\n",
			wantPhase: "ordinary", wantKind: "failed",
		},
		"other tests with probes": {
			tests:     bounds + "\nfunc TestOrdinary(t *testing.T) {\n\tif ordinary() {\n\t\tt.Run(\"plain\", func(*testing.T) {})\n\t}\n}\n",
			wantPhase: "instrumented", wantKind: "inventory-mismatch",
		},
		"selected subtest only without probes": {
			tests:     "func TestParent(t *testing.T) {\n\tBig(1)\n\tif ordinary() {\n\t\tt.Run(\"leaf\", func(*testing.T) {})\n\t}\n}\n",
			change:    func(cfg *Config) { cfg.TestRun = "TestParent/leaf" },
			wantPhase: "instrumented", wantKind: "inventory-mismatch",
		},
		"does not build": {tests: bounds + "\nvar _ = os.Args + 1\n", wantPhase: "ordinary", wantKind: "build-error"},
		"skips without probes": {
			tests:        "func TestSkip(t *testing.T) {\n\tBig(1)\n\tif ordinary() {\n\t\tt.Skip()\n\t}\n}\n",
			change:       func(cfg *Config) { cfg.RequireTests = true },
			wantSurvived: -1, wantErr: true,
		},
		// The only candidate fails if anything else holds the file.
		"one candidate and a shared file": {
			change: one, wantSurvived: 1,
			tests: `func TestCollides(t *testing.T) {
	const marker = "order.lock"
	Big(100)
	if ordinary() {
		os.WriteFile(marker, nil, 0600)
		time.Sleep(time.Second)
		os.Remove(marker)
		return
	}
	for range 10 {
		if _, err := os.Stat(marker); mutated() && err == nil {
			t.Fatal("another test process holds the file")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
`},
		// A replay would leave what the ordinary baseline needs.
		"replays would repair the baseline": {
			wantPhase: "ordinary", wantKind: "failed",
			tests: bounds + `
func TestNeedsFile(t *testing.T) {
	const left = "left-by-replay"
	if mutated() {
		os.WriteFile(left, nil, 0600)
	}
	for range 40 {
		if _, err := os.Stat(left); err == nil || !ordinary() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("nobody wrote the file")
}
`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run := func(jobs int) (Report, error) {
				cfg := Config{Dir: orderFixture(t, tc.tests), Patterns: []string{"."}, Jobs: jobs, KilledFindings: true, Timeout: time.Minute}
				if tc.change != nil {
					tc.change(&cfg)
				}
				return Run(t.Context(), cfg)
			}
			serial, serialErr := run(1)
			early, earlyErr := run(3)
			if (serialErr == nil) != (earlyErr == nil) || serial.Evaluation != early.Evaluation {
				t.Fatalf("--jobs 1: %q, %v\n--jobs 3: %q, %v", serial.Evaluation, serialErr, early.Evaluation, earlyErr)
			}
			if tc.wantKind != "" {
				for _, report := range []Report{serial, early} {
					if bf := report.BaselineFailure; bf == nil || bf.Phase != tc.wantPhase || bf.Kind != tc.wantKind {
						t.Errorf("failure %+v, want %s %s", bf, tc.wantPhase, tc.wantKind)
					}
					if len(report.Findings) != 0 || report.Killed+report.Survived+report.Replays != 0 {
						t.Errorf("a failed baseline reports verdicts: %+v", report)
					}
				}
				return
			}
			if (serialErr != nil) != tc.wantErr {
				t.Fatal(serialErr)
			}
			if tc.wantSurvived >= 0 && (early.Survived != tc.wantSurvived || early.Killed != 0) {
				t.Errorf("%d survived and %d killed, want %d and 0", early.Survived, early.Killed, tc.wantSurvived)
			}
			serial.Timings, early.Timings = nil, nil
			serial.WorkspaceDirs, early.WorkspaceDirs = nil, nil
			if !reflect.DeepEqual(serial, early) {
				t.Errorf("the reports differ\n--jobs 1: %+v\n--jobs 3: %+v", serial, early)
			}
		})
	}
}

// The adaptive limit follows the ordinary tests even if the probes slow them down.
func TestAdaptiveTimeoutFollowsTheOrdinaryBaseline(t *testing.T) {
	skipSlowInShort(t)
	for _, jobs := range []int{1, 3} {
		t.Run(fmt.Sprintf("jobs-%d", jobs), func(t *testing.T) {
			t.Parallel()
			// 5s plus five times the ordinary run ends long before the mutant does; five
			// times the instrumented run would not.
			dir := orderFixture(t, "func TestSlow(t *testing.T) {\n\tBig(100)\n\tif mutated() {\n\t\ttime.Sleep(30 * time.Second)\n\t} else if !ordinary() {\n\t\ttime.Sleep(6 * time.Second)\n\t}\n}\n")
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: jobs, Lines: []string{"order.go:3"}, Comparison: "negation"})
			if err != nil {
				t.Fatal(err)
			}
			if report.TimedOut != 1 || report.Survived != 0 {
				t.Errorf("%d timed out and %d survived, want 1 and 0", report.TimedOut, report.Survived)
			}
		})
	}
}

// Until the ordinary baseline passes, the checkpoint keeps the state of the last run.
func TestCheckpointWaitsForTheOrdinaryBaseline(t *testing.T) {
	skipSlowInShort(t)
	for name, cancelled := range map[string]bool{"baseline fails": false, "campaign cancelled": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// State outside the module, so the fingerprint does not see it.
			state := t.TempDir()
			breaks, running, evaluated := filepath.Join(state, "break"), filepath.Join(state, "running"), filepath.Join(state, "evaluated")
			dir := orderFixture(t, fmt.Sprintf(`func TestBig(t *testing.T) {
	if mutated() {
		os.WriteFile(%q, nil, 0600)
	}
	if Big(5) || !Big(100) {
		t.Fatal("big")
	}
	if _, err := os.Stat(%q); err == nil && ordinary() {
		os.WriteFile(%q, nil, 0600)
		time.Sleep(2 * time.Second)
		t.Fatal("broken")
	}
}
`, evaluated, breaks, running))
			cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 3, Timeout: time.Minute, KilledFindings: true, Checkpoint: filepath.Join(state, "run.jsonl")}
			first, err := Run(t.Context(), cfg)
			if err != nil || first.Killed == 0 {
				t.Fatalf("%+v, %v", first, err)
			}
			before, err := os.ReadFile(cfg.Checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(evaluated); err != nil {
				t.Fatal(err)
			}
			fixture(t, state, "break", "")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelled {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(running); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			second, err := Run(ctx, cfg)
			if err == nil || second.Killed+second.Survived != 0 || len(second.Findings) != 0 {
				t.Errorf("verdicts without a baseline: %+v, %v", second, err)
			}
			if _, err := os.Stat(evaluated); err == nil {
				t.Error("a candidate ran before the baseline passed")
			}
			if after, err := os.ReadFile(cfg.Checkpoint); err != nil || !bytes.Equal(before, after) {
				t.Errorf("the checkpoint changed (%v):\n%s", err, bytes.TrimPrefix(after, before))
			}
			rendered, err := Run(t.Context(), Config{Dir: dir, ReportOnly: true, KilledFindings: true, Checkpoint: cfg.Checkpoint})
			if err != nil || rendered.Interrupted || rendered.Killed != first.Killed || rendered.Survived != first.Survived {
				t.Errorf("--report-only shows %+v, %v; the last complete run was %+v", rendered, err, first)
			}
		})
	}
}

// The checkpoint of --jobs 1 serves a campaign that builds early.
func TestEarlyBuildSharesCheckpoints(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := orderFixture(t, "func TestBig(t *testing.T) {\n\tif Big(5) || !Big(100) {\n\t\tt.Fatal(\"big\")\n\t}\n}\n")
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Timeout: time.Minute, Checkpoint: filepath.Join(t.TempDir(), "run.jsonl")}
	first, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Jobs = 3
	second, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replays == 0 || second.Replays != 0 || second.Resumed != first.Replays || second.Killed != first.Killed || second.Survived != first.Survived {
		t.Errorf("first run %+v\nsecond run %+v", first, second)
	}
}
