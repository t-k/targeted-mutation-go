package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
	"github.com/t-k/targeted-mutation-go/internal/reporting"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func runExplain(args []string, in io.Reader, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fromPath := fs.String("from", "", "path to a JSON or JSONL report file, or - to read the report from stdin (defaults to the cached last report)")
	dir := fs.String("dir", ".", "project directory used when loading the cached last report")
	reordered, reorderErr := reorderAnalyzeArgs(fs, args)
	if reorderErr != nil {
		fmt.Fprintln(errOut, reorderErr)
		return 1
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if suggestion := suggestUnknownFlag(fs, err); suggestion != "" {
			fmt.Fprintf(errOut, "did you mean --%s?\n", suggestion)
		}
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(errOut, "Usage: targeted-mutation-go explain <id|file:line[:col]> [--from FILE] [--dir DIR]")
		return 1
	}
	query := strings.TrimSpace(fs.Arg(0))
	if query == "" {
		fmt.Fprintln(errOut, "explain requires a non-empty finding ID or location")
		return 1
	}

	var data []byte
	var err error
	var cachePath string
	switch *fromPath {
	case "-":
		stdinData, stdinErr := readExplainStdin(in)
		if stdinErr != nil {
			fmt.Fprintf(errOut, "read stdin: %v\n", stdinErr)
			return 1
		}
		data = stdinData
	case "":
		// Never read stdin implicitly: explain is often called inside
		// `while read` loops whose stdin belongs to the loop, or with an
		// inherited pipe that never closes.
		var found bool
		cachePath, found = findCachedReportPath(*dir)
		if !found {
			fmt.Fprintln(errOut, "no report on stdin (stdin is read only with --from -) and no cached report for this project; pass --from <FILE>, pipe a JSON/JSONL report with --from -, or run analyze first")
			return 1
		}
		data, err = readCachedReport(cachePath)
		if err != nil {
			fmt.Fprintf(errOut, "read cached report %q: %v (pass --from <FILE> or re-run analyze)\n", cachePath, err)
			return 1
		}
		if tomb, isTomb := parseReportCacheTombstone(data); isTomb {
			// A parent project's report published after this directory's
			// failed run supersedes the tombstone; older ones stay hidden.
			// The search starts from the directory that owns the tombstone:
			// starting from a subdirectory of it would find the tombstone
			// itself again instead of the enclosing workspace.
			from := *dir
			if owner, err := cachedReportPath(tomb.Dir); tomb.Dir != "" && err == nil && owner == cachePath {
				from = tomb.Dir
			}
			if parentPath, ok := newerParentReport(from, cachePath); ok {
				if parentData, readErr := readCachedReport(parentPath); readErr == nil {
					if _, parentIsTomb := parseReportCacheTombstone(parentData); !parentIsTomb {
						cachePath, data = parentPath, parentData
					}
				}
			}
		}
		if tomb, isTomb := parseReportCacheTombstone(data); isTomb {
			fmt.Fprintf(errOut, "no cached report: the latest analyze run for %s (%s) left no report (%s); re-run analyze or pass --from <FILE>\n",
				SanitizeInline(tomb.Dir), SanitizeInline(tomb.At), SanitizeInline(tomb.Invalidated))
			return 1
		}
		if stdinLooksPiped(in) {
			fmt.Fprintln(errOut, "note: stdin is ignored without --from -; explaining the cached report from the last analyze run")
		}
	default:
		data, err = os.ReadFile(*fromPath)
		if err != nil {
			fmt.Fprintf(errOut, "read report %q: %v\n", *fromPath, err)
			return 1
		}
	}

	findings, err := parseReportFindings(data)
	if err != nil {
		if cachePath != "" {
			fmt.Fprintf(errOut, "parse cached report %q: %v (pass --from <FILE> or re-run analyze)\n", cachePath, err)
		} else {
			fmt.Fprintf(errOut, "parse report: %v\n", err)
		}
		return 1
	}
	matches, err := resolveExplainQuery(findings, query)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}

	var b strings.Builder
	for idx, f := range matches {
		if idx > 0 {
			b.WriteByte('\n')
		}
		formatExplainFinding(&b, f)
	}
	if _, err := io.WriteString(out, b.String()); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}

// newerParentReport returns an enclosing project's cache entry that was
// written after the tombstone at tombPath.
func newerParentReport(dir, tombPath string) (string, bool) {
	parentPath, ok := findParentCachedReportPath(dir)
	if !ok {
		return "", false
	}
	tombInfo, err := os.Lstat(tombPath)
	if err != nil {
		return "", false
	}
	parentInfo, err := os.Lstat(parentPath)
	if err != nil || !parentInfo.ModTime().After(tombInfo.ModTime()) {
		return "", false
	}
	return parentPath, true
}

// stdinLooksPiped reports whether in is a pipe or regular file, which usually
// means the caller expected explain to read it (the pre-0.9.9 behavior).
func stdinLooksPiped(in io.Reader) bool {
	f, ok := in.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice == 0 && (info.Mode()&os.ModeNamedPipe != 0 || info.Mode().IsRegular())
}

// readExplainStdin reads a report for --from -. It fails instead of blocking
// on an interactive terminal and rejects empty input.
func readExplainStdin(in io.Reader) ([]byte, error) {
	if in == nil {
		return nil, errors.New("--from - requires a report on stdin")
	}
	if f, ok := in.(*os.File); ok {
		if info, statErr := f.Stat(); statErr == nil && info.Mode()&os.ModeCharDevice != 0 {
			return nil, errors.New("--from - requires a report piped to stdin, but stdin is a character device (terminal or /dev/null)")
		}
	}
	data, err := io.ReadAll(in)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("--from - received an empty report on stdin")
	}
	return data, nil
}

func parseReportFindings(data []byte) ([]campaign.Finding, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty report input")
	}
	// Inspect single-object JSONL records ("type": "finding" / "summary") before
	// treating the input as a full campaign.Report, since JSONL records also carry "schema": 1.
	var probe struct {
		Type string `json:"type"`
	}
	isSingleJSONLRecord := false
	if probeDec := json.NewDecoder(bytes.NewReader(trimmed)); probeDec.Decode(&probe) == nil {
		var trailing any
		if probeDec.Decode(&trailing) == io.EOF && (probe.Type == "finding" || probe.Type == "summary") {
			isSingleJSONLRecord = true
		}
	}
	if !isSingleJSONLRecord {
		// Try full JSON Report first.
		var report campaign.Report
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if err := dec.Decode(&report); err == nil {
			var trailing any
			if dec.Decode(&trailing) == io.EOF && (report.Schema > 0 || report.Findings != nil) {
				return report.Findings, nil
			}
		}
	}
	// Fallback: JSONL records emitted by --format jsonl.
	var findings []campaign.Finding
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	sawRecord := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Type    string            `json:"type"`
			ID      string            `json:"id"`
			Finding *campaign.Finding `json:"finding"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("invalid JSON/JSONL report: %w", err)
		}
		if rec.Type == "summary" {
			sawRecord = true
			continue
		}
		if rec.Type == "finding" && rec.Finding != nil {
			sawRecord = true
			f := *rec.Finding
			if f.ID == "" && rec.ID != "" {
				f.ID = rec.ID
			}
			findings = append(findings, f)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !sawRecord {
		return nil, fmt.Errorf("input does not look like a targeted-mutation-go JSON or JSONL report")
	}
	return findings, nil
}

func resolveExplainQuery(findings []campaign.Finding, query string) ([]campaign.Finding, error) {
	// 1. Exact ID match.
	var exactID []campaign.Finding
	for _, f := range findings {
		if f.ID != "" && f.ID == query {
			exactID = append(exactID, f)
		}
	}
	if len(exactID) > 0 {
		return exactID, nil
	}
	// 2. Exact file:line:col match.
	var exactLoc []campaign.Finding
	for _, f := range findings {
		loc := fmt.Sprintf("%s:%d:%d", f.File, f.Line, f.Column)
		if loc == query {
			exactLoc = append(exactLoc, f)
		}
	}
	if len(exactLoc) > 0 {
		return exactLoc, nil
	}
	// 3. Exact file:line match (column omitted).
	var lineLoc []campaign.Finding
	for _, f := range findings {
		loc := fmt.Sprintf("%s:%d", f.File, f.Line)
		if loc == query {
			lineLoc = append(lineLoc, f)
		}
	}
	if len(lineLoc) > 0 {
		return lineLoc, nil
	}
	// 4. Unique ID prefix match.
	var prefixMatches []campaign.Finding
	for _, f := range findings {
		if f.ID != "" && strings.HasPrefix(f.ID, query) {
			prefixMatches = append(prefixMatches, f)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches, nil
	}
	if len(prefixMatches) > 1 {
		var sample []string
		for i := 0; i < len(prefixMatches) && i < 5; i++ {
			f := prefixMatches[i]
			label := f.Rule
			if label == "" {
				label = f.Status
			}
			sample = append(sample, fmt.Sprintf("%s (%s at %s)",
				SanitizeInline(f.ID), SanitizeInline(label), reporting.FormatLocation(SanitizeInline(f.File), f.Line, f.Column)))
		}
		return nil, fmt.Errorf("ambiguous ID prefix %q matched %d findings: %s",
			query, len(prefixMatches), strings.Join(sample, ", "))
	}
	return nil, fmt.Errorf("no finding matched %q", query)
}

func formatExplainFinding(b *strings.Builder, f campaign.Finding) {
	label := strings.ToUpper(strings.ReplaceAll(SanitizeInline(f.Status), "-", " "))
	fmt.Fprintf(b, "%s %s\n", label, reporting.FormatLocation(SanitizeInline(f.File), f.Line, f.Column))
	if f.ID != "" {
		fmt.Fprintf(b, "  id: %s\n", SanitizeInline(f.ID))
	}
	if f.Rule != "" {
		fmt.Fprintf(b, "  rule: %s\n", SanitizeInline(f.Rule))
	}
	if f.Expression != "" {
		fmt.Fprintf(b, "  expression: %s\n", SanitizeInline(f.Expression))
	}
	if mutation := f.MutationText(); mutation != "" {
		if f.Evidence != "" {
			fmt.Fprintf(b, "  mutation: %s [%s]\n", SanitizeInline(mutation), SanitizeInline(f.Evidence))
		} else {
			fmt.Fprintf(b, "  mutation: %s\n", SanitizeInline(mutation))
		}
	}
	if len(f.Interval) == 2 {
		lo, hi := f.Interval[0], f.Interval[1]
		if len(f.DisplayInterval) == 2 {
			lo, hi = f.DisplayInterval[0], f.DisplayInterval[1]
		}
		fmt.Fprintf(b, "  observed-equivalent thresholds: %s..%s\n", SanitizeInline(lo), SanitizeInline(hi))
	}
	if f.Witness != nil {
		if f.Witness.Call != "" {
			fmt.Fprintf(b, "  witness: %s == %t (mutant: %t)\n", SanitizeInline(f.Witness.Call), f.Witness.Original, f.Witness.Mutant)
		} else if f.Witness.Operand != "" {
			input := f.Witness.Input
			if f.Witness.DisplayInput != "" {
				input = f.Witness.DisplayInput
			}
			fmt.Fprintf(b, "  witness: %s = %s (original: %t, mutant: %t)\n",
				SanitizeInline(f.Witness.Operand), SanitizeInline(input), f.Witness.Original, f.Witness.Mutant)
		}
		writeSuggestion(b, f.Witness.Code)
	}
	if f.SourceWitness != nil && f.SourceWitness.Call != "" {
		fmt.Fprintf(b, "  verified witness: %s (original %s, mutant %s)\n",
			SanitizeInline(f.SourceWitness.Call), SanitizeInline(f.SourceWitness.Original), SanitizeInline(f.SourceWitness.Mutated))
		writeSuggestion(b, f.SourceWitness.Code)
	}
	if len(f.Tests) > 0 {
		tests := make([]string, len(f.Tests))
		for i, t := range f.Tests {
			tests[i] = SanitizeInline(t)
		}
		fmt.Fprintf(b, "  tests: %s\n", strings.Join(tests, ", "))
	}
	if f.Detail != "" {
		for line := range strings.SplitSeq(SanitizeBlock(f.Detail), "\n") {
			fmt.Fprintf(b, "  detail: %s\n", line)
		}
	}
	if f.LikelyEquivalent != nil {
		fmt.Fprintf(b, "  likely-equivalent: %s\n", SanitizeInline(f.LikelyEquivalent.Reason))
		if f.LikelyEquivalent.Counterexample != "" {
			fmt.Fprintf(b, "  counterexample: %s\n", SanitizeInline(f.LikelyEquivalent.Counterexample))
		}
		fmt.Fprintf(b, "  suppress: %s\n", SanitizeInline(f.LikelyEquivalent.IgnoreHint))
	} else if campaign.IsIgnoreableRule(f.Rule) && (reporting.IsGap(f.Status) || f.Status == "unreached") {
		sel := target.FormatIgnoreSelector(f.Rule, f.Column, f.Mutation)
		fmt.Fprintf(b, "  suppress: // tmt:ignore[%s] <reason>\n", SanitizeInline(sel))
	}
}
