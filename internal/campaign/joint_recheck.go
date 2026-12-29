package campaign

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"
)

// The values of --timeout-recheck.
const (
	TimeoutRecheckSerial = "serial" // confirm every timeout in a run of its own
	TimeoutRecheckJoint  = "joint"  // confirm several timeouts side by side first
	TimeoutRecheckNone   = "none"   // report parallel timeouts as unconfirmed
)

// ValidTimeoutRecheck reports whether mode is a value of --timeout-recheck.
func ValidTimeoutRecheck(mode string) bool {
	return mode == TimeoutRecheckSerial || mode == TimeoutRecheckJoint || mode == TimeoutRecheckNone
}

// rechecksTimeouts reports whether parallel timeouts are confirmed at all.
func (cfg Config) rechecksTimeouts() bool {
	return cfg.TimeoutRecheck == TimeoutRecheckSerial || cfg.TimeoutRecheck == TimeoutRecheckJoint
}

// A mutant that hangs takes the whole time limit again when its timeout is
// confirmed, so confirming one after another dominates campaigns with several of
// them. With --timeout-recheck joint, confirmTimeoutsTogether reruns them side by
// side with jointSlowdown times the limit, next to a control: the tests without a
// mutant, again and again. If the load of the machine slows the control down, the joint
// run confirms nothing.
//
// This makes false kills by load rarer, but does not rule them out: the control only
// shows load that slows its own work. Tests that mostly wait, for example for I/O, keep
// their speed while a mutant that computes gets too little of the processors. Mutants
// can also wait for each other in ways the control never sees, such as a lock that only
// the mutated branch takes. That is why the default does not use joint runs, and why a
// kill confirmed here is never saved as a result that later runs reuse. Only the report
// of this run rests on it, which --report-only renders from the checkpoint.

const (
	// jointSlowdown is the factor by which a joint run extends the time limit.
	jointSlowdown = 1.5
	// controlSlowdown and startAllowance bound every control run. A control takes at
	// least minControl alone, so both together stay within jointSlowdown: a mutant that
	// is slowed down no more than the control does not exceed the longer limit.
	controlSlowdown = 1.25
	startAllowance  = 50 * time.Millisecond
	minControl      = 200 * time.Millisecond
	// controlPause leaves the machine to the mutants between two control runs.
	controlPause = 100 * time.Millisecond
	// quickControl is the duration below which the control is timed twice alone,
	// because the first start of a binary can take longer.
	quickControl = time.Second
)

// jointLimit is the time limit of a mutant in a joint run.
func jointLimit(limit time.Duration) time.Duration {
	return time.Duration(float64(limit) * jointSlowdown)
}

// undisturbed reports whether one control run next to the mutants kept its speed.
// alone is its duration without them. Every run has to pass on its own: a mean would
// hide a slow stretch behind the many runs of a fast one.
func undisturbed(alone, run time.Duration) bool {
	return run <= time.Duration(float64(alone)*controlSlowdown)+startAllowance
}

// jointWorkers is the number of mutants in a joint run, or 0 if there must be none.
// The control takes one of the workers, and every mutant can keep a processor busy,
// which has to leave room for the control and the garbage collectors.
func (s *session) jointWorkers(procs int) int {
	// The hook may reset what other test processes are using.
	if s.cfg.TimeoutRecheck != TimeoutRecheckJoint || strings.TrimSpace(s.cfg.AfterAbnormalExit) != "" {
		return 0
	}
	if workers := min(s.cfg.Jobs-1, procs/2); workers > 1 {
		return workers
	}
	return 0
}

// confirmTimeoutsTogether counts timeouts of a parallel phase as kills where a joint
// run confirms them. It leaves the others for the serial recheck. inventory is what
// the ordinary baseline ran in each package. isKill decides whether a rerun that
// timed out counts against the mutant.
func (s *session) confirmTimeoutsTogether(ctx context.Context, results []sourceResult, inventory map[string][]string, job func(int) recheckJob, isKill func(jobResult) bool) error {
	workers := s.jointWorkers(runtime.GOMAXPROCS(0))
	if workers == 0 {
		return nil
	}
	pkgs, timeouts := jointCandidates(results)
	confirmed := 0
	defer func() {
		if confirmed != 0 && s.cfg.Warn != nil {
			fmt.Fprintf(s.cfg.Warn, "note: %d timeout(s) were confirmed side by side (--timeout-recheck joint); mutants that only lacked processor time or waited for each other can be among them. Later runs with the same --checkpoint evaluate them again, and --report-only shows them as part of this report; the default --timeout-recheck serial confirms each on its own\n", confirmed)
		}
	}()
	for _, pkg := range pkgs {
		bin, cleanup, err := s.unmutatedTestBinary(ctx, pkg)
		if err != nil {
			return err
		}
		if bin == nil {
			continue
		}
		control := s.serialSession()
		control.memWorkers, control.sharedMemoryBudget = workers+1, true
		joint := jointRun{session: s, pkg: pkg, inventory: inventory[pkg], isKill: isKill, slack: s.cfg.ControlSlack, control: func(ctx context.Context) commandResult {
			return control.runBinaryOptions(ctx, bin, "", "", s.cfg.TestRun, false)
		}}
		confirmed += joint.confirm(ctx, workers, timeouts[pkg], results, job)
		cleanup()
		if ctx.Err() != nil {
			return nil
		}
	}
	return nil
}

// jointCandidates groups the unconfirmed timeouts by the test package that exceeded
// its limit. It returns the packages with several of them, and none at all if the
// campaign is about to stop at an error. A run that was stopped early has not used up
// the limit of the package, so it is left to the serial recheck.
func jointCandidates(results []sourceResult) (pkgs []string, timeouts map[string][]int) {
	timeouts = make(map[string][]int)
	for i := range results {
		r := &results[i]
		if r.err != nil {
			return nil, nil
		}
		if r.finding.Status != "timeout" || r.resumed || r.serial || r.stoppedHung || r.signalKilled || r.timedOutPkg == "" {
			continue
		}
		timeouts[r.timedOutPkg] = append(timeouts[r.timedOutPkg], i)
		if len(timeouts[r.timedOutPkg]) == 2 {
			pkgs = append(pkgs, r.timedOutPkg)
		}
	}
	return pkgs, timeouts
}

// jointRun confirms the timeouts of one test package.
type jointRun struct {
	session   *session
	pkg       string
	inventory []string // what the ordinary baseline ran
	control   func(context.Context) commandResult
	isKill    func(jobResult) bool
	slack     time.Duration // Config.ControlSlack
}

// valid reports whether a control run passed with the tests of the baseline.
func (j *jointRun) valid(run commandResult) bool {
	return run.kind == "passed" && sameInventory(run.events, j.inventory)
}

// timeAlone returns the duration of the control without mutants. ok is false if the
// control cannot serve as one: it does not repeat the baseline, or it is so short
// that starting the process hides how much it is slowed down.
func (j *jointRun) timeAlone(ctx context.Context) (alone time.Duration, ok bool) {
	first := j.control(ctx)
	if !j.valid(first) {
		return 0, false
	}
	alone = first.elapsed
	if alone < quickControl {
		second := j.control(ctx)
		if !j.valid(second) {
			return 0, false
		}
		alone = min(alone, second.elapsed)
	}
	return alone, alone >= minControl
}

// confirm reruns the timeouts in batches and returns how many it counted as kills.
// Every rerun is added to the runs of its candidate, whether it decides or not.
func (j *jointRun) confirm(ctx context.Context, workers int, timeouts []int, results []sourceResult, job func(int) recheckJob) int {
	alone, ok := j.timeAlone(ctx)
	if !ok {
		return 0
	}
	progress := startProgress(j.session.cfg.Warn, "joint timeout rechecks", len(timeouts))
	defer progress.stop()
	extended := j.session.serialSession()
	extended.memWorkers, extended.sharedMemoryBudget = workers+1, true
	extended.cfg.Timeout = jointLimit(extended.cfg.Timeout)
	confirmed := 0
	for batch := range slices.Chunk(timeouts, workers) {
		if len(batch) < 2 {
			break // a serial rerun is faster
		}
		reruns := make([]sourceResult, len(batch))
		steady := j.runWithControl(ctx, alone, func(ctx context.Context) {
			parallel(ctx, len(batch), len(batch), func(at int) struct{} {
				reruns[at] = job(batch[at]).jointly(ctx, extended)
				return struct{}{}
			})
		})
		for at, i := range batch {
			r, again := &results[i], reruns[at]
			r.runs += again.runs
			r.replays += again.replays
			if !steady || again.err != nil || again.signalKilled || again.timedOutPkg != j.pkg || !again.timedOutKilled && !j.isKill(again.jobResult) {
				continue
			}
			again.runs, again.replays, again.skipped = r.runs, r.replays, r.skipped
			again.finding.killByTimeout()
			// serial stays false and nothing is saved: no run of its own confirmed it.
			again.timedOutKilled, again.serial = true, false
			*r = again
			confirmed++
			progress.record("killed")
		}
		if !steady {
			break
		}
	}
	return confirmed
}

// runWithControl runs work and, as long as it lasts, the control. It reports
// whether every control run was valid and kept its speed. It stops work as soon as
// one did not. The last control run starts late, so it also meets whatever a hanging
// mutant holds.
func (j *jointRun) runWithControl(ctx context.Context, alone time.Duration, work func(context.Context)) bool {
	workCtx, stop := context.WithCancel(ctx)
	defer stop()
	start := time.Now()
	var workEnd time.Time
	done := make(chan struct{})
	go func() {
		defer func() {
			workEnd = time.Now()
			close(done)
		}()
		work(workCtx)
	}()
	var starts []time.Duration
	for running := true; running; {
		select {
		case <-done:
			running = false
			continue
		default:
		}
		starts = append(starts, time.Since(start))
		if run := j.control(ctx); !j.valid(run) || !undisturbed(alone, run.elapsed-j.slack) {
			stop()
			<-done
			return false
		}
		select {
		case <-done:
			running = false
		case <-time.After(controlPause):
		}
	}
	workDur := workEnd.Sub(start)
	lastStart := time.Duration(-1)
	for _, s := range starts {
		if s < workDur {
			lastStart = s
		}
	}
	return ctx.Err() == nil && lastStart >= 0 && lastStart >= time.Since(start)/2
}
