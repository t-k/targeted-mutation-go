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

// MarkdownOptions controls optional formatting in WriteMarkdownWithOptions.
type MarkdownOptions struct {
	// Summary collapses per-gap details inside a <details> block for compact PR comments.
	Summary bool
}

// WriteMarkdown renders a complete GitHub-flavored Markdown report covering
// normal, listed, incomplete, interrupted, and baseline-failed campaigns.
func WriteMarkdown(w io.Writer, report campaign.Report) error {
	return WriteMarkdownWithOptions(w, report, MarkdownOptions{})
}

// WriteMarkdownWithOptions renders a GitHub-flavored Markdown report with options.
func WriteMarkdownWithOptions(w io.Writer, report campaign.Report, opts MarkdownOptions) error {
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
				fmt.Fprintf(&b, "| %s | %s | %s | %s |\n",
					mdCellCode(loc), mdCellCode(f.Rule), mdCellCode(f.Expression), mdCellCode(f.Mutation))
			}
			b.WriteByte('\n')
		}
		_, err := io.WriteString(w, b.String())
		return err
	}

	var gaps []campaign.Finding
	var others []campaign.Finding
	likelyEquiv := 0
	for _, f := range report.Findings {
		if IsGap(f.Status) {
			gaps = append(gaps, f)
			if f.LikelyEquivalent != nil {
				likelyEquiv++
			}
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

	if likelyEquiv > 0 {
		fmt.Fprintf(&b, "**Summary:** %d gaps (%d suppressed, %d likely-equivalent), %d killed, %d unreached, %d sites, %d incomplete\n\n",
			len(gaps), report.Suppressed, likelyEquiv, report.Killed, report.Unreached, report.Sites, report.Incomplete)
	} else {
		fmt.Fprintf(&b, "**Summary:** %d gaps (%d suppressed), %d killed, %d unreached, %d sites, %d incomplete\n\n",
			len(gaps), report.Suppressed, report.Killed, report.Unreached, report.Sites, report.Incomplete)
	}

	fileSummaries := SummarizeGapsByFile(gaps)
	if len(fileSummaries) > 0 {
		b.WriteString("## Gaps by File\n\n")
		b.WriteString("| File | Gaps | Input Gaps | Assertion Gaps | Other |\n")
		b.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
		for _, s := range fileSummaries {
			fmt.Fprintf(&b, "| %s | %d | %d | %d | %d |\n",
				mdCellCode(s.File), s.Total, s.InputGaps, s.AssertionGaps, s.OtherGaps)
		}
		b.WriteByte('\n')
	}

	if len(gaps) == 0 {
		b.WriteString("No unsuppressed test gaps found.\n")
	} else {
		if opts.Summary {
			fmt.Fprintf(&b, "<details>\n<summary>Findings (%d)</summary>\n\n", len(gaps))
		} else {
			b.WriteString("## Findings\n\n")
		}
		for _, f := range gaps {
			label := strings.ToUpper(strings.ReplaceAll(f.Status, "-", " "))
			loc := fmt.Sprintf("%s:%d:%d", f.File, f.Line, f.Column)
			fmt.Fprintf(&b, "### %s %s\n\n", mdText(label), mdCode(loc))
			if f.Rule != "" {
				fmt.Fprintf(&b, "- **Rule:** %s\n", mdCode(f.Rule))
			}
			if f.Expression != "" {
				fmt.Fprintf(&b, "- **Expression:** %s\n", mdCode(f.Expression))
			}
			if f.Mutation != "" {
				if f.Evidence != "" {
					fmt.Fprintf(&b, "- **Mutation:** %s (%s)\n", mdCode(f.Mutation), mdText(f.Evidence))
				} else {
					fmt.Fprintf(&b, "- **Mutation:** %s\n", mdCode(f.Mutation))
				}
			}
			if len(f.Interval) == 2 {
				lo, hi := f.Interval[0], f.Interval[1]
				if len(f.DisplayInterval) == 2 {
					lo, hi = f.DisplayInterval[0], f.DisplayInterval[1]
				}
				fmt.Fprintf(&b, "- **Observed-equivalent thresholds:** %s\n", mdCode(lo+".."+hi))
			}
			if f.Witness != nil {
				if f.Witness.Call != "" {
					fmt.Fprintf(&b, "- **Witness:** %s (mutant: %s)\n",
						mdCode(fmt.Sprintf("%s == %t", f.Witness.Call, f.Witness.Original)),
						mdCode(fmt.Sprintf("%t", f.Witness.Mutant)))
				} else if f.Witness.Operand != "" {
					input := f.Witness.Input
					if f.Witness.DisplayInput != "" {
						input = f.Witness.DisplayInput
					}
					fmt.Fprintf(&b, "- **Witness:** %s (original: %s, mutant: %s)\n",
						mdCode(fmt.Sprintf("%s = %s", f.Witness.Operand, input)),
						mdCode(fmt.Sprintf("%t", f.Witness.Original)),
						mdCode(fmt.Sprintf("%t", f.Witness.Mutant)))
				}
			}
			if f.SourceWitness != nil && f.SourceWitness.Call != "" {
				fmt.Fprintf(&b, "- **Verified witness:** %s (original %s, mutant %s)\n",
					mdCode(f.SourceWitness.Call), mdCode(f.SourceWitness.Original), mdCode(f.SourceWitness.Mutated))
			}
			if len(f.Tests) > 0 {
				fmt.Fprintf(&b, "- **Tests:** %s\n", mdCode(strings.Join(f.Tests, ", ")))
			}
			if f.Detail != "" {
				fmt.Fprintf(&b, "- **Detail:** %s\n", mdText(f.Detail))
			}
			if f.LikelyEquivalent != nil {
				fmt.Fprintf(&b, "- **Likely equivalent:** %s\n", mdText(f.LikelyEquivalent.Reason))
				if f.LikelyEquivalent.Counterexample != "" {
					fmt.Fprintf(&b, "- **Counterexample:** %s\n", mdText(f.LikelyEquivalent.Counterexample))
				}
				fmt.Fprintf(&b, "- **Suppress:** %s\n", mdCode(f.LikelyEquivalent.IgnoreHint))
			}
			if f.ID != "" {
				fmt.Fprintf(&b, "- **ID:** %s\n", mdCode(f.ID))
			}
			b.WriteByte('\n')
		}
		if opts.Summary {
			b.WriteString("</details>\n\n")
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

func mdSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// mdCode wraps s in a CommonMark code span using a backtick fence longer than
// any run of backticks inside s so Go raw string literals remain intact.
func mdCode(s string) string {
	s = mdSingleLine(s)
	maxRun := 0
	run := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if len(s) > 0 && (s[0] == '`' || s[len(s)-1] == '`' || (s[0] == ' ' && s[len(s)-1] == ' ')) {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

func mdCellCode(s string) string {
	s = mdSingleLine(s)
	s = strings.ReplaceAll(s, "|", "\\|")
	return mdCode(s)
}

func mdText(s string) string {
	s = mdSingleLine(s)
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"\\", "\\\\",
		"`", "\\`",
		"*", "\\*",
		"_", "\\_",
		"~", "\\~",
		"[", "\\[",
		"]", "\\]",
		"|", "\\|",
	)
	return replacer.Replace(s)
}

func mdCellText(s string) string {
	return mdText(s)
}
