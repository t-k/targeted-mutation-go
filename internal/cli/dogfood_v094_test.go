package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeV094File(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func baselineIDCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		IDs []json.RawMessage `json:"ids"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return len(doc.IDs)
}

func TestCLIV094BaselineScopedComparisonPreservesOutOfScope(t *testing.T) {
	dir := t.TempDir()
	writeV094File(t, dir, "go.mod", "module example.org/basescope\n\ngo 1.26.0\n")
	writeV094File(t, dir, "ship.go", `package basescope

func Free(amount int) bool {
	return amount >= 50
}
`)
	writeV094File(t, dir, "ship_test.go", `package basescope

import "testing"

func TestFree(t *testing.T) {
	if Free(10) {
		t.Fatal("unexpected")
	}
}
`)
	basePath := filepath.Join(t.TempDir(), "base.json")
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"baseline", "--dir", dir, "--full", "--jobs=1", "--out", basePath, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("initial baseline --full failed (%d): %s", code, errOut.String())
	}
	firstCount := baselineIDCount(t, basePath)
	if firstCount < 2 {
		t.Fatalf("expected >= 2 findings in full baseline, got %d", firstCount)
	}

	// Narrowed update with --comparison boundary must NOT wipe out-of-scope entries.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"baseline", "--dir", dir, "--comparison", "boundary", "--jobs=1", "--out", basePath, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("narrowed baseline --comparison boundary failed (%d): %s", code, errOut.String())
	}
	secondCount := baselineIDCount(t, basePath)
	if secondCount != firstCount {
		t.Fatalf("narrowed baseline deleted out-of-scope entries: before=%d after=%d stderr=%s", firstCount, secondCount, errOut.String())
	}

	// Updating a baseline containing a tagged file without --tags must preserve the tagged file's entry.
	writeV094File(t, dir, "tagged.go", "//go:build extra\n\npackage basescope\n\nfunc Extra(x int) bool { return x >= 10 }\n")
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"baseline", "--dir", dir, "--full", "--tags", "extra", "--jobs=1", "--out", basePath, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("baseline --full --tags extra failed (%d): %s", code, errOut.String())
	}
	taggedCount := baselineIDCount(t, basePath)
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"baseline", "--dir", dir, "--full", "--jobs=1", "--out", basePath, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("baseline --full without --tags failed (%d): %s", code, errOut.String())
	}
	afterUntagged := baselineIDCount(t, basePath)
	if afterUntagged != taggedCount {
		t.Fatalf("untagged baseline update wiped tagged file entries: before=%d after=%d", taggedCount, afterUntagged)
	}
}

func TestCLIV094MarkdownNoTestsNoSitesAndVerifiedWitness(t *testing.T) {
	// 1. no-tests markdown header
	dirNoTests := t.TempDir()
	writeV094File(t, dirNoTests, "go.mod", "module example.org/notests\n\ngo 1.26.0\n")
	writeV094File(t, dirNoTests, "a.go", "package notests\n\nfunc F(x int) bool { return x >= 5 }\n")
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dirNoTests, "--format", "markdown", "--jobs=1", "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("no-tests markdown exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "`no-tests`") {
		t.Fatalf("expected `no-tests` notice in Markdown output:\n%s", out.String())
	}

	// 2. verified witness Go snippet in Markdown
	dirWit := t.TempDir()
	writeV094File(t, dirWit, "go.mod", "module example.org/mdwit\n\ngo 1.26.0\n")
	writeV094File(t, dirWit, "a.go", "package mdwit\n\nfunc Free(x int) bool { return x >= 50 }\n")
	writeV094File(t, dirWit, "a_test.go", "package mdwit\n\nimport \"testing\"\n\nfunc TestFree(t *testing.T) { if Free(10) || !Free(50) { t.Fatal() } }\n")
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dirWit, "--verify-witnesses", "--format", "markdown", "--jobs=1", "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("witness markdown exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "`[verified]`") || !strings.Contains(out.String(), "```go") {
		t.Fatalf("expected [verified] badge and Go snippet in Markdown output:\n%s", out.String())
	}
}

func TestCLIV094SARIFOnBaselineFailure(t *testing.T) {
	dir := t.TempDir()
	writeV094File(t, dir, "go.mod", "module example.org/badbase\n\ngo 1.26.0\n")
	writeV094File(t, dir, "a.go", "package badbase\n\nfunc F(x int) bool { return x >= 5 }\n")
	writeV094File(t, dir, "a_test.go", "package badbase\n\nimport \"testing\"\n\nfunc TestFail(t *testing.T) { t.Fatal(\"boom\") }\n")

	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "sarif", "--jobs=1", "."}, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1 on baseline failure, got %d", code)
	}
	if out.Len() == 0 {
		t.Fatal("expected SARIF output on baseline failure, got 0 bytes")
	}
	var log struct {
		Version string `json:"version"`
		Runs    []struct {
			Invocations []struct {
				ExecutionSuccessful        bool `json:"executionSuccessful"`
				ToolExecutionNotifications []struct {
					Level   string `json:"level"`
					Message struct {
						Text string `json:"text"`
					} `json:"message"`
				} `json:"toolExecutionNotifications"`
			} `json:"invocations"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(out.Bytes(), &log); err != nil {
		t.Fatalf("invalid SARIF JSON: %v\n%s", err, out.String())
	}
	if log.Version != "2.1.0" || len(log.Runs) != 1 || len(log.Runs[0].Invocations) != 1 {
		t.Fatalf("unexpected SARIF structure: %+v", log)
	}
	inv := log.Runs[0].Invocations[0]
	if inv.ExecutionSuccessful {
		t.Fatal("expected executionSuccessful=false on baseline failure")
	}
	if len(inv.ToolExecutionNotifications) == 0 {
		t.Fatal("expected toolExecutionNotifications describing baseline failure")
	}
}

func TestCLIV094ExplainSingleJSONLFinding(t *testing.T) {
	singleLine := `{"schema":1,"type":"finding","id":"abc123def456","finding":{"id":"abc123def456","status":"input-gap","file":"ship.go","line":4,"column":12,"rule":"boundary","expression":"x >= 50","mutation":"x > 50"}}` + "\n"
	findings, err := parseReportFindings([]byte(singleLine))
	if err != nil {
		t.Fatalf("parseReportFindings single JSONL finding: %v", err)
	}
	if len(findings) != 1 || findings[0].ID != "abc123def456" {
		t.Fatalf("expected 1 finding with ID abc123def456, got %+v", findings)
	}
}

func TestCLIV094EmitTodosEarlyValidation(t *testing.T) {
	dir := t.TempDir()
	writeV094File(t, dir, "go.mod", "module example.org/earlytodo\n\ngo 1.26.0\n")
	writeV094File(t, dir, "a.go", "package earlytodo\n\nfunc F(x int) bool { return x >= 5 }\n")
	// Deliberately invalid test so we prove validation happens BEFORE running tests!
	writeV094File(t, dir, "a_test.go", "package earlytodo\n\nimport \"testing\"\n\nfunc TestBad(t *testing.T) { t.Fatal(\"should not run\") }\n")

	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--emit-todos", filepath.Join(dir, "bad.txt"), "."}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "_test.go") {
		t.Fatalf("expected early _test.go error, got code=%d stderr=%s", code, errOut.String())
	}

	existing := filepath.Join(dir, "existing_test.go")
	if err := os.WriteFile(existing, []byte("package earlytodo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--emit-todos", existing, "."}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "refusing to overwrite") {
		t.Fatalf("expected early overwrite refusal, got code=%d stderr=%s", code, errOut.String())
	}
}
