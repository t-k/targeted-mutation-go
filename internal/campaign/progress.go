package campaign

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

const progressInterval = 5 * time.Second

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
}

func newProgressTracker(out io.Writer, phase string, scopedTotal, weakenedTotal int) *progressTracker {
	return &progressTracker{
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
	close(p.done)
	<-p.finished
}

func (p *progressTracker) loop() {
	defer close(p.finished)
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			fmt.Fprintln(p.out, p.formatLine())
		}
	}
}
