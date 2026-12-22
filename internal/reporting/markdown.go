package reporting

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

// FormatLocation formats file:line:col when col > 0, or file:line when column is unavailable.
func FormatLocation(file string, line, col int) string {
	if col > 0 {
		return fmt.Sprintf("%s:%d:%d", file, line, col)
	}
	return fmt.Sprintf("%s:%d", file, line)
}

// FormatWeakenedChecks renders a concise human-readable summary of weakened-test check activity.
func FormatWeakenedChecks(wc *campaign.WeakenedChecksSummary) string {
	if wc == nil {
		return ""
	}
	if wc.SkippedReason != "" && wc.Evaluated == 0 && wc.Incomplete == 0 && wc.PendingComparison == 0 && wc.Unevaluated == 0 {
		return fmt.Sprintf("skipped (%s)", strings.ReplaceAll(wc.SkippedReason, "_", " "))
	}
	parts := []string{fmt.Sprintf("%d weakened", wc.Weakened)}
	if wc.Incomplete > 0 {
		parts = append(parts, fmt.Sprintf("%d incomplete", wc.Incomplete))
	}
	if wc.PendingComparison > 0 {
		parts = append(parts, fmt.Sprintf("%d pending comparison", wc.PendingComparison))
	}
	if wc.Unevaluated > 0 {
		parts = append(parts, fmt.Sprintf("%d unevaluated", wc.Unevaluated))
	}
	if wc.SkippedReason != "" {
		parts = append(parts, fmt.Sprintf("skipped: %s", strings.ReplaceAll(wc.SkippedReason, "_", " ")))
	}
	return fmt.Sprintf("%d evaluated (%s)", wc.Evaluated, strings.Join(parts, ", "))
}

// GroupSubHunkReverts associates sub-hunk untested-change revert findings with
// an enclosing whole-hunk revert finding in the same file for compact rendering.
// The returned maps are keyed by slice index into findings.
func GroupSubHunkReverts(findings []campaign.Finding) (map[int][]campaign.Finding, map[int]bool) {
	type wholeRange struct {
		idx        int
		file       string
		start, end int
	}
	var wholes []wholeRange
	for i, f := range findings {
		if f.Status == "untested-change" && f.Rule == "revert" && f.Mutation == "restore previous Git hunk" {
			if f.EndLine <= 0 {
				continue
			}
			start := f.StartLine
			if start <= 0 {
				start = f.Line
			}
			end := f.EndLine
			if end < start {
				continue
			}
			wholes = append(wholes, wholeRange{idx: i, file: f.File, start: start, end: end})
		}
	}
	if len(wholes) == 0 {
		return nil, nil
	}
	byWhole := make(map[int][]campaign.Finding)
	absorbed := make(map[int]bool)
	for i, f := range findings {
		if f.Status != "untested-change" || f.Rule != "revert" || f.Mutation == "restore previous Git hunk" {
			continue
		}
		if f.EndLine <= 0 {
			continue
		}
		subStart := f.StartLine
		if subStart <= 0 {
			subStart = f.Line
		}
		subEnd := f.EndLine
		if subEnd < subStart {
			continue
		}
		for _, w := range wholes {
			if w.file == f.File && subStart >= w.start && subEnd <= w.end {
				byWhole[w.idx] = append(byWhole[w.idx], f)
				absorbed[i] = true
				break
			}
		}
	}
	if len(absorbed) == 0 {
		return nil, nil
	}
	return byWhole, absorbed
}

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
				loc := FormatLocation(f.File, f.Line, f.Column)
				fmt.Fprintf(&b, "| %s | %s | %s | %s |\n",
					mdCellCode(loc), mdCellCode(f.Rule), mdCellCode(f.Expression), mdCellCode(f.MutationText()))
			}
			b.WriteByte('\n')
		}
		_, err := io.WriteString(w, b.String())
		return err
	}

	var gaps []campaign.Finding
	var others []campaign.Finding
	// Use the counts aggregated by Report.Reconcile so Markdown and JSON agree.
	weakenedCount := report.WeakenedTests
	likelyEquiv := report.LikelyEquivalent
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
	switch report.Evaluation {
	case "no-tests":
		b.WriteString("> **Note:** No tests executed for the target scope (`no-tests`).\n\n")
	case "no-sites":
		b.WriteString("> **Note:** No mutation candidates matched the target scope (`no-sites`).\n\n")
	}
	if report.UnsupportedGo != nil {
		fmt.Fprintf(&b, "> **Warning:** Not evaluated (`%s`): %s\n\n", campaign.EvaluationUnsupportedGo, mdText(report.UnsupportedGo.Message))
	}

	gapNotes := []string{fmt.Sprintf("%d suppressed", report.Suppressed)}
	if weakenedCount > 0 {
		gapNotes = append(gapNotes, fmt.Sprintf("%d weakened-test", weakenedCount))
	}
	if likelyEquiv > 0 {
		gapNotes = append(gapNotes, fmt.Sprintf("%d likely-equivalent", likelyEquiv))
	}
	summaryTail := ""
	if wcText := FormatWeakenedChecks(report.WeakenedChecks); wcText != "" {
		summaryTail = "; weakened-test checks: " + mdText(wcText)
	}
	fmt.Fprintf(&b, "**Summary:** %d gaps (%s), %d killed, %d unreached, %d sites, %d incomplete%s\n\n",
		len(gaps), strings.Join(gapNotes, ", "), report.Killed, report.Unreached, report.Sites, report.Incomplete, summaryTail)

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

	if len(gaps) == 0 && report.UnsupportedGo != nil && report.MutantsRun == 0 {
		b.WriteString("Test gaps are unknown because no candidate was evaluated.\n")
	} else if len(gaps) == 0 && report.UnsupportedGo != nil {
		b.WriteString("The evaluated candidates have no unsuppressed test gaps. Gaps in the packages that were not evaluated are unknown.\n")
	} else if len(gaps) == 0 {
		b.WriteString("No unsuppressed test gaps found.\n")
	} else {
		if opts.Summary {
			fmt.Fprintf(&b, "<details>\n<summary>Findings (%d)</summary>\n\n", len(gaps))
		} else {
			b.WriteString("## Findings\n\n")
		}
		subHunks, absorbed := GroupSubHunkReverts(gaps)
		for i, f := range gaps {
			if absorbed[i] {
				continue
			}
			label := strings.ToUpper(strings.ReplaceAll(f.Status, "-", " "))
			loc := FormatLocation(f.File, f.Line, f.Column)
			fmt.Fprintf(&b, "### %s %s\n\n", mdText(label), mdCode(loc))
			if f.Rule != "" {
				fmt.Fprintf(&b, "- **Rule:** %s\n", mdCode(f.Rule))
			}
			if f.Expression != "" {
				fmt.Fprintf(&b, "- **Expression:** %s\n", mdCode(f.Expression))
			}
			if mutation := f.MutationText(); mutation != "" {
				if f.Evidence != "" {
					fmt.Fprintf(&b, "- **Mutation:** %s (%s)\n", mdCode(mutation), mdText(f.Evidence))
				} else {
					fmt.Fprintf(&b, "- **Mutation:** %s\n", mdCode(mutation))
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
					verifiedSuffix := ""
					if f.Witness.Verified {
						verifiedSuffix = " `[verified]`"
					}
					fmt.Fprintf(&b, "- **Witness:** %s (mutant: %s)%s\n",
						mdCode(fmt.Sprintf("%s == %t", f.Witness.Call, f.Witness.Original)),
						mdCode(fmt.Sprintf("%t", f.Witness.Mutant)),
						verifiedSuffix)
					if f.Witness.Verified && f.Witness.Code != "" {
						fmt.Fprintf(&b, "\n<details>\n<summary>Verified test snippet</summary>\n\n%s\n</details>\n", mdFencedCode("go", f.Witness.Code))
					}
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
				if f.SourceWitness.Verified && f.SourceWitness.Code != "" {
					fmt.Fprintf(&b, "\n<details>\n<summary>Verified test snippet</summary>\n\n%s\n</details>\n", mdFencedCode("go", f.SourceWitness.Code))
				}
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
			if subs := subHunks[i]; len(subs) > 0 {
				b.WriteString("- **Contained sub-hunks:**\n")
				for _, sub := range subs {
					subLoc := FormatLocation(sub.File, sub.Line, sub.Column)
					if sub.ID != "" {
						fmt.Fprintf(&b, "  - %s: %s (ID: %s)\n", mdCode(subLoc), mdCode(sub.MutationText()), mdCode(sub.ID))
					} else {
						fmt.Fprintf(&b, "  - %s: %s\n", mdCode(subLoc), mdCode(sub.MutationText()))
					}
				}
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
			loc := FormatLocation(f.File, f.Line, f.Column)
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

// mdSingleLine strips terminal escapes, C0/C1 controls, and BiDi controls (the
// same rules as text output) and folds line breaks into spaces.
func mdSingleLine(s string) string {
	return strings.TrimSpace(SanitizeInline(s))
}

// longestBacktickRun returns the length of the longest run of backticks in s.
func longestBacktickRun(s string) int {
	maxRun, run := 0, 0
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
	return maxRun
}

// mdFencedCode renders a fenced code block whose fence is longer than any run
// of backticks in the sanitized code, so the content cannot close it early.
// The result ends with a newline followed by a blank line.
func mdFencedCode(lang, code string) string {
	code = strings.TrimSpace(SanitizeBlock(code))
	fence := strings.Repeat("`", max(3, longestBacktickRun(code)+1))
	return fence + lang + "\n" + code + "\n" + fence + "\n"
}

// mdCode wraps s in a CommonMark code span using a backtick fence longer than
// any run of backticks inside s so Go raw string literals remain intact.
func mdCode(s string) string {
	s = mdSingleLine(s)
	fence := strings.Repeat("`", longestBacktickRun(s)+1)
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
