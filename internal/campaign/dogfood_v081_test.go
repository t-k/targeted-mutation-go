package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDogfoodV081InstrumentedBaselineInventoryMismatch(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/instdiff\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package instdiff\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package instdiff

import (
	"os"
	"testing"
)

func TestDiff(t *testing.T) {
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
	if os.Getenv("TMT_GO_TRACE") == "" {
		t.Run("ordinary_only", func(t *testing.T) {})
	} else {
		t.Run("instrumented_only", func(t *testing.T) {})
	}
}
`)

	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
	})
	if err == nil {
		t.Fatal("expected instrumented baseline inventory mismatch error")
	}
	if report.Evaluation != "baseline-failed" {
		t.Fatalf("expected Evaluation=baseline-failed, got %q", report.Evaluation)
	}
	if report.BaselineFailure == nil {
		t.Fatal("expected BaselineFailure to be populated")
	}
	if report.BaselineFailure.Phase != "instrumented" {
		t.Fatalf("expected Phase=instrumented, got %q", report.BaselineFailure.Phase)
	}
	if report.BaselineFailure.Kind != "inventory-mismatch" {
		t.Fatalf("expected Kind=inventory-mismatch, got %q", report.BaselineFailure.Kind)
	}
	if len(report.BaselineFailure.Packages) != 1 {
		t.Fatalf("expected 1 package status, got %+v", report.BaselineFailure.Packages)
	}
	ps := report.BaselineFailure.Packages[0]
	if ps.Status != "inventory-mismatch" {
		t.Fatalf("expected package status inventory-mismatch, got %q", ps.Status)
	}
	if !slices.Contains(ps.OnlyInBaseline, "run:TestDiff/ordinary_only") || !slices.Contains(ps.OnlyInBaseline, "pass:TestDiff/ordinary_only") {
		t.Fatalf("expected ordinary_only in OnlyInBaseline, got %v", ps.OnlyInBaseline)
	}
	if !slices.Contains(ps.OnlyInInstrumented, "run:TestDiff/instrumented_only") || !slices.Contains(ps.OnlyInInstrumented, "pass:TestDiff/instrumented_only") {
		t.Fatalf("expected instrumented_only in OnlyInInstrumented, got %v", ps.OnlyInInstrumented)
	}

	msg := err.Error()
	for _, want := range []string{
		"instrumented baseline ran different test cases",
		"per-package limit",
		"only in ordinary baseline",
		"ordinary_only",
		"only in instrumented baseline",
		"instrumented_only",
		"--verbose",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected %q in error message, got:\n%s", want, msg)
		}
	}

	raw, marshalErr := json.Marshal(report)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if !strings.Contains(string(raw), `"only_in_baseline"`) || !strings.Contains(string(raw), `"only_in_instrumented"`) {
		t.Errorf("expected diff arrays in JSON report, got: %s", string(raw))
	}

	// Verbose mode should include raw test output section.
	_, errVerbose := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Verbose:  true,
	})
	if errVerbose == nil {
		t.Fatal("expected error in verbose mode")
	}
	if !strings.Contains(errVerbose.Error(), "--- example.org/instdiff ---") {
		t.Errorf("expected raw output section in verbose mode, got:\n%s", errVerbose.Error())
	}
}

func TestDogfoodV081InstrumentedBaselineTimeout(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/insttimeout\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package insttimeout\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package insttimeout

import (
	"os"
	"testing"
	"time"
)

func TestSlowOnTrace(t *testing.T) {
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
	if os.Getenv("TMT_GO_TRACE") != "" {
		time.Sleep(10 * time.Second)
	}
}
`)

	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
		Timeout:  1 * time.Second,
	})
	if err == nil {
		t.Fatal("expected instrumented baseline timeout error")
	}
	if report.Evaluation != "baseline-failed" {
		t.Fatalf("expected Evaluation=baseline-failed, got %q", report.Evaluation)
	}
	if report.BaselineFailure == nil {
		t.Fatal("expected BaselineFailure to be populated")
	}
	if report.BaselineFailure.Phase != "instrumented" {
		t.Fatalf("expected Phase=instrumented, got %q", report.BaselineFailure.Phase)
	}
	if report.BaselineFailure.Kind != "timeout" {
		t.Fatalf("expected Kind=timeout (not inventory-mismatch), got %q (err=%v)", report.BaselineFailure.Kind, err)
	}
	if len(report.BaselineFailure.Packages) != 1 {
		t.Fatalf("expected 1 package status, got %+v", report.BaselineFailure.Packages)
	}
	ps := report.BaselineFailure.Packages[0]
	if ps.Status != "timed-out" {
		t.Fatalf("expected package status timed-out, got %q", ps.Status)
	}
	if !slices.Contains(ps.TimedOutTests, "TestSlowOnTrace") {
		t.Errorf("expected TestSlowOnTrace in TimedOutTests, got %v", ps.TimedOutTests)
	}
	if len(ps.PanicLines) == 0 || !strings.Contains(ps.PanicLines[0], "panic: test timed out after ") {
		t.Errorf("expected panic timeout line in PanicLines, got %v", ps.PanicLines)
	}

	msg := err.Error()
	for _, want := range []string{
		"instrumented baseline timeout",
		"--baseline-timeout",
		"running: TestSlowOnTrace",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected %q in error message, got:\n%s", want, msg)
		}
	}
}

func TestDogfoodV081InstrumentedBaselineUsesBaselineTimeoutFloor(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/instfloor\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package instfloor\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package instfloor

import (
	"os"
	"testing"
	"time"
)

func TestSlowOnlyDuringInstrumentedBaseline(t *testing.T) {
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
	if os.Getenv("TMT_GO_TRACE") != "" && os.Getenv("TMT_GO_MUTATION") == "" {
		time.Sleep(1200 * time.Millisecond)
	}
}
`)

	// Explicit --timeout is 600ms, but --baseline-timeout is 5s.
	// Instrumented baseline must use max(Timeout, BaselineTimeout) = 5s and succeed.
	report, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		Timeout:                 600 * time.Millisecond,
		BaselineTimeout:         5 * time.Second,
		BaselineTimeoutExplicit: true,
	})
	if err != nil {
		t.Fatalf("expected instrumented baseline to respect --baseline-timeout floor, got error: %v", err)
	}
	if report.Evaluation == "baseline-failed" {
		t.Fatalf("expected campaign to succeed, got evaluation=%q", report.Evaluation)
	}
}

func TestDogfoodV081DiffInventoryAndBuildInstrumentedFailure(t *testing.T) {
	// 1. diffInventory: missing, extra, and multiplicity differences.
	onlyBase, onlyInst := diffInventory(
		[]string{"run:TestA", "pass:TestA", "run:TestB", "pass:TestB", "run:TestDup", "run:TestDup"},
		[]string{"run:TestA", "skip:TestA", "run:TestC", "pass:TestC", "run:TestDup"},
	)
	if !slices.Contains(onlyBase, "pass:TestA") || !slices.Contains(onlyBase, "run:TestB") || !slices.Contains(onlyBase, "run:TestDup (baseline 2 vs instrumented 1)") {
		t.Fatalf("unexpected onlyBase: %v", onlyBase)
	}
	if !slices.Contains(onlyInst, "skip:TestA") || !slices.Contains(onlyInst, "run:TestC") {
		t.Fatalf("unexpected onlyInst: %v", onlyInst)
	}

	// 2. buildInstrumentedBaselineFailure covers line truncation, multi-package sorting, failed/build-error/build-timeout/cancelled.
	s := session{cfg: Config{Verbose: false, BuildTimeout: 5 * time.Minute}}
	bf, msg := s.buildInstrumentedBaselineFailure([]prepareOutcome{
		{pkg: "example.org/ok", status: "passed", kind: "passed", elapsed: 500 * time.Millisecond},
		{pkg: "example.org/trunc", status: "inventory-mismatch", kind: "inventory-mismatch", elapsed: 2 * time.Second,
			onlyInBaseline: []string{"run:TestMissing"}, lineTruncated: true, detail: "raw-trunc", err: errors.New("diff")},
		{pkg: "example.org/bld", status: "build-error", kind: "build-error", elapsed: 1500 * time.Millisecond, detail: "compile error line 1\ncompile error line 2", err: errors.New("build")},
	}, 2*time.Minute, nil)
	if bf.Phase != "instrumented" || bf.Kind != "inventory-mismatch" {
		t.Fatalf("unexpected bf header: %+v", bf)
	}
	if len(bf.Packages) != 3 || bf.Packages[0].Package != "example.org/trunc" || bf.Packages[1].Package != "example.org/bld" || bf.Packages[2].Package != "example.org/ok" {
		t.Fatalf("unexpected package sort order: %+v", bf.Packages)
	}
	if !strings.Contains(bf.Packages[1].Detail, "compile error line 1") {
		t.Fatalf("expected build-error Detail in JSON package status, got %+v", bf.Packages[1])
	}
	if !strings.Contains(msg, "64 KiB") || !strings.Contains(msg, "compile error line 1") || !strings.Contains(msg, "--verbose") {
		t.Fatalf("unexpected formatted message:\n%s", msg)
	}

	// 3. build-timeout is distinct from build-error and suggests --build-timeout.
	bfBT, msgBT := s.buildInstrumentedBaselineFailure([]prepareOutcome{
		{pkg: "example.org/slowbuild", status: "build-timeout", kind: "build-timeout", elapsed: 5 * time.Minute, detail: "killed", err: errors.New("timeout")},
	}, 2*time.Minute, nil)
	if bfBT.Kind != "build-timeout" || !strings.Contains(msgBT, "--build-timeout") {
		t.Fatalf("unexpected build-timeout failure: %+v\n%s", bfBT, msgBT)
	}

	// 4. Cancelled context produces cancelled kind.
	bfCancel, msgCancel := s.buildInstrumentedBaselineFailure([]prepareOutcome{
		{pkg: "example.org/p", status: "interrupted", kind: "cancelled"},
	}, 2*time.Minute, context.Canceled)
	if bfCancel.Kind != "cancelled" || !strings.Contains(msgCancel, "instrumented baseline cancelled") {
		t.Fatalf("unexpected cancelled failure: %+v\n%s", bfCancel, msgCancel)
	}
}

func TestDogfoodV081PassingTestPrintingTimeoutPrefixDoesNotFailBaseline(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/printtimeout\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package printtimeout\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package printtimeout

import (
	"fmt"
	"testing"
)

func TestPrintsTimeoutPrefixAndPasses(t *testing.T) {
	fmt.Println("panic: test timed out after 5s")
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
}
`)

	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
	})
	if err != nil {
		t.Fatalf("passing test that prints timeout prefix must not fail baseline: %v", err)
	}
	if report.Evaluation == "baseline-failed" {
		t.Fatalf("unexpected baseline-failed: %+v", report.BaselineFailure)
	}
}

func TestDogfoodV081ParentContextCancelInPrepareClassifiedAsCancelled(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "instrumented.started")
	fixture(t, dir, "go.mod", "module example.org/parentctx\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package parentctx\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package parentctx

import (
	"os"
	"testing"
	"time"
)

func TestSlowOnTrace(t *testing.T) {
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
	if os.Getenv("TMT_GO_TRACE") != "" {
		_ = os.WriteFile(`+"`"+marker+"`"+`, []byte("started"), 0600)
		time.Sleep(10 * time.Second)
	}
}
`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(marker); err == nil {
				cancel()
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()

	report, err := Run(ctx, Config{
		Dir:      dir,
		Patterns: []string{"."},
		Timeout:  30 * time.Second,
	})
	<-done
	if err == nil {
		t.Fatal("expected parent context cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected errors.Is(err, context.Canceled), got: %v", err)
	}
	if report.Evaluation != "baseline-failed" || report.BaselineFailure == nil {
		t.Fatalf("expected baseline-failed report, got evaluation=%q bf=%+v", report.Evaluation, report.BaselineFailure)
	}
	if report.BaselineFailure.Phase != "instrumented" || report.BaselineFailure.Kind != "cancelled" {
		t.Fatalf("expected phase=instrumented kind=cancelled, got %+v", report.BaselineFailure)
	}
	if len(report.BaselineFailure.Packages) != 1 || report.BaselineFailure.Packages[0].Status != "interrupted" {
		t.Fatalf("expected package status interrupted, got %+v", report.BaselineFailure.Packages)
	}
}
