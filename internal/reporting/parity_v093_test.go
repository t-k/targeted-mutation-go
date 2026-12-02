package reporting

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func TestBaselineMetadataGuardPICT(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "verification", "pict", "dogfood-v0.9.3.tsv"))
	if err != nil {
		t.Fatalf("read PICT table: %v", err)
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(strings.TrimSpace(normalized), "\n")
	if len(lines) < 2 {
		t.Fatalf("empty PICT table")
	}
	header := strings.Split(lines[0], "\t")
	if len(header) != 3 || header[0] != "IDMatch" || header[1] != "EntryFormat" || header[2] != "FindingStatus" {
		t.Fatalf("unexpected PICT header: %v", header)
	}

	statusMap := map[string]string{
		"input_gap":     "input-gap",
		"assertion_gap": "assertion-gap",
		"killed":        "killed",
		"error":         "error",
	}

	for rowIdx, line := range lines[1:] {
		cols := strings.Split(line, "\t")
		if len(cols) != 3 {
			t.Fatalf("row %d: unexpected column count %d", rowIdx+1, len(cols))
		}
		idMatch, entryFmt, statusKey := cols[0], cols[1], cols[2]
		name := strings.Join(cols, "/")
		t.Run(name, func(t *testing.T) {
			finding := campaign.Finding{
				ID:           "id-primary",
				LegacyID:     "id-legacy",
				IdentityFile: "pkg/quote.go",
				Status:       statusMap[statusKey],
				File:         "pkg/quote.go",
				Line:         10,
				Column:       12,
				Rule:         "threshold",
				Expression:   `label == "a  b" && weight >= 2000`,
				Mutation:     `label == "a  b" && weight >= 1999`,
			}

			var targetID string
			switch idMatch {
			case "primary":
				targetID = finding.ID
			case "legacy":
				targetID = finding.LegacyID
			case "none":
				targetID = "id-other"
			default:
				t.Fatalf("unknown IDMatch %q", idMatch)
			}

			var entryJSON string
			switch entryFmt {
			case "string_only":
				b, _ := json.Marshal(targetID)
				entryJSON = string(b)
			case "rich_matching":
				file := finding.File
				if idMatch == "legacy" {
					file = "quote.go"
				}
				b, _ := json.Marshal(BaselineEntry{
					ID:         targetID,
					File:       file,
					Rule:       finding.Rule,
					Expression: finding.Expression,
					Mutation:   finding.Mutation,
					Reason:     "accepted",
				})
				entryJSON = string(b)
			case "rich_whitespace_only":
				b, _ := json.Marshal(BaselineEntry{
					ID:         targetID,
					File:       finding.File,
					Rule:       finding.Rule,
					Expression: "label == \"a  b\"   &&\tweight >=   2000",
					Mutation:   "label == \"a  b\" &&   weight >= 1999",
					Reason:     "accepted-ws",
				})
				entryJSON = string(b)
			case "rich_literal_space_diff":
				b, _ := json.Marshal(BaselineEntry{
					ID:         targetID,
					File:       finding.File,
					Rule:       finding.Rule,
					Expression: `label == "a b" && weight >= 2000`,
					Mutation:   finding.Mutation,
					Reason:     "wrong-literal-space",
				})
				entryJSON = string(b)
			case "rich_rule_mismatch":
				b, _ := json.Marshal(BaselineEntry{
					ID:         targetID,
					File:       finding.File,
					Rule:       "boundary",
					Expression: finding.Expression,
					Mutation:   finding.Mutation,
					Reason:     "wrong-rule",
				})
				entryJSON = string(b)
			case "rich_mutation_mismatch":
				b, _ := json.Marshal(BaselineEntry{
					ID:         targetID,
					File:       finding.File,
					Rule:       finding.Rule,
					Expression: finding.Expression,
					Mutation:   `label == "a  b" && weight > 2000`,
					Reason:     "wrong-mutation",
				})
				entryJSON = string(b)
			case "rich_file_mismatch":
				b, _ := json.Marshal(BaselineEntry{
					ID:         targetID,
					File:       "pkg/other.go",
					Rule:       finding.Rule,
					Expression: finding.Expression,
					Mutation:   finding.Mutation,
					Reason:     "wrong-file",
				})
				entryJSON = string(b)
			default:
				t.Fatalf("unknown EntryFormat %q", entryFmt)
			}

			path := filepath.Join(t.TempDir(), "baseline.json")
			doc := `{"schema": 1, "ids": [` + entryJSON + `]}`
			if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
				t.Fatal(err)
			}
			bl, err := ReadBaseline(path)
			if err != nil {
				t.Fatal(err)
			}

			match := bl.Check(finding, func(f campaign.Finding) string { return f.ID })
			isGap := IsGap(finding.Status)
			wantSuppressed := false
			wantMismatched := false
			if isGap && idMatch != "none" {
				switch entryFmt {
				case "string_only", "rich_matching", "rich_whitespace_only":
					wantSuppressed = true
				default:
					wantMismatched = true
				}
			}
			if match.Suppressed != wantSuppressed || match.Mismatched != wantMismatched {
				t.Fatalf("Check(%s): got {Suppressed:%v Mismatched:%v Detail:%q}, want {Suppressed:%v Mismatched:%v}",
					name, match.Suppressed, match.Mismatched, match.Detail, wantSuppressed, wantMismatched)
			}
			if bl.Suppresses(finding, func(f campaign.Finding) string { return f.ID }) != wantSuppressed {
				t.Fatalf("Suppresses(%s) disagreed with Check", name)
			}
		})
	}
}

func TestWriteBaselineReasonCarryGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	initial := `{
  "schema": 1,
  "ids": [
    {
      "id": "same-id",
      "file": "a.go",
      "rule": "threshold",
      "expression": "weight >= 2000",
      "mutation": "weight >= 1999",
      "reason": "legacy weight rationale"
    },
    {
      "id": "match-id",
      "file": "a.go",
      "rule": "threshold",
      "expression": "price >= 500",
      "mutation": "price >= 499",
      "reason": "keep this reason"
    }
  ]
}`
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	report := campaign.Report{
		Schema:     1,
		Evaluation: "evaluated",
		Findings: []campaign.Finding{
			{
				ID:         "same-id",
				Status:     "input-gap",
				File:       "a.go",
				Line:       5,
				Rule:       "threshold",
				Expression: "delay >= 30",
				Mutation:   "delay >= 29",
			},
			{
				ID:         "match-id",
				Status:     "input-gap",
				File:       "a.go",
				Line:       10,
				Rule:       "threshold",
				Expression: "price   >=  500",
				Mutation:   "price >= 499",
			},
		},
	}
	if _, err := WriteBaselineWithOptions(path, report, func(f campaign.Finding) string { return f.ID }, WriteBaselineOptions{}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Reason("same-id"); got != "" {
		t.Fatalf("expected mismatched entry NOT to inherit old reason, got %q", got)
	}
	if got := reloaded.Reason("match-id"); got != "keep this reason" {
		t.Fatalf("expected matching entry to preserve reason, got %q", got)
	}
}

func TestWriteSARIFRichMessageAndOptionalColumn(t *testing.T) {
	report := campaign.Report{
		Schema: 1,
		Capabilities: &campaign.Capabilities{
			ToolVersion:        "v0.9.3",
			Runner:             "go test",
			OperandRecording:   true,
			ThresholdSynthesis: true,
			Reachability:       true,
		},
		Findings: []campaign.Finding{
			{
				ID:         "gap-1",
				Status:     "input-gap",
				File:       "quote.go",
				Line:       12,
				Column:     0, // intentionally omitted to verify startColumn omission
				Rule:       "threshold",
				Expression: "weight >= 2000",
				Mutation:   "weight >= 1999",
				Interval:   []string{"1501", "2000"},
				Witness: &campaign.Witness{
					Operand:  "weight",
					Input:    "1999",
					Original: false,
					Mutant:   true,
					Call:     "FreeShipping(1999)",
					Verified: true,
				},
				Tests: []string{"TestQuote"},
				LikelyEquivalent: &campaign.LikelyEquivalent{
					Reason:     "boundary rationale",
					IgnoreHint: "// tmt:ignore[threshold]",
				},
			},
		},
	}
	var buf bytes.Buffer
	if err := WriteSARIF(&buf, report, func(f campaign.Finding) string { return f.ID }); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Runs []struct {
			Results []struct {
				Message   struct{ Text string } `json:"message"`
				Locations []struct {
					PhysicalLocation struct {
						Region map[string]any `json:"region"`
					} `json:"physicalLocation"`
				} `json:"locations"`
			} `json:"results"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	res := doc.Runs[0].Results[0]
	for _, want := range []string{
		"weight >= 2000",
		"weight >= 1999",
		"Observed-equivalent thresholds: 1501..2000",
		"Suggested check: FreeShipping(1999) == false (mutant: true) [verified]",
		"Tests that reached the site: TestQuote",
		"Likely equivalent: boundary rationale",
	} {
		if !strings.Contains(res.Message.Text, want) {
			t.Fatalf("SARIF message.text missing %q:\n%s", want, res.Message.Text)
		}
	}
	if _, hasCol := res.Locations[0].PhysicalLocation.Region["startColumn"]; hasCol {
		t.Fatalf("expected startColumn to be omitted when Column == 0, got %+v", res.Locations[0].PhysicalLocation.Region)
	}
}

func TestMarkdownOptionalColumnAndRevertGrouping(t *testing.T) {
	report := campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{
				ID:        "whole-1",
				Status:    "untested-change",
				File:      "pkg/filter.go",
				Line:      10,
				Column:    0,
				StartLine: 10,
				EndLine:   14,
				Rule:      "revert",
				Mutation:  "restore previous Git hunk",
			},
			{
				ID:        "sub-1",
				Status:    "untested-change",
				File:      "pkg/filter.go",
				Line:      12,
				Column:    15,
				StartLine: 12,
				EndLine:   12,
				Rule:      "revert",
				Mutation:  "remove added && term ready",
			},
			{
				ID:        "sub-overflow",
				Status:    "untested-change",
				File:      "pkg/filter.go",
				Line:      12,
				Column:    20,
				StartLine: 12,
				EndLine:   17,
				Rule:      "revert",
				Mutation:  "remove added && term spanningPastHunk",
			},
			{
				ID:        "sub-outside",
				Status:    "untested-change",
				File:      "pkg/filter.go",
				Line:      40,
				Column:    8,
				StartLine: 40,
				EndLine:   40,
				Rule:      "revert",
				Mutation:  "remove added || term fallback",
			},
		},
	}
	var buf bytes.Buffer
	if err := WriteMarkdown(&buf, report); err != nil {
		t.Fatal(err)
	}
	md := buf.String()
	if strings.Contains(md, "pkg/filter.go:10:0") {
		t.Fatalf("Markdown must omit :0 column when Column == 0:\n%s", md)
	}
	if !strings.Contains(md, "### UNTESTED CHANGE `pkg/filter.go:10`") {
		t.Fatalf("expected whole-hunk heading without :0:\n%s", md)
	}
	if !strings.Contains(md, "- **Contained sub-hunks:**\n  - `pkg/filter.go:12:15`: `remove added && term ready` (ID: `sub-1`)") {
		t.Fatalf("expected contained sub-hunk grouped under whole-hunk:\n%s", md)
	}
	if strings.Contains(md, "### UNTESTED CHANGE `pkg/filter.go:12:15`") {
		t.Fatalf("contained sub-hunk should not emit duplicate top-level heading:\n%s", md)
	}
	if !strings.Contains(md, "### UNTESTED CHANGE `pkg/filter.go:12:20`") {
		t.Fatalf("partially overlapping sub-hunk (EndLine > whole.EndLine) must remain its own heading:\n%s", md)
	}
	if !strings.Contains(md, "### UNTESTED CHANGE `pkg/filter.go:40:8`") {
		t.Fatalf("outside sub-hunk must remain its own heading:\n%s", md)
	}
}

func TestBaselineWorkspaceCrossDirectoryReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	doc := `{
  "schema": 1,
  "ids": [
    {
      "id": "ws-id",
      "file": "rules/policy/rules.go",
      "rule": "threshold",
      "expression": "weight >= 2000",
      "mutation": "weight >= 1999",
      "reason": "workspace root accepted"
    }
  ]
}`
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	bl, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	subdirFinding := campaign.Finding{
		ID:           "ws-id",
		Status:       "input-gap",
		File:         "policy/rules.go",
		IdentityFile: "rules/policy/rules.go",
		Line:         4,
		Column:       10,
		Rule:         "threshold",
		Expression:   "weight >= 2000",
		Mutation:     "weight >= 1999",
	}
	match := bl.Check(subdirFinding, func(f campaign.Finding) string { return f.ID })
	if !match.Suppressed || match.Mismatched {
		t.Fatalf("expected workspace-root baseline to suppress subdir finding, got %+v", match)
	}
	// Rewriting from subdir must preserve the reason.
	rep := campaign.Report{Schema: 1, Evaluation: "evaluated", Findings: []campaign.Finding{subdirFinding}}
	if _, err := WriteBaselineWithOptions(path, rep, func(f campaign.Finding) string { return f.ID }, WriteBaselineOptions{}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Reason("ws-id"); got != "workspace root accepted" {
		t.Fatalf("expected reason preserved across subdir rewrite, got %q", got)
	}
	// Now verify the reverse: baseline written from subdir ("policy/rules.go") suppresses root finding ("rules/policy/rules.go").
	rootFinding := subdirFinding
	rootFinding.File = "rules/policy/rules.go"
	if rev := reloaded.Check(rootFinding, func(f campaign.Finding) string { return f.ID }); !rev.Suppressed || rev.Mismatched {
		t.Fatalf("expected subdir baseline to suppress root finding, got %+v", rev)
	}
	// Sibling-module relative path ("../rules/policy/rules.go") also matches canonical IdentityFile.
	siblingFinding := subdirFinding
	siblingFinding.File = "../rules/policy/rules.go"
	if sib := reloaded.Check(siblingFinding, func(f campaign.Finding) string { return f.ID }); !sib.Suppressed || sib.Mismatched {
		t.Fatalf("expected sibling relative path to match canonical IdentityFile, got %+v", sib)
	}
	// Unrelated file with same basename must NOT match.
	otherFinding := subdirFinding
	otherFinding.File = "other/rules.go"
	otherFinding.IdentityFile = "other/rules.go"
	if bad := reloaded.Check(otherFinding, func(f campaign.Finding) string { return f.ID }); bad.Suppressed || !bad.Mismatched {
		t.Fatalf("expected unrelated file to mismatch, got %+v", bad)
	}
	// Legacy checkpoint findings lacking EndLine must NOT be grouped.
	legacyReverts := []campaign.Finding{
		{ID: "w0", Status: "untested-change", File: "a.go", Line: 10, Column: 1, Rule: "revert", Mutation: "restore previous Git hunk"},
		{ID: "s0", Status: "untested-change", File: "a.go", Line: 10, Column: 5, Rule: "revert", Mutation: "remove added && term ok"},
	}
	if subMap, absorbed := GroupSubHunkReverts(legacyReverts); len(subMap) != 0 || len(absorbed) != 0 {
		t.Fatalf("expected findings without EndLine not to be grouped, got subMap=%+v absorbed=%+v", subMap, absorbed)
	}
}
