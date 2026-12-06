package campaign

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestDogfoodV092DurationFormattingAndVerifyWitness(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/durtest\n\ngo 1.26.0\n")
	fixture(t, dir, "dur.go", `package durtest

import "time"

type Delay = time.Duration
type CustomDur time.Duration

const (
	zeroTimeout    time.Duration = 0
	defaultTimeout               = 30 * time.Second
)

func IsDefaultTimeout(d time.Duration) bool {
	return d <= 0
}

func NormalizeTimeout(d time.Duration) time.Duration {
	if d <= zeroTimeout {
		d = defaultTimeout
	}
	return d
}

func NormalizeAlias(d Delay) Delay {
	if d <= 0 {
		d = 30 * time.Second
	}
	return d
}

func NormalizeCustom(d CustomDur) CustomDur {
	if d <= 0 {
		d = 30
	}
	return d
}

func AbsDuration(d time.Duration) time.Duration {
	if d <= 0 {
		d = -d
	}
	return d
}

func OffsetDuration(d time.Duration) time.Duration {
	if d <= 0 {
		d = d + time.Second
	}
	return d
}

func ComputeDuration(d time.Duration) time.Duration {
	if d <= 0 {
		d = helperDur(d)
	}
	return d
}

func helperDur(d time.Duration) time.Duration { return d + time.Second }

func ZeroExprDuration(d time.Duration) time.Duration {
	if d <= 0 {
		d = 0 * time.Second
	}
	return d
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
	if NormalizeAlias(0) != 30*time.Second || NormalizeAlias(5*time.Second) != 5*time.Second {
		t.Fatal("NormalizeAlias")
	}
	if NormalizeCustom(0) != 30 || NormalizeCustom(5) != 5 {
		t.Fatal("NormalizeCustom")
	}
	if AbsDuration(-5*time.Second) != 5*time.Second || AbsDuration(5*time.Second) != 5*time.Second || AbsDuration(0) != 0 {
		t.Fatal("AbsDuration")
	}
	if OffsetDuration(0) != time.Second || OffsetDuration(5*time.Second) != 5*time.Second {
		t.Fatal("OffsetDuration")
	}
	if ComputeDuration(0) != time.Second || ComputeDuration(5*time.Second) != 5*time.Second {
		t.Fatal("ComputeDuration")
	}
	if ZeroExprDuration(0) != 0 || ZeroExprDuration(5*time.Second) != 5*time.Second {
		t.Fatal("ZeroExprDuration")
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

	seen := make(map[int]bool)
	for _, f := range report.Findings {
		if f.Rule != "threshold" || f.Status != "input-gap" {
			continue
		}
		seen[f.Line] = true
		switch f.Line {
		case 14: // IsDefaultTimeout: d <= 0 -> d <= 1
			if f.Witness == nil || f.Witness.Input != "1" || f.Witness.DisplayInput != "1ns" || f.Witness.Call != "IsDefaultTimeout(1)" || !f.Witness.Verified {
				t.Errorf("line 14 unexpected witness: %+v (detail=%q)", f.Witness, f.Detail)
			}
			if len(f.Interval) != 2 || f.Interval[0] != "0" || f.Interval[1] != "4999999999" {
				t.Errorf("line 14 unexpected base-10 interval: %v", f.Interval)
			}
			if len(f.DisplayInterval) != 2 || f.DisplayInterval[0] != "0s" || f.DisplayInterval[1] != "4.999999999s" {
				t.Errorf("line 14 unexpected display interval: %v", f.DisplayInterval)
			}
			if f.LikelyEquivalent != nil {
				t.Errorf("line 14 direct boolean return must NOT be LikelyEquivalent: %+v", f.LikelyEquivalent)
			}
		case 18, 25: // NormalizeTimeout (named zero & positive const) & NormalizeAlias (type alias)
			if f.Witness == nil || f.Witness.Input != "1" || f.Witness.DisplayInput != "1ns" {
				t.Errorf("line %d expected input=1 display=1ns witness, got %+v", f.Line, f.Witness)
			}
			if f.LikelyEquivalent == nil || !strings.Contains(f.LikelyEquivalent.IgnoreHint, "@") {
				t.Errorf("line %d expected LikelyEquivalent, got %+v", f.Line, f.LikelyEquivalent)
			}
		case 32: // NormalizeCustom (defined type CustomDur, NOT time.Duration)
			if f.Witness == nil || f.Witness.Input != "1" || f.Witness.DisplayInput != "" {
				t.Errorf("line 32 expected plain integer witness=1 without DisplayInput, got %+v", f.Witness)
			}
			if f.LikelyEquivalent != nil {
				t.Errorf("line 32 defined CustomDur must NOT be LikelyEquivalent: %+v", f.LikelyEquivalent)
			}
		case 39, 46, 53, 62: // AbsDuration (-d), OffsetDuration (d+1s), ComputeDuration (call), ZeroExprDuration (0*s)
			if f.Witness == nil || f.Witness.Input != "1" || f.Witness.DisplayInput != "1ns" {
				t.Errorf("line %d expected input=1 display=1ns witness, got %+v", f.Line, f.Witness)
			}
			if f.LikelyEquivalent != nil {
				t.Errorf("line %d non-constant or zero RHS must NOT be LikelyEquivalent: %+v", f.Line, f.LikelyEquivalent)
			}
		case 69: // GuardStrictNegative: if d < 0 { d = 10 * time.Second }
			if f.Witness == nil || f.Witness.Input != "-1" || f.Witness.DisplayInput != "-1ns" {
				t.Errorf("line 69 expected input=-1 display=-1ns witness, got %+v", f.Witness)
			}
			if f.LikelyEquivalent == nil {
				t.Errorf("line 69 expected LikelyEquivalent, got nil")
			}
		}
	}
	for _, wantLine := range []int{14, 18, 25, 32, 39, 46, 53, 62, 69} {
		if !seen[wantLine] {
			t.Fatalf("missing threshold input-gap on line %d; findings=%+v", wantLine, report.Findings)
		}
	}
}

func TestDogfoodV092HTTPStatus1xxEndToEnd(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/httptestgap\n\ngo 1.26.0\n")
	fixture(t, dir, "client.go", `package httptestgap

import "net/http"

type FakeResponse struct {
	StatusCode int
}

func Fetch(client *http.Client, url string) bool {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	return true
}

func CheckParam(resp *http.Response) bool {
	if resp.StatusCode <= 103 {
		return false
	}
	return true
}

func FetchMutatedStatus(client *http.Client, url string, override int) bool {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if override != 0 {
		resp.StatusCode = override
	}
	if resp.StatusCode < 200 {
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
	"net/http/httptest"
	"testing"
)

func TestCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/err" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if !Fetch(srv.Client(), srv.URL+"/ok") {
		t.Fatal("ok")
	}
	if Fetch(srv.Client(), srv.URL+"/err") {
		t.Fatal("err")
	}
	if !CheckParam(&http.Response{StatusCode: http.StatusOK}) {
		t.Fatal("param 200")
	}
	// Trigger an observed 103 via ResponseRecorder without asserting its return value (assertion-gap).
	rec := httptest.NewRecorder()
	rec.WriteHeader(http.StatusEarlyHints)
	_ = CheckParam(rec.Result())

	if !FetchMutatedStatus(srv.Client(), srv.URL+"/ok", 200) {
		t.Fatal("mutated 200")
	}
	if !CheckFake(&FakeResponse{StatusCode: 200}) {
		t.Fatal("fake 200")
	}
}
`)
	report, err := Run(context.Background(), Config{
		Dir:               dir,
		Patterns:          []string{"."},
		SuggestAssertions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var foundClient199, foundClient300, foundParamAssertionGap, foundMutated199, foundFake199 bool
	for _, f := range report.Findings {
		switch f.Line {
		case 19: // Fetch: client.Do(req) response
			if f.Witness != nil && f.Witness.Input == "199" && f.Status == "input-gap" {
				foundClient199 = true
				if f.LikelyEquivalent == nil {
					t.Fatalf("expected LikelyEquivalent on http.Client.Do StatusCode=199, got nil: %+v", f)
				}
				if !strings.Contains(f.LikelyEquivalent.Reason, "http.Transport") ||
					!strings.Contains(f.LikelyEquivalent.Counterexample, "RoundTripper") ||
					!strings.Contains(f.LikelyEquivalent.IgnoreHint, "@") {
					t.Errorf("unexpected LikelyEquivalent on http 199: %+v", f.LikelyEquivalent)
				}
			} else if f.Witness != nil && f.Witness.Input != "199" {
				foundClient300 = true
				if f.LikelyEquivalent != nil {
					t.Errorf("non-1xx StatusCode=%s must NOT be LikelyEquivalent, got %+v", f.Witness.Input, f.LikelyEquivalent)
				}
			}
		case 26: // CheckParam: parameter *http.Response + observed 103 assertion-gap
			if f.Status == "assertion-gap" {
				foundParamAssertionGap = true
			}
			if f.LikelyEquivalent != nil {
				t.Errorf("parameter *http.Response / assertion-gap must NOT be LikelyEquivalent, got %+v", f)
			}
		case 45: // FetchMutatedStatus: resp.StatusCode overwritten before comparison
			if f.Witness != nil && f.Witness.Input == "199" {
				foundMutated199 = true
				if f.LikelyEquivalent != nil {
					t.Errorf("overwritten resp.StatusCode=199 must NOT be LikelyEquivalent, got %+v", f.LikelyEquivalent)
				}
			}
		case 52: // CheckFake: custom struct
			if f.Witness != nil && f.Witness.Input == "199" {
				foundFake199 = true
				if f.LikelyEquivalent != nil {
					t.Errorf("custom struct StatusCode=199 must NOT be LikelyEquivalent, got %+v", f.LikelyEquivalent)
				}
			}
		}
	}
	if !foundClient199 || !foundClient300 || !foundParamAssertionGap || !foundMutated199 || !foundFake199 {
		t.Fatalf("missing expected findings: client199=%t client300=%t paramAssert=%t mutated199=%t fake199=%t findings=%+v",
			foundClient199, foundClient300, foundParamAssertionGap, foundMutated199, foundFake199, report.Findings)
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
			opCol := strings.Index("\tif "+condExpr+" {", "<") + 1
			if opCol == 0 {
				opCol = strings.Index("\tif "+condExpr+" {", ">") + 1
			}
			site := &target.Site{
				File:                    "/tmp/p.go",
				Line:                    3,
				Column:                  opCol,
				Duration:                opType == "time-duration",
				DurationDefaultFallback: opType == "time-duration" && bodyKind == "default-fallback",
				HTTPClientStatusCode:    opType == "http-response-status",
			}
			var rule, mut, witnessInput, displayInput string
			switch mutKind {
			case "shift-1ns":
				rule = "threshold"
				if opType == "time-duration" {
					if cmpKind == "lt-zero" {
						mut, witnessInput, displayInput = "x < -1", "-1", "-1ns"
					} else {
						mut, witnessInput, displayInput = "x <= 1", "1", "1ns"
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
				witnessInput = "0"
				if opType == "time-duration" {
					displayInput = "0s"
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
				Witness:    &Witness{Input: witnessInput, DisplayInput: displayInput, Operand: "x"},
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
	skipSlowInShort(t)
	for _, jobs := range []int{1, 2} {
		t.Run("jobs="+string(rune('0'+jobs)), func(t *testing.T) {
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
			report, err := Run(context.Background(), Config{
				Dir:                     dir,
				Patterns:                []string{"."},
				Full:                    true,
				ExcludeRules:            []string{"return-zero", "integer-step", "empty-block"},
				Jobs:                    jobs,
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
			foundSourceOp := false
			for _, f := range report.Findings {
				if f.Rule == "source-operator" {
					foundSourceOp = true
					if f.Status != "timeout" || f.Evidence != "replayed" {
						t.Fatalf("expected replayed timeout without source fallback, got %+v", f)
					}
				}
			}
			if !foundSourceOp {
				t.Fatalf("expected source-operator findings, got %+v", report.Findings)
			}
		})
	}
}
