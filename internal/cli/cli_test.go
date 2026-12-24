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
	"github.com/t-k/targeted-mutation-go/internal/reporting"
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
	for _, config := range configCandidates {
		t.Run(config, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{
				"go.mod": "module example.org/nethook\n\ngo 1.26.0\n",
				"app.go": "package nethook\n\nfunc Ok(x int) bool { return x > 0 }\n",
				config:   "[analyze]\nafter_abnormal_exit = \"echo host-escape\"\n",
			} {
				writeProjectFile(t, dir, name, content)
			}
			var stdout, stderr bytes.Buffer
			code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--network", "none", "."}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("expected exit 1 when auto-loaded %s sets after_abnormal_exit with --network none, got %d (stderr=%s)", config, code, stderr.String())
			}
			// The path relative to --dir tells the candidates apart.
			if !strings.Contains(stderr.String(), "after_abnormal_exit from auto-loaded "+config+" is disallowed with --network none") {
				t.Fatalf("unexpected stderr: %s", stderr.String())
			}
		})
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

func TestUnknownFlagDidYouMean(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--formt", "json", "."}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 for unknown flag, got %d", code)
	}
	if !strings.Contains(stderr.String(), "did you mean --format?") {
		t.Fatalf("expected flag suggestion in stderr, got:\n%s", stderr.String())
	}
}

func TestTextUnreachedFileCollapseAndFileSummary(t *testing.T) {
	rep := campaign.Report{
		Schema:    1,
		Sites:     5,
		Unreached: 2,
		Findings: []campaign.Finding{
			{ID: "g1", Status: "input-gap", File: "a.go", Line: 10, Column: 5, Rule: "boundary", Expression: "x >= 10", Mutation: "x >= 9"},
			{ID: "g2", Status: "assertion-gap", File: "b.go", Line: 20, Column: 8, Rule: "boundary", Expression: "y > 0", Mutation: "y >= 0",
				LikelyEquivalent: &campaign.LikelyEquivalent{
					Reason:     "zero-clamp guard",
					IgnoreHint: "// tmt:ignore[boundary@8:y >= 0] zero-clamp guard",
				}},
			{Status: "unreached", File: "dead.go", Line: 5, Column: 2, Expression: "a > 1"},
			{Status: "unreached", File: "dead.go", Line: 9, Column: 2, Expression: "b > 2"},
		},
	}
	rep.Reconcile()
	var buf bytes.Buffer
	if err := writeText(&buf, rep, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "UNREACHED FILE dead.go (2 unreached sites; consider --exclude-file)") {
		t.Fatalf("expected collapsed UNREACHED FILE line, got:\n%s", out)
	}
	if strings.Contains(out, "UNREACHED dead.go:5:2") {
		t.Fatalf("expected individual unreached lines to be collapsed, got:\n%s", out)
	}
	if !strings.Contains(out, "Gaps by file:") || !strings.Contains(out, "a.go: 1") || !strings.Contains(out, "b.go: 1") {
		t.Fatalf("expected per-file gap summary in text output, got:\n%s", out)
	}
	if !strings.Contains(out, "likely-equivalent: zero-clamp guard") || !strings.Contains(out, "suppress: // tmt:ignore[boundary@8:y >= 0] zero-clamp guard") {
		t.Fatalf("expected likely-equivalent lines in text output, got:\n%s", out)
	}
}

func TestExplainCommandJSONJSONLAndStdin(t *testing.T) {
	dir := t.TempDir()
	rep := campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{
				ID:         "abc111111111",
				Status:     "input-gap",
				File:       "calc.go",
				Line:       12,
				Column:     9,
				Rule:       "boundary",
				Expression: "x >= 10",
				Mutation:   "x >= 9",
				Tests:      []string{"TestCalc"},
			},
			{
				ID:         "abc222222222",
				Status:     "assertion-gap",
				File:       "calc.go",
				Line:       24,
				Column:     11,
				Rule:       "rounding-mode",
				Expression: "Round",
				Mutation:   "Ceil",
			},
		},
	}
	jsonBytes, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	jsonPath := filepath.Join(dir, "report.json")
	if err := os.WriteFile(jsonPath, jsonBytes, 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Exact ID from --from JSON.
	var out, errOut bytes.Buffer
	code := ExecuteWithStdin(context.Background(), []string{"explain", "abc111111111", "--from", jsonPath}, nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("explain exact ID failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "INPUT GAP calc.go:12:9") || !strings.Contains(out.String(), "// tmt:ignore[boundary@9:x >= 9]") {
		t.Fatalf("unexpected explain output:\n%s", out.String())
	}

	// 2. file:line:col via stdin pipe.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "--from", "-", "calc.go:24:11"}, bytes.NewReader(jsonBytes), &out, &errOut)
	if code != 0 {
		t.Fatalf("explain stdin location failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "ASSERTION GAP calc.go:24:11") {
		t.Fatalf("unexpected stdin explain output:\n%s", out.String())
	}

	// 3. Unique prefix via JSONL stdin.
	var jsonlBuf bytes.Buffer
	if err := reporting.WriteJSONL(&jsonlBuf, rep, findingID); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "--from", "-", "abc2"}, bytes.NewReader(jsonlBuf.Bytes()), &out, &errOut)
	if code != 0 {
		t.Fatalf("explain jsonl prefix failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "abc222222222") {
		t.Fatalf("expected abc222222222, got:\n%s", out.String())
	}

	// 4. Ambiguous prefix -> exit 1.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "abc", "--from", jsonPath}, nil, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "ambiguous ID prefix") {
		t.Fatalf("expected ambiguous prefix error, got code=%d stderr=%q", code, errOut.String())
	}

	// 5. Not found -> exit 1.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "zzz999", "--from", jsonPath}, nil, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "no finding matched") {
		t.Fatalf("expected not found error, got code=%d stderr=%q", code, errOut.String())
	}
}

func TestEmitTodosSafetyAndGeneration(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package calc\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Zero gaps -> must NOT create file.
	zeroPath := filepath.Join(dir, "zero_todos_test.go")
	n, _, err := emitTodosFile(zeroPath, campaign.Report{Findings: []campaign.Finding{{Status: "killed"}}})
	if err != nil || n != 0 {
		t.Fatalf("expected (0, nil) for zero gaps, got (%d, %v)", n, err)
	}
	if _, statErr := os.Lstat(zeroPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected zero-gap emit-todos NOT to create file, statErr=%v", statErr)
	}

	// 2. With gaps -> creates valid gofmt'd test file with inferred package name.
	outPath := filepath.Join(dir, "tmt_todos_test.go")
	rep := campaign.Report{
		Findings: []campaign.Finding{
			{ID: "g1", Status: "input-gap", File: "calc.go", Line: 10, Column: 5, Rule: "boundary", Expression: "x >= 10", Mutation: "x >= 9"},
		},
	}
	n, _, err = emitTodosFile(outPath, rep)
	if err != nil || n != 1 {
		t.Fatalf("expected (1, nil), got (%d, %v)", n, err)
	}
	content, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "package calc") || !strings.Contains(string(content), `t.Skip("TODO: cover input-gap at calc.go:10:5 (boundary) [g1]")`) {
		t.Fatalf("unexpected todo test content:\n%s", content)
	}

	// 3. Refuses to overwrite existing file.
	if _, _, err := emitTodosFile(outPath, rep); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("expected overwrite refusal for existing file, got %v", err)
	}

	// 4. Refuses to overwrite existing symlink (even dangling symlink).
	linkPath := filepath.Join(dir, "symlink_todos_test.go")
	if err := os.Symlink(filepath.Join(dir, "nonexistent_target.go"), linkPath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if _, _, err := emitTodosFile(linkPath, rep); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("expected overwrite refusal for dangling symlink, got %v", err)
	}

	// 5. Refuses non-_test.go filename so generated stubs cannot pollute production builds.
	nonTestPath := filepath.Join(dir, "todo.go")
	if _, _, err := emitTodosFile(nonTestPath, rep); err == nil || !strings.Contains(err.Error(), "must end with _test.go") {
		t.Fatalf("expected _test.go filename enforcement, got %v", err)
	}

	// 6. Reserved Go keyword directory name (e.g. range/) falls back to valid package name.
	kwDir := filepath.Join(dir, "range")
	kwPath := filepath.Join(kwDir, "todos_test.go")
	if n, _, err := emitTodosFile(kwPath, rep); err != nil || n != 1 {
		t.Fatalf("expected valid generation in keyword dir, got (%d, %v)", n, err)
	}
	kwContent, err := os.ReadFile(kwPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kwContent), "package tmt_todo_test") {
		t.Fatalf("expected fallback package name tmt_todo_test, got:\n%s", kwContent)
	}

	// 7. Directory with //go:build ignore package main file resolves real buildable package name.
	bcDir := filepath.Join(dir, "buildconstrained")
	if err := os.MkdirAll(bcDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bcDir, "a_gen.go"), []byte("//go:build ignore\n\npackage main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bcDir, "z_lib.go"), []byte("package lib\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bcPath := filepath.Join(bcDir, "todos_test.go")
	if n, _, err := emitTodosFile(bcPath, rep); err != nil || n != 1 {
		t.Fatalf("expected valid generation skipping build-ignored file, got (%d, %v)", n, err)
	}
	bcContent, err := os.ReadFile(bcPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bcContent), "package lib") {
		t.Fatalf("expected package lib (skipping //go:build ignore package main), got:\n%s", bcContent)
	}
}

func TestTextOutputFindingIDAndLikelyEquivalentTally(t *testing.T) {
	rep := campaign.Report{
		Schema:   1,
		Sites:    2,
		Killed:   1,
		Survived: 2,
		Findings: []campaign.Finding{
			{
				ID:         "id-normal-001",
				Status:     "input-gap",
				File:       "calc.go",
				Line:       10,
				Column:     5,
				Rule:       "boundary",
				Expression: "x >= 10",
				Mutation:   "x >= 9",
			},
			{
				ID:         "id-likely-002",
				Status:     "input-gap",
				File:       "calc.go",
				Line:       20,
				Column:     8,
				Rule:       "boundary",
				Expression: "y <= 0",
				Mutation:   "y < 0",
				LikelyEquivalent: &campaign.LikelyEquivalent{
					Reason:     "zero-clamp guard",
					IgnoreHint: "// tmt:ignore[boundary@8:y < 0] zero-clamp guard",
				},
			},
		},
	}
	rep.Reconcile()
	var buf bytes.Buffer
	if err := writeText(&buf, rep, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "  id: id-normal-001\n") || !strings.Contains(out, "  id: id-likely-002\n") {
		t.Fatalf("expected finding IDs in text output, got:\n%s", out)
	}
	if !strings.Contains(out, "2 survived (1 likely-equivalent)") {
		t.Fatalf("expected likely-equivalent tally in text summary, got:\n%s", out)
	}
}

func TestExplainFileLineAndAmbiguousContext(t *testing.T) {
	dir := t.TempDir()
	rep := campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{ID: "deadbeef1111", Status: "input-gap", File: "calc.go", Line: 12, Column: 5, Rule: "boundary", Expression: "x >= 10", Mutation: "x >= 9"},
			{ID: "deadbeef2222", Status: "assertion-gap", File: "calc.go", Line: 12, Column: 18, Rule: "negation", Expression: "x >= 10", Mutation: "x < 10"},
			{ID: "cafebabe3333", Status: "input-gap", File: "other.go", Line: 30, Column: 4, Rule: "rounding-mode", Expression: "Round", Mutation: "Ceil"},
		},
	}
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	jsonPath := filepath.Join(dir, "report.json")
	if err := os.WriteFile(jsonPath, data, 0644); err != nil {
		t.Fatal(err)
	}

	// 1. file:line (column omitted) returns all findings on that line.
	var out, errOut bytes.Buffer
	code := ExecuteWithStdin(context.Background(), []string{"explain", "calc.go:12", "--from", jsonPath}, nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("explain file:line failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "deadbeef1111") || !strings.Contains(out.String(), "deadbeef2222") {
		t.Fatalf("expected both findings on calc.go:12, got:\n%s", out.String())
	}

	// 2. file:line:col narrows to the exact column.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "calc.go:12:18", "--from", jsonPath}, nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("explain file:line:col failed (%d): %s", code, errOut.String())
	}
	if strings.Contains(out.String(), "deadbeef1111") || !strings.Contains(out.String(), "deadbeef2222") {
		t.Fatalf("expected only calc.go:12:18, got:\n%s", out.String())
	}

	// 3. Ambiguous ID prefix lists rule and location for each candidate (sanitized to single line).
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "deadbeef", "--from", jsonPath}, nil, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1 on ambiguous prefix, got %d", code)
	}
	errMsg := errOut.String()
	if !strings.Contains(errMsg, "deadbeef1111 (boundary at calc.go:12:5)") || !strings.Contains(errMsg, "deadbeef2222 (negation at calc.go:12:18)") {
		t.Fatalf("expected candidate rule and location in ambiguous prefix error, got: %q", errMsg)
	}

	// 4. Ambiguous prefix with embedded newlines/tabs stays on a single sanitized line.
	dirtyRep := campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{ID: "ab1", Status: "input-gap", File: "a.go\nfake:1", Line: 1, Column: 1, Rule: "r\t1"},
			{ID: "ab2", Status: "input-gap", File: "b.go", Line: 2, Column: 2, Rule: "r2"},
		},
	}
	dirtyJSON, _ := json.Marshal(dirtyRep)
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "--from", "-", "ab"}, bytes.NewReader(dirtyJSON), &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1 on dirty ambiguous prefix, got %d", code)
	}
	trimmedErr := strings.TrimSuffix(errOut.String(), "\n")
	if strings.ContainsAny(trimmedErr, "\n\r\t") {
		t.Fatalf("expected single-line sanitized ambiguous error, got %q", errOut.String())
	}
}

func TestExitCodeForReportIgnoreLikelyEquivalent(t *testing.T) {
	le := &campaign.LikelyEquivalent{Reason: "zero-clamp guard", IgnoreHint: "// tmt:ignore[boundary] zero-clamp"}
	cases := []struct {
		name     string
		report   campaign.Report
		baseline bool
		ignoreLE bool
		wantCode int
	}{
		{
			name:     "likely-equivalent fails by default",
			report:   campaign.Report{Findings: []campaign.Finding{{Status: "input-gap", LikelyEquivalent: le}}},
			wantCode: 2,
		},
		{
			name:     "likely-equivalent passes with --ignore-likely-equivalent",
			report:   campaign.Report{Findings: []campaign.Finding{{Status: "input-gap", LikelyEquivalent: le}}},
			ignoreLE: true,
			wantCode: 0,
		},
		{
			name: "weakened-test never ignored even with LikelyEquivalent",
			report: campaign.Report{Findings: []campaign.Finding{
				{Status: "weakened-test", LikelyEquivalent: le},
			}},
			ignoreLE: true,
			wantCode: 2,
		},
		{
			name: "verified witness never ignored even with LikelyEquivalent",
			report: campaign.Report{Findings: []campaign.Finding{
				{Status: "input-gap", LikelyEquivalent: le, Witness: &campaign.Witness{Verified: true}},
			}},
			ignoreLE: true,
			wantCode: 2,
		},
		{
			name: "verified source witness never ignored even with LikelyEquivalent",
			report: campaign.Report{Findings: []campaign.Finding{
				{Status: "source-survivor", LikelyEquivalent: le, SourceWitness: &campaign.SourceWitness{Verified: true}},
			}},
			ignoreLE: true,
			wantCode: 2,
		},
		{
			name: "mixed normal and likely-equivalent still fails",
			report: campaign.Report{Findings: []campaign.Finding{
				{Status: "input-gap", LikelyEquivalent: le},
				{Status: "assertion-gap"},
			}},
			ignoreLE: true,
			wantCode: 2,
		},
		{
			name:     "incomplete still exits 3",
			report:   campaign.Report{Incomplete: 1, Findings: []campaign.Finding{{Status: "input-gap", LikelyEquivalent: le}}},
			ignoreLE: true,
			wantCode: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitCodeForReport(tc.report, tc.baseline, tc.ignoreLE); got != tc.wantCode {
				t.Fatalf("exitCodeForReport = %d, want %d", got, tc.wantCode)
			}
		})
	}
}

func TestCLIIgnoreLikelyEquivalentAndMarkdownSummaryEndToEnd(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/lecli\n\ngo 1.26.0\n")
	write("clamp.go", `package lecli

func ClampZero(x int) int {
	if x <= 0 {
		return 0
	}
	return x
}
`)
	write("clamp_test.go", `package lecli

import "testing"

func TestClampZero(t *testing.T) {
	if ClampZero(-2) != 0 {
		t.Fatal("neg")
	}
	if ClampZero(5) != 5 {
		t.Fatal("pos")
	}
}
`)

	// 1. Default strict run exits 2 and prints finding ID + likely-equivalent tally.
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--comparison", "boundary", "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected strict exit 2, got %d (stderr=%s)\nstdout=%s", code, errOut.String(), out.String())
	}
	if !strings.Contains(out.String(), "  id: ") || !strings.Contains(out.String(), "(1 likely-equivalent)") {
		t.Fatalf("expected finding ID and likely-equivalent tally in text output, got:\n%s", out.String())
	}

	// 2. --ignore-likely-equivalent exits 0 while preserving findings and --write-baseline entries.
	baselinePath := filepath.Join(dir, "baseline.json")
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--comparison", "boundary", "--ignore-likely-equivalent", "--write-baseline", baselinePath, "--format", "markdown", "--markdown-summary", "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("expected exit 0 with --ignore-likely-equivalent, got %d (stderr=%s)\nstdout=%s", code, errOut.String(), out.String())
	}
	md := out.String()
	if !strings.Contains(md, "1 likely-equivalent") || !strings.Contains(md, "<details>\n<summary>Findings (1)</summary>") {
		t.Fatalf("expected compact markdown summary with likely-equivalent tally, got:\n%s", md)
	}
	bl, err := reporting.ReadBaseline(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	// Verify the likely-equivalent finding was still written to baseline.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--comparison", "boundary", "--format", "json", "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected json run exit 2, got %d", code)
	}
	var rep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.LikelyEquivalent != 1 || len(rep.Findings) != 1 || !bl.Suppresses(rep.Findings[0], findingID) {
		t.Fatalf("expected Report.LikelyEquivalent=1 and baseline to contain finding, rep=%+v", rep)
	}

	// 3. --markdown-summary with non-markdown format fails with exit 1.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--format", "text", "--markdown-summary", "."}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "--markdown-summary requires --format markdown") {
		t.Fatalf("expected --markdown-summary format validation error, got code=%d stderr=%q", code, errOut.String())
	}

	// 4. --report-only preserves persisted LikelyEquivalent annotations without re-scanning disk,
	//    and refuses --ignore-likely-equivalent because --report-only does not verify witnesses or completeness.
	cpPath := filepath.Join(dir, "le.ckpt")
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--comparison", "boundary", "--verify-survivors", "--checkpoint", cpPath, "--ignore-likely-equivalent", "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("expected exit 0 with --verify-survivors --checkpoint --ignore-likely-equivalent, got %d (stderr=%s)", code, errOut.String())
	}
	// Refuses --report-only + --ignore-likely-equivalent.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--checkpoint", cpPath, "--report-only", "--ignore-likely-equivalent"}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "--report-only is incompatible with --ignore-likely-equivalent") {
		t.Fatalf("expected --report-only + --ignore-likely-equivalent error, got code=%d stderr=%q", code, errOut.String())
	}
	// Even after overwriting the source file on disk, --report-only preserves the saved LikelyEquivalent annotation.
	write("clamp.go", "package lecli\nfunc ClampZero(x int) int { return x + 99 }\n")
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--checkpoint", cpPath, "--report-only", "--format", "json"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected --report-only exit 2, got %d (stderr=%s)\nstdout=%s", code, errOut.String(), out.String())
	}
	var roRep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &roRep); err != nil {
		t.Fatal(err)
	}
	if roRep.LikelyEquivalent != 1 || len(roRep.Findings) != 1 || roRep.Findings[0].LikelyEquivalent == nil {
		t.Fatalf("expected --report-only to preserve persisted LikelyEquivalent=1, got %+v", roRep)
	}
}

func TestCLIAbsolutePathPatternHint(t *testing.T) {
	// 1. Valid absolute package pattern inside the active module still succeeds (regression check).
	repoDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(repoDir); err == nil {
		repoDir = resolved
	}
	pkgDir := filepath.Join(repoDir, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.org/absok\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "p.go"), []byte("package pkg\nfunc Positive(n int) bool { return n > 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--list", "--dir", repoDir, pkgDir}, &out, &errOut)
	if code != 0 {
		t.Fatalf("expected valid in-module absolute pattern to succeed, got code=%d stderr=%q stdout=%q", code, errOut.String(), out.String())
	}

	// 2. Out-of-module absolute directory (with space, $, and single quote) fails with POSIX shell-quoted --dir hint.
	spaceParent := filepath.Join(t.TempDir(), "my $HOME's project")
	if err := os.MkdirAll(spaceParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spaceParent, "go.mod"), []byte("module example.org/outside\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spaceParent, "a.go"), []byte("package outside\nfunc Positive(n int) bool { return n > 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	quotedParent := "'" + strings.ReplaceAll(spaceParent, "'", `'\''`) + "'"
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--list", "--dir", repoDir, spaceParent}, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1 for out-of-module absolute dir pattern, got %d", code)
	}
	if !strings.Contains(errOut.String(), "did you mean --dir "+quotedParent+" .?") {
		t.Fatalf("expected POSIX single-quoted --dir hint with '.' scope, got stderr=%q", errOut.String())
	}

	// 3. Recursive /... suffix preserves ./... scope in the hint.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--list", "--dir", repoDir, filepath.Join(spaceParent, "...")}, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1 for out-of-module recursive absolute pattern, got %d", code)
	}
	if !strings.Contains(errOut.String(), "did you mean --dir "+quotedParent+" ./...?") {
		t.Fatalf("expected POSIX single-quoted --dir hint with './...' scope, got stderr=%q", errOut.String())
	}

	// 4. Multi-pattern failure with one valid absolute pattern does NOT emit a misleading single-dir hint.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--list", "--dir", repoDir, pkgDir, "./nonexistent"}, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1 for mixed valid+invalid patterns, got %d", code)
	}
	if strings.Contains(errOut.String(), "did you mean --dir") {
		t.Fatalf("multi-pattern failure must NOT suggest narrowing to a single --dir: stderr=%q", errOut.String())
	}
}

func TestCLIDurationDisplayVsJSONSchema(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.org/durcli\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dur.go"), []byte("package durcli\nimport \"time\"\nfunc Norm(d time.Duration) time.Duration {\n\tif d <= 0 {\n\t\td = 30 * time.Second\n\t}\n\treturn d\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dur_test.go"), []byte("package durcli\nimport (\n\t\"testing\"\n\t\"time\"\n)\nfunc TestNorm(t *testing.T) {\n\tif Norm(0) != 30*time.Second || Norm(5*time.Second) != 5*time.Second {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Text output renders human-readable duration units (1ns, 0s..4.999999999s).
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected exit 2, got %d stderr=%q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "d = 1ns") || !strings.Contains(out.String(), "0s..4.999999999s") {
		t.Fatalf("expected duration units in text output, got:\n%s", out.String())
	}

	// Markdown output renders human-readable duration units.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "markdown", "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected exit 2 for markdown, got %d stderr=%q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "d = 1ns") || !strings.Contains(out.String(), "0s..4.999999999s") {
		t.Fatalf("expected duration units in markdown output, got:\n%s", out.String())
	}

	// JSON output preserves base-10 integer strings in schema 1 fields while exposing display fields.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "json", "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected exit 2 for json, got %d stderr=%q", code, errOut.String())
	}
	var rep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Witness == nil {
		t.Fatalf("unexpected findings: %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if f.Witness.Input != "1" || f.Witness.DisplayInput != "1ns" {
		t.Fatalf("expected JSON witness input=1 display_input=1ns, got %+v", f.Witness)
	}
	if len(f.Interval) != 2 || f.Interval[0] != "0" || f.Interval[1] != "4999999999" {
		t.Fatalf("expected JSON threshold_interval base-10 strings, got %v", f.Interval)
	}
	if len(f.DisplayInterval) != 2 || f.DisplayInterval[0] != "0s" || f.DisplayInterval[1] != "4.999999999s" {
		t.Fatalf("expected JSON display_interval duration strings, got %v", f.DisplayInterval)
	}
}
