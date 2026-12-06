package reporting

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func reviewV099ID(f campaign.Finding) string { return f.ID }

// Markdown must strip terminal escapes, C0/C1 controls, and BiDi controls from
// every rendered field, as text output already does.
func TestReviewV099MarkdownStripsControlAndBidi(t *testing.T) {
	dirty := "a\x1b[31mred\x1b[0m‮evil⁦x⁩\x07\x00\u0085\u009b2Jz"
	rep := campaign.Report{Findings: []campaign.Finding{{
		ID: "id-" + dirty, Status: "input-gap", File: "f" + dirty + ".go", Line: 1, Column: 1,
		Rule: "r" + dirty, Expression: "e" + dirty, Mutation: "m" + dirty, Evidence: "ev" + dirty,
		Detail: "d" + dirty + "\nsecond", Tests: []string{"T" + dirty},
		Witness:          &campaign.Witness{Call: "F" + dirty + "()", Verified: true, Code: "code" + dirty + "\nline2"},
		LikelyEquivalent: &campaign.LikelyEquivalent{Reason: "why" + dirty, Counterexample: "ce" + dirty, IgnoreHint: "hint" + dirty},
	}, {
		Status: "unreached", File: "o" + dirty + ".go", Line: 2, Rule: "r" + dirty, Detail: "od" + dirty,
	}}}
	var buf bytes.Buffer
	if err := WriteMarkdown(&buf, rep); err != nil {
		t.Fatal(err)
	}
	assertNoUnsafeRunes(t, buf.String())

	// Baseline-failed and listed reports go through the same helpers.
	bf := campaign.Report{Evaluation: "baseline-failed", BaselineFailure: &campaign.BaselineFailure{
		Kind: "k" + dirty, Message: "msg" + dirty,
		Packages: []campaign.BaselinePackageStatus{{Package: "p" + dirty, Status: "s" + dirty, Detail: "d" + dirty}},
	}}
	buf.Reset()
	if err := WriteMarkdown(&buf, bf); err != nil {
		t.Fatal(err)
	}
	assertNoUnsafeRunes(t, buf.String())
	listed := campaign.Report{Evaluation: "listed", Findings: rep.Findings}
	buf.Reset()
	if err := WriteMarkdown(&buf, listed); err != nil {
		t.Fatal(err)
	}
	assertNoUnsafeRunes(t, buf.String())
}

func assertNoUnsafeRunes(t *testing.T, s string) {
	t.Helper()
	for i, r := range s {
		if r == '\n' {
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == 0x202E || r == 0x2066 || r == 0x2069 {
			t.Fatalf("unsafe rune U+%04X at byte %d in markdown:\n%q", r, i, s)
		}
	}
	if strings.Contains(s, "[31m") || strings.Contains(s, "2Jz") {
		t.Fatalf("escape sequence parameters leaked into markdown:\n%q", s)
	}
}

// A code block must not be closed early by backticks inside the snippet.
func TestReviewV099MarkdownFenceLongerThanContent(t *testing.T) {
	code := "x := `a`\n```\n# injected heading\n````\ny := 1"
	rep := campaign.Report{Findings: []campaign.Finding{{
		ID: "w1", Status: "input-gap", File: "a.go", Line: 1,
		Witness:       &campaign.Witness{Call: "F()", Verified: true, Code: code},
		SourceWitness: &campaign.SourceWitness{Call: "G()", Verified: true, Code: code},
	}}}
	var buf bytes.Buffer
	if err := WriteMarkdown(&buf, rep); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Count(out, "`````go\n") != 2 {
		t.Fatalf("expected 5-backtick fences around snippets containing ````, got:\n%s", out)
	}
	if !strings.Contains(out, "\n# injected heading\n") {
		t.Fatalf("snippet body must be preserved verbatim inside the fence:\n%s", out)
	}
	// The plain snippet keeps the conventional three-backtick fence.
	rep.Findings[0].Witness.Code = "x := 1"
	rep.Findings[0].SourceWitness = nil
	buf.Reset()
	if err := WriteMarkdown(&buf, rep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\n```go\nx := 1\n```\n") {
		t.Fatalf("expected default fence, got:\n%s", buf.String())
	}
}

// SARIF 2.1.0 §3.27.10: if kind is not "fail", level must be "none".
func TestReviewV099SARIFKindLevelConsistency(t *testing.T) {
	for status, o := range sarifOutcomes {
		if o.kind != "fail" && o.level != "none" {
			t.Errorf("status %s: kind=%s level=%s violates SARIF 2.1.0 3.27.10", status, o.kind, o.level)
		}
	}
	statuses := []string{"unknown-status"}
	for status := range sarifOutcomes {
		statuses = append(statuses, status)
	}
	for _, status := range statuses {
		var buf bytes.Buffer
		rep := campaign.Report{Findings: []campaign.Finding{{ID: "x", Status: status, File: "a.go", Line: 1}}}
		if err := WriteSARIF(&buf, rep, reviewV099ID); err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Runs []struct {
				Results []struct {
					Kind  string `json:"kind"`
					Level string `json:"level"`
				} `json:"results"`
			} `json:"runs"`
		}
		if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		for _, r := range doc.Runs[0].Results {
			if r.Kind != "fail" && r.Level != "none" {
				t.Errorf("status %s rendered kind=%s level=%s", status, r.Kind, r.Level)
			}
		}
	}
	// untested stays visible in code scanning as a note, so it is a fail result.
	if o := sarifOutcomes["untested"]; o.kind != "fail" || o.level != "note" {
		t.Errorf("untested: kind=%s level=%s, want fail/note", o.kind, o.level)
	}
}

func reviewV099BaselineReport() campaign.Report {
	return campaign.Report{Findings: []campaign.Finding{{ID: "b1", Status: "input-gap", File: "a.go", Line: 1, Rule: "boundary", Expression: "x > 1", Mutation: "x >= 1"}}}
}

// publishBaseline keeps the existing file mode.
func TestReviewV099BaselinePreservesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "baseline.json")
	if err := WriteBaseline(path, reviewV099BaselineReport(), reviewV099ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteBaseline(path, reviewV099BaselineReport(), reviewV099ID); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0644 {
		t.Fatalf("expected 0644 to be preserved, got %v", info.Mode().Perm())
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if err := WriteBaseline(path, reviewV099BaselineReport(), reviewV099ID); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0640 {
		t.Fatalf("expected 0640 to be preserved, got %v", info.Mode().Perm())
	}
	// A new baseline is readable like any other generated project file (0644 minus umask),
	// never the private 0600 of a temp file.
	fresh := filepath.Join(dir, "fresh.json")
	if err := WriteBaseline(fresh, reviewV099BaselineReport(), reviewV099ID); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, nil, 0644); err != nil {
		t.Fatal(err)
	}
	want, _ := os.Stat(probe)
	got, _ := os.Stat(fresh)
	if got.Mode().Perm() != want.Mode().Perm() {
		t.Fatalf("new baseline mode %v, want %v (0644 with umask)", got.Mode().Perm(), want.Mode().Perm())
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".tmt-baseline-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

// publishBaseline refuses to replace a symlink, and leaves the link and its target untouched.
func TestReviewV099BaselineRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	shared := filepath.Join(dir, "shared.json")
	if err := WriteBaseline(shared, reviewV099BaselineReport(), reviewV099ID); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(shared)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "baseline.json")
	if err := os.Symlink(shared, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	rep := reviewV099BaselineReport()
	rep.Findings = append(rep.Findings, campaign.Finding{ID: "b2", Status: "input-gap", File: "a.go", Line: 2})
	err = WriteBaseline(link, rep, reviewV099ID)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
	if fi, lerr := os.Lstat(link); lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink must be kept, lstat=%v err=%v", fi, lerr)
	}
	after, _ := os.ReadFile(shared)
	if !bytes.Equal(before, after) {
		t.Fatal("symlink target must not change")
	}
}

// Markdown must read weakened/likely-equivalent counts from the reconciled fields.
func TestReviewV099MarkdownUsesReconciledCounts(t *testing.T) {
	rep := campaign.Report{WeakenedTests: 2, LikelyEquivalent: 1}
	var buf bytes.Buffer
	if err := WriteMarkdown(&buf, rep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "2 weakened-test, 1 likely-equivalent") {
		t.Fatalf("expected reconciled counts in summary, got:\n%s", buf.String())
	}
}
