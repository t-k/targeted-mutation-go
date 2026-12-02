package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
	"github.com/t-k/targeted-mutation-go/internal/reporting"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tmt-cli-test-cache-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create isolated test cache dir: %v\n", err)
		os.Exit(1)
	}
	if err := os.Setenv("TMT_CACHE_DIR", dir); err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "failed to set TMT_CACHE_DIR: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestExplainDevNullWithoutCacheShowsAccurateMessage(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	projectDir := t.TempDir()

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	var out, errOut bytes.Buffer
	code := ExecuteWithStdin(context.Background(), []string{"explain", "deadbeef", "--dir", projectDir}, devNull, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	msg := errOut.String()
	if strings.Contains(msg, "stdin is a terminal") {
		t.Fatalf("error must not claim stdin is a terminal for %s: %q", os.DevNull, msg)
	}
	if !strings.Contains(msg, "no report on stdin") {
		t.Fatalf("expected 'no report on stdin' in error, got: %q", msg)
	}
}

func TestExplainInputResolutionPICT(t *testing.T) {
	type pictCase struct {
		fromFlag    string
		stdinSource string
		cacheState  string
		dirFlag     string
	}
	// Generated from docs.local/coverage-ledger/v0.9.5/explain_input.pict
	// with seed docs.local/coverage-ledger/v0.9.5/explain_input.seed.tsv (36 cases).
	cases := []pictCase{
		{"unset", "char_device_devnull", "absent", "default_cwd"},
		{"unset", "char_device_devnull", "present_exact_dir", "explicit_project_dir"},
		{"unset", "nil", "present_exact_dir", "explicit_project_dir"},
		{"unset", "pipe_empty", "present_exact_dir", "explicit_project_dir"},
		{"unset", "pipe_invalid", "present_exact_dir", "explicit_project_dir"},
		{"unset", "pipe_valid_json", "present_exact_dir", "explicit_project_dir"},
		{"unset", "char_device_devnull", "present_parent_root", "explicit_subdir"},
		{"unset", "char_device_devnull", "corrupt_json", "explicit_project_dir"},
		{"unset", "char_device_devnull", "symlink_rejected", "explicit_project_dir"},
		{"set_valid", "pipe_invalid", "corrupt_json", "default_cwd"},
		{"set_missing", "nil", "present_exact_dir", "default_cwd"},
		{"unset", "pipe_invalid", "present_parent_root", "explicit_subdir"},
		{"unset", "pipe_empty", "symlink_rejected", "explicit_subdir"},
		{"set_valid", "pipe_valid_json", "symlink_rejected", "default_cwd"},
		{"unset", "pipe_valid_jsonl", "present_exact_dir", "explicit_subdir"},
		{"unset", "pipe_valid_jsonl", "symlink_rejected", "explicit_project_dir"},
		{"unset", "pipe_valid_json", "present_parent_root", "explicit_subdir"},
		{"unset", "nil", "present_parent_root", "explicit_subdir"},
		{"unset", "pipe_valid_json", "corrupt_json", "explicit_subdir"},
		{"unset", "nil", "symlink_rejected", "explicit_subdir"},
		{"set_missing", "pipe_valid_jsonl", "corrupt_json", "default_cwd"},
		{"unset", "pipe_valid_json", "absent", "explicit_subdir"},
		{"unset", "pipe_valid_jsonl", "present_parent_root", "explicit_subdir"},
		{"set_valid", "nil", "absent", "default_cwd"},
		{"set_missing", "pipe_empty", "absent", "default_cwd"},
		{"unset", "pipe_empty", "corrupt_json", "explicit_project_dir"},
		{"set_valid", "pipe_empty", "present_exact_dir", "default_cwd"},
		{"set_missing", "pipe_invalid", "symlink_rejected", "default_cwd"},
		{"unset", "pipe_valid_jsonl", "absent", "explicit_project_dir"},
		{"set_missing", "char_device_devnull", "present_exact_dir", "default_cwd"},
		{"set_valid", "char_device_devnull", "corrupt_json", "default_cwd"},
		{"unset", "nil", "corrupt_json", "explicit_project_dir"},
		{"unset", "pipe_empty", "present_parent_root", "explicit_subdir"},
		{"set_valid", "pipe_valid_jsonl", "absent", "default_cwd"},
		{"set_missing", "pipe_valid_json", "symlink_rejected", "default_cwd"},
		{"set_missing", "pipe_invalid", "absent", "default_cwd"},
	}

	makeReport := func(sourceTag string) campaign.Report {
		return campaign.Report{
			Schema: 1,
			Findings: []campaign.Finding{
				{
					ID:         "id-target-111",
					Status:     "input-gap",
					File:       sourceTag + ".go",
					Line:       10,
					Column:     5,
					Rule:       "boundary",
					Expression: "x >= 10",
					Mutation:   "x >= 9",
				},
			},
		}
	}

	for idx, tc := range cases {
		name := strings.Join([]string{tc.fromFlag, tc.stdinSource, tc.cacheState, tc.dirFlag}, "/")
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMT_CACHE_DIR", t.TempDir())
			projectRoot := t.TempDir()
			if err := os.WriteFile(filepath.Join(projectRoot, "go.mod"), []byte("module example.org/p\n\ngo 1.26.0\n"), 0600); err != nil {
				t.Fatal(err)
			}
			subDir := filepath.Join(projectRoot, "pkg", "sub")
			if err := os.MkdirAll(subDir, 0755); err != nil {
				t.Fatal(err)
			}

			// Determine target --dir.
			var targetDir string
			var args []string
			args = append(args, "explain", "id-target-111")
			switch tc.dirFlag {
			case "default_cwd":
				origWD, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chdir(projectRoot); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chdir(origWD) })
				targetDir = projectRoot
			case "explicit_project_dir":
				targetDir = projectRoot
				args = append(args, "--dir", projectRoot)
			case "explicit_subdir":
				targetDir = subDir
				args = append(args, "--dir", subDir)
			default:
				t.Fatalf("case %d: unknown dirFlag %q", idx, tc.dirFlag)
			}

			// Configure --from flag.
			switch tc.fromFlag {
			case "set_valid":
				fromFile := filepath.Join(t.TempDir(), "explicit.json")
				b, err := json.Marshal(makeReport("from_file"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(fromFile, b, 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--from", fromFile)
			case "set_missing":
				args = append(args, "--from", filepath.Join(t.TempDir(), "missing.json"))
			case "unset":
			default:
				t.Fatalf("case %d: unknown fromFlag %q", idx, tc.fromFlag)
			}

			// Configure cache state.
			switch tc.cacheState {
			case "absent":
			case "present_exact_dir":
				if err := writeLastReportCache(targetDir, makeReport("cache_exact")); err != nil {
					t.Fatal(err)
				}
			case "present_parent_root":
				if err := writeLastReportCache(projectRoot, makeReport("cache_parent")); err != nil {
					t.Fatal(err)
				}
			case "corrupt_json":
				p, err := cachedReportPath(targetDir)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("{corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink_rejected":
				p, err := cachedReportPath(targetDir)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				secret := filepath.Join(t.TempDir(), "other.json")
				b, _ := json.Marshal(makeReport("symlink_target"))
				if err := os.WriteFile(secret, b, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(secret, p); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
			default:
				t.Fatalf("case %d: unknown cacheState %q", idx, tc.cacheState)
			}

			// Configure stdin.
			var in io.Reader
			switch tc.stdinSource {
			case "nil":
				in = nil
			case "char_device_devnull":
				f, err := os.Open(os.DevNull)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				in = f
			case "pipe_empty":
				in = bytes.NewReader([]byte("   \n"))
			case "pipe_invalid":
				in = bytes.NewReader([]byte("{not-json"))
			case "pipe_valid_json":
				b, _ := json.Marshal(makeReport("stdin_json"))
				in = bytes.NewReader(b)
			case "pipe_valid_jsonl":
				var buf bytes.Buffer
				if err := reporting.WriteJSONL(&buf, makeReport("stdin_jsonl"), findingID); err != nil {
					t.Fatal(err)
				}
				in = bytes.NewReader(buf.Bytes())
			default:
				t.Fatalf("case %d: unknown stdinSource %q", idx, tc.stdinSource)
			}

			var out, errOut bytes.Buffer
			code := ExecuteWithStdin(context.Background(), args, in, &out, &errOut)

			// Oracle: verify exact precedence and error semantics.
			switch tc.fromFlag {
			case "set_valid":
				if code != 0 || !strings.Contains(out.String(), "from_file.go:10:5") {
					t.Fatalf("expected --from report, got code=%d out=%q err=%q", code, out.String(), errOut.String())
				}
				return
			case "set_missing":
				if code != 1 || !strings.Contains(errOut.String(), "read report") {
					t.Fatalf("expected read report error for missing --from, got code=%d err=%q", code, errOut.String())
				}
				return
			}

			// --from unset: non-empty stdin takes precedence over cache.
			switch tc.stdinSource {
			case "pipe_valid_json":
				if code != 0 || !strings.Contains(out.String(), "stdin_json.go:10:5") {
					t.Fatalf("expected stdin json report, got code=%d out=%q err=%q", code, out.String(), errOut.String())
				}
				return
			case "pipe_valid_jsonl":
				if code != 0 || !strings.Contains(out.String(), "stdin_jsonl.go:10:5") {
					t.Fatalf("expected stdin jsonl report, got code=%d out=%q err=%q", code, out.String(), errOut.String())
				}
				return
			case "pipe_invalid":
				if code != 1 || !strings.Contains(errOut.String(), "parse report") {
					t.Fatalf("expected parse report error for invalid stdin, got code=%d out=%q err=%q", code, out.String(), errOut.String())
				}
				return
			}

			// No report on stdin -> fallback to cache.
			switch tc.cacheState {
			case "present_exact_dir":
				if code != 0 || !strings.Contains(out.String(), "cache_exact.go:10:5") {
					t.Fatalf("expected exact cached report, got code=%d out=%q err=%q", code, out.String(), errOut.String())
				}
			case "present_parent_root":
				if code != 0 || !strings.Contains(out.String(), "cache_parent.go:10:5") {
					t.Fatalf("expected parent cached report, got code=%d out=%q err=%q", code, out.String(), errOut.String())
				}
			case "absent":
				if code != 1 || strings.Contains(errOut.String(), "stdin is a terminal") || !strings.Contains(errOut.String(), "no report on stdin") {
					t.Fatalf("expected accurate no-report error, got code=%d err=%q", code, errOut.String())
				}
			case "corrupt_json":
				if code != 1 || !strings.Contains(errOut.String(), "parse cached report") {
					t.Fatalf("expected parse cached report error, got code=%d err=%q", code, errOut.String())
				}
			case "symlink_rejected":
				if code != 1 || !strings.Contains(errOut.String(), "not a regular file") {
					t.Fatalf("expected symlink rejection error, got code=%d err=%q", code, errOut.String())
				}
			}
		})
	}
}

func TestAnalyzeTextRunCachesReportForExplain(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	writeV094File(t, dir, "go.mod", "module example.org/explaincache\n\ngo 1.26.0\n")
	writeV094File(t, dir, "calc.go", `package explaincache

func Eligible(x int) bool {
	return x >= 10
}
`)
	writeV094File(t, dir, "calc_test.go", `package explaincache

import "testing"

func TestEligible(t *testing.T) {
	if !Eligible(20) {
		t.Fatal("expected true")
	}
	if Eligible(0) {
		t.Fatal("expected false")
	}
}
`)

	// 1. Run analyze with default text output (no --format json).
	var analyzeOut, analyzeErr bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "."}, &analyzeOut, &analyzeErr)
	if code != 2 {
		t.Fatalf("expected exit 2 (gap found), got %d stdout=%s stderr=%s", code, analyzeOut.String(), analyzeErr.String())
	}

	// Extract an ID printed in text output.
	var extractedID string
	for line := range strings.SplitSeq(analyzeOut.String(), "\n") {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "id: "); ok && after != "" {
			extractedID = strings.TrimSpace(after)
			break
		}
	}
	if extractedID == "" {
		t.Fatalf("expected text output to include 'id: <ID>', got:\n%s", analyzeOut.String())
	}

	// 2. Run explain with that ID and /dev/null stdin (no --from needed!).
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	var explainOut, explainErr bytes.Buffer
	code = ExecuteWithStdin(context.Background(), []string{"explain", extractedID, "--dir", dir}, devNull, &explainOut, &explainErr)
	if code != 0 {
		t.Fatalf("explain from cached text run failed (%d): %s", code, explainErr.String())
	}
	if !strings.Contains(explainOut.String(), "id: "+extractedID) || !strings.Contains(explainOut.String(), "calc.go:") {
		t.Fatalf("unexpected explain output:\n%s", explainOut.String())
	}

	// 3. Running --list must NOT overwrite the cached evaluation report.
	var listOut, listErr bytes.Buffer
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "."}, &listOut, &listErr)
	if code != 0 {
		t.Fatalf("analyze --list failed (%d): %s", code, listErr.String())
	}
	explainOut.Reset()
	explainErr.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", extractedID, "--dir", dir}, nil, &explainOut, &explainErr)
	if code != 0 || !strings.Contains(explainOut.String(), "id: "+extractedID) {
		t.Fatalf("--list should not have overwritten cached evaluation report: code=%d out=%q err=%q", code, explainOut.String(), explainErr.String())
	}

	// 4. A baseline-failed run must NOT overwrite the cached evaluation report.
	writeV094File(t, dir, "calc_test.go", `package explaincache

import "testing"

func TestEligible(t *testing.T) {
	t.Fatal("broken baseline")
}
`)
	var failOut, failErr bytes.Buffer
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "."}, &failOut, &failErr)
	if code != 1 {
		t.Fatalf("expected exit 1 on baseline failure, got %d", code)
	}
	explainOut.Reset()
	explainErr.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", extractedID, "--dir", dir}, nil, &explainOut, &explainErr)
	if code != 0 || !strings.Contains(explainOut.String(), "id: "+extractedID) {
		t.Fatalf("baseline-failed run should not have overwritten cached evaluation report: code=%d out=%q err=%q", code, explainOut.String(), explainErr.String())
	}
}

func TestAnalyzeBestEffortWhenCacheUnwritable(t *testing.T) {
	// Point TMT_CACHE_DIR to a regular file so MkdirAll fails.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMT_CACHE_DIR", blocker)

	dir := t.TempDir()
	writeV094File(t, dir, "go.mod", "module example.org/unwritablecache\n\ngo 1.26.0\n")
	writeV094File(t, dir, "ok.go", "package unwritablecache\nfunc Ok(x int) bool { return x >= 1 }\n")
	writeV094File(t, dir, "ok_test.go", `package unwritablecache
import "testing"
func TestOk(t *testing.T) {
	if Ok(0) || !Ok(1) { t.Fatal("fail") }
}
`)

	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("analyze must succeed even when cache dir is unwritable: code=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
}

func TestCacheInsideProjectDoesNotInvalidateCheckpoint(t *testing.T) {
	dir := t.TempDir()
	inProjectCache := filepath.Join(dir, "local-cache")
	t.Setenv("TMT_CACHE_DIR", inProjectCache)

	writeV094File(t, dir, "go.mod", "module example.org/ckptcache\n\ngo 1.26.0\n")
	writeV094File(t, dir, "calc.go", "package ckptcache\nfunc Ok(x int) bool { return x >= 10 }\n")
	writeV094File(t, dir, "calc_test.go", `package ckptcache
import "testing"
func TestOk(t *testing.T) {
	if Ok(9) || !Ok(10) { t.Fatal("fail") }
}
`)
	ckpt := filepath.Join(t.TempDir(), "campaign.jsonl")

	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--checkpoint", ckpt, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("first checkpoint run failed (%d): %s", code, errOut.String())
	}

	// Write another project's report into the same in-project cache before resuming.
	otherDir := t.TempDir()
	if err := writeLastReportCache(otherDir, campaign.Report{Schema: 1}); err != nil {
		t.Fatal(err)
	}

	// Second run with the same checkpoint must resume cleanly despite cache files inside dir.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--jobs=1", "--checkpoint", ckpt, "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("second checkpoint run failed (%d) due to in-project cache: %s", code, errOut.String())
	}
}

func TestReportOnlyDoesNotOverwriteOtherProjectCache(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	projA := t.TempDir()
	projB := t.TempDir()

	writeV094File(t, projA, "go.mod", "module example.org/proja\n\ngo 1.26.0\n")
	writeV094File(t, projA, "a.go", "package proja\nfunc A(x int) bool { return x >= 10 }\n")
	writeV094File(t, projA, "a_test.go", `package proja
import "testing"
func TestA(t *testing.T) {
	if !A(20) { t.Fatal("fail") }
}
`)
	ckptA := filepath.Join(t.TempDir(), "a.jsonl")
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", projA, "--jobs=1", "--checkpoint", ckptA, "."}, &out, &errOut)
	if code != 2 {
		t.Fatalf("projA analyze expected exit 2, got %d: %s", code, errOut.String())
	}

	// Seed projB cache with its own distinct finding.
	if err := writeLastReportCache(projB, campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{
			{ID: "projb-only-111", Status: "input-gap", File: "b.go", Line: 5, Column: 3, Rule: "boundary", Expression: "y >= 1", Mutation: "y >= 2"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Render projA's checkpoint from projB using --report-only.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", projB, "--checkpoint", ckptA, "--report-only", "--format", "json"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("--report-only expected exit 2, got %d: %s", code, errOut.String())
	}

	// projB's cache must still hold projb-only-111.
	out.Reset()
	errOut.Reset()
	code = ExecuteWithStdin(context.Background(), []string{"explain", "projb-only-111", "--dir", projB}, nil, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "b.go:5:3") {
		t.Fatalf("projB cache was overwritten by --report-only: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestFindCachedReportRespectsProjectBoundaries(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	outer := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outer, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	writeV094File(t, outer, "go.mod", "module example.org/outer\n\ngo 1.26.0\n")
	if err := writeLastReportCache(outer, campaign.Report{
		Schema:   1,
		Findings: []campaign.Finding{{ID: "outer-1", Status: "input-gap", File: "outer.go", Line: 1, Column: 1}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Independent nested git repo must NOT inherit outer cache.
	nestedGit := filepath.Join(outer, "nested-repo")
	if err := os.MkdirAll(filepath.Join(nestedGit, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if p, ok := findCachedReportPath(nestedGit); ok {
		t.Fatalf("independent nested git repo must not inherit outer cache %q", p)
	}

	// 2. Independent nested go.mod (both root and subdirectory) must NOT inherit outer go.mod cache.
	nestedMod := filepath.Join(outer, "nested-mod")
	writeV094File(t, nestedMod, "go.mod", "module example.org/nested\n\ngo 1.26.0\n")
	nestedSub := filepath.Join(nestedMod, "pkg")
	if err := os.MkdirAll(nestedSub, 0755); err != nil {
		t.Fatal(err)
	}
	if p, ok := findCachedReportPath(nestedMod); ok {
		t.Fatalf("independent nested go.mod must not inherit outer go.mod cache %q", p)
	}
	if p, ok := findCachedReportPath(nestedSub); ok {
		t.Fatalf("subdir of independent nested go.mod must not inherit outer go.mod cache %q", p)
	}

	// 3. Submodule listed in go.work SHOULD inherit the go.work root cache,
	//    while an unlisted sibling module must NOT.
	ws := t.TempDir()
	writeV094File(t, ws, "go.work", "go 1.26.0\n\nuse (\n\t./submod\n)\n")
	submod := filepath.Join(ws, "submod")
	writeV094File(t, submod, "go.mod", "module example.org/submod\n\ngo 1.26.0\n")
	unlisted := filepath.Join(ws, "unlisted")
	writeV094File(t, unlisted, "go.mod", "module example.org/unlisted\n\ngo 1.26.0\n")
	if err := writeLastReportCache(ws, campaign.Report{
		Schema:   1,
		Findings: []campaign.Finding{{ID: "ws-1", Status: "input-gap", File: "submod/x.go", Line: 1, Column: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := findCachedReportPath(submod); !ok {
		t.Fatalf("expected go.work member submodule to find workspace cached report")
	}
	if p, ok := findCachedReportPath(unlisted); ok {
		t.Fatalf("unlisted sibling module must not inherit go.work cached report %q", p)
	}
}

func TestCacheSizeLimitPreservesExistingCache(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	origLimit := reportCacheMaxBytes
	reportCacheMaxBytes = 512
	t.Cleanup(func() { reportCacheMaxBytes = origLimit })

	dir := t.TempDir()
	small := campaign.Report{
		Schema:   1,
		Findings: []campaign.Finding{{ID: "small-1", Status: "input-gap", File: "a.go", Line: 1, Column: 1}},
	}
	if err := writeLastReportCache(dir, small); err != nil {
		t.Fatalf("small report should fit under limit: %v", err)
	}

	oversized := campaign.Report{
		Schema: 1,
		Findings: []campaign.Finding{{
			ID:     "big-1",
			Status: "input-gap",
			File:   "big.go",
			Line:   1,
			Column: 1,
			Detail: strings.Repeat("x", 1024),
		}},
	}
	if err := writeLastReportCache(dir, oversized); err == nil {
		t.Fatalf("expected oversized report write to fail")
	}

	// Existing small cache must still be intact and readable.
	path, ok := findCachedReportPath(dir)
	if !ok {
		t.Fatalf("expected previous cache to remain present")
	}
	data, err := readCachedReport(path)
	if err != nil {
		t.Fatalf("readCachedReport failed: %v", err)
	}
	if !strings.Contains(string(data), "small-1") {
		t.Fatalf("expected previous small-1 cache to be preserved, got: %s", string(data))
	}
}
