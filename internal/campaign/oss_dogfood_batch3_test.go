package campaign

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

// F-07: only the last of many tests produces the distinguishing value. Trying
// the tests one by one stopped after 32 of them.
func TestBatch3SuggestionsReachTheLastTest(t *testing.T) {
	skipSlowInShort(t)
	for name, tc := range map[string]struct {
		tests func(count int) string
		want  string
	}{
		"top-level": {want: "TestCase59", tests: func(count int) string {
			var b strings.Builder
			for i := range count {
				fmt.Fprintf(&b, "func TestCase%02d(t *testing.T) { _ = Limit(%d) }\n", i, 1+9*(i/(count-1)))
			}
			return b.String()
		}},
		"subtests": {want: "TestTable/case59", tests: func(count int) string {
			return fmt.Sprintf("func TestTable(t *testing.T) {\n\tfor i := range %d {\n\t\tt.Run(fmt.Sprintf(\"case%%02d\", i), func(t *testing.T) { _ = Limit(1 + 9*(i/%d)) })\n\t}\n}\n", count, count-1)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/many\n\ngo 1.26.0\n")
			fixture(t, dir, "limit.go", "package many\n\nfunc Limit(n int) bool { return n >= 10 }\n")
			fixture(t, dir, "limit_test.go", "package many\n\nimport (\n\t\"fmt\"\n\t\"testing\"\n)\n\nvar _ = fmt.Sprint\n\n"+tc.tests(60))
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Comparison: "boundary", SuggestAssertions: true})
			if err != nil {
				t.Fatal(err)
			}
			gaps := 0
			for _, f := range report.Findings {
				if f.Status != "assertion-gap" {
					continue
				}
				gaps++
				if !slices.Equal(f.Tests, []string{tc.want}) || strings.Contains(f.Detail, "incomplete") || f.Witness == nil || !f.Witness.Verified {
					t.Errorf("tests %v, detail %q, witness %+v", f.Tests, f.Detail, f.Witness)
				}
			}
			if gaps == 0 {
				t.Fatalf("no assertion gap: %+v", report.Findings)
			}
		})
	}
}

// searchModel runs an assertionSearch over top-level tests without processes.
func searchModel(t *testing.T, names []string, infects func(string) bool, broken func(pattern string) bool, limit int, exhaustive *bool) (*assertionSearch, []string) {
	t.Helper()
	var found []string
	search := &assertionSearch{ctx: t.Context(), limit: limit}
	search.observe = func(pattern string, leaves []string) siteObservation {
		if len(pattern) > maxBatchPatternBytes {
			t.Fatalf("pattern of %d bytes", len(pattern))
		}
		switch {
		case broken != nil && broken(pattern):
			return siteUnconfirmed
		case slices.ContainsFunc(leaves, infects):
			return siteInfected
		}
		return siteClean
	}
	search.suggest = func(name string) siteObservation {
		if infects(name) {
			found = append(found, name)
			return siteInfected
		}
		return siteClean
	}
	if exhaustive != nil {
		search.exhaustive = *exhaustive
		search.scan(testTree(names), false)
	} else {
		search.run(testTree(names))
	}
	return search, found
}

func numberedTests(count int, format string) []string {
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf(format, i)
	}
	return names
}

// Halving must find exactly the tests that examining each one finds, also when
// batches fail for reasons of their own.
func TestBatch3AssertionSearchMissesNothing(t *testing.T) {
	names := numberedTests(7, "Test%d")
	halving := false
	for infected := range 1 << len(names) {
		infects := func(name string) bool { return infected&(1<<slices.Index(names, name)) != 0 }
		var want []string
		for _, name := range names {
			if infects(name) {
				want = append(want, name)
			}
		}
		for broken := range 3 {
			runs := 0
			search, found := searchModel(t, names, infects, func(string) bool {
				runs++
				return broken != 0 && runs%broken == 0
			}, 100, &halving)
			if !slices.Equal(found, want) || search.stopReason() != "" {
				t.Fatalf("infected %07b, broken %d: found %v, want %v (%s)", infected, broken, found, want, search.stopReason())
			}
		}
	}
}

func TestBatch3AssertionSearchCost(t *testing.T) {
	for _, count := range []int{33, 100, 500, 3151} {
		names := numberedTests(count, "TestSomethingWithALongishName%04d")
		for _, at := range []int{0, count / 3, count - 1} {
			search, found := searchModel(t, names, func(name string) bool { return name == names[at] }, nil, maxSuggestionTrials, nil)
			if !slices.Equal(found, []string{names[at]}) || search.stopReason() != "" {
				t.Errorf("%d tests, target %d: found %v after %d trials (%s)", count, at, found, search.trials, search.stopReason())
			}
		}
	}
	// Few enough tests are all examined, and a dense large suite is reported as
	// incomplete but not empty.
	names := numberedTests(maxSuggestionTrials, "Test%03d")
	if search, found := searchModel(t, names, func(string) bool { return true }, nil, maxSuggestionTrials, nil); len(found) != len(names) || search.stopReason() != "" {
		t.Errorf("found %d of %d (%s)", len(found), len(names), search.stopReason())
	}
	search, found := searchModel(t, numberedTests(500, "Test%03d"), func(string) bool { return true }, nil, maxSuggestionTrials, nil)
	if len(found) == 0 || search.trials != maxSuggestionTrials || !strings.Contains(search.stopReason(), "trial limit") {
		t.Errorf("found %v after %d trials (%s)", found, search.trials, search.stopReason())
	}
}

func TestBatch3TestTree(t *testing.T) {
	tree := testTree([]string{"TestA", "TestB/x", "TestB/y/1", "TestB/y/2", "TestC"})
	var leaves []string
	for _, node := range tree {
		leaves = append(leaves, node.leaves()...)
	}
	if len(tree) != 3 || !slices.Equal(leaves, []string{"TestA", "TestB/x", "TestB/y/1", "TestB/y/2", "TestC"}) || examinationCost(tree) != 7 {
		t.Fatalf("tree %+v, leaves %v, cost %d", tree, leaves, examinationCost(tree))
	}
	if got, _ := batchPattern(tree); got != "^(TestA|TestB|TestC)$" {
		t.Error(got)
	}
	if got, _ := batchPattern(tree[1].children[1].children); got != "^TestB$/^y$/^(1|2)$" {
		t.Error(got)
	}
}

func skipFixture(t *testing.T, flaky, limitBody string) string {
	t.Helper()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/skip\n\ngo 1.26.0\n")
	fixture(t, dir, "limit.go", "package skip\n\nfunc Limit(n int) bool { return n >= 10 }\n")
	skipFixtureTests(t, dir, flaky, limitBody)
	return dir
}

func skipFixtureTests(t *testing.T, dir, flaky, limitBody string) {
	t.Helper()
	nested, top := "", "func TestFlaky(t *testing.T) { t.Fatal(\"always fails\") }\n"
	if flaky == "subtest" {
		nested, top = "\tt.Run(\"flaky\", func(t *testing.T) { t.Fatal(\"always fails\") })\n", ""
	}
	fixture(t, dir, "limit_test.go", "package skip\n\nimport \"testing\"\n\nfunc TestLimit(t *testing.T) {\n\tt.Run(\"values\", func(t *testing.T) { "+limitBody+" })\n"+nested+"}\n\n"+top)
}

const strongLimitTest = `if !Limit(10) || Limit(9) || !Limit(11) { t.Fatal("limit") }`

// F-08: the excluded test must stay excluded in every kind of test run. Any run
// that forgets the flag fails, or has another inventory than the baseline.
func TestSkipTestPICT(t *testing.T) {
	skipSlowInShort(t)
	for _, row := range loadPICTTable(t, "skip-test.tsv", "Select", "Skip", "Mode", "Previous", "Jobs") {
		t.Run(strings.Join(row, " "), func(t *testing.T) {
			t.Parallel()
			selected, skip, mode, previous, jobs := row[0], row[1], row[2], row[3], row[4]
			dir := skipFixture(t, skip, strongLimitTest)
			cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, SourceOnly: mode == "source-only",
				SkipTest: map[string]string{"top-level": "^TestFlaky$", "subtest": "^TestLimit$/^flaky$"}[skip],
				TestRun:  map[string]string{"all": "", "top-level": "^Test(Limit|Flaky)$", "subtest": "^TestLimit$/^(values|flaky)$"}[selected]}
			if jobs == "2" {
				cfg.Jobs = 2
			}
			if previous == "changed-tests" {
				gitExec(t, dir, "init", "-q")
				gitExec(t, dir, "config", "user.name", "Test")
				gitExec(t, dir, "config", "user.email", "test@example.com")
				gitExec(t, dir, "add", ".")
				gitExec(t, dir, "commit", "-qm", "base")
				skipFixtureTests(t, dir, skip, "_, _, _ = Limit(9), Limit(10), Limit(11)")
				cfg.Since = "HEAD"
			}
			report, err := Run(t.Context(), cfg)
			if err != nil || report.Incomplete != 0 {
				t.Fatalf("%v, report %+v", err, report)
			}
			if previous == "changed-tests" {
				if report.WeakenedTests == 0 || report.WeakenedChecks == nil || report.WeakenedChecks.SkippedReason != "" {
					t.Errorf("the previous tests were not compared: %+v", report)
				}
			} else if report.Killed == 0 || report.Survived != 0 {
				t.Errorf("report %+v", report)
			}
		})
	}
}

func TestBatch3SkipTestIsNeededAndFingerprinted(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := skipFixture(t, "top-level", strongLimitTest)
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Checkpoint: filepath.Join(t.TempDir(), "campaign.jsonl")}
	if report, err := Run(t.Context(), cfg); err == nil || report.Evaluation != "baseline-failed" {
		t.Fatalf("the fixture must fail without --skip-test: %+v, %v", report, err)
	}
	cfg.CheckpointReset, cfg.SkipTest = true, "^TestFlaky$"
	if _, err := Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.CheckpointReset = false
	if report, err := Run(t.Context(), cfg); err != nil || report.Resumed == 0 {
		t.Fatalf("the same --skip-test must resume: %+v, %v", report, err)
	}
	cfg.SkipTest = "^TestFlaky"
	if _, err := Run(t.Context(), cfg); !errors.Is(err, checkpoint.ErrFingerprint) || !strings.Contains(err.Error(), "skip_test") {
		t.Fatalf("another --skip-test must not reuse the checkpoint: %v", err)
	}
}

func TestBatch3ValidateSkipTest(t *testing.T) {
	for _, valid := range []string{"", "^TestFlaky$", "TestA|TestB", "^TestA$/^(x|y)$", "Test[/|]x", "TestA/with space"} {
		if err := ValidateSkipTest(valid); err != nil {
			t.Errorf("%q: %v", valid, err)
		}
	}
	for _, invalid := range []string{"Test(", "TestA|Test[", "TestA/*x", "Test\x00"} {
		if err := ValidateSkipTest(invalid); err == nil || !strings.Contains(err.Error(), "--skip-test") {
			t.Errorf("%q: %v", invalid, err)
		}
	}
	if _, err := Run(t.Context(), Config{Dir: t.TempDir(), SkipTest: "Test("}); err == nil || !strings.Contains(err.Error(), "invalid --skip-test") {
		t.Errorf("Run: %v", err)
	}
}

// A synthesized witness test must run whatever --skip-test says.
func TestBatch3SkipTestKeepsWitnesses(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := skipFixture(t, "top-level", `if Limit(1) || !Limit(20) { t.Fatal("limit") }`)
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Comparison: "boundary", Full: true, VerifyWitnesses: true, SkipTest: "Flaky|Witness"})
	if err != nil || report.Incomplete != 0 {
		t.Fatalf("%v, report %+v", err, report)
	}
	if !slices.ContainsFunc(report.Findings, func(f Finding) bool { return f.Witness != nil && f.Witness.Verified }) {
		t.Fatalf("no verified witness: %+v", report.Findings)
	}
}

// F-17: every phase that ran has a time, and the phases fit in the total.
func TestBatch3PhaseTimings(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := skipFixture(t, "top-level", `if Limit(1) { t.Fatal("limit") }`+"; _ = Limit(10)")
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 2, Full: true, Audit: 1, SuggestAssertions: true, SkipTest: "^TestFlaky$"}
	report, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct{ Timings map[string]float64 }
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	sum := 0.0
	for _, key := range []string{"discover", "baseline", "build", "probe", "source", "recheck", "audit", "witness", "previous_tests"} {
		seconds, present := decoded.Timings[key+"_seconds"]
		if !present || (seconds <= 0) != (key == "previous_tests") {
			t.Errorf("%s_seconds = %v (present %t)", key, seconds, present)
		}
		sum += seconds
	}
	if total := decoded.Timings["total_seconds"]; len(decoded.Timings) != 10 || total <= 0 || sum > total+1e-4 {
		t.Errorf("phases take %v of %v: %v", sum, total, decoded.Timings)
	}

	// A failed baseline still says where the time went.
	cfg.SkipTest = ""
	if report, err := Run(t.Context(), cfg); err == nil || report.Timings == nil || report.Timings.Baseline <= 0 || report.Timings.Build != 0 {
		t.Errorf("failed baseline: %+v, %v", report.Timings, err)
	}
}

func TestBatch3PhaseClock(t *testing.T) {
	clock := newPhaseClock()
	clock.began = clock.began.Add(-10 * time.Second)
	clock.switched = clock.switched.Add(-10 * time.Second)
	clock.enter(&clock.timings.Probe)
	clock.switched = clock.switched.Add(-3 * time.Second)
	clock.enter(nil)
	clock.switched = clock.switched.Add(-5 * time.Second)
	clock.enter(&clock.timings.Probe)
	clock.switched = clock.switched.Add(-1 * time.Second)
	got := clock.finish()
	if int(got.Discover) != 10 || int(got.Probe) != 4 || int(got.Total) != 10 || got.Source != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestBatch3UnmatchedExcludeFileWarns(t *testing.T) {
	t.Parallel()
	dir := skipFixture(t, "top-level", strongLimitTest)
	fixture(t, dir, "plain.go", "package skip\n\nfunc Name() string { return \"no candidates here\" }\n")
	for _, tc := range []struct {
		patterns []string
		unused   []string
		quiet    bool
	}{
		{patterns: []string{"nosuch*.go", "plain.go"}, unused: []string{"nosuch*.go"}},
		{patterns: []string{"*.go"}},
		{patterns: []string{"other/limit.go", "**/typo.go"}, unused: []string{"other/limit.go", "**/typo.go"}},
		{patterns: []string{"nosuch*.go"}, quiet: true},
	} {
		var warn bytes.Buffer
		if _, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, List: true, ExcludeFiles: tc.patterns, Quiet: tc.quiet, Warn: &warn}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(warn.String(), "matched none of"); got != len(tc.unused) {
			t.Errorf("%v: %d warnings, want %d\n%s", tc.patterns, got, len(tc.unused), &warn)
		}
		for _, pattern := range tc.unused {
			if !strings.Contains(warn.String(), fmt.Sprintf("--exclude-file %q", pattern)) {
				t.Errorf("%q is not named:\n%s", pattern, &warn)
			}
		}
	}
}

func TestBatch3MissingWitnessesAreExplained(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/blockers\n\ngo 1.26.0\n")
	fixture(t, dir, "rules.go", `package blockers

type Rule struct{}

func (Rule) Method(n int) bool { return n >= 10 }

func Generic[T any](_ T, n int) bool { return n >= 10 }

func Longer(n int) bool {
	ok := n >= 10
	return ok
}

func Length(s string) bool { return len(s) >= 10 }

func Pointer(n int, _ *int) bool { return n >= 10 }

func Variable(n, limit int) bool { return n >= limit }

func Direct(n int) bool { return n >= 10 }

func (Rule) Sum(a, b int) int { return a + b }

func GenericSum[T any](_ T, a, b int) int { return a + b }
`)
	fixture(t, dir, "rules_test.go", `package blockers

import "testing"

func TestRules(t *testing.T) {
	r := Rule{}
	if r.Method(1) || Generic("", 1) || Longer(1) || Length("") || Pointer(1, nil) || Variable(1, 10) || Direct(1) {
		t.Fatal("low")
	}
	if !r.Method(20) || !Generic("", 20) || !Longer(20) || !Length("12345678901234567890") || !Pointer(20, nil) || !Variable(20, 10) || !Direct(20) {
		t.Fatal("high")
	}
	_, _ = r.Sum(1, 2), GenericSum("", 1, 2)
}
`)
	want := map[string]string{
		"rules.go:5":  "methods are not supported",
		"rules.go:7":  "generic functions are not supported",
		"rules.go:10": "the function does more than return this comparison",
		"rules.go:14": "the compared operand is not a parameter of the function",
		"rules.go:16": "a parameter is unnamed or not a basic scalar",
		"rules.go:18": "only comparisons of an integer with a constant are supported",
		"rules.go:22": "methods are not supported",
		"rules.go:24": "generic functions are not supported",
	}
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 2, Full: true, VerifyWitnesses: true, ExcludeRules: []string{"negation", "threshold"}}
	report, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, f := range report.Findings {
		if f.Status != "input-gap" && f.Status != "source-survivor" {
			continue
		}
		at := fmt.Sprintf("%s:%d", f.File, f.Line)
		_, detail, explained := strings.Cut(f.Detail, "witness not synthesized: ")
		verified := f.Witness != nil && f.Witness.Verified || f.SourceWitness != nil && f.SourceWitness.Verified
		if explained == verified {
			t.Errorf("%s %s %s: verified %t, detail %q", at, f.Status, f.Rule, verified, f.Detail)
		}
		if reason := want[at]; f.Status == "input-gap" && reason != "" || f.Line >= 22 {
			seen[at] = true
			if detail != reason {
				t.Errorf("%s %s: %q, want %q", at, f.Rule, detail, reason)
			}
		}
	}
	if len(seen) != len(want) {
		t.Errorf("explained %v, want %v", seen, want)
	}

	cfg.VerifyWitnesses, cfg.Full = false, false
	if report, err = Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	for _, f := range report.Findings {
		if strings.Contains(f.Detail, "witness not synthesized") {
			t.Errorf("explained without --verify-witnesses: %+v", f)
		}
	}
}

// F-17: the cobra tests read os.Args[0] as text in a package that imports
// os/exec elsewhere. Every use that could start the program must still count.
func TestBatch3ProgramNameReadsAreNotSubprocessTests(t *testing.T) {
	for name, tc := range map[string]struct {
		imports, body string
		want          bool
	}{
		"flag set":           {`"flag"`, `_ = flag.NewFlagSet(os.Args[0], flag.ExitOnError)`, false},
		"pflag set":          {`"github.com/spf13/pflag"`, `pflag.CommandLine = pflag.NewFlagSet(os.Args[0], pflag.ExitOnError)`, false},
		"renamed flag set":   {`f "flag"`, `_ = f.NewFlagSet((os.Args[0]), f.ExitOnError)`, false},
		"comparison":         {``, `if os.Args[0] != "root" { t.Errorf("got %q", os.Args[0]) }`, false},
		"assignment target":  {``, `os.Args[0] = "vet"`, false},
		"command":            {`"os/exec"`, `_ = exec.Command(os.Args[0], "-test.run=^$").Run()`, true},
		"variable":           {``, `self := os.Args[0]; spawn(self)`, true},
		"assigned":           {``, `var self string; self = os.Args[0]; spawn(self)`, true},
		"helper argument":    {``, `spawn(os.Args[0])`, true},
		"helper method":      {``, `runner.Run(os.Args[0])`, true},
		"command struct":     {`"os/exec"`, `_ = (&exec.Cmd{Path: os.Args[0]}).Run()`, true},
		"concatenation":      {`"os/exec"`, `_ = exec.Command("sh", "-c", os.Args[0]+" -test.run=^$").Run()`, true},
		"formatted":          {`"fmt"`, `spawn(fmt.Errorf("%s", os.Args[0]).Error())`, true},
		"directory":          {`"path/filepath"`, `spawn(filepath.Dir(os.Args[0]))`, true},
		"other NewFlagSet":   {``, `helper.NewFlagSet(os.Args[0])`, true},
		"compared, then run": {``, `if os.Args[0] != "" { spawn(os.Args[0]) }`, true},
		"index of target":    {``, `paths[os.Args[0]] = "x"`, true},
		"renamed fmt":        {`f "fmt"`, `spawn(f.Errorf("%s", os.Args[0]).Error())`, true},
		"own Log":            {``, `runner.Log(os.Args[0])`, true},
		"own local Log":      {``, `var r runner; r.Log(os.Args[0])`, true},
		"shadowed t":         {``, `{ t := newRunner(t); t.Log(os.Args[0]) }`, true},
		"own T":              {``, `func(t *runner.T) { t.Log(os.Args[0]) }(nil)`, true},
		"own testing name":   {`testing2 "example.org/testing"`, `func(t *testing2.T) { t.Log(os.Args[0]) }(nil)`, true},
		"embedded T":         {``, `s := struct{ *testing.T }{t}; s.Log(os.Args[0])`, true},
		"log":                {``, `t.Log(os.Args[0])`, false},
		"log in subtest":     {``, `t.Run("x", func(st *testing.T) { st.Fatalf("%s", os.Args[0]) })`, false},
		"log of TB":          {``, `func(tb testing.TB) { tb.Skip(os.Args[0]) }(t)`, false},
		"log of B and F":     {``, `_, _ = func(b *testing.B) { b.Error(os.Args[0]) }, func(f *testing.F) { f.Fatal(os.Args[0]) }`, false},
		"declared variable":  {``, `var tb testing.TB = t; tb.Logf("%s", os.Args[0])`, false},
		"renamed testing":    {`check "testing"`, `func(t *check.T) { t.Log(os.Args[0]) }(t)`, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "a_test.go", "package p\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t"+tc.imports+"\n)\n\nfunc TestA(t *testing.T) {\n\t"+tc.body+"\n}\n")
			fixture(t, dir, "b_test.go", "package p\n\nimport \"os/exec\"\n\nfunc spawn(bin string) { _ = exec.Command(bin).Run() }\n")
			got := filterSubprocessTestFiles([]string{filepath.Join(dir, "a_test.go"), filepath.Join(dir, "b_test.go")}, false, testFilter{})
			if (len(got) != 0) != tc.want {
				t.Errorf("detected %v, want %t", got, tc.want)
			}
		})
	}
}

// The previous version of a test file is judged like the current one.
func TestBatch3PreviousProgramNameReads(t *testing.T) {
	dir := t.TempDir()
	s := &session{packages: []target.Package{{Path: "example.org/p", Dir: dir, Name: "p"}}}
	for body, want := range map[string]bool{"t.Log(os.Args[0])": false, "runner.Log(os.Args[0])": true} {
		src := "package p\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n\t\"testing\"\n)\n\nvar _ = exec.ErrNotFound\n\nfunc TestA(t *testing.T) { " + body + " }\n"
		got := s.withPreviousSubprocessPackages([]target.Replacement{{Path: filepath.Join(dir, "a_test.go"), Data: []byte(src)}})
		if got["example.org/p"] != want {
			t.Errorf("%s: subprocess test %t, want %t", body, got["example.org/p"], want)
		}
	}
}
