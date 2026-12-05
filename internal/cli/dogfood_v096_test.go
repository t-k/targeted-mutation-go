package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
	"github.com/t-k/targeted-mutation-go/internal/reporting"
)

func TestDogfoodV096WeakenedSummaryFormats(t *testing.T) {
	// 1. Skipped incompatible previous tests in text, JSON, JSONL, Markdown, SARIF.
	skippedRep := campaign.Report{
		Schema:     1,
		Evaluation: "evaluated",
		Sites:      1,
		Builds:     1,
		Killed:     2,
		WeakenedChecks: &campaign.WeakenedChecksSummary{
			SkippedReason: "incompatible_previous_tests",
		},
		Findings: []campaign.Finding{
			{
				ID:         "f1",
				Status:     "input-gap",
				File:       "app.go",
				Line:       10,
				Column:     9,
				Rule:       "boundary",
				Expression: "x >= 100",
				Mutation:   "x > 100",
				LikelyEquivalent: &campaign.LikelyEquivalent{
					Reason:     "guard",
					IgnoreHint: "// tmt:ignore[boundary@9:x > 100] guard",
				},
			},
		},
	}
	skippedRep.Reconcile()

	var textBuf bytes.Buffer
	if err := writeText(&textBuf, skippedRep, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(textBuf.String(), "1 survived (1 likely-equivalent),") {
		t.Fatalf("expected 1 survived (1 likely-equivalent) without 0 weakened-test, got:\n%s", textBuf.String())
	}
	if !strings.Contains(textBuf.String(), "; weakened-test checks: skipped (incompatible previous tests)") {
		t.Fatalf("expected skipped weakened-test checks in text summary, got:\n%s", textBuf.String())
	}

	// Plain survived with 0 weakened-test and 0 likely-equivalent must NOT print "survived ()".
	var plainTextBuf bytes.Buffer
	plainRep := campaign.Report{Schema: 1, Evaluation: "evaluated", Sites: 1, Builds: 1, Killed: 1}
	plainRep.Reconcile()
	if err := writeText(&plainTextBuf, plainRep, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plainTextBuf.String(), ", 0 survived, ") {
		t.Fatalf("expected plain ', 0 survived, ' without empty parens, got:\n%s", plainTextBuf.String())
	}

	var mdBuf bytes.Buffer
	if err := reporting.WriteMarkdown(&mdBuf, skippedRep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mdBuf.String(), "; weakened-test checks: skipped (incompatible previous tests)") {
		t.Fatalf("expected skipped weakened-test checks in markdown summary, got:\n%s", mdBuf.String())
	}

	var jsonlBuf bytes.Buffer
	if err := reporting.WriteJSONL(&jsonlBuf, skippedRep, findingID); err != nil {
		t.Fatal(err)
	}
	firstLine := strings.Split(strings.TrimSpace(jsonlBuf.String()), "\n")[0]
	var jsonlHeader struct {
		Report campaign.Report `json:"report"`
	}
	if err := json.Unmarshal([]byte(firstLine), &jsonlHeader); err != nil {
		t.Fatal(err)
	}
	if jsonlHeader.Report.WeakenedChecks == nil || jsonlHeader.Report.WeakenedChecks.SkippedReason != "incompatible_previous_tests" {
		t.Fatalf("expected skipped_reason in JSONL summary, got %+v", jsonlHeader.Report.WeakenedChecks)
	}

	// 2. Evaluated weakened-test checks with weakened + incomplete + pending_comparison + unevaluated + likely-equivalent.
	evalRep := campaign.Report{
		Schema:      1,
		Evaluation:  "incomplete",
		Sites:       1,
		Builds:      1,
		Killed:      1,
		Incomplete:  3,
		Interrupted: true,
		Unevaluated: 1,
		WeakenedChecks: &campaign.WeakenedChecksSummary{
			Evaluated:         4,
			Weakened:          1,
			Incomplete:        1,
			PendingComparison: 1,
			Unevaluated:       1,
		},
		Findings: []campaign.Finding{
			{
				ID:         "w1",
				Status:     "weakened-test",
				Evidence:   "previous-tests",
				File:       "app.go",
				Line:       4,
				Column:     9,
				Rule:       "boundary",
				Expression: "a >= 10",
				Mutation:   "a > 10",
			},
			{
				ID:         "le1",
				Status:     "input-gap",
				File:       "app.go",
				Line:       10,
				Column:     9,
				Rule:       "boundary",
				Expression: "x >= 100",
				Mutation:   "x > 100",
				LikelyEquivalent: &campaign.LikelyEquivalent{
					Reason:     "guard",
					IgnoreHint: "// tmt:ignore[boundary@9:x > 100] guard",
				},
			},
		},
	}
	evalRep.Reconcile()
	if evalRep.WeakenedTests != 1 {
		t.Fatalf("expected WeakenedTests == 1 after Reconcile, got %d", evalRep.WeakenedTests)
	}

	textBuf.Reset()
	if err := writeText(&textBuf, evalRep, false); err != nil {
		t.Fatal(err)
	}
	gotText := textBuf.String()
	if !strings.Contains(gotText, "2 survived (1 weakened-test, 1 likely-equivalent)") {
		t.Fatalf("expected combined survived breakdown in text, got:\n%s", gotText)
	}
	if !strings.Contains(gotText, "; weakened-test checks: 4 evaluated (1 weakened, 1 incomplete, 1 pending comparison, 1 unevaluated)") {
		t.Fatalf("expected full weakened-test checks breakdown in text, got:\n%s", gotText)
	}

	mdBuf.Reset()
	if err := reporting.WriteMarkdown(&mdBuf, evalRep); err != nil {
		t.Fatal(err)
	}
	gotMD := mdBuf.String()
	if !strings.Contains(gotMD, "2 gaps (0 suppressed, 1 weakened-test, 1 likely-equivalent)") {
		t.Fatalf("expected weakened-test in markdown summary, got:\n%s", gotMD)
	}
	if !strings.Contains(gotMD, "; weakened-test checks: 4 evaluated (1 weakened, 1 incomplete, 1 pending comparison, 1 unevaluated)") {
		t.Fatalf("expected weakened-test checks in markdown summary, got:\n%s", gotMD)
	}

	var sarifBuf bytes.Buffer
	if err := reporting.WriteSARIF(&sarifBuf, evalRep, findingID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sarifBuf.String(), `"weakened_checks":`) || !strings.Contains(sarifBuf.String(), `"pending_comparison":1`) {
		t.Fatalf("expected weakened_checks in SARIF report properties, got:\n%s", sarifBuf.String())
	}
}

func TestDogfoodV096PICTWeakenedSummaryMatrix(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "verification", "pict", "weakened-summary.tsv"))
	if err != nil {
		t.Fatalf("read weakened-summary.tsv: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n")), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected PICT rows, got %d lines", len(lines))
	}
	header := strings.Split(lines[0], "\t")
	wantHeader := []string{"SourceScope", "WeakenedFlag", "TestChangeKind", "UnchangedTrialState", "ReportFormat"}
	if strings.Join(header, ",") != strings.Join(wantHeader, ",") {
		t.Fatalf("unexpected PICT header %v, want %v", header, wantHeader)
	}

	for idx, line := range lines[1:] {
		cols := strings.Split(line, "\t")
		if len(cols) != 5 {
			t.Fatalf("row %d: expected 5 cols, got %v", idx+1, cols)
		}
		scopeKind, weakFlag, changeKind, trialState, format := cols[0], cols[1], cols[2], cols[3], cols[4]
		t.Run(strings.Join(cols, "/"), func(t *testing.T) {
			hasScopedDiff := scopeKind == "diff_and_unchanged"
			noWeak := weakFlag == "no_weakened_tests"
			interrupted := changeKind == "interrupted_mid_dispatch" || changeKind == "interrupted_partial_compare"

			rep := campaign.Report{
				Schema:     1,
				Evaluation: "evaluated",
			}
			if hasScopedDiff {
				rep.Sites = 1
				rep.Builds = 1
				rep.Killed = 1
			} else if !interrupted && noWeak {
				rep.Evaluation = "no-sites"
			}

			if noWeak {
				if interrupted {
					rep.Interrupted = true
					rep.Evaluation = "incomplete"
					rep.Unevaluated = 1
					rep.Incomplete = 1
				}
			} else if changeKind == "incompatible_old_tests" {
				rep.WeakenedChecks = &campaign.WeakenedChecksSummary{
					SkippedReason: "incompatible_previous_tests",
				}
				if !hasScopedDiff {
					rep.Evaluation = "no-sites"
				}
			} else {
				wc := &campaign.WeakenedChecksSummary{
					Evaluated: 2,
				}
				if trialState == "current_incomplete" {
					wc.Evaluated++
					wc.Incomplete++
					rep.Incomplete++
					rep.Findings = append(rep.Findings, campaign.Finding{
						ID:     "unch-cur-inc",
						Status: "timeout",
						File:   "app.go",
						Line:   3,
						Column: 9,
						Rule:   "boundary",
						Detail: "timed out",
					})
				} else if trialState == "previous_incomplete" {
					wc.Evaluated++
					wc.Incomplete++
					rep.Incomplete++
					rep.Findings = append(rep.Findings, campaign.Finding{
						ID:       "unch-prev-inc",
						Status:   "not-evaluated",
						Evidence: "previous-tests",
						File:     "app.go",
						Line:     3,
						Column:   9,
						Rule:     "boundary",
						Detail:   "previous test comparison timeout: timed out",
					})
				}

				switch changeKind {
				case "compatible_weakened":
					wc.Weakened = 1
					rep.Findings = append(rep.Findings, campaign.Finding{
						ID:         "unch-weak",
						Status:     "weakened-test",
						Evidence:   "previous-tests",
						File:       "app.go",
						Line:       2,
						Column:     9,
						Rule:       "boundary",
						Expression: "a >= 10",
						Mutation:   "a > 10",
					})
				case "compatible_intact":
				case "broken_old_tests":
					wc.Incomplete++
					rep.Incomplete++
					rep.Findings = append(rep.Findings, campaign.Finding{
						ID:       "unch-broken-base",
						Status:   "not-evaluated",
						Evidence: "previous-tests",
						File:     "app_test.go",
						Line:     1,
						Column:   1,
						Rule:     "weakened-test",
						Detail:   "previous tests did not pass on the current source (failed)",
					})
				case "interrupted_mid_dispatch":
					rep.Interrupted = true
					rep.Evaluation = "incomplete"
					wc.PendingComparison = 1
					wc.Unevaluated = 1
					rep.Unevaluated = 1
					rep.Incomplete += 2
					rep.Findings = append(rep.Findings, campaign.Finding{
						ID:       "unch-pending",
						Status:   "not-evaluated",
						Evidence: "interrupted",
						File:     "app.go",
						Line:     2,
						Column:   9,
						Rule:     "boundary",
						Detail:   "interrupted before weakened-test comparison",
					})
				case "interrupted_partial_compare":
					rep.Interrupted = true
					rep.Evaluation = "incomplete"
					wc.PendingComparison = 1
					rep.Incomplete++
					rep.Findings = append(rep.Findings, campaign.Finding{
						ID:       "unch-part-pending",
						Status:   "not-evaluated",
						Evidence: "interrupted",
						File:     "app.go",
						Line:     5,
						Column:   9,
						Rule:     "boundary",
						Detail:   "interrupted before weakened-test comparison",
					})
				}
				rep.WeakenedChecks = wc
			}

			rep.Reconcile()

			// Check exit code soundness.
			gotExit := exitCodeForReport(rep, false, false)
			var wantExit int
			switch {
			case rep.Incomplete > 0:
				wantExit = 3
			case rep.WeakenedTests > 0:
				wantExit = 2
			default:
				wantExit = 0
			}
			if gotExit != wantExit {
				t.Fatalf("exitCodeForReport = %d, want %d (rep=%+v)", gotExit, wantExit, rep)
			}

			// Render in requested format and verify weakened_checks visibility.
			var out bytes.Buffer
			switch format {
			case "text":
				if err := writeText(&out, rep, false); err != nil {
					t.Fatal(err)
				}
				if !noWeak {
					if changeKind == "incompatible_old_tests" {
						if !strings.Contains(out.String(), "weakened-test checks: skipped (incompatible previous tests)") {
							t.Fatalf("missing skipped text summary:\n%s", out.String())
						}
					} else if !strings.Contains(out.String(), "weakened-test checks:") {
						t.Fatalf("missing weakened-test checks text summary:\n%s", out.String())
					}
				} else if strings.Contains(out.String(), "weakened-test checks:") {
					t.Fatalf("unexpected weakened-test checks summary with --no-weakened-tests:\n%s", out.String())
				}
			case "json":
				if err := writeStructuredReport(&out, "json", rep); err != nil {
					t.Fatal(err)
				}
				var decoded campaign.Report
				if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
					t.Fatal(err)
				}
				if noWeak {
					if decoded.WeakenedChecks != nil {
						t.Fatalf("expected nil weakened_checks in JSON when disabled, got %+v", decoded.WeakenedChecks)
					}
				} else if decoded.WeakenedChecks == nil {
					t.Fatalf("expected non-nil weakened_checks in JSON")
				}
			case "jsonl":
				if err := writeStructuredReport(&out, "jsonl", rep); err != nil {
					t.Fatal(err)
				}
				first := strings.Split(strings.TrimSpace(out.String()), "\n")[0]
				var hdr struct {
					Report campaign.Report `json:"report"`
				}
				if err := json.Unmarshal([]byte(first), &hdr); err != nil {
					t.Fatal(err)
				}
				if !noWeak && hdr.Report.WeakenedChecks == nil {
					t.Fatalf("expected weakened_checks in JSONL summary")
				}
			case "markdown":
				if err := reporting.WriteMarkdown(&out, rep); err != nil {
					t.Fatal(err)
				}
				if !noWeak && !strings.Contains(out.String(), "weakened-test checks:") {
					t.Fatalf("expected weakened-test checks in Markdown summary:\n%s", out.String())
				}
			case "sarif":
				if err := reporting.WriteSARIF(&out, rep, findingID); err != nil {
					t.Fatal(err)
				}
				if !noWeak && !strings.Contains(out.String(), `"weakened_checks":`) {
					t.Fatalf("expected weakened_checks in SARIF properties:\n%s", out.String())
				}
			}
		})
	}
}

func initGitRepoV096(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"config", "commit.gpgsign", "false"},
		{"add", "."},
		{"commit", "-qm", "base"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func TestDogfoodV096NoWeakenedTestsAndQuietConfigAndCLI(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	initGitRepoV096(t, dir, map[string]string{
		"go.mod": "module example.org/noweak\n\ngo 1.26.0\n",
		"rules.go": `package noweak

func Untouched(a int) bool {
	return a >= 10
}
`,
		"rules_test.go": `package noweak

import "testing"

func TestUntouched(t *testing.T) {
	if Untouched(9) {
		t.Fatal("9")
	}
	if !Untouched(10) {
		t.Fatal("10")
	}
}
`,
	})
	// Weaken test on Untouched without touching rules.go.
	if err := os.WriteFile(filepath.Join(dir, "rules_test.go"), []byte(`package noweak

import "testing"

func TestUntouched(t *testing.T) {
	if Untouched(5) {
		t.Fatal("5")
	}
	if !Untouched(15) {
		t.Fatal("15")
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. --list --since HEAD --no-weakened-tests suppresses WeakenedCheck preview.
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{
		"analyze", "--dir", dir, "--since", "HEAD", "--no-weakened-tests", "--list", "--format", "json", ".",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("list --no-weakened-tests failed (%d): %s", code, errOut.String())
	}
	var listRep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &listRep); err != nil {
		t.Fatal(err)
	}
	if listRep.WeakenedCheck != nil {
		t.Fatalf("expected nil WeakenedCheck with --no-weakened-tests, got %+v", listRep.WeakenedCheck)
	}

	// 2. --since HEAD --no-weakened-tests evaluates changed lines only (0 sites -> exit 0, no weakened-test).
	out.Reset()
	errOut.Reset()
	ckptPath := filepath.Join(t.TempDir(), "ckpt.jsonl")
	code = Execute(context.Background(), []string{
		"analyze", "--dir", dir, "--since", "HEAD", "--no-weakened-tests", "--checkpoint", ckptPath, "--format", "json", ".",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("analyze --no-weakened-tests failed (%d): stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if strings.Contains(errOut.String(), "exceeded --kill-grace") {
		t.Fatalf("unexpected kill-grace warning when KillGraceExpired == 0: %s", errOut.String())
	}
	var runRep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &runRep); err != nil {
		t.Fatal(err)
	}
	if runRep.Evaluation != "no-sites" || len(runRep.Findings) != 0 {
		t.Fatalf("expected no-sites and 0 findings with --no-weakened-tests, got %+v", runRep)
	}

	// 3. Re-running with same --checkpoint WITHOUT --no-weakened-tests must detect fingerprint mismatch naming no_weakened_tests.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{
		"analyze", "--dir", dir, "--since", "HEAD", "--checkpoint", ckptPath, "--format", "json", ".",
	}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "no_weakened_tests") {
		t.Fatalf("expected checkpoint mismatch naming no_weakened_tests, got code=%d stderr=%s", code, errOut.String())
	}

	// 4. .tmt.toml supports no_weakened_tests = true and quiet = true, and works even without --since.
	cfgFile := filepath.Join(dir, ".tmt.toml")
	if err := os.WriteFile(cfgFile, []byte("[analyze]\nno_weakened_tests = true\nquiet = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{
		"analyze", "--dir", dir, "--since", "HEAD", "--format", "json", ".",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("analyze with .tmt.toml no_weakened_tests=true failed (%d): %s", code, errOut.String())
	}
	if errOut.String() != "" {
		t.Fatalf("expected empty stderr with quiet = true, got %q", errOut.String())
	}
}

func TestDogfoodV096WriteBaselineWithSinceUnchangedEntries(t *testing.T) {
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	initGitRepoV096(t, dir, map[string]string{
		"go.mod": "module example.org/wb\n\ngo 1.26.0\n",
		"rules.go": `package wb

func LiveGap(a int) bool { return a >= 10 }
func FixedGap(b int) bool { return b >= 20 }
func Changed(c int) bool { return c >= 30 }
`,
		"rules_test.go": `package wb

import "testing"

func TestWB(t *testing.T) {
	if LiveGap(5) || !LiveGap(15) {
		t.Fatal("live")
	}
	if FixedGap(15) || !FixedGap(25) {
		t.Fatal("fixed")
	}
	if Changed(29) || !Changed(30) {
		t.Fatal("changed")
	}
}
`,
	})
	basePath := filepath.Join(dir, ".tmt-baseline.json")

	// Initial full baseline write records boundary gaps for both LiveGap (line 3) and FixedGap (line 4).
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{
		"analyze", "--dir", dir, "--comparison", "boundary", "--write-baseline", basePath, "--quiet", ".",
	}, &out, &errOut)
	if code != 2 {
		t.Fatalf("initial --write-baseline expected exit 2 for 2 unsuppressed gaps, got %d: stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	rawInitial, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawInitial), "a > 10") || !strings.Contains(string(rawInitial), "b > 20") {
		t.Fatalf("expected initial baseline to contain both a > 10 and b > 20, got:\n%s", rawInitial)
	}

	// Now strengthen test for FixedGap (so FixedGap is killed on current tests!), keep LiveGap surviving (unchanged),
	// and add a new function Added so old tests still pass against current rules.go while --since HEAD has a scoped site too.
	if err := os.WriteFile(filepath.Join(dir, "rules.go"), []byte(`package wb

func LiveGap(a int) bool { return a >= 10 }
func FixedGap(b int) bool { return b >= 20 }
func Changed(c int) bool { return c >= 30 }
func Added(d int) bool { return d >= 31 }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rules_test.go"), []byte(`package wb

import "testing"

func TestWB(t *testing.T) {
	if LiveGap(5) || !LiveGap(15) {
		t.Fatal("live")
	}
	if FixedGap(19) || !FixedGap(20) {
		t.Fatal("fixed")
	}
	if Changed(29) || !Changed(30) {
		t.Fatal("changed")
	}
	if Added(30) || !Added(31) {
		t.Fatal("added")
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{
		"analyze", "--dir", dir, "--since", "HEAD", "--comparison", "boundary", "--write-baseline", basePath, "--quiet", ".",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("--since --write-baseline failed (%d): stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	rawUpdated, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}
	// LiveGap (a > 10) must be preserved, while FixedGap (b > 20, now killed) must be pruned!
	if !strings.Contains(string(rawUpdated), "a > 10") {
		t.Fatalf("expected still-surviving unchanged LiveGap (a > 10) to be preserved in baseline, got:\n%s", rawUpdated)
	}
	if strings.Contains(string(rawUpdated), "b > 20") {
		t.Fatalf("expected newly-killed unchanged FixedGap (b > 20) to be pruned from baseline, got:\n%s", rawUpdated)
	}
}
