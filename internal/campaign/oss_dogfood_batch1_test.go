package campaign

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

func batch1Config(dir string, jobs int) Config {
	return Config{Dir: dir, Patterns: []string{"./..."}, Jobs: jobs, Timeout: 20 * time.Second, BuildTimeout: 2 * time.Minute, KilledFindings: true}
}

// verdicts maps "file:line:column rule mutation" to the status.
func verdicts(report Report) map[string]string {
	out := make(map[string]string)
	for _, f := range report.Findings {
		out[fmt.Sprintf("%s:%d:%d %s %s", f.File, f.Line, f.Column, f.Rule, f.Mutation)] = f.Status
	}
	return out
}

const collisionSource = `package collide

func Big(x int) bool     { return x > 5 }
func Less(a, b int) bool { return a < b }
func Wide(x int) bool    { return x >= 40 }
`

// collisionTests holds an exclusive file while it runs, like a fixed port, and
// also passes distinguishing values through the code without checking them.
const collisionTests = `package collide

import (
	"os"
	"testing"
	"time"
)

func TestAFixedPath(t *testing.T) {
	_, _, _ = Big(6), Less(3, 4), Wide(39)
	file, err := os.OpenFile("shared.lock", os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal("another process owns the fixed path: ", err)
	}
	file.Close()
	time.Sleep(HOLD * time.Millisecond)
	os.Remove("shared.lock")
}

func TestBounds(t *testing.T) {
	if Big(5) || !Big(100) || Less(3, 3) || !Less(1, 100) || Wide(0) || !Wide(40) {
		t.Fatal("bounds")
	}
}
`

// F-01: a test with a fixed path collides with itself in other workers. The
// verdicts must not depend on --jobs, and the collision must be reported.
func TestBatch1FixedPathCollisionsKeepSerialVerdicts(t *testing.T) {
	if testing.Short() {
		t.Skip("runs four campaigns")
	}
	// Source runs spend part of their time building, so the path is held longer
	// there to make the workers overlap.
	for mode, hold := range map[string]string{"probe": "60", "source": "300"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/collide\n\ngo 1.26.0\n")
			fixture(t, dir, "collide.go", collisionSource)
			fixture(t, dir, "collide_test.go", strings.ReplaceAll(collisionTests, "HOLD", hold))
			run := func(jobs int) (Report, string) {
				cfg := batch1Config(dir, jobs)
				cfg.SourceOnly = mode == "source"
				if cfg.SourceOnly {
					cfg.Lines = []string{"collide.go:3"}
				}
				var warn bytes.Buffer
				cfg.Warn = &warn
				report, err := Run(t.Context(), cfg)
				if err != nil {
					t.Fatalf("jobs %d: %v", jobs, err)
				}
				return report, warn.String()
			}
			serial, serialWarn := run(1)
			parallel, parallelWarn := run(4)
			if want, got := verdicts(serial), verdicts(parallel); !maps.Equal(want, got) {
				t.Fatalf("verdicts depend on --jobs\n--jobs 1: %v\n--jobs 4: %v", want, got)
			}
			if serial.Survived == 0 || parallel.Survived != serial.Survived || parallel.Incomplete != 0 {
				t.Fatalf("survivors must stay visible: serial %d, parallel %d (incomplete %d)", serial.Survived, parallel.Survived, parallel.Incomplete)
			}
			if strings.Contains(serialWarn, "changed when rerun serially") {
				t.Fatalf("--jobs 1 cannot collide: %s", serialWarn)
			}
			if strings.Count(parallelWarn, "changed when rerun serially") != 1 || !strings.Contains(parallelWarn, "TestAFixedPath") || !strings.Contains(parallelWarn, "--jobs 1") {
				t.Fatalf("expected one warning naming the test and --jobs 1, got %s", parallelWarn)
			}
			for _, f := range parallel.Findings {
				if f.Status == "killed" && slices.Contains(f.Tests, "TestAFixedPath") {
					t.Errorf("false kill by the colliding test: %+v", f)
				}
			}
		})
	}
}

// F-11: an unstable verdict names the tests that failed.
func TestBatch1UnstableKeepsFailingTests(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "runs")
	fixture(t, dir, "go.mod", "module example.org/flaky\n\ngo 1.26.0\n")
	fixture(t, dir, "flaky.go", "package flaky\n\nfunc Big(x int) bool { return x > 5 }\n")
	// The ordinary and the instrumented baseline pass; every later run fails.
	fixture(t, dir, "flaky_test.go", fmt.Sprintf(`package flaky

import (
	"os"
	"testing"
)

func TestBig(t *testing.T) {
	if Big(0) || !Big(100) {
		t.Fatal("bounds")
	}
}

func TestZDegrades(t *testing.T) {
	data, _ := os.ReadFile(%[1]q)
	os.WriteFile(%[1]q, append(data, 'x'), 0600)
	if len(data) >= 2 {
		t.Fatal("degraded")
	}
}
`, marker))
	cfg := batch1Config(dir, 1)
	cfg.VerifySurvivors, cfg.Comparison = true, "boundary"
	report, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Findings) != 1 || report.Findings[0].Status != "unstable" || !slices.Equal(report.Findings[0].Tests, []string{"TestZDegrades"}) {
		t.Fatalf("expected an unstable verdict naming TestZDegrades, got %+v", report.Findings)
	}
}

// F-02: a distinguishing value that a test passes without checking the result
// is an assertion gap, and --list agrees with the evaluated candidates.
func TestBatch1ObservedThresholdAndMarginAreEvaluated(t *testing.T) {
	const tests = `package toy

import "testing"

func TestToy(t *testing.T) {
	if Big(5) || !Big(100) || Less(3, 3) || !Less(1, 100) {
		t.Fatal("bounds")
	}
	%s
}
`
	for _, tc := range []struct{ name, body, want string }{
		{"unchecked", "_, _ = Big(6), Less(3, 4)", "assertion-gap"},
		{"checked", `if !Big(6) || !Less(3, 4) { t.Fatal("adjacent") }`, "killed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/toy\n\ngo 1.26.0\n")
			fixture(t, dir, "toy.go", "package toy\n\nfunc Big(x int) bool     { return x > 5 }\nfunc Less(a, b int) bool { return a < b }\n")
			fixture(t, dir, "toy_test.go", fmt.Sprintf(tests, tc.body))
			report, err := Run(t.Context(), batch1Config(dir, 2))
			if err != nil {
				t.Fatal(err)
			}
			found := make(map[string]string)
			for _, f := range report.Findings {
				if f.Rule == "threshold" || f.Rule == "margin" {
					found[f.Mutation] = f.Status
				}
			}
			want := map[string]string{"x > 6": tc.want, "a < b - 1 (without overflow)": tc.want}
			if !maps.Equal(found, want) {
				t.Fatalf("adjacent candidates = %v, want %v", found, want)
			}
			listed := batch1Config(dir, 2)
			listed.List = true
			preview, err := Run(t.Context(), listed)
			if err != nil {
				t.Fatal(err)
			}
			if len(preview.Findings) != len(report.Findings) || report.MutantsRun != len(preview.Findings) {
				t.Fatalf("--list has %d candidates, the run reported %d and counted %d", len(preview.Findings), len(report.Findings), report.MutantsRun)
			}
		})
	}
}

// F-03: a mutant that panics in a package initializer is killed, while a
// TestMain that exits before any test stays an error.
func TestBatch1InitializerPanicIsAKill(t *testing.T) {
	const source = `package initial

var prefix string

func init() {
	s := "abcdefghijkl"
	n := len(s)
	if n < 10 {
		s = s[:n+5]
	}
	prefix = s
}

func Prefix() string { return prefix }
`
	const check = "func TestPrefix(t *testing.T) { if Prefix() != \"abcdefghijkl\" { t.Fatal(\"prefix\") } }\n"
	for _, tc := range []struct {
		name, tests, want string
		sourceOnly        bool
	}{
		{"probe", "package initial\n\nimport \"testing\"\n\n" + check, "killed", false},
		{"source", "package initial\n\nimport \"testing\"\n\n" + check, "killed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/initial\n\ngo 1.26.0\n")
			fixture(t, dir, "initial.go", source)
			fixture(t, dir, "initial_test.go", tc.tests)
			cfg := batch1Config(dir, 2)
			cfg.Lines, cfg.SourceOnly = []string{"initial.go:8"}, tc.sourceOnly
			report, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			panics := 0
			for _, f := range report.Findings {
				if f.Status == tc.want && strings.HasPrefix(f.Detail, "killed by crash: panic: ") {
					panics++
				}
			}
			if panics == 0 || report.Incomplete != 0 {
				t.Fatalf("expected initializer panics to be kills with nothing incomplete, got %+v", report)
			}
		})
	}

	t.Run("TestMain exit and panic", func(t *testing.T) {
		for _, failure := range []string{"os.Exit(1)", `panic("no container runtime")`} {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/setup\n\ngo 1.26.0\n")
			fixture(t, dir, "setup.go", "package setup\n\nfunc Ready(n int) bool { return n > 5 }\n")
			fixture(t, dir, "setup_test.go", "package setup\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) {\n\tif Ready(0) {\n\t\t"+failure+
				"\n\t}\n\tos.Exit(m.Run())\n}\n\nfunc TestReady(t *testing.T) {\n\tif !Ready(9) {\n\t\tt.Fatal(\"ready\")\n\t}\n}\n")
			cfg := batch1Config(dir, 1)
			cfg.Comparison = "negation"
			report, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Findings) != 1 || report.Findings[0].Status != "error" || report.Incomplete != 1 {
				t.Fatalf("%s before any test must stay an error, got %+v", failure, report.Findings)
			}
		}
	})
}

func TestBatch1InitPanicAttribution(t *testing.T) {
	const pkg = "example.org/m/sub"
	s := session{packages: []target.Package{{Path: pkg, Module: "example.org/m"}}}
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"init function", []string{"panic: boom", "example.org/m/sub.init.0()"}, "failed"},
		{"variable initializer", []string{"panic: boom", "example.org/m/sub.pick(0x1)", "example.org/m/sub.init()"}, "failed"},
		{"closure", []string{"panic: boom", "example.org/m/sub.init.0.func1(...)"}, "failed"},
		{"external test package", []string{"panic: boom", "example.org/m/sub_test.init.0()"}, "failed"},
		{"sibling package of the module", []string{"panic: boom", "example.org/m/other.init.1()"}, "failed"},
		{"escaped path", []string{"panic: boom", "example.org/m/yaml%2ev3.init()"}, "failed"},
		{"dependency", []string{"panic: boom", "example.com/dep.init.0()"}, "error"},
		{"module path prefix only", []string{"panic: boom", "example.org/mother.init.0()"}, "error"},
		{"method named init", []string{"panic: boom", "example.org/m/sub.(*T).init(0x1)"}, "error"},
		{"goroutine started by init", []string{"panic: boom", "created by example.org/m/sub.init.0 in goroutine 1"}, "error"},
		{"TestMain", []string{"panic: boom", "example.org/m/sub.TestMain(0x1)", "main.main()"}, "error"},
		{"no panic", []string{"example.org/m/sub.init.0()"}, "error"},
		{"other fatal error", []string{"fatal error: out of memory", "example.org/m/sub.init.0()"}, "error"},
	} {
		for _, direct := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/direct=%t", tc.name, direct), func(t *testing.T) {
				output := commandOutput{direct: direct}
				for _, line := range tc.lines {
					if direct {
						fmt.Fprintln(&output, line)
					} else {
						fmt.Fprintf(&output, "{\"Action\":\"output\",\"Package\":%q,\"Output\":%q}\n", pkg, line+"\n")
					}
				}
				if !direct {
					fmt.Fprintf(&output, "{\"Action\":\"fail\",\"Package\":%q}\n", pkg)
				}
				res := commandResult{kind: "error", preTestFailed: true, initPanics: output.preTestInitPanics(), pkgPanicLines: output.pkgPanicLines}
				s.attributeInitPanic(&res)
				if res.kind != tc.want || res.crashed != (tc.want == "failed") || res.preTestFailed != (tc.want == "error") {
					t.Fatalf("got kind %s crashed %t preTestFailed %t, want %s", res.kind, res.crashed, res.preTestFailed, tc.want)
				}
				if res.crashed && (res.crashReason != "panic: boom" || isInfraFailure(res)) {
					t.Fatalf("crash reason %q, infra failure %t", res.crashReason, isInfraFailure(res))
				}
			})
		}
	}
	started := commandOutput{direct: true}
	fmt.Fprint(&started, "\x16=== RUN   TestA\npanic: boom\nexample.org/m/sub.init.0()\n")
	if got := started.preTestInitPanics(); got != nil {
		t.Fatalf("a panic after a test started is handled elsewhere, got %v", got)
	}
}

// F-12: compiler output printed by a failing test, and a package that another
// process leaves half-written below ./..., are not build errors of the mutant.
func TestBatch1CompilerTextFromTestsIsNotABuildError(t *testing.T) {
	const message = "foo.go:1:1: expected 'package', found 'EOF'"
	for _, transient := range []bool{false, true} {
		t.Run(fmt.Sprintf("transient package=%t", transient), func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/nested\n\ngo 1.26.0\n")
			fixture(t, dir, "nested.go", "package nested\n\nfunc Big(x int) bool { return x > 5 }\n")
			leave := ""
			if transient {
				// The baseline passes first; later runs find the empty file.
				leave = "os.MkdirAll(\"half\", 0700)\n\tos.WriteFile(\"half/half.go\", nil, 0600)\n\t"
			}
			fixture(t, dir, "nested_test.go", "package nested\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nvar _ = os.Args\n\nfunc TestBuild(t *testing.T) {\n\t"+leave+
				"if Big(5) || !Big(6) {\n\t\tt.Fatalf(\"could not compile: "+message+"\")\n\t}\n}\n")
			report := Report{}
			var err error
			cfg := batch1Config(dir, 1)
			cfg.Lines, cfg.SourceOnly = []string{"nested.go"}, true
			// An independent selection runs the whole ./... pattern.
			cfg.TestPatterns = []string{"./..."}
			if report, err = Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			killed := 0
			for _, f := range report.Findings {
				if f.Status == "killed" && slices.Contains(f.Tests, "TestBuild") {
					killed++
				}
				if f.Status == "build-error" || strings.Contains(f.Detail, "expected 'package'") && f.Status == "non-viable" {
					t.Errorf("test output taken for a build failure: %+v", f)
				}
			}
			if killed < 3 {
				t.Fatalf("expected ordinary kills, got %+v", report.Findings)
			}
			if _, err := os.Stat(filepath.Join(dir, "half")); transient != (err == nil) {
				t.Fatalf("fixture did not leave the package behind: %v", err)
			}
		})
	}
}

func TestBatch1TransientBuildFailure(t *testing.T) {
	baseline := commandResult{packages: map[string]string{"m/a": "pass", "m/b": "skip"}}
	for _, tc := range []struct {
		name      string
		kind      string
		packages  map[string]string
		inventory map[string][]string
		want      bool
	}{
		{"unknown package", "build-error", map[string]string{"m/a": "pass", "m/tmp": "fail"}, map[string][]string{"m/a": {"run:T"}}, true},
		{"known package failed its tests", "build-error", map[string]string{"m/a": "fail", "m/tmp": "fail"}, map[string][]string{"m/a": {"run:T", "fail:T"}}, true},
		{"mutant broke a known package", "build-error", map[string]string{"m/a": "fail", "m/tmp": "fail"}, nil, false},
		{"mutant broke a package without tests", "build-error", map[string]string{"m/a": "pass", "m/b": "fail"}, map[string][]string{"m/a": {"run:T"}}, false},
		{"no failed package", "build-error", map[string]string{"m/a": "pass"}, map[string][]string{"m/a": {"run:T"}}, false},
		{"not a build error", "failed", map[string]string{"m/tmp": "fail"}, nil, false},
	} {
		if got := transientBuildFailure(baseline, commandResult{kind: tc.kind, packages: tc.packages, inventory: tc.inventory}); got != tc.want {
			t.Errorf("%s: transient = %t, want %t", tc.name, got, tc.want)
		}
	}
	if transientBuildFailure(commandResult{}, commandResult{kind: "build-error", packages: map[string]string{"m/tmp": "fail"}}) {
		t.Error("without a baseline inventory nothing is known to be transient")
	}
}
