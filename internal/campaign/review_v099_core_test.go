package campaign

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

// M1: session-volatile environment variables must not invalidate a checkpoint,
// while variables that can influence test behavior must.
func TestReviewV099FingerprintIgnoresSessionVolatileEnv(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/fp\n\ngo 1.22\n")
	fixture(t, dir, "a.go", "package fp\n\nfunc F(x int) bool { return x > 0 }\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	env, err := environment(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "checkpoint.jsonl")
	s := session{cfg: Config{Dir: dir, Patterns: []string{"./..."}, Checkpoint: journalPath, Jobs: 1, Timeout: 5 * time.Second, BuildTimeout: time.Minute}, env: env}

	volatile := []string{"OLDPWD", "PWD", "SHLVL", "_", "TERM_SESSION_ID", "ITERM_SESSION_ID", "SSH_AUTH_SOCK", "SSH_CONNECTION", "TMUX_PANE", "SECURITYSESSIONID", "WINDOWID", "WT_SESSION", "VSCODE_GIT_IPC_HANDLE"}
	for _, name := range volatile {
		t.Setenv(name, "first")
	}
	t.Setenv("TZ", "UTC")
	t.Setenv("COLUMNS", "80")
	t.Setenv("TMT_V099_API_TOKEN", "s3cret-alpha")
	fp1, meta1, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range volatile {
		t.Setenv(name, "second")
	}
	fp2, _, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 != fp2 {
		t.Fatalf("session-volatile env change invalidated the checkpoint fingerprint")
	}
	for k, v := range meta1 {
		if strings.Contains(v, "s3cret") || strings.Contains(k, "s3cret") {
			t.Fatalf("metadata leaks raw env value: %s=%s", k, v)
		}
	}

	t.Setenv("TZ", "Asia/Tokyo")
	fp3, meta3, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp3 {
		t.Fatalf("behavior-relevant env change did not invalidate the fingerprint")
	}
	if meta1["env:TZ_hash"] == "" || meta1["env:TZ_hash"] == meta3["env:TZ_hash"] {
		t.Fatalf("metadata must identify the changed variable: %q vs %q", meta1["env:TZ_hash"], meta3["env:TZ_hash"])
	}
	t.Setenv("TZ", "UTC")
	t.Setenv("COLUMNS", "120")
	if fpCols, _, err := s.campaignFingerprint(ctx, journalPath); err != nil || fpCols == fp1 {
		t.Fatalf("terminal size can change test output and must invalidate the fingerprint (err=%v)", err)
	}
	t.Setenv("COLUMNS", "80")
	t.Setenv("TMT_V099_API_TOKEN", "s3cret-beta")
	fp4, meta4, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp4 {
		t.Fatalf("secret-like env change did not invalidate the fingerprint")
	}
	if _, ok := meta4["env:TMT_V099_API_TOKEN_hash"]; ok {
		t.Fatalf("secret-like variables must not get a per-variable hash in metadata")
	}
	if meta1["env_other_hash"] == meta4["env_other_hash"] {
		t.Fatalf("unknown env change must be visible as env_other_hash change")
	}
}

// Fingerprint metadata must name every hashed Config field that differs, e.g.
// an explicit --timeout versus the auto-derived one with the same value.
func TestReviewV099FingerprintMetadataNamesTimeoutExplicit(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/fp\n\ngo 1.22\n")
	fixture(t, dir, "a.go", "package fp\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	env, err := environment(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "checkpoint.jsonl")
	base := Config{Dir: dir, Patterns: []string{"./..."}, Checkpoint: journalPath, Jobs: 1, Timeout: 30 * time.Second, BuildTimeout: time.Minute}
	s1 := session{cfg: base, env: env}
	explicit := base
	explicit.TimeoutExplicit = true
	s2 := session{cfg: explicit, env: env}
	fp1, m1, err := s1.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	fp2, m2, err := s2.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp2 {
		t.Skip("TimeoutExplicit no longer affects the fingerprint")
	}
	same := true
	for k, v := range m1 {
		if m2[k] != v {
			same = false
		}
	}
	if same && len(m1) == len(m2) {
		t.Fatalf("fingerprints differ but metadata is identical; mismatch error could not name the changed field")
	}
}

func TestReviewV099FingerprintEnvFilter(t *testing.T) {
	_ = os.Environ
	in := []string{"PATH=/bin", "OLDPWD=/x", "TERM_SESSION_ID=abc", "GOFLAGS=-mod=mod", "MY_PASSWORD=pw", "DATABASE_URL=postgres://u:pw@h/db", "ITERM_SESSION_ID=w0", "KITTY_WINDOW_ID=3", "HOME=/h"}
	kept, meta := fingerprintEnv(in, false)
	joined := strings.Join(kept, "\n")
	for _, want := range []string{"PATH=/bin", "GOFLAGS=-mod=mod", "MY_PASSWORD=pw", "HOME=/h"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("fingerprint env dropped %s: %v", want, kept)
		}
	}
	for _, drop := range []string{"OLDPWD", "TERM_SESSION_ID", "ITERM_SESSION_ID", "KITTY_WINDOW_ID"} {
		if strings.Contains(joined, drop+"=") {
			t.Fatalf("fingerprint env kept volatile %s: %v", drop, kept)
		}
	}
	if _, ok := meta["env:PATH_hash"]; !ok {
		t.Fatalf("missing per-variable metadata for PATH: %v", meta)
	}
	for _, name := range []string{"MY_PASSWORD", "DATABASE_URL"} {
		if _, ok := meta["env:"+name+"_hash"]; ok {
			t.Fatalf("%s got per-variable metadata", name)
		}
	}
	if _, ok := meta["env:GOFLAGS_hash"]; !ok {
		t.Fatalf("GOFLAGS must be diagnosable: %v", meta)
	}
	// Windows env names are case-insensitive.
	keptWin, _ := fingerprintEnv([]string{"OldPwd=/x", "Path=C:\\"}, true)
	if len(keptWin) != 1 || !strings.HasPrefix(keptWin[0], "Path=") {
		t.Fatalf("windows filter: %v", keptWin)
	}
}

// Every Config field that participates in the fingerprint hash must also be
// visible in the header metadata, so a mismatch error can name it.
func TestReviewV099FingerprintMetadataCoversEveryHashedField(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/fp\n\ngo 1.22\n")
	fixture(t, dir, "a.go", "package fp\n")
	fixture(t, dir, "x", "named by mutateForFingerprint as CheckpointInclude\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	env, err := environment(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "checkpoint.jsonl")
	base := Config{Dir: dir, Patterns: []string{"./..."}, Checkpoint: journalPath, Jobs: 1, Timeout: 30 * time.Second, BuildTimeout: time.Minute}
	fp0, m0, err := (&session{cfg: base, env: env}).campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	rt := reflect.TypeOf(base)
	for i := 0; i < rt.NumField(); i++ {
		field := rt.Field(i)
		if field.Name == "Dir" || field.Name == "Since" || field.Name == "Patterns" || field.Name == "TestPatterns" {
			continue // Dir changes the workspace; Since needs a git repository.
		}
		cfg := base
		v := reflect.ValueOf(&cfg).Elem().Field(i)
		if !mutateForFingerprint(v) {
			t.Logf("skip unsupported field %s (%s)", field.Name, field.Type)
			continue
		}
		fp, m, err := (&session{cfg: cfg, env: env}).campaignFingerprint(ctx, journalPath)
		if err != nil {
			t.Fatalf("%s: %v", field.Name, err)
		}
		if fp == fp0 {
			continue
		}
		if reflect.DeepEqual(m, m0) {
			t.Errorf("Config.%s changes the fingerprint but not the metadata", field.Name)
		}
	}
}

func mutateForFingerprint(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.String:
		v.SetString(v.String() + "x")
	case reflect.Int, reflect.Int64:
		v.SetInt(v.Int() + 7)
	case reflect.Float64:
		v.SetFloat(v.Float() + 0.5)
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.String {
			return false
		}
		v.Set(reflect.Append(v, reflect.ValueOf("x").Convert(v.Type().Elem())))
	default:
		return false
	}
	return true
}

func writeReportOnlyJournal(t *testing.T, path string, findings []checkpointFinding, latest string, meta map[string]string) {
	t.Helper()
	j, err := checkpoint.Open[checkpointFinding](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if latest != "legacy-ungenerated" {
		for _, f := range findings {
			if err := j.Put(f.ID, f); err != nil {
				t.Fatal(err)
			}
		}
		if latest == "committed" {
			if err := j.MarkGenerationWithMeta(meta); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if latest == "legacy-ungenerated" {
		// Journals from before generation tags: records without "gen".
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range findings {
			data, _ := json.Marshal(f)
			line, _ := json.Marshal(map[string]any{"key": f.ID, "result": json.RawMessage(data)})
			if _, err := file.Write(append(line, '\n')); err != nil {
				t.Fatal(err)
			}
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// S1: --report-only must report incomplete (exit 3, SARIF
// executionSuccessful=false) unless the latest generation is a committed,
// completion-marked run with nothing left unevaluated. Rows come from
// verification/pict/report-only.tsv.
func TestReviewV099ReportOnlyCompletionPICT(t *testing.T) {
	data, err := os.ReadFile("../../verification/pict/report-only.tsv")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/ro\n\ngo 1.22\n")
	fixture(t, dir, "a.go", "package ro\n")
	rows := strings.Split(strings.TrimSpace(string(data)), "\n")[1:]
	for _, row := range rows {
		fields := strings.Split(row, "\t")
		latest, marker, unevaluated, provisional := fields[0], fields[1], fields[2], fields[3]
		t.Run(strings.Join(fields, "/"), func(t *testing.T) {
			meta := map[string]string{}
			if marker == "complete" {
				meta["complete"] = "true"
			}
			if marker == "interrupted" {
				meta["complete"] = "false"
			}
			if unevaluated == "positive" {
				meta["unevaluated"] = "4"
			}
			saved := checkpointFinding{Finding: Finding{ID: "id-1", Status: "killed", File: "a.go", Line: 1}, ProvisionalUnchanged: provisional == "some"}
			path := filepath.Join(t.TempDir(), "cp.jsonl")
			writeReportOnlyJournal(t, path, []checkpointFinding{saved}, latest, meta)
			var warn bytes.Buffer
			report, err := Run(context.Background(), Config{Dir: dir, Patterns: []string{"./..."}, Checkpoint: path, ReportOnly: true, Warn: &warn})
			if err != nil {
				t.Fatal(err)
			}
			wantIncomplete := latest != "committed" || marker != "complete" || unevaluated == "positive" || provisional == "some"
			if (report.Incomplete > 0) != wantIncomplete {
				t.Fatalf("incomplete=%d interrupted=%v unevaluated=%d evaluation=%q; want incomplete=%v", report.Incomplete, report.Interrupted, report.Unevaluated, report.Evaluation, wantIncomplete)
			}
			if unevaluated == "positive" && report.Unevaluated != 4 && latest == "committed" {
				t.Fatalf("recorded unevaluated count not restored: %d", report.Unevaluated)
			}
			if interrupted := latest != "committed" || marker == "interrupted"; strings.Contains(warn.String(), "was interrupted") != interrupted {
				t.Fatalf("interrupted %t, but the warning is %q", interrupted, &warn)
			}
			if len(report.Findings) == 0 && saved.Status != "killed" {
				t.Fatal("cached verdict missing")
			}
		})
	}
}

// S3: a revert finding in a file without mutation sites must keep its ID when
// unrelated lines are inserted above it.
func TestReviewV099RevertIDStableAcrossLineShift(t *testing.T) {
	revertID := func(t *testing.T, prefix string) string {
		dir := t.TempDir()
		fixture(t, dir, "go.mod", "module example.org/revid\n\ngo 1.26.0\n")
		base := "package revid\n\n" + prefix + "func f(x int) int { return x }\n\nfunc G() int {\n\treturn f(1)\n}\n"
		fixture(t, dir, "foo.go", base)
		fixture(t, dir, "foo_test.go", "package revid\n\nimport \"testing\"\n\nfunc TestG(t *testing.T) { _ = G() }\n")
		runGitV09(t, dir, "init", "-q")
		runGitV09(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "add", ".")
		runGitV09(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-qm", "base")
		fixture(t, dir, "foo.go", strings.Replace(base, "return f(1)", "return f(2)", 1))
		report, err := Run(context.Background(), Config{Dir: dir, Patterns: []string{"."}, Since: "HEAD", UndoChanges: true, Jobs: 1, Warn: &bytes.Buffer{}})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range report.Findings {
			if f.Rule == "revert" {
				return f.ID
			}
		}
		t.Fatalf("no revert finding: %+v", report.Findings)
		return ""
	}
	a := revertID(t, "")
	b := revertID(t, "// added comment line\n\n")
	if a != b {
		t.Fatalf("revert finding ID changed after inserting lines above: %s vs %s", a, b)
	}
}

// S4: in the default probe mode, a package main whose boundary is only
// exercised through a separately built child binary must not get an
// observation-only INPUT GAP; the real source mutation is killed.
func TestReviewV099SubprocessPackageProbeGapIsSourceVerified(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a child binary")
	}
	for _, tc := range []struct {
		name   string
		audit  int
		tmpdir bool
	}{{"default", 0, false}, {"audit", 5, false}, {"spaced-tmpdir", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.tmpdir {
				spaced := filepath.Join(t.TempDir(), "tmp with space")
				if err := os.MkdirAll(spaced, 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMPDIR", spaced)
			}
			report, warn := runSubprocessFixture(t, tc.audit)
			if !strings.Contains(warn, "subprocess-executing tests detected") {
				t.Fatalf("expected subprocess detection note in default mode:\n%s", warn)
			}
			for _, f := range report.Findings {
				if f.Expression == "x >= 10" && f.Rule == "boundary" && f.Status == "input-gap" {
					t.Fatalf("observation-only INPUT GAP reported for a boundary the child binary kills: %+v", f)
				}
				if f.Status == "audit-disagreement" {
					t.Fatalf("audit must propagate the overlay to child builds: %+v", f)
				}
			}
			if report.Incomplete != 0 {
				t.Fatalf("unexpected incomplete=%d: %+v", report.Incomplete, report.Findings)
			}
		})
	}
}

func runSubprocessFixture(t *testing.T, audit int) (Report, string) {
	t.Helper()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/subproc\n\ngo 1.26.0\n")
	fixture(t, dir, "main.go", `package main

import (
	"fmt"
	"os"
	"strconv"
)

func Allowed(x int) bool { return x >= 10 }

func main() {
	x, _ := strconv.Atoi(os.Args[1])
	fmt.Println(Allowed(x))
}
`)
	fixture(t, dir, "main_test.go", `package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBelow(t *testing.T) {
	if Allowed(5) {
		t.Fatal("5 allowed")
	}
}

func TestBoundaryViaBinary(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "app.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "10").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		t.Fatalf("10 not allowed: %s", out)
	}
}
`)
	var warn bytes.Buffer
	report, err := Run(context.Background(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Warn: &warn, KilledFindings: true, Audit: audit})
	if err != nil {
		t.Fatal(err)
	}
	return report, warn.String()
}

func TestReviewV099OverlayGoFlags(t *testing.T) {
	cases := []struct {
		existing, overlay, want string
		ok                      bool
	}{
		{"", "/tmp/o.json", "-overlay=/tmp/o.json", true},
		{"-mod=mod -tags=x", "/tmp/o.json", "-mod=mod -tags=x -overlay=/tmp/o.json", true},
		{"-overlay=/user.json", "/tmp/o.json", "", false},
		{"", "/tmp/with space/o.json", "'-overlay=/tmp/with space/o.json'", true},
		{"", `C:\Users\a b\o.json`, `'-overlay=C:\Users\a b\o.json'`, true},
		{"", `/tmp/it's "x"/o.json`, "", false},
		{"'-overlay=/u.json'", "/tmp/o.json", "", false},
		{"", "", "", false},
	}
	for _, tc := range cases {
		got, ok := overlayGoFlags(tc.existing, tc.overlay)
		if got != tc.want || ok != tc.ok {
			t.Errorf("overlayGoFlags(%q,%q) = %q,%v; want %q,%v", tc.existing, tc.overlay, got, ok, tc.want, tc.ok)
		}
	}
}

// S9: user cancellation must not run the after-abnormal-exit hook, neither for
// results classified "cancelled" nor for children killed while the campaign is
// shutting down.
func TestReviewV099AbnormalExitHookSkippedOnCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell hook")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "hook.log")
	runCtx, cancel := context.WithCancel(context.Background())
	s := session{
		cfg:            Config{Dir: dir, BuildTimeout: 10 * time.Second, AfterAbnormalExit: `printf '%s\n' "$TMT_ABNORMAL_EXIT_REASON" >> "` + logPath + `"`, Warn: &bytes.Buffer{}},
		killGraceStats: &killGraceCounter{},
		abnormalHookMu: &sync.Mutex{},
		runCtx:         runCtx,
	}
	s.recordTestResult(commandResult{kind: "error", abnormalExit: true, abnormalReason: "cancelled"})
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("hook ran for a cancelled result")
	}
	s.recordTestResult(commandResult{kind: "failed", abnormalExit: true, abnormalReason: "crash"})
	if data, _ := os.ReadFile(logPath); strings.TrimSpace(string(data)) != "crash" {
		t.Fatalf("hook should still run for a crash before cancellation, got %q", data)
	}
	cancel()
	s.recordTestResult(commandResult{kind: "failed", abnormalExit: true, abnormalReason: "signal"})
	if data, _ := os.ReadFile(logPath); strings.TrimSpace(string(data)) != "crash" {
		t.Fatalf("hook ran after the campaign was cancelled, log %q", data)
	}
}

func TestReviewV099CacheableResultRejectsEnvironmentKills(t *testing.T) {
	killed := jobResult{finding: Finding{Status: "killed"}}
	if !cacheableResult(killed, false) {
		t.Fatal("plain kill must be cacheable")
	}
	signal := killed
	signal.signalKilled = true
	if cacheableResult(signal, false) {
		t.Fatal("signal kill must not be cached")
	}
	timedOut := jobResult{finding: Finding{Status: "killed", Detail: timeoutKillDetail}}
	if !cacheableResult(timedOut, true) {
		t.Fatal("a timeout kill confirmed without other workers must be cacheable")
	}
	if cacheableResult(timedOut, false) {
		t.Fatal("a timeout kill without confirmation must not be cached")
	}
	timedOut.signalKilled = true
	if cacheableResult(timedOut, true) {
		t.Fatal("a signal kill must not be cached, whatever its detail says")
	}
	if cacheableResult(jobResult{finding: Finding{Status: "timeout"}}, false) {
		t.Fatal("timeout verdict must not be cached")
	}
}

// Notes: package-level untested findings must appear exactly once across all
// shards, even when the owning shard holds none of the package's candidates.
func TestReviewV099UntestedFindingOncePerShardSet(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/untestshard\n\ngo 1.26.0\n")
	fixture(t, dir, "lib.go", "package untestshard\n\nfunc Calc(a, b int) int {\n\tif a > b {\n\t\treturn a - b\n\t}\n\treturn a + b\n}\n")
	total := 0
	for i := 0; i < 4; i++ {
		report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Full: true, Jobs: 1, Timeout: 15 * time.Second, Shard: fmt.Sprintf("%d/4", i), Warn: &bytes.Buffer{}})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range report.Findings {
			if f.Status == "untested" {
				total++
				if !strings.Contains(f.Detail, "0 tests ran for") {
					t.Fatalf("detail: %q", f.Detail)
				}
			}
		}
	}
	if total != 1 {
		t.Fatalf("untested finding emitted %d times across 4 shards, want 1", total)
	}
}

// Codex review: with a tested package present, the untested package's finding
// must still be emitted by its owner shard even if that shard has no jobs.
func TestReviewV099UntestedFindingOnceWithTestedNeighbor(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/untestmix\n\ngo 1.26.0\n")
	fixture(t, dir, "a/a.go", "package a\n\nfunc A(x int) bool { return x > 3 }\n")
	fixture(t, dir, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { if !A(4) || A(3) { t.Fatal(\"A\") } }\n")
	fixture(t, dir, "b/b.go", "package b\n\nfunc B(a, b int) int {\n\tif a > b {\n\t\treturn a - b\n\t}\n\treturn a + b\n}\n")
	for _, shards := range []int{2, 3, 4} {
		total := 0
		for i := 0; i < shards; i++ {
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"./..."}, Full: true, Jobs: 1, Timeout: 15 * time.Second, Shard: fmt.Sprintf("%d/%d", i, shards), Warn: &bytes.Buffer{}})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range report.Findings {
				if f.Status == "untested" {
					total++
				}
			}
		}
		if total != 1 {
			t.Fatalf("%d shards: untested finding emitted %d times, want 1", shards, total)
		}
	}
}

// S15: the "--since with no current tests" path must finish like the normal
// path (evaluated-file scope for baselines, kill-grace stats, annotations).
func TestReviewV099SinceOnlyPathSharesFinish(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/sincefinish\n\ngo 1.26.0\n")
	fixture(t, dir, "rules.go", "package sincefinish\n\nfunc FreeShipping(cents int) bool {\n\treturn cents >= 5000\n}\n")
	fixture(t, dir, "rules_test.go", "package sincefinish\n\nimport \"testing\"\n\nfunc TestFreeShipping(t *testing.T) {\n\tif FreeShipping(4999) || !FreeShipping(5000) {\n\t\tt.Fatal(\"boundary\")\n\t}\n}\n")
	runGitV09(t, dir, "init", "-q")
	runGitV09(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "add", ".")
	runGitV09(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-qm", "base")
	if err := os.Remove(filepath.Join(dir, "rules_test.go")); err != nil {
		t.Fatal(err)
	}
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Since: "HEAD", Full: true, Jobs: 1, Timeout: 15 * time.Second, Warn: &bytes.Buffer{}})
	if err != nil {
		t.Fatal(err)
	}
	if report.WeakenedTests == 0 {
		t.Fatalf("expected weakened tests, got %+v", report.Findings)
	}
	if !report.EvaluatedFiles["rules.go"] {
		t.Fatalf("since-only path did not record evaluated files: %v", report.EvaluatedFiles)
	}
}

func TestReviewV099GapStatusSingleSource(t *testing.T) {
	for _, status := range []string{"input-gap", "assertion-gap", "source-survivor", "untested-change", "weakened-test"} {
		if !IsGapStatus(status) {
			t.Errorf("%s must be a gap", status)
		}
	}
	for _, status := range []string{"killed", "non-viable", "timeout", "error", "unstable", "untested", "unreached", "not-evaluated", "cancelled", "audit-disagreement", ""} {
		if IsGapStatus(status) {
			t.Errorf("%s must not be a gap", status)
		}
	}
}

func TestReviewV099KillGraceUnknownCountedSeparately(t *testing.T) {
	s := session{killGraceStats: &killGraceCounter{}}
	s.recordKillGrace(commandResult{forcedKill: true, graceUnknown: true})
	s.recordKillGrace(commandResult{forcedKill: true})
	s.recordKillGrace(commandResult{graceExited: true})
	var r Report
	s.applyKillGraceStats(&r)
	if r.KillGraceUnknown != 1 || r.KillGraceExpired != 1 || r.KillGraceExited != 1 {
		t.Fatalf("unknown=%d expired=%d exited=%d", r.KillGraceUnknown, r.KillGraceExpired, r.KillGraceExited)
	}
}

func writeChildBinaryFixture(t *testing.T, prod, inProcess, childArg, childWant string) string {
	t.Helper()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/childbin\n\ngo 1.26.0\n")
	fixture(t, dir, "main.go", "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"strconv\"\n)\n\n"+prod+"\n\nfunc main() {\n\tx, _ := strconv.Atoi(os.Args[1])\n\tfmt.Println(F(x))\n}\n")
	check := ""
	if childWant != "" {
		check = "\tif strings.TrimSpace(string(out)) != \"" + childWant + "\" {\n\t\tt.Fatalf(\"child printed %s\", out)\n\t}\n"
	} else {
		check = "\t_ = strings.TrimSpace(string(out))\n"
	}
	fixture(t, dir, "main_test.go", "package main\n\nimport (\n\t\"os/exec\"\n\t\"path/filepath\"\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc TestInProcess(t *testing.T) {\n"+inProcess+"\n}\n\nfunc TestViaBinary(t *testing.T) {\n\tbin := filepath.Join(t.TempDir(), \"app.exe\")\n\tif out, err := exec.Command(\"go\", \"build\", \"-o\", bin, \".\").CombinedOutput(); err != nil {\n\t\tt.Fatalf(\"build: %v\\n%s\", err, out)\n\t}\n\tout, err := exec.Command(bin, \""+childArg+"\").Output()\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"+check+"}\n")
	return dir
}

// Astra review: with --full, an arithmetic (schemata) survivor of the probe
// replay must also be confirmed with the real edit when only a separately
// built child kills it.
func TestReviewV099SubprocessSchemataSurvivorIsSourceVerified(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a child binary")
	}
	dir := writeChildBinaryFixture(t, "func F(x int) int { return x * 2 }",
		"\tif F(0) != 0 {\n\t\tt.Fatal(\"F(0)\")\n\t}", "4", "8")
	report, err := Run(context.Background(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Full: true, Warn: &bytes.Buffer{}, KilledFindings: true})
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, f := range report.Findings {
		if f.Expression != "*" || f.Mutation != "/" && f.Mutation != "%" {
			continue
		}
		seen = true
		if IsGapStatus(f.Status) {
			t.Fatalf("gap reported for a mutant the child binary kills: %+v", f)
		}
	}
	if !seen || report.Incomplete != 0 {
		t.Fatalf("seen=%t incomplete=%d findings=%+v", seen, report.Incomplete, report.Findings)
	}
}

// Astra review: a passing source replay confirms survival but not that the
// distinguishing input is missing; the child may supply it and ignore the
// result.
func TestReviewV099SubprocessConfirmedSurvivorDoesNotClaimMissingInput(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a child binary")
	}
	dir := writeChildBinaryFixture(t, "func F(x int) bool { return x >= 10 }",
		"\tif F(5) {\n\t\tt.Fatal(\"5 allowed\")\n\t}", "10", "")
	report, err := Run(context.Background(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Warn: &bytes.Buffer{}})
	if err != nil {
		t.Fatal(err)
	}
	confirmed := 0
	for _, f := range report.Findings {
		if f.Expression != "x >= 10" {
			continue
		}
		if f.Status == "input-gap" {
			t.Fatalf("input gap claimed although the child supplies the input: %+v", f)
		}
		if f.Status == "source-survivor" && f.Witness == nil && strings.Contains(f.Detail, "confirmed by source edit") {
			confirmed++
		}
	}
	if confirmed == 0 {
		t.Fatalf("expected a source-confirmed survivor without a witness: %+v", report.Findings)
	}
}

// Astra review: application variables that merely share the GO prefix must not
// get a per-variable digest.
func TestReviewV099DiagnosableEnvIsExplicit(t *testing.T) {
	for name, want := range map[string]bool{
		"GOFLAGS": true, "GOOS": true, "CGO_ENABLED": true, "LC_ALL": true, "PATH": true,
		"GO_SERVICE_PIN": false, "GOOGLE_API_KEY": false, "GOPROXY": false, "GOAUTH": false,
		"LC_SECRET": false, "CGO_TOKEN": false, "GONOPROXY": false,
	} {
		if got := diagnosableEnv(name); got != want {
			t.Errorf("diagnosableEnv(%s) = %t, want %t", name, got, want)
		}
	}
	_, meta := fingerprintEnv([]string{"GOOGLE_API_KEY=1234", "GOFLAGS=-mod=mod"}, false)
	if _, leaked := meta["env:GOOGLE_API_KEY_hash"]; leaked {
		t.Fatalf("per-variable digest written for GOOGLE_API_KEY: %v", meta)
	}
	if meta["env:GOFLAGS_hash"] == "" || meta["env_other_hash"] == "" {
		t.Fatalf("expected GOFLAGS digest and aggregate digest: %v", meta)
	}
}

// Astra review: a source confirmation that times out is attributable to the
// compiled-in edit, like any source replay.
func TestReviewV099SourceConfirmationTimeoutUsesSourceRule(t *testing.T) {
	if !probeTimeoutIsKill(jobResult{finding: Finding{Status: "timeout"}, deadlineExceeded: true, activatedChanged: true}) {
		t.Fatal("attributable timeout must count as a kill")
	}
	if probeTimeoutIsKill(jobResult{finding: Finding{Status: "timeout"}, deadlineExceeded: true}) {
		t.Fatal("a probe timeout without an activated change is not attributable")
	}
}

// Astra review: every shard of a project without tests reports the untested
// package exactly once, including shards with no local candidates.
func TestReviewV099UntestedFindingOnceWithoutAnyTests(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/notests\n\ngo 1.26.0\n")
	fixture(t, dir, "b/b.go", "package b\n\nfunc B(a, b int) int {\n\treturn a*b + 1\n}\n")
	for _, shards := range []int{2, 7, 16, 31} {
		total := 0
		for i := 0; i < shards; i++ {
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"./..."}, SourceOnly: true, Jobs: 1, Timeout: 15 * time.Second, Shard: fmt.Sprintf("%d/%d", i, shards), Warn: &bytes.Buffer{}})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range report.Findings {
				if f.Status == "untested" {
					total++
				}
			}
		}
		if total != 1 {
			t.Fatalf("%d shards: untested finding emitted %d times, want 1", shards, total)
		}
	}
}

// Gemini review: deleting the only test that kills a boundary mutant through
// a child binary must be reported as a weakened test. The previous test never
// sees the probe mutation, so the comparison has to use the real edit and
// export it to the previous test's go build.
func TestReviewV099WeakenedTestThroughDeletedChildBinaryTest(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a child binary")
	}
	dir := writeChildBinaryFixture(t, "func F(x int) bool { return x >= 10 }",
		"\tif F(5) {\n\t\tt.Fatal(\"5 allowed\")\n\t}", "10", "true")
	commitPRBase(t, dir)
	fixture(t, dir, "main_test.go", "package main\n\nimport \"testing\"\n\nfunc TestInProcess(t *testing.T) {\n\tif F(5) {\n\t\tt.Fatal(\"5 allowed\")\n\t}\n}\n")
	var warn bytes.Buffer
	report, err := Run(context.Background(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Since: "HEAD", Warn: &warn})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range report.Findings {
		if f.Status == "weakened-test" && f.Expression == "x >= 10" {
			return
		}
	}
	t.Fatalf("expected a weakened-test finding for x >= 10:\n%+v\n%s", report.Findings, warn.String())
}
