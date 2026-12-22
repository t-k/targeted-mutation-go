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

func runCLI(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func oldGoModule(t *testing.T) string {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":      "module example.org/old\n\ngo 1.15\n",
		"old.go":      "package old\n\nfunc Big(x int) bool { return x > 5 }\n",
		"old_test.go": "package old\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) {\n\tif Big(5) || !Big(6) {\n\t\tt.Fatal(\"bounds\")\n\t}\n}\n",
	})
	return dir
}

// F-04: the default mode cannot probe a module that declares go < 1.18. No
// format may present that as a clean result.
func TestBatch1OldGoModuleIsNotReportedClean(t *testing.T) {
	dir := oldGoModule(t)
	for _, format := range []string{"text", "json", "jsonl", "markdown", "sarif"} {
		t.Run(format, func(t *testing.T) {
			code, out, errOut := runCLI("analyze", "--dir", dir, "--no-config", "--format", format)
			if code != 3 {
				t.Errorf("exit %d, want 3: %s", code, errOut)
			}
			if strings.Contains(out, "No unsuppressed test gaps found") {
				t.Errorf("an unevaluated module was reported as clean:\n%s", out)
			}
			if format == "jsonl" { // one line per finding, so only stderr can tell
				out = errOut
			}
			for _, want := range []string{"go 1.15", "--full", "--source-only"} {
				if !strings.Contains(out, want) {
					t.Errorf("the report does not mention %q:\n%s", want, out)
				}
			}
			switch format {
			case "json":
				var report campaign.Report
				if err := json.Unmarshal([]byte(out), &report); err != nil {
					t.Fatal(err)
				}
				if report.Evaluation != campaign.EvaluationUnsupportedGo || report.Incomplete != 1 || report.UnsupportedGo == nil || report.UnsupportedGo.Sites != 1 {
					t.Errorf("unexpected JSON report: %s", out)
				}
			case "sarif":
				if !strings.Contains(strings.ReplaceAll(out, " ", ""), `"executionSuccessful":false`) {
					t.Errorf("SARIF claims a successful execution:\n%s", out)
				}
			}
		})
	}
}

func TestBatch1OldGoModuleOtherModes(t *testing.T) {
	dir := oldGoModule(t)
	for _, mode := range []string{"--full", "--source-only"} {
		report, code := analyzeJSON(t, dir, mode)
		if code != 0 && code != 2 || report.Killed == 0 || report.Incomplete != 0 || report.UnsupportedGo != nil {
			t.Errorf("%s: exit %d, %+v", mode, code, report)
		}
	}
	if report, code := analyzeJSON(t, dir, "--list"); code != 0 || report.Incomplete != 0 {
		t.Errorf("--list: exit %d, %+v", code, report)
	}
	output := filepath.Join(t.TempDir(), "baseline.json")
	if code, _, _ := runCLI("baseline", "--dir", dir, "--no-config", "--out", output); code != 3 {
		t.Errorf("baseline: exit %d, want 3", code)
	}
	if _, err := os.Stat(output); err == nil {
		t.Error("a baseline was written without any evaluation")
	}
	// --report-only repeats the diagnosis of the campaign it renders.
	journal := filepath.Join(t.TempDir(), "run.jsonl")
	for _, args := range [][]string{{"--checkpoint", journal}, {"--checkpoint", journal, "--report-only"}} {
		report, code := analyzeJSON(t, dir, args...)
		if code != 3 || report.Incomplete != 1 || report.UnsupportedGo == nil || !strings.Contains(report.UnsupportedGo.Message, "--source-only") {
			t.Errorf("%v: exit %d, %+v", args, code, report)
		}
	}
}

// A module without any comparison stays an ordinary empty result.
func TestBatch1OldGoModuleWithoutSitesIsClean(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":        "module example.org/plain\n\ngo 1.15\n",
		"plain.go":      "package plain\n\nfunc Name() string { return \"plain\" }\n",
		"plain_test.go": "package plain\n\nimport \"testing\"\n\nfunc TestName(t *testing.T) { Name() }\n",
	})
	if report, code := analyzeJSON(t, dir); code != 0 || report.Evaluation != "no-sites" || report.UnsupportedGo != nil {
		t.Errorf("exit %d, %+v", code, report)
	}
}

// F-02: a changed comparison result that no test checks fails the build.
func TestBatch1AdjacentGapExitCode(t *testing.T) {
	for _, tc := range []struct {
		name, check string
		code        int
	}{
		{"unchecked", "_, _ = Big(6), Less(3, 4)", 2},
		{"checked", "if !Big(6) || !Less(3, 4) {\n\t\tt.Fatal(\"adjacent\")\n\t}", 0},
	} {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"go.mod":      "module example.org/toy\n\ngo 1.26.0\n",
			"toy.go":      "package toy\n\nfunc Big(x int) bool     { return x > 5 }\nfunc Less(a, b int) bool { return a < b }\n",
			"toy_test.go": "package toy\n\nimport \"testing\"\n\nfunc TestToy(t *testing.T) {\n\tif Big(5) || !Big(100) || Less(3, 3) || !Less(1, 100) {\n\t\tt.Fatal(\"bounds\")\n\t}\n\t" + tc.check + "\n}\n",
		})
		code, out, errOut := runCLI("analyze", "--dir", dir, "--no-config")
		if code != tc.code || strings.Contains(out, "ASSERTION GAP") != (tc.code == 2) {
			t.Errorf("%s: exit %d, want %d\n%s%s", tc.name, code, tc.code, out, errOut)
		}
	}
}

// F-03: initializer panics are verdicts, so a baseline can be saved.
func TestBatch1BaselineWithInitializerPanic(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":          "module example.org/initial\n\ngo 1.26.0\n",
		"initial.go":      "package initial\n\nvar prefix string\n\nfunc init() {\n\ts := \"abcdefghijkl\"\n\tn := len(s)\n\tif n < 10 {\n\t\ts = s[:n+5]\n\t}\n\tprefix = s\n}\n\nfunc Prefix() string { return prefix }\n",
		"initial_test.go": "package initial\n\nimport \"testing\"\n\nfunc TestPrefix(t *testing.T) {\n\tif Prefix() != \"abcdefghijkl\" {\n\t\tt.Fatal(\"prefix\")\n\t}\n}\n",
	})
	if report, _ := analyzeJSON(t, dir); report.Killed == 0 || report.Incomplete != 0 {
		t.Errorf("expected kills and nothing incomplete: %+v", report)
	}
	output := filepath.Join(t.TempDir(), "baseline.json")
	if code, _, errOut := runCLI("baseline", "--dir", dir, "--no-config", "--out", output); code != 0 {
		t.Errorf("baseline: exit %d: %s", code, errOut)
	}
	if _, err := os.Stat(output); err != nil {
		t.Error(err)
	}
}
