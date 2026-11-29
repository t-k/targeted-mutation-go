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

func TestCLIHelpAndInvalidArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
		text string
	}{
		{[]string{"--help"}, 0, "targeted-mutation-go analyze"},
		{[]string{"analyze", "--jobs=0"}, 1, "positive"},
		{[]string{"analyze", "--build-timeout=0s"}, 1, "positive"},
		{[]string{"analyze", "--dir"}, 1, "flag needs an argument"},
		{[]string{"analyze", ".", "--dir"}, 1, "flag needs an argument"},
		{[]string{"analyze", "--format=xml"}, 1, "format"},
		{[]string{"analyze", "--undo-changes"}, 1, "--since"},
		{[]string{"analyze", "--conventional", "--verify-witnesses"}, 1, "--conventional"},
		{[]string{"not-a-command"}, 1, "unknown command"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Execute(context.Background(), tc.args, &stdout, &stderr); code != tc.code ||
			!strings.Contains(stdout.String()+stderr.String(), tc.text) {
			t.Errorf("%v: code %d, stdout %s, stderr %s", tc.args, code, &stdout, &stderr)
		}
	}
}

func TestCLIReportsVerifiedWitnessInJSON(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":   "module example.org/limit\n\ngo 1.26.0\n",
		"limit.go": "package limit\nfunc isFree(x int) bool { return x >= 5000 }\n",
		"limit_test.go": `package limit
import "testing"
func TestFree(t *testing.T) {
	if isFree(4800) || !isFree(5000) { t.Fatal("wrong limit") }
}
`,
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format=json", "--verify-witnesses", "."}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("code %d, stdout %s, stderr %s", code, &stdout, &stderr)
	}
	var report campaign.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Schema != 1 || len(report.Findings) != 1 || report.Findings[0].Witness == nil ||
		!report.Findings[0].Witness.Verified || report.Findings[0].Witness.Input != "4999" {
		t.Fatalf("incorrect report: %s", &stdout)
	}

	// Verify interspersed flags after package pattern and clean --list text summary without empty [].
	stdout.Reset()
	stderr.Reset()
	if listCode := Execute(context.Background(), []string{"analyze", ".", "--dir", dir, "--jobs=1", "--list"}, &stdout, &stderr); listCode != 0 {
		t.Fatalf("--list with interspersed flags failed (%d): %s", listCode, &stderr)
	}
	if strings.Contains(stdout.String(), "[]") || !strings.Contains(stdout.String(), "1 sites, 3 candidates") {
		t.Fatalf("unexpected --list text output:\n%s", &stdout)
	}
	stdout.Reset()
	stderr.Reset()
	if dashCode := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--", "."}, &stdout, &stderr); dashCode != 0 {
		t.Fatalf("--list with -- separator failed (%d): %s", dashCode, &stderr)
	}
}

func TestCLIZeroTestsWarningAndRequireTests(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.org/notests\n\ngo 1.26.0\n",
		"lib.go": "package lib\nfunc Check(x int) bool { return x <= 10 }\n",
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "."}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d: stderr=%s", code, &stderr)
	}
	if !strings.Contains(stderr.String(), "0 tests ran") || !strings.Contains(stderr.String(), "--test-package") {
		t.Fatalf("expected zero-test warning with --test-package hint, got stderr=%q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--require-tests", "."}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 with --require-tests, got %d: stderr=%s", code, &stderr)
	}
	if !strings.Contains(stderr.String(), "0 tests ran") {
		t.Fatalf("expected zero-test error message, got stderr=%q", stderr.String())
	}
}

func TestCLILinesOutOfRangeAndNoSiteHint(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.org/lines\n\ngo 1.26.0\n",
		"topic.go": `package lines

import "strings"

func Allowed(s string) bool {
	return strings.HasPrefix(s, "events.")
}
`,
		"topic_test.go": `package lines
import "testing"
func TestAllowed(t *testing.T) {
	if !Allowed("events.a") { t.Fatal("want true") }
}
`,
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	for _, spec := range []string{"topic.go:999", "topic.go:5-999", "topic.go:9223372036854775807"} {
		stdout.Reset()
		stderr.Reset()
		code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--lines", spec, "."}, &stdout, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "exceeds file length") {
			t.Fatalf("--lines %q: expected out-of-range error (code 1), got code=%d stderr=%q", spec, code, stderr.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--lines", "topic.go:6", "."}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0 for valid line with no default sites, got %d: stderr=%s", code, &stderr)
	}
	if !strings.Contains(stderr.String(), "--full") {
		t.Fatalf("expected --full hint on stderr, got %q", stderr.String())
	}
}

func TestCLIWriteBaselineNotificationAndBaselineCommand(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":   "module example.org/base\n\ngo 1.26.0\n",
		"limit.go": "package base\nfunc Free(x int) bool { return x >= 100 }\n",
		"limit_test.go": `package base
import "testing"
func TestFree(t *testing.T) {
	if Free(80) || !Free(100) { t.Fatal("wrong") }
}
`,
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	baselineFile := filepath.Join(dir, "baseline.json")
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--write-baseline", baselineFile, "."}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("analyze --write-baseline expected exit 2, got %d: stderr=%s", code, &stderr)
	}
	if !strings.Contains(stderr.String(), "wrote baseline") || !strings.Contains(stderr.String(), "(1 findings)") {
		t.Fatalf("expected baseline write notification on stderr, got %q", stderr.String())
	}

	baselineFile2 := filepath.Join(dir, "baseline2.json")
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{"baseline", "--dir", dir, "--jobs=1", "--out", baselineFile2, "."}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("baseline --out expected exit 0, got %d: stderr=%s", code, &stderr)
	}
	if !strings.Contains(stderr.String(), "wrote baseline") || !strings.Contains(stderr.String(), "(1 findings)") {
		t.Fatalf("expected baseline command notification on stderr, got %q", stderr.String())
	}
	if _, err := os.Stat(baselineFile2); err != nil {
		t.Fatalf("baseline file not created: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if badCode := Execute(context.Background(), []string{"baseline", "--dir", dir, "."}, &stdout, &stderr); badCode != 1 {
		t.Fatalf("baseline without --out expected exit 1, got %d", badCode)
	}
}

func TestCLIMethodAssertionDiagnostics(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.org/method\n\ngo 1.26.0\n",
		"policy.go": `package method

type Policy struct {
	Budget int
}

func (p Policy) Affords(charge int) bool {
	return charge <= p.Budget
}
`,
		"policy_test.go": `package method
import "testing"
func TestPolicyBudget(t *testing.T) {
	p := Policy{Budget: 30}
	_ = p.Affords(30)
}
`,
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--suggest-assertions", "--comparison=boundary", "."}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit 2, got %d: stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	out := stdout.String()
	if !strings.Contains(out, "ASSERTION GAP") ||
		!strings.Contains(out, "tests that observed the change: TestPolicyBudget") ||
		!strings.Contains(out, "distinguishing condition: charge == p.Budget (original: true, mutant: false)") ||
		!strings.Contains(out, "assertion code not synthesized:") {
		t.Fatalf("expected method assertion diagnostic details, got:\n%s", out)
	}
}

func TestCLIExternalTestWitnessAndSharedCheckGrouping(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.org/extwitness\n\ngo 1.26.0\n",
		"internal/ingest/policy.go": `package ingest

func WithinBatchLimit(records int) bool {
	return records <= 100
}

func PerBatchCharge(records, percent int) int {
	return (records * percent) / 100
}
`,
		"integration/policy_test.go": `package integration

import (
	"testing"

	"example.org/extwitness/internal/ingest"
)

func TestBatch(t *testing.T) {
	if !ingest.WithinBatchLimit(100) || ingest.WithinBatchLimit(120) {
		t.Fatal("limit mismatch")
	}
	if got := ingest.PerBatchCharge(200, 15); got != 30 {
		t.Fatalf("got %d, want 30", got)
	}
}
`,
	}
	for rel, data := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--full", "--verify-witnesses", "./..."}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit 2, got %d: stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	textOut := stdout.String()
	if !strings.Contains(textOut, "ingest.WithinBatchLimit(101)") {
		t.Fatalf("expected qualified external call ingest.WithinBatchLimit(101), got:\n%s", textOut)
	}
	if !strings.Contains(textOut, "shared check catches 2 mutations:") {
		t.Fatalf("expected grouped shared check in text output, got:\n%s", textOut)
	}
	if !strings.Contains(textOut, "suggested file: integration/policy_witness_test.go") ||
		!strings.Contains(textOut, "package integration") {
		t.Fatalf("expected external package source witness with suggested file, got:\n%s", textOut)
	}

	// JSON output must still contain all individual findings with distinct IDs.
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--full", "--verify-witnesses", "--format=json", "./..."}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("json run expected exit 2, got %d: stderr=%s", code, &stderr)
	}
	var report campaign.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	matching := 0
	for _, f := range report.Findings {
		if f.Witness != nil && f.Witness.Call == "ingest.WithinBatchLimit(101)" {
			matching++
		}
		if f.SourceWitness != nil && f.SourceWitness.Call == "ingest.WithinBatchLimit(101)" {
			matching++
		}
	}
	if matching < 2 {
		t.Fatalf("expected JSON to preserve both findings for ingest.WithinBatchLimit(101), got %d in %+v", matching, report.Findings)
	}
}

func TestWriteTextGroupsDistinctMutantValues(t *testing.T) {
	report := campaign.Report{
		Findings: []campaign.Finding{
			{
				Status: "source-survivor", File: "calc.go", Line: 10, Column: 5,
				Expression: "10", Mutation: "9", Evidence: "source-replay",
				SourceWitness: &campaign.SourceWitness{
					Call: "Calc(1)", Original: "10", Mutated: "9", Verified: true,
					Code: "package calc\n", SuggestedFile: "calc_witness_test.go",
				},
			},
			{
				Status: "source-survivor", File: "calc.go", Line: 10, Column: 5,
				Expression: "10", Mutation: "11", Evidence: "source-replay",
				SourceWitness: &campaign.SourceWitness{
					Call: "Calc(1)", Original: "10", Mutated: "11", Verified: true,
					Code: "package calc\n", SuggestedFile: "calc_witness_test.go",
				},
			},
		},
	}
	var out bytes.Buffer
	if err := writeText(&out, report, false); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "mutant returns: 9") ||
		!strings.Contains(got, "mutant returns: 11") ||
		!strings.Contains(got, "shared check catches 2 mutations: Calc(1) == 10 [verified]") {
		t.Fatalf("expected distinct mutant return values to be preserved, got:\n%s", got)
	}
}

func TestWriteTextMergesSameSuggestedWitnessFileAndWeakenedPreview(t *testing.T) {
	report := campaign.Report{
		Findings: []campaign.Finding{
			{
				Status: "source-survivor", File: "checkout.go", Line: 8, Column: 10,
				Expression: "100", Mutation: "99", Evidence: "source-replay",
				SourceWitness: &campaign.SourceWitness{
					Call: "Discount(10, 10)", Original: "9", Mutated: "10", Verified: true,
					SuggestedFile: "checkout_witness_test.go",
					Code:          "package checkout\n\nimport \"testing\"\n\nfunc TestWitnessA(t *testing.T) {\n\tif got := Discount(10, 10); got != 9 {\n\t\tt.Fatalf(\"got %v, want 9\", got)\n\t}\n}\n",
				},
			},
			{
				Status: "source-survivor", File: "checkout.go", Line: 8, Column: 15,
				Expression: "100", Mutation: "101", Evidence: "source-replay",
				SourceWitness: &campaign.SourceWitness{
					Call: "Discount(100, 100)", Original: "0", Mutated: "100", Verified: true,
					SuggestedFile: "checkout_witness_test.go",
					Code:          "package checkout\n\nimport \"testing\"\n\nfunc TestWitnessB(t *testing.T) {\n\tif got := Discount(100, 100); got != 0 {\n\t\tt.Fatalf(\"got %v, want 0\", got)\n\t}\n}\n",
				},
			},
		},
	}
	var out bytes.Buffer
	if err := writeText(&out, report, false); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Count(got, "package checkout") != 1 {
		t.Fatalf("expected merged text output to contain exactly one package declaration, got:\n%s", got)
	}
	if !strings.Contains(got, "SUGGESTED TEST FILE checkout_witness_test.go") ||
		!strings.Contains(got, "TestWitnessA") || !strings.Contains(got, "TestWitnessB") {
		t.Fatalf("expected merged suggested test file with both functions, got:\n%s", got)
	}

	listed := campaign.Report{
		Evaluation: "listed",
		Sites:      1,
		WeakenedCheck: &campaign.WeakenedCheckPreview{
			Note:             "test files changed since HEAD; analysis will also check unchanged code for weakened tests",
			ChangedTestFiles: []string{"app/checkout/checkout_test.go"},
			TestPackages:     []string{"example.org/app/checkout"},
		},
	}
	var listOut bytes.Buffer
	if err := writeText(&listOut, listed, false); err != nil {
		t.Fatal(err)
	}
	listText := listOut.String()
	if !strings.Contains(listText, "weakened tests") || !strings.Contains(listText, "app/checkout/checkout_test.go") {
		t.Fatalf("expected weakened preview note in listed text output, got:\n%s", listText)
	}
}

func TestCLIV04FlagsAndConfig(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.org/cliv04\n\ngo 1.26.0\n",
		".tmt.toml": `[analyze]
kill_grace = "2s"
infra_retries = 1
checkpoint_reset_on_mismatch = true
`,
		"lib.go":      "package cliv04\nfunc Ok(x int) bool { return x >= 1 }\n",
		"lib_test.go": "package cliv04\nimport \"testing\"\nfunc TestOk(t *testing.T) { if !Ok(1) || Ok(0) { t.Fatal(\"fail\") } }\n",
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "."}, &stdout, &stderr); code != 0 {
		t.Fatalf("expected exit 0 with .tmt.toml v0.4 keys, got %d: %s", code, &stderr)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--kill-grace=-1s", "."}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 for negative --kill-grace, got %d", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--infra-retries=-1", "."}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 for negative --infra-retries, got %d", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--network=bogus", "."}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 for invalid --network, got %d", code)
	}
}

func TestCLIExcludeFilesConfigAndOverride(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.org/cliex\n\ngo 1.26.0\n",
		".tmt.toml": `[analyze]
exclude_files = ["sample.go"]
`,
		"sample.go":   "package cliex\nconst Tag = \"sample\"\n",
		"lib.go":      "package cliex\nfunc Ok(x int) bool { return x >= 1 }\n",
		"lib_test.go": "package cliex\nimport \"testing\"\nfunc TestOk(t *testing.T) { if !Ok(1) || Ok(0) { t.Fatal(\"fail\") } }\n",
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--full", "--format", "json", "."}, &stdout, &stderr); code != 0 {
		t.Fatalf("expected exit 0 with exclude_files in .tmt.toml, got %d: %s", code, &stderr)
	}
	if strings.Contains(stdout.String(), "sample.go") {
		t.Fatalf("expected sample.go to be excluded by .tmt.toml, got %s", stdout.String())
	}
	// CLI --exclude-file overrides .tmt.toml exclude_files
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--full", "--format", "json", "--exclude-file", "lib.go", "."}, &stdout, &stderr); code != 0 {
		t.Fatalf("expected exit 0 with CLI --exclude-file override, got %d: %s", code, &stderr)
	}
	if strings.Contains(stdout.String(), `"file": "lib.go"`) || !strings.Contains(stdout.String(), `"file": "sample.go"`) {
		t.Fatalf("expected CLI --exclude-file to override .tmt.toml, got %s", stdout.String())
	}
	// Invalid glob pattern fails with exit 1
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--exclude-file", "[bad", "."}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 for invalid --exclude-file glob, got %d", code)
	}
}

func TestCLIV07BaselineTimeoutAndReportOnly(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.org/cliv07\n\ngo 1.26.0\n",
		".tmt.toml": `[analyze]
baseline_timeout = "30s"
`,
		"lib.go":      "package cliv07\nfunc Ok(x int) bool { return x >= 1 }\n",
		"lib_test.go": "package cliv07\nimport \"testing\"\nfunc TestOk(t *testing.T) { if !Ok(1) || Ok(0) { t.Fatal(\"fail\") } }\n",
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ckpt := filepath.Join(dir, "ckpt.jsonl")
	var stdout, stderr bytes.Buffer
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--checkpoint", ckpt, "--jobs=1", "."}, &stdout, &stderr); code != 0 {
		t.Fatalf("expected exit 0, got %d: %s", code, &stderr)
	}
	// --report-only without --checkpoint fails with exit 1
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--report-only"}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 for --report-only without --checkpoint, got %d", code)
	}
	// --report-only with --checkpoint renders valid JSON without running tests
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--checkpoint", ckpt, "--report-only", "--format", "json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("expected exit 0 for --report-only, got %d: %s", code, &stderr)
	}
	if !strings.Contains(stdout.String(), `"evaluation": "checkpoint-report"`) {
		t.Fatalf("expected checkpoint-report JSON, got: %s", stdout.String())
	}
	// Negative --baseline-timeout fails with exit 1
	stdout.Reset()
	stderr.Reset()
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--baseline-timeout=-1s", "."}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 for negative --baseline-timeout, got %d", code)
	}
}

func TestBaselineFailedJSONAndJSONLOutput(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":      "module example.org/clibasefail\n\ngo 1.26.0\n",
		"app.go":      "package clibasefail\n\nfunc Ok(x int) bool { return x > 0 }\n",
		"app_test.go": "package clibasefail\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) {\n\tt.Fatal(\"baseline broken\")\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "json", "."}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on baseline failure, got %d (stderr=%s)", code, stderr.String())
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("expected valid JSON on baseline failure, got error %v\nstdout=%s", err, stdout.String())
	}
	if report["evaluation"] != "baseline-failed" {
		t.Fatalf("expected evaluation=baseline-failed, got %v", report["evaluation"])
	}
	if _, ok := report["baseline_failure"]; !ok {
		t.Fatalf("expected baseline_failure object in JSON, got %s", stdout.String())
	}
	if _, ok := report["kill_grace_exited"]; !ok {
		t.Fatalf("expected kill_grace_exited key in JSON, got %s", stdout.String())
	}
	if _, ok := report["kill_grace_expired"]; !ok {
		t.Fatalf("expected kill_grace_expired key in JSON, got %s", stdout.String())
	}

	// JSONL should also emit a valid summary line on baseline failure.
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "jsonl", "."}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on jsonl baseline failure, got %d", code)
	}
	var header map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &header); err != nil {
		t.Fatalf("expected valid JSONL summary line, got error %v\nstdout=%s", err, stdout.String())
	}
	if header["type"] != "summary" {
		t.Fatalf("expected summary record, got %v", header["type"])
	}
	repJSONL, ok := header["report"].(map[string]any)
	if !ok || repJSONL["evaluation"] != "baseline-failed" {
		t.Fatalf("expected evaluation=baseline-failed in JSONL summary report, got %+v", header["report"])
	}
	bfJSONL, ok := repJSONL["baseline_failure"].(map[string]any)
	if !ok || bfJSONL["phase"] != "ordinary" {
		t.Fatalf("expected ordinary baseline_failure in JSONL summary, got %+v", repJSONL["baseline_failure"])
	}
}

func TestNetworkNoneDisallowsAutoLoadedAfterAbnormalExit(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":    "module example.org/nethook\n\ngo 1.26.0\n",
		"app.go":    "package nethook\n\nfunc Ok(x int) bool { return x > 0 }\n",
		".tmt.toml": "[analyze]\nafter_abnormal_exit = \"echo host-escape\"\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--network", "none", "."}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 when auto-loaded .tmt.toml sets after_abnormal_exit with --network none, got %d (stderr=%s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "after_abnormal_exit from auto-loaded .tmt.toml is disallowed with --network none") {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
}

func TestCLIInstrumentedBaselineFailedJSONAndJSONL(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod": "module example.org/cliinstfail\n\ngo 1.26.0\n",
		"app.go": "package cliinstfail\n\nfunc Ok(x int) bool { return x > 0 }\n",
		"app_test.go": `package cliinstfail

import (
	"os"
	"testing"
)

func TestDiff(t *testing.T) {
	if !Ok(1) || Ok(0) {
		t.Fatal("unexpected")
	}
	if os.Getenv("TMT_GO_TRACE") == "" {
		t.Run("base_only", func(t *testing.T) {})
	} else {
		t.Run("inst_only", func(t *testing.T) {})
	}
}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "json", "."}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on instrumented baseline mismatch, got %d (stderr=%s)", code, stderr.String())
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("expected non-empty valid JSON on instrumented baseline failure, got err=%v\nstdout=%s", err, stdout.String())
	}
	if report["evaluation"] != "baseline-failed" {
		t.Fatalf("expected evaluation=baseline-failed, got %v", report["evaluation"])
	}
	bf, ok := report["baseline_failure"].(map[string]any)
	if !ok {
		t.Fatalf("expected baseline_failure object, got %T (%v)", report["baseline_failure"], report["baseline_failure"])
	}
	if bf["phase"] != "instrumented" || bf["kind"] != "inventory-mismatch" {
		t.Fatalf("expected phase=instrumented kind=inventory-mismatch, got %+v", bf)
	}
	if !strings.Contains(stderr.String(), "base_only") || !strings.Contains(stderr.String(), "inst_only") {
		t.Fatalf("expected diff test names in stderr, got:\n%s", stderr.String())
	}

	// JSONL should also emit a valid summary record.
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "jsonl", "."}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on jsonl instrumented baseline failure, got %d", code)
	}
	var header map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &header); err != nil {
		t.Fatalf("expected valid JSONL summary line, got err=%v\nstdout=%s", err, stdout.String())
	}
	if header["type"] != "summary" {
		t.Fatalf("expected summary record, got %v", header["type"])
	}
	repJSONL, ok := header["report"].(map[string]any)
	if !ok || repJSONL["evaluation"] != "baseline-failed" {
		t.Fatalf("expected evaluation=baseline-failed in JSONL summary report, got %+v", header["report"])
	}
	bfJSONL, ok := repJSONL["baseline_failure"].(map[string]any)
	if !ok || bfJSONL["phase"] != "instrumented" || bfJSONL["kind"] != "inventory-mismatch" {
		t.Fatalf("expected instrumented inventory-mismatch baseline_failure in JSONL summary, got %+v", repJSONL["baseline_failure"])
	}
}
