package campaign

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDogfoodDuplicateCaseIsNonViable(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/dupcase\n\ngo 1.26.0\n")
	fixture(t, dir, "mode.go", `package dupcase

const (
	ModeA = "a"
	ModeB = ""
)

func Describe(m string) int {
	switch m {
	case ModeA:
		return 1
	case ModeB:
		return 2
	default:
		return 0
	}
}
`)
	fixture(t, dir, "mode_test.go", `package dupcase
import "testing"
func TestDescribe(t *testing.T) {
	if Describe(ModeA) != 1 || Describe(ModeB) != 2 || Describe("x") != 0 {
		t.Fatal("unexpected")
	}
}
`)
	report, err := Run(t.Context(), Config{
		Dir:        dir,
		Patterns:   []string{"."},
		SourceOnly: true,
		Jobs:       1,
		Timeout:    15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Incomplete != 0 {
		t.Fatalf("expected 0 incomplete (duplicate case should be non-viable), got %d: %+v", report.Incomplete, report.Findings)
	}
	if report.Rejected == 0 {
		t.Fatalf("expected at least 1 non-viable finding for duplicate case, got %+v", report)
	}
}

func TestDogfoodCrashAfterTestStartIsKilled(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/crashkill\n\ngo 1.26.0\n")
	fixture(t, dir, "lock.go", `package crashkill

import "sync"

func SafeWork() int {
	var mu sync.Mutex
	mu.Lock()
	defer mu.Unlock()
	return 1
}
`)
	fixture(t, dir, "lock_test.go", `package crashkill
import "testing"
func TestSafeWork(t *testing.T) {
	if SafeWork() != 1 {
		t.Fatal("want 1")
	}
}
`)
	report, err := Run(t.Context(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		SourceOnly:     true,
		KilledFindings: true,
		Jobs:           1,
		Timeout:        15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Incomplete != 0 {
		t.Fatalf("expected 0 incomplete (unlock-of-unlocked-mutex fatal should be killed), got %d: %+v", report.Incomplete, report.Findings)
	}
	sawCrashKill := false
	for _, f := range report.Findings {
		if f.Status == "killed" && strings.Contains(f.Detail, "killed by crash") {
			sawCrashKill = true
			break
		}
	}
	if !sawCrashKill {
		t.Fatalf("expected at least one crash-killed finding, got %+v", report.Findings)
	}
}

func TestDogfoodZeroTestPackageEmitsSingleUntestedFinding(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/notestpkg\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package notestpkg
func Calc(a, b int) int {
	if a > b {
		return a - b
	}
	return a + b
}
`)
	var warn bytes.Buffer
	report, err := Run(t.Context(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Jobs:     1,
		Timeout:  15 * time.Second,
		Warn:     &warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.SourceRuns != 0 {
		t.Fatalf("expected 0 source runs when 0 tests exist, got %d", report.SourceRuns)
	}
	if report.Survived != 0 || report.Incomplete != 0 {
		t.Fatalf("expected 0 survived and 0 incomplete for untested package, got survived=%d incomplete=%d", report.Survived, report.Incomplete)
	}
	if len(report.Findings) != 1 || report.Findings[0].Status != "untested" {
		t.Fatalf("expected 1 untested finding, got %+v", report.Findings)
	}
	if !strings.Contains(warn.String(), "importers") {
		t.Fatalf("expected warning to mention importers, got %q", warn.String())
	}
}

func TestDogfoodTestPackageImporters(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/impdemo\n\ngo 1.26.0\n")
	fixture(t, dir, "helper/helper.go", `package helper
func IsPositive(x int) bool {
	return x > 0
}
`)
	fixture(t, dir, "consumer/consumer_test.go", `package consumer
import (
	"testing"
	"example.org/impdemo/helper"
)
func TestHelper(t *testing.T) {
	if helper.IsPositive(0) {
		t.Fatal("0 should not be positive")
	}
	if !helper.IsPositive(1) {
		t.Fatal("1 should be positive")
	}
}
`)
	report, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"./helper"},
		TestPatterns: []string{"importers"},
		Jobs:         1,
		Timeout:      15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Killed == 0 || report.Survived != 0 || report.Unreached != 0 {
		t.Fatalf("expected importer tests to kill helper mutants, got %+v", report)
	}
}

func TestDogfoodScopedIgnoreAndExcludeMessageLiterals(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/scoped\n\ngo 1.26.0\n")
	fixture(t, dir, "svc.go", `package scoped

import (
	"errors"
	"fmt"
	"log/slog"
)

func Check(limit int, kind string) error {
	if limit > 50 { // tmt:ignore[boundary] equivalent threshold
		slog.Info("limit exceeded")
		return fmt.Errorf("too large: %d", limit)
	}
	if kind == "urn:problem:bad" {
		return errors.New("bad kind")
	}
	return nil
}
`)
	fixture(t, dir, "svc_test.go", `package scoped
import "testing"
func TestCheck(t *testing.T) {
	_ = Check(100, "ok")
}
`)
	report, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		Full:         true,
		ExcludeRules: []string{"string-literal:messages"},
		Jobs:         1,
		Timeout:      15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawNegation, sawDomainString bool
	for _, f := range report.Findings {
		if f.Line == 10 && f.Rule == "boundary" {
			t.Fatalf("boundary on line 10 should have been suppressed by tmt:ignore[boundary]: %+v", f)
		}
		if f.Line == 10 && f.Rule == "negation" {
			sawNegation = true
		}
		if f.Rule == "string-literal" && (f.Expression == `"limit exceeded"` || f.Expression == `"too large: %d"` || f.Expression == `"bad kind"`) {
			t.Fatalf("message string literal should have been excluded: %+v", f)
		}
		if f.Rule == "string-literal" && f.Expression == `"urn:problem:bad"` {
			sawDomainString = true
		}
	}
	if !sawNegation {
		t.Fatalf("expected negation on line 10 NOT to be suppressed by tmt:ignore[boundary]; findings=%+v", report.Findings)
	}
	if !sawDomainString {
		t.Fatalf("expected domain string literal to remain evaluated; findings=%+v", report.Findings)
	}
}

func TestDogfoodInfraRetriesRecoversPreTestFlake(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "attempt.marker")
	fixture(t, dir, "go.mod", "module example.org/flakyinfra\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package flakyinfra
func Ok(x int) bool { return x >= 1 }
`)
	fixture(t, dir, "lib_test.go", `package flakyinfra
import (
	"os"
	"testing"
)
func TestMain(m *testing.M) {
	marker := `+`"`+filepath.ToSlash(marker)+`"`+`
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		_ = os.WriteFile(marker, []byte("1"), 0600)
		os.Exit(1)
	}
	os.Exit(m.Run())
}
func TestOk(t *testing.T) {
	if !Ok(1) || Ok(0) {
		t.Fatal("fail")
	}
}
`)
	var warn bytes.Buffer
	report, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"."},
		InfraRetries: 2,
		Jobs:         1,
		Timeout:      15 * time.Second,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("expected infra-retries to recover TestMain flake, got err=%v (warn=%s)", err, warn.String())
	}
	if report.Survived != 0 || report.Killed == 0 {
		t.Fatalf("unexpected report after infra retry: %+v", report)
	}
	if !strings.Contains(warn.String(), "retrying (1/2)") {
		t.Fatalf("expected retry warning, got %q", warn.String())
	}
}

func TestDogfoodCoveragePrunesUncoveredSourceEdits(t *testing.T) {
	dir := t.TempDir()
	counterFile := filepath.Join(dir, "testmain.runs")
	fixture(t, dir, "go.mod", "module example.org/covprune\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", `package covprune

func Covered(x int) int {
	return x + 1
}

func Uncovered(x int) string {
	return "never called"
}
`)
	fixture(t, dir, "lib_test.go", `package covprune
import (
	"os"
	"testing"
)
func TestMain(m *testing.M) {
	f, _ := os.OpenFile(`+"`"+filepath.ToSlash(counterFile)+"`"+`, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if f != nil {
		_, _ = f.WriteString("x\n")
		_ = f.Close()
	}
	os.Exit(m.Run())
}
func TestCovered(t *testing.T) {
	if Covered(2) != 3 {
		t.Fatal("want 3")
	}
}
`)
	report, err := Run(t.Context(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Lines:    []string{"lib.go:7-9"},
		Jobs:     1,
		Timeout:  15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Survived == 0 {
		t.Fatalf("expected uncovered source-survivor findings, got %+v", report)
	}
	data, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	// Baseline runs TestMain once; uncovered edits must be compile-checked without re-running TestMain.
	runs := strings.Count(string(data), "x\n")
	if runs != 1 {
		t.Fatalf("expected TestMain to run only once (baseline), got %d runs", runs)
	}
}

func TestDogfoodCheckpointScopedAndResetOnMismatch(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/ckptscope\n\ngo 1.26.0\n")
	fixture(t, dir, "targetpkg/lib.go", "package targetpkg\nfunc Ready(x int) bool { return x >= 1 }\n")
	fixture(t, dir, "targetpkg/lib_test.go", "package targetpkg\nimport \"testing\"\nfunc TestReady(t *testing.T) { if !Ready(1) || Ready(0) { t.Fatal(\"fail\") } }\n")
	fixture(t, dir, "unrelated/other.go", "package unrelated\nfunc Foo() int { return 1 }\n")
	fixture(t, dir, ".claude/worktrees/w1/scratch.go", "package scratch\n")

	journalPath := filepath.Join(dir, "ckpt.jsonl")
	cfg := Config{
		Dir:        dir,
		Patterns:   []string{"./targetpkg"},
		Checkpoint: journalPath,
		Jobs:       1,
		Timeout:    15 * time.Second,
	}
	r1, err := Run(t.Context(), cfg)
	if err != nil || r1.Killed == 0 {
		t.Fatalf("initial run failed: err=%v report=%+v", err, r1)
	}

	// Mutating unrelated package and .claude/worktrees must NOT invalidate checkpoint.
	fixture(t, dir, "unrelated/other.go", "package unrelated\nfunc Foo() int { return 2 }\n")
	fixture(t, dir, ".claude/worktrees/w1/scratch.go", "package scratch\nvar x = 1\n")
	r2, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatalf("unrelated edit invalidated checkpoint: %v", err)
	}
	if r2.Resumed == 0 {
		t.Fatalf("expected checkpoint to resume after unrelated edits, got %+v", r2)
	}

	// Mutating actual target file DOES invalidate checkpoint; strict mode fails, reset mode warns & succeeds.
	fixture(t, dir, "targetpkg/lib.go", "package targetpkg\nfunc Ready(x int) bool { return x >= 2 }\n")
	fixture(t, dir, "targetpkg/lib_test.go", "package targetpkg\nimport \"testing\"\nfunc TestReady(t *testing.T) { if !Ready(2) || Ready(1) { t.Fatal(\"fail\") } }\n")
	if _, err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("expected strict checkpoint mismatch error, got %v", err)
	}

	var warn bytes.Buffer
	cfg.CheckpointReset = true
	cfg.Warn = &warn
	r3, err := Run(t.Context(), cfg)
	if err != nil {
		t.Fatalf("expected reset-on-mismatch to succeed, got %v", err)
	}
	if r3.Killed == 0 || !strings.Contains(warn.String(), "resetting checkpoint") {
		t.Fatalf("expected reset warning and fresh results, got warn=%q report=%+v", warn.String(), r3)
	}
}

func TestDogfoodDirtyWorkingTreeWarning(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/dirty\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", "package dirty\nfunc Ok(x int) bool { return x >= 1 }\n")
	fixture(t, dir, "lib_test.go", `package dirty
import (
	"os"
	"testing"
)
func TestOk(t *testing.T) {
	if !Ok(1) {
		_ = os.WriteFile("rapid.fail", []byte("boom"), 0600)
		t.Fatal("fail")
	}
}
`)
	runGit := func(args ...string) {
		cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	runGit("config", "commit.gpgsign", "false")
	runGit("add", ".")
	runGit("commit", "-m", "init")

	var warn bytes.Buffer
	_, err := Run(t.Context(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Jobs:     1,
		Timeout:  15 * time.Second,
		Warn:     &warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warn.String(), "rapid.fail") {
		t.Fatalf("expected dirty working-tree warning mentioning rapid.fail, got %q", warn.String())
	}
}

func TestDogfoodSwitchCaseNotFalselyPrunedByCoverage(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/swcase\n\ngo 1.26.0\n")
	fixture(t, dir, "sw.go", `package swcase
func Pick(n int) int {
	switch n {
	case 1:
		return 10
	default:
		return 20
	}
}
`)
	fixture(t, dir, "sw_test.go", `package swcase
import "testing"
func TestPick(t *testing.T) {
	if Pick(2) != 20 {
		t.Fatal("want 20")
	}
}
`)
	report, err := Run(t.Context(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		Full:           true,
		Lines:          []string{"sw.go:4"},
		KilledFindings: true,
		Jobs:           1,
		Timeout:        15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	killedCase2 := false
	for _, f := range report.Findings {
		if f.Line == 4 && f.Expression == "1" && f.Mutation == "2" && f.Status == "killed" {
			killedCase2 = true
		}
	}
	if !killedCase2 {
		t.Fatalf("expected case 1 -> case 2 mutation to be killed (not pruned as uncovered), got %+v", report.Findings)
	}
}

func TestDogfoodMultiPackagePreTestFailNotCrashKill(t *testing.T) {
	var out commandOutput
	_, _ = out.Write([]byte(
		`{"Action":"run","Package":"example.org/a","Test":"TestA"}` + "\n" +
			`{"Action":"pass","Package":"example.org/a","Test":"TestA"}` + "\n" +
			`{"Action":"pass","Package":"example.org/a"}` + "\n" +
			`{"Action":"fail","Package":"example.org/b"}` + "\n",
	))
	out.finish()
	if out.isCrashAfterTestStart() {
		t.Fatal("pre-test failure in package b must not be classified as crash-kill because package a ran tests")
	}
	if !out.hasPreTestPackageFailure() {
		t.Fatal("expected hasPreTestPackageFailure() to be true for package b")
	}
}

func TestDogfoodImportersSubdirAndTransitive(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/transimp\n\ngo 1.26.0\n")
	fixture(t, dir, "core/core.go", "package core\nfunc Positive(x int) bool { return x > 0 }\n")
	fixture(t, dir, "mid/mid.go", "package mid\nimport \"example.org/transimp/core\"\nfunc Wrap(x int) bool { return core.Positive(x) }\n")
	fixture(t, dir, "app/app_test.go", "package app\nimport (\n\t\"testing\"\n\t\"example.org/transimp/mid\"\n)\nfunc TestWrap(t *testing.T) {\n\tif mid.Wrap(0) || !mid.Wrap(1) { t.Fatal(\"fail\") }\n}\n")
	report, err := Run(t.Context(), Config{
		Dir:          filepath.Join(dir, "core"),
		Patterns:     []string{"."},
		TestPatterns: []string{"importers"},
		Jobs:         1,
		Timeout:      15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Killed == 0 || report.Survived != 0 {
		t.Fatalf("expected transitive sibling importer to kill core mutants from subdir, got %+v", report)
	}
}

func TestDogfoodNetworkNoneAllowsLoopbackBlocksExternal(t *testing.T) {
	skipSlowInShort(t)
	if err := checkNetworkIsolation(t.Context()); err != nil {
		if os.Getenv("TMT_REQUIRE_NETWORK_ISOLATION") == "1" {
			t.Fatalf("TMT_REQUIRE_NETWORK_ISOLATION=1 but network isolation is unavailable: %v", err)
		}
		t.Skipf("network isolation unavailable in this environment: %v", err)
	}
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/netiso\n\ngo 1.26.0\n")
	fixture(t, dir, "client.go", `package netiso

import (
	"net"
	"net/http"
	"time"
)

func Fetch(endpoint string) error {
	target := "http://192.0.2.1:9"
	if endpoint != "" {
		target = endpoint
	}
	c := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext,
		},
	}
	resp, err := c.Get(target)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}
`)
	fixture(t, dir, "client_test.go", `package netiso

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := Fetch(srv.URL); err != nil {
		t.Fatalf("loopback fetch failed: %v", err)
	}
}
`)
	// The baseline must prove it runs isolated, independent of whether this
	// host has external connectivity: inside the Linux network namespace only
	// loopback interfaces exist, and the macOS sandbox rejects external
	// connects with EPERM instead of timing out or reporting no route.
	fixture(t, dir, "isolated_test.go", `package netiso

import (
	"errors"
	"net"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestRunsIsolated(t *testing.T) {
	switch runtime.GOOS {
	case "linux":
		ifaces, err := net.Interfaces()
		if err != nil {
			t.Fatal(err)
		}
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback == 0 {
				t.Fatalf("non-loopback interface %q visible: not in an isolated network namespace", iface.Name)
			}
		}
	case "darwin":
		c, err := net.DialTimeout("tcp", "192.0.2.1:9", 2*time.Second)
		if c != nil {
			c.Close()
		}
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("external connect must be rejected by the sandbox with EPERM, got %v", err)
		}
	}
}
`)
	report, err := Run(t.Context(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Full:     true,
		Lines:    []string{"client.go:11"},
		Network:  "none",
		Jobs:     1,
		Timeout:  15 * time.Second,
	})
	if err != nil {
		t.Fatalf("--network none campaign failed: %v", err)
	}
	if report.Killed == 0 {
		t.Fatalf("expected endpoint override removal mutant to be killed under --network none, got %+v", report)
	}
}

func TestMatchFileGlob(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
		wantErr bool
	}{
		{"sample.go", "internal/features/auth/sample.go", true, false},
		{"*_mock.go", "pkg/store/repo_mock.go", true, false},
		{"*_mock.go", "pkg/store/repo.go", false, false},
		{"internal/testdb/**", "internal/testdb/pg.go", true, false},
		{"internal/testdb/**", "internal/testdb/sub/helper.go", true, false},
		{"internal/testdb/**", "internal/engine/pg.go", false, false},
		{"**/sample.go", "sample.go", true, false},
		{"**/sample.go", "a/b/c/sample.go", true, false},
		{"**/sample.go", "a/b/c/other.go", false, false},
		{"./internal/*/sample.go", "internal/auth/sample.go", true, false},
		{"internal/*/sample.go", "internal/a/b/sample.go", false, false},
		{"./sample.go", "sample.go", true, false},
		{"./sample.go", "sub/sample.go", false, false},
		{"./", "a.go", false, true},
		{"", "a.go", false, true},
		{"   ", "a.go", false, true},
		{"[unterminated", "a.go", false, true},
		{"a/[unterminated/b.go", "a/x/b.go", false, true},
	}
	for _, tc := range cases {
		got, err := matchFileGlob(tc.pattern, tc.path)
		if (err != nil) != tc.wantErr {
			t.Errorf("matchFileGlob(%q, %q) err=%v, wantErr=%v", tc.pattern, tc.path, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("matchFileGlob(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestExcludeFilesSkipsMutationsWhileKeepingImports(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/exfile\n\ngo 1.26.0\n")
	fixture(t, dir, "sample/sample.go", `package sample
const SampleDate = "06-03 14:02"
func DefaultLimit() int { return 50 }
`)
	fixture(t, dir, "app/app.go", `package app
import "example.org/exfile/sample"
func Allowed(x int) bool {
	return x >= sample.DefaultLimit()
}
`)
	fixture(t, dir, "app/app_test.go", `package app
import "testing"
func TestAllowed(t *testing.T) {
	if Allowed(49) || !Allowed(50) {
		t.Fatal("fail")
	}
}
`)
	// Verify --list excludes sample/**
	listed, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"./..."},
		Full:         true,
		List:         true,
		ExcludeFiles: []string{"sample/**"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range listed.Findings {
		if strings.HasPrefix(f.File, "sample/") {
			t.Fatalf("--list included excluded file: %+v", f)
		}
	}

	// Verify full campaign compiles & tests app importing sample, while producing 0 findings for sample.go.
	report, err := Run(t.Context(), Config{
		Dir:          dir,
		Patterns:     []string{"./..."},
		Full:         true,
		ExcludeFiles: []string{"**/sample.go"},
		Jobs:         1,
		Timeout:      15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range report.Findings {
		if strings.HasPrefix(f.File, "sample/") {
			t.Fatalf("full run included excluded file: %+v", f)
		}
	}
	if report.Killed == 0 {
		t.Fatalf("expected non-excluded app mutations to be evaluated and killed, got %+v", report)
	}
}
