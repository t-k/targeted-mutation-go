package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func deletionsModule(t *testing.T) string {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":      "module example.org/deletions\n\ngo 1.26.0\n",
		"del.go":      "package deletions\n\nvar calls int\n\nfunc note() { calls++ }\n\nfunc Record(kind int) {\n\tnote()\n\tswitch kind {\n\tcase 1:\n\t\tnote()\n\t}\n}\n",
		"del_test.go": "package deletions\n\nimport \"testing\"\n\nfunc TestRecord(t *testing.T) { Record(1) }\n",
	})
	return dir
}

// F-06: rules that delete code have an empty replacement. Every format must
// still say what the mutation did.
func TestBatch2DeletionsAreDescribed(t *testing.T) {
	dir := deletionsModule(t)
	descriptions := map[string]string{"statement-remove": "(delete statement)", "empty-block": "(empty block)", "empty-case": "(empty case)"}
	analyze := func(args ...string) string {
		t.Helper()
		code, out, errOut := runCLI(append([]string{"analyze", "--dir", dir, "--no-config", "--full", "--lines", "del.go:8-12"}, args...)...)
		if code != 0 && code != 2 {
			t.Fatalf("%v: exit %d: %s", args, code, errOut)
		}
		return out
	}
	for _, args := range [][]string{nil, {"--list"}} {
		text := analyze(args...)
		markdown := analyze(append(args, "--format", "markdown")...)
		for rule, description := range descriptions {
			evidence := ` \[[a-z-]+\]`
			if args != nil { // A preview runs nothing, so no candidate has evidence.
				evidence = ""
			}
			if line := regexp.MustCompile(`  mutation: ` + regexp.QuoteMeta(description) + evidence + `\n`); !line.MatchString(text) {
				t.Errorf("%v: text does not describe %s:\n%s", args, rule, text)
			}
			if !strings.Contains(markdown, description) {
				t.Errorf("%v: Markdown does not describe %s:\n%s", args, rule, markdown)
			}
		}
		seen := make(map[string]bool)
		checkFinding := func(format string, raw json.RawMessage) {
			t.Helper()
			var fields map[string]any
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if _, ok := fields["mutation"].(string); !ok {
				t.Errorf("%v: %s finding without mutation: %s", args, format, raw)
			}
			rule, _ := fields["rule"].(string)
			seen[format+" "+rule] = true
		}
		var report struct{ Findings []json.RawMessage }
		if err := json.Unmarshal([]byte(analyze(append(args, "--format", "json")...)), &report); err != nil {
			t.Fatal(err)
		}
		for _, raw := range report.Findings {
			checkFinding("json", raw)
		}
		for line := range strings.Lines(analyze(append(args, "--format", "jsonl")...)) {
			var record struct {
				Type    string
				Finding json.RawMessage
			}
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatal(err)
			}
			if record.Type == "finding" {
				checkFinding("jsonl", record.Finding)
			}
		}
		for rule := range descriptions {
			if !seen["json "+rule] || !seen["jsonl "+rule] {
				t.Errorf("%v: the fixture has no %s finding", args, rule)
			}
		}
	}
}

// The description must not leak into IDs or baselines of earlier versions.
func TestBatch2DeletionsKeepTheirIDs(t *testing.T) {
	dir := deletionsModule(t)
	report, _ := analyzeJSON(t, dir, "--no-config", "--full", "--lines=del.go:8")
	ids := make(map[string]string)
	for _, f := range report.Findings {
		ids[f.Rule] = f.ID
	}
	// Recorded with v0.11.0.
	if want := "92dc0f7baa18b80c6ee3b5805f15ccb9"; ids["statement-remove"] != want {
		t.Errorf("statement-remove ID %q, want %q", ids["statement-remove"], want)
	}
	baseline := filepath.Join(t.TempDir(), "baseline.json")
	if code, _, errOut := runCLI("baseline", "--dir", dir, "--no-config", "--full", "--out", baseline, "."); code != 0 {
		t.Fatalf("baseline: exit %d: %s", code, errOut)
	}
	if again, code := analyzeJSON(t, dir, "--no-config", "--full", "--baseline", baseline); code != 0 || again.Suppressed == 0 {
		t.Errorf("the baseline does not suppress its own findings: exit %d, %+v", code, again)
	}
}

// F-09: --report-only shows the number of sites of the saved run.
func TestBatch2ReportOnlyKeepsSites(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":        "module example.org/sites\n\ngo 1.26.0\n",
		"sites.go":      "package sites\n\nfunc In(x int) bool { return x >= 10 && x < 20 }\n",
		"sites_test.go": "package sites\n\nimport \"testing\"\n\nfunc TestIn(t *testing.T) {\n\tif In(5) || !In(15) {\n\t\tt.Fatal(\"range\")\n\t}\n}\n",
	})
	checkpoint := filepath.Join(t.TempDir(), "campaign.jsonl")
	live, _ := analyzeJSON(t, dir, "--no-config", "--checkpoint", checkpoint)
	if live.Sites != 3 { // two comparisons and &&
		t.Fatalf("the fixture has %d sites", live.Sites)
	}
	saved, _ := analyzeJSON(t, dir, "--no-config", "--checkpoint", checkpoint, "--report-only")
	if saved.Sites != live.Sites {
		t.Errorf("--report-only has %d sites, want %d", saved.Sites, live.Sites)
	}
	if _, out, errOut := runCLI("analyze", "--dir", dir, "--no-config", "--checkpoint", checkpoint, "--report-only", "--format", "markdown"); !strings.Contains(out, ", 3 sites,") {
		t.Errorf("Markdown lost the sites:\n%s%s", out, errOut)
	}
}

// F-14: the warning must not claim that everything was evaluated and finished.
func TestBatch2InterruptedWarningCountsIncomplete(t *testing.T) {
	for want, report := range map[string]campaign.Report{
		"(0 unevaluated, 2 incomplete)": {Interrupted: true, Incomplete: 2},
		"(3 unevaluated, 5 incomplete)": {Interrupted: true, Unevaluated: 3, Incomplete: 5},
	} {
		var out, errOut bytes.Buffer
		code := executeWithRunner(context.Background(), []string{"analyze", "--dir", t.TempDir(), "--no-config"}, strings.NewReader(""), &out, &errOut,
			func(context.Context, campaign.Config) (campaign.Report, error) { return report, nil })
		if code != 3 || !strings.Contains(errOut.String(), want) {
			t.Errorf("exit %d, want %q in %q", code, want, errOut.String())
		}
	}
}
