package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func TestCLIBaselineMetadataMismatchWarnsAndDoesNotSuppress(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/blguard\n\ngo 1.26.0\n")
	write("quote.go", "package blguard\n\nfunc FreeShipping(weight int) bool {\n\treturn weight >= 2000\n}\n")
	write("quote_test.go", "package blguard\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif FreeShipping(1000) {\n\t\tt.Fatal(\"1000\")\n\t}\n\tif !FreeShipping(2000) {\n\t\tt.Fatal(\"2000\")\n\t}\n}\n")

	baselinePath := filepath.Join(dir, ".tmt-baseline.json")
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"baseline", "--dir", dir, "--out", baselinePath, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("baseline creation failed (code=%d): stderr=%s", code, errOut.String())
	}

	// Tamper with recorded expression metadata while keeping the exact finding ID.
	data, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(data), "weight >= 2000", "delay >= 30", 1)
	if tampered == string(data) {
		t.Fatalf("expected baseline JSON to contain expression 'weight >= 2000': %s", string(data))
	}
	if err := os.WriteFile(baselinePath, []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--baseline", baselinePath, "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected mismatched baseline NOT to suppress gap (want exit 2), got %d\nstdout=%s\nstderr=%s",
			code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "did not match finding metadata") {
		t.Fatalf("expected stderr warning for baseline metadata mismatch, got: %s", errOut.String())
	}
}

func TestCLIOptionalColumnExplainAndInputGapTestsLabel(t *testing.T) {
	// 1. writeText: Column == 0 omits :0, input-gap Tests uses "tests that reached the site",
	//    and contained sub-hunks group under whole-hunk revert.
	report := campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{
				ID:         "ig-1",
				Status:     "input-gap",
				File:       "quote.go",
				Line:       7,
				Column:     0,
				Rule:       "threshold",
				Expression: "weight >= 2000",
				Mutation:   "weight >= 1999",
				Tests:      []string{"TestQuote"},
			},
			{
				ID:        "whole-1",
				Status:    "untested-change",
				File:      "filter.go",
				Line:      10,
				Column:    1,
				StartLine: 10,
				EndLine:   15,
				Rule:      "revert",
				Mutation:  "restore previous Git hunk",
			},
			{
				ID:        "sub-1",
				Status:    "untested-change",
				File:      "filter.go",
				Line:      12,
				Column:    9,
				StartLine: 12,
				EndLine:   12,
				Rule:      "revert",
				Mutation:  "remove added && term ok",
			},
		},
	}
	var textBuf bytes.Buffer
	if err := writeText(&textBuf, report, false); err != nil {
		t.Fatal(err)
	}
	text := textBuf.String()
	if strings.Contains(text, "quote.go:7:0") || !strings.Contains(text, "INPUT GAP quote.go:7\n") {
		t.Fatalf("expected quote.go:7 without :0, got:\n%s", text)
	}
	if !strings.Contains(text, "  tests that reached the site: TestQuote\n") {
		t.Fatalf("expected input-gap Tests label 'tests that reached the site', got:\n%s", text)
	}
	if !strings.Contains(text, "  contained sub-hunks:\n    - filter.go:12:9: remove added && term ok (id: sub-1)\n") {
		t.Fatalf("expected contained sub-hunk grouped under whole-hunk in text output, got:\n%s", text)
	}
	if strings.Count(text, "UNTESTED CHANGE ") != 1 {
		t.Fatalf("expected 1 top-level UNTESTED CHANGE heading, got:\n%s", text)
	}

	// 2. explain: Column == 0 omits :0 and non-ignoreable rule "audit" does NOT suggest // tmt:ignore[audit].
	explainReport := campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{
				ID:     "audit-1",
				Status: "audit-disagreement",
				File:   "quote.go",
				Line:   9,
				Column: 0,
				Rule:   "audit",
				Detail: "probe verdict killed, source verdict survived",
			},
		},
	}
	rawJSON, err := json.Marshal(explainReport)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := ExecuteWithStdin(context.Background(), []string{"explain", "--from", "-", "audit-1"}, bytes.NewReader(rawJSON), &out, &errOut)
	if code != 0 {
		t.Fatalf("explain failed: code=%d stderr=%s", code, errOut.String())
	}
	explained := out.String()
	if strings.Contains(explained, "quote.go:9:0") || !strings.Contains(explained, "AUDIT DISAGREEMENT quote.go:9\n") {
		t.Fatalf("explain should omit :0 column:\n%s", explained)
	}
	if strings.Contains(explained, "tmt:ignore") {
		t.Fatalf("explain must not suggest // tmt:ignore for non-ignoreable rule 'audit':\n%s", explained)
	}

	// 3. emitTodosFile: includes [id], source tests comment, and omits :0 when Column == 0.
	todoPath := filepath.Join(t.TempDir(), "gap_todos_test.go")
	written, _, err := emitTodosFile(todoPath, report)
	if err != nil {
		t.Fatal(err)
	}
	if written != 3 {
		t.Fatalf("expected 3 todo stubs, got %d", written)
	}
	todoBytes, err := os.ReadFile(todoPath)
	if err != nil {
		t.Fatal(err)
	}
	todoSrc := string(todoBytes)
	if strings.Contains(todoSrc, "quote.go:7:0") {
		t.Fatalf("todos must not emit :0 column:\n%s", todoSrc)
	}
	if !strings.Contains(todoSrc, "// source tests: TestQuote") {
		t.Fatalf("todos missing source tests comment:\n%s", todoSrc)
	}
	if !strings.Contains(todoSrc, "[ig-1]") {
		t.Fatalf("todos t.Skip message missing [findingID]:\n%s", todoSrc)
	}
}

func TestCLICapabilitiesInJSONAndJSONL(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.org/capcli\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cap.go"), []byte("package capcli\nfunc Positive(n int) bool { return n > 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cap_test.go"), []byte("package capcli\nimport \"testing\"\nfunc TestPositive(t *testing.T) { if !Positive(1) || Positive(0) { t.Fatal() } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "json", "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errOut.String())
	}
	var rep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Capabilities == nil {
		t.Fatalf("expected capabilities section in JSON report")
	}
	if rep.Capabilities.Runner != "go test" || !rep.Capabilities.OperandRecording || !rep.Capabilities.ThresholdSynthesis || !rep.Capabilities.Reachability || rep.Capabilities.ToolVersion == "" {
		t.Fatalf("unexpected capabilities: %+v", rep.Capabilities)
	}

	// Verify --report-only restores capabilities from checkpoint header metadata for --source-only and --conventional.
	for _, tc := range []struct {
		name               string
		extraFlag          string
		wantOperandRec     bool
		wantThresholdSynth bool
	}{
		{"source-only", "--source-only", false, false},
		{"conventional", "--conventional", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cpPath := filepath.Join(t.TempDir(), tc.name+".ckpt")
			out.Reset()
			errOut.Reset()
			c := Execute(context.Background(), []string{"analyze", "--dir", dir, tc.extraFlag, "--checkpoint", cpPath, "."}, &out, &errOut)
			if c != 0 && c != 2 {
				t.Fatalf("checkpoint run %s failed: code=%d stderr=%s", tc.name, c, errOut.String())
			}
			out.Reset()
			errOut.Reset()
			c = Execute(context.Background(), []string{"analyze", "--dir", dir, "--checkpoint", cpPath, "--report-only", "--format", "json"}, &out, &errOut)
			if c != 0 && c != 2 {
				t.Fatalf("--report-only %s failed: code=%d stderr=%s", tc.name, c, errOut.String())
			}
			var ro campaign.Report
			if err := json.Unmarshal(out.Bytes(), &ro); err != nil {
				t.Fatal(err)
			}
			if ro.Capabilities == nil {
				t.Fatalf("expected capabilities in --report-only output for %s", tc.name)
			}
			if ro.Capabilities.OperandRecording != tc.wantOperandRec || ro.Capabilities.ThresholdSynthesis != tc.wantThresholdSynth {
				t.Fatalf("--report-only %s capabilities=%+v, want operand_recording=%v threshold_synthesis=%v",
					tc.name, ro.Capabilities, tc.wantOperandRec, tc.wantThresholdSynth)
			}
		})
	}
}

func TestCLIRealInputGapSARIFAndTodosIncludeReachedPackages(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/reachpkg\n\ngo 1.26.0\n")
	write("quote.go", "package reachpkg\n\nfunc FreeShipping(weight int) bool {\n\treturn weight >= 2000\n}\n")
	write("quote_test.go", "package reachpkg\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif FreeShipping(1000) {\n\t\tt.Fatal(\"1000\")\n\t}\n\tif !FreeShipping(2000) {\n\t\tt.Fatal(\"2000\")\n\t}\n}\n")

	todoPath := filepath.Join(t.TempDir(), "real_gap_todos_test.go")
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "sarif", "--emit-todos", todoPath, "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected exit 2, got %d (stderr=%s)", code, errOut.String())
	}
	sarifStr := out.String()
	if !strings.Contains(sarifStr, "Test packages: example.org/reachpkg") {
		t.Fatalf("expected SARIF message.text to contain reached test package for real input-gap:\n%s", sarifStr)
	}
	if !strings.Contains(sarifStr, "Observed-equivalent thresholds: 1001..2000") {
		t.Fatalf("expected SARIF message.text to contain threshold interval:\n%s", sarifStr)
	}
	todoBytes, err := os.ReadFile(todoPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(todoBytes), "// test packages: example.org/reachpkg") {
		t.Fatalf("expected --emit-todos to include reached test packages comment:\n%s", string(todoBytes))
	}

	// Verify --verify-survivors does not duplicate Packages on replayed input-gap.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--verify-survivors", "--format", "json", "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected exit 2 for --verify-survivors, got %d (stderr=%s)", code, errOut.String())
	}
	var rep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) == 0 || len(rep.Findings[0].Packages) != 1 || rep.Findings[0].Packages[0] != "example.org/reachpkg" {
		t.Fatalf("expected exactly 1 deduplicated package on --verify-survivors input-gap, got %+v", rep.Findings)
	}
}

func TestCLIReportOnlyBaselineWorkspaceReuse(t *testing.T) {
	wsDir := t.TempDir()
	modDir := filepath.Join(wsDir, "rules")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(wsDir, rel)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.work", "go 1.26.0\n\nuse ./rules\n")
	write("rules/go.mod", "module example.org/rules\n\ngo 1.26.0\n")
	write("rules/quote.go", "package rules\n\nfunc FreeShipping(weight int) bool {\n\treturn weight >= 2000\n}\n")
	write("rules/quote_test.go", "package rules\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif FreeShipping(1000) {\n\t\tt.Fatal(\"1000\")\n\t}\n\tif !FreeShipping(2000) {\n\t\tt.Fatal(\"2000\")\n\t}\n}\n")

	// 1. Create baseline from workspace root.
	baselinePath := filepath.Join(wsDir, ".tmt-baseline.json")
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"baseline", "--dir", wsDir, "--out", baselinePath, "./rules/..."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("root baseline failed: code=%d stderr=%s", code, errOut.String())
	}

	// 2. Run checkpointed campaign from subdir with --verify-survivors so finding is persisted.
	cpPath := filepath.Join(t.TempDir(), "sub.ckpt")
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", modDir, "--verify-survivors", "--checkpoint", cpPath, "--baseline", baselinePath, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("subdir analyze with root baseline failed: code=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}

	// 3. Re-render via --report-only --baseline from subdir; must still suppress (exit 0) without metadata mismatch.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", modDir, "--checkpoint", cpPath, "--report-only", "--baseline", baselinePath}, &out, &errOut)
	if code != 0 {
		t.Fatalf("--report-only --baseline failed: code=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if strings.Contains(errOut.String(), "did not match finding metadata") {
		t.Fatalf("unexpected baseline mismatch warning in --report-only: %s", errOut.String())
	}
}
