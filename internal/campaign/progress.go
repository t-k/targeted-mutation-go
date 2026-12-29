package campaign

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const progressInterval = 5 * time.Second

func estimatePhaseDuration(count, jobs int, perJob time.Duration) time.Duration {
	if count <= 0 || perJob <= 0 {
		return 0
	}
	if jobs <= 0 {
		jobs = 1
	}
	waves := (count + jobs - 1) / jobs
	return time.Duration(waves) * perJob
}

func estimateVariablePhaseDuration(costs []time.Duration, jobs int) time.Duration {
	if len(costs) == 0 {
		return 0
	}
	if jobs <= 0 {
		jobs = 1
	}
	if jobs == 1 || len(costs) == 1 {
		var total time.Duration
		for _, c := range costs {
			if c > 0 {
				total += c
			}
		}
		return total
	}
	workers := make([]time.Duration, min(jobs, len(costs)))
	for _, c := range costs {
		if c <= 0 {
			continue
		}
		minIdx := 0
		for i := 1; i < len(workers); i++ {
			if workers[i] < workers[minIdx] {
				minIdx = i
			}
		}
		workers[minIdx] += c
	}
	var makespan time.Duration
	for _, w := range workers {
		if w > makespan {
			makespan = w
		}
	}
	return makespan
}

func formatETA(d time.Duration) string {
	if d < time.Second {
		return "<1s"
	}
	rounded := d.Round(time.Second)
	if rounded < time.Minute {
		return fmt.Sprintf("%ds", int(rounded/time.Second))
	}
	if rounded < time.Hour {
		mins := int(rounded / time.Minute)
		secs := int((rounded % time.Minute) / time.Second)
		if secs == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm%02ds", mins, secs)
	}
	roundedMin := d.Round(time.Minute)
	hours := int(roundedMin / time.Hour)
	mins := int((roundedMin % time.Hour) / time.Minute)
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%02dm", hours, mins)
}

func formatEvaluationETA(probeCount, sourceCount, jobs int, probePerJob, sourcePerJob, baselineElapsed time.Duration) string {
	if probePerJob <= 0 {
		probePerJob = baselineElapsed
	}
	if sourcePerJob <= 0 {
		sourcePerJob = baselineElapsed
	}
	est := estimatePhaseDuration(probeCount, jobs, probePerJob) +
		estimatePhaseDuration(sourceCount, jobs, sourcePerJob)
	return formatEvaluationETALine(probeCount, sourceCount, jobs, est, baselineElapsed, false)
}

func formatEvaluationETALine(probeCount, sourceCount, jobs int, est, baselineElapsed time.Duration, weakenedFollows bool) string {
	total := probeCount + sourceCount
	if total <= 0 {
		return ""
	}
	if jobs <= 0 {
		jobs = 1
	}
	var breakdown string
	switch {
	case probeCount > 0 && sourceCount > 0:
		breakdown = fmt.Sprintf("%d probe replay(s) + %d source mutation(s)", probeCount, sourceCount)
	case probeCount > 0:
		breakdown = fmt.Sprintf("%d probe replay(s)", probeCount)
	default:
		breakdown = fmt.Sprintf("%d source mutation(s)", sourceCount)
	}
	baseLabel := baselineElapsed.Round(time.Millisecond)
	if baseLabel <= 0 && baselineElapsed > 0 {
		baseLabel = time.Millisecond
	}
	suffix := ""
	if weakenedFollows {
		suffix = "; weakened-test comparison follows"
	}
	return fmt.Sprintf("tmt: estimating ~%s for %d candidate(s) (%s, %d job(s), baseline %s%s)",
		formatETA(est), total, breakdown, jobs, baseLabel, suffix)
}

type progressCounters struct {
	completed  atomic.Int64
	killed     atomic.Int64
	survived   atomic.Int64
	nonViable  atomic.Int64
	incomplete atomic.Int64
}

func (c *progressCounters) add(status string) {
	switch status {
	case "killed":
		c.killed.Add(1)
	case "non-viable":
		c.nonViable.Add(1)
	case "input-gap", "assertion-gap", "source-survivor", "untested-change", "weakened-test":
		c.survived.Add(1)
	case "":
	default:
		c.incomplete.Add(1)
	}
	c.completed.Add(1)
}

type progressTracker struct {
	measured atomic.Int64
	// Only the ticker goroutine updates the moving average.
	lastSample    time.Time
	lastCount     int64
	rate          float64
	out           io.Writer
	phase         string
	total         int
	scopedTotal   int
	weakenedTotal int
	all           progressCounters
	scoped        progressCounters
	weakened      progressCounters
	done          chan struct{}
	finished      chan struct{}
	stopOnce      sync.Once
}

func newProgressTracker(out io.Writer, phase string, scopedTotal, weakenedTotal int) *progressTracker {
	return &progressTracker{
		lastSample:    time.Now(),
		out:           out,
		phase:         phase,
		total:         scopedTotal + weakenedTotal,
		scopedTotal:   scopedTotal,
		weakenedTotal: weakenedTotal,
		done:          make(chan struct{}),
		finished:      make(chan struct{}),
	}
}

func startProgress(out io.Writer, phase string, total int) *progressTracker {
	return startSplitProgress(out, phase, total, 0)
}

func startSplitProgress(out io.Writer, phase string, scopedTotal, weakenedTotal int) *progressTracker {
	if out == nil || scopedTotal+weakenedTotal <= 0 {
		return nil
	}
	p := newProgressTracker(out, phase, scopedTotal, weakenedTotal)
	go p.loop()
	return p
}

func (p *progressTracker) record(status string) {
	p.recordScoped(status, true)
	if p != nil {
		p.measured.Add(1)
	}
}

func (p *progressTracker) recordEvaluation(res sourceResult, inScope bool) {
	p.recordScoped(res.finding.Status, inScope)
	// Checkpoint hits and shared probe replays cost no new test runs.
	if p != nil && !res.resumed && (res.runs > 0 || res.replays > 0) {
		p.measured.Add(1)
	}
}

func (p *progressTracker) lineAt(now time.Time) string {
	line := p.formatLine()
	completed := p.measured.Load()
	// Include the wait for the first real completion in the initial rate.
	if completed == 0 {
		return line
	}
	if elapsed := now.Sub(p.lastSample).Seconds(); elapsed > 0 {
		sample := float64(completed-p.lastCount) / elapsed
		if p.rate == 0 {
			p.rate = sample
		} else {
			p.rate += 0.25 * (sample - p.rate)
		}
		p.lastCount, p.lastSample = completed, now
	}
	remaining := int64(p.total) - p.all.completed.Load()
	if remaining > 0 && p.rate > 0 {
		eta := float64(remaining) / p.rate * float64(time.Second)
		if eta < float64(1<<63) {
			line += "; ETA ~" + formatETA(time.Duration(eta))
		}
	}
	return line
}

func (p *progressTracker) recordScoped(status string, inScope bool) {
	if p == nil {
		return
	}
	p.all.add(status)
	if inScope || p.weakenedTotal == 0 {
		p.scoped.add(status)
	} else {
		p.weakened.add(status)
	}
}

func (p *progressTracker) formatLine() string {
	if p == nil {
		return ""
	}
	if p.weakenedTotal > 0 {
		return fmt.Sprintf("tmt: %s: %d/%d completed (scoped %d/%d: %d killed, %d survived, %d non-viable, %d pending/incomplete; weakened-test checks %d/%d: %d killed, %d survived, %d non-viable, %d pending/incomplete)",
			p.phase,
			p.all.completed.Load(),
			p.total,
			p.scoped.completed.Load(),
			p.scopedTotal,
			p.scoped.killed.Load(),
			p.scoped.survived.Load(),
			p.scoped.nonViable.Load(),
			p.scoped.incomplete.Load(),
			p.weakened.completed.Load(),
			p.weakenedTotal,
			p.weakened.killed.Load(),
			p.weakened.survived.Load(),
			p.weakened.nonViable.Load(),
			p.weakened.incomplete.Load(),
		)
	}
	return fmt.Sprintf("tmt: %s: %d/%d completed (%d killed, %d survived, %d non-viable, %d pending/incomplete)",
		p.phase,
		p.all.completed.Load(),
		p.total,
		p.all.killed.Load(),
		p.all.survived.Load(),
		p.all.nonViable.Load(),
		p.all.incomplete.Load(),
	)
}

func (p *progressTracker) stop() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.done)
		<-p.finished
	})
}

func (p *progressTracker) loop() {
	defer close(p.finished)
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case now := <-ticker.C:
			fmt.Fprintln(p.out, p.lineAt(now))
		}
	}
}
