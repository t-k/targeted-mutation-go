package reporting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func TestReportingPICT(t *testing.T) {
	data, err := os.ReadFile("../../verification/pict/reporting.tsv")
	if err != nil {
		t.Fatal(err)
	}
	repository := t.TempDir()
	project := filepath.Join(repository, "module")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	unicodeLine := "var a = \"🎉é\"; _ = a"
	locations := map[string]struct {
		file, uri, contents string
		column, utf16       int
	}{
		"plain":          {"a.go", "module/a.go", "package demo\nvar a int\n", 5, 5},
		"reserved":       {"a : #?%.go", "module/a%20:%20%23%3F%25.go", "", 1, 0},
		"unicode-column": {"é.go", "module/%C3%A9.go", "package demo\n" + unicodeLine + "\n", strings.Index(unicodeLine, "_") + 1, 16},
		"outside":        {"../../outside.go", "", "", 1, 0},
		"absent":         {},
	}
	for _, location := range locations {
		if location.contents != "" {
			if err := os.WriteFile(filepath.Join(project, location.file), []byte(location.contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	baselinePath := filepath.Join(repository, "baseline.json")
	if err := os.WriteFile(baselinePath, []byte(`{"schema":1,"ids":["existing"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	baseline, err := ReadBaseline(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		alert, kind, level string
		suppressible       bool
		incomplete         int
	}
	outcomes := map[string]outcome{
		"input-gap":          {"input-gap", "fail", "warning", true, 0},
		"assertion-gap":      {"assertion-gap", "fail", "warning", true, 0},
		"source-survivor":    {"source-survivor", "fail", "warning", true, 0},
		"untested-change":    {"untested-change", "fail", "warning", true, 0},
		"weakened-test":      {"weakened-test", "fail", "warning", true, 0},
		"killed":             {"killed", "pass", "none", false, 0},
		"non-viable":         {"non-viable", "notApplicable", "none", false, 0},
		"unreached":          {"unreached", "notApplicable", "none", false, 0},
		"unstable":           {"unstable", "fail", "error", false, 1},
		"timeout":            {"timeout", "fail", "error", false, 1},
		"build-error":        {"build-error", "fail", "error", false, 1},
		"error":              {"error", "fail", "error", false, 1},
		"cancelled":          {"cancelled", "fail", "error", false, 1},
		"candidate":          {"candidate", "informational", "none", false, 0},
		"not-evaluated":      {"not-evaluated", "fail", "error", false, 1},
		"audit-disagreement": {"audit-disagreement", "fail", "error", false, 1},
		"unknown":            {"other", "informational", "none", false, 0},
	}
	for _, row := range strings.Split(strings.TrimSpace(string(data)), "\n")[1:] {
		t.Run(strings.ReplaceAll(row, "\t", "/"), func(t *testing.T) {
			status, subcase, membership := splitPICT(row)
			where, expected := locations[subcase], outcomes[status]
			id := func(campaign.Finding) string { return "new" }
			if membership == "present" {
				id = func(campaign.Finding) string { return "existing" }
			}
			line := 2
			if where.file == "" {
				line = 0
			}
			finding := campaign.Finding{Status: status, File: where.file, Line: line, Column: where.column,
				Expression: "a > 1", Mutation: "a >= 1", Rule: "boundary", Evidence: "replayed", Detail: "first line\nsecond line"}
			run := campaign.Report{Schema: 1, Sites: 1, Incomplete: expected.incomplete, Findings: []campaign.Finding{finding}}
			if got, want := baseline.Suppresses(finding, id), expected.suppressible && membership == "present"; got != want {
				t.Errorf("suppression = %t, want %t", got, want)
			}

			var out bytes.Buffer
			if err := WriteJSONL(&out, run, id); err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSuffix(out.Bytes(), []byte("\n")), []byte("\n"))
			if len(lines) != 2 {
				t.Fatalf("want two records, got %q", out.String())
			}
			var header struct {
				Type   string                     `json:"type"`
				Schema int                        `json:"schema"`
				Report map[string]json.RawMessage `json:"report"`
			}
			var record struct {
				Type    string           `json:"type"`
				Schema  int              `json:"schema"`
				ID      string           `json:"id"`
				Finding campaign.Finding `json:"finding"`
			}
			decode(t, lines[0], &header)
			decode(t, lines[1], &record)
			if header.Type != "summary" || header.Schema != 1 || string(header.Report["sites"]) != "1" ||
				string(header.Report["incomplete"]) != fmt.Sprint(expected.incomplete) || header.Report["findings"] != nil {
				t.Errorf("invalid JSONL summary: %s", lines[0])
			}
			if record.Type != "finding" || record.Schema != 1 || record.ID != id(finding) || !reflect.DeepEqual(record.Finding, finding) {
				t.Errorf("invalid JSONL finding: %s", lines[1])
			}

			out.Reset()
			if err := WriteSARIF(&out, run, id, SARIFPaths{ProjectDir: project, RepositoryDir: repository}); err != nil {
				t.Fatal(err)
			}
			var sarif struct {
				Version string
				Runs    []struct {
					ColumnKind         string
					Invocations        []struct{ ExecutionSuccessful bool }
					OriginalURIBaseIDs map[string]struct{ URI string }
					Tool               struct {
						Driver struct {
							Name  string
							Rules []struct{ ID string }
						}
					}
					Results []struct {
						RuleID, Level, Kind string
						Message             struct{ Text string }
						PartialFingerprints map[string]string
						Locations           []struct {
							PhysicalLocation struct {
								ArtifactLocation struct{ URI, URIBaseID string }
								Region           struct{ StartLine, StartColumn int }
							}
						}
						Properties struct{ Finding campaign.Finding }
					}
				}
			}
			decode(t, out.Bytes(), &sarif)
			if sarif.Version != "2.1.0" || len(sarif.Runs) != 1 {
				t.Fatalf("invalid SARIF log: %s", out.String())
			}
			s := sarif.Runs[0]
			if s.ColumnKind != "utf16CodeUnits" || s.Tool.Driver.Name != "targeted-mutation-go" ||
				len(s.Invocations) != 1 || s.Invocations[0].ExecutionSuccessful != (expected.incomplete == 0) || len(s.Results) != 1 {
				t.Fatalf("invalid SARIF run: %s", out.String())
			}
			result := s.Results[0]
			if result.RuleID != expected.alert || result.Kind != expected.kind || result.Level != expected.level ||
				result.PartialFingerprints["targetedMutationId/v1"] != id(finding) || !strings.Contains(result.Message.Text, finding.Detail) ||
				!reflect.DeepEqual(result.Properties.Finding, finding) {
				t.Errorf("invalid SARIF result: %+v", result)
			}
			declared := false
			for _, rule := range s.Tool.Driver.Rules {
				declared = declared || rule.ID == result.RuleID
			}
			if !declared {
				t.Errorf("missing SARIF rule %q", result.RuleID)
			}
			if where.uri == "" {
				if len(result.Locations) != 0 {
					t.Errorf("unexpected SARIF location: %+v", result.Locations)
				}
				return
			}
			if runtime.GOOS == "windows" && strings.ContainsAny(finding.File, ":?") {
				t.Skip("colon and question mark are reserved filename characters on Windows")
			}
			if len(result.Locations) != 1 {
				t.Fatalf("missing SARIF location: %+v", result)
			}
			location := result.Locations[0].PhysicalLocation
			if location.ArtifactLocation.URI != where.uri || location.Region.StartLine != line || location.Region.StartColumn != where.utf16 {
				t.Errorf("invalid SARIF location: %+v, want %s:%d:%d", location, where.uri, line, where.utf16)
			}
			base, err := url.Parse(s.OriginalURIBaseIDs[location.ArtifactLocation.URIBaseID].URI)
			wantBasePath := filepath.ToSlash(repository) + "/"
			if !strings.HasPrefix(wantBasePath, "/") {
				wantBasePath = "/" + wantBasePath
			}
			if err != nil || base.Scheme != "file" || base.Path != wantBasePath {
				t.Errorf("location does not resolve against the repository: %+v, %v", base, err)
			}
		})
	}
}

func TestWriteJSONLPreservesOrderAndEmptyRuns(t *testing.T) {
	for _, findings := range [][]campaign.Finding{nil, {{Expression: "x < 1"}, {Expression: "second"}}} {
		var out bytes.Buffer
		if err := WriteJSONL(&out, campaign.Report{Schema: 1, Findings: findings}, expressionID); err != nil {
			t.Fatal(err)
		}
		rawOut := out.String()
		if len(findings) > 0 && (!strings.Contains(rawOut, `"x < 1"`) || strings.Contains(rawOut, `\u003c`)) {
			t.Fatalf("WriteJSONL escaped HTML characters: %s", rawOut)
		}
		if !strings.Contains(rawOut, `"schema":1`) || !strings.Contains(rawOut, `"report":`) {
			t.Fatalf("WriteJSONL missing exact lowercase schema/report keys: %s", rawOut)
		}
		decoder := json.NewDecoder(&out)
		var metadata map[string]any
		if err := decoder.Decode(&metadata); err != nil || metadata["type"] != "summary" {
			t.Fatalf("summary: %v, %v", metadata, err)
		}
		for _, finding := range findings {
			var record map[string]any
			if err := decoder.Decode(&record); err != nil || record["id"] != finding.Expression {
				t.Fatalf("finding order: %v, %v", record, err)
			}
		}
		if err := decoder.Decode(&metadata); !errors.Is(err, io.EOF) {
			t.Fatalf("after last finding: %v", err)
		}
	}
}

func TestReportWritersReturnIOFailures(t *testing.T) {
	wantErr := errors.New("sink rejected bytes")
	run := campaign.Report{Schema: 1, Findings: []campaign.Finding{{Status: "input-gap", File: "a:literal.go", Line: 1}}}
	if err := WriteJSONL(rejectWrites{wantErr}, run, expressionID); !errors.Is(err, wantErr) {
		t.Errorf("JSONL write error = %v", err)
	}
	if err := WriteSARIF(rejectWrites{wantErr}, run, expressionID); !errors.Is(err, wantErr) {
		t.Errorf("SARIF write error = %v", err)
	}
	if runtime.GOOS != "windows" {
		if uri := artifactURI("a:literal.go", SARIFPaths{}); uri != "./a:literal.go" {
			t.Errorf("relative URI confused with scheme: %q", uri)
		}
	}
}

func TestWriteSARIFResolvesSiblingWorkspaceDirs(t *testing.T) {
	ws := t.TempDir()
	workspaceDir := filepath.Join(ws, "workspace")
	producerDir := filepath.Join(ws, "producer")
	unrelatedDir := filepath.Join(ws, "unrelated")
	for _, dir := range []string{workspaceDir, producerDir, unrelatedDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	unicodeLine := `var v = "🎉é"; _ = v`
	if err := os.WriteFile(filepath.Join(producerDir, "value.go"), []byte("package producer\n"+unicodeLine+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelatedDir, "secret.go"), []byte("package unrelated\nvar x = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}

	col := strings.Index(unicodeLine, "_") + 1
	run := campaign.Report{
		Schema: 1,
		Sites:  2,
		Findings: []campaign.Finding{
			{Status: "input-gap", File: "../producer/value.go", Line: 2, Column: col, Expression: "v > 0", Mutation: "v >= 0"},
			{Status: "input-gap", File: "../unrelated/secret.go", Line: 2, Column: 5, Expression: "x > 0", Mutation: "x >= 0"},
		},
	}

	var out bytes.Buffer
	paths := SARIFPaths{
		ProjectDir:    workspaceDir,
		RepositoryDir: workspaceDir,
		WorkspaceDirs: []string{producerDir, filepath.Join(ws, "nonexistent")},
	}
	if err := WriteSARIF(&out, run, expressionID, paths); err != nil {
		t.Fatal(err)
	}
	var sarif struct {
		Runs []struct {
			OriginalURIBaseIDs map[string]struct{ URI string }
			Results            []struct {
				Locations []struct {
					PhysicalLocation struct {
						ArtifactLocation struct{ URI, URIBaseID string }
						Region           struct{ StartLine, StartColumn int }
					}
				}
			}
		}
	}
	decode(t, out.Bytes(), &sarif)
	if len(sarif.Runs) != 1 || len(sarif.Runs[0].Results) != 2 {
		t.Fatalf("unexpected SARIF structure: %s", out.String())
	}
	s := sarif.Runs[0]
	base, err := url.Parse(s.OriginalURIBaseIDs[sarifSourceRoot].URI)
	wantWSPath := filepath.ToSlash(ws) + "/"
	if !strings.HasPrefix(wantWSPath, "/") {
		wantWSPath = "/" + wantWSPath
	}
	if err != nil || base.Scheme != "file" || base.Path != wantWSPath {
		t.Fatalf("unexpected %%SRCROOT%% base URI: %+v (%v)", base, err)
	}
	if len(s.Results[0].Locations) != 1 {
		t.Fatalf("expected sibling location, got %+v", s.Results[0].Locations)
	}
	loc := s.Results[0].Locations[0].PhysicalLocation
	if loc.ArtifactLocation.URI != "producer/value.go" || loc.ArtifactLocation.URIBaseID != sarifSourceRoot ||
		loc.Region.StartLine != 2 || loc.Region.StartColumn != 16 {
		t.Errorf("unexpected sibling location: %+v", loc)
	}
	if len(s.Results[1].Locations) != 0 {
		t.Errorf("unexpected location for sibling outside WorkspaceDirs: %+v", s.Results[1].Locations)
	}

	// Symlink inside repository pointing outside must be rejected physically.
	escapeLink := filepath.Join(workspaceDir, "escape.go")
	if err := os.Symlink(filepath.Join(unrelatedDir, "secret.go"), escapeLink); err == nil {
		out.Reset()
		escapeRun := campaign.Report{
			Schema:   1,
			Sites:    1,
			Findings: []campaign.Finding{{Status: "input-gap", File: "escape.go", Line: 2, Column: 5, Expression: "x > 0", Mutation: "x >= 0"}},
		}
		if err := WriteSARIF(&out, escapeRun, expressionID, paths); err != nil {
			t.Fatal(err)
		}
		var escapeSarif struct {
			Runs []struct {
				Results []struct {
					Locations []any
				}
			}
		}
		decode(t, out.Bytes(), &escapeSarif)
		if len(escapeSarif.Runs[0].Results[0].Locations) != 0 {
			t.Fatalf("expected physical symlink escape outside repo/WorkspaceDirs to omit SARIF location: %+v", escapeSarif.Runs[0].Results[0].Locations)
		}
	}

	// Verify exact UTF-16 BMP boundary (U+FFFF = 1 unit vs U+10000 = 2 units) and Line/Column bounds.
	bmpFile := filepath.Join(workspaceDir, "bmp.go")
	bmpContent := "package w\nvar s = \"\uFFFF\U00010000x\"\n"
	if err := os.WriteFile(bmpFile, []byte(bmpContent), 0600); err != nil {
		t.Fatal(err)
	}
	line2 := strings.Split(bmpContent, "\n")[1]
	colAfterBMP := strings.Index(line2, "\U00010000") + 1
	colAfterSupp := strings.Index(line2, "x") + 1
	colEOL := len(line2) + 1
	boundPaths := SARIFPaths{ProjectDir: workspaceDir, RepositoryDir: workspaceDir, WorkspaceDirs: []string{workspaceDir}}
	boundRun := campaign.Report{
		Schema: 1,
		Sites:  6,
		Findings: []campaign.Finding{
			{Status: "input-gap", File: "bmp.go", Line: 2, Column: colAfterBMP, Expression: "a"},
			{Status: "input-gap", File: "bmp.go", Line: 2, Column: colAfterSupp, Expression: "b"},
			{Status: "input-gap", File: "bmp.go", Line: 2, Column: colEOL, Expression: "c"},
			{Status: "input-gap", File: "bmp.go", Line: 2, Column: colEOL + 1, Expression: "d"},
			{Status: "input-gap", File: "bmp.go", Line: 0, Column: 1, Expression: "e"},
			{Status: "input-gap", File: "bmp.go", Line: 2, Column: 0, Expression: "f"},
			{Status: "input-gap", File: "bmp.go", Line: 4, Column: 1, Expression: "g"},
		},
	}
	out.Reset()
	if err := WriteSARIF(&out, boundRun, expressionID, boundPaths); err != nil {
		t.Fatal(err)
	}
	var boundSarif struct {
		Runs []struct {
			Results []struct {
				Locations []struct {
					PhysicalLocation struct {
						Region *struct{ StartLine, StartColumn int }
					}
				}
			}
		}
	}
	decode(t, out.Bytes(), &boundSarif)
	gotRegions := boundSarif.Runs[0].Results
	// `var s = "` is 9 ASCII chars (cols 1..9 -> StartColumn 10 at \uFFFF). After \uFFFF (1 unit) -> 11; after \U00010000 (2 units) -> 13!
	if gotRegions[0].Locations[0].PhysicalLocation.Region.StartColumn != 11 {
		t.Fatalf("after U+FFFF expected StartColumn 11, got %+v", gotRegions[0].Locations[0].PhysicalLocation.Region)
	}
	if gotRegions[1].Locations[0].PhysicalLocation.Region.StartColumn != 13 {
		t.Fatalf("after U+10000 expected StartColumn 13, got %+v", gotRegions[1].Locations[0].PhysicalLocation.Region)
	}
	if gotRegions[2].Locations[0].PhysicalLocation.Region.StartColumn != 15 {
		t.Fatalf("at len(line)+1 expected StartColumn 15, got %+v", gotRegions[2].Locations[0].PhysicalLocation.Region)
	}
	if gotRegions[3].Locations[0].PhysicalLocation.Region.StartColumn != 0 {
		t.Fatalf("at len(line)+2 expected StartColumn 0, got %+v", gotRegions[3].Locations[0].PhysicalLocation.Region)
	}
	if gotRegions[4].Locations[0].PhysicalLocation.Region != nil {
		t.Fatalf("Line 0 must omit Region, got %+v", gotRegions[4].Locations[0].PhysicalLocation.Region)
	}
	if gotRegions[5].Locations[0].PhysicalLocation.Region.StartColumn != 0 {
		t.Fatalf("Column 0 must omit StartColumn, got %+v", gotRegions[5].Locations[0].PhysicalLocation.Region)
	}
	if gotRegions[6].Locations[0].PhysicalLocation.Region.StartColumn != 0 {
		t.Fatalf("Line > len(lines) must omit StartColumn, got %+v", gotRegions[6].Locations[0].PhysicalLocation.Region)
	}
}

func TestBaselineSnapshotRoundTrip(t *testing.T) {
	file := filepath.Join(t.TempDir(), "baseline.json")
	findings := []campaign.Finding{{Status: "killed", Expression: "k"}, {Status: "input-gap", Expression: "z", Line: 1},
		{Status: "timeout", Expression: "e"}, {Status: "assertion-gap", Expression: "a"}, {Status: "source-survivor", Expression: "a"}}
	if err := WriteBaseline(file, campaign.Report{Findings: findings}, expressionID); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"schema": 1`) || !strings.Contains(string(raw), `"ids":`) {
		t.Fatalf("baseline missing exact lowercase schema/ids keys: %s", raw)
	}
	var doc struct {
		Schema int
		IDs    []BaselineEntry
	}
	decode(t, raw, &doc)
	if doc.Schema != 1 || len(doc.IDs) != 2 || doc.IDs[0].ID != "a" || doc.IDs[1].ID != "z" {
		t.Errorf("invalid baseline snapshot: %s", raw)
	}
	// Preserve existing reason across rewrites and accept legacy string arrays.
	doc.IDs[0].Reason = "equivalent mutant"
	withReason, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, withReason, 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteBaseline(file, campaign.Report{Findings: findings}, expressionID); err != nil {
		t.Fatal(err)
	}
	known, err := ReadBaseline(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := known.Reason("a"); got != "equivalent mutant" {
		t.Errorf("expected preserved reason %q, got %q", "equivalent mutant", got)
	}
	moved := findings[1]
	moved.Line = 42
	if !known.Suppresses(moved, expressionID) {
		t.Errorf("known finding at new location was not suppressed")
	}
	if err := WriteBaseline(file, campaign.Report{}, expressionID); err != nil {
		t.Fatal(err)
	}
	empty, err := ReadBaseline(file)
	if err != nil || empty.Suppresses(moved, expressionID) {
		t.Fatalf("empty snapshot did not replace the previous baseline: %v", err)
	}
}

func TestReadBaselineRejectsInvalidSnapshots(t *testing.T) {
	cases := []string{"", `null`, `{}`, `{"schema":0,"ids":[]}`, `{"schema":2,"ids":[]}`, `{"schema":1}`, `{"schema":1,"ids":null}`,
		`{"schema":1,"ids":[""]}`, `{"schema":1,"ids":[" "]}`, `{"schema":1,"ids":[2]}`, `{"schema":1,"ids":[]} {}`}
	file := filepath.Join(t.TempDir(), "baseline.json")
	for _, input := range cases {
		if err := os.WriteFile(file, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadBaseline(file); err == nil {
			t.Errorf("accepted malformed baseline %q", input)
		}
	}
	if _, err := ReadBaseline(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("expected missing baseline file to fail")
	}
	if err := WriteBaseline(file, campaign.Report{Findings: []campaign.Finding{{Status: "input-gap", Expression: ""}}}, expressionID); err == nil {
		t.Error("expected WriteBaseline with empty stable ID to fail")
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corrupt, []byte(`{broken`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteBaseline(corrupt, campaign.Report{Findings: []campaign.Finding{{Status: "input-gap", Expression: "a"}}}, expressionID); err == nil {
		t.Error("expected WriteBaseline to reject corrupt existing baseline instead of wiping reasons")
	}
}

func TestWriteBaselinePrePublishFailureLeavesOldSnapshot(t *testing.T) {
	file := filepath.Join(t.TempDir(), "baseline.json")
	run := campaign.Report{Findings: []campaign.Finding{{Status: "input-gap", Expression: "old"}}}
	if err := WriteBaseline(file, run, expressionID); err != nil {
		t.Fatal(err)
	}
	if err := WriteBaseline(file, run, func(campaign.Finding) string { return "" }); err == nil {
		t.Fatal("wrote baseline with missing stable ID")
	}
	known, err := ReadBaseline(file)
	if err != nil || !known.Suppresses(run.Findings[0], expressionID) {
		t.Fatalf("previous baseline missing after failed write: %v", err)
	}
}

func TestConcurrentBaselinePublicationsExposeCompleteSnapshots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not allow replacing an open file handle via os.Rename")
	}
	file := filepath.Join(t.TempDir(), "baseline.json")
	old := campaign.Finding{Status: "input-gap", Expression: "old"}
	new := campaign.Finding{Status: "input-gap", Expression: "new"}
	if err := WriteBaseline(file, campaign.Report{Findings: []campaign.Finding{old}}, expressionID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var writers sync.WaitGroup
	for _, finding := range []campaign.Finding{old, new} {
		writers.Go(func() {
			for range 8 {
				if err := WriteBaseline(file, campaign.Report{Findings: []campaign.Finding{finding}}, expressionID); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	go func() {
		writers.Wait()
		close(done)
	}()
	for {
		known, err := ReadBaseline(file)
		if err != nil {
			t.Fatalf("partial baseline became visible: %v", err)
		}
		if known.Suppresses(old, expressionID) == known.Suppresses(new, expressionID) {
			t.Fatal("visible baseline is not a complete snapshot")
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

func TestBaselineLegacyIDSuppressionAndPartialScopeProtection(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "baseline.json")
	f1 := campaign.Finding{ID: "canon-1", LegacyID: "legacy-1", Status: "input-gap", File: "rules/a.go", Line: 5, Rule: "boundary", Expression: "x >= 10", Mutation: "x > 10"}
	f2 := campaign.Finding{ID: "canon-2", Status: "input-gap", File: "rules/b.go", Line: 8, Rule: "boundary", Expression: "y >= 20", Mutation: "y > 20"}

	// Legacy baseline using legacy-1 still suppresses f1 via LegacyID.
	legacyDoc := `{"schema":1,"ids":[{"id":"legacy-1","file":"a.go","reason":"accepted legacy"},{"id":"canon-2","file":"rules/b.go","reason":"keep out of scope"}]}`
	if err := os.WriteFile(file, []byte(legacyDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadBaseline(file)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Suppresses(f1, func(f campaign.Finding) string { return f.ID }) {
		t.Fatal("expected LegacyID to suppress finding against older module-local baseline")
	}

	// Unevaluated (no-sites / no-tests) run must refuse to wipe non-empty baseline.
	for _, eval := range []string{"no-sites", "no-tests"} {
		if _, err := WriteBaselineWithOptions(file, campaign.Report{Evaluation: eval}, func(f campaign.Finding) string { return f.ID }, WriteBaselineOptions{Scoped: true}); err == nil {
			t.Fatalf("expected WriteBaselineWithOptions to refuse overwriting non-empty baseline on %s", eval)
		}
	}

	// Scoped run evaluating only f1 (still surviving) upgrades legacy-1 -> canon-1 while preserving canon-2 and both reasons.
	scopedReport := campaign.Report{
		Findings:     []campaign.Finding{f1},
		EvaluatedIDs: map[string]bool{f1.ID: true, f1.LegacyID: true},
	}
	res, err := WriteBaselineWithOptions(file, scopedReport, func(f campaign.Finding) string { return f.ID }, WriteBaselineOptions{Scoped: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Count != 2 || res.Preserved != 1 || res.Removed != 1 {
		t.Fatalf("unexpected scoped write result: %+v", res)
	}
	updated, err := ReadBaseline(file)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Suppresses(f1, func(f campaign.Finding) string { return f.ID }) || !updated.Suppresses(f2, func(f campaign.Finding) string { return f.ID }) {
		t.Fatal("expected both f1 and out-of-scope f2 to remain suppressed after scoped update")
	}
	if updated.Reason("canon-1") != "accepted legacy" {
		t.Fatalf("expected legacy reason preserved under canonical ID, got %q", updated.Reason("canon-1"))
	}
	if updated.Reason("canon-2") != "keep out of scope" {
		t.Fatalf("expected out-of-scope reason preserved, got %q", updated.Reason("canon-2"))
	}
}

func splitPICT(row string) (string, string, string) {
	fields := strings.Fields(row)
	return fields[0], fields[1], fields[2]
}

func expressionID(f campaign.Finding) string { return f.Expression }

func decode(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("invalid JSON: %v in %s", err, data)
	}
}

type rejectWrites struct{ err error }

func (w rejectWrites) Write([]byte) (int, error) { return 0, w.err }

func TestBaselineEntryLineMetadataAndBackwardCompat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "baseline.json")
	f := campaign.Finding{
		ID:         "gap-line-1",
		Status:     "input-gap",
		File:       "calc.go",
		Line:       42,
		Rule:       "boundary",
		Expression: "x >= 10",
		Mutation:   "x >= 9",
	}
	if err := WriteBaseline(path, campaign.Report{Findings: []campaign.Finding{f}}, func(f campaign.Finding) string { return f.ID }); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"line": 42`) {
		t.Fatalf("expected line metadata in baseline JSON, got:\n%s", raw)
	}
	loaded, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	// Moving the finding to another line must still be suppressed because ID is line-independent.
	moved := f
	moved.Line = 99
	if !loaded.Suppresses(moved, func(f campaign.Finding) string { return f.ID }) {
		t.Fatal("expected moved finding to remain suppressed by baseline")
	}
}

func TestWriteMarkdownStatesAndCountParity(t *testing.T) {
	// 1. Multi-file gaps with LikelyEquivalent + count parity.
	rep := campaign.Report{
		Schema:     1,
		Sites:      4,
		Killed:     5,
		Suppressed: 1,
		Findings: []campaign.Finding{
			{ID: "id-1", Status: "input-gap", File: "a.go", Line: 10, Column: 5, Rule: "boundary", Expression: "x >= 10", Mutation: "x >= 9"},
			{ID: "id-2", Status: "assertion-gap", File: "b.go", Line: 20, Column: 8, Rule: "rounding-mode", Expression: "Round", Mutation: "Ceil",
				LikelyEquivalent: &campaign.LikelyEquivalent{
					Reason:         "half-step matches",
					Counterexample: "2.25 * 0.5",
					IgnoreHint:     "// tmt:ignore[rounding-mode@8:Ceil] half-step matches",
				}},
			{ID: "id-3", Status: "killed", File: "b.go", Line: 30, Column: 2, Rule: "boundary"},
		},
	}
	rep.Reconcile()
	var buf bytes.Buffer
	if err := WriteMarkdown(&buf, rep); err != nil {
		t.Fatal(err)
	}
	md := buf.String()
	if !strings.Contains(md, "**Summary:** 2 gaps (1 suppressed, 1 likely-equivalent)") {
		t.Fatalf("expected 2 gaps with likely-equivalent tally in markdown summary, got:\n%s", md)
	}
	if !strings.Contains(md, "| `a.go` | 1 | 1 | 0 | 0 |") || !strings.Contains(md, "| `b.go` | 1 | 0 | 1 | 0 |") {
		t.Fatalf("expected per-file gap table in markdown, got:\n%s", md)
	}
	if !strings.Contains(md, "**Likely equivalent:** half-step matches") || !strings.Contains(md, "// tmt:ignore[rounding-mode@8:Ceil]") {
		t.Fatalf("expected likely-equivalent block in markdown, got:\n%s", md)
	}

	// 2. Zero gaps.
	buf.Reset()
	if err := WriteMarkdown(&buf, campaign.Report{Schema: 1, Sites: 2, Killed: 3}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No unsuppressed test gaps found.") {
		t.Fatalf("expected zero-gap message, got:\n%s", buf.String())
	}

	// 3. Listed preview.
	buf.Reset()
	if err := WriteMarkdown(&buf, campaign.Report{
		Evaluation: "listed",
		Sites:      1,
		Findings:   []campaign.Finding{{File: "a.go", Line: 5, Column: 3, Rule: "boundary", Expression: "x|y", Mutation: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "**Mode:** List preview") || !strings.Contains(buf.String(), `x\|y`) {
		t.Fatalf("expected listed preview with escaped pipe, got:\n%s", buf.String())
	}

	// 4. Interrupted / Incomplete.
	buf.Reset()
	if err := WriteMarkdown(&buf, campaign.Report{Interrupted: true, Unevaluated: 3, Incomplete: 3}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "Campaign interrupted (3 unevaluated, 3 incomplete)") {
		t.Fatalf("expected interrupted warning, got:\n%s", buf.String())
	}

	// 5. Baseline failed with HTML/Markdown special characters.
	buf.Reset()
	if err := WriteMarkdown(&buf, campaign.Report{
		Evaluation: "baseline-failed",
		BaselineFailure: &campaign.BaselineFailure{
			Kind:    "test-failed",
			Message: "baseline <script>alert(1)</script> failed",
			Packages: []campaign.BaselinePackageStatus{
				{Package: "example.org/p", Status: "failed", Detail: "TestA | <b>boom</b> [x](y)"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	bfMD := buf.String()
	if !strings.Contains(bfMD, "Baseline failed (`test-failed`)") || !strings.Contains(bfMD, "`example.org/p`") {
		t.Fatalf("expected baseline-failed markdown, got:\n%s", bfMD)
	}
	if strings.Contains(bfMD, "<script>") || strings.Contains(bfMD, "<b>") {
		t.Fatalf("expected HTML tags escaped in markdown, got:\n%s", bfMD)
	}
	if !strings.Contains(bfMD, `TestA \| &lt;b&gt;boom&lt;/b&gt; \[x\](y)`) {
		t.Fatalf("expected escaped pipe/HTML/brackets in markdown cell, got:\n%s", bfMD)
	}

	// 6. Explicit non-gap findings (--show-unreached) appear under Other Findings without affecting gap counts.
	buf.Reset()
	if err := WriteMarkdown(&buf, campaign.Report{
		Schema:    1,
		Sites:     2,
		Unreached: 1,
		Findings: []campaign.Finding{
			{Status: "unreached", File: "dead.go", Line: 7, Column: 3, Expression: "a > 1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "## Other Findings") || !strings.Contains(buf.String(), "`dead.go:7:3`") {
		t.Fatalf("expected unreached finding under Other Findings, got:\n%s", buf.String())
	}

	// 7. Raw string backticks in code spans and ~~strikethrough~~ in text are preserved safely.
	buf.Reset()
	if err := WriteMarkdown(&buf, campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{ID: "raw1", Status: "input-gap", File: "raw.go", Line: 3, Column: 1, Rule: "string-literal", Expression: "`raw`", Mutation: `""`, Detail: "keep ~~literal~~ text"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	rawMD := buf.String()
	if !strings.Contains(rawMD, "`` `raw` ``") {
		t.Fatalf("expected double-backtick fence preserving raw string literal, got:\n%s", rawMD)
	}
	if !strings.Contains(rawMD, `keep \~\~literal\~\~ text`) {
		t.Fatalf("expected escaped tildes in markdown text, got:\n%s", rawMD)
	}
}

func TestWriteMarkdownSummaryMode(t *testing.T) {
	rep := campaign.Report{
		Schema:     1,
		Sites:      3,
		Killed:     1,
		Suppressed: 1,
		Findings: []campaign.Finding{
			{ID: "id-1", Status: "input-gap", File: "a.go", Line: 10, Column: 5, Rule: "boundary", Expression: "x >= 10", Mutation: "x >= 9"},
			{ID: "id-2", Status: "assertion-gap", File: "b.go", Line: 20, Column: 8, Rule: "rounding-mode", Expression: "Round", Mutation: "Ceil",
				LikelyEquivalent: &campaign.LikelyEquivalent{Reason: "half-step matches", IgnoreHint: "// tmt:ignore[rounding-mode@8:Ceil] half-step matches"}},
		},
	}
	rep.Reconcile()
	var buf bytes.Buffer
	if err := WriteMarkdownWithOptions(&buf, rep, MarkdownOptions{Summary: true}); err != nil {
		t.Fatal(err)
	}
	md := buf.String()
	summaryIdx := strings.Index(md, "## Gaps by File")
	detailsIdx := strings.Index(md, "<details>\n<summary>Findings (2)</summary>")
	endIdx := strings.Index(md, "</details>")
	if summaryIdx < 0 || detailsIdx < 0 || endIdx < 0 || !(summaryIdx < detailsIdx && detailsIdx < endIdx) {
		t.Fatalf("expected Gaps by File before <details>Findings (2)</details>, got:\n%s", md)
	}
	if strings.Contains(md, "## Findings\n") {
		t.Fatalf("expected ## Findings heading replaced by <details> in summary mode, got:\n%s", md)
	}
	if !strings.Contains(md, "**Summary:** 2 gaps (1 suppressed, 1 likely-equivalent)") {
		t.Fatalf("expected likely-equivalent tally in summary mode, got:\n%s", md)
	}

	// Zero gaps in summary mode must not emit an empty <details> block.
	buf.Reset()
	if err := WriteMarkdownWithOptions(&buf, campaign.Report{Schema: 1, Sites: 1, Killed: 1}, MarkdownOptions{Summary: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "<details>") || !strings.Contains(buf.String(), "No unsuppressed test gaps found.") {
		t.Fatalf("unexpected zero-gap summary markdown:\n%s", buf.String())
	}
}

func TestSARIFURIRejectsWindowsNonLocalAndEncodesPercent(t *testing.T) {
	project := t.TempDir()
	for _, rejected := range []string{
		`C:\repo\a.go`,
		`C:/repo/a.go`,
		`C:`,
		`\\server\share\a.go`,
		`\root\a.go`,
		`/root/a.go`,
		`sub\..\..\outside.go`,
	} {
		if got := artifactURI(rejected, SARIFPaths{}); got != "" {
			t.Errorf("artifactURI(%q, empty) = %q, want empty (rejected)", rejected, got)
		}
		if got := artifactURI(rejected, SARIFPaths{ProjectDir: project, RepositoryDir: project}); got != "" {
			t.Errorf("artifactURI(%q, project) = %q, want empty (rejected)", rejected, got)
		}
	}
	inProj := filepath.Join(project, "in.go")
	if err := os.WriteFile(inProj, []byte("package p\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := artifactURI(inProj, SARIFPaths{ProjectDir: project, RepositoryDir: project}); got != "in.go" {
		t.Errorf("artifactURI(%q, project) = %q, want in.go", inProj, got)
	}
	for _, tc := range []struct {
		in, want string
	}{
		{"a%20b.go", "a%2520b.go"},
		{"src/transfer #1.go", "src/transfer%20%231.go"},
	} {
		if got := artifactURI(tc.in, SARIFPaths{}); got != tc.want {
			t.Errorf("artifactURI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatWeakenedChecksAndMarkdownSummary(t *testing.T) {
	if got := FormatWeakenedChecks(nil); got != "" {
		t.Fatalf("FormatWeakenedChecks(nil) = %q, want empty", got)
	}
	for _, tc := range []struct {
		name string
		wc   campaign.WeakenedChecksSummary
		want string
	}{
		{
			name: "all_zero_empty_reason",
			wc:   campaign.WeakenedChecksSummary{},
			want: "0 evaluated (0 weakened)",
		},
		{
			name: "pure_skip",
			wc:   campaign.WeakenedChecksSummary{SkippedReason: "incompatible_previous_tests"},
			want: "skipped (incompatible previous tests)",
		},
		{
			name: "evaluated_zero_only",
			wc:   campaign.WeakenedChecksSummary{Evaluated: 3, Weakened: 0},
			want: "3 evaluated (0 weakened)",
		},
		{
			name: "skip_with_evaluated_nonzero",
			wc:   campaign.WeakenedChecksSummary{Evaluated: 1, SkippedReason: "incompatible_previous_tests"},
			want: "1 evaluated (0 weakened, skipped: incompatible previous tests)",
		},
		{
			name: "skip_with_incomplete_nonzero",
			wc:   campaign.WeakenedChecksSummary{Incomplete: 1, SkippedReason: "incompatible_previous_tests"},
			want: "0 evaluated (0 weakened, 1 incomplete, skipped: incompatible previous tests)",
		},
		{
			name: "skip_with_pending_nonzero",
			wc:   campaign.WeakenedChecksSummary{PendingComparison: 1, SkippedReason: "incompatible_previous_tests"},
			want: "0 evaluated (0 weakened, 1 pending comparison, skipped: incompatible previous tests)",
		},
		{
			name: "skip_with_unevaluated_nonzero",
			wc:   campaign.WeakenedChecksSummary{Unevaluated: 1, SkippedReason: "incompatible_previous_tests"},
			want: "0 evaluated (0 weakened, 1 unevaluated, skipped: incompatible previous tests)",
		},
		{
			name: "all_counts",
			wc: campaign.WeakenedChecksSummary{
				Evaluated:         5,
				Weakened:          2,
				Incomplete:        1,
				PendingComparison: 3,
				Unevaluated:       4,
			},
			want: "5 evaluated (2 weakened, 1 incomplete, 3 pending comparison, 4 unevaluated)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatWeakenedChecks(&tc.wc); got != tc.want {
				t.Fatalf("FormatWeakenedChecks(%+v) = %q, want %q", tc.wc, got, tc.want)
			}
		})
	}

	// Exact Markdown summary line without WeakenedChecks (must have no trailing semicolon).
	var plainBuf bytes.Buffer
	if err := WriteMarkdown(&plainBuf, campaign.Report{
		Schema: 1,
		Sites:  2,
		Killed: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plainBuf.String(), "**Summary:** 0 gaps (0 suppressed), 3 killed, 0 unreached, 2 sites, 0 incomplete\n\n") {
		t.Fatalf("unexpected plain Markdown summary:\n%s", plainBuf.String())
	}

	// Exact Markdown summary line with 2 weakened-test findings and WeakenedChecks tail.
	var weakBuf bytes.Buffer
	weakRep := campaign.Report{
		Schema:     1,
		Sites:      1,
		Killed:     2,
		Incomplete: 1,
		WeakenedChecks: &campaign.WeakenedChecksSummary{
			Evaluated:  4,
			Weakened:   2,
			Incomplete: 1,
		},
		Findings: []campaign.Finding{
			{ID: "w1", Status: "weakened-test", Evidence: "previous-tests", File: "a.go", Line: 2, Column: 5, Rule: "boundary", Expression: "a >= 1", Mutation: "a > 1"},
			{ID: "w2", Status: "weakened-test", Evidence: "previous-tests", File: "a.go", Line: 5, Column: 5, Rule: "boundary", Expression: "b >= 2", Mutation: "b > 2"},
		},
	}
	weakRep.Reconcile()
	if err := WriteMarkdown(&weakBuf, weakRep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(weakBuf.String(), "**Summary:** 2 gaps (0 suppressed, 2 weakened-test), 2 killed, 0 unreached, 1 sites, 1 incomplete; weakened-test checks: 4 evaluated (2 weakened, 1 incomplete)\n\n") {
		t.Fatalf("unexpected weakened Markdown summary:\n%s", weakBuf.String())
	}

	// Boundary weakenedCount == 1 kills weakenedCount > 0 -> weakenedCount > 1.
	var oneWeakBuf bytes.Buffer
	oneWeakRep := campaign.Report{
		Schema: 1,
		Sites:  1,
		Killed: 1,
		Findings: []campaign.Finding{
			{ID: "w1", Status: "weakened-test", Evidence: "previous-tests", File: "a.go", Line: 2, Column: 5, Rule: "boundary", Expression: "a >= 1", Mutation: "a > 1"},
		},
	}
	oneWeakRep.Reconcile()
	if err := WriteMarkdown(&oneWeakBuf, oneWeakRep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(oneWeakBuf.String(), "**Summary:** 1 gaps (0 suppressed, 1 weakened-test), 1 killed, 0 unreached, 1 sites, 0 incomplete\n\n") {
		t.Fatalf("unexpected 1-weakened Markdown summary:\n%s", oneWeakBuf.String())
	}
}
