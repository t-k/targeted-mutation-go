package campaign

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestDogfoodV092DurationFormattingAndVerifyWitness(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/durtest\n\ngo 1.26.0\n")
	fixture(t, dir, "dur.go", `package durtest

import "time"

func IsDefaultTimeout(d time.Duration) bool {
	return d <= 0
}

func NormalizeTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		d = 30 * time.Second
	}
	return d
}

func NormalizeInt64(n int64) int64 {
	if n <= 0 {
		n = 30
	}
	return n
}

func GuardStrictNegative(d time.Duration) time.Duration {
	if d < 0 {
		d = 10 * time.Second
	}
	return d
}
`)
	fixture(t, dir, "dur_test.go", `package durtest

import (
	"testing"
	"time"
)

func TestDur(t *testing.T) {
	if !IsDefaultTimeout(0) || IsDefaultTimeout(5*time.Second) {
		t.Fatal("IsDefaultTimeout")
	}
	if NormalizeTimeout(0) != 30*time.Second || NormalizeTimeout(5*time.Second) != 5*time.Second {
		t.Fatal("NormalizeTimeout")
	}
	if NormalizeInt64(0) != 30 || NormalizeInt64(5) != 5 {
		t.Fatal("NormalizeInt64")
	}
	if GuardStrictNegative(-5*time.Second) != 10*time.Second || GuardStrictNegative(0) != 0 {
		t.Fatal("GuardStrictNegative")
	}
}
`)
	report, err := Run(context.Background(), Config{
		Dir:             dir,
		Patterns:        []string{"."},
		VerifyWitnesses: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Incomplete != 0 {
		t.Fatalf("expected complete campaign, got incomplete=%d findings=%+v", report.Incomplete, report.Findings)
	}

	var foundDirect, foundFallback, foundInt64, foundStrictNeg bool
	for _, f := range report.Findings {
		switch f.Line {
		case 6: // IsDefaultTimeout: d <= 0 -> d <= 1
			if f.Rule == "threshold" && f.Status == "input-gap" {
				foundDirect = true
				if f.Witness == nil {
					t.Fatalf("expected witness on line 6, got %+v", f)
				}
				if f.Witness.Input != "1ns" {
					t.Errorf("expected duration Witness.Input=1ns, got %q", f.Witness.Input)
				}
				if f.Witness.Call != "IsDefaultTimeout(1)" {
					t.Errorf("expected compilable Witness.Call=IsDefaultTimeout(1), got %q", f.Witness.Call)
				}
				if !f.Witness.Verified {
					t.Errorf("expected duration Witness.Verified=true, got false (detail=%q)", f.Detail)
				}
				if len(f.Interval) != 2 || f.Interval[0] != "0s" || f.Interval[1] != "4.999999999s" {
					t.Errorf("expected duration Interval=[0s 4.999999999s], got %v", f.Interval)
				}
				if f.LikelyEquivalent != nil {
					t.Errorf("direct boolean return must NOT be LikelyEquivalent, got %+v", f.LikelyEquivalent)
				}
			}
		case 10: // NormalizeTimeout: if d <= 0 { d = 30 * time.Second }
			if f.Rule == "threshold" && f.Status == "input-gap" {
				foundFallback = true
				if f.Witness == nil || f.Witness.Input != "1ns" {
					t.Errorf("expected 1ns witness on line 10, got %+v", f.Witness)
				}
				if f.LikelyEquivalent == nil {
					t.Fatalf("expected LikelyEquivalent on duration default fallback, got nil: %+v", f)
				}
				if !strings.Contains(f.LikelyEquivalent.Reason, "1ns") || !strings.Contains(f.LikelyEquivalent.IgnoreHint, "@") {
					t.Errorf("unexpected LikelyEquivalent on line 10: %+v", f.LikelyEquivalent)
				}
			}
		case 17: // NormalizeInt64: if n <= 0 { n = 30 }
			if f.Rule == "threshold" && f.Status == "input-gap" {
				foundInt64 = true
				if f.Witness == nil || f.Witness.Input != "1" {
					t.Errorf("expected plain integer witness=1 on line 17, got %+v", f.Witness)
				}
				if f.LikelyEquivalent != nil {
					t.Errorf("plain int64 fallback must NOT be LikelyEquivalent, got %+v", f.LikelyEquivalent)
				}
			}
		case 24: // GuardStrictNegative: if d < 0 { d = 10 * time.Second }
			if f.Rule == "threshold" && f.Status == "input-gap" {
				foundStrictNeg = true
				if f.Witness == nil || f.Witness.Input != "-1ns" {
					t.Errorf("expected -1ns witness on line 24, got %+v", f.Witness)
				}
				if f.LikelyEquivalent == nil {
					t.Fatalf("expected LikelyEquivalent on strict-negative duration fallback, got nil: %+v", f)
				}
			}
		}
	}
	if !foundDirect || !foundFallback || !foundInt64 || !foundStrictNeg {
		t.Fatalf("missing expected findings: direct=%t fallback=%t int64=%t strictNeg=%t findings=%+v",
			foundDirect, foundFallback, foundInt64, foundStrictNeg, report.Findings)
	}
}

func TestDogfoodV092HTTPStatus1xxEndToEnd(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/httptestgap\n\ngo 1.26.0\n")
	fixture(t, dir, "client.go", `package httptestgap

import "net/http"

type FakeResponse struct {
	StatusCode int
}

func CheckHTTP(resp *http.Response) bool {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	return true
}

func CheckFake(resp *FakeResponse) bool {
	if resp.StatusCode < 200 {
		return false
	}
	return true
}
`)
	fixture(t, dir, "client_test.go", `package httptestgap

import (
	"net/http"
	"testing"
)

func TestCheck(t *testing.T) {
	if !CheckHTTP(&http.Response{StatusCode: http.StatusOK}) {
		t.Fatal("200")
	}
	if CheckHTTP(&http.Response{StatusCode: http.StatusInternalServerError}) {
		t.Fatal("500")
	}
	if !CheckFake(&FakeResponse{StatusCode: 200}) {
		t.Fatal("fake 200")
	}
}
`)
	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
	})
	if err != nil {
		t.Fatal(err)
	}
	var foundHTTP199, foundHTTP300, foundFake199 bool
	for _, f := range report.Findings {
		if f.Line == 10 && f.Witness != nil && f.Witness.Input == "199" {
			foundHTTP199 = true
			if f.LikelyEquivalent == nil {
				t.Fatalf("expected LikelyEquivalent on http.Response.StatusCode=199, got nil: %+v", f)
			}
			if !strings.Contains(f.LikelyEquivalent.Reason, "1xx") ||
				!strings.Contains(f.LikelyEquivalent.Counterexample, "RoundTripper") ||
				!strings.Contains(f.LikelyEquivalent.IgnoreHint, "@") {
				t.Errorf("unexpected LikelyEquivalent on http 199: %+v", f.LikelyEquivalent)
			}
		}
		if f.Line == 10 && f.Witness != nil && f.Witness.Input != "199" {
			foundHTTP300 = true
			if f.LikelyEquivalent != nil {
				t.Errorf("non-1xx StatusCode=%s must NOT be LikelyEquivalent, got %+v", f.Witness.Input, f.LikelyEquivalent)
			}
		}
		if f.Line == 17 && f.Witness != nil && f.Witness.Input == "199" {
			foundFake199 = true
			if f.LikelyEquivalent != nil {
				t.Errorf("custom struct StatusCode=199 must NOT be LikelyEquivalent, got %+v", f.LikelyEquivalent)
			}
		}
	}
	if !foundHTTP199 || !foundHTTP300 || !foundFake199 {
		t.Fatalf("missing expected findings: http199=%t http300=%t fake199=%t findings=%+v",
			foundHTTP199, foundHTTP300, foundFake199, report.Findings)
	}
}

func TestDogfoodV092LikelyEquivalentPICT(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "verification", "pict", "dogfood-v0.9.2.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("unexpected PICT table: %q", string(raw))
	}
	for _, line := range lines[1:] {
		cols := strings.Split(strings.TrimSpace(line), "\t")
		if len(cols) != 4 {
			t.Fatalf("invalid PICT row %q", line)
		}
		opType, cmpKind, bodyKind, mutKind := cols[0], cols[1], cols[2], cols[3]
		t.Run(strings.Join(cols, "/"), func(t *testing.T) {
			var condExpr string
			switch cmpKind {
			case "le-zero":
				condExpr = "x <= 0"
			case "lt-zero":
				condExpr = "x < 0"
			case "lt-200":
				condExpr = "r.StatusCode < 200"
			case "ge-200":
				condExpr = "r.StatusCode >= 200"
			case "lt-300":
				condExpr = "r.StatusCode < 300"
			}
			var bodyStmt string
			switch bodyKind {
			case "default-fallback":
				bodyStmt = "x = 30"
			case "zero-clamp":
				bodyStmt = "x = 0"
			case "other":
				bodyStmt = "return 1"
			}
			src := "package p\nfunc f(x int) int {\n\tif " + condExpr + " {\n\t\t" + bodyStmt + "\n\t}\n\treturn x\n}\n"
			// Column of operator in "\tif <condExpr> {"
			opCol := strings.Index("\tif "+condExpr+" {", "<") + 1
			if opCol == 0 {
				opCol = strings.Index("\tif "+condExpr+" {", ">") + 1
			}
			site := &target.Site{
				File:           "/tmp/p.go",
				Line:           3,
				Column:         opCol,
				Duration:       opType == "time-duration",
				HTTPStatusCode: opType == "http-response-status",
			}
			var rule, mut, witnessInput string
			switch mutKind {
			case "shift-1ns":
				rule = "threshold"
				if opType == "time-duration" {
					if cmpKind == "lt-zero" {
						mut, witnessInput = "x < -1", "-1ns"
					} else {
						mut, witnessInput = "x <= 1", "1ns"
					}
				} else {
					mut, witnessInput = "x <= 1", "1"
				}
			case "strict-loose":
				rule = "boundary"
				if cmpKind == "lt-zero" {
					mut = "x <= 0"
				} else {
					mut = "x < 0"
				}
				if opType == "time-duration" {
					witnessInput = "0s"
				} else {
					witnessInput = "0"
				}
			case "shift-199":
				rule = "threshold"
				mut, witnessInput = "r.StatusCode < 199", "199"
			case "shift-101":
				rule = "threshold"
				mut, witnessInput = "r.StatusCode < 101", "101"
			case "shift-200":
				rule = "boundary"
				mut, witnessInput = "r.StatusCode <= 200", "200"
			}
			finding := Finding{
				Status:     "input-gap",
				File:       "p.go",
				Line:       3,
				Column:     opCol,
				Expression: condExpr,
				Rule:       rule,
				Mutation:   mut,
				Witness:    &Witness{Input: witnessInput, Operand: "x"},
			}
			pkgs := []target.Package{{
				Files: []*target.File{{
					Path:  "/tmp/p.go",
					Data:  []byte(src),
					Sites: []*target.Site{site},
				}},
			}}
			findings := []Finding{finding}
			annotateLikelyEquivalent(pkgs, func(string) string { return "p.go" }, findings)

			wantDurationLE := opType == "time-duration" && bodyKind == "default-fallback" && mutKind == "shift-1ns"
			wantHTTPLE := opType == "http-response-status" && mutKind == "shift-199"
			wantZeroClampLE := bodyKind == "zero-clamp" && mutKind == "strict-loose"
			wantLE := wantDurationLE || wantHTTPLE || wantZeroClampLE
			gotLE := findings[0].LikelyEquivalent != nil
			if gotLE != wantLE {
				t.Fatalf("LikelyEquivalent=%t, want %t (finding=%+v)", gotLE, wantLE, findings[0])
			}
		})
	}
}

func TestDogfoodV092TimeoutRecheckNoneNoSourceFallback(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/norecheck\n\ngo 1.26.0\n")
	fixture(t, dir, "work.go", `package norecheck

func Loop(x int) int {
	return x + 1
}
`)
	fixture(t, dir, "work_test.go", `package norecheck

import (
	"os"
	"testing"
	"time"
)

func TestLoop(t *testing.T) {
	if os.Getenv("TMT_GO_MUTATION") != "" {
		time.Sleep(5 * time.Second)
	}
	if Loop(1) != 2 {
		t.Fatal("unexpected")
	}
}
`)
	// Full mode uses schemata probe for `x + 1`; with TimeoutRecheck="none",
	// a probe timeout must return timeout directly without falling back to runSource.
	report, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		Full:                    true,
		ExcludeRules:            []string{"return-zero", "integer-step", "empty-block"},
		Jobs:                    1,
		Timeout:                 600 * time.Millisecond,
		TimeoutExplicit:         true,
		TimeoutRecheck:          "none",
		BaselineTimeout:         10 * time.Second,
		BaselineTimeoutExplicit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.SourceRuns != 0 {
		t.Fatalf("expected SourceRuns=0 with TimeoutRecheck=none (no source fallback), got %d (report=%+v)", report.SourceRuns, report)
	}
	if report.Replays == 0 || report.Incomplete == 0 {
		t.Fatalf("expected probe replays to remain timeout/incomplete with TimeoutRecheck=none, got %+v", report)
	}
	for _, f := range report.Findings {
		if f.Rule == "source-operator" && (f.Status != "timeout" || f.Evidence != "replayed") {
			t.Fatalf("expected replayed timeout without source fallback, got %+v", f)
		}
	}
	// Ensure net/http import stays referenced in test helpers if needed.
	_ = http.StatusOK
}
