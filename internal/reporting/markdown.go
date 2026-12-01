package reporting

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

// FileGapSummary holds per-file gap counts derived from the rendered gap findings.
type FileGapSummary struct {
	File          string
	Total         int
	InputGaps     int
	AssertionGaps int
	OtherGaps     int
}

// SummarizeGapsByFile groups gap findings by file in deterministic sorted order.
// The sum of Total across all returned entries always equals the number of gap findings.
func SummarizeGapsByFile(findings []campaign.Finding) []FileGapSummary {
	byFile := make(map[string]*FileGapSummary)
	for _, f := range findings {
		if !IsGap(f.Status) {
			continue
		}
		s := byFile[f.File]
		if s == nil {
			s = &FileGapSummary{File: f.File}
			byFile[f.File] = s
		}
		s.Total++
		switch f.Status {
		case "input-gap":
			s.InputGaps++
		case "assertion-gap":
			s.AssertionGaps++
		default:
			s.OtherGaps++
		}
	}
	out := make([]FileGapSummary, 0, len(byFile))
	for _, s := range byFile {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b FileGapSummary) int {
		return strings.Compare(a.File, b.File)
	})
	return out
}

// WriteMarkdown renders a complete GitHub-flavored Markdown report covering
// normal, listed, incomplete, interrupted, and baseline-failed campaigns.
func WriteMarkdown(w io.Writer, report campaign.Report) error {
	var b strings.Builder
	b.WriteString("# Targeted Mutation Report\n\n")

	if report.Evaluation == "baseline-failed" && report.BaselineFailure != nil {
		bf := report.BaselineFailure
		fmt.Fprintf(&b, "**Status:** Baseline failed (%s)\n\n", mdCode(bf.Kind))
		if bf.Message != "" {
			fmt.Fprintf(&b, "%s\n\n", mdText(bf.Message))
		}
		if len(bf.Packages) > 0 {
			b.WriteString("| Package | Status | Detail |\n")
			b.WriteString("| --- | --- | --- |\n")
			for _, pkg := range bf.Packages {
				fmt.Fprintf(&b, "| %s | %s | %s |\n", mdCellCode(pkg.Package), mdCellCode(pkg.Status), mdCellText(pkg.Detail))
			}
			b.WriteByte('\n')
		}
		_, err := io.WriteString(w, b.String())
		return err
	}

	if report.Evaluation == "listed" {
		fmt.Fprintf(&b, "**Mode:** List preview — %d sites, %d candidates", report.Sites, len(report.Findings))
		if report.Suppressed > 0 {
			fmt.Fprintf(&b, ", %d suppressed", report.Suppressed)
		}
		b.WriteString("\n\n")
		if len(report.Findings) > 0 {
			b.WriteString("| Location | Rule | Expression | Mutation |\n")
			b.WriteString("| --- | --- | --- | --- |\n")
			for _, f := range report.Findings {
				loc := fmt.Sprintf("%s:%d:%d", f.File, f.Line, f.Column)
				fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` |\n",
					mdCell(loc), mdCell(f.Rule), mdCell(f.Expression), mdCell(f.Mutation))
			}
			b.WriteByte('\n')
		}
		_, err := io.WriteString(w, b.String())
		return err
	}

	var gaps []campaign.Finding
	var others []campaign.Finding
	for _, f := range report.Findings {
		if IsGap(f.Status) {
			gaps = append(gaps, f)
		} else if f.Status != "non-viable" {
			others = append(others, f)
		}
	}

	if report.Interrupted {
		fmt.Fprintf(&b, "> **Warning:** Campaign interrupted (%d unevaluated, %d incomplete).\n\n",
			report.Unevaluated, report.Incomplete)
	} else if report.Incomplete > 0 {
		fmt.Fprintf(&b, "> **Warning:** Campaign incomplete (%d incomplete).\n\n", report.Incomplete)
	}

	fmt.Fprintf(&b, "**Summary:** %d gaps (%d suppressed), %d killed, %d unreached, %d sites, %d incomplete\n\n",
		len(gaps), report.Suppressed, report.Killed, report.Unreached, report.Sites, report.Incomplete)

	fileSummaries := SummarizeGapsByFile(gaps)
	if len(fileSummaries) > 0 {
		b.WriteString("## Gaps by File\n\n")
		b.WriteString("| File | Gaps | Input Gaps | Assertion Gaps | Other |\n")
		b.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
		for _, s := range fileSummaries {
			fmt.Fprintf(&b, "| `%s` | %d | %d | %d | %d |\n",
				mdCell(s.File), s.Total, s.InputGaps, s.AssertionGaps, s.OtherGaps)
		}
		b.WriteByte('\n')
	}

	if len(gaps) == 0 {
		b.WriteString("No unsuppressed test gaps found.\n")
	} else {
		b.WriteString("## Findings\n\n")
		for _, f := range gaps {
			label := strings.ToUpper(strings.ReplaceAll(f.Status, "-", " "))
			fmt.Fprintf(&b, "### %s `%s:%d:%d`\n\n", mdInline(label), mdInline(f.File), f.Line, f.Column)
			if f.Rule != "" {
				fmt.Fprintf(&b, "- **Rule:** `%s`\n", mdInline(f.Rule))
			}
			if f.Expression != "" {
				fmt.Fprintf(&b, "- **Expression:** `%s`\n", mdInline(f.Expression))
			}
			if f.Mutation != "" {
				if f.Evidence != "" {
					fmt.Fprintf(&b, "- **Mutation:** `%s` (%s)\n", mdInline(f.Mutation), mdText(f.Evidence))
				} else {
					fmt.Fprintf(&b, "- **Mutation:** `%s`\n", mdInline(f.Mutation))
				}
			}
			if len(f.Interval) == 2 {
				fmt.Fprintf(&b, "- **Observed-equivalent thresholds:** `%s..%s`\n", mdInline(f.Interval[0]), mdInline(f.Interval[1]))
			}
			if f.Witness != nil {
				if f.Witness.Call != "" {
					fmt.Fprintf(&b, "- **Witness:** `%s == %t` (mutant: `%t`)\n", mdInline(f.Witness.Call), f.Witness.Original, f.Witness.Mutant)
				} else if f.Witness.Operand != "" {
					fmt.Fprintf(&b, "- **Witness:** `%s = %s` (original: `%t`, mutant: `%t`)\n",
						mdInline(f.Witness.Operand), mdInline(f.Witness.Input), f.Witness.Original, f.Witness.Mutant)
				}
			}
			if f.SourceWitness != nil && f.SourceWitness.Call != "" {
				fmt.Fprintf(&b, "- **Verified witness:** `%s` (original `%s`, mutant `%s`)\n",
					mdInline(f.SourceWitness.Call), mdInline(f.SourceWitness.Original), mdInline(f.SourceWitness.Mutated))
			}
			if len(f.Tests) > 0 {
				fmt.Fprintf(&b, "- **Tests:** `%s`\n", mdInline(strings.Join(f.Tests, ", ")))
			}
			if f.Detail != "" {
				fmt.Fprintf(&b, "- **Detail:** %s\n", mdText(f.Detail))
			}
			if f.LikelyEquivalent != nil {
				fmt.Fprintf(&b, "- **Likely equivalent:** %s\n", mdText(f.LikelyEquivalent.Reason))
				if f.LikelyEquivalent.Counterexample != "" {
					fmt.Fprintf(&b, "- **Counterexample:** %s\n", mdText(f.LikelyEquivalent.Counterexample))
				}
				fmt.Fprintf(&b, "- **Suppress:** `%s`\n", mdInline(f.LikelyEquivalent.IgnoreHint))
			}
			if f.ID != "" {
				fmt.Fprintf(&b, "- **ID:** `%s`\n", mdInline(f.ID))
			}
			b.WriteByte('\n')
		}
	}

	if len(others) > 0 {
		b.WriteString("\n## Other Findings\n\n")
		b.WriteString("| Status | Location | Rule | Detail |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		for _, f := range others {
			loc := fmt.Sprintf("%s:%d:%d", f.File, f.Line, f.Column)
			detail := f.Detail
			if detail == "" {
				detail = f.Expression
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n",
				mdCellCode(f.Status), mdCellCode(loc), mdCellCode(f.Rule), mdCellText(detail))
		}
		b.WriteByte('\n')
	}

	_, err := io.WriteString(w, b.String())
	return err
}

func mdInline(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "`", "'")
	return strings.TrimSpace(s)
}

func mdCell(s string) string {
	s = mdInline(s)
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

func mdCode(s string) string {
	s = mdInline(s)
	return "`" + s + "`"
}

func mdCellCode(s string) string {
	return "`" + mdCell(s) + "`"
}

func mdText(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"\\", "\\\\",
		"`", "\\`",
		"*", "\\*",
		"_", "\\_",
		"[", "\\[",
		"]", "\\]",
		"|", "\\|",
	)
	return replacer.Replace(s)
}

func mdCellText(s string) string {
	return mdText(s)
}
