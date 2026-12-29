package campaign

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestConfirmKillNeedsStandaloneControl(t *testing.T) {
	dir := parallelFixture(t, 1, `var ready bool
func TestSetup(t *testing.T){ ready=true }
func TestShared(t *testing.T){
 if !ready {f,_:=os.OpenFile("controls",os.O_CREATE|os.O_APPEND|os.O_WRONLY,0600); f.WriteString("x"); f.Close(); t.Fatal("missing setup")}
 f,err:=os.OpenFile("shared.lock",os.O_CREATE|os.O_EXCL,0600)
 if err!=nil{t.Fatal(err)}
 f.Close()
 os.Remove("shared.lock")
}
`)
	s, base := batchSession(t, dir)
	s.testPackages = s.packages
	pkg := s.packages[0].Path
	s.cfg.Jobs = 2
	s.collisions = &collisionLog{}
	s.controls = &focusControls{binaries: make(map[string]*consumer), results: make(map[string]controlResult)}
	bin, cleanup, err := s.unmutatedTestBinary(t.Context(), pkg)
	if err != nil || bin == nil {
		t.Fatal(err)
	}
	defer cleanup()
	s.consumers = []consumer{*bin}
	run := func(ss *session) sourceResult {
		out := ss.runBinaryOptions(t.Context(), bin, "", "", ss.cfg.TestRun, false)
		status := "source-survivor"
		if out.kind == "failed" {
			status = "killed"
		} else if out.kind != "passed" {
			t.Fatal(out.kind, out.detail)
		}
		return sourceResult{jobResult: jobResult{finding: Finding{Status: status, Tests: out.failed}, failedPkg: pkg}}
	}
	fixture(t, dir, "shared.lock", "busy")
	collision := run(s)
	if collision.finding.Status != "killed" {
		t.Fatal("missing collision")
	}
	if err := os.Remove(filepath.Join(dir, "shared.lock")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s.collisions = &collisionLog{}
		r := collision
		job := s.sourceRecheck(t.Context(), sourceJob{pkgPath: pkg}, nil, r, base)
		job.confirm, job.rerun = run, run
		if err := s.confirmKill(t.Context(), &r, job); err != nil || r.finding.Status != "source-survivor" {
			t.Fatalf("false kill: %v %+v", err, r)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "controls")); err != nil || string(data) != "x" {
		t.Fatalf("control count: %q %v", data, err)
	}
}

func TestInstrumentedFailureLines(t *testing.T) {
	dir := parallelFixture(t, 1, `func TestPass(t *testing.T){t.Log("not a failure")}
func TestBad(t *testing.T){ if Limit0(10) && os.Getenv("TMT_GO_TRACE")!="" {t.Fatal("instrumented failure detail")} }`)
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: 1})
	if err == nil || report.BaselineFailure == nil || report.BaselineFailure.Phase != "instrumented" || len(report.BaselineFailure.Packages) != 1 {
		t.Fatal(report, err)
	}
	lines := strings.Join(report.BaselineFailure.Packages[0].FailureLines, "\n")
	if !strings.Contains(lines, "instrumented failure detail") || strings.Contains(lines, "not a failure") {
		t.Fatalf("failure lines %q", lines)
	}
}

func TestAuditComparisonEdits(t *testing.T) {
	s := session{sources: []sourceJob{{edit: &target.Edit{Site: &target.Site{}}}}}
	for _, evidence := range []string{"observed", "replayed", "source-replay"} {
		f := Finding{Rule: "condition-constant", Status: "killed", Evidence: evidence}
		candidates := s.auditCandidates(nil, nil, []sourceResult{{jobResult: jobResult{finding: f}}})
		if (len(candidates) == 1) != (evidence != "source-replay") {
			t.Errorf("%s: %v", evidence, candidates)
		}
	}
}

func TestAuditDisagreementResume(t *testing.T) {
	dir := parallelFixture(t, 1, `func TestObserve(t *testing.T){ _=Limit0(9); _=Limit0(10) }`)
	path := filepath.Join(t.TempDir(), "checkpoint")
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Timeout: 20 * time.Second, Checkpoint: path, Rules: []string{"boundary"}, KilledFindings: true}
	initial, err := Run(t.Context(), cfg)
	if err != nil || initial.Survived != 1 {
		t.Fatal(initial, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(data, []byte("\n"))
	if len(lines) < 3 {
		t.Fatal(string(data))
	}
	lines[1] = bytes.ReplaceAll(lines[1], []byte(`"status":"assertion-gap"`), []byte(`"status":"killed"`))
	if err := os.WriteFile(path, bytes.Join(lines, []byte("\n")), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.Audit = 1
	audit, err := Run(t.Context(), cfg)
	if err != nil || audit.Audited != 1 || audit.Incomplete != 1 || audit.Killed != 0 || audit.Survived != 1 || verdictsByID(audit)[initial.Findings[0].ID] != "source-survivor" {
		t.Error(audit, err)
	}
	if _, _, err := checkpoint.ReadLatestWithMetadata[checkpointFinding](path); err != nil {
		t.Fatal(err)
	}
	saved, err := Run(t.Context(), Config{ReportOnly: true, Checkpoint: path, KilledFindings: true})
	if err != nil || saved.Killed != 0 || saved.Survived != 1 || saved.Incomplete != 1 {
		t.Error(saved, err)
	}
	cfg.Audit = 0
	cfg.RequireReached = true
	resumed, err := Run(t.Context(), cfg)
	if err != nil || resumed.Resumed != 0 || resumed.SourceRuns != 1 || resumed.Replays != 0 || resumed.Killed != 0 || resumed.Survived != 1 {
		t.Fatal(resumed, err)
	}
	reused, err := Run(t.Context(), cfg)
	if err != nil || reused.Resumed != 1 || reused.SourceRuns != 0 || reused.Survived != 1 {
		t.Error(reused, err)
	}
}

func TestProgressMeasuredETA(t *testing.T) {
	p := newProgressTracker(nil, "work", 12, 4)
	start := p.lastSample
	for range 3 {
		p.recordEvaluation(sourceResult{resumed: true}, false)
	}
	p.recordEvaluation(sourceResult{}, false) // shared replay
	if line := p.lineAt(start.Add(5 * time.Second)); strings.Contains(line, "ETA") {
		t.Fatal(line)
	}
	for range 2 {
		p.recordEvaluation(sourceResult{replays: 1}, true)
	}
	if line := p.lineAt(start.Add(10 * time.Second)); !strings.Contains(line, "ETA ~50s") {
		t.Fatal(line)
	}
	for range 6 {
		p.recordEvaluation(sourceResult{jobResult: jobResult{runs: 1}}, true)
	}
	// The EMA rises from 0.2 to 0.45 jobs/s. Four jobs take about 9s.
	if line := p.lineAt(start.Add(15 * time.Second)); !strings.Contains(line, "ETA ~9s") {
		t.Fatal(line)
	}
	for range 4 {
		p.record("killed")
	}
	if line := p.lineAt(start.Add(20 * time.Second)); strings.Contains(line, "ETA") {
		t.Fatal(line)
	}
}

func TestConfirmKillFailfastControl(t *testing.T) {
	dir := parallelFixture(t, 1, `func TestFlag(t *testing.T) {
 for _, arg := range os.Args {
  if arg == "-test.failfast" || arg == "-test.failfast=true" { t.Fatal("fails with failfast alone") }
 }
}`)
	s, base := batchSession(t, dir)
	s.testPackages = s.packages
	pkg := s.packages[0].Path
	s.controls = &focusControls{binaries: make(map[string]*consumer), results: make(map[string]controlResult)}
	for _, disabled := range []bool{true, false, true} {
		s.noFailfastPkgs = map[string]bool{pkg: disabled}
		s.collisions = &collisionLog{}
		r := sourceResult{jobResult: jobResult{finding: Finding{Status: "killed", Tests: []string{"TestFlag"}}, failedPkg: pkg}}
		job := s.sourceRecheck(t.Context(), sourceJob{pkgPath: pkg}, nil, r, base)
		job.confirm = func(*session) sourceResult { return r }
		job.rerun = func(*session) sourceResult {
			return sourceResult{jobResult: jobResult{finding: Finding{Status: "source-survivor"}}}
		}
		if err := s.confirmKill(t.Context(), &r, job); err != nil || (r.finding.Status == "killed") != disabled {
			t.Fatalf("disabled=%t: %v %+v", disabled, err, r)
		}
	}
	if len(s.controls.results) != 2 {
		t.Fatal("expected separate controls for both effective failfast settings")
	}
}

func TestConfirmKillPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "kill-confirm.tsv", "Control", "Signal", "Package", "Full") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			s := &session{cfg: Config{Jobs: 2}, collisions: &collisionLog{}}
			r := sourceResult{jobResult: jobResult{finding: Finding{Status: "killed", Tests: []string{"TestA"}}, failedPkg: "p"}}
			passed, signal := row[0] == "pass", row[1] == "yes"
			confirmed, reran := false, false
			job := recheckJob{
				control: func(string, []string, time.Duration) (time.Duration, bool) { return 0, passed },
				confirm: func(*session) sourceResult {
					confirmed = true
					result := r
					result.signalKilled = signal
					result.failedPkg = map[string]string{"same": "p", "other": "q", "unknown": ""}[row[2]]
					return result
				},
				rerun: func(serial *session) sourceResult {
					if serial.cfg.Jobs != 1 || serial.cfg.TestRun != "" {
						t.Fatal("expected full serial selection")
					}
					reran = true
					if row[3] != "survive" {
						full := r
						full.signalKilled = row[3] == "signal"
						return full
					}
					return sourceResult{jobResult: jobResult{finding: Finding{Status: "source-survivor"}}}
				},
			}
			narrowKill := passed && !signal && row[2] != "other"
			wantKill := narrowKill || row[3] == "killed"
			if err := s.confirmKill(t.Context(), &r, job); err != nil {
				t.Fatal(err)
			}
			if reran && row[3] == "signal" && (r.finding.Status != "error" || !r.signalKilled) {
				t.Fatalf("signal replay settled: %+v", r)
			}
			if confirmed != passed || reran == narrowKill || (r.finding.Status == "killed") != wantKill {
				t.Fatalf("confirmed=%t reran=%t status=%s", confirmed, reran, r.finding.Status)
			}
		})
	}
}

func TestConfirmKillFailfastPatternFallback(t *testing.T) {
	// Without a dependency map, source replay falls back to testPatterns.
	// An unrelated package must not turn off failfast for TestA.
	s := &session{
		cfg:            Config{Jobs: 2, Patterns: []string{"./..."}},
		testPackages:   []target.Package{{Path: "p"}, {Path: "other"}},
		noFailfastPkgs: map[string]bool{"other": true},
		collisions:     &collisionLog{},
	}
	r := sourceResult{jobResult: jobResult{finding: Finding{Status: "killed", Tests: []string{"TestA"}}, failedPkg: "p"}}
	job := recheckJob{
		control: passingControl,
		confirm: func(serial *session) sourceResult {
			if serial.useFailfastForPatterns(serial.testPatterns()) != s.useFailfast(r.failedPkg) {
				t.Errorf("source selection %v changes failfast", serial.testPatterns())
			}
			return r
		},
	}
	if err := s.confirmKill(t.Context(), &r, job); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedPreviousCandidate(t *testing.T) {
	site := &target.Site{File: "/repo/a.go", Op: analysis.GE, Left: "x", Right: "y", Expression: "x >= y", End: 6, Line: 1, StartLine: 1, EndLine: 1}
	j, err := checkpoint.Open[checkpointFinding](filepath.Join(t.TempDir(), "j"), "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	s := session{cfg: Config{Dir: "/repo", Comparison: "all"}, journal: j, sites: []*target.Site{site}, siteSources: map[string][]byte{site.File: []byte(site.Expression)}}
	probe := probeJob{site: site, candidate: analysis.Candidate{Kind: "boundary", Op: analysis.GT}}
	f := s.describe(probe, analysis.Summary{})
	f.Status = "source-survivor"
	if err := j.Invalidate(editGroup(f)); err != nil {
		t.Fatal(err)
	}
	job, ok := s.probeSourceJob(probe, f)
	if !ok || job.edit.Site != site {
		t.Error("lost original site")
	}
	for _, s.sources = range [][]sourceJob{nil, {job}} {
		got := s.previousCandidates([]Finding{f}, target.Scope{}, [][]*consumer{{{pkg: "p"}}}, false)
		if len(got) != 1 || got[0].probe != nil || got[0].source == nil || got[0].finding.ID != f.ID {
			t.Errorf("sources=%d, got %+v", len(s.sources), got)
		}
	}
}

func TestSourceControlModeAndTimeout(t *testing.T) {
	dir := parallelFixture(t, 1, `var ready bool
func TestSetup(t *testing.T){ready=true}
func TestMode(t *testing.T){
 for _,a:=range os.Args {
  if !ready && (a=="-test.paniconexit0" || a=="-test.timeout=11s") { t.Fatal("requires setup") }
 }
}`)
	s, base := batchSession(t, dir)
	s.testPackages = s.packages
	pkg := s.packages[0].Path
	s.controls = &focusControls{binaries: make(map[string]*consumer), results: make(map[string]controlResult)}
	r := sourceResult{jobResult: jobResult{finding: Finding{Status: "killed", Tests: []string{"TestMode"}}, failedPkg: pkg}}
	binary := s.probeRecheck(t.Context(), probeJob{site: &target.Site{}}, r, base).control
	source := s.sourceRecheck(t.Context(), sourceJob{pkgPath: pkg}, nil, r, base).control
	for _, test := range []struct {
		control focusControl
		limit   time.Duration
		pass    bool
	}{{binary, 10, true}, {source, 10, false}, {binary, 11, false}, {binary, 10, true}} {
		if _, ok := test.control(pkg, r.finding.Tests, test.limit*time.Second); ok != test.pass {
			t.Errorf("limit=%ds got %v want %v", test.limit, ok, test.pass)
		}
	}
}

func TestAuditCorrectionsHiddenAndVisible(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	j, err := checkpoint.Open[checkpointFinding](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	s := session{journal: j, auditCorrections: map[string]Finding{
		"a": {ID: "a", Status: "source-survivor"},
		"b": {ID: "b", Status: "killed"},
	}}
	observed := []Finding{{ID: "a", Status: "killed", Detail: timeoutKillDetail}, {ID: "b", Status: "input-gap"}}
	var report Report
	for _, f := range observed {
		s.recordFinding(&report, f, false)
	}
	s.applyAuditCorrections(&report, observed)
	report.Reconcile()
	if report.Killed != 1 || report.Survived != 1 || report.TimedOut != 0 || len(report.Findings) != 1 || report.Findings[0].ID != "a" || len(s.hiddenFindings) != 1 || s.hiddenFindings[0].ID != "b" || observed[0].Status != "source-survivor" || observed[1].Status != "killed" {
		t.Fatal(report, s.hiddenFindings, observed)
	}
}

func TestSignalDuringFullReplayReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	j, err := checkpoint.Open[checkpointFinding](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	s := session{journal: j, collisions: &collisionLog{}}
	f := Finding{ID: "x", Status: "killed", Tests: []string{"TestA"}}
	r := sourceResult{jobResult: jobResult{finding: f}}
	job := recheckJob{finding: f, rerun: func(*session) sourceResult {
		return sourceResult{jobResult: jobResult{finding: f, signalKilled: true}}
	}}
	if err := s.rerunSerially(t.Context(), &r, job); err != nil {
		t.Fatal(err)
	}
	var report Report
	s.recordFinding(&report, r.finding, false)
	if err := s.finish(&report, finishOptions{}); err != nil {
		t.Fatal(err)
	}
	saved, err := Run(t.Context(), Config{Checkpoint: path, ReportOnly: true, KilledFindings: true})
	if err != nil || report.Incomplete != 1 || report.Killed != 0 || saved.Incomplete != 1 || saved.Killed != 0 || s.hasCachedEdit(f, nil, nil) {
		t.Fatal(report, saved, err)
	}
}

func TestSignalDuringFullReplayPreservesDiagnostic(t *testing.T) {
	r := jobResult{finding: Finding{Status: "error", Detail: "possibly out of memory"}, signalKilled: true}
	r.rejectSignal()
	if r.finding.Status != "error" || r.finding.Detail != "possibly out of memory" {
		t.Fatal(r.finding)
	}
}

func TestAuditSignalAfterFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a shell script")
	}
	dir := t.TempDir()
	const script = `#!/bin/sh
echo '{"Action":"run","Package":"p","Test":"TestA"}'
if [ "$PANIC_LOG" = yes ]; then
  echo '{"Action":"output","Package":"p","Test":"TestA","Output":"panic: example from a log"}'
fi
echo '{"Action":"fail","Package":"p","Test":"TestA"}'
echo '{"Action":"output","Package":"p","Output":"signal: killed"}'
echo '{"Action":"fail","Package":"p"}'
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	j, err := checkpoint.Open[checkpointFinding](filepath.Join(dir, "checkpoint"), "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	s := session{journal: j, cfg: Config{Dir: dir, Jobs: 1, Patterns: []string{"p"}, Timeout: time.Minute, BuildTimeout: time.Minute}, scratch: dir}
	for _, status := range []string{"killed", "assertion-gap"} {
		if status == "assertion-gap" {
			t.Setenv("PANIC_LOG", "yes")
		}
		f := Finding{ID: status, File: "x.go", Status: status}
		job := sourceJob{finding: f, pkgPath: "p", replacement: target.Replacement{Path: filepath.Join(dir, "x.go"), Data: []byte("package p")}}
		var report Report
		if err := s.auditProbes(t.Context(), &report, []auditCandidate{{finding: f, job: job}}, commandResult{}); err != nil {
			t.Fatal(err)
		}
		if report.Incomplete != 1 || len(report.Findings) != 1 || report.Findings[0].Status != "not-evaluated" || !strings.Contains(report.Findings[0].Detail, "signal") || s.requiresIndividual(f) {
			t.Errorf("%s: %+v", status, report.Findings)
		}
	}

	t.Setenv("PANIC_LOG", "no")
	f := Finding{ID: "resume", File: "x.go"}
	if err := j.Invalidate(editGroup(f)); err != nil {
		t.Fatal(err)
	}
	job := sourceJob{finding: f, pkgPath: "p", edit: &target.Edit{Site: &target.Site{}, File: filepath.Join(dir, "x.go"), After: "package p"}}
	r := s.runSourceComparison(t.Context(), job, nil, commandResult{})
	if r.err != nil || !r.signalKilled || r.finding.Status != "error" {
		t.Fatalf("resumed: %+v", r)
	}
}

func TestSignalDirectAfterPanicLog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX signals")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "run")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 'panic: example from a log'\nkill -KILL $$\n"), 0700); err != nil {
		t.Fatal(err)
	}
	r := runCommand(t.Context(), time.Minute, dir, nil, path)
	if !r.signalKilled || r.kind != "error" {
		t.Fatalf("signal=%t, kind=%s, detail=%s", r.signalKilled, r.kind, r.detail)
	}
}

func TestReplayExitPICT(t *testing.T) {
	for _, status := range []string{"error", "unstable"} {
		r := jobResult{finding: Finding{Status: status}, deadlineExceeded: true, activatedChanged: true}
		if probeTimeoutIsKill(r) || sourceTimeoutIsKill(r) {
			t.Errorf("promoted %s at deadline", status)
		}
	}
	for _, row := range loadPICTTable(t, "replay-exit.tsv", "Mode", "Signal", "Deadline", "Changed") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			r := jobResult{finding: Finding{Status: "timeout"}, signalKilled: row[1] == "external", deadlineExceeded: row[2] == "met", activatedChanged: row[3] == "yes"}
			confirm := sourceTimeoutIsKill
			if row[0] == "probe" {
				confirm = probeTimeoutIsKill
			}
			want := row[1] == "none" && row[2] == "met" && (row[0] == "source" || row[3] == "yes")
			if confirm(r) != want {
				t.Errorf("timeout kill = %t, want %t", confirm(r), want)
			}
		})
	}
}

func TestReplayOwnDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX signals")
	}
	for _, script := range []string{"exec sleep 10", "trap '' TERM; exec sleep 10"} {
		r := runCommandGrace(t.Context(), 200*time.Millisecond, 50*time.Millisecond, t.TempDir(), cleanEnv(), "/bin/sh", "-c", script)
		if r.kind != "timeout" || !r.deadlineExceeded || r.signalKilled {
			t.Errorf("kind=%s deadline=%v signal=%v", r.kind, r.deadlineExceeded, r.signalKilled)
		}
	}
}

func TestReplayPackageCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a shell")
	}
	for _, tc := range []struct {
		marker, pkg, code, kind string
		signal                  bool
	}{
		{"FAIL", "p", "1", "failed", false},
		{"PASS", "p", "0", "passed", false},
		{"", "p", "0", "passed", false},
		{"FAIL", "q", "1", "failed", true},
		{"", "p", "1", "failed", true},
	} {
		script := `printf '%s\n' '{"Action":"fail","Package":"p","Test":"TestA"}'
printf '%s\n' '{"Action":"output","Package":"p","Output":"` + tc.marker + `\n"}'
printf '%s\n' '{"Action":"output","Package":"` + tc.pkg + `","Output":"server stopped: signal: killed\n"}'
exit ` + tc.code
		r := runCommand(t.Context(), time.Minute, t.TempDir(), cleanEnv(), "sh", "-c", script)
		if r.kind != tc.kind || r.signalKilled != tc.signal {
			t.Errorf("%+v: kind=%s signal=%v", tc, r.kind, r.signalKilled)
		}
	}
}

func TestReplayExternalSignalMixedFailures(t *testing.T) {
	s := session{cfg: Config{Jobs: 1}}
	base := commandResult{packages: map[string]string{"p": "pass"}}
	run := commandResult{kind: "build-error", packages: map[string]string{"extra": "fail"}, failed: []string{"TestA"}, signalKilled: true}
	if r := s.sourceVerdict(jobResult{}, sourceJob{}, base, run, nil, time.Second); r.finding.Status != "error" || !r.signalKilled {
		t.Fatalf("mixed build failure: %+v", r)
	}
}

func TestReplaySourceComparisonSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a shell")
	}
	dir := t.TempDir()
	const script = `#!/bin/sh
echo '{"Action":"run","Package":"p","Test":"TestA"}'
echo '{"Action":"output","Package":"p","Output":"panic: test timed out after 1ns"}'
echo '{"Action":"output","Package":"p","Output":"signal: killed"}'
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	s := session{cfg: Config{Dir: dir, Jobs: 1, Patterns: []string{"p"}, Timeout: time.Nanosecond, BuildTimeout: time.Minute, TimeoutRecheck: TimeoutRecheckSerial}, scratch: dir}
	job := sourceJob{edit: &target.Edit{Site: &target.Site{}, File: filepath.Join(dir, "x.go"), After: "package p"}}
	r := s.runSourceComparison(t.Context(), job, nil, commandResult{})
	if r.err != nil || !r.signalKilled || r.finding.Status != "error" || r.timedOutKilled {
		t.Fatalf("signal at deadline: %+v", r)
	}
}

func TestAuditSourceFocusControl(t *testing.T) {
	dir := parallelFixture(t, 1, `var ready bool
func TestSetup(t *testing.T){ready=true}
func TestMode(t *testing.T){
 if !ready { for _,a:=range os.Args { if a=="-test.paniconexit0" { time.Sleep(time.Second) } } }
}`)
	s, base := batchSession(t, dir)
	s.cfg.TimeoutRecheck = TimeoutRecheckSerial
	pkg := s.packages[0].Path
	s.controls = &focusControls{binaries: make(map[string]*consumer), results: make(map[string]controlResult)}
	file := filepath.Join(dir, "limit.go")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	f := Finding{ID: "focus", File: "limit.go", Status: "killed", Tests: []string{"TestMode"}}
	job := sourceJob{finding: f, pkgPath: pkg, replacement: target.Replacement{Path: file, Data: data}}
	focus := &focusedRun{pkg: pkg, pattern: exactTestsPattern(f.Tests), limit: 200 * time.Millisecond}
	var report Report
	if err := s.auditProbes(t.Context(), &report, []auditCandidate{{finding: f, job: job, focus: focus}}, base); err != nil {
		t.Fatal(err)
	}
	if report.SourceRuns != 1 || s.auditCorrections[f.ID].Status != "source-survivor" || len(s.controls.results) != 1 {
		t.Fatalf("runs=%d correction=%+v controls=%v", report.SourceRuns, s.auditCorrections, s.controls.results)
	}
}

func TestSourceControlReuse(t *testing.T) {
	dir := parallelFixture(t, 1, `func TestFast(t *testing.T){f,err:=os.OpenFile("calls",os.O_APPEND|os.O_CREATE|os.O_WRONLY,0600); if err!=nil {t.Fatal(err)}; defer f.Close(); f.WriteString("x")}`)
	fixture(t, dir, "second.go", "package shared\n")
	s, base := batchSession(t, dir)
	pkg := s.packages[0].Path
	s.controls = &focusControls{results: make(map[string]controlResult)}
	for _, name := range []string{"limit.go", "second.go"} {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		job := sourceJob{edit: &target.Edit{File: path}, source: data, pkgPath: pkg}
		for _, inventory := range []map[string][]string{base.inventory, nil} {
			if _, ok := s.serialControl(t.Context(), inventory, &job)(pkg, []string{"TestFast"}, s.cfg.Timeout); !ok {
				t.Errorf("control not reused for %s", name)
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || string(data) != "xx" {
		t.Fatalf("want baseline and one control, got %q, err=%v", data, err)
	}
}

func TestReportOnlyAfterAuditInvalidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal")
	j, err := checkpoint.Open[checkpointFinding](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	f := Finding{ID: "x", Status: "killed", File: "x.go", Line: 1}
	key := editGroup(f) + ":probe"
	item := checkpointFinding{Finding: f}
	if err := j.Put(key, item); err != nil {
		t.Fatal(err)
	}
	if err := j.PublishFinalWithMeta([]struct {
		Key    string
		Result checkpointFinding
	}{{key, item}}, map[string]string{"complete": "true"}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = checkpoint.Open[checkpointFinding](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Touch(key); err != nil {
		t.Fatal(err)
	}
	if err := j.Invalidate(editGroup(f)); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	report, err := Run(t.Context(), Config{Dir: dir, Checkpoint: path, ReportOnly: true, KilledFindings: true})
	if err != nil || !report.Interrupted || report.Incomplete == 0 {
		t.Fatal(report, err)
	}
}
