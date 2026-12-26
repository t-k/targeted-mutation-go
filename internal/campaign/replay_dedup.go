package campaign

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
)

func shareableCommand(run commandResult) bool {
	return (run.kind == "passed" || run.kind == "failed") && !run.crashed && !run.abnormalExit && !run.signalKilled && !run.deadlineExceeded && !run.testTimedOut && !run.stoppedHung
}

type replayCache struct{ sites sync.Map }
type replayKey struct {
	site      int
	run, skip string
	timeout   time.Duration
	failfast  bool
}
type replayGroup struct {
	sync.Mutex
	entries []replayEntry
}
type replayEntry struct {
	mode   string
	job    probeJob
	orders []uint64
	unsafe bool
	result jobResult
}

func (s *session) canShareReplay(job probeJob) bool {
	if s.replayCache == nil || s.focus != nil || s.cfg.VerifySurvivors || s.cfg.Audit != 0 || s.siteSubprocessTested(job.site) {
		return false
	}
	for _, bin := range job.consumers {
		if s.subprocessTestedPkgs[bin.pkg] {
			return false
		}
	}
	if s.collisions != nil {
		s.collisions.mu.Lock()
		defer s.collisions.mu.Unlock()
		if len(s.collisions.tests) > 0 || s.collisions.changed != 0 {
			return false
		}
	}
	return true
}

func (e *replayEntry) matches(job probeJob, mode string) bool {
	// Consumer identity also fixes the binary, inventory and execution order.
	if job.predicted != e.job.predicted || !slices.Equal(job.consumers, e.job.consumers) {
		return false
	}
	if mode == e.mode {
		return true
	}
	site := job.site
	if site.IsSchemata() || site.String {
		return false
	}
	a, b := e.job.candidate, job.candidate
	for _, bin := range job.consumers {
		if !analysis.SameOnObserved(site.Op, a, b, bin.seen[site.ID]) {
			return false
		}
	}
	for _, flags := range e.orders {
		// Replay records orders only. Cover every rank consistent with each
		// order, including values beyond the baseline extrema.
		seen := analysis.Summary{Flags: flags & (analysis.Less | analysis.Equal | analysis.Greater | analysis.Unordered), Below: ^uint64(0)}
		if seen.Flags == 0 {
			return false
		}
		if a.Shift != 0 || b.Shift != 0 {
			if site.Domain == nil {
				return false
			}
			p := site.Domain.Pivot
			if p > 0 {
				seen.Below = p - 1
			}
			if p < ^uint64(0) {
				seen.Above = p + 1
			}
		}
		if !analysis.SameOnObserved(site.Op, a, b, seen) {
			return false
		}
	}
	return true
}

func (c *replayCache) do(ctx context.Context, s *session, job probeJob, mode string) jobResult {
	key := replayKey{job.site.ID, s.cfg.TestRun, s.cfg.SkipTest, s.cfg.Timeout, mode != ""}
	v, _ := c.sites.LoadOrStore(key, &replayGroup{})
	g := v.(*replayGroup)
	// Published entries are immutable. Concurrent misses may replay independently.
	g.Lock()
	entries := g.entries
	g.Unlock()
	if ctx.Err() != nil {
		return jobResult{err: ctx.Err()}
	}
	for _, e := range entries {
		if e.matches(job, mode) {
			r := e.result
			r.runs = 0
			f := job.finding
			f.Evidence = "replayed"
			f.Packages = slices.Clone(r.finding.Packages)
			if r.finding.Status == "killed" {
				f.Status = "killed"
				f.Tests = slices.Clone(r.finding.Tests)
			} else if !job.predicted {
				f.Status = "assertion-gap"
			}
			r.finding = f
			return r
		}
	}
	e := replayEntry{job: job, mode: mode}
	r := s.executeReplay(ctx, job, mode, &e)
	if !e.unsafe && r.err == nil && ctx.Err() == nil && (r.finding.Status == "killed" || r.finding.Status == "assertion-gap" || job.predicted && (r.finding.Status == "input-gap" || r.finding.Status == "source-survivor")) {
		e.result = r
		e.result.finding.Tests = slices.Clone(r.finding.Tests)
		e.result.finding.Packages = slices.Clone(r.finding.Packages)
		g.Lock()
		g.entries = append(g.entries, e)
		g.Unlock()
	}
	return r
}
