package campaign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

func TestDogfoodV082InventoryMismatchRunSpecificHintPICT(t *testing.T) {
	// Generated from docs.local/coverage-ledger/v0.8.2/v082.pict + v082.seed.tsv (20 cases).
	type pictCase struct {
		name          string
		tokenKind     string
		templateMatch string
		actionMatch   string
		outputChannel string
	}
	cases := []pictCase{
		{"uuid_paired_same_stderr", "uuid", "paired", "same_action", "stderr"},
		{"uuid_paired_same_json", "uuid", "paired", "same_action", "json"},
		{"timestamp_paired_same_stderr", "timestamp", "paired", "same_action", "stderr"},
		{"hex_paired_same_json", "hex", "paired", "same_action", "json"},
		{"num_paired_same_stderr", "num", "paired", "same_action", "stderr"},
		{"mixed_paired_same_json", "mixed", "paired", "same_action", "json"},
		{"none_unpaired_same_stderr", "none", "unpaired", "same_action", "stderr"},
		{"uuid_paired_diff_stderr", "uuid", "paired", "diff_action", "stderr"},
		{"uuid_count_only_same_json", "uuid", "count_only", "same_action", "json"},
		{"timestamp_unpaired_diff_json", "timestamp", "unpaired", "diff_action", "json"},
		{"num_count_only_same_json", "num", "count_only", "same_action", "json"},
		{"hex_unpaired_diff_stderr", "hex", "unpaired", "diff_action", "stderr"},
		{"mixed_count_only_same_stderr", "mixed", "count_only", "same_action", "stderr"},
		{"uuid_unpaired_same_stderr", "uuid", "unpaired", "same_action", "stderr"},
		{"hex_count_only_same_stderr", "hex", "count_only", "same_action", "stderr"},
		{"timestamp_count_only_same_json", "timestamp", "count_only", "same_action", "json"},
		{"mixed_unpaired_diff_json", "mixed", "unpaired", "diff_action", "json"},
		{"none_unpaired_diff_json", "none", "unpaired", "diff_action", "json"},
		{"num_unpaired_diff_json", "num", "unpaired", "diff_action", "json"},
		{"none_count_only_same_stderr", "none", "count_only", "same_action", "stderr"},
	}

	makePair := func(kind string) (baseVal, instVal string, wantKinds []string, wantPlaceholder string) {
		switch kind {
		case "uuid":
			return "TestAPI/DELETE/passkeys/6059dae8-1234-4abc-8def-0123456789ab",
				"TestAPI/DELETE/passkeys/99887766-5544-4321-abcd-fedcba987654",
				[]string{"UUID"}, "<UUID>"
		case "timestamp":
			return "TestJob/run_2026-11-30T09:01:02Z",
				"TestJob/run_2026-11-30T09:01:05Z",
				[]string{"timestamp"}, "<TIMESTAMP>"
		case "hex":
			return "TestToken/tok_a1b2c3d4e5f60718",
				"TestToken/tok_9f8e7d6c5b4a3210",
				[]string{"hex ID"}, "<HEX>"
		case "num":
			return "TestServer/listen_127.0.0.1:54321",
				"TestServer/listen_127.0.0.1:54999",
				[]string{"number"}, "<NUM>"
		case "mixed":
			return "TestFlow/2026-11-30T09:01:02Z/6059dae8-1234-4abc-8def-0123456789ab",
				"TestFlow/2026-11-30T09:01:05Z/99887766-5544-4321-abcd-fedcba987654",
				[]string{"UUID", "timestamp"}, "<UUID>"
		default:
			return "TestDiff/ordinary_only", "TestDiff/instrumented_only", nil, ""
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseName, instName, wantKinds, wantPlaceholder := makePair(tc.tokenKind)
			baseAction := "run"
			instAction := "run"
			if tc.actionMatch == "diff_action" {
				instAction = "skip"
			}

			var onlyBase, onlyInst []string
			switch tc.templateMatch {
			case "paired":
				onlyBase = []string{baseAction + ":" + baseName}
				onlyInst = []string{instAction + ":" + instName}
			case "unpaired":
				onlyBase = []string{baseAction + ":" + baseName + "/branchA"}
				onlyInst = []string{instAction + ":" + instName + "/branchB"}
			case "count_only":
				onlyBase = []string{baseAction + ":" + baseName + " (baseline 2 vs instrumented 1)"}
				onlyInst = []string{instAction + ":" + baseName + " (instrumented 2 vs baseline 1)"}
			}

			wantHint := tc.templateMatch == "paired" && tc.actionMatch == "same_action" && tc.tokenKind != "none"

			s := session{cfg: Config{BuildTimeout: 5 * time.Minute}}
			bf, msg := s.buildInstrumentedBaselineFailure([]prepareOutcome{
				{
					pkg:                "example.org/p",
					status:             "inventory-mismatch",
					kind:               "inventory-mismatch",
					elapsed:            time.Second,
					onlyInBaseline:     onlyBase,
					onlyInInstrumented: onlyInst,
					err:                errors.New("diff"),
				},
			}, 2*time.Minute, nil)

			if len(bf.Packages) != 1 {
				t.Fatalf("expected 1 package, got %+v", bf.Packages)
			}
			ps := bf.Packages[0]

			if !wantHint {
				if ps.Hint != "" {
					t.Fatalf("expected empty hint for %+v, got %q", tc, ps.Hint)
				}
				if strings.Contains(msg, "\n    hint:") {
					t.Fatalf("expected no hint line in stderr for %+v, got:\n%s", tc, msg)
				}
				return
			}

			if tc.outputChannel == "json" {
				raw, err := json.Marshal(bf)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(raw), `"hint":`) {
					t.Fatalf("expected hint field in JSON, got: %s", string(raw))
				}
				for _, wk := range wantKinds {
					if !strings.Contains(ps.Hint, wk) {
						t.Errorf("expected kind %q in JSON hint %q", wk, ps.Hint)
					}
				}
				if !strings.Contains(ps.Hint, wantPlaceholder) {
					t.Errorf("expected placeholder %q in JSON hint %q", wantPlaceholder, ps.Hint)
				}
			} else {
				if !strings.Contains(msg, "\n    hint: ") {
					t.Fatalf("expected hint line in stderr message, got:\n%s", msg)
				}
				for _, wk := range wantKinds {
					if !strings.Contains(msg, wk) {
						t.Errorf("expected kind %q in stderr message:\n%s", wk, msg)
					}
				}
				if !strings.Contains(msg, wantPlaceholder) {
					t.Errorf("expected placeholder %q in stderr message:\n%s", wantPlaceholder, msg)
				}
			}
		})
	}
}

func TestDogfoodV082InstrumentedBaselineUUIDSubtestHint(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/uuidsubtest\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package uuidsubtest\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package uuidsubtest

import (
	"crypto/rand"
	"fmt"
	"testing"
)

func TestPasskeyProtectedRoutes(t *testing.T) {
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	t.Run("DELETE/v1/console/passkeys/"+id, func(t *testing.T) {})
}
`)

	report, err := Run(context.Background(), Config{
		Dir:      dir,
		Patterns: []string{"."},
	})
	if err == nil {
		t.Fatal("expected instrumented baseline inventory mismatch error")
	}
	if report.Evaluation != "baseline-failed" || report.BaselineFailure == nil {
		t.Fatalf("expected baseline-failed report, got evaluation=%q bf=%+v", report.Evaluation, report.BaselineFailure)
	}
	if report.BaselineFailure.Kind != "inventory-mismatch" {
		t.Fatalf("expected inventory-mismatch, got %q", report.BaselineFailure.Kind)
	}
	if len(report.BaselineFailure.Packages) != 1 {
		t.Fatalf("expected 1 package, got %+v", report.BaselineFailure.Packages)
	}
	ps := report.BaselineFailure.Packages[0]
	for _, want := range []string{"run-specific values", "UUID", "t.Run", "<UUID>"} {
		if !strings.Contains(ps.Hint, want) {
			t.Errorf("expected %q in BaselinePackageStatus.Hint, got: %q", want, ps.Hint)
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected %q in error message, got:\n%s", want, err.Error())
		}
	}
}

func TestDogfoodV082DirtyWorkingTreeWarningWording(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-q", "--no-gpg-sign", "-m", "init")

	before := gitStatusSnapshot(context.Background(), dir, nil)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	warnDirtyWorkingTree(context.Background(), dir, before, nil, &warn)
	if !strings.Contains(warn.String(), "warning: tests (or another process) created or modified 1 working-tree file(s) during campaign: a.txt") {
		t.Fatalf("unexpected dirty working-tree warning wording: %q", warn.String())
	}
}

func TestDogfoodV082InventoryMismatchEdgeCases(t *testing.T) {
	// 1. Literal "<NUM>" colliding with numeric token positions must NOT produce a hint.
	hintLiteral := detectRunSpecificTestNameMismatch(
		[]string{"run:TestAPI/case/<NUM>/1732920000/end"},
		[]string{"run:TestAPI/case/1732920001/<NUM>/end"},
	)
	if hintLiteral != "" {
		t.Fatalf("expected empty hint on literal placeholder collision, got %q", hintLiteral)
	}

	// 2. Short 4-digit fixed case codes (not ports) must NOT trigger a run-specific hint.
	hintCode := detectRunSpecificTestNameMismatch(
		[]string{"run:TestCase/code_1000"},
		[]string{"run:TestCase/code_2000"},
	)
	if hintCode != "" {
		t.Fatalf("expected empty hint for 4-digit fixed case names, got %q", hintCode)
	}

	// 3. Long UTF-8 (Japanese) subtest names must truncate on rune boundaries without invalid UTF-8.
	longPrefix := strings.Repeat("あいうえお", 40) // 200 runes
	hintUTF8 := detectRunSpecificTestNameMismatch(
		[]string{"run:TestJP/" + longPrefix + "/6059dae8-1234-4abc-8def-0123456789ab"},
		[]string{"run:TestJP/" + longPrefix + "/99887766-5544-4321-abcd-fedcba987654"},
	)
	if !utf8.ValidString(hintUTF8) {
		t.Fatalf("truncated hint is not valid UTF-8: %q", hintUTF8)
	}
	if !strings.Contains(hintUTF8, "<UUID>") || !strings.Contains(hintUTF8, "...") {
		t.Fatalf("expected truncated UTF-8 hint with <UUID>, got %q", hintUTF8)
	}

	// 4. Multiple entries sharing one template where different tokens vary across entries must aggregate all kinds.
	hintMulti := detectRunSpecificTestNameMismatch(
		[]string{
			"run:TestMulti/2026-11-30T09:01:02Z/6059dae8-1234-4abc-8def-0123456789ab",
		},
		[]string{
			"run:TestMulti/2026-11-30T09:01:02Z/99887766-5544-4321-abcd-fedcba987654",
			"run:TestMulti/2026-11-30T09:09:09Z/11223344-5566-4777-8888-99990000aaaa",
		},
	)
	if !strings.Contains(hintMulti, "UUID") || !strings.Contains(hintMulti, "timestamp") {
		t.Fatalf("expected both UUID and timestamp in multi-entry hint, got %q", hintMulti)
	}

	// 5. Boundary at 160 vs 161 runes: 160 runes is not truncated, 161 runes is truncated.
	// Template will be "TestB/" (6) + prefix + "/<UUID>" (7) => prefix len 147 => total 160 runes.
	hint160 := detectRunSpecificTestNameMismatch(
		[]string{"run:TestB/" + strings.Repeat("x", 147) + "/6059dae8-1234-4abc-8def-0123456789ab"},
		[]string{"run:TestB/" + strings.Repeat("x", 147) + "/99887766-5544-4321-abcd-fedcba987654"},
	)
	if strings.Contains(hint160, "...") {
		t.Fatalf("expected 160-rune template not to be truncated, got %q", hint160)
	}
	hint161 := detectRunSpecificTestNameMismatch(
		[]string{"run:TestB/" + strings.Repeat("x", 148) + "/6059dae8-1234-4abc-8def-0123456789ab"},
		[]string{"run:TestB/" + strings.Repeat("x", 148) + "/99887766-5544-4321-abcd-fedcba987654"},
	)
	if !strings.Contains(hint161, "...") {
		t.Fatalf("expected 161-rune template to be truncated, got %q", hint161)
	}
}

func TestDogfoodV082ProbeSerialTimeoutRecheckStoredInCheckpoint(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	ckpt := filepath.Join(stateDir, "campaign.ckpt.jsonl")
	fixture(t, dir, "go.mod", "module example.org/proberecheck\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package proberecheck\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package proberecheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPositive(t *testing.T) {
	if mut := os.Getenv("TMT_GO_MUTATION"); mut != "" {
		safe := strings.NewReplacer("/", "_", ":", "_", "=", "_").Replace(mut)
		marker := filepath.Join(`+`"`+filepath.ToSlash(stateDir)+`"`+`, "seen_"+safe)
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_ = f.Close()
			time.Sleep(5 * time.Second)
		} else if !os.IsExist(err) {
			t.Fatalf("unexpected marker error: %v", err)
		}
	}
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
}
`)

	// First run: Jobs=2, Timeout=800ms.
	// Every parallel probe replay times out on its first attempt (unique atomic marker per mutant),
	// then serial recheck succeeds (killed) and must store the verdict in the checkpoint.
	report1, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		Jobs:                    2,
		Timeout:                 800 * time.Millisecond,
		TimeoutExplicit:         true,
		BaselineTimeout:         10 * time.Second,
		BaselineTimeoutExplicit: true,
		Checkpoint:              ckpt,
	})
	if err != nil {
		t.Fatalf("first run failed: %v", err)
	}
	if report1.Killed == 0 {
		t.Fatalf("expected killed mutations in first run, got %+v", report1)
	}
	if report1.Replays <= report1.Killed {
		t.Fatalf("expected serial timeout rechecks in first run (Replays > Killed), got Replays=%d Killed=%d", report1.Replays, report1.Killed)
	}

	// Second run with same checkpoint: every serial-rechecked probe verdict must be resumed (0 replays).
	report2, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		Jobs:                    2,
		Timeout:                 800 * time.Millisecond,
		TimeoutExplicit:         true,
		BaselineTimeout:         10 * time.Second,
		BaselineTimeoutExplicit: true,
		Checkpoint:              ckpt,
	})
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if report2.Resumed != report1.Killed {
		t.Fatalf("expected all %d serial-rechecked probe verdicts to be resumed, got Resumed=%d Replays=%d", report1.Killed, report2.Resumed, report2.Replays)
	}
	if report2.Replays != 0 {
		t.Fatalf("expected 0 replays on checkpoint resume, got %d", report2.Replays)
	}
}

func TestDogfoodV082ProbeSerialTimeoutStillTimedOutNotStoredInCheckpoint(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	ckpt := filepath.Join(stateDir, "campaign.ckpt.jsonl")
	fixture(t, dir, "go.mod", "module example.org/probestilltimeout\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", "package probestilltimeout\n\nfunc Positive(n int) bool { return n > 0 }\n")
	fixture(t, dir, "calc_test.go", `package probestilltimeout

import (
	"os"
	"testing"
	"time"
)

func TestPositive(t *testing.T) {
	p1 := Positive(1)
	p0 := Positive(0)
	if os.Getenv("TMT_GO_MUTATION") != "" {
		time.Sleep(5 * time.Second)
	}
	if !p1 || p0 {
		t.Fatal("unexpected")
	}
}
`)

	report1, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		Jobs:                    2,
		Timeout:                 600 * time.Millisecond,
		TimeoutExplicit:         true,
		BaselineTimeout:         10 * time.Second,
		BaselineTimeoutExplicit: true,
		Checkpoint:              ckpt,
	})
	if err != nil {
		t.Fatalf("first run failed: %v", err)
	}
	if report1.TimedOut == 0 {
		t.Fatalf("expected timed-out killed mutations in first run, got %+v", report1)
	}

	// Second run: killed-by-timeout verdicts must NOT be cached in checkpoint.
	report2, err := Run(context.Background(), Config{
		Dir:                     dir,
		Patterns:                []string{"."},
		Jobs:                    2,
		Timeout:                 600 * time.Millisecond,
		TimeoutExplicit:         true,
		BaselineTimeout:         10 * time.Second,
		BaselineTimeoutExplicit: true,
		Checkpoint:              ckpt,
	})
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if report2.Resumed != 0 {
		t.Fatalf("expected killed-by-timeout verdicts not to be resumed from checkpoint, got Resumed=%d", report2.Resumed)
	}
}

func TestDogfoodV082StoreCachedFindingPropagatesError(t *testing.T) {
	ckptPath := filepath.Join(t.TempDir(), "closed.ckpt.jsonl")
	j, err := checkpoint.Open[checkpointFinding](ckptPath, "test-fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	s := session{
		journal:     j,
		baselineKey: "test-baseline",
	}
	err = s.storeCachedFinding(Finding{ID: "f1"}, nil, nil, Finding{ID: "f1", Status: "killed"})
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected os.ErrClosed from storeCachedFinding on closed journal, got %v", err)
	}
}
