package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

// collectTopLevelFuncNames parses every .go file in dir and counts top-level
// function declarations so tests can detect redeclarations.
func collectTopLevelFuncNames(t *testing.T, dir string) map[string]int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for _, obj := range f.Decls {
			if fn, ok := obj.(*ast.FuncDecl); ok && fn.Recv == nil {
				counts[fn.Name.Name]++
			}
		}
	}
	return counts
}

func reviewV099GapReport() campaign.Report {
	return campaign.Report{Findings: []campaign.Finding{
		{ID: "aaaa11112222", Status: "input-gap", File: "price.go", Line: 12, Column: 5, Rule: "boundary", Expression: "x >= 10", Mutation: "x > 10"},
		{ID: "bbbb33334444", Status: "assertion-gap", File: "price.go", Line: 20, Column: 3, Rule: "negation", Expression: "ok", Mutation: "!ok"},
	}}
}

// S14: a second --emit-todos run into another file of the same package must not
// redeclare the functions written by the first run.
func TestReviewV099EmitTodosNoRedeclarationAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	writeV094File(t, dir, "price.go", "package price\n")
	rep := reviewV099GapReport()

	written, skipped, err := emitTodosFile(filepath.Join(dir, "tmt_todo_test.go"), rep)
	if err != nil || written != 2 || skipped != 0 {
		t.Fatalf("first run: written=%d skipped=%d err=%v", written, skipped, err)
	}
	// Same gaps, different output file: everything is already declared.
	second := filepath.Join(dir, "tmt_todo2_test.go")
	written, skipped, err = emitTodosFile(second, rep)
	if err != nil || written != 0 || skipped != 2 {
		t.Fatalf("second run: written=%d skipped=%d err=%v", written, skipped, err)
	}
	if _, statErr := os.Lstat(second); !os.IsNotExist(statErr) {
		t.Fatalf("second run must not create a file when every gap is already declared, statErr=%v", statErr)
	}
	// One new gap appears and the gap order changes: only the new gap is written
	// and no name is redeclared.
	rep2 := reviewV099GapReport()
	rep2.Findings = append([]campaign.Finding{{ID: "cccc55556666", Status: "input-gap", File: "price.go", Line: 12, Column: 9, Rule: "boundary", Expression: "y < 3", Mutation: "y <= 3"}}, rep2.Findings...)
	third := filepath.Join(dir, "tmt_todo3_test.go")
	written, skipped, err = emitTodosFile(third, rep2)
	if err != nil || written != 1 || skipped != 2 {
		t.Fatalf("third run: written=%d skipped=%d err=%v", written, skipped, err)
	}
	for name, n := range collectTopLevelFuncNames(t, dir) {
		if n > 1 {
			t.Fatalf("function %s declared %d times", name, n)
		}
	}
}

// S14: names must not depend on the position of the gap in the current report.
func TestReviewV099EmitTodosNameStableAndCollisionSafe(t *testing.T) {
	g := reviewV099GapReport().Findings[0]
	name := todoFuncName(g)
	if !strings.HasPrefix(name, "TestTMTGap_") || !strings.Contains(name, "_price_L12") {
		t.Fatalf("unexpected todo name %q", name)
	}
	if todoFuncName(g) != name {
		t.Fatal("todo name must be deterministic")
	}
	other := g
	other.ID = "zzzz99998888"
	if todoFuncName(other) == name {
		t.Fatal("different finding IDs must produce different names")
	}

	// A user-written non-function declaration with the same identifier forces a suffix.
	dir := t.TempDir()
	writeV094File(t, dir, "price.go", "package price\n\nvar "+name+" = 1\n")
	path := filepath.Join(dir, "todo_test.go")
	written, skipped, err := emitTodosFile(path, campaign.Report{Findings: []campaign.Finding{g}})
	if err != nil || written != 1 || skipped != 0 {
		t.Fatalf("written=%d skipped=%d err=%v", written, skipped, err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "func "+name+"_2(") {
		t.Fatalf("expected suffixed name %s_2, got:\n%s", name, content)
	}

	// Two gaps that map to the same name in one run get distinct names.
	dir2 := t.TempDir()
	writeV094File(t, dir2, "price.go", "package price\n")
	dup := campaign.Report{Findings: []campaign.Finding{g, g}}
	if written, _, err := emitTodosFile(filepath.Join(dir2, "todo_test.go"), dup); err != nil || written != 2 {
		t.Fatalf("dup run: written=%d err=%v", written, err)
	}
	for fn, n := range collectTopLevelFuncNames(t, dir2) {
		if n > 1 {
			t.Fatalf("function %s declared %d times", fn, n)
		}
	}
}

func reviewV099ExplainReport(file string) []byte {
	b, _ := json.Marshal(campaign.Report{Schema: 1, Findings: []campaign.Finding{
		{ID: "id-explain-111", Status: "input-gap", File: file, Line: 10, Column: 5, Rule: "boundary"},
	}})
	return b
}

// explain must not consume stdin unless --from - is given.
func TestReviewV099ExplainStdinOnlyWithFromDash(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	writeV094File(t, dir, "go.mod", "module example.org/ex\n\ngo 1.26.0\n")
	if err := writeLastReportCache(dir, mustUnmarshalReport(t, reviewV099ExplainReport("cache.go"))); err != nil {
		t.Fatal(err)
	}

	// 1. No --from: the cache is used and stdin is left untouched.
	stdin := bytes.NewReader(append(reviewV099ExplainReport("stdin.go"), []byte("\nnext-id\n")...))
	before := stdin.Len()
	var out, errOut bytes.Buffer
	code := ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", dir}, stdin, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "cache.go:10:5") {
		t.Fatalf("expected cached report, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	if stdin.Len() != before {
		t.Fatalf("explain consumed %d bytes of stdin without --from -", before-stdin.Len())
	}

	// 2. --from - reads the report from stdin.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "--from", "-", "id-explain-111", "--dir", dir}, bytes.NewReader(reviewV099ExplainReport("stdin.go")), &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "stdin.go:10:5") {
		t.Fatalf("expected stdin report, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// 3. --from - with empty stdin fails instead of falling back to the cache.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "--from", "-", "id-explain-111", "--dir", dir}, bytes.NewReader(nil), &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "stdin") {
		t.Fatalf("expected empty stdin error, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// 4. --from - with a nil reader fails too.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "--from", "-", "id-explain-111", "--dir", dir}, nil, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected failure for nil stdin, code=%d err=%q", code, errOut.String())
	}

	// 5. No --from and no cache: the error tells how to read stdin.
	empty := t.TempDir()
	writeV094File(t, empty, "go.mod", "module example.org/empty\n\ngo 1.26.0\n")
	out.Reset()
	errOut.Reset()
	stdin = bytes.NewReader(reviewV099ExplainReport("stdin.go"))
	code = ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", empty}, stdin, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "--from -") {
		t.Fatalf("expected hint about --from -, code=%d err=%q", code, errOut.String())
	}
	if stdin.Len() != len(reviewV099ExplainReport("stdin.go")) {
		t.Fatal("explain consumed stdin without --from -")
	}
}

func mustUnmarshalReport(t *testing.T, b []byte) campaign.Report {
	t.Helper()
	var r campaign.Report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// markdown_summary from .tmt.toml must not block an explicit --format.
func TestReviewV099ConfigMarkdownSummaryYieldsToCLIFormat(t *testing.T) {
	cases := []struct {
		name        string
		cfgFormat   *string
		cfgSummary  bool
		setFlags    map[string]bool
		cliFormat   string
		cliSummary  bool
		wantFormat  string
		wantSummary bool
	}{
		{"cli json overrides config markdown", strPtr("markdown"), true, map[string]bool{"format": true}, "json", false, "json", false},
		{"config markdown keeps summary", strPtr("markdown"), true, map[string]bool{}, "text", false, "markdown", true},
		{"config summary without markdown is dropped", strPtr("json"), true, map[string]bool{}, "text", false, "json", false},
		{"config summary with default text is dropped", nil, true, map[string]bool{}, "text", false, "text", false},
		{"cli markdown uses config summary", nil, true, map[string]bool{"format": true}, "markdown", false, "markdown", true},
		{"explicit cli summary is kept for validation", strPtr("markdown"), false, map[string]bool{"format": true, "markdown-summary": true}, "json", true, "json", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			summary := tc.cfgSummary
			fc := fileConfig{Format: tc.cfgFormat, MarkdownSummary: &summary}
			var cfg campaign.Config
			format := tc.cliFormat
			markdownSummary := tc.cliSummary
			baseline := ""
			showNonViable := false
			ignore := false
			fc.apply(&cfg, &format, &baseline, &showNonViable, &markdownSummary, &ignore, tc.setFlags)
			if format != tc.wantFormat || markdownSummary != tc.wantSummary {
				t.Fatalf("format=%q summary=%v, want %q %v", format, markdownSummary, tc.wantFormat, tc.wantSummary)
			}
		})
	}
}

func strPtr(s string) *string { return &s }

func TestReviewV099ConfigMarkdownSummaryExecute(t *testing.T) {
	dir := t.TempDir()
	writeV094File(t, dir, "go.mod", "module example.org/mdsum\n\ngo 1.26.0\n")
	writeV094File(t, dir, "a.go", "package mdsum\n\nfunc F(x int) bool { return x >= 5 }\n")
	writeV094File(t, dir, ".tmt.toml", "format = \"markdown\"\nmarkdown_summary = true\n")

	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--format", "json", "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("expected --format json to override config, code=%d err=%q", code, errOut.String())
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("expected JSON output, got %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--format", "json", "--markdown-summary", "."}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "--markdown-summary requires --format markdown") {
		t.Fatalf("explicit CLI conflict must still fail, code=%d err=%q", code, errOut.String())
	}
}

// A failed or uncacheable run must not leave the previous report behind for explain.
func TestReviewV099StaleReportCacheIsInvalidated(t *testing.T) {
	t.Run("baseline failed", func(t *testing.T) {
		t.Setenv("TMT_CACHE_DIR", t.TempDir())
		dir := t.TempDir()
		writeV094File(t, dir, "go.mod", "module example.org/stale\n\ngo 1.26.0\n")
		writeV094File(t, dir, "a.go", "package stale\n\nfunc F(x int) bool { return x >= 5 }\n")
		writeV094File(t, dir, "a_test.go", "package stale\n\nimport \"testing\"\n\nfunc TestBad(t *testing.T) { t.Fatal(\"baseline fails\") }\n")
		if err := writeLastReportCache(dir, mustUnmarshalReport(t, reviewV099ExplainReport("a.go"))); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "json", "."}, &out, &errOut)
		if code != 1 {
			t.Fatalf("expected baseline failure, code=%d err=%q", code, errOut.String())
		}
		assertExplainHasNoStaleReport(t, dir)
	})
	t.Run("cache write fails", func(t *testing.T) {
		t.Setenv("TMT_CACHE_DIR", t.TempDir())
		dir := t.TempDir()
		writeV094File(t, dir, "go.mod", "module example.org/stale2\n\ngo 1.26.0\n")
		writeV094File(t, dir, "a.go", "package stale2\n\nfunc F(x int) bool { return x >= 5 }\n")
		writeV094File(t, dir, "a_test.go", "package stale2\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { if !F(9) || F(1) { t.Fatal(\"bad\") } }\n")
		if err := writeLastReportCache(dir, mustUnmarshalReport(t, reviewV099ExplainReport("a.go"))); err != nil {
			t.Fatal(err)
		}
		orig := reportCacheMaxBytes
		reportCacheMaxBytes = 8
		t.Cleanup(func() { reportCacheMaxBytes = orig })
		var out, errOut bytes.Buffer
		code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--format", "json", "."}, &out, &errOut)
		if code == 1 {
			t.Fatalf("analyze itself must not fail on cache write errors, err=%q", errOut.String())
		}
		assertExplainHasNoStaleReport(t, dir)
		if !strings.Contains(errOut.String(), "report cache") {
			t.Fatalf("expected a warning about the report cache, got %q", errOut.String())
		}
	})
}

func assertExplainHasNoStaleReport(t *testing.T, dir string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", dir}, nil, &out, &errOut)
	if code != 1 || strings.Contains(out.String(), "a.go:10:5") {
		t.Fatalf("explain must not return the stale report, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

// A failed run in a subdirectory must not let explain fall back to the parent
// module's older report.
func TestReviewV099FailedSubdirRunBlocksParentFallback(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	root := t.TempDir()
	writeV094File(t, root, "go.mod", "module example.org/sub\n\ngo 1.26.0\n")
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkg, 0755); err != nil {
		t.Fatal(err)
	}
	if err := writeLastReportCache(root, mustUnmarshalReport(t, reviewV099ExplainReport("a.go"))); err != nil {
		t.Fatal(err)
	}
	// Precondition: without a run in pkg, explain falls back to the module root.
	var out, errOut bytes.Buffer
	if code := ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", pkg}, nil, &out, &errOut); code != 0 {
		t.Fatalf("expected parent fallback, code=%d err=%q", code, errOut.String())
	}
	if err := invalidateLastReportCache(pkg, "analyze did not finish with a report"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code := ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", pkg}, nil, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "left no report") {
		t.Fatalf("expected tombstone to stop fallback, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	// A later successful run at the module root supersedes the subdirectory tombstone.
	tombPath, _ := cachedReportPath(pkg)
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(tombPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := writeLastReportCache(root, mustUnmarshalReport(t, reviewV099ExplainReport("fresh.go"))); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", pkg}, nil, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "fresh.go:10:5") {
		t.Fatalf("expected newer parent report, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

// Invalidation must not follow a symlinked reports directory.
func TestReviewV099InvalidationRejectsSymlinkedCacheDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX cache directory checks")
	}
	cacheRoot := t.TempDir()
	t.Setenv("TMT_CACHE_DIR", cacheRoot)
	dir := t.TempDir()
	outside := t.TempDir()
	p, err := cachedReportPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, filepath.Base(p))
	if err := os.WriteFile(victim, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cacheRoot, "reports")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := invalidateLastReportCache(dir, "test"); err == nil {
		t.Fatal("expected invalidation through a symlinked reports dir to fail")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("file outside the cache was touched: %q %v", b, err)
	}
}

// TOML basic strings accept only TOML escapes; integers accept underscores.
func TestReviewV099TOMLStringEscapes(t *testing.T) {
	ok := []struct{ in, want string }{
		{`"plain"`, "plain"},
		{`"a\tb"`, "a\tb"},
		{`"\b\t\n\f\r\"\\"`, "\b\t\n\f\r\"\\"},
		{`"\e[0m"`, "\x1b[0m"},
		{`"^Test\u0041"`, "^TestA"},
		{`"\U0001F600"`, "\U0001F600"},
		{`"\x41"`, "A"}, // TOML 1.1: \xHH is U+00HH
		{`"\xe9"`, "\u00e9"},
		{`"^Test\\x41"`, `^Test\x41`},
		{"\"tab\there\"", "tab\there"},
		{`'C:\path\x41'`, `C:\path\x41`},
		{`""`, ""},
	}
	for _, tc := range ok {
		got, err := parseTOMLString(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseTOMLString(%s) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	bad := []string{
		`"\a"`, `"\v"`, `"\0"`, `"\101"`, `"\'"`, `"\q"`,
		`"\x4"`, `"\xZZ"`, `"\u004"`, `"\uD800"`, `"\U00110000"`, `"\UDFFF0000"`,
		`"trailing\"`, `"a"b"`, "\"ctl\x01\"", "\"del\x7f\"", "\"nl\nx\"",
		"'ctl\x01'", `"`, `"\u0000"`, `"\x00"`, "\"nul\x00\"",
	}
	for _, in := range bad {
		if got, err := parseTOMLString(in); err == nil {
			t.Errorf("parseTOMLString(%q) = %q, want error", in, got)
		}
	}
}

func TestReviewV099TOMLIntegers(t *testing.T) {
	ok := []struct {
		in   string
		want int
	}{
		{"0", 0}, {"+0", 0}, {"-0", 0}, {"42", 42}, {"+4", 4}, {"-17", -17},
		{"1_000", 1000}, {"1_2_3", 123}, {"0x1F", 31}, {"0x7f_ff", 0x7fff},
		{"0o17", 15}, {"0b1010", 10}, {"0x00ff", 255},
	}
	for _, tc := range ok {
		got, err := parseTOMLInt(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseTOMLInt(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
	}
	bad := []string{
		"", "_1", "1_", "1__0", "01", "+01", "00", "0X1F", "0x", "0x_1", "+0x1", "-0x1",
		"0o8", "0b2", "1.0", "1e3", "abc", "9223372036854775808", "-9223372036854775809",
		"0xFFFFFFFFFFFFFFFFF", " 1", "+", "-",
	}
	for _, in := range bad {
		if got, err := parseTOMLInt(in); err == nil {
			t.Errorf("parseTOMLInt(%q) = %d, want error", in, got)
		}
	}
}

func TestReviewV099TOMLConfigEndToEnd(t *testing.T) {
	fc, err := parseTOMLConfig("x.toml", "jobs = 1_0\ntest = \"^Test\\u0041\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if fc.Jobs == nil || *fc.Jobs != 10 || fc.TestRun == nil || *fc.TestRun != "^TestA" {
		t.Fatalf("unexpected config %+v", fc)
	}
	if _, err := parseTOMLConfig("x.toml", "test = \"^Test\\a\"\n"); err == nil {
		t.Fatal("expected invalid escape to be rejected")
	}
}

// Text output must read weakened/likely-equivalent counts from the reconciled fields.
func TestReviewV099TextUsesReconciledCounts(t *testing.T) {
	rep := campaign.Report{Survived: 3, WeakenedTests: 2, LikelyEquivalent: 1}
	var out bytes.Buffer
	if err := writeText(&out, rep, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "3 survived (2 weakened-test, 1 likely-equivalent)") {
		t.Fatalf("expected reconciled counts in summary, got:\n%s", out.String())
	}
	// Findings alone (not reconciled) must not change the printed counts.
	rep = campaign.Report{Findings: []campaign.Finding{{Status: "weakened-test", File: "a.go", Line: 1}}}
	out.Reset()
	if err := writeText(&out, rep, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "weakened-test)") {
		t.Fatalf("summary must not recount findings, got:\n%s", out.String())
	}
}

// PICT: verification/pict/review-v099-cli-explain.pict (seed: .seed.tsv).
func TestReviewV099ExplainInputPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "review-v099-cli-explain.tsv", "From", "Stdin", "Cache") {
		from, stdinKind, cacheState := row[0], row[1], row[2]
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			t.Setenv("TMT_CACHE_DIR", t.TempDir())
			dir := t.TempDir()
			writeV094File(t, dir, "go.mod", "module example.org/pict\n\ngo 1.26.0\n")
			switch cacheState {
			case "present":
				if err := writeLastReportCache(dir, mustUnmarshalReport(t, reviewV099ExplainReport("cache.go"))); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				p, err := cachedReportPath(dir)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("{corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var stdinBytes []byte
			switch stdinKind {
			case "empty":
				stdinBytes = []byte(" \n")
			case "invalid":
				stdinBytes = []byte("{not-json")
			case "valid_json":
				stdinBytes = reviewV099ExplainReport("stdin.go")
			case "valid_jsonl":
				stdinBytes = []byte(`{"schema":1,"type":"finding","id":"id-explain-111","finding":{"id":"id-explain-111","status":"input-gap","file":"stdin.go","line":10,"column":5,"rule":"boundary"}}` + "\n")
			}
			var in *bytes.Reader
			args := []string{"explain", "id-explain-111", "--dir", dir}
			switch from {
			case "dash":
				args = append(args, "--from", "-")
			case "file_valid":
				p := filepath.Join(t.TempDir(), "r.json")
				if err := os.WriteFile(p, reviewV099ExplainReport("file.go"), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--from", p)
			case "file_missing":
				args = append(args, "--from", filepath.Join(t.TempDir(), "missing.json"))
			}
			var out, errOut bytes.Buffer
			var code int
			if stdinKind == "nil" {
				code = ExecuteWithStdin(context.Background(), args, nil, &out, &errOut)
			} else {
				in = bytes.NewReader(stdinBytes)
				code = ExecuteWithStdin(context.Background(), args, in, &out, &errOut)
			}
			if from != "dash" && in != nil && in.Len() != len(stdinBytes) {
				t.Fatalf("stdin consumed without --from -")
			}
			wantOK := func(file string) {
				t.Helper()
				if code != 0 || !strings.Contains(out.String(), file+":10:5") {
					t.Fatalf("want %s, code=%d out=%q err=%q", file, code, out.String(), errOut.String())
				}
			}
			wantErr := func(substr string) {
				t.Helper()
				if code != 1 || !strings.Contains(errOut.String(), substr) {
					t.Fatalf("want error containing %q, code=%d out=%q err=%q", substr, code, out.String(), errOut.String())
				}
			}
			switch from {
			case "file_valid":
				wantOK("file.go")
			case "file_missing":
				wantErr("read report")
			case "dash":
				switch stdinKind {
				case "nil", "empty":
					wantErr("--from -")
				case "invalid":
					wantErr("parse report")
				default:
					wantOK("stdin.go")
				}
			case "unset":
				switch cacheState {
				case "present":
					wantOK("cache.go")
				case "absent":
					wantErr("--from -")
				case "corrupt":
					wantErr("parse cached report")
				}
			}
		})
	}
}

// PICT: verification/pict/review-v099-cli-mdsummary.pict (seed: .seed.tsv).
func TestReviewV099MarkdownSummaryPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "review-v099-cli-mdsummary.tsv", "CfgFormat", "CfgSummary", "CliFormat", "CliSummary") {
		cfgFormat, cfgSummary, cliFormat, cliSummary := row[0], row[1], row[2], row[3]
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			var fc fileConfig
			if cfgFormat != "none" {
				fc.Format = strPtr(cfgFormat)
			}
			if cfgSummary != "unset" {
				v := cfgSummary == "true"
				fc.MarkdownSummary = &v
			}
			setFlags := map[string]bool{}
			format, summary := "text", false
			if cliFormat != "unset" {
				setFlags["format"] = true
				format = cliFormat
			}
			if cliSummary == "true" {
				setFlags["markdown-summary"] = true
				summary = true
			}
			var cfg campaign.Config
			baseline, showNonViable, ignore := "", false, false
			fc.apply(&cfg, &format, &baseline, &showNonViable, &summary, &ignore, setFlags)
			err := validateReportFormat(format, summary)

			wantFormat := "text"
			if cliFormat != "unset" {
				wantFormat = cliFormat
			} else if cfgFormat != "none" {
				wantFormat = cfgFormat
			}
			wantSummary := cliSummary == "true" || (wantFormat == "markdown" && cfgSummary == "true")
			wantErr := cliSummary == "true" && wantFormat != "markdown"
			if format != wantFormat || summary != wantSummary || (err != nil) != wantErr {
				t.Fatalf("format=%q summary=%v err=%v; want %q %v err=%v", format, summary, err, wantFormat, wantSummary, wantErr)
			}
		})
	}
}

// Stubs written by older versions (sequence-number names) are recognized by
// their "// id:" marker, and unparsable ignored files do not abort emission.
func TestReviewV099EmitTodosRecognizesLegacyStubsAndIgnoresBrokenFiles(t *testing.T) {
	dir := t.TempDir()
	writeV094File(t, dir, "price.go", "package price\n")
	writeV094File(t, dir, "old_todo_test.go", "package price\n\nimport \"testing\"\n\n// INPUT GAP at price.go:12:5\n// id: aaaa11112222\nfunc TestTMTGap_001_price_L12(t *testing.T) {\n\tt.Skip(\"TODO\")\n}\n")
	writeV094File(t, dir, "_scratch.go", "package price\n\nfunc broken( {\n")
	path := filepath.Join(dir, "new_todo_test.go")
	written, skipped, err := emitTodosFile(path, reviewV099GapReport())
	if err != nil || written != 1 || skipped != 1 {
		t.Fatalf("written=%d skipped=%d err=%v", written, skipped, err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "aaaa11112222") || !strings.Contains(string(content), "bbbb33334444") {
		t.Fatalf("expected only the new gap, got:\n%s", content)
	}
}

// Gemini review: the search for a newer enclosing report starts from the
// directory that owns the tombstone, not from the --dir below it.
func TestReviewV099ExplainTombstoneFallbackFromNestedDir(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	root := t.TempDir()
	writeV094File(t, root, "go.work", "go 1.26.0\n\nuse ./mod\n")
	mod := filepath.Join(root, "mod")
	pkg := filepath.Join(mod, "pkg")
	if err := os.MkdirAll(pkg, 0755); err != nil {
		t.Fatal(err)
	}
	writeV094File(t, mod, "go.mod", "module example.org/mod\n\ngo 1.26.0\n")
	if err := invalidateLastReportCache(mod, "analyze did not finish with a report"); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", pkg}, nil, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "left no report") {
		t.Fatalf("expected the module's tombstone, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	tombPath, _ := cachedReportPath(mod)
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(tombPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := writeLastReportCache(root, mustUnmarshalReport(t, reviewV099ExplainReport("fresh.go"))); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "id-explain-111", "--dir", pkg}, nil, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "fresh.go:10:5") {
		t.Fatalf("expected the workspace's newer report, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}
