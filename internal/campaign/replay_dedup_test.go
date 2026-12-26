package campaign

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestAnalysisReplayDedup(t *testing.T) {
	// Serial execution keeps variable parallel timeout rechecks out of the count.
	checkAnalysisReplays(t, Config{Jobs: 1})
}

func TestFullComparisonReplayDedup(t *testing.T) {
	checkAnalysisReplays(t, Config{Jobs: 4, Full: true, Rules: []string{"boundary", "negation", "threshold", "margin", "condition-negation", "condition-constant", "integer-step", "source-operator:comparison"}})
}

func checkAnalysisReplays(t *testing.T, cfg Config) {
	if testing.Short() {
		t.Skip("two full mutation campaigns")
	}
	dir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	type verdict struct {
		Killed, Survived, Rejected, Incomplete int
		IDs                                    map[string][]string
	}
	runOne := func(disable bool) (verdict, int) {
		cfg.Dir, cfg.Patterns, cfg.KilledFindings = dir, []string{"./internal/analysis"}, true
		var cache *replayCache
		if !disable {
			cache = &replayCache{}
		}
		r, err := run(t.Context(), cfg, newPhaseClock(), cache)
		if err != nil || r.Interrupted || r.MutantsRun == 0 {
			t.Fatalf("campaign: %v, failure=%+v", err, r.BaselineFailure)
		}
		v := verdict{r.Killed, r.Survived, r.Rejected, r.Incomplete, map[string][]string{}}
		for _, f := range r.Findings {
			v.IDs[f.ID] = append(v.IDs[f.ID], f.Status)
		}
		t.Logf("disabled=%v replays=%d killed=%d survived=%d non_viable=%d incomplete=%d findings=%d", disable, r.Replays, r.Killed, r.Survived, r.Rejected, r.Incomplete, len(r.Findings))
		return v, r.Replays
	}
	a, before := runOne(true)
	b, after := runOne(false)
	// The default profile omits overlapping source operators and may
	// have no equivalent pairs. Full comparisons must save actual runs.
	if !reflect.DeepEqual(a, b) || after > before || cfg.Full && after == before {
		t.Errorf("equal=%v replays=%d -> %d", reflect.DeepEqual(a, b), before, after)
	}
}

func TestReplayObservedFeedback(t *testing.T) {
	bin := &consumer{pkg: "p", seen: map[int]analysis.Summary{0: {Flags: analysis.Equal}}}
	job := probeJob{site: &target.Site{Op: analysis.LT}, consumers: []*consumer{bin}, candidate: analysis.Candidate{Op: analysis.LE}}
	e := replayEntry{job: job, mode: selector(job.site, job.candidate), orders: []uint64{24 | analysis.Equal}}
	job.candidate.Op = analysis.GE
	mode := selector(job.site, job.candidate)
	if !e.matches(job, mode) {
		t.Fatal("equal inputs should match")
	}
	for _, flags := range []uint64{24, 24 | analysis.Equal | analysis.Less} {
		e.orders[0] = flags
		if e.matches(job, mode) {
			t.Fatalf("unsafe replay orders %d", flags)
		}
	}
	e.orders[0] = 24 | analysis.Equal
	bin.seen[0] = analysis.Summary{Flags: analysis.Greater}
	if e.matches(job, mode) {
		t.Fatal("baseline disagreement")
	}
	job.consumers = []*consumer{{pkg: "other"}}
	if e.matches(job, e.mode) {
		t.Fatal("different consumer")
	}
}

func TestReplayExclusions(t *testing.T) {
	job := probeJob{site: &target.Site{}, consumers: []*consumer{{pkg: "p"}}}
	for _, s := range []*session{
		{cfg: Config{VerifySurvivors: true}},
		{cfg: Config{Audit: 1}},
		{focus: &focusedRun{}},
		{subprocessTestedPkgs: map[string]bool{"p": true}},
		{collisions: &collisionLog{tests: map[string]bool{"TestX": true}}},
	} {
		s.replayCache = &replayCache{}
		if s.canShareReplay(job) {
			t.Error("unsafe session")
		}
	}
}

func TestReplayKillKeepsIdentityAndBlame(t *testing.T) {
	s := &session{cfg: Config{Jobs: 2}, replayCache: &replayCache{}}
	job := probeJob{site: &target.Site{Op: analysis.LT}, consumers: []*consumer{{pkg: "p"}}, candidate: analysis.Candidate{Op: analysis.GE}, finding: Finding{ID: "second", Rule: "condition-negation"}}
	first := jobResult{finding: Finding{ID: "first", Status: "killed", Tests: []string{"TestX/sub"}, Packages: []string{"p"}}, failedPkg: "p", runs: 1}
	e := replayEntry{job: job, mode: selector(job.site, job.candidate), result: first}
	s.replayCache.sites.Store(replayKey{failfast: true}, &replayGroup{entries: []replayEntry{e}})
	got := s.replay(context.Background(), job)
	if got.runs != 0 || got.failedPkg != "p" || got.finding.ID != "second" || got.finding.Rule != job.finding.Rule || !reflect.DeepEqual(got.accused(), first.accused()) {
		t.Fatalf("%+v", got)
	}
	_, kills, ok := s.selectRechecks([]sourceResult{probeResult(first), probeResult(got)})
	if !ok || len(kills) != 2 {
		t.Fatalf("rechecks %v", kills)
	}
	got.finding.Tests[0] = "changed"
	if first.finding.Tests[0] != "TestX/sub" {
		t.Fatal("shared tests")
	}
}

func TestShareableCommand(t *testing.T) {
	for _, kind := range []string{"passed", "failed"} {
		if !shareableCommand(commandResult{kind: kind}) {
			t.Fatal(kind)
		}
	}
	for _, r := range []commandResult{
		{kind: "failed", crashed: true}, {kind: "failed", signalKilled: true}, {kind: "failed", abnormalExit: true},
		{kind: "failed", deadlineExceeded: true}, {kind: "failed", testTimedOut: true}, {kind: "passed", stoppedHung: true},
		{kind: "timeout"}, {kind: "unstable"}, {kind: "build-error"}, {kind: "error"},
	} {
		if shareableCommand(r) {
			t.Errorf("shared %+v", r)
		}
	}
}
