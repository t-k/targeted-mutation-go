package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
	"github.com/t-k/targeted-mutation-go/internal/reporting"
)

func evaluatedReport(outcome string) campaign.Report {
	report := campaign.Report{Schema: 1, Sites: 3, Killed: 1, Findings: []campaign.Finding{}}
	switch outcome {
	case "gaps":
		for i, id := range []string{"gap-known", "gap-new"} {
			report.Findings = append(report.Findings, campaign.Finding{ID: id, Status: "input-gap", File: "rule.go", Line: i + 3, Column: 9,
				Rule: "boundary", Expression: "x >= 10", Mutation: "x > 10"})
		}
	case "incomplete":
		report.Incomplete = 1
		report.Findings = append(report.Findings, campaign.Finding{ID: "slow", Status: "timeout", File: "rule.go", Line: 3, Column: 9, Rule: "boundary"})
	}
	report.Reconcile()
	return report
}

func checkRendered(t *testing.T, format string, data []byte) {
	t.Helper()
	valid := false
	switch format {
	case "json":
		var report campaign.Report
		valid = json.Unmarshal(data, &report) == nil && report.Killed == 1
	case "jsonl":
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		valid = lines[0] != ""
		for _, line := range lines {
			valid = valid && json.Valid([]byte(line))
		}
	case "sarif":
		var log struct {
			Version string            `json:"version"`
			Runs    []json.RawMessage `json:"runs"`
		}
		valid = json.Unmarshal(data, &log) == nil && log.Version == "2.1.0" && len(log.Runs) == 1
	case "markdown":
		valid = strings.HasPrefix(string(data), "#")
	case "text":
		valid = strings.Contains(string(data), "3 sites") && strings.Contains(string(data), "1 killed")
	}
	if !valid {
		t.Errorf("invalid %s report:\n%s", format, data)
	}
}

// Losing the final checkpoint must not lose the evaluated report, and must not
// produce any other file that claims the run succeeded.
func TestFinalCheckpointFailurePICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "checkpoint-final-error.tsv", "Format", "Outcome", "SideEffect", "Quiet") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			format, outcome, effect, quiet := row[0], row[1], row[2], row[3] == "yes"
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"go.mod": "module example.org/finalerr\n\ngo 1.26.0\n"})
			shared := []string{"--dir", dir, "--no-config", "--format", format}
			if quiet {
				shared = append(shared, "--quiet")
			}
			output := filepath.Join(dir, "written")
			commands := [][]string{{"analyze"}}
			switch effect {
			case "baseline_filter":
				known := filepath.Join(dir, "known.json")
				report := evaluatedReport("gaps")
				report.Findings = report.Findings[:1]
				if _, err := reporting.WriteBaselineCount(known, report, findingID); err != nil {
					t.Fatal(err)
				}
				shared = append(shared, "--baseline", known)
			case "write_baseline":
				commands = [][]string{{"analyze", "--write-baseline", output}, {"baseline", "--out", output}}
			case "emit_todos":
				output += "_test.go"
				commands = [][]string{{"analyze", "--emit-todos", output}}
			}
			run := func(command []string, err error) (int, string, string) {
				var out, errOut bytes.Buffer
				code := executeWithRunner(context.Background(), append(command, shared...), nil, &out, &errOut,
					func(context.Context, campaign.Config) (campaign.Report, error) { return evaluatedReport(outcome), err })
				return code, out.String(), errOut.String()
			}
			_, want, _ := run([]string{"analyze"}, nil) // The same report, saved successfully.
			checkRendered(t, format, []byte(want))
			saveErr := &campaign.FinalCheckpointError{Path: "run.jsonl", Err: errors.New("checkpoint capacity exceeded")}
			for _, command := range commands {
				code, got, stderr := run(command, fmt.Errorf("wrapped: %w", saveErr))
				if code != 1 {
					t.Errorf("%v: exit %d, want 1", command, code)
				}
				if got != want {
					t.Errorf("%v: rendered\n%s\nwant\n%s", command, got, want)
				}
				if strings.Count(stderr, saveErr.Error()) != 1 {
					t.Errorf("%v: stderr must name the failed save once: %q", command, stderr)
				}
				if skipped := strings.Contains(stderr, "not writing "); skipped != (len(command) > 1) {
					t.Errorf("%v: skipped-output notice = %t: %q", command, skipped, stderr)
				}
				if _, err := os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%v: %s was written (%v)", command, output, err)
				}
				cachePath, err := cachedReportPath(dir)
				if err != nil {
					t.Fatal(err)
				}
				cached, err := os.ReadFile(cachePath)
				if err != nil || !strings.Contains(string(cached), "analyze did not finish with a report") {
					t.Errorf("%v: report cache was refreshed: %s (%v)", command, cached, err)
				}
			}
			if effect == "baseline_filter" && outcome == "gaps" && (strings.Contains(want, "gap-known") || !strings.Contains(want, "gap-new")) {
				t.Errorf("--baseline was not applied:\n%s", want)
			}
		})
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("output pipe closed") }

func TestFinalCheckpointFailureErrorReporting(t *testing.T) {
	dir := t.TempDir()
	run := func(out io.Writer, err error) (int, string) {
		var errOut bytes.Buffer
		code := executeWithRunner(context.Background(), []string{"analyze", "--dir", dir, "--quiet", "--format", "json"}, nil, out, &errOut,
			func(context.Context, campaign.Config) (campaign.Report, error) { return evaluatedReport("gaps"), err })
		return code, errOut.String()
	}
	saveErr := &campaign.FinalCheckpointError{Path: "run.jsonl", Err: errors.New("disk full")}
	code, stderr := run(brokenWriter{}, saveErr)
	if code != 1 || !strings.Contains(stderr, "output pipe closed") || !strings.Contains(stderr, saveErr.Error()) {
		t.Errorf("both failures must be reported: exit %d, %q", code, stderr)
	}
	// Any other error still ends the command without a report.
	var out bytes.Buffer
	code, stderr = run(&out, errors.New("checkpoint fingerprint does not match this campaign"))
	if code != 1 || out.Len() != 0 || !strings.Contains(stderr, "fingerprint") {
		t.Errorf("ordinary error: exit %d, stdout %q, stderr %q", code, &out, stderr)
	}
}

// checkpointCapacity mirrors the journal's file size limit.
const checkpointCapacity = 128 << 20

// The journal has room for the resume records of this run but not for its
// final report. No runner is replaced here.
func TestFinalCheckpointCapacityStillPrintsReport(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":       "module example.org/capacity\n\ngo 1.26.0\n",
		"rule.go":      "package capacity\n\nfunc Big(x int) bool { return x >= 10 }\n",
		"rule_test.go": "package capacity\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) {\n\tif Big(5) || !Big(20) {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	state := t.TempDir()
	path, baseline := filepath.Join(state, "run.jsonl"), filepath.Join(state, "baseline.json")
	args := []string{"--checkpoint=" + path, "."}
	read := func() []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	want, wantCode := analyzeJSON(t, dir, args...)
	if wantCode != 2 {
		t.Fatalf("fixture must have gaps: exit %d, %+v", wantCode, want)
	}
	before := read()
	analyzeJSON(t, dir, args...)
	resumeBytes, finalBytes := 0, 0
	for line := range bytes.Lines(read()[len(before):]) {
		var record struct{ Kind string }
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Kind == "ref" {
			resumeBytes += len(line)
		} else {
			finalBytes += len(line)
		}
	}
	if resumeBytes == 0 || finalBytes < 2 {
		t.Fatalf("a resumed run appended %d resume and %d final bytes", resumeBytes, finalBytes)
	}

	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	buffered := bufio.NewWriter(file)
	if _, err := buffered.Write(before); err != nil {
		t.Fatal(err)
	}
	padding := checkpointCapacity - len(before) - resumeBytes - (finalBytes - 1)
	record := func(size int) string {
		const head, tail = `{"kind":"report","key":"padding","result":{"detail":"`, `"},"gen":1}` + "\n"
		return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
	}
	const chunk = 1 << 19
	for ; padding >= 2*chunk; padding -= chunk {
		if _, err := buffered.WriteString(record(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := buffered.WriteString(record(padding)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(buffered.Flush(), file.Close()); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := Execute(context.Background(), append([]string{"analyze", "--dir", dir, "--quiet", "--format=json", "--write-baseline", baseline}, args...), &out, &errOut)
	var got campaign.Report
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("exit %d, no report: %v\n%s", code, err, &errOut)
	}
	if code != 1 || !strings.Contains(errOut.String(), "save final checkpoint") || !strings.Contains(errOut.String(), "capacity") {
		t.Errorf("exit %d, stderr %q", code, &errOut)
	}
	if got.Killed != want.Killed || got.Survived != want.Survived || len(got.Findings) != len(want.Findings) || got.Resumed == 0 {
		t.Errorf("report %+v, want the counts of %+v", got, want)
	}
	if _, err := os.Lstat(baseline); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline was written after the failed save: %v", err)
	}
}
