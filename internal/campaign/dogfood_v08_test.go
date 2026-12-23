package campaign

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDogfoodV08KillGraceZeroPresentInJSON(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/kgzero\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package kgzero\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", "package kgzero\n\nimport \"testing\"\n\nfunc TestPositive(t *testing.T) {\n\tif !Positive(1) || Positive(0) {\n\t\tt.Fatal(\"unexpected\")\n\t}\n}\n")

	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	exited, okExited := decoded["kill_grace_exited"]
	expired, okExpired := decoded["kill_grace_expired"]
	if !okExited || !okExpired {
		t.Fatalf("expected kill_grace_exited and kill_grace_expired keys even when zero, got JSON: %s", string(raw))
	}
	if exited != float64(0) || expired != float64(0) {
		t.Fatalf("expected zero counts, got exited=%v expired=%v", exited, expired)
	}
}

func TestDogfoodV08AfterAbnormalExitHook(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "hook.log")
	var hookCmd string
	if runtime.GOOS == "windows" {
		hookCmd = `echo %TMT_ABNORMAL_EXIT_REASON%>>"` + logPath + `"`
	} else {
		hookCmd = `printf '%s\n' "$TMT_ABNORMAL_EXIT_REASON" >> "` + logPath + `"`
	}

	var warn bytes.Buffer
	s := session{
		cfg: Config{
			Dir:               dir,
			BuildTimeout:      10 * time.Second,
			AfterAbnormalExit: hookCmd,
			Warn:              &warn,
		},
		killGraceStats: &killGraceCounter{},
		abnormalHookMu: &sync.Mutex{},
	}

	// Normal pass, normal failure, build error, and build-only recordKillGrace must NOT invoke the hook.
	s.recordTestResult(commandResult{kind: "passed", abnormalExit: false})
	s.recordTestResult(commandResult{kind: "failed", exitCode: 1, abnormalExit: false})
	s.recordTestResult(commandResult{kind: "build-error", exitCode: 1, abnormalExit: false})
	s.recordKillGrace(commandResult{kind: "timeout", abnormalExit: true, abnormalReason: "timeout"})
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("hook should not have run for normal or build-only outcomes")
	}

	// Abnormal exits (crash, timeout, exit-2, signal) MUST invoke the hook serially.
	reasons := []string{"crash", "timeout", "exit-2", "signal"}
	var wg sync.WaitGroup
	for _, r := range reasons {
		wg.Add(1)
		go func(reason string) {
			defer wg.Done()
			s.recordTestResult(commandResult{kind: "failed", abnormalExit: true, abnormalReason: reason})
		}(r)
	}
	wg.Wait()

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected hook log file: %v", err)
	}
	lines := strings.Fields(strings.TrimSpace(string(data)))
	if len(lines) != len(reasons) {
		t.Fatalf("expected %d hook invocations, got %d (%q)", len(reasons), len(lines), string(data))
	}

	// Failing hook should emit a warning and not panic or fail the caller.
	s.cfg.AfterAbnormalExit = "exit 7"
	s.recordTestResult(commandResult{kind: "timeout", abnormalExit: true, abnormalReason: "timeout"})
	if !strings.Contains(warn.String(), "after_abnormal_exit hook failed (timeout)") {
		t.Fatalf("expected warning for failing hook, got: %q", warn.String())
	}
}

func TestDogfoodV08AfterAbnormalExitTriggeredByPanicMutant(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "panic_hook.log")
	var hookCmd string
	if runtime.GOOS == "windows" {
		hookCmd = `echo %TMT_ABNORMAL_EXIT_REASON%>>"` + logPath + `"`
	} else {
		hookCmd = `printf '%s\n' "$TMT_ABNORMAL_EXIT_REASON" >> "` + logPath + `"`
	}

	fixture(t, dir, "go.mod", "module example.org/panichook\n\ngo 1.26.0\n")
	fixture(t, dir, "div.go", `package panichook

func SafeDiv(a, b int) int {
	if b == 0 {
		return 0
	}
	return a / b
}
`)
	fixture(t, dir, "div_test.go", `package panichook

import "testing"

func TestSafeDiv(t *testing.T) {
	if SafeDiv(10, 0) != 0 {
		t.Fatal("expected 0")
	}
	if SafeDiv(10, 2) != 5 {
		t.Fatal("expected 5")
	}
}
`)

	_, err := Run(context.Background(), Config{
		Dir:               dir,
		Patterns:          []string{"."},
		AfterAbnormalExit: hookCmd,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected hook to run when mutant caused divide-by-zero panic: %v", err)
	}
	if strings.TrimSpace(string(data)) == "" {
		t.Fatalf("expected non-empty hook reason log")
	}
}

func TestDogfoodV08BaselineTimeoutSummaryAndReport(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/basetimeout\n\ngo 1.26.0\n")
	fixture(t, dir, "fast/fast.go", "package fast\n\nfunc Ok(x int) bool { return x > 0 }\n")
	fixture(t, dir, "fast/fast_test.go", "package fast\n\nimport \"testing\"\n\nfunc TestFast(t *testing.T) {\n\tif !Ok(1) { t.Fatal(\"fail\") }\n}\n")
	fixture(t, dir, "slow/slow.go", "package slow\n\nfunc Ok(x int) bool { return x > 0 }\n")
	fixture(t, dir, "slow/slow_test.go", `package slow

import (
	"testing"
	"time"
)

func TestSlowTimeout(t *testing.T) {
	time.Sleep(10 * time.Second)
	if !Ok(1) {
		t.Fatal("fail")
	}
}
`)

	report, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"./fast", "./slow"},
		BaselineTimeout:         1 * time.Second,
		BaselineTimeoutExplicit: true,
	})
	if err == nil {
		t.Fatal("expected baseline timeout error")
	}
	if report.Evaluation != "baseline-failed" {
		t.Fatalf("expected Evaluation=baseline-failed, got %q", report.Evaluation)
	}
	if report.BaselineFailure == nil {
		t.Fatal("expected BaselineFailure to be populated")
	}
	if report.BaselineFailure.Kind != "timeout" {
		t.Fatalf("expected BaselineFailure.Kind=timeout, got %q", report.BaselineFailure.Kind)
	}

	var sawFast, sawSlow bool
	for _, ps := range report.BaselineFailure.Packages {
		if strings.HasSuffix(ps.Package, "/fast") && ps.Status == "passed" {
			sawFast = true
		}
		if strings.HasSuffix(ps.Package, "/slow") && ps.Status == "timed-out" {
			sawSlow = true
			if len(ps.PanicLines) == 0 {
				t.Errorf("expected panic line for timed-out slow package, got %+v", ps)
			}
		}
	}
	if !sawFast || !sawSlow {
		t.Fatalf("expected both fast (passed) and slow (timed-out) in BaselineFailure.Packages, got %+v", report.BaselineFailure.Packages)
	}

	msg := err.Error()
	if !strings.Contains(msg, "baseline packages:") {
		t.Errorf("expected package summary in error message, got:\n%s", msg)
	}
	if !strings.Contains(msg, "example.org/basetimeout/slow") || !strings.Contains(msg, "example.org/basetimeout/fast") {
		t.Errorf("expected both packages listed in error message, got:\n%s", msg)
	}
	if !strings.Contains(msg, "--verbose") {
		t.Errorf("expected --verbose hint in non-verbose error message, got:\n%s", msg)
	}
	if strings.Contains(msg, `{"Time":`) {
		t.Errorf("expected raw go test -json lines to be omitted without --verbose, got:\n%s", msg)
	}

	// With Verbose: true, raw go test -json output should be included.
	_, errVerbose := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"./fast", "./slow"},
		BaselineTimeout:         1 * time.Second,
		BaselineTimeoutExplicit: true,
		Verbose:                 true,
	})
	if errVerbose == nil {
		t.Fatal("expected baseline timeout error in verbose mode")
	}
	if !strings.Contains(errVerbose.Error(), `{"Time":`) {
		t.Errorf("expected raw go test -json output when Verbose=true, got:\n%s", errVerbose.Error())
	}
}

func TestDogfoodV08SubprocessDetectionTargetScopeAndConciseNote(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/subscope\n\ngo 1.26.0\n")
	fixture(t, dir, "targetpkg/target.go", `package targetpkg

func Flag(v bool) int {
	if v {
		return 1
	}
	return 0
}
`)
	fixture(t, dir, "targetpkg/target_test.go", `package targetpkg

import (
	"os"
	"os/exec"
	"testing"
)

func TestSubprocessHelper(t *testing.T) {
	if os.Getenv("RUN_HELPER") == "1" {
		if Flag(true) != 1 || Flag(false) != 0 {
			os.Exit(1)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSubprocessHelper$")
	cmd.Env = append(os.Environ(), "RUN_HELPER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
}
`)

	var warn bytes.Buffer
	_, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"./targetpkg"},
		Full:     true,
		Warn:     &warn,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	note := warn.String()
	if !strings.Contains(note, "subprocess-executing tests detected for 1 target package(s)") {
		t.Fatalf("expected concise 1-target note, got:\n%s", note)
	}
	if !strings.Contains(note, "triggered by targetpkg/target_test.go") {
		t.Fatalf("expected trigger test file in note, got:\n%s", note)
	}
	for _, stdPkg := range []string{"bufio", "bytes", "os/exec", "testing"} {
		if strings.Contains(note, stdPkg) {
			t.Errorf("stdlib package %q must not appear in subprocess detection note:\n%s", stdPkg, note)
		}
	}
}

func TestDogfoodV08SlogAttrKeyExcludedByMessages(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/slogmsg\n\ngo 1.26.0\n")
	fixture(t, dir, "coord.go", `package slogmsg

import "log/slog"

func Handle(err error) string {
	slog.Error("coordinator exited", "error", err, "kind", "fatal-value")
	return "ok"
}
`)
	fixture(t, dir, "coord_test.go", `package slogmsg

import "testing"

func TestHandle(t *testing.T) {
	if Handle(nil) != "ok" {
		t.Fatal("expected ok")
	}
}
`)

	report, err := Run(context.Background(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		Full:         true,
		ExcludeRules: []string{"string-literal:messages"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var sawFatalValue bool
	for _, f := range report.Findings {
		if f.Rule == "string-literal" && (f.Expression == `"coordinator exited"` || f.Expression == `"error"` || f.Expression == `"kind"`) {
			t.Errorf("slog message/attr-key literal should be excluded by string-literal:messages: %+v", f)
		}
		if f.Rule == "string-literal" && f.Expression == `"fatal-value"` {
			sawFatalValue = true
		}
	}
	if !sawFatalValue {
		t.Errorf("expected slog attribute value literal \"fatal-value\" to remain in findings, got: %+v", report.Findings)
	}
}

func TestDogfoodV08PassingTestWithPanicLogDoesNotTriggerHook(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "spurious_hook.log")
	var hookCmd string
	if runtime.GOOS == "windows" {
		hookCmd = `echo %TMT_ABNORMAL_EXIT_REASON%>>"` + logPath + `"`
	} else {
		hookCmd = `printf '%s\n' "$TMT_ABNORMAL_EXIT_REASON" >> "` + logPath + `"`
	}

	fixture(t, dir, "go.mod", "module example.org/nopanic\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", "package nopanic\n\nfunc Positive(x int) bool { return x > 0 }\n")
	fixture(t, dir, "lib_test.go", `package nopanic

import "testing"

func TestPositiveLogsPanicPrefix(t *testing.T) {
	t.Log("panic: expected diagnostic message in passing test")
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
}
`)

	_, err := Run(context.Background(), Config{
		Dir:               dir,
		Patterns:          []string{"."},
		AfterAbnormalExit: hookCmd,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
		t.Fatalf("after_abnormal_exit hook must not run when tests pass or fail normally")
	}
}

func TestDogfoodV08SubprocessDetectionIgnoresInactiveBuildTagFiles(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/tagsub\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", "package tagsub\n\nfunc Flag(v bool) int {\n\tif v {\n\t\treturn 1\n\t}\n\treturn 0\n}\n")
	fixture(t, dir, "lib_test.go", "package tagsub\n\nimport \"testing\"\n\nfunc TestFlag(t *testing.T) {\n\tif Flag(true) != 1 || Flag(false) != 0 { t.Fatal(\"bad\") }\n}\n")
	fixture(t, dir, "inactive_test.go", `//go:build never_enabled_tag_v08

package tagsub

import (
	"os"
	"os/exec"
	"testing"
)

func TestInactiveSubprocess(t *testing.T) {
	_ = exec.Command(os.Args[0])
}
`)

	var warn bytes.Buffer
	_, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Warn:     &warn,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(warn.String(), "subprocess-executing tests detected") {
		t.Fatalf("inactive build-tagged test file should not trigger subprocess detection, got:\n%s", warn.String())
	}
	// Fallback directory scan must also honor build constraints.
	if got := dirSubprocessTestFiles(dir, false, "", testFilter{}); len(got) != 0 {
		t.Fatalf("expected dirSubprocessTestFiles fallback to skip inactive build-tagged file, got %v", got)
	}
}

func TestDogfoodV08HasFailedPackageCrashIgnoresPassingPackage(t *testing.T) {
	o := &commandOutput{
		packages: map[string]string{
			"example.org/a": "pass",
			"example.org/b": "fail",
		},
		crashed:      true,
		crashedByPkg: map[string]bool{"example.org/a": true},
	}
	if o.hasFailedPackageCrash() {
		t.Fatal("crash line in passing package must not mark a failing sibling package as crashed")
	}
	o.crashedByPkg["example.org/b"] = true
	if !o.hasFailedPackageCrash() {
		t.Fatal("crash line in failing package must be detected")
	}
}
