package campaign

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestBatchControl(t *testing.T) {
	for _, r := range []commandResult{{kind: "passed", events: []string{"TestA"}}, {kind: "failed", events: []string{"TestA"}}, {kind: "passed", events: []string{"TestB"}}} {
		if batchControlOK(r, []string{"TestA"}) != (r.kind == "passed" && r.events[0] == "TestA") {
			t.Fatal(r)
		}
	}
}

func batchSession(t *testing.T, dir string) (*session, commandResult) {
	t.Helper()
	pkgs, err := target.Discover(t.Context(), dir, []string{"."}, "", nil, target.Discovery{Full: true})
	if err != nil || len(pkgs) != 1 {
		t.Fatalf("discover: %v (%d packages)", err, len(pkgs))
	}
	pkg := pkgs[0]
	s := &session{packages: pkgs, scratch: t.TempDir(), env: goEnvironment{GOROOT: runtime.GOROOT()}, cfg: Config{Dir: dir, Jobs: 1, Timeout: 30 * time.Second, BuildTimeout: time.Minute, Full: true}, testPkgsForTarget: map[string][]string{pkg.Path: {pkg.Path}}}
	base := s.goTest(t.Context(), "", ".")
	if base.kind != "passed" {
		t.Fatal(base.detail)
	}
	return s, base
}

func TestBatchIsolation(t *testing.T) {
	dir := t.TempDir()
	src := "package sample\nvar os int\nfunc F(tmtBatchMutantID int)(n int){ x:=42; n=x; return }\n"
	for file, data := range map[string]string{"go.mod": "module example.org/sample\n\ngo 1.26\n", "x.go": src, "x_test.go": `package sample
import ("testing"; sys "os"; "time")
func TestF(t *testing.T){
 if sys.Getenv("TMT_GO_BATCH_MUTANT")=="2" && sys.Getenv("BATCH_TIMEOUT_TEST")=="yes"{time.Sleep(5*time.Second)}
 if F(0)!=42 {t.Error(F(0))}}
`} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, base := batchSession(t, dir)
	pkg := s.packages[0].Path
	for _, after := range []string{"x+1", "0", "x+0"} {
		i := strings.Index(src, "n=x") + 2
		e := &target.Edit{File: filepath.Join(dir, "x.go"), Start: i, End: i + 1, After: after}
		s.sources = append(s.sources, sourceJob{edit: e, pkgPath: pkg, source: []byte(src)})
	}
	s.cfg.SourceOnly = true
	if c, n := s.sourceBatch(t.Context(), s.sources[0], base); n != 0 || c.bin != nil {
		t.Fatal("source-only used batch")
	}
	s.cfg.SourceOnly = false
	s.subprocessTestedPkgs = map[string]bool{pkg: true}
	if c, n := s.sourceBatch(t.Context(), s.sources[0], base); n != 0 || c.bin != nil {
		t.Fatal("subprocess used batch")
	}
	delete(s.subprocessTestedPkgs, pkg)
	s.cfg.TestRun = "TestF"
	if c, n := s.sourceBatch(t.Context(), s.sources[0], base); c.bin != nil || n != 0 {
		t.Fatal("built narrowed batch")
	}
	s.cfg.TestRun = ""
	s.runCtx = t.Context()
	short, cancel := context.WithCancel(t.Context())
	cancel()
	completed := make([]sourceResult, len(s.sources))
	for i, j := range s.sources {
		c, n := s.sourceBatch(short, j, base)
		if (c.bin == nil) != (i == 1) || i == 0 && n != 3 || i != 0 && n != 0 {
			t.Fatalf("case %d: %+v builds=%d", i, c, n)
		}
		got := s.runSourceCounted(t.Context(), j, base)
		completed[i] = got
		if (got.replays == 1) != (i != 1) {
			t.Fatal(got.replays)
		}
		want := s.runIndividualSource(t.Context(), j, base)
		if got.finding.Status != want.finding.Status || got.finding.Status != []string{"killed", "killed", "source-survivor"}[i] {
			t.Fatalf("%d: %+v vs %+v", i, got, want)
		}
	}
	sample := s.auditCandidates(nil, nil, completed)
	var report Report
	if err := s.auditProbes(t.Context(), &report, sample, base); err != nil || report.Audited != 2 || report.SourceRuns != 2 || len(report.Findings) != 0 {
		t.Fatal(err, report)
	}
	t.Run("resumed disagreement", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "journal")
		resumed := *s
		open := func() {
			j, err := checkpoint.Open[checkpointFinding](path, "audit")
			if err != nil {
				t.Fatal(err)
			}
			resumed.journal = j
		}
		open()
		wrong := completed[0]
		wrong.finding.Status = "source-survivor"
		f := s.sources[0].finding
		if saved := resumed.cachedEdit(f, nil, nil, func() sourceResult { return wrong }); saved.err != nil {
			t.Fatal(saved.err)
		}
		if err := resumed.journal.Close(); err != nil {
			t.Fatal(err)
		}
		open()
		defer resumed.journal.Close()
		restored := resumed.cachedEdit(f, nil, nil, func() sourceResult { t.Fatal("cache miss"); return sourceResult{} })
		resumed.sources = s.sources[:1]
		candidates := resumed.auditCandidates(nil, nil, []sourceResult{restored})
		var r Report
		if err := resumed.auditProbes(t.Context(), &r, candidates, base); err != nil || r.Audited != 1 || len(r.Findings) != 1 || r.Findings[0].Status != "audit-disagreement" || r.Findings[0].Detail != "batch verdict source-survivor, source verdict killed" {
			t.Fatal(err, r)
		}
	})
	t.Setenv("BATCH_TIMEOUT_TEST", "yes")
	s.cfg.Timeout = time.Second
	got := s.runSourceCounted(t.Context(), s.sources[2], base)
	if got.replays != 1 || got.runs != 1 || got.finding.Status != "source-survivor" {
		t.Fatalf("timeout fallback: %+v", got)
	}
	s.cfg.Timeout = 30 * time.Second
	base.inventory[pkg] = []string{"different"}
	if plan := s.buildBatch(t.Context(), pkg, base); len(plan.cases) != 0 {
		t.Fatal("accepted inventory mismatch")
	}
}

func TestBatchAnalysisCapacity(t *testing.T) {
	if testing.Short() {
		t.Skip("build the analysis package")
	}
	dir, err := filepath.Abs("../analysis")
	if err != nil {
		t.Fatal(err)
	}
	s, base := batchSession(t, dir)
	p := s.packages[0]
	for _, f := range p.Files {
		for i := range f.Edits {
			e := &f.Edits[i]
			if e.Site == nil && e.StaticNonViable() == "" {
				s.sources = append(s.sources, sourceJob{source: f.Data, edit: e, pkgPath: p.Path})
			}
		}
	}
	plan := s.buildBatch(t.Context(), p.Path, base)
	t.Logf("%d/%d edits batched in %d builds", len(plan.cases), len(s.sources), plan.builds)
	if len(plan.cases)-plan.builds < len(s.sources)/2 {
		t.Fatal("less than half of the individual builds saved")
	}
}

// Reserve the helper path with a build-excluded file for the individual replay
// oracle. Both campaigns then discover exactly the same rules and probe sites.
func TestBatchAnalysisFullParity(t *testing.T) {
	skipSlowInShort(t)
	root := t.TempDir()
	write := func(path string, data []byte) {
		t.Helper()
		name := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", []byte("module example.org/parity\n\ngo 1.26\n"))
	for _, path := range []string{"internal/analysis/analysis.go", "internal/analysis/analysis_test.go", "verification/pict/threshold.tsv"} {
		data, err := os.ReadFile(filepath.Join("../..", path))
		if err != nil {
			t.Fatal(err)
		}
		write(path, data)
	}
	run := func() Report {
		t.Helper()
		r, err := Run(t.Context(), Config{Dir: root, Patterns: []string{"./internal/analysis"}, Full: true, Jobs: min(8, runtime.GOMAXPROCS(0)), KilledFindings: true})
		if err != nil || r.Incomplete != 0 || r.Interrupted {
			t.Fatalf("campaign: %v incomplete=%d interrupted=%t", err, r.Incomplete, r.Interrupted)
		}
		t.Logf("killed=%d survived=%d non_viable=%d incomplete=%d source_runs=%d", r.Killed, r.Survived, r.Rejected, r.Incomplete, r.SourceRuns)
		return r
	}
	got := run()
	write("internal/analysis/0-tmtgo-batch.go", []byte("//go:build ignore\n\npackage analysis\n"))
	want := run()
	if got.Killed != want.Killed || got.Survived != want.Survived || got.Rejected != want.Rejected || got.SourceRuns*2 >= want.SourceRuns {
		t.Fatal("batch changed verdict totals or saved fewer than half the builds")
	}
	statuses := func(r Report) map[string]string {
		m := map[string]string{}
		for _, f := range r.Findings {
			m[f.ID] = f.Status
		}
		return m
	}
	if !maps.Equal(statuses(got), statuses(want)) {
		t.Fatal("per-mutant verdict mismatch")
	}
}

func TestBatchEnvironment(t *testing.T) {
	if got := cleanEnvFrom([]string{"TMT_GO_BATCH_MUTANT=42", "tmt_go_batch_mutant=3"}, true); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestEmptyAuditWarning(t *testing.T) {
	var w strings.Builder
	s := session{cfg: Config{Warn: &w, Audit: 3}}
	if err := s.auditProbes(t.Context(), &Report{}, nil, commandResult{}); err != nil || w.String() != "note: --audit 3 matched 0 auditable candidate(s)\n" {
		t.Fatal(err, w.String())
	}
}
